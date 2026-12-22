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
// model needs both, so one without them is refused.
func setVertex(object *unstructured.Unstructured, changes ModelChanges) error {
	block, ok := vertexBlocks[provider(object)]
	if !ok {
		if ptr.Deref(changes.ProjectID, "") != "" || ptr.Deref(changes.Location, "") != "" {
			return fmt.Errorf("%w: projectID and location are for Vertex AI providers", backend.ErrInvalid)
		}
		return nil
	}
	project, location := vertex(object)
	if changes.ProjectID == nil && changes.Location == nil && project != "" && location != "" {
		return nil
	}
	project, location = ptr.Deref(changes.ProjectID, project), ptr.Deref(changes.Location, location)
	if !vertexProject.MatchString(project) || !vertexLocation.MatchString(location) {
		return fmt.Errorf("%w: Vertex AI requires a Google project ID and location", backend.ErrInvalid)
	}
	if err := unstructured.SetNestedField(object.Object, project, "spec", block, "projectID"); err != nil {
		return err
	}
	return unstructured.SetNestedField(object.Object, location, "spec", block, "location")
}
