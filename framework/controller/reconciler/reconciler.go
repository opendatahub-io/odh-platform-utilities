package reconciler

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/opendatahub-io/odh-platform-utilities/framework/api"
	frameworkclient "github.com/opendatahub-io/odh-platform-utilities/framework/client"
	"github.com/opendatahub-io/odh-platform-utilities/framework/controller/actions"
	odherrors "github.com/opendatahub-io/odh-platform-utilities/framework/controller/actions/errors"
	"github.com/opendatahub-io/odh-platform-utilities/framework/controller/conditions"
	"github.com/opendatahub-io/odh-platform-utilities/framework/controller/types"
	"github.com/opendatahub-io/odh-platform-utilities/framework/resources"
	corev1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

const (
	DefaultFinalizerName             = "platform.opendatahub.io/finalizer"
	DefaultHappyCondition            = api.ConditionTypeReady
	DefaultProvisioningConditionType = api.ConditionTypeProvisioningSucceeded
	DefaultPhaseReady                = "Ready"
	DefaultPhaseNotReady             = "Not Ready"
	DefaultPreApplyRequeueAfter      = 30 * time.Second

	conditionReasonAdvisory = "Advisory"

	eventReasonReconcileError     = "ReconcileError"
	eventReasonProvisioningError  = "ProvisioningError"
	eventReasonProvisioningPaused = "ProvisioningPaused"
	eventReasonFinalizationError  = "FinalizationError"
	eventReasonFinalizationPaused = "FinalizationPaused"
	eventActionReconcile          = "Reconcile"
	eventActionProvisioning       = "Provisioning"
	eventActionFinalization       = "Finalization"
	provisioningErrorPrefix       = "Provisioning"
	finalizationErrorPrefix       = "Finalization"
)

type gvkInfo struct {
	owned bool
}

type manifestsBasePathProvider interface {
	GetManifestsBasePath() string
}

func getManifestsBasePath(mgr manager.Manager) string {
	if p, ok := mgr.(manifestsBasePathProvider); ok {
		return p.GetManifestsBasePath()
	}
	return ""
}

type chartsBasePathProvider interface {
	GetChartsBasePath() string
}

func getChartsBasePath(mgr manager.Manager) string {
	if p, ok := mgr.(chartsBasePathProvider); ok {
		return p.GetChartsBasePath()
	}
	return ""
}

// PreApplyFn is a callback invoked before actions in apply(). Returning true
// skips the action pipeline and creates a terminal pre-apply outcome.
type PreApplyFn func(ctx context.Context, rr *types.ReconciliationRequest) bool

// PostStatusFn is a callback invoked after conditions, phase, and
// ObservedGeneration have been computed but before the SSA status write. It
// can set custom status fields on rr.Instance based on the authoritative
// isHappy value.
// Note: when skipStatusConditionsFn is active, Phase, Conditions, and
// ObservedGeneration are reset after this hook runs.
type PostStatusFn func(ctx context.Context, rr *types.ReconciliationRequest, isHappy bool) error

type ReconcilerOpt func(*Reconciler)

// WithConditionAggregator sets the condition aggregator used to compute and
// maintain status conditions during reconciliation.
func WithConditionAggregator(aggregator *conditions.Aggregator) ReconcilerOpt {
	return func(reconciler *Reconciler) {
		reconciler.conditionsAggregator = aggregator
	}
}

// WithRelease sets the release information for the reconciler.
func WithRelease(release api.Release) ReconcilerOpt {
	return func(reconciler *Reconciler) {
		reconciler.Release = release
	}
}

// WithFinalizerName sets the finalizer name used by the reconciler.
func WithFinalizerName(name string) ReconcilerOpt {
	return func(reconciler *Reconciler) {
		reconciler.finalizerName = name
	}
}

// WithProvisioningConditionType sets the condition type used for provisioning status.
func WithProvisioningConditionType(conditionType api.ConditionType) ReconcilerOpt {
	return func(reconciler *Reconciler) {
		reconciler.provisioningConditionType = conditionType
	}
}

// WithPhaseNames sets the phase names used for ready and not-ready states.
func WithPhaseNames(ready, notReady string) ReconcilerOpt {
	return func(reconciler *Reconciler) {
		reconciler.phaseReady = ready
		reconciler.phaseNotReady = notReady
	}
}

// WithPreApplyFn sets a callback that runs before actions in apply(). If it
// returns true, the action pipeline is skipped and reconciliation is paused
// according to WithPreApplyRequeueAfter.
func WithPreApplyFn(fn PreApplyFn) ReconcilerOpt {
	return func(reconciler *Reconciler) {
		reconciler.preApplyFn = fn
	}
}

// WithPreApplyRequeueAfter sets the explicit requeue interval used when the
// pre-apply callback stops reconciliation. A non-positive duration disables
// the explicit schedule and uses normal controller-runtime error backoff.
func WithPreApplyRequeueAfter(d time.Duration) ReconcilerOpt {
	return func(reconciler *Reconciler) {
		reconciler.preApplyRequeueAfter = d
	}
}

// WithPreApplyFailedReason sets the reason string used when pre-apply stops reconciliation.
func WithPreApplyFailedReason(reason string) ReconcilerOpt {
	return func(reconciler *Reconciler) {
		reconciler.preApplyFailedReason = reason
	}
}

func withSkipStatusConditions(pred func() bool) ReconcilerOpt {
	return func(reconciler *Reconciler) {
		reconciler.skipStatusConditionsFn = pred
	}
}

// WithSkipConditionCleanup disables automatic stale condition cleanup after reconciliation.
func WithSkipConditionCleanup() ReconcilerOpt {
	return func(reconciler *Reconciler) {
		reconciler.skipConditionCleanup = true
	}
}

// WithPostStatusFn sets a callback that runs after conditions, phase, and
// ObservedGeneration are computed but before the SSA status write. The hook
// receives the final isHappy value and can modify any field on rr.Instance
// before it is written.
func WithPostStatusFn(fn PostStatusFn) ReconcilerOpt {
	return func(reconciler *Reconciler) {
		reconciler.postStatusFn = fn
	}
}

// WithDefaultRequeueAfter sets a fallback requeue interval used when reconciliation
// succeeds and no action requested a specific requeue via ActionError.
// Useful for controllers that must periodically poll state not backed by a
// Kubernetes watch.
func WithDefaultRequeueAfter(d time.Duration) ReconcilerOpt {
	return func(reconciler *Reconciler) {
		reconciler.defaultRequeueAfter = d
	}
}

// WithDynamicOwnership enables dynamic ownership mode for the reconciler.
func WithDynamicOwnership(opts ...DynamicOwnershipOption) ReconcilerOpt {
	return func(reconciler *Reconciler) {
		reconciler.dynamicOwnershipEnabled = true

		cfg := &dynamicOwnershipConfig{}
		for _, opt := range opts {
			opt(cfg)
		}
		for _, g := range cfg.excludeGVKs {
			reconciler.excludeFromDynamicOwnership[g] = struct{}{}
		}
	}
}

// withUnownableGVKs registers GVKs that must never receive a controller
// owner reference, independently of whether dynamic ownership is enabled.
// It populates both runtime sets: the unownable set consulted by
// shouldOwn ahead of static ownership, and the dynamic-ownership
// exclusion set, so the GVK is out of the dynamic machinery entirely.
func withUnownableGVKs(gvks ...schema.GroupVersionKind) ReconcilerOpt {
	return func(reconciler *Reconciler) {
		for _, g := range gvks {
			reconciler.excludeFromDynamicOwnership[g] = struct{}{}
			reconciler.unownableGVKs[g] = struct{}{}
		}
	}
}

// Reconciler provides generic reconciliation functionality for operator objects.
type Reconciler struct {
	Client          client.Client
	discoveryClient discovery.DiscoveryInterface
	dynamicClient   dynamic.Interface
	metadataClient  metadata.Interface

	Scheme            *runtime.Scheme
	Actions           []actions.Fn
	Finalizer         []actions.Fn
	Log               logr.Logger
	Controller        controller.Controller
	Recorder          events.EventRecorder
	Release           api.Release
	ManifestsBasePath string
	ChartsBasePath    string

	name                        string
	finalizerName               string
	provisioningConditionType   api.ConditionType
	preApplyFailedReason        string
	phaseReady                  string
	phaseNotReady               string
	preApplyFn                  PreApplyFn
	preApplyRequeueAfter        time.Duration
	postStatusFn                PostStatusFn
	instanceFactory             func() (api.PlatformObject, error)
	conditionsAggregator        *conditions.Aggregator
	gvks                        map[schema.GroupVersionKind]gvkInfo
	dynamicGvks                 sync.Map
	dynamicOwnershipEnabled     bool
	excludeFromDynamicOwnership map[schema.GroupVersionKind]struct{}
	unownableGVKs               map[schema.GroupVersionKind]struct{}
	skipConditionCleanup        bool
	skipStatusConditionsFn      func() bool
	defaultRequeueAfter         time.Duration
}

// NewReconciler creates a new reconciler for the given type.
func NewReconciler[T api.PlatformObject](
	mgr manager.Manager,
	name string,
	object T,
	opts ...ReconcilerOpt,
) (*Reconciler, error) {
	cc := Reconciler{
		name:                      name,
		finalizerName:             DefaultFinalizerName,
		provisioningConditionType: DefaultProvisioningConditionType,
		preApplyFailedReason:      "PreConditionFailed",
		preApplyRequeueAfter:      DefaultPreApplyRequeueAfter,
		phaseReady:                DefaultPhaseReady,
		phaseNotReady:             DefaultPhaseNotReady,
		instanceFactory: func() (api.PlatformObject, error) {
			t := reflect.TypeOf(object).Elem()
			res, ok := reflect.New(t).Interface().(T)
			if !ok {
				return res, fmt.Errorf("unable to construct instance of %v", t)
			}

			return res, nil
		},
		gvks:                        make(map[schema.GroupVersionKind]gvkInfo),
		excludeFromDynamicOwnership: make(map[schema.GroupVersionKind]struct{}),
		unownableGVKs: func() map[schema.GroupVersionKind]struct{} {
			m := make(map[schema.GroupVersionKind]struct{}, len(defaultUnownableGVKs))
			for _, g := range defaultUnownableGVKs {
				m[g] = struct{}{}
			}
			return m
		}(),
	}

	for _, opt := range opts {
		opt(&cc)
	}

	if cc.conditionsAggregator == nil {
		aggregator, err := conditions.NewAggregator(
			DefaultHappyCondition,
			conditions.Dependent(
				cc.provisioningConditionType,
				conditions.HealthyWhenTrue,
			),
		)
		if err != nil {
			return nil, fmt.Errorf("invalid conditions manager configuration: %w", err)
		}
		cc.conditionsAggregator = aggregator
	}
	discoveryCli, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		return nil, fmt.Errorf("unable to construct a Discovery client: %w", err)
	}
	dynamicCli, err := dynamic.NewForConfig(mgr.GetConfig())
	if err != nil {
		return nil, fmt.Errorf("unable to construct a Dynamic client: %w", err)
	}
	metadataCli, err := metadata.NewForConfig(mgr.GetConfig())
	if err != nil {
		return nil, fmt.Errorf("unable to construct a Metadata client: %w", err)
	}

	// Ensure cache coherence: if the manager's client is not already
	// the unstructured-wrapping client, wrap it so all Get/List go
	// through the same informer cache the watches populate.
	cl := mgr.GetClient()
	if _, ok := cl.(*frameworkclient.Client); !ok {
		cl = frameworkclient.New(cl)
	}

	cc.Client = cl
	cc.Scheme = mgr.GetScheme()
	cc.Log = ctrl.Log.WithName("controllers").WithName(name)
	cc.Recorder = mgr.GetEventRecorder(name)
	cc.ManifestsBasePath = getManifestsBasePath(mgr)
	cc.ChartsBasePath = getChartsBasePath(mgr)
	cc.dynamicClient = dynamicCli
	cc.metadataClient = metadataCli
	cc.discoveryClient = discoveryCli

	return &cc, nil
}

func (r *Reconciler) GetRelease() api.Release {
	return r.Release
}

func (r *Reconciler) GetLogger() logr.Logger {
	return r.Log
}

func (r *Reconciler) GetClient() client.Client {
	return r.Client
}

func (r *Reconciler) GetDiscoveryClient() discovery.DiscoveryInterface {
	return r.discoveryClient
}

func (r *Reconciler) GetDynamicClient() dynamic.Interface {
	return r.dynamicClient
}

func (r *Reconciler) GetMetadataClient() metadata.Interface {
	return r.metadataClient
}

func (r *Reconciler) AddOwnedType(gvk schema.GroupVersionKind) {
	r.gvks[gvk] = gvkInfo{
		owned: true,
	}
}

func (r *Reconciler) AddDynamicOwnedType(gvk schema.GroupVersionKind) {
	r.dynamicGvks.Store(gvk, struct{}{})
}

func (r *Reconciler) Owns(gvk schema.GroupVersionKind) bool {
	i, ok := r.gvks[gvk]
	if ok && i.owned {
		return true
	}
	_, ok = r.dynamicGvks.Load(gvk)
	return ok
}

func (r *Reconciler) IsDynamicOwnershipEnabled() bool {
	return r.dynamicOwnershipEnabled
}

func (r *Reconciler) IsExcludedFromDynamicOwnership(gvk schema.GroupVersionKind) bool {
	_, excluded := r.excludeFromDynamicOwnership[gvk]
	return excluded
}

// IsUnownableGVK reports whether the GVK must never receive a controller
// owner reference, whatever the ownership configuration. The set is seeded
// with the defaults (Namespace, CustomResourceDefinition) at construction
// and extended through WithUnownableGVKs. It is deliberately separate from
// the dynamic-ownership exclusion set: excluding a GVK from dynamic
// ownership does not un-own it (static Owns keeps its documented
// precedence), while declaring it unownable forbids ownership entirely.
func (r *Reconciler) IsUnownableGVK(gvk schema.GroupVersionKind) bool {
	_, unownable := r.unownableGVKs[gvk]
	return unownable
}

func (r *Reconciler) AddAction(action actions.Fn) {
	r.Actions = append(r.Actions, action)
}

func (r *Reconciler) AddFinalizer(action actions.Fn) {
	r.Finalizer = append(r.Finalizer, action)
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	l := log.FromContext(ctx)
	l.Info("reconcile")

	res, err := r.instanceFactory()
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.Client.Get(ctx, req.NamespacedName, res); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if err := resources.EnsureGroupVersionKind(r.Client.Scheme(), res); err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to set GVK to instance: %w", err)
	}

	switch {
	case !res.GetDeletionTimestamp().IsZero():
		return r.delete(ctx, res)
	default:
		return r.apply(ctx, res)
	}
}

func (r *Reconciler) newReconciliationRequest(res api.PlatformObject) types.ReconciliationRequest {
	return types.ReconciliationRequest{
		Client:            r.Client,
		Controller:        r,
		Instance:          res,
		Conditions:        conditions.NewManager(res, r.conditionsAggregator),
		Release:           r.Release,
		ManifestsBasePath: r.ManifestsBasePath,
		ChartsBasePath:    r.ChartsBasePath,

		Manifests: make([]types.ManifestInfo, 0),
	}
}

func (r *Reconciler) addFinalizer(ctx context.Context, res api.PlatformObject) error {
	if len(r.Finalizer) == 0 {
		return nil
	}

	if !controllerutil.AddFinalizer(res, r.finalizerName) {
		return nil
	}

	l := log.FromContext(ctx)
	l.Info("adding finalizer")

	if err := r.Client.Update(ctx, res); err != nil {
		return fmt.Errorf("failed to add finalizer %s to %s: %w", r.finalizerName, res.GetName(), err)
	}

	return nil
}

func (r *Reconciler) removeFinalizer(ctx context.Context, res api.PlatformObject) error {
	if !controllerutil.RemoveFinalizer(res, r.finalizerName) {
		return nil
	}

	l := log.FromContext(ctx)
	l.Info("removing finalizer")

	if err := r.Client.Update(ctx, res); err != nil {
		return fmt.Errorf("failed to remove finalizer %s from %s: %w", r.finalizerName, res.GetName(), err)
	}

	return nil
}

func (r *Reconciler) delete(ctx context.Context, res api.PlatformObject) (ctrl.Result, error) {
	rr := r.newReconciliationRequest(res)
	return r.deleteRequest(ctx, &rr)
}

func (r *Reconciler) deleteRequest(ctx context.Context, rr *types.ReconciliationRequest) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(rr.Instance, r.finalizerName) {
		return ctrl.Result{}, nil
	}

	l := log.FromContext(ctx)
	l.Info("delete")

	result := r.runActions(ctx, rr, r.Finalizer)
	reconcileResult, err := r.handleActionOutcome(ctx, rr.Instance, result, actionOutcomeConfig{
		eventAction:       eventActionFinalization,
		eventReasonError:  eventReasonFinalizationError,
		eventReasonPaused: eventReasonFinalizationPaused,
		errorPrefix:       finalizationErrorPrefix,
	})

	if err != nil || reconcileResult.RequeueAfter > 0 {
		return reconcileResult, err
	}

	if err := r.removeFinalizer(ctx, rr.Instance); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func (r *Reconciler) apply(ctx context.Context, res api.PlatformObject) (ctrl.Result, error) {
	rr := r.newReconciliationRequest(res)
	return r.applyRequest(ctx, &rr)
}

func (r *Reconciler) applyRequest(ctx context.Context, rr *types.ReconciliationRequest) (ctrl.Result, error) {
	l := log.FromContext(ctx)
	l.Info("apply")

	if err := r.addFinalizer(ctx, rr.Instance); err != nil {
		return ctrl.Result{}, err
	}

	rr.Conditions.Reset()

	shouldStop := false
	if r.preApplyFn != nil {
		shouldStop = r.preApplyFn(ctx, rr)
	}

	result := odherrors.ActionError{}

	if shouldStop {
		l.Info("Pre-apply check not met, stopping reconciliation")

		result = odherrors.NewActionError("pre-apply check not met").
			WithRequeueAfter(r.preApplyRequeueAfter)

		rr.Conditions.MarkFalse(
			r.provisioningConditionType,
			conditions.WithReason(r.preApplyFailedReason),
			conditions.WithMessage("pre-conditions not met, see status conditions for details"),
			conditions.WithObservedGeneration(rr.Instance.GetGeneration()),
		)
	} else {
		result = r.runActions(ctx, rr, r.Actions)

		switch result.Type() {
		case odherrors.ActionErrorTerminal, odherrors.ActionErrorNonBlocking:
			rr.Conditions.MarkFalse(
				r.provisioningConditionType,
				conditions.WithError(result),
				conditions.WithObservedGeneration(rr.Instance.GetGeneration()),
			)
		case odherrors.ActionErrorAdvisory:
			rr.Conditions.MarkTrue(
				r.provisioningConditionType,
				conditions.WithReason(conditionReasonAdvisory),
				conditions.WithMessage(result.Error()),
				conditions.WithObservedGeneration(rr.Instance.GetGeneration()),
			)
		default:
			rr.Conditions.MarkTrue(
				r.provisioningConditionType,
				conditions.WithObservedGeneration(rr.Instance.GetGeneration()),
			)
		}
	}

	if !r.skipConditionCleanup {
		rr.Conditions.CleanupStaleConditions()
	}

	is := rr.Instance.GetStatus()
	is.Phase = r.phaseNotReady

	rr.Conditions.RecomputeHappiness()

	rr.Conditions.Sort()

	isHappy := rr.Conditions.IsHappy()
	if isHappy {
		is.Phase = r.phaseReady
	}

	// Stamp the generation this reconcile processed. Phase and conditions
	// report readiness separately: a lagging ObservedGeneration means the
	// generation has not been processed yet, not that it is Not Ready.
	is.ObservedGeneration = rr.Instance.GetGeneration()

	if r.postStatusFn != nil {
		if err := r.postStatusFn(ctx, rr, isHappy); err != nil {
			return ctrl.Result{}, errors.Join(fmt.Errorf("post status hook: %w", err), result.Err())
		}
	}

	if r.skipStatusConditionsFn != nil && r.skipStatusConditionsFn() {
		is.Conditions = nil
		is.Phase = ""
		is.ObservedGeneration = 0
	}

	err := resources.ApplyStatus(
		ctx,
		r.Client,
		rr.Instance,
		client.FieldOwner(r.name),
		client.ForceOwnership,
	)

	if err != nil && !k8serr.IsNotFound(err) {
		reconcileErr := errors.Join(err, result.Err())
		r.Recorder.Eventf(
			rr.Instance,
			nil,
			corev1.EventTypeWarning,
			eventReasonReconcileError,
			eventActionReconcile,
			reconcileErr.Error(),
		)

		return ctrl.Result{}, fmt.Errorf("reconcile failed: %w", reconcileErr)
	}

	return r.handleActionOutcome(ctx, rr.Instance, result, actionOutcomeConfig{
		eventAction:         eventActionProvisioning,
		eventReasonError:    eventReasonProvisioningError,
		eventReasonPaused:   eventReasonProvisioningPaused,
		errorPrefix:         provisioningErrorPrefix,
		defaultRequeueAfter: r.defaultRequeueAfter,
	})
}
