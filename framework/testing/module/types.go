package module

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/blang/semver/v4"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// Sentinel errors classify failures without requiring callers to match error
// messages.
var (
	ErrInvalidSpec    = errors.New("invalid module TCK specification")
	ErrInvalidOptions = errors.New("invalid module TCK options")
	ErrFixture        = errors.New("invalid module TCK fixture")
	ErrOwnership      = errors.New("module TCK ownership violation")
	ErrRuntime        = errors.New("module TCK runtime failure")
)

// Probe identifies an optional disruptive or mutating case.
type Probe string

const (
	ProbeControllerRestart Probe = "controller-restart"
	ProbePlatformVersion   Probe = "platform-version"
	ProbeInstanceRecreate  Probe = "instance-recreate"
)

const (
	CaseDeploymentFidelity = "deployment-fidelity"
	CaseBaseline           = "baseline"
	StatusPass             = "pass"
	StatusFail             = "fail"
	StatusError            = "error"
)

// Stable labels used on test-created module instances.
const (
	RunIDLabel      = "platform.opendatahub.io/tck-run"
	RunIDAnnotation = "platform.opendatahub.io/tck-run-id"
)

const (
	defaultPlatformVersionKey = "platformVersion"
	defaultApplicationsEnv    = "APPLICATIONS_NAMESPACE"
	defaultMonitoringEnv      = "MONITORING_NAMESPACE"
	defaultPlatformTypeEnv    = "ODH_MODULE_OPERATOR_PLATFORM_TYPE"
)

// Check identifiers are stable and suitable for machine-readable reports.
const (
	CheckModuleAPI                = "MODULE_API"
	CheckReadyCondition           = "READY_CONDITION"
	CheckProvisioningSucceeded    = "PROVISIONING_SUCCEEDED_CONDITION"
	CheckPhase                    = "PHASE"
	CheckObservedGeneration       = "OBSERVED_GENERATION"
	CheckPlatformRelease          = "PLATFORM_RELEASE"
	CheckDeploymentExists         = "DEPLOYMENT_EXISTS"
	CheckDeploymentAvailable      = "DEPLOYMENT_AVAILABLE"
	CheckConfigMapExists          = "CONFIGMAP_EXISTS"
	CheckDeploymentOwner          = "DEPLOYMENT_OWNER"
	CheckConfigMapOwner           = "CONFIGMAP_OWNER"
	CheckApplicationsNamespaceEnv = "APPLICATIONS_NAMESPACE"
	CheckMonitoringNamespaceEnv   = "MONITORING_NAMESPACE"
	CheckPlatformTypeEnv          = "PLATFORM_TYPE"
	CheckControllerImage          = "CONTROLLER_IMAGE"
	CheckInitContainerImage       = "INIT_CONTAINER_IMAGE"
	CheckRelatedImageValues       = "RELATED_IMAGE_VALUES"
	CheckPlatformVersion          = "PLATFORM_VERSION"
	CheckControllerRestart        = "CONTROLLER_RESTART"
	CheckInstanceOwnership        = "INSTANCE_OWNERSHIP"
)

// Spec describes the deployed module without referring to an installer or a
// platform-module definition.
type Spec struct {
	// GVK and Name identify the cluster-scoped singleton module instance.
	GVK  schema.GroupVersionKind
	Name string

	// Namespace is where the controller Deployment and platform ConfigMap live.
	Namespace  string
	Deployment DeploymentSpec
	ConfigMap  ConfigMapSpec
	Platform   PlatformExpectations
	Images     ImageExpectations

	// Ownership enables exact owner-reference checks on the Deployment and
	// ConfigMap. It is intentionally optional for modules whose deployment
	// ownership is established by another mechanism.
	Ownership *OwnerExpectation

	// Fixture enables test-owned instance mode. The fixture must identify the
	// same cluster-scoped singleton as GVK/Name.
	Fixture *unstructured.Unstructured
}

// DeploymentSpec identifies the controller workload and expected context.
type DeploymentSpec struct {
	Name string

	// ContainerName is the controller container whose env and image are checked.
	ContainerName string
	// InitContainerName is optional. When set, Images.InitContainer is checked
	// against the named init container.
	InitContainerName string

	// Environment contains additional literal environment variables that must
	// be present with exactly these values. ValueFrom references do not satisfy
	// an expectation.
	Environment map[string]string
}

// ConfigMapSpec identifies the platform ConfigMap and its version key.
type ConfigMapSpec struct {
	Name               string
	PlatformVersionKey string
}

// Phase is the expected top-level module lifecycle phase.
type Phase string

const PhaseReady Phase = "Ready"

// PlatformExpectations contains values used by both the module status contract
// and deployment fidelity checks. Version is the expected platform ConfigMap
// value; Release is the expected status.releases entry named "platform". If
// Release is empty, Version is used for the status release expectation too.
type PlatformExpectations struct {
	Phase                 Phase
	Version               string
	Release               string
	Type                  string
	MonitoringNamespace   string
	ApplicationsNamespace string
}

// ImageExpectations contains exact deployed image and related-image values.
type ImageExpectations struct {
	Controller    string
	InitContainer string
	// Related contains exact environment values keyed by variable name. Empty
	// values are optional and are not checked for presence in the Deployment.
	Related map[string]string
}

// OwnerExpectation describes the controller owner reference expected on the
// Deployment and ConfigMap. Empty fields are ignored, so callers may assert
// only a GVK, name, UID, or controller bit as appropriate.
type OwnerExpectation struct {
	GVK        schema.GroupVersionKind
	APIVersion string
	Kind       string
	Name       string
	UID        types.UID
	Controller *bool
}

// PlatformVersionUpdater changes the authoritative platform version and waits
// for the caller's deployment/orchestrator to propagate it. It is used by the
// platform-version probe when the platform ConfigMap is owned by an
// orchestrator and must not be mutated directly by the TCK.
//
// The callback owns synchronization with the authoritative source. It must
// avoid overwriting a newer concurrent version and must implement any rollback
// behavior required by the deployment mechanism.
type PlatformVersionUpdater func(context.Context, string) error

// RunOptions controls one TCK invocation. A zero Timeout uses DefaultTimeout.
type RunOptions struct {
	Timeout                     time.Duration
	ProbePlatformVersion        string
	PlatformVersionUpdater      PlatformVersionUpdater
	Probes                      []Probe
	AllowExistingInstanceProbes bool
	DiagnosticsDirectory        string
}

const (
	DefaultTimeout        = 5 * time.Minute
	DefaultPollInterval   = 2 * time.Second
	DefaultCleanupTimeout = 30 * time.Second
)

func (o RunOptions) validate(spec Spec) error {
	if o.Timeout < 0 {
		return fmt.Errorf("%w: timeout must not be negative", ErrInvalidOptions)
	}
	seen := make(map[Probe]struct{}, len(o.Probes))
	hasVersion := false
	for _, probe := range o.Probes {
		switch probe {
		case ProbeControllerRestart, ProbePlatformVersion:
			if probe == ProbePlatformVersion {
				hasVersion = true
			}
		case ProbeInstanceRecreate:
			if spec.Fixture == nil {
				return fmt.Errorf("%w: %s requires a test-owned fixture", ErrInvalidOptions, probe)
			}
		default:
			return fmt.Errorf("%w: unsupported probe %q", ErrInvalidOptions, probe)
		}
		if _, found := seen[probe]; found {
			return fmt.Errorf("%w: probe %q may be requested only once", ErrInvalidOptions, probe)
		}
		seen[probe] = struct{}{}
	}
	if spec.Fixture == nil && len(o.Probes) > 0 && !o.AllowExistingInstanceProbes {
		return fmt.Errorf("%w: probes against an existing instance require AllowExistingInstanceProbes", ErrInvalidOptions)
	}
	if hasVersion && strings.TrimSpace(o.ProbePlatformVersion) == "" {
		return fmt.Errorf("%w: platform-version probe requires ProbePlatformVersion", ErrInvalidOptions)
	}
	if !hasVersion && strings.TrimSpace(o.ProbePlatformVersion) != "" {
		return fmt.Errorf("%w: ProbePlatformVersion requires the platform-version probe", ErrInvalidOptions)
	}
	if !hasVersion && o.PlatformVersionUpdater != nil {
		return fmt.Errorf("%w: PlatformVersionUpdater requires the platform-version probe", ErrInvalidOptions)
	}
	if hasVersion {
		if _, err := parseVersion(o.ProbePlatformVersion); err != nil {
			return fmt.Errorf("%w: probe platform version %q: %w", ErrInvalidOptions, o.ProbePlatformVersion, err)
		}
	}
	return nil
}

// Validate checks required identity, deployment, platform, and image inputs
// without contacting a cluster.
func (s Spec) Validate() error {
	switch {
	case s.GVK.Group == "" || s.GVK.Version == "" || s.GVK.Kind == "":
		return fmt.Errorf("%w: GVK must include group, version, and kind", ErrInvalidSpec)
	case s.Name == "":
		return fmt.Errorf("%w: module name is required", ErrInvalidSpec)
	case s.Namespace == "":
		return fmt.Errorf("%w: namespace is required", ErrInvalidSpec)
	case s.Deployment.Name == "":
		return fmt.Errorf("%w: deployment name is required", ErrInvalidSpec)
	case s.Deployment.ContainerName == "":
		return fmt.Errorf("%w: deployment container name is required", ErrInvalidSpec)
	case s.ConfigMap.Name == "":
		return fmt.Errorf("%w: ConfigMap name is required", ErrInvalidSpec)
	case s.Images.Controller == "":
		return fmt.Errorf("%w: controller image expectation is required", ErrInvalidSpec)
	case s.Platform.Phase == "":
		return fmt.Errorf("%w: expected platform phase is required", ErrInvalidSpec)
	case s.Platform.Version == "":
		return fmt.Errorf("%w: expected platform version is required", ErrInvalidSpec)
	}
	if _, err := parseVersion(s.Platform.Version); err != nil {
		return fmt.Errorf("%w: expected platform version %q: %w", ErrInvalidSpec, s.Platform.Version, err)
	}
	if s.Platform.Release != "" {
		if _, err := parseVersion(s.Platform.Release); err != nil {
			return fmt.Errorf("%w: expected platform release %q: %w", ErrInvalidSpec, s.Platform.Release, err)
		}
	}
	for name := range s.Images.Related {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("%w: related image environment name must not be blank", ErrInvalidSpec)
		}
	}
	if s.Deployment.InitContainerName == "" && s.Images.InitContainer != "" {
		return fmt.Errorf("%w: init container image requires an init container name", ErrInvalidSpec)
	}
	return nil
}

func parseVersion(value string) (semver.Version, error) {
	return semver.ParseTolerant(strings.TrimSpace(value))
}

func normalizedVersion(value string) string {
	parsed, err := parseVersion(value)
	if err != nil {
		return value
	}
	return parsed.String()
}

func versionsEqual(left string, right string) bool {
	leftVersion, leftErr := parseVersion(left)
	rightVersion, rightErr := parseVersion(right)
	return leftErr == nil && rightErr == nil && leftVersion.String() == rightVersion.String()
}

// Check is one strict validator observation.
type Check struct {
	ID        string
	Status    string
	GVK       schema.GroupVersionKind
	Namespace string
	Name      string
	Field     string
	Message   string
}

// CaseResult is one ordered TCK case.
type CaseResult struct {
	Name     string
	Status   string
	Checks   []Check
	Message  string
	Duration time.Duration
}

func (r CaseResult) Passed() bool { return r.Status == StatusPass }

// Result is the complete structured TCK result.
type Result struct {
	RunID                string
	Namespace            string
	Owned                bool
	Cases                []CaseResult
	DiagnosticsDirectory string
}

func (r Result) Passed() bool {
	if len(r.Cases) == 0 {
		return false
	}
	for i := range r.Cases {
		if !r.Cases[i].Passed() {
			return false
		}
	}
	return true
}

func check(status string, id string, gvk schema.GroupVersionKind, namespace string, name string, field string, message string) Check {
	return Check{ID: id, Status: status, GVK: gvk, Namespace: namespace, Name: name, Field: field, Message: message}
}

func passed(id string, gvk schema.GroupVersionKind, namespace string, name string, field string, message string) Check {
	return check(StatusPass, id, gvk, namespace, name, field, message)
}

func failed(id string, gvk schema.GroupVersionKind, namespace string, name string, field string, message string) Check {
	return check(StatusFail, id, gvk, namespace, name, field, message)
}

func errored(id string, gvk schema.GroupVersionKind, namespace string, name string, field string, message string) Check {
	return check(StatusError, id, gvk, namespace, name, field, message)
}
