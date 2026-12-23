package modelconfig

import (
	"fmt"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	"github.com/giantswarm/model-manager/internal/backend"
)

var (
	vertexProject  = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	vertexLocation = regexp.MustCompile(`^(global|us|eu|[a-z]+-[a-z]+[0-9]+)$`)
)

// vertexBlock is the spec block that keeps the Google project and location of
// a Vertex AI provider, "" for any other provider.
func vertexBlock(provider string) string {
	if block := settingsBlocks[strings.ToLower(provider)]; block.Vertex {
		return block.Key
	}
	return ""
}

// vertexFields reads the Google project and location of a Vertex AI model.
func vertexFields(object *unstructured.Unstructured) (project, location string) {
	block := vertexBlock(provider(object))
	if block == "" {
		return "", ""
	}
	project, _, _ = unstructured.NestedString(object.Object, "spec", block, "projectID")
	location, _, _ = unstructured.NestedString(object.Object, "spec", block, "location")
	return project, location
}

// requireVertex refuses a new Vertex AI model without a project or location.
func requireVertex(object *unstructured.Unstructured) error {
	if vertexBlock(provider(object)) == "" {
		return nil
	}
	project, location := vertexFields(object)
	if project == "" || location == "" {
		return fmt.Errorf("%w: a Vertex AI model requires projectID and location", backend.ErrInvalid)
	}
	return nil
}

// applyVertexChanges writes the Google project and location changes sends. Only a value
// sent is checked, so a stored one this check does not know never blocks
// another change. A Google service account key names its project and kagent
// refuses a model whose project is another, so the project of a model with a
// stored key changes only together with its credential. Naming the stored
// Secret again says that it holds a key of the new project now.
func applyVertexChanges(object *unstructured.Unstructured, changes ModelChanges) error {
	block := vertexBlock(provider(object))
	if block == "" {
		if ptr.Deref(changes.ProjectID, "") != "" || ptr.Deref(changes.Location, "") != "" {
			return fmt.Errorf("%w: projectID and location are for Vertex AI providers", backend.ErrInvalid)
		}
		return nil
	}
	stored, _ := vertexFields(object)
	if changes.ProjectID != nil && stored != "" && *changes.ProjectID != stored && changes.Credential == nil && secretRef(object).Name != "" {
		return fmt.Errorf("%w: the stored key belongs to another Google project: give credential, a key of the new project, together with projectID", backend.ErrInvalid)
	}
	for _, field := range []struct {
		name, what string
		sent       *string
		valid      *regexp.Regexp
	}{
		{"projectID", "Google project ID", changes.ProjectID, vertexProject},
		{"location", "Google location", changes.Location, vertexLocation},
	} {
		if field.sent == nil {
			continue
		}
		if !field.valid.MatchString(*field.sent) {
			return fmt.Errorf("%w: %s %q is not a valid %s", backend.ErrInvalid, field.name, *field.sent, field.what)
		}
		if err := unstructured.SetNestedField(object.Object, *field.sent, "spec", block, field.name); err != nil {
			return err
		}
	}
	return nil
}
