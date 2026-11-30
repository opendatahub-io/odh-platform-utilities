package module

import (
	"fmt"
	"os"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	"github.com/opendatahub-io/odh-platform-utilities/framework/resources"
)

// LoadFixture decodes exactly one Kubernetes object from a YAML or JSON file.
// The package does not interpret or require any installer definition file.
func LoadFixture(path string) (*unstructured.Unstructured, error) {
	//nolint:gosec // the caller explicitly supplies the fixture path.
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: read fixture %s: %w", ErrFixture, path, err)
	}
	objects, err := resources.Decode(clientgoscheme.Codecs.UniversalDeserializer(), content)
	if err != nil {
		return nil, fmt.Errorf("%w: decode fixture %s: %w", ErrFixture, path, err)
	}
	if len(objects) != 1 {
		return nil, fmt.Errorf("%w: fixture %s must contain exactly one object, got %d", ErrFixture, path, len(objects))
	}
	return objects[0].DeepCopy(), nil
}

// ValidateFixture verifies that fixture identifies the cluster-scoped module
// singleton described by spec and contains no server-owned lifecycle fields.
func ValidateFixture(spec Spec, fixture *unstructured.Unstructured) error {
	if fixture == nil {
		return fmt.Errorf("%w: fixture is nil", ErrFixture)
	}
	if err := spec.Validate(); err != nil {
		return err
	}
	if fixture.GroupVersionKind() != spec.GVK {
		return fmt.Errorf("%w: fixture GVK %s does not match %s", ErrFixture, fixture.GroupVersionKind(), spec.GVK)
	}
	switch {
	case fixture.GetName() != spec.Name:
		return fmt.Errorf("%w: fixture name %q does not match %q", ErrFixture, fixture.GetName(), spec.Name)
	case fixture.GetNamespace() != "":
		return fmt.Errorf("%w: fixture must be cluster-scoped; namespace is %q", ErrFixture, fixture.GetNamespace())
	case strings.TrimSpace(fixture.GetGenerateName()) != "":
		return fmt.Errorf("%w: fixture must not set metadata.generateName", ErrFixture)
	case len(fixture.GetFinalizers()) != 0:
		return fmt.Errorf("%w: fixture must not set metadata.finalizers", ErrFixture)
	}
	return nil
}

// PrepareOwnedFixture returns a create-safe deep copy marked with a unique run
// identity. It never mutates the caller's fixture.
func PrepareOwnedFixture(fixture *unstructured.Unstructured, runID string) (*unstructured.Unstructured, error) {
	if fixture == nil {
		return nil, fmt.Errorf("%w: fixture is nil", ErrFixture)
	}
	if strings.TrimSpace(runID) == "" {
		return nil, fmt.Errorf("%w: run ID must not be blank", ErrFixture)
	}
	owned := fixture.DeepCopy()
	owned.SetUID("")
	owned.SetResourceVersion("")
	owned.SetGeneration(0)
	owned.SetCreationTimestamp(metav1.Time{})
	owned.SetDeletionTimestamp(nil)
	owned.SetDeletionGracePeriodSeconds(nil)
	owned.SetManagedFields(nil)
	owned.SetOwnerReferences(nil)
	owned.SetFinalizers(nil)
	unstructured.RemoveNestedField(owned.Object, "status")

	labels := owned.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[RunIDLabel] = runID
	owned.SetLabels(labels)
	annotations := owned.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[RunIDAnnotation] = runID
	owned.SetAnnotations(annotations)
	return owned, nil
}

// GVRFromDiscovery resolves a module GVK and rejects namespaced resources.
// It is exported for adapters that need to inspect the neutral discovery
// result before invoking the full service.
func GVRFromDiscovery(resources *metav1.APIResourceList, gvk schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	if resources == nil {
		return schema.GroupVersionResource{}, fmt.Errorf("%w: discovery returned no resources for %s", ErrRuntime, gvk.GroupVersion())
	}
	if resources.GroupVersion != gvk.GroupVersion().String() {
		return schema.GroupVersionResource{}, fmt.Errorf("%w: discovery returned %s; want %s", ErrRuntime, resources.GroupVersion, gvk.GroupVersion())
	}
	for _, item := range resources.APIResources {
		if item.Kind != gvk.Kind || item.Name == "" || strings.Contains(item.Name, "/") {
			continue
		}
		if item.Namespaced {
			return schema.GroupVersionResource{}, fmt.Errorf("%w: module GVK %s is namespaced", ErrInvalidSpec, gvk)
		}
		return gvk.GroupVersion().WithResource(item.Name), nil
	}
	return schema.GroupVersionResource{}, fmt.Errorf("%w: no cluster-scoped resource for module GVK %s", ErrRuntime, gvk)
}
