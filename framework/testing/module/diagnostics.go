package module

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"sigs.k8s.io/yaml"
)

const redactedDiagnosticValue = "[REDACTED]"

// collectDiagnostics is best effort and deliberately focused. It writes only
// sanitized copies of the module instance, controller Deployment/Pods, platform
// ConfigMap, and related Events. Secrets and raw controller logs are never
// listed, fetched, or written.
func (s *Service) collectDiagnostics(parent context.Context, spec Spec, result Result) {
	if strings.TrimSpace(result.DiagnosticsDirectory) == "" || s.kube == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), s.options.CleanupTimeout)
	defer cancel()
	if err := os.MkdirAll(result.DiagnosticsDirectory, 0o700); err != nil {
		return
	}
	var failures []string
	record := func(operation string, err error) {
		if err != nil {
			failures = append(failures, operation+": "+err.Error())
		}
	}
	write := func(name string, value any) {
		content, err := yaml.Marshal(sanitizeDiagnostic(value))
		if err != nil {
			record("encode "+name, err)
			return
		}
		record("write "+name, os.WriteFile(filepath.Join(result.DiagnosticsDirectory, name), content, 0o600))
	}

	if s.dynamic != nil {
		if gvr, err := s.discoverModule(ctx, spec.GVK); err != nil {
			record("discover module", err)
		} else {
			module, getErr := s.dynamic.Resource(gvr).Get(ctx, spec.Name, metav1.GetOptions{})
			if getErr != nil {
				record("read module", getErr)
			} else {
				write("module.yaml", module.Object)
			}
		}
	}

	deployment, err := s.kube.AppsV1().Deployments(spec.Namespace).Get(ctx, spec.Deployment.Name, metav1.GetOptions{})
	if err != nil {
		record("read controller Deployment", err)
	} else {
		write("deployment.yaml", deployment)
	}
	configMap, err := s.kube.CoreV1().ConfigMaps(spec.Namespace).Get(ctx, spec.ConfigMap.Name, metav1.GetOptions{})
	if err != nil {
		record("read platform ConfigMap", err)
	} else {
		write("configmap.yaml", configMap)
	}

	var pods []corev1.Pod
	if deployment != nil {
		selector, selectorErr := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
		if selectorErr != nil {
			record("build controller pod selector", selectorErr)
		} else {
			listed, listErr := s.kube.CoreV1().Pods(spec.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
			if listErr != nil {
				record("list controller Pods", listErr)
			} else {
				pods = listed.Items
				write("pods.yaml", listed)
			}
		}
	}

	relevant := map[string]struct{}{spec.Deployment.Name: {}, spec.ConfigMap.Name: {}, spec.Name: {}}
	for i := range pods {
		relevant[pods[i].Name] = struct{}{}
	}
	events, err := s.kube.CoreV1().Events(spec.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		record("list Events", err)
	} else {
		focused := &corev1.EventList{TypeMeta: events.TypeMeta, ListMeta: events.ListMeta}
		for i := range events.Items {
			if _, found := relevant[events.Items[i].InvolvedObject.Name]; found {
				focused.Items = append(focused.Items, events.Items[i])
			}
		}
		write("events.yaml", focused)
	}

	if len(failures) > 0 {
		sort.Strings(failures)
		_ = os.WriteFile(filepath.Join(result.DiagnosticsDirectory, "diagnostics-errors.txt"), []byte(strings.Join(failures, "\n")+"\n"), 0o600)
	}
}

func sanitizeDiagnostic(value any) any {
	switch object := value.(type) {
	case map[string]any:
		copied, ok := runtime.DeepCopyJSONValue(object).(map[string]any)
		if !ok {
			return redactedDiagnosticValue
		}
		redactMap(copied)
		return copied
	case *appsv1.Deployment:
		copied := object.DeepCopy()
		redactAnnotations(copied)
		redactContainers(copied.Spec.Template.Spec.InitContainers)
		redactContainers(copied.Spec.Template.Spec.Containers)
		return copied
	case *corev1.ConfigMap:
		copied := object.DeepCopy()
		redactAnnotations(copied)
		for key := range copied.Data {
			copied.Data[key] = redactedDiagnosticValue
		}
		for key := range copied.BinaryData {
			copied.BinaryData[key] = []byte(redactedDiagnosticValue)
		}
		return copied
	case *corev1.PodList:
		copied := object.DeepCopy()
		for i := range copied.Items {
			redactAnnotations(&copied.Items[i])
			redactContainers(copied.Items[i].Spec.InitContainers)
			redactContainers(copied.Items[i].Spec.Containers)
		}
		return copied
	case *corev1.EventList:
		copied := object.DeepCopy()
		for i := range copied.Items {
			redactAnnotations(&copied.Items[i])
		}
		return copied
	default:
		return value
	}
}

func redactAnnotations(object metav1.Object) {
	annotations := object.GetAnnotations()
	if len(annotations) == 0 {
		return
	}
	redacted := make(map[string]string, len(annotations))
	for key := range annotations {
		redacted[key] = redactedDiagnosticValue
	}
	object.SetAnnotations(redacted)
}

func redactContainers(containers []corev1.Container) {
	for i := range containers {
		for j := range containers[i].Env {
			if containers[i].Env[j].ValueFrom == nil && containers[i].Env[j].Value != "" {
				containers[i].Env[j].Value = redactedDiagnosticValue
			}
		}
	}
}

func redactMap(value map[string]any) {
	for key, item := range value {
		if sensitiveDiagnosticKey(key) {
			value[key] = redactedDiagnosticValue
			continue
		}
		if strings.EqualFold(key, "annotations") {
			if annotations, ok := item.(map[string]any); ok {
				for annotation := range annotations {
					annotations[annotation] = redactedDiagnosticValue
				}
			}
			continue
		}
		switch nested := item.(type) {
		case map[string]any:
			redactMap(nested)
		case []any:
			for i := range nested {
				if entry, ok := nested[i].(map[string]any); ok {
					redactMap(entry)
				}
			}
		}
	}
}

func sensitiveDiagnosticKey(key string) bool {
	normalized := strings.NewReplacer("-", "", "_", "", ".", "").Replace(strings.ToLower(key))
	for _, marker := range []string{"password", "passwd", "token", "secret", "credential", "apikey", "authorization", "privatekey"} {
		if strings.Contains(normalized, marker) {
			return true
		}
	}
	return false
}
