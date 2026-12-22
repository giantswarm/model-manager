package modelconfig

import (
	"fmt"
	"regexp"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	"github.com/giantswarm/model-manager/internal/backend"
)

var (
	vertexProject  = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	vertexLocation = regexp.MustCompile(`^(global|us|eu|[a-z]+-[a-z]+[0-9]+)$`)
)

// vertexBlocks are the spec blocks that keep the Google project and location
// of the Vertex AI providers.
var vertexBlocks = map[string]string{
	"AnthropicVertexAI": "anthropicVertexAI",
	"GeminiVertexAI":    "geminiVertexAI",
}

// vertex reads the Google project and location of a Vertex AI model.
func vertex(object *unstructured.Unstructured) (project, location string) {
	block, ok := vertexBlocks[provider(object)]
	if !ok {
		return "", ""
	}
	project, _, _ = unstructured.NestedString(object.Object, "spec", block, "projectID")
	location, _, _ = unstructured.NestedString(object.Object, "spec", block, "location")
	return project, location
}

// setVertex writes the Google project and location changes sends. A Vertex AI
// model needs both. Only a value sent is checked, so a stored one this check
// does not know never blocks changing the other.
func setVertex(object *unstructured.Unstructured, changes ModelChanges) error {
	block, ok := vertexBlocks[provider(object)]
	if !ok {
		if ptr.Deref(changes.ProjectID, "") != "" || ptr.Deref(changes.Location, "") != "" {
			return fmt.Errorf("%w: projectID and location are for Vertex AI providers", backend.ErrInvalid)
		}
		return nil
	}
	project, location := vertex(object)
	for _, field := range []struct {
		name, what, stored string
		sent               *string
		valid              *regexp.Regexp
	}{
		{"projectID", "Google project ID", project, changes.ProjectID, vertexProject},
		{"location", "Google location", location, changes.Location, vertexLocation},
	} {
		value := ptr.Deref(field.sent, field.stored)
		if value == "" {
			return fmt.Errorf("%w: a Vertex AI model requires %s", backend.ErrInvalid, field.name)
		}
		if field.sent == nil {
			continue
		}
		if !field.valid.MatchString(value) {
			return fmt.Errorf("%w: %s %q is not a valid %s", backend.ErrInvalid, field.name, value, field.what)
		}
		if err := unstructured.SetNestedField(object.Object, value, "spec", block, field.name); err != nil {
			return err
		}
	}
	return nil
}
