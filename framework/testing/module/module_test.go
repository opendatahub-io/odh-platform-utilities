package module_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	discovery "k8s.io/client-go/discovery"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubeFake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/opendatahub-io/odh-platform-utilities/framework/testing/module"
)

var testGVK = schema.GroupVersionKind{Group: "components.example.io", Version: "v1alpha1", Kind: "SampleModule"}
var testGVR = schema.GroupVersionResource{Group: testGVK.Group, Version: testGVK.Version, Resource: "samplemodules"}
var testConfigMapGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

func TestSpecValidationAndServiceOptions(t *testing.T) {
	t.Parallel()

	spec := healthySpec()
	require.NoError(t, spec.Validate())
	invalid := spec
	invalid.GVK = schema.GroupVersionKind{}
	require.ErrorIs(t, invalid.Validate(), module.ErrInvalidSpec)

	service := module.NewService(nil, nil, nil,
		module.WithPollInterval(time.Millisecond),
		module.WithCleanupTimeout(2*time.Second),
		module.WithRunIDGenerator(func() (string, error) { return "run-123", nil }))
	_, err := service.Run(t.Context(), spec, module.RunOptions{
		Probes:                      []module.Probe{module.ProbeControllerRestart},
		AllowExistingInstanceProbes: true,
	})
	require.ErrorIs(t, err, module.ErrRuntime)
}

func TestPlatformVersionUpdaterRequiresProbe(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	_, err := newService(cluster).Run(t.Context(), cluster.spec, module.RunOptions{
		PlatformVersionUpdater: func(context.Context, string) error { return nil },
	})
	require.ErrorIs(t, err, module.ErrInvalidOptions)
}

func TestFixtureOwnershipPreparationAndValidation(t *testing.T) {
	t.Parallel()

	spec := healthySpec()
	fixture := fixtureObject()
	require.NoError(t, module.ValidateFixture(spec, fixture))

	owned, err := module.PrepareOwnedFixture(fixture, "run-123")
	require.NoError(t, err)
	assert.NotSame(t, fixture, owned)
	assert.Empty(t, owned.GetUID())
	assert.Empty(t, owned.GetResourceVersion())
	assert.Empty(t, owned.GetOwnerReferences())
	assert.NotContains(t, owned.Object, "status")
	assert.Equal(t, "run-123", owned.GetLabels()[module.RunIDLabel])
	assert.Equal(t, "run-123", owned.GetAnnotations()[module.RunIDAnnotation])
	assert.NotContains(t, fixture.GetLabels(), module.RunIDLabel)

	wrong := fixture.DeepCopy()
	wrong.SetGroupVersionKind(schema.GroupVersionKind{Group: "other.example.io", Version: "v1", Kind: "Other"})
	require.ErrorIs(t, module.ValidateFixture(spec, wrong), module.ErrFixture)
}

func TestLoadFixtureRequiresExactlyOneObject(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "fixture.yaml")
	content := "apiVersion: " + testGVK.GroupVersion().String() + "\nkind: " + testGVK.Kind + "\nmetadata:\n  name: sample-instance\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	loaded, err := module.LoadFixture(path)
	require.NoError(t, err)
	assert.Equal(t, "sample-instance", loaded.GetName())

	multiple := filepath.Join(t.TempDir(), "multiple.yaml")
	require.NoError(t, os.WriteFile(multiple, []byte(content+"---\n"+content), 0o600))
	require.ErrorIs(t, mustLoadError(multiple), module.ErrFixture)
}

func mustLoadError(path string) error {
	_, err := module.LoadFixture(path)
	return err
}

func TestDeploymentFidelityAndStrictContract(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	service := newService(cluster)
	result, err := service.Run(t.Context(), cluster.spec)
	require.NoError(t, err)
	assert.True(t, result.Passed())
	require.Len(t, result.Cases, 2)
	assert.Equal(t, module.CaseDeploymentFidelity, result.Cases[0].Name)
	assert.Equal(t, module.CaseBaseline, result.Cases[1].Name)
	assert.Equal(t, module.StatusPass, result.Cases[0].Status)
	assert.Equal(t, module.StatusPass, result.Cases[1].Status)
	assert.Contains(t, checkIDs(result.Cases[0].Checks), module.CheckControllerImage)
	assert.Contains(t, checkIDs(result.Cases[1].Checks), module.CheckPlatformRelease)
}

func TestCustomEnvironmentChecksUseStableIDs(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	cluster.spec.Deployment.Environment = map[string]string{
		"LOG_LEVEL":      "debug",
		"CUSTOM_SETTING": "enabled",
		"mode":           "lower",
		"MODE":           "upper",
	}
	deployment, err := cluster.kube.AppsV1().Deployments(cluster.spec.Namespace).Get(t.Context(), cluster.spec.Deployment.Name, metav1.GetOptions{})
	require.NoError(t, err)
	deployment.Spec.Template.Spec.Containers[0].Env = append(deployment.Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: "LOG_LEVEL", Value: "debug"},
		corev1.EnvVar{Name: "CUSTOM_SETTING", Value: "enabled"},
		corev1.EnvVar{Name: "mode", Value: "lower"},
		corev1.EnvVar{Name: "MODE", Value: "upper"},
	)
	_, err = cluster.kube.AppsV1().Deployments(cluster.spec.Namespace).Update(t.Context(), deployment, metav1.UpdateOptions{})
	require.NoError(t, err)

	result, err := newService(cluster).Run(t.Context(), cluster.spec)
	require.NoError(t, err)
	require.Len(t, result.Cases, 2)
	assert.Equal(t, module.StatusPass, checkWithID(t, result.Cases[0].Checks, "ENV_LOG_LEVEL").Status)
	assert.Equal(t, module.StatusPass, checkWithID(t, result.Cases[0].Checks, "ENV_CUSTOM_SETTING").Status)
	assert.Equal(t, module.StatusPass, checkWithID(t, result.Cases[0].Checks, "ENV_mode").Status)
	assert.Equal(t, module.StatusPass, checkWithID(t, result.Cases[0].Checks, "ENV_MODE").Status)
	assert.Equal(t, module.StatusPass, checkWithID(t, result.Cases[0].Checks, module.CheckApplicationsNamespaceEnv).Status)
}

func TestPlatformVersionUpdaterRequiresExistingVersionKey(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	cluster.dynamic.PrependReactor("get", testGVR.Resource, func(_ k8stesting.Action) (bool, runtime.Object, error) {
		configMap, err := cluster.kube.CoreV1().ConfigMaps(cluster.spec.Namespace).Get(t.Context(), cluster.spec.ConfigMap.Name, metav1.GetOptions{})
		require.NoError(t, err)
		delete(configMap.Data, cluster.spec.ConfigMap.PlatformVersionKey)
		_, err = cluster.kube.CoreV1().ConfigMaps(cluster.spec.Namespace).Update(t.Context(), configMap, metav1.UpdateOptions{})
		require.NoError(t, err)
		return false, nil, nil
	})
	called := false

	_, err := serviceWithOptions(cluster, module.WithPollInterval(time.Millisecond)).Run(t.Context(), cluster.spec, module.RunOptions{
		Probes:                      []module.Probe{module.ProbePlatformVersion},
		ProbePlatformVersion:        "2.20.0",
		PlatformVersionUpdater:      func(context.Context, string) error { called = true; return nil },
		AllowExistingInstanceProbes: true,
	})
	require.ErrorIs(t, err, module.ErrInvalidOptions)
	assert.False(t, called)
}

func TestPlatformVersionProbeRestoresAndDoesNotRestart(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	updated := false
	cluster.kube.PrependReactor("update", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		update, ok := action.(k8stesting.UpdateAction)
		if !ok {
			return false, nil, nil
		}
		configMap, ok := update.GetObject().(*corev1.ConfigMap)
		if !ok {
			return false, nil, nil
		}
		if configMap.Data["platformVersion"] == "2.20.0" || configMap.Data["platformVersion"] == "2.19.0+dev" {
			updated = updated || configMap.Data["platformVersion"] == "2.20.0"
			moduleObject := healthyModule()
			version := "2.19.0+dev"
			if configMap.Data["platformVersion"] == "2.20.0" {
				version = "2.20.0"
			}
			status, ok := moduleObject.Object["status"].(map[string]any)
			require.True(t, ok)
			status["releases"] = []any{map[string]any{"name": "platform", "version": version}}
			_, err := cluster.dynamic.Resource(testGVR).Update(t.Context(), moduleObject, metav1.UpdateOptions{})
			return false, nil, err
		}
		return false, nil, nil
	})

	result, err := serviceWithOptions(cluster, module.WithPollInterval(time.Millisecond)).Run(t.Context(), cluster.spec, module.RunOptions{
		Probes:                      []module.Probe{module.ProbePlatformVersion},
		ProbePlatformVersion:        "2.20.0",
		AllowExistingInstanceProbes: true,
	})
	require.NoError(t, err)
	assert.True(t, updated)
	assert.Equal(t, module.StatusPass, result.Cases[2].Status)
	configMap, getErr := cluster.kube.CoreV1().ConfigMaps(cluster.spec.Namespace).Get(t.Context(), cluster.spec.ConfigMap.Name, metav1.GetOptions{})
	require.NoError(t, getErr)
	assert.Equal(t, "2.19.0+dev", configMap.Data["platformVersion"])
	for _, action := range cluster.kube.Actions() {
		if action.GetVerb() == "delete" {
			assert.NotEqual(t, "pods", action.GetResource().Resource)
		}
	}
}

func TestPlatformVersionProbeUsesCallerUpdater(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	var updates []string
	updater := func(ctx context.Context, version string) error {
		updates = append(updates, version)
		configMap, err := cluster.kube.CoreV1().ConfigMaps(cluster.spec.Namespace).Get(ctx, cluster.spec.ConfigMap.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		configMap.Data[cluster.spec.ConfigMap.PlatformVersionKey] = version
		if _, err := cluster.kube.CoreV1().ConfigMaps(cluster.spec.Namespace).Update(ctx, configMap, metav1.UpdateOptions{}); err != nil {
			return err
		}

		moduleObject := healthyModule()
		status, ok := moduleObject.Object["status"].(map[string]any)
		if !ok {
			return errors.New("healthy module has no status")
		}
		status["releases"] = []any{map[string]any{"name": "platform", "version": version}}
		_, err = cluster.dynamic.Resource(testGVR).Update(ctx, moduleObject, metav1.UpdateOptions{})
		return err
	}

	result, err := serviceWithOptions(cluster, module.WithPollInterval(time.Millisecond)).Run(t.Context(), cluster.spec, module.RunOptions{
		Probes:                      []module.Probe{module.ProbePlatformVersion},
		ProbePlatformVersion:        "2.20.0",
		PlatformVersionUpdater:      updater,
		AllowExistingInstanceProbes: true,
	})
	require.NoError(t, err)
	assert.True(t, result.Passed())
	assert.Equal(t, []string{"2.20.0", "2.19.0+dev"}, updates)
	require.Len(t, result.Cases, 3)
	assert.Equal(t, module.StatusPass, result.Cases[2].Status)
}

func TestOwnedInstanceRefusesExistingAndCleanupUsesUID(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	existing := fixtureObject()
	existing.SetUID(types.UID("existing-uid"))
	cluster.dynamic = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), existing)
	service := serviceWithOptions(cluster, module.WithPollInterval(time.Millisecond))
	cluster.spec.Fixture = fixtureObject()
	_, err := service.Run(t.Context(), cluster.spec)
	require.ErrorIs(t, err, module.ErrOwnership)

	prepared, prepareErr := module.PrepareOwnedFixture(fixtureObject(), "run-123")
	require.NoError(t, prepareErr)
	assert.Equal(t, "sample", prepared.GetName())
}

func TestOwnedInstanceIsCleanedUpWithCreatedUID(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	cluster.dynamic = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	cluster.dynamic.PrependReactor("create", testGVR.Resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
		create, ok := action.(k8stesting.CreateAction)
		require.True(t, ok)
		created, ok := create.GetObject().(*unstructured.Unstructured)
		require.True(t, ok)
		created.SetUID(types.UID("owned-uid"))
		created.SetGeneration(1)
		created.Object["status"] = healthyModule().Object["status"]
		return false, nil, nil
	})
	cluster.spec.Fixture = fixtureObject()
	result, err := serviceWithOptions(cluster, module.WithPollInterval(time.Millisecond)).Run(t.Context(), cluster.spec)
	require.NoError(t, err)
	assert.True(t, result.Passed())
	_, getErr := cluster.dynamic.Resource(testGVR).Get(t.Context(), cluster.spec.Name, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(getErr))
}

func TestConcurrentPlatformVersionUpdateIsPreserved(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	cluster.kube.PrependReactor("update", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		update, ok := action.(k8stesting.UpdateAction)
		require.True(t, ok)
		object, ok := update.GetObject().(*corev1.ConfigMap)
		require.True(t, ok)
		configMap := object.DeepCopy()
		configMap.Data["platformVersion"] = "2.21.0"
		require.NoError(t, cluster.kube.Tracker().Update(testConfigMapGVR, configMap, cluster.spec.Namespace))
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, configMap.Name, errors.New("concurrent update"))
	})

	result, err := serviceWithOptions(cluster, module.WithPollInterval(time.Millisecond)).Run(t.Context(), cluster.spec, module.RunOptions{
		Probes:                      []module.Probe{module.ProbePlatformVersion},
		ProbePlatformVersion:        "2.20.0",
		AllowExistingInstanceProbes: true,
	})
	require.ErrorIs(t, err, module.ErrOwnership)
	assert.Equal(t, module.StatusFail, result.Cases[2].Status)
	configMap, getErr := cluster.kube.CoreV1().ConfigMaps(cluster.spec.Namespace).Get(t.Context(), cluster.spec.ConfigMap.Name, metav1.GetOptions{})
	require.NoError(t, getErr)
	assert.Equal(t, "2.21.0", configMap.Data["platformVersion"])
}

func TestDiagnosticsAreFocusedAndNeverReadSecrets(t *testing.T) {
	t.Parallel()

	cluster := newCluster(t)
	cluster.kube = kubeFake.NewSimpleClientset()
	directory := filepath.Join(t.TempDir(), "diagnostics")
	bad := cluster.spec
	bad.Deployment.Name = "missing-controller"
	result, err := newService(cluster).Run(t.Context(), bad, module.RunOptions{DiagnosticsDirectory: directory})
	require.Error(t, err)
	assert.False(t, result.Passed())
	_, statErr := os.Stat(filepath.Join(directory, "module.yaml"))
	require.NoError(t, statErr)
	for _, action := range cluster.kube.Actions() {
		assert.NotEqual(t, "secrets", action.GetResource().Resource)
	}
}

func TestDiagnosticsRedactSensitiveObjectValuesWithoutMutation(t *testing.T) {
	t.Parallel()

	const sensitive = "super-secret-value"
	cluster := newCluster(t)

	moduleObject := healthyModule()
	moduleObject.SetAnnotations(map[string]string{"example.com/token": sensitive})
	moduleObject.Object["spec"] = map[string]any{"databasePassword": sensitive, "message": "safe"}
	status, ok := moduleObject.Object["status"].(map[string]any)
	require.True(t, ok)
	status["conditions"] = []any{
		map[string]any{"type": "Ready", "status": "False"},
		map[string]any{"type": "ProvisioningSucceeded", "status": "True"},
	}
	cluster.dynamic = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), moduleObject)

	deployment, err := cluster.kube.AppsV1().Deployments(cluster.spec.Namespace).Get(t.Context(), cluster.spec.Deployment.Name, metav1.GetOptions{})
	require.NoError(t, err)
	deployment.SetAnnotations(map[string]string{"example.com/credential": sensitive})
	deployment.Spec.Template.Spec.Containers[0].Env = append(deployment.Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: "PASSWORD", Value: sensitive})
	_, err = cluster.kube.AppsV1().Deployments(cluster.spec.Namespace).Update(t.Context(), deployment, metav1.UpdateOptions{})
	require.NoError(t, err)

	configMap, err := cluster.kube.CoreV1().ConfigMaps(cluster.spec.Namespace).Get(t.Context(), cluster.spec.ConfigMap.Name, metav1.GetOptions{})
	require.NoError(t, err)
	configMap.SetAnnotations(map[string]string{"example.com/token": sensitive})
	configMap.Data["password"] = sensitive
	_, err = cluster.kube.CoreV1().ConfigMaps(cluster.spec.Namespace).Update(t.Context(), configMap, metav1.UpdateOptions{})
	require.NoError(t, err)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "sample-controller-pod",
			Namespace:   cluster.spec.Namespace,
			Labels:      map[string]string{"app": "sample-controller"},
			Annotations: map[string]string{"example.com/token": sensitive},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "manager",
			Env:  []corev1.EnvVar{{Name: "API_TOKEN", Value: sensitive}},
		}}},
	}
	require.NoError(t, cluster.kube.Tracker().Add(pod))

	directory := filepath.Join(t.TempDir(), "diagnostics")
	result, err := newService(cluster).Run(t.Context(), cluster.spec, module.RunOptions{DiagnosticsDirectory: directory})
	require.Error(t, err)
	assert.False(t, result.Passed())

	for _, name := range []string{"module.yaml", "deployment.yaml", "configmap.yaml", "pods.yaml"} {
		content, readErr := os.ReadFile(filepath.Join(directory, name)) //nolint:gosec // names are fixed test fixture files.
		require.NoError(t, readErr)
		assert.NotContains(t, string(content), sensitive)
		assert.Contains(t, string(content), "[REDACTED]")
	}
	_, logStatErr := os.Stat(filepath.Join(directory, "logs-sample-controller-pod-manager.txt"))
	require.ErrorIs(t, logStatErr, os.ErrNotExist)

	liveDeployment, err := cluster.kube.AppsV1().Deployments(cluster.spec.Namespace).Get(t.Context(), cluster.spec.Deployment.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, sensitive, liveDeployment.Spec.Template.Spec.Containers[0].Env[len(liveDeployment.Spec.Template.Spec.Containers[0].Env)-1].Value)
}

func checkIDs(checks []module.Check) []string {
	ids := make([]string, 0, len(checks))
	for _, item := range checks {
		ids = append(ids, item.ID)
	}
	return ids
}

type testCluster struct {
	spec    module.Spec
	dynamic *dynamicfake.FakeDynamicClient
	kube    *kubeFake.Clientset
}

type testDiscovery struct {
	discovery.DiscoveryInterface
}

func (d testDiscovery) ServerResourcesForGroupVersion(string) (*metav1.APIResourceList, error) {
	return testAPIResources(), nil
}

func (d testDiscovery) ServerResourcesForGroupVersionWithContext(ctx context.Context, _ string) (*metav1.APIResourceList, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return testAPIResources(), nil
}

func testAPIResources() *metav1.APIResourceList {
	return &metav1.APIResourceList{
		GroupVersion: testGVK.GroupVersion().String(),
		APIResources: []metav1.APIResource{
			{Name: testGVR.Resource, Kind: testGVK.Kind, Namespaced: false},
			{Name: testGVR.Resource + "/status", Kind: testGVK.Kind, Namespaced: false},
		},
	}
}

func newService(cluster *testCluster) *module.Service {
	return serviceWithOptions(cluster)
}

func serviceWithOptions(cluster *testCluster, opts ...module.ServiceOption) *module.Service {
	return module.NewService(testDiscovery{}, cluster.dynamic, cluster.kube,
		append(opts, module.WithRunIDGenerator(func() (string, error) { return "run-123", nil }))...)
}

func newCluster(t *testing.T) *testCluster {
	t.Helper()
	spec := healthySpec()
	moduleObject := healthyModule()
	dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), moduleObject)
	owner := metav1.OwnerReference{APIVersion: spec.GVK.GroupVersion().String(), Kind: spec.GVK.Kind, Name: spec.Name, UID: types.UID("module-uid"), Controller: new(true)}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: spec.Deployment.Name, Namespace: spec.Namespace, UID: types.UID("deployment-uid"), Generation: 1, OwnerReferences: []metav1.OwnerReference{owner}},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "sample-controller"}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers:     []corev1.Container{{Name: spec.Deployment.ContainerName, Image: spec.Images.Controller, Env: []corev1.EnvVar{{Name: "APPLICATIONS_NAMESPACE", Value: spec.Namespace}, {Name: "MONITORING_NAMESPACE", Value: "monitoring"}, {Name: "ODH_MODULE_OPERATOR_PLATFORM_TYPE", Value: "OpenDataHub"}, {Name: "RELATED_IMAGE", Value: "registry.example/related:latest"}}}},
				InitContainers: []corev1.Container{{Name: spec.Deployment.InitContainerName, Image: spec.Images.InitContainer}},
			}},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration:  1,
			Replicas:            1,
			UpdatedReplicas:     1,
			ReadyReplicas:       1,
			AvailableReplicas:   1,
			UnavailableReplicas: 0,
			Conditions: []appsv1.DeploymentCondition{{
				Type:   appsv1.DeploymentProgressing,
				Status: corev1.ConditionTrue,
				Reason: "NewReplicaSetAvailable",
			}},
		},
	}
	configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: spec.ConfigMap.Name, Namespace: spec.Namespace, OwnerReferences: []metav1.OwnerReference{owner}}, Data: map[string]string{"platformVersion": "2.19.0+dev"}}
	return &testCluster{spec: spec, dynamic: dynamicClient, kube: kubeFake.NewSimpleClientset(deployment, configMap)}
}

func healthySpec() module.Spec {
	return module.Spec{
		GVK: testGVK, Name: "sample", Namespace: "modules",
		Deployment: module.DeploymentSpec{Name: "sample-controller", ContainerName: "manager", InitContainerName: "copy-manifests"},
		ConfigMap:  module.ConfigMapSpec{Name: "sample-platform", PlatformVersionKey: "platformVersion"},
		Platform:   module.PlatformExpectations{Phase: module.PhaseReady, Version: "v2.19.0+dev", Release: "2.19.0+dev", Type: "OpenDataHub", MonitoringNamespace: "monitoring"},
		Images:     module.ImageExpectations{Controller: "registry.example/controller:latest", InitContainer: "registry.example/init:latest", Related: map[string]string{"RELATED_IMAGE": "registry.example/related:latest"}},
	}
}

func healthyModule() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": testGVK.GroupVersion().String(), "kind": testGVK.Kind,
		"metadata": map[string]any{"name": "sample", "generation": int64(1)},
		"status": map[string]any{
			"phase": "Ready", "observedGeneration": int64(1),
			"conditions": []any{
				map[string]any{"type": "Ready", "status": "True"},
				map[string]any{"type": "ProvisioningSucceeded", "status": "True"},
			},
			"releases": []any{map[string]any{"name": "platform", "version": "2.19.0+dev"}},
		},
	}}
}

func fixtureObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": testGVK.GroupVersion().String(), "kind": testGVK.Kind,
		"metadata": map[string]any{"name": "sample"},
		"spec":     map[string]any{"managementState": "Managed"},
		"status":   map[string]any{"phase": "Ready"},
	}}
}
