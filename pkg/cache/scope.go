package cache

import (
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

var (
	ErrNilObject          = errors.New("object must not be nil")
	ErrNilScheme          = errors.New("scheme must not be nil")
	ErrUnscoped           = errors.New("object must be scoped by namespaces, a label selector, or a field selector")
	ErrNoNamespaces       = errors.New("at least one namespace is required")
	ErrAllNamespaces      = errors.New("the empty namespace (all namespaces) is not allowed")
	ErrEmptyLabelSelector = errors.New("label selector must not be nil or empty")
	ErrEmptyFieldSelector = errors.New("field selector must not be nil or empty")

	// ErrDuplicateObject is detected by GVK, not Go type: controller-runtime
	// keeps a single cache per GVK, so a typed and an unstructured (or
	// metadata-only) entry for the same GVK would otherwise leave one of the
	// two scopes silently unused.
	ErrDuplicateObject = errors.New("object type added more than once")
)

// ScopeOption configures the cache.ByObject entry of a single object type.
type ScopeOption func(*scope)

type scope struct {
	byObject cache.ByObject
	errs     []error
}

// InNamespaces restricts the object's informer to the given namespaces. Use it
// only for types the operator handles in fixed namespaces; use
// WithLabelSelector for user namespaces.
func InNamespaces(namespaces ...string) ScopeOption {
	return func(s *scope) {
		if len(namespaces) == 0 {
			s.errs = append(s.errs, ErrNoNamespaces)

			return
		}

		if s.byObject.Namespaces == nil {
			s.byObject.Namespaces = make(map[string]cache.Config, len(namespaces))
		}

		for _, ns := range namespaces {
			if ns == cache.AllNamespaces {
				s.errs = append(s.errs, ErrAllNamespaces)

				continue
			}

			s.byObject.Namespaces[ns] = cache.Config{}
		}
	}
}

// WithLabelSelector restricts the object's informer to objects matching the
// selector.
func WithLabelSelector(selector labels.Selector) ScopeOption {
	return func(s *scope) {
		if selector == nil || selector.Empty() {
			s.errs = append(s.errs, ErrEmptyLabelSelector)

			return
		}

		s.byObject.Label = selector
	}
}

// WithFieldSelector restricts the object's informer to objects matching the
// field selector, e.g. metadata.name for a singleton.
func WithFieldSelector(selector fields.Selector) ScopeOption {
	return func(s *scope) {
		if selector == nil || selector.Empty() {
			s.errs = append(s.errs, ErrEmptyFieldSelector)

			return
		}

		s.byObject.Field = selector
	}
}

// WithTransform sets the object's cache transform, replacing DefaultTransform.
func WithTransform(transform toolscache.TransformFunc) ScopeOption {
	return func(s *scope) {
		s.byObject.Transform = transform
	}
}

// ByObjectBuilder builds a cache.Options.ByObject map in which every object
// type is explicitly scoped.
type ByObjectBuilder struct {
	objects []client.Object
	scopes  []scope
}

// NewByObjectBuilder returns an empty ByObjectBuilder.
func NewByObjectBuilder() *ByObjectBuilder {
	return &ByObjectBuilder{}
}

// Add registers the cache scope for an object type. At least one namespace,
// label, or field scope is required.
func (b *ByObjectBuilder) Add(obj client.Object, opts ...ScopeOption) *ByObjectBuilder {
	var s scope
	for _, opt := range opts {
		opt(&s)
	}

	b.objects = append(b.objects, obj)
	b.scopes = append(b.scopes, s)

	return b
}

// Build validates every scope and returns the ByObject map, or all validation
// errors joined. scheme resolves each object's GVK and must be the same scheme
// passed to cache.Options: controller-runtime keys its caches by GVK, so two
// entries for one GVK would leave one scope silently unused.
func (b *ByObjectBuilder) Build(scheme *runtime.Scheme) (map[client.Object]cache.ByObject, error) {
	if scheme == nil {
		return nil, ErrNilScheme
	}

	result := make(map[client.Object]cache.ByObject, len(b.objects))
	seen := make(map[schema.GroupVersionKind]struct{}, len(b.objects))

	var errs []error

	for i, obj := range b.objects {
		byObject, err := validateEntry(obj, &b.scopes[i], scheme, seen)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		result[obj] = byObject
	}

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	return result, nil
}

// validateEntry checks one builder entry and records its GVK in seen.
func validateEntry(
	obj client.Object,
	s *scope,
	scheme *runtime.Scheme,
	seen map[schema.GroupVersionKind]struct{},
) (cache.ByObject, error) {
	if obj == nil {
		return cache.ByObject{}, ErrNilObject
	}

	gvk, err := apiutil.GVKForObject(obj, scheme)
	if err != nil {
		return cache.ByObject{}, fmt.Errorf("%T: %w", obj, err)
	}

	if _, dup := seen[gvk]; dup {
		s.errs = append(s.errs, ErrDuplicateObject)
	}

	seen[gvk] = struct{}{}

	if len(s.byObject.Namespaces) == 0 && s.byObject.Label == nil && s.byObject.Field == nil {
		s.errs = append(s.errs, ErrUnscoped)
	}

	if len(s.errs) > 0 {
		return cache.ByObject{}, fmt.Errorf("%s: %w", formatGVK(gvk), errors.Join(s.errs...))
	}

	return s.byObject, nil
}

// formatGVK renders a GVK without the leading slash that
// schema.GroupVersionKind.String puts on core-group types.
func formatGVK(gvk schema.GroupVersionKind) string {
	if gvk.Group == "" {
		return gvk.Version + "/" + gvk.Kind
	}

	return gvk.Group + "/" + gvk.Version + "/" + gvk.Kind
}
