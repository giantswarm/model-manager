package modelconfig

import (
	"fmt"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/model-manager/internal/backend"
)

var (
	vertexAIProjectIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	vertexAILocationPattern  = regexp.MustCompile(`^(global|us|eu|[a-z]+-[a-z]+[0-9]+)$`)
)

// vertexAIBlockKey is the key of the spec block that keeps the Google project
// and location of a Vertex AI provider, "" for any other provider.
func vertexAIBlockKey(provider string) string {
	if block := settingsBlocks[strings.ToLower(provider)]; block.VertexAI {
		return block.Key
	}
	return ""
}

// vertexAIFields reads the Google project ID and location of a Vertex AI model.
func vertexAIFields(object *unstructured.Unstructured) (projectID, location string) {
	block := vertexAIBlockKey(provider(object))
	if block == "" {
		return "", ""
	}
	projectID, _, _ = unstructured.NestedString(object.Object, "spec", block, "projectID")
	location, _, _ = unstructured.NestedString(object.Object, "spec", block, "location")
	return projectID, location
}

// setVertexAIProjectID writes the Google project ID of a new model. A Vertex AI
// model needs a project ID and a location.
func setVertexAIProjectID(object *unstructured.Unstructured, projectID string) error {
	block := vertexAIBlockKey(provider(object))
	if block == "" {
		if projectID != "" {
			return fmt.Errorf("%w: projectID is for Vertex AI providers", backend.ErrInvalid)
		}
		return nil
	}
	if _, location := vertexAIFields(object); projectID == "" || location == "" {
		return fmt.Errorf("%w: a Vertex AI model requires projectID and location", backend.ErrInvalid)
	}
	if !vertexAIProjectIDPattern.MatchString(projectID) {
		return fmt.Errorf("%w: projectID is not a valid Google project ID, such as acme-models", backend.ErrInvalid)
	}
	return unstructured.SetNestedField(object.Object, projectID, "spec", block, "projectID")
}

// setVertexAILocation writes the Google location; nil keeps the stored one.
func setVertexAILocation(object *unstructured.Unstructured, location *string) error {
	if location == nil {
		return nil
	}
	block := vertexAIBlockKey(provider(object))
	if block == "" {
		return fmt.Errorf("%w: location is for Vertex AI providers", backend.ErrInvalid)
	}
	if !vertexAILocationPattern.MatchString(*location) {
		return fmt.Errorf("%w: location is not a valid Google location, such as europe-west1", backend.ErrInvalid)
	}
	return unstructured.SetNestedField(object.Object, *location, "spec", block, "location")
}
