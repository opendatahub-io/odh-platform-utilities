package module

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func (s *Service) deploymentFidelity(ctx context.Context, spec Spec) (CaseResult, error) {
	started := time.Now()
	result := CaseResult{Name: CaseDeploymentFidelity, Status: StatusFail}
	deployment, depErr := s.kube.AppsV1().Deployments(spec.Namespace).Get(ctx, spec.Deployment.Name, metav1.GetOptions{})
	configMap, cmErr := s.kube.CoreV1().ConfigMaps(spec.Namespace).Get(ctx, spec.ConfigMap.Name, metav1.GetOptions{})

	deploymentGVK := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	configMapGVK := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	if depErr == nil {
		result.Checks = append(result.Checks, passed(CheckDeploymentExists, deploymentGVK, spec.Namespace, spec.Deployment.Name, "", "controller Deployment exists"))
	} else {
		result.Checks = append(result.Checks, objectReadCheck(CheckDeploymentExists, deploymentGVK, spec.Namespace, spec.Deployment.Name, depErr))
	}
	result.Checks = append(result.Checks, deploymentAvailableCheck(deploymentGVK, spec, deployment, depErr))
	if cmErr == nil {
		result.Checks = append(result.Checks, passed(CheckConfigMapExists, configMapGVK, spec.Namespace, spec.ConfigMap.Name, "", "platform ConfigMap exists"))
	} else {
		result.Checks = append(result.Checks, objectReadCheck(CheckConfigMapExists, configMapGVK, spec.Namespace, spec.ConfigMap.Name, cmErr))
	}

	if spec.Ownership != nil {
		if depErr == nil {
			result.Checks = append(result.Checks, checkOwner(spec.Ownership, deployment, deploymentGVK, spec.Namespace, spec.Deployment.Name, CheckDeploymentOwner))
		} else {
			result.Checks = append(result.Checks, failed(CheckDeploymentOwner, deploymentGVK, spec.Namespace, spec.Deployment.Name, "metadata.ownerReferences", "cannot check owner because Deployment could not be read"))
		}
		if cmErr == nil {
			result.Checks = append(result.Checks, checkOwner(spec.Ownership, configMap, configMapGVK, spec.Namespace, spec.ConfigMap.Name, CheckConfigMapOwner))
		} else {
			result.Checks = append(result.Checks, failed(CheckConfigMapOwner, configMapGVK, spec.Namespace, spec.ConfigMap.Name, "metadata.ownerReferences", "cannot check owner because ConfigMap could not be read"))
		}
	}

	container, containerErr := findContainer(deployment, depErr, spec.Deployment.ContainerName, false)
	if spec.Platform.ApplicationsNamespace == "" {
		spec.Platform.ApplicationsNamespace = spec.Namespace
	}
	envExpectations := make(map[string]string, len(spec.Deployment.Environment)+3)
	maps.Copy(envExpectations, spec.Deployment.Environment)
	envExpectations[defaultApplicationsEnv] = spec.Platform.ApplicationsNamespace
	if spec.Platform.MonitoringNamespace != "" {
		envExpectations[defaultMonitoringEnv] = spec.Platform.MonitoringNamespace
	}
	if spec.Platform.Type != "" {
		envExpectations[defaultPlatformTypeEnv] = spec.Platform.Type
	}
	envNames := make([]string, 0, len(envExpectations))
	for name := range envExpectations {
		envNames = append(envNames, name)
	}
	sort.Strings(envNames)
	for _, name := range envNames {
		value := envExpectations[name]
		result.Checks = append(result.Checks, envCheck(environmentCheckID(name), deploymentGVK, spec, container, containerErr, name, value))
	}

	result.Checks = append(result.Checks, imageCheck(CheckControllerImage, deploymentGVK, spec, container, containerErr, spec.Images.Controller, "spec.template.spec.containers[].image"))
	if spec.Images.InitContainer != "" {
		initContainer, initErr := findContainer(deployment, depErr, spec.Deployment.InitContainerName, true)
		result.Checks = append(result.Checks, imageCheck(CheckInitContainerImage, deploymentGVK, spec, initContainer, initErr, spec.Images.InitContainer, "spec.template.spec.initContainers[].image"))
	}
	result.Checks = append(result.Checks, relatedImagesCheck(deploymentGVK, spec, container, containerErr))

	key := spec.ConfigMap.PlatformVersionKey
	if key == "" {
		key = defaultPlatformVersionKey
	}
	result.Checks = append(result.Checks, platformVersionCheck(configMapGVK, spec, configMap, cmErr, key))

	result.Duration = time.Since(started)
	for _, item := range result.Checks {
		if item.Status != StatusPass {
			result.Message = "strict deployment fidelity did not pass"
			return result, fmt.Errorf("%w: deployment fidelity has failed checks", ErrRuntime)
		}
	}
	result.Status = StatusPass
	return result, nil
}

func deploymentAvailableCheck(gvk schema.GroupVersionKind, spec Spec, deployment *appsv1.Deployment, deploymentErr error) Check {
	field := "status"
	if deploymentErr != nil {
		return failed(CheckDeploymentAvailable, gvk, spec.Namespace, spec.Deployment.Name, field, "cannot check rollout because Deployment could not be read")
	}
	if deployment == nil {
		return failed(CheckDeploymentAvailable, gvk, spec.Namespace, spec.Deployment.Name, field, "controller Deployment was not returned")
	}

	var findings []string
	if deployment.DeletionTimestamp != nil {
		findings = append(findings, "Deployment is terminating")
	}

	desired := int32(1)
	if deployment.Spec.Replicas != nil {
		desired = *deployment.Spec.Replicas
	}
	if desired < 1 {
		findings = append(findings, fmt.Sprintf("spec.replicas is %d; want at least 1", desired))
	}
	if deployment.Status.ObservedGeneration < deployment.Generation {
		findings = append(findings, fmt.Sprintf("status.observedGeneration is %d; want at least metadata.generation %d", deployment.Status.ObservedGeneration, deployment.Generation))
	}

	counters := []struct {
		name  string
		value int32
		want  int32
	}{
		{name: "replicas", value: deployment.Status.Replicas, want: desired},
		{name: "updatedReplicas", value: deployment.Status.UpdatedReplicas, want: desired},
		{name: "readyReplicas", value: deployment.Status.ReadyReplicas, want: desired},
		{name: "availableReplicas", value: deployment.Status.AvailableReplicas, want: desired},
		{name: "unavailableReplicas", value: deployment.Status.UnavailableReplicas, want: 0},
	}
	for _, counter := range counters {
		if counter.value != counter.want {
			findings = append(findings, fmt.Sprintf("status.%s is %d; want %d", counter.name, counter.value, counter.want))
		}
	}
	for i := range deployment.Status.Conditions {
		condition := deployment.Status.Conditions[i]
		if condition.Type == appsv1.DeploymentProgressing && condition.Status == corev1.ConditionFalse && condition.Reason == "ProgressDeadlineExceeded" {
			findings = append(findings, "rollout exceeded its progress deadline")
			break
		}
	}

	if len(findings) > 0 {
		return failed(CheckDeploymentAvailable, gvk, spec.Namespace, spec.Deployment.Name, field, strings.Join(findings, "; "))
	}
	return passed(CheckDeploymentAvailable, gvk, spec.Namespace, spec.Deployment.Name, field, fmt.Sprintf("controller Deployment is fully rolled out with %d available replica(s)", desired))
}

func objectReadCheck(id string, gvk schema.GroupVersionKind, namespace string, name string, err error) Check {
	if apierrors.IsNotFound(err) {
		return failed(id, gvk, namespace, name, "", fmt.Sprintf("%s %s/%s was not found", gvk.Kind, namespace, name))
	}
	return errored(id, gvk, namespace, name, "", fmt.Sprintf("read %s %s/%s: %v", gvk.Kind, namespace, name, err))
}

func findContainer(deployment *appsv1.Deployment, deploymentErr error, name string, init bool) (*corev1.Container, error) {
	if deploymentErr != nil {
		return nil, deploymentErr
	}
	if deployment == nil {
		return nil, fmt.Errorf("%w: Deployment was not returned", ErrRuntime)
	}
	containers := deployment.Spec.Template.Spec.Containers
	if init {
		containers = deployment.Spec.Template.Spec.InitContainers
	}
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i], nil
		}
	}
	return nil, fmt.Errorf("container %q was not found", name)
}

func environmentCheckID(name string) string {
	switch name {
	case defaultApplicationsEnv:
		return CheckApplicationsNamespaceEnv
	case defaultMonitoringEnv:
		return CheckMonitoringNamespaceEnv
	case defaultPlatformTypeEnv:
		return CheckPlatformTypeEnv
	default:
		return "ENV_" + name
	}
}

func envCheck(id string, gvk schema.GroupVersionKind, spec Spec, container *corev1.Container, containerErr error, name string, expected string) Check {
	field := "spec.template.spec.containers[].env"
	if containerErr != nil {
		return failed(id, gvk, spec.Namespace, spec.Deployment.Name, field, fmt.Sprintf("inspect controller environment: %v", containerErr))
	}
	actual, found, err := literalEnv(container, name)
	if err != nil {
		return failed(id, gvk, spec.Namespace, spec.Deployment.Name, field, err.Error())
	}
	if !found {
		return failed(id, gvk, spec.Namespace, spec.Deployment.Name, field, fmt.Sprintf("container %q does not set %s", container.Name, name))
	}
	if actual != expected {
		return failed(id, gvk, spec.Namespace, spec.Deployment.Name, field, fmt.Sprintf("%s is %q; want %q", name, actual, expected))
	}
	return passed(id, gvk, spec.Namespace, spec.Deployment.Name, field, fmt.Sprintf("%s is %q", name, expected))
}

func imageCheck(id string, gvk schema.GroupVersionKind, spec Spec, container *corev1.Container, containerErr error, expected string, field string) Check {
	if containerErr != nil {
		return failed(id, gvk, spec.Namespace, spec.Deployment.Name, field, fmt.Sprintf("inspect deployed image: %v", containerErr))
	}
	if container.Image != expected {
		return failed(id, gvk, spec.Namespace, spec.Deployment.Name, field, fmt.Sprintf("container %q image is %q; want exact %q", container.Name, container.Image, expected))
	}
	return passed(id, gvk, spec.Namespace, spec.Deployment.Name, field, fmt.Sprintf("container %q image exactly matches %q", container.Name, expected))
}

func relatedImagesCheck(gvk schema.GroupVersionKind, spec Spec, container *corev1.Container, containerErr error) Check {
	field := "spec.template.spec.containers[].env"
	if containerErr != nil {
		return failed(CheckRelatedImageValues, gvk, spec.Namespace, spec.Deployment.Name, field, fmt.Sprintf("inspect related images: %v", containerErr))
	}
	relatedNames := make([]string, 0, len(spec.Images.Related))
	for name, expected := range spec.Images.Related {
		if expected == "" {
			continue
		}
		relatedNames = append(relatedNames, name)
	}
	sort.Strings(relatedNames)
	for _, name := range relatedNames {
		expected := spec.Images.Related[name]
		actual, found, err := literalEnv(container, name)
		if err != nil {
			return failed(CheckRelatedImageValues, gvk, spec.Namespace, spec.Deployment.Name, field, err.Error())
		}
		if !found {
			return failed(CheckRelatedImageValues, gvk, spec.Namespace, spec.Deployment.Name, field, fmt.Sprintf("container %q does not set related image %q", container.Name, name))
		}
		if actual != expected {
			return failed(CheckRelatedImageValues, gvk, spec.Namespace, spec.Deployment.Name, field, fmt.Sprintf("related image %q is %q; want exact %q", name, actual, expected))
		}
	}
	return passed(CheckRelatedImageValues, gvk, spec.Namespace, spec.Deployment.Name, field, fmt.Sprintf("all %d nonempty related image values match exactly", len(relatedNames)))
}

func platformVersionCheck(gvk schema.GroupVersionKind, spec Spec, configMap *corev1.ConfigMap, configMapErr error, key string) Check {
	field := "data." + key
	if configMapErr != nil {
		return failed(CheckPlatformVersion, gvk, spec.Namespace, spec.ConfigMap.Name, field, fmt.Sprintf("inspect platform ConfigMap: %v", configMapErr))
	}
	actual := configMap.Data[key]
	expected := normalizedVersion(spec.Platform.Version)
	if normalizedVersion(actual) != expected {
		return failed(CheckPlatformVersion, gvk, spec.Namespace, spec.ConfigMap.Name, field, fmt.Sprintf("platform version is %q; want normalized %q", actual, expected))
	}
	return passed(CheckPlatformVersion, gvk, spec.Namespace, spec.ConfigMap.Name, field, fmt.Sprintf("platform version is %q", expected))
}

func literalEnv(container *corev1.Container, name string) (string, bool, error) {
	matches := make([]corev1.EnvVar, 0, 1)
	for i := range container.Env {
		if container.Env[i].Name == name {
			matches = append(matches, container.Env[i])
		}
	}
	if len(matches) == 0 {
		return "", false, nil
	}
	if len(matches) > 1 {
		return "", false, fmt.Errorf("container %q sets %s %d times; want exactly one literal value", container.Name, name, len(matches))
	}
	if matches[0].ValueFrom != nil {
		return "", false, fmt.Errorf("container %q sets %s from valueFrom; want a literal value", container.Name, name)
	}
	return matches[0].Value, true, nil
}
