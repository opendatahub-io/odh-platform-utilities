package module_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	k8stesting "k8s.io/client-go/testing"

	"github.com/opendatahub-io/odh-platform-utilities/framework/testing/module"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestSpecValidationRejectsInvalidReleaseAndPreservesEnvironmentCompatibility(t *testing.T) {
	t.Parallel()

	invalidRelease := healthySpec()
	invalidRelease.Platform.Release = "not-a-version"
	require.ErrorIs(t, invalidRelease.Validate(), module.ErrInvalidSpec)

	cluster := newCluster(t)
	cluster.spec.Deployment.Environment = map[string]string{
		"APPLICATIONS_NAMESPACE": "wrong-namespace",
	}
	require.NoError(t, cluster.spec.Validate())
	result, err := newService(cluster).Run(t.Context(), cluster.spec)
	require.NoError(t, err)
	assert.True(t, result.Passed())
}

func TestEmptyRelatedImageExpectationIsOptional(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	cluster.spec.Images.Related["RELATED_IMAGE_OPTIONAL"] = ""

	result, err := newService(cluster).Run(t.Context(), cluster.spec)
	require.NoError(t, err)
	assert.True(t, result.Passed())
	assert.Contains(t, result.Cases[0].Checks, module.Check{
		ID:        module.CheckRelatedImageValues,
		Status:    module.StatusPass,
		GVK:       appsv1.SchemeGroupVersion.WithKind("Deployment"),
		Namespace: cluster.spec.Namespace,
		Name:      cluster.spec.Deployment.Name,
		Field:     "spec.template.spec.containers[].env",
		Message:   "all 1 nonempty related image values match exactly",
	})
}

func TestCheckedEnvironmentRejectsDuplicates(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		duplicate corev1.EnvVar
	}{
		{
			name:      "literal",
			duplicate: corev1.EnvVar{Name: "APPLICATIONS_NAMESPACE", Value: "wrong"},
		},
		{
			name: "valueFrom",
			duplicate: corev1.EnvVar{
				Name: "APPLICATIONS_NAMESPACE",
				ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.namespace",
				}},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cluster := newCluster(t)
			deployment, err := cluster.kube.AppsV1().Deployments(cluster.spec.Namespace).Get(t.Context(), cluster.spec.Deployment.Name, metav1.GetOptions{})
			require.NoError(t, err)
			deployment.Spec.Template.Spec.Containers[0].Env = append(deployment.Spec.Template.Spec.Containers[0].Env, test.duplicate)
			_, err = cluster.kube.AppsV1().Deployments(cluster.spec.Namespace).Update(t.Context(), deployment, metav1.UpdateOptions{})
			require.NoError(t, err)

			result, err := newService(cluster).Run(t.Context(), cluster.spec)
			require.ErrorIs(t, err, module.ErrRuntime)
			check := checkWithID(t, result.Cases[0].Checks, module.CheckApplicationsNamespaceEnv)
			assert.Equal(t, module.StatusFail, check.Status)
			assert.Contains(t, check.Message, "sets APPLICATIONS_NAMESPACE 2 times")
		})
	}
}

func TestDeploymentFidelityRequiresHealthyRollout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(*appsv1.Deployment)
		message string
	}{
		{
			name: "scaled to zero",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Spec.Replicas = new(int32(0))
				deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation}
			},
			message: "spec.replicas is 0; want at least 1",
		},
		{
			name: "stale generation",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Generation++
			},
			message: "status.observedGeneration is 1; want at least metadata.generation 2",
		},
		{
			name: "unavailable replicas",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Status.ReadyReplicas = 0
				deployment.Status.AvailableReplicas = 0
				deployment.Status.UnavailableReplicas = 1
			},
			message: "status.readyReplicas is 0; want 1",
		},
		{
			name: "progress deadline exceeded",
			mutate: func(deployment *appsv1.Deployment) {
				deployment.Status.Conditions = []appsv1.DeploymentCondition{{
					Type:   appsv1.DeploymentProgressing,
					Status: corev1.ConditionFalse,
					Reason: "ProgressDeadlineExceeded",
				}}
			},
			message: "rollout exceeded its progress deadline",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cluster := newCluster(t)
			deployment, err := cluster.kube.AppsV1().Deployments(cluster.spec.Namespace).Get(t.Context(), cluster.spec.Deployment.Name, metav1.GetOptions{})
			require.NoError(t, err)
			test.mutate(deployment)
			_, err = cluster.kube.AppsV1().Deployments(cluster.spec.Namespace).Update(t.Context(), deployment, metav1.UpdateOptions{})
			require.NoError(t, err)

			result, err := newService(cluster).Run(t.Context(), cluster.spec)
			require.ErrorIs(t, err, module.ErrRuntime)
			require.Len(t, result.Cases, 1)
			check := checkWithID(t, result.Cases[0].Checks, module.CheckDeploymentAvailable)
			assert.Equal(t, module.StatusFail, check.Status)
			assert.Contains(t, check.Message, test.message)
		})
	}
}

func TestPlatformReleaseComparisonIncludesBuildMetadata(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	object := healthyModule()
	status, ok := object.Object["status"].(map[string]any)
	require.True(t, ok)
	status["releases"] = []any{map[string]any{"name": "platform", "version": "2.19.0+prod"}}
	cluster.dynamic = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), object)

	result, err := newService(cluster).Run(t.Context(), cluster.spec)
	require.ErrorIs(t, err, module.ErrRuntime)
	require.Len(t, result.Cases, 2)
	assert.Equal(t, module.StatusFail, result.Cases[1].Status)
}

func TestOwnedInstanceWaitsForReconciliation(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	cluster.dynamic = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	cluster.spec.Fixture = fixtureObject()
	getCount := 0
	cluster.dynamic.PrependReactor("create", testGVR.Resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
		create, ok := action.(k8stesting.CreateAction)
		require.True(t, ok)
		created, ok := create.GetObject().(*unstructured.Unstructured)
		require.True(t, ok)
		created.SetUID(types.UID("owned-uid"))
		created.SetGeneration(1)
		return false, nil, nil
	})
	cluster.dynamic.PrependReactor("get", testGVR.Resource, func(_ k8stesting.Action) (bool, runtime.Object, error) {
		getCount++
		if getCount != 2 {
			return false, nil, nil
		}
		ready := healthyModule()
		ready.SetUID(types.UID("owned-uid"))
		return true, ready, nil
	})

	result, err := serviceWithOptions(cluster, module.WithPollInterval(time.Millisecond)).Run(t.Context(), cluster.spec)
	require.NoError(t, err)
	assert.True(t, result.Passed())
	assert.GreaterOrEqual(t, getCount, 2)
}

func TestControllerRestartFailureDoesNotReportPass(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	controller := true
	replicaSet := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sample-rs",
			Namespace: cluster.spec.Namespace,
			UID:       types.UID("sample-rs-uid"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
				Name:       cluster.spec.Deployment.Name,
				UID:        types.UID("deployment-uid"),
				Controller: &controller,
			}},
		},
	}
	require.NoError(t, cluster.kube.Tracker().Add(replicaSet))
	ownedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "z-owned",
			Namespace: cluster.spec.Namespace,
			UID:       types.UID("owned-pod-uid"),
			Labels:    map[string]string{"app": "sample-controller"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "ReplicaSet",
				Name:       replicaSet.Name,
				UID:        replicaSet.UID,
				Controller: &controller,
			}},
		},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	require.NoError(t, cluster.kube.Tracker().Add(ownedPod))
	cluster.kube.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		deleteAction, ok := action.(k8stesting.DeleteAction)
		if !ok || deleteAction.GetName() != ownedPod.Name {
			return false, nil, nil
		}
		replacement := ownedPod.DeepCopy()
		replacement.Name = "z-replacement"
		replacement.UID = types.UID("replacement-pod-uid")
		return false, nil, cluster.kube.Tracker().Add(replacement)
	})

	getCount := 0
	cluster.dynamic.PrependReactor("get", testGVR.Resource, func(_ k8stesting.Action) (bool, runtime.Object, error) {
		getCount++
		if getCount == 1 {
			return false, nil, nil
		}
		unready := healthyModule()
		status, ok := unready.Object["status"].(map[string]any)
		require.True(t, ok)
		status["conditions"] = []any{map[string]any{"type": "Ready", "status": "False"}}
		return true, unready, nil
	})

	result, err := serviceWithOptions(cluster, module.WithPollInterval(time.Millisecond)).Run(t.Context(), cluster.spec, module.RunOptions{
		Probes:                      []module.Probe{module.ProbeControllerRestart},
		AllowExistingInstanceProbes: true,
		Timeout:                     20 * time.Millisecond,
	})
	require.ErrorIs(t, err, module.ErrRuntime)
	require.Len(t, result.Cases, 3)
	restart := result.Cases[2]
	assert.Equal(t, module.StatusFail, restart.Status)
	assert.NotContains(t, checkIDs(restart.Checks), module.CheckControllerRestart)
}

func TestControllerRestartOnlyDeletesOwnedPod(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	controller := true
	replicaSet := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sample-rs",
			Namespace: cluster.spec.Namespace,
			UID:       types.UID("sample-rs-uid"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
				Name:       cluster.spec.Deployment.Name,
				UID:        types.UID("deployment-uid"),
				Controller: &controller,
			}},
		},
	}
	require.NoError(t, cluster.kube.Tracker().Add(replicaSet))
	ownedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "z-owned",
			Namespace: cluster.spec.Namespace,
			UID:       types.UID("owned-pod-uid"),
			Labels:    map[string]string{"app": "sample-controller"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "ReplicaSet",
				Name:       replicaSet.Name,
				UID:        replicaSet.UID,
				Controller: &controller,
			}},
		},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	unrelatedPod := ownedPod.DeepCopy()
	unrelatedPod.Name = "a-unrelated"
	unrelatedPod.UID = types.UID("unrelated-pod-uid")
	unrelatedPod.OwnerReferences[0].Name = "other-rs"
	unrelatedPod.OwnerReferences[0].UID = types.UID("other-rs-uid")
	stalePod := ownedPod.DeepCopy()
	stalePod.Name = "b-stale"
	stalePod.UID = types.UID("stale-pod-uid")
	stalePod.OwnerReferences[0].UID = types.UID("stale-rs-uid")
	require.NoError(t, cluster.kube.Tracker().Add(ownedPod))
	require.NoError(t, cluster.kube.Tracker().Add(unrelatedPod))
	require.NoError(t, cluster.kube.Tracker().Add(stalePod))
	cluster.kube.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		deleteAction, ok := action.(k8stesting.DeleteAction)
		require.True(t, ok)
		if !ok || deleteAction.GetName() != ownedPod.Name {
			return false, nil, nil
		}
		replacement := ownedPod.DeepCopy()
		replacement.Name = "z-replacement"
		replacement.UID = types.UID("replacement-pod-uid")
		return false, nil, cluster.kube.Tracker().Add(replacement)
	})

	result, err := serviceWithOptions(cluster, module.WithPollInterval(time.Millisecond)).Run(t.Context(), cluster.spec, module.RunOptions{
		Probes:                      []module.Probe{module.ProbeControllerRestart},
		AllowExistingInstanceProbes: true,
		Timeout:                     time.Second,
	})
	require.NoError(t, err)
	assert.True(t, result.Passed())
	for _, action := range cluster.kube.Actions() {
		if action.GetVerb() == "delete" && action.GetResource().Resource == "pods" {
			deleteAction, ok := action.(k8stesting.DeleteAction)
			require.True(t, ok)
			if ok {
				assert.Equal(t, ownedPod.Name, deleteAction.GetName())
			}
		}
	}
}

func TestInstanceRecreateVerifiesRunMarkers(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	cluster.dynamic = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	cluster.spec.Fixture = fixtureObject()
	createCount := 0
	cluster.dynamic.PrependReactor("create", testGVR.Resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
		create, ok := action.(k8stesting.CreateAction)
		require.True(t, ok)
		created, ok := create.GetObject().(*unstructured.Unstructured)
		require.True(t, ok)
		createCount++
		created.SetUID(types.UID("owned-uid"))
		created.SetGeneration(1)
		created.Object["status"] = healthyModule().Object["status"]
		if createCount == 2 {
			created.SetLabels(nil)
			created.SetAnnotations(nil)
		}
		return false, nil, nil
	})

	result, err := serviceWithOptions(cluster, module.WithPollInterval(time.Millisecond)).Run(t.Context(), cluster.spec, module.RunOptions{
		Probes:  []module.Probe{module.ProbeInstanceRecreate},
		Timeout: time.Second,
	})
	require.ErrorIs(t, err, module.ErrOwnership)
	require.Len(t, result.Cases, 3)
	assert.Contains(t, checkIDs(result.Cases[2].Checks), module.CheckInstanceOwnership)
}

func checkWithID(t *testing.T, checks []module.Check, id string) module.Check {
	t.Helper()
	for _, check := range checks {
		if check.ID == id {
			return check
		}
	}
	t.Fatalf("check %q was not found", id)
	return module.Check{}
}

type legacyDiscovery struct {
	discovery.DiscoveryInterface
}

func (legacyDiscovery) ServerResourcesForGroupVersion(string) (*metav1.APIResourceList, error) {
	return testAPIResources(), nil
}

type missingStatusDiscovery struct {
	discovery.DiscoveryInterface
}

func (missingStatusDiscovery) ServerResourcesForGroupVersionWithContext(ctx context.Context, _ string) (*metav1.APIResourceList, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &metav1.APIResourceList{
		GroupVersion: testGVK.GroupVersion().String(),
		APIResources: []metav1.APIResource{{Name: testGVR.Resource, Kind: testGVK.Kind, Namespaced: false}},
	}, nil
}

func TestDiscoveryFailureCollectsDiagnostics(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	directory := filepath.Join(t.TempDir(), "diagnostics")
	service := module.NewService(missingStatusDiscovery{}, cluster.dynamic, cluster.kube,
		module.WithRunIDGenerator(func() (string, error) { return "run-123", nil }))

	result, err := service.Run(t.Context(), cluster.spec, module.RunOptions{DiagnosticsDirectory: directory})
	require.ErrorIs(t, err, module.ErrRuntime)
	assert.False(t, result.Passed())
	_, statErr := os.Stat(filepath.Join(directory, "deployment.yaml"))
	require.NoError(t, statErr)
	errorsFile, readErr := os.ReadFile(filepath.Join(directory, "diagnostics-errors.txt")) //nolint:gosec // the filename is a fixed test artifact.
	require.NoError(t, readErr)
	assert.Contains(t, string(errorsFile), "discover module")
}

func TestLegacyDiscoveryClientIsRejected(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	service := module.NewService(legacyDiscovery{}, cluster.dynamic, cluster.kube)
	_, err := service.Run(t.Context(), cluster.spec)
	require.ErrorIs(t, err, module.ErrInvalidOptions)
}

func TestCanceledPollingIsNotReportedAsTimeout(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cluster := newCluster(t)
	cluster.dynamic = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	cluster.spec.Fixture = fixtureObject()
	cluster.dynamic.PrependReactor("create", testGVR.Resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
		create, ok := action.(k8stesting.CreateAction)
		require.True(t, ok)
		created, ok := create.GetObject().(*unstructured.Unstructured)
		require.True(t, ok)
		created.SetUID(types.UID("owned-uid"))
		created.SetGeneration(1)
		return false, nil, nil
	})
	getCount := 0
	cluster.dynamic.PrependReactor("get", testGVR.Resource, func(_ k8stesting.Action) (bool, runtime.Object, error) {
		getCount++
		if getCount == 1 {
			cancel()
		}
		return false, nil, nil
	})

	result, err := serviceWithOptions(cluster, module.WithPollInterval(time.Millisecond)).Run(ctx, cluster.spec)
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, result.Cases, 2)
	assert.Contains(t, result.Cases[1].Message, "stopped waiting")
	assert.NotContains(t, result.Cases[1].Message, "timed out waiting")
}

func TestNilServiceValidationReturnsError(t *testing.T) {
	t.Parallel()

	var service *module.Service
	result, err := service.Validate(t.Context(), healthySpec())
	require.ErrorIs(t, err, module.ErrInvalidOptions)
	assert.Equal(t, module.StatusFail, result.Status)
}

func TestGVRFromDiscoveryRejectsMismatchedVersion(t *testing.T) {
	t.Parallel()

	resources := &metav1.APIResourceList{
		GroupVersion: "components.example.io/v1beta1",
		APIResources: []metav1.APIResource{{Name: "samplemodules", Kind: testGVK.Kind}},
	}
	_, err := module.GVRFromDiscovery(resources, testGVK)
	require.Error(t, err)
	assert.ErrorIs(t, err, module.ErrRuntime)
}
