package modelconfig

import (
	"fmt"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/model-manager/internal/backend"
)

var (
	vertexAIProject  = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	vertexAILocation = regexp.MustCompile(`^(global|us|eu|[a-z]+-[a-z]+[0-9]+)$`)
)

// vertexAIBlock is the spec block that keeps the Google project and location of
// a Vertex AI provider, "" for any other provider.
func vertexAIBlock(provider string) string {
	if block := settingsBlocks[strings.ToLower(provider)]; block.VertexAI {
		return block.Key
	}
	return ""
}

// vertexAIFields reads the Google project and location of a Vertex AI model.
func vertexAIFields(object *unstructured.Unstructured) (project, location string) {
	block := vertexAIBlock(provider(object))
	if block == "" {
		return "", ""
	}
	project, _, _ = unstructured.NestedString(object.Object, "spec", block, "projectID")
	location, _, _ = unstructured.NestedString(object.Object, "spec", block, "location")
	return project, location
}

var errNotVertexAI = fmt.Errorf("%w: projectID and location are for Vertex AI providers", backend.ErrInvalid)

// setVertexAIProject writes the Google project of a new model. A Vertex AI
// model needs a project and a location.
func setVertexAIProject(object *unstructured.Unstructured, project string) error {
	block := vertexAIBlock(provider(object))
	if block == "" {
		if project != "" {
			return errNotVertexAI
		}
		return nil
	}
	if _, location := vertexAIFields(object); project == "" || location == "" {
		return fmt.Errorf("%w: a Vertex AI model requires projectID and location", backend.ErrInvalid)
	}
	if !vertexAIProject.MatchString(project) {
		return fmt.Errorf("%w: projectID %q is not a valid Google project ID", backend.ErrInvalid, project)
	}
	return unstructured.SetNestedField(object.Object, project, "spec", block, "projectID")
}

// setVertexAILocation writes the Google location; nil keeps the stored one.
func setVertexAILocation(object *unstructured.Unstructured, location *string) error {
	if location == nil {
		return nil
	}
	block := vertexAIBlock(provider(object))
	if block == "" {
		if *location != "" {
			return errNotVertexAI
		}
		return nil
	}
	if !vertexAILocation.MatchString(*location) {
		return fmt.Errorf("%w: location %q is not a valid Google location", backend.ErrInvalid, *location)
	}
	return unstructured.SetNestedField(object.Object, *location, "spec", block, "location")
}
