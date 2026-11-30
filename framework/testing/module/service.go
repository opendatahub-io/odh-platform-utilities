package module

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// ServiceOptions configures polling and cleanup. These options are separate
// from [RunOptions] because they are normally shared by every invocation in a
// process.
type ServiceOptions struct {
	PollInterval   time.Duration
	CleanupTimeout time.Duration
	RunID          func() (string, error)
}

// ServiceOption configures a Service.
type ServiceOption func(*ServiceOptions)

func WithPollInterval(value time.Duration) ServiceOption {
	return func(o *ServiceOptions) { o.PollInterval = value }
}

func WithCleanupTimeout(value time.Duration) ServiceOption {
	return func(o *ServiceOptions) { o.CleanupTimeout = value }
}

func WithRunIDGenerator(value func() (string, error)) ServiceOption {
	return func(o *ServiceOptions) { o.RunID = value }
}

func (o ServiceOptions) preset() ServiceOptions {
	if o.PollInterval <= 0 {
		o.PollInterval = DefaultPollInterval
	}
	if o.CleanupTimeout <= 0 {
		o.CleanupTimeout = DefaultCleanupTimeout
	}
	if o.RunID == nil {
		o.RunID = newRunID
	}
	return o
}

type discoveryWithContext interface {
	ServerResourcesForGroupVersionWithContext(ctx context.Context, groupVersion string) (*metav1.APIResourceList, error)
}

// Service runs the neutral TCK using standard Kubernetes clients.
type Service struct {
	discovery discovery.DiscoveryInterface
	dynamic   dynamic.Interface
	kube      kubernetes.Interface
	options   ServiceOptions
}

// NewService constructs a TCK service. No installer, definition, or tools
// package is required.
func NewService(
	discoveryClient discovery.DiscoveryInterface,
	dynamicClient dynamic.Interface,
	kubeClient kubernetes.Interface,
	opts ...ServiceOption,
) *Service {
	options := (ServiceOptions{}).preset()
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	options = options.preset()
	return &Service{discovery: discoveryClient, dynamic: dynamicClient, kube: kubeClient, options: options}
}

// Clients groups the Kubernetes clients required by the TCK service.
type Clients struct {
	Discovery discovery.DiscoveryInterface
	Dynamic   dynamic.Interface
	Kube      kubernetes.Interface
}

// NewServiceFromClients is a convenience constructor for adapters that already
// group their Kubernetes clients.
func NewServiceFromClients(clients Clients, opts ...ServiceOption) *Service {
	return NewService(clients.Discovery, clients.Dynamic, clients.Kube, opts...)
}

// Run is a convenience wrapper around Service.Run.
func Run(ctx context.Context, service *Service, spec Spec, options ...RunOptions) (Result, error) {
	if service == nil {
		return Result{}, fmt.Errorf("%w: service is nil", ErrInvalidOptions)
	}
	return service.Run(ctx, spec, options...)
}

// Run executes fidelity, baseline, and requested probes in that order. A
// supplied fixture is created exclusively for this invocation and is deleted
// with a UID precondition during bounded cleanup.
func (s *Service) Run(ctx context.Context, spec Spec, options ...RunOptions) (result Result, runErr error) {
	if s == nil {
		return Result{}, fmt.Errorf("%w: service is nil", ErrInvalidOptions)
	}
	if err := spec.Validate(); err != nil {
		return Result{}, err
	}
	if err := s.validateClients(true); err != nil {
		return Result{}, err
	}
	runOptions := RunOptions{}
	if len(options) > 1 {
		return Result{}, fmt.Errorf("%w: at most one RunOptions value is accepted", ErrInvalidOptions)
	}
	if len(options) == 1 {
		runOptions = options[0]
	}
	if err := runOptions.validate(spec); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	timeout := runOptions.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	result = Result{Namespace: spec.Namespace, Owned: spec.Fixture != nil, DiagnosticsDirectory: runOptions.DiagnosticsDirectory}
	result.Cases = make([]CaseResult, 0, len(runOptions.Probes)+2)
	if spec.Fixture != nil {
		if err := ValidateFixture(spec, spec.Fixture); err != nil {
			return result, err
		}
	}
	owned := &ownedInstance{fixture: spec.Fixture}
	defer func() {
		failedBeforeCleanup := runErr != nil || !result.Passed()
		if failedBeforeCleanup {
			s.collectDiagnostics(ctx, spec, result)
		}
		if owned.uid != "" {
			if err := s.cleanupOwned(ctx, owned); err != nil {
				runErr = errors.Join(runErr, err)
				if !failedBeforeCleanup {
					s.collectDiagnostics(ctx, spec, result)
				}
			}
		}
	}()

	gvr, err := s.discoverModule(ctx, spec.GVK)
	if err != nil {
		return result, err
	}
	owned.gvr = gvr

	runID, err := s.options.RunID()
	if err != nil {
		return result, fmt.Errorf("%w: generate run ID: %w", ErrRuntime, err)
	}
	result.RunID = runID

	if spec.Fixture != nil {
		if err := s.createOwned(ctx, owned, runID); err != nil {
			return result, err
		}
	}

	var fidelity CaseResult
	if spec.Fixture != nil {
		fidelity, err = s.pollCase(ctx, func() (CaseResult, error) {
			return s.deploymentFidelity(ctx, spec)
		})
	} else {
		fidelity, err = s.deploymentFidelity(ctx, spec)
	}
	result.Cases = append(result.Cases, fidelity)
	if err != nil {
		return result, err
	}

	var baseline CaseResult
	if spec.Fixture != nil {
		baseline, err = s.pollCase(ctx, func() (CaseResult, error) {
			return s.validateCase(ctx, CaseBaseline, spec)
		})
	} else {
		baseline, err = s.validateCase(ctx, CaseBaseline, spec)
	}
	result.Cases = append(result.Cases, baseline)
	if err != nil {
		return result, err
	}

	for _, probe := range runOptions.Probes {
		var caseResult CaseResult
		switch probe {
		case ProbeControllerRestart:
			caseResult, err = s.controllerRestart(ctx, spec)
		case ProbePlatformVersion:
			caseResult, err = s.platformVersion(ctx, spec, runOptions.ProbePlatformVersion, runOptions.PlatformVersionUpdater)
		case ProbeInstanceRecreate:
			caseResult, err = s.instanceRecreate(ctx, spec, owned, runID)
		default:
			err = fmt.Errorf("%w: unsupported probe %q", ErrInvalidOptions, probe)
		}
		result.Cases = append(result.Cases, caseResult)
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

// Validate runs only strict module contract validation and is useful to
// adapters that want to expose the neutral validator independently.
func (s *Service) Validate(ctx context.Context, spec Spec) (CaseResult, error) {
	if s == nil {
		err := fmt.Errorf("%w: service is nil", ErrInvalidOptions)
		return CaseResult{Name: CaseBaseline, Status: StatusFail, Message: err.Error()}, err
	}
	if err := spec.Validate(); err != nil {
		return CaseResult{Name: CaseBaseline, Status: StatusFail, Message: err.Error()}, err
	}
	if err := s.validateClients(false); err != nil {
		return CaseResult{Name: CaseBaseline, Status: StatusFail, Message: err.Error()}, err
	}
	if err := ctx.Err(); err != nil {
		return CaseResult{Name: CaseBaseline, Status: StatusFail, Message: err.Error()}, err
	}
	if _, err := s.discoverModule(ctx, spec.GVK); err != nil {
		return CaseResult{Name: CaseBaseline, Status: StatusFail, Message: err.Error()}, err
	}
	return s.validateCase(ctx, CaseBaseline, spec)
}

type ownedInstance struct {
	gvr     schema.GroupVersionResource
	fixture *unstructured.Unstructured
	uid     types.UID
}

func (s *Service) validateClients(requireKube bool) error {
	if s.discovery == nil {
		return fmt.Errorf("%w: discovery client is nil", ErrRuntime)
	}
	if _, ok := s.discovery.(discoveryWithContext); !ok {
		return fmt.Errorf("%w: discovery client does not support context-aware resource discovery", ErrInvalidOptions)
	}
	if s.dynamic == nil {
		return fmt.Errorf("%w: dynamic client is nil", ErrRuntime)
	}
	if requireKube && s.kube == nil {
		return fmt.Errorf("%w: Kubernetes client is nil", ErrRuntime)
	}
	if requireKube && s.options.RunID == nil {
		return fmt.Errorf("%w: run ID generator is nil", ErrInvalidOptions)
	}
	return nil
}

func (s *Service) discoverModule(ctx context.Context, gvk schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	if s.discovery == nil {
		return schema.GroupVersionResource{}, fmt.Errorf("%w: discovery client is nil", ErrRuntime)
	}
	contextual, ok := s.discovery.(discoveryWithContext)
	if !ok {
		return schema.GroupVersionResource{}, fmt.Errorf("%w: discovery client does not support context-aware resource discovery", ErrInvalidOptions)
	}
	resources, err := contextual.ServerResourcesForGroupVersionWithContext(ctx, gvk.GroupVersion().String())
	if err != nil {
		return schema.GroupVersionResource{}, fmt.Errorf("%w: discover module %s: %w", ErrRuntime, gvk, err)
	}
	gvr, err := GVRFromDiscovery(resources, gvk)
	if err != nil {
		return schema.GroupVersionResource{}, err
	}
	statusResource := gvr.Resource + "/status"
	for _, item := range resources.APIResources {
		if item.Name == statusResource {
			return gvr, nil
		}
	}
	return schema.GroupVersionResource{}, fmt.Errorf("%w: API %s does not advertise a /status endpoint for %q", ErrRuntime, gvk.GroupVersion(), gvr.Resource)
}

func (s *Service) createOwned(ctx context.Context, state *ownedInstance, runID string) error {
	object, err := PrepareOwnedFixture(state.fixture, runID)
	if err != nil {
		return err
	}
	if s.dynamic == nil {
		return fmt.Errorf("%w: dynamic client is nil", ErrRuntime)
	}
	created, err := s.dynamic.Resource(state.gvr).Create(ctx, object, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("%w: refusing to use existing module instance %q", ErrOwnership, object.GetName())
	}
	if err != nil {
		s.recoverOwnedUID(ctx, state, runID)
		return fmt.Errorf("%w: create test-owned module instance: %w", ErrRuntime, err)
	}
	if created.GetUID() == "" {
		s.recoverOwnedUID(ctx, state, runID)
		return fmt.Errorf("%w: created module instance did not receive a UID", ErrOwnership)
	}
	state.uid = created.GetUID()
	return nil
}

func (s *Service) recoverOwnedUID(parent context.Context, state *ownedInstance, runID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), s.options.CleanupTimeout)
	defer cancel()
	if s.dynamic == nil {
		return
	}
	for {
		current, err := s.dynamic.Resource(state.gvr).Get(ctx, state.fixture.GetName(), metav1.GetOptions{})
		if err == nil {
			if current.GetLabels()[RunIDLabel] != runID || current.GetAnnotations()[RunIDAnnotation] != runID {
				return
			}
			if current.GetUID() != "" {
				state.uid = current.GetUID()
				return
			}
		}
		if waitErr := waitInterval(ctx, s.options.PollInterval); waitErr != nil {
			return
		}
	}
}

func (s *Service) cleanupOwned(parent context.Context, state *ownedInstance) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), s.options.CleanupTimeout)
	defer cancel()
	return s.deleteAndWait(ctx, state.gvr, state.fixture.GetName(), state.uid)
}

func (s *Service) deleteAndWait(ctx context.Context, gvr schema.GroupVersionResource, name string, uid types.UID) error {
	resource := s.dynamic.Resource(gvr)
	err := resource.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: delete test-owned module instance: %w", ErrRuntime, err)
	}
	for {
		current, getErr := resource.Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(getErr):
			return nil
		case getErr != nil:
			return fmt.Errorf("%w: wait for test-owned module deletion: %w", ErrRuntime, getErr)
		case current.GetUID() != uid:
			return nil
		}
		timer := time.NewTimer(s.options.PollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w: wait for test-owned module deletion: %w", ErrRuntime, ctx.Err())
		case <-timer.C:
		}
	}
}

func (s *Service) pollCase(ctx context.Context, run func() (CaseResult, error)) (CaseResult, error) {
	var last CaseResult
	var lastErr error
	for {
		last, lastErr = run()
		if lastErr == nil {
			return last, nil
		}
		if err := ctx.Err(); err != nil {
			last.Message = appendWaitFailure(last.Message, err)
			return last, errors.Join(lastErr, err)
		}
		if err := waitInterval(ctx, s.options.PollInterval); err != nil {
			last.Message = appendWaitFailure(last.Message, err)
			return last, errors.Join(lastErr, err)
		}
	}
}

func appendWaitFailure(message string, err error) string {
	action := "stopped waiting"
	if errors.Is(err, context.DeadlineExceeded) {
		action = "timed out waiting"
	}
	return fmt.Sprintf("%s; %s for the case to pass: %v", message, action, err)
}

func newRunID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("read cryptographic randomness: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}

func expectedRelease(platform PlatformExpectations) string {
	if platform.Release != "" {
		return platform.Release
	}
	return platform.Version
}

func statusCondition(obj *unstructured.Unstructured, conditionType string) (string, bool) {
	conditions, found, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil || !found {
		return "", false
	}
	for _, value := range conditions {
		item, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if item["type"] == conditionType {
			status, _ := item["status"].(string)
			return status, true
		}
	}
	return "", false
}

func statusRelease(obj *unstructured.Unstructured, name string) (string, bool) {
	releases, found, err := unstructured.NestedSlice(obj.Object, "status", "releases")
	if err != nil || !found {
		return "", false
	}
	for _, value := range releases {
		item, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if item["name"] == name {
			version, _ := item["version"].(string)
			return version, true
		}
	}
	return "", false
}
