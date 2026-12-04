package module

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	platformapi "github.com/opendatahub-io/odh-platform-utilities/framework/api"
)

func (s *Service) validateCase(ctx context.Context, name string, spec Spec) (CaseResult, error) {
	started := time.Now()
	result := CaseResult{Name: name, Status: StatusFail}
	gvr, err := s.discoverModule(ctx, spec.GVK)
	if err != nil {
		result.Message = err.Error()
		result.Duration = time.Since(started)
		return result, err
	}
	if s.dynamic == nil {
		err = fmt.Errorf("%w: dynamic client is nil", ErrRuntime)
		result.Checks = append(result.Checks, errored(CheckModuleAPI, spec.GVK, "", spec.Name, "", err.Error()))
		result.Message = err.Error()
		result.Duration = time.Since(started)
		return result, err
	}
	obj, err := s.dynamic.Resource(gvr).Get(ctx, spec.Name, metav1.GetOptions{})
	if err != nil {
		message := fmt.Sprintf("read module %s: %v", spec.Name, err)
		result.Checks = append(result.Checks,
			errored(CheckModuleAPI, spec.GVK, "", spec.Name, "", message),
		)
		result.Message = message
		result.Duration = time.Since(started)
		return result, fmt.Errorf("%w: %s", ErrRuntime, message)
	}
	result.Checks = append(result.Checks, passed(CheckModuleAPI, spec.GVK, "", spec.Name, "", "module API is discoverable and the instance exists"))

	ready, readyFound := statusCondition(obj, string(platformapi.ConditionTypeReady))
	if readyFound && ready == "True" {
		result.Checks = append(result.Checks, passed(CheckReadyCondition, spec.GVK, "", spec.Name, "status.conditions", "Ready condition is True"))
	} else {
		result.Checks = append(result.Checks, failed(CheckReadyCondition, spec.GVK, "", spec.Name, "status.conditions", fmt.Sprintf("Ready condition is %q; want True", ready)))
	}

	provisioning, provisioningFound := statusCondition(obj, string(platformapi.ConditionTypeProvisioningSucceeded))
	if provisioningFound && provisioning == "True" {
		result.Checks = append(result.Checks, passed(CheckProvisioningSucceeded, spec.GVK, "", spec.Name, "status.conditions", "ProvisioningSucceeded condition is True"))
	} else {
		result.Checks = append(result.Checks, failed(CheckProvisioningSucceeded, spec.GVK, "", spec.Name, "status.conditions", fmt.Sprintf("ProvisioningSucceeded condition is %q; want True", provisioning)))
	}

	phase, found, phaseErr := unstructured.NestedString(obj.Object, "status", "phase")
	if phaseErr == nil && found && phase == string(spec.Platform.Phase) {
		result.Checks = append(result.Checks, passed(CheckPhase, spec.GVK, "", spec.Name, "status.phase", fmt.Sprintf("phase is %q", phase)))
	} else {
		result.Checks = append(result.Checks, failed(CheckPhase, spec.GVK, "", spec.Name, "status.phase", fmt.Sprintf("phase is %q; want %q", phase, spec.Platform.Phase)))
	}

	generation := obj.GetGeneration()
	observed, observedFound, observedErr := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	if observedErr == nil && observedFound && observed == generation {
		result.Checks = append(result.Checks, passed(CheckObservedGeneration, spec.GVK, "", spec.Name, "status.observedGeneration", fmt.Sprintf("observedGeneration is %d", observed)))
	} else {
		result.Checks = append(result.Checks, failed(CheckObservedGeneration, spec.GVK, "", spec.Name, "status.observedGeneration", fmt.Sprintf("observedGeneration is %d; want metadata.generation %d", observed, generation)))
	}

	actualRelease, releaseFound := statusRelease(obj, platformapi.ReleasePlatform)
	expected := expectedRelease(spec.Platform)
	_, actualVersionErr := parseVersion(actualRelease)
	_, expectedVersionErr := parseVersion(expected)
	if releaseFound && actualVersionErr == nil && expectedVersionErr == nil && versionsEqual(actualRelease, expected) {
		result.Checks = append(result.Checks, passed(CheckPlatformRelease, spec.GVK, "", spec.Name, "status.releases", fmt.Sprintf("platform release is %q", normalizedVersion(actualRelease))))
	} else {
		result.Checks = append(result.Checks, failed(CheckPlatformRelease, spec.GVK, "", spec.Name, "status.releases", fmt.Sprintf("platform release is %q; want %q", actualRelease, normalizedVersion(expected))))
	}

	result.Duration = time.Since(started)
	for _, item := range result.Checks {
		if item.Status != StatusPass {
			result.Message = "strict module contract validation did not pass"
			return result, fmt.Errorf("%w: case %s has failed checks", ErrRuntime, name)
		}
	}
	result.Status = StatusPass
	return result, nil
}

func checkOwner(expectation *OwnerExpectation, obj metav1.Object, gvk schema.GroupVersionKind, namespace string, name string, id string) Check {
	if expectation == nil {
		return Check{}
	}
	owner := metav1.GetControllerOf(obj)
	if owner == nil {
		return failed(id, gvk, namespace, name, "metadata.ownerReferences", "object has no controller owner reference")
	}
	if expectation.GVK != (schema.GroupVersionKind{}) {
		if owner.APIVersion != expectation.GVK.GroupVersion().String() || owner.Kind != expectation.GVK.Kind {
			return failed(id, gvk, namespace, name, "metadata.ownerReferences", fmt.Sprintf("owner is %s/%s; want %s", owner.APIVersion, owner.Kind, expectation.GVK))
		}
	}
	if expectation.APIVersion != "" && owner.APIVersion != expectation.APIVersion {
		return failed(id, gvk, namespace, name, "metadata.ownerReferences", fmt.Sprintf("owner apiVersion is %q; want %q", owner.APIVersion, expectation.APIVersion))
	}
	if expectation.Kind != "" && owner.Kind != expectation.Kind {
		return failed(id, gvk, namespace, name, "metadata.ownerReferences", fmt.Sprintf("owner kind is %q; want %q", owner.Kind, expectation.Kind))
	}
	if expectation.Name != "" && owner.Name != expectation.Name {
		return failed(id, gvk, namespace, name, "metadata.ownerReferences", fmt.Sprintf("owner name is %q; want %q", owner.Name, expectation.Name))
	}
	if expectation.UID != "" && owner.UID != expectation.UID {
		return failed(id, gvk, namespace, name, "metadata.ownerReferences", fmt.Sprintf("owner UID is %q; want %q", owner.UID, expectation.UID))
	}
	if expectation.Controller != nil && (owner.Controller == nil || *owner.Controller != *expectation.Controller) {
		return failed(id, gvk, namespace, name, "metadata.ownerReferences", fmt.Sprintf("owner controller is %v; want %v", boolValue(owner.Controller), *expectation.Controller))
	}
	return passed(id, gvk, namespace, name, "metadata.ownerReferences", "controller owner reference matches expectation")
}

func boolValue(value *bool) bool { return value != nil && *value }
