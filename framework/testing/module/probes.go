package module

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
)

func (s *Service) controllerRestart(ctx context.Context, spec Spec) (CaseResult, error) {
	started := time.Now()
	result := CaseResult{Name: string(ProbeControllerRestart), Status: StatusFail}
	deployment, err := s.kube.AppsV1().Deployments(spec.Namespace).Get(ctx, spec.Deployment.Name, metav1.GetOptions{})
	if err != nil {
		return failedProbe(result, started, err)
	}
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return failedProbe(result, started, err)
	}
	pods, err := s.kube.CoreV1().Pods(spec.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return failedProbe(result, started, err)
	}
	candidates := selectedPods(selector, pods.Items)
	ownedCandidates := make([]corev1.Pod, 0, len(candidates))
	for i := range candidates {
		owned, ownershipErr := s.podBelongsToDeployment(ctx, &candidates[i], deployment)
		if ownershipErr != nil {
			return failedProbe(result, started, ownershipErr)
		}
		if owned {
			ownedCandidates = append(ownedCandidates, candidates[i])
		}
	}
	if len(ownedCandidates) == 0 {
		return failedProbe(result, started, errors.New("controller Deployment has no selectable owned Pod"))
	}
	existing := make(map[types.UID]struct{}, len(ownedCandidates))
	for i := range ownedCandidates {
		existing[ownedCandidates[i].UID] = struct{}{}
	}
	victim := ownedCandidates[0]
	grace := int64(0)
	uid := victim.UID
	if err := s.kube.CoreV1().Pods(spec.Namespace).Delete(ctx, victim.Name, metav1.DeleteOptions{GracePeriodSeconds: &grace, Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil {
		return failedProbe(result, started, err)
	}
	if err := s.waitForReplacementPod(ctx, spec.Namespace, selector, existing, deployment); err != nil {
		return failedProbe(result, started, err)
	}
	result, err = s.pollCase(ctx, func() (CaseResult, error) {
		return s.validateCase(ctx, string(ProbeControllerRestart), spec)
	})
	if err != nil {
		return result, err
	}
	result.Checks = append(result.Checks, passed(CheckControllerRestart, schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, spec.Namespace, spec.Deployment.Name, "spec.template", "controller Pod was replaced by an owned ready Pod"))
	result.Duration = time.Since(started)
	return result, nil
}

func selectedPods(selector labels.Selector, pods []corev1.Pod) []corev1.Pod {
	selected := make([]corev1.Pod, 0, len(pods))
	for i := range pods {
		if pods[i].DeletionTimestamp != nil || !selector.Matches(labels.Set(pods[i].Labels)) {
			continue
		}
		selected = append(selected, pods[i])
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].Name < selected[j].Name })
	return selected
}

func (s *Service) waitForReplacementPod(ctx context.Context, namespace string, selector labels.Selector, existing map[types.UID]struct{}, deployment *appsv1.Deployment) error {
	for {
		pods, err := s.kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
		if err != nil {
			return fmt.Errorf("%w: list replacement controller Pods: %w", ErrRuntime, err)
		}
		for i := range pods.Items {
			pod := pods.Items[i]
			if _, wasExisting := existing[pod.UID]; wasExisting || pod.DeletionTimestamp != nil || !podReady(pod) {
				continue
			}
			owned, ownershipErr := s.podBelongsToDeployment(ctx, &pod, deployment)
			if ownershipErr != nil {
				return ownershipErr
			}
			if owned {
				return nil
			}
		}
		if err := waitInterval(ctx, s.options.PollInterval); err != nil {
			return fmt.Errorf("%w: wait for replacement controller Pod: %w", ErrRuntime, err)
		}
	}
}

func (s *Service) podBelongsToDeployment(ctx context.Context, pod *corev1.Pod, deployment *appsv1.Deployment) (bool, error) {
	if pod == nil || deployment == nil {
		return false, nil
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil {
		return false, nil
	}
	if owner.Kind == "Deployment" {
		return owner.UID == deployment.UID && owner.Name == deployment.Name, nil
	}
	if owner.APIVersion != appsv1.SchemeGroupVersion.String() || owner.Kind != "ReplicaSet" {
		return false, nil
	}
	replicaSet, err := s.kube.AppsV1().ReplicaSets(pod.Namespace).Get(ctx, owner.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: read Pod owner ReplicaSet %s/%s: %w", ErrRuntime, pod.Namespace, owner.Name, err)
	}
	if owner.UID != replicaSet.UID {
		return false, nil
	}
	return metav1.IsControlledBy(replicaSet, deployment), nil
}

func podReady(pod corev1.Pod) bool {
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].Type == corev1.PodReady {
			return pod.Status.Conditions[i].Status == corev1.ConditionTrue
		}
	}
	return false
}

type platformVersionState struct {
	value   string
	present bool
}

func stateFromConfigMap(configMap *corev1.ConfigMap, key string) platformVersionState {
	value, present := configMap.Data[key]
	return platformVersionState{value: value, present: present}
}

func (s platformVersionState) equal(other platformVersionState) bool {
	return s.present == other.present && (!s.present || s.value == other.value)
}

func setState(configMap *corev1.ConfigMap, key string, state platformVersionState) {
	if state.present {
		if configMap.Data == nil {
			configMap.Data = map[string]string{}
		}
		configMap.Data[key] = state.value
		return
	}
	delete(configMap.Data, key)
}

func (s *Service) platformVersion(ctx context.Context, spec Spec, version string, updater PlatformVersionUpdater) (result CaseResult, runErr error) {
	started := time.Now()
	result = CaseResult{Name: string(ProbePlatformVersion), Status: StatusFail}
	key := spec.ConfigMap.PlatformVersionKey
	if key == "" {
		key = defaultPlatformVersionKey
	}
	probeVersion, err := parseVersion(version)
	if err != nil {
		result.Message = err.Error()
		result.Duration = time.Since(started)
		return result, fmt.Errorf("%w: probe version %q: %w", ErrInvalidOptions, version, err)
	}
	current, err := s.kube.CoreV1().ConfigMaps(spec.Namespace).Get(ctx, spec.ConfigMap.Name, metav1.GetOptions{})
	if err != nil {
		return failedProbe(result, started, err)
	}
	original := stateFromConfigMap(current, key)
	if updater != nil && !original.present {
		return failedProbe(result, started, fmt.Errorf("%w: PlatformVersionUpdater requires an existing platform version key", ErrInvalidOptions))
	}
	if original.present {
		if originalParsed, parseErr := parseVersion(original.value); parseErr == nil && originalParsed.String() == probeVersion.String() {
			return failedProbe(result, started, fmt.Errorf("%w: probe version %q must differ from current version", ErrInvalidOptions, version))
		}
	}
	probe := platformVersionState{value: probeVersion.String(), present: true}
	mutated := false
	restored := false
	change := func(changeCtx context.Context) error {
		if updater != nil {
			return updater(changeCtx, probe.value)
		}
		return s.changePlatformVersion(changeCtx, spec, current.UID, key, original, probe)
	}
	restore := func(restoreCtx context.Context) error {
		if updater != nil {
			return updater(restoreCtx, original.value)
		}
		return s.restorePlatformVersion(restoreCtx, spec, current.UID, key, original, probe)
	}
	defer func() {
		if !mutated || restored {
			return
		}
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.options.CleanupTimeout)
		defer cancel()
		if restoreErr := restore(restoreCtx); restoreErr != nil {
			runErr = errors.Join(runErr, restoreErr)
		}
	}()

	mutated = true
	if err := change(ctx); err != nil {
		return failedProbe(result, started, err)
	}

	changedSpec := spec
	changedSpec.Platform.Version = probe.value
	changedSpec.Platform.Release = probe.value
	changed, err := s.pollCase(ctx, func() (CaseResult, error) {
		return s.validateCase(ctx, "changed", changedSpec)
	})
	result.Checks = append(result.Checks, prefixChecks("changed", changed.Checks)...)
	if err != nil {
		result.Message = err.Error()
		result.Duration = time.Since(started)
		return result, err
	}

	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.options.CleanupTimeout)
	err = restore(restoreCtx)
	cancel()
	if err != nil {
		result.Message = err.Error()
		result.Duration = time.Since(started)
		return result, err
	}
	restored = true
	restoredCase, err := s.pollCase(ctx, func() (CaseResult, error) {
		return s.validateCase(ctx, "restored", spec)
	})
	result.Checks = append(result.Checks, prefixChecks("restored", restoredCase.Checks)...)
	result.Duration = time.Since(started)
	if err != nil {
		result.Message = err.Error()
		return result, err
	}
	result.Status = StatusPass
	return result, nil
}

func (s *Service) changePlatformVersion(ctx context.Context, spec Spec, uid types.UID, key string, original platformVersionState, probe platformVersionState) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		current, err := s.kube.CoreV1().ConfigMaps(spec.Namespace).Get(ctx, spec.ConfigMap.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if current.UID != uid {
			return fmt.Errorf("%w: refusing to mutate replacement ConfigMap", ErrOwnership)
		}
		if !stateFromConfigMap(current, key).equal(original) {
			return fmt.Errorf("%w: refusing to change ConfigMap because platform version changed concurrently", ErrOwnership)
		}
		setState(current, key, probe)
		_, err = s.kube.CoreV1().ConfigMaps(spec.Namespace).Update(ctx, current, metav1.UpdateOptions{})
		return err
	})
}

func (s *Service) restorePlatformVersion(ctx context.Context, spec Spec, uid types.UID, key string, original platformVersionState, probe platformVersionState) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		current, err := s.kube.CoreV1().ConfigMaps(spec.Namespace).Get(ctx, spec.ConfigMap.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if current.UID != uid {
			return fmt.Errorf("%w: refusing to restore replacement ConfigMap", ErrOwnership)
		}
		state := stateFromConfigMap(current, key)
		if state.equal(original) {
			return nil
		}
		if !state.equal(probe) {
			return fmt.Errorf("%w: refusing to overwrite concurrent ConfigMap update", ErrOwnership)
		}
		setState(current, key, original)
		_, err = s.kube.CoreV1().ConfigMaps(spec.Namespace).Update(ctx, current, metav1.UpdateOptions{})
		return err
	})
}

func prefixChecks(prefix string, checks []Check) []Check {
	result := make([]Check, 0, len(checks))
	for i := range checks {
		item := checks[i]
		item.ID = prefix + "/" + item.ID
		result = append(result, item)
	}
	return result
}

func (s *Service) instanceRecreate(ctx context.Context, spec Spec, state *ownedInstance, runID string) (CaseResult, error) {
	started := time.Now()
	result := CaseResult{Name: string(ProbeInstanceRecreate), Status: StatusFail}
	if state.fixture == nil || state.uid == "" {
		return failedProbe(result, started, fmt.Errorf("%w: instance recreation requires a test-owned instance", ErrInvalidOptions))
	}
	if err := s.deleteAndWait(ctx, state.gvr, state.fixture.GetName(), state.uid); err != nil {
		return failedProbe(result, started, err)
	}
	state.uid = ""
	if err := s.createOwned(ctx, state, runID); err != nil {
		return failedProbe(result, started, err)
	}
	ownershipCheck, ownershipErr := s.ownedInstanceCheck(ctx, spec, state, runID)
	if ownershipErr != nil {
		result.Checks = append(result.Checks, ownershipCheck)
		result.Message = ownershipErr.Error()
		result.Duration = time.Since(started)
		return result, ownershipErr
	}
	result, err := s.pollCase(ctx, func() (CaseResult, error) {
		return s.validateCase(ctx, string(ProbeInstanceRecreate), spec)
	})
	result.Checks = append(result.Checks, ownershipCheck)
	result.Duration = time.Since(started)
	return result, err
}

func (s *Service) ownedInstanceCheck(ctx context.Context, spec Spec, state *ownedInstance, runID string) (Check, error) {
	current, err := s.dynamic.Resource(state.gvr).Get(ctx, spec.Name, metav1.GetOptions{})
	if err != nil {
		message := fmt.Sprintf("read recreated module instance: %v", err)
		return errored(CheckInstanceOwnership, spec.GVK, "", spec.Name, "metadata", message), fmt.Errorf("%w: %s", ErrRuntime, message)
	}
	if current.GetUID() != state.uid {
		message := fmt.Sprintf("recreated instance UID is %q; want %q", current.GetUID(), state.uid)
		return failed(CheckInstanceOwnership, spec.GVK, "", spec.Name, "metadata.uid", message), fmt.Errorf("%w: %s", ErrOwnership, message)
	}
	if current.GetLabels()[RunIDLabel] != runID || current.GetAnnotations()[RunIDAnnotation] != runID {
		message := "recreated instance does not contain the expected TCK run markers"
		return failed(CheckInstanceOwnership, spec.GVK, "", spec.Name, "metadata.labels,metadata.annotations", message), fmt.Errorf("%w: %s", ErrOwnership, message)
	}
	return passed(CheckInstanceOwnership, spec.GVK, "", spec.Name, "metadata", "recreated instance UID and TCK run markers match this run"), nil
}

func failedProbe(result CaseResult, started time.Time, err error) (CaseResult, error) {
	result.Message = err.Error()
	result.Duration = time.Since(started)
	return result, fmt.Errorf("%w: %w", ErrRuntime, err)
}

func waitInterval(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
