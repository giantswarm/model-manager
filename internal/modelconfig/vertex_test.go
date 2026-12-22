package modelconfig

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/giantswarm/model-manager/internal/backend"
)

func TestVertexProjectAndLocation(t *testing.T) {
	stored := func(project, location string) map[string]any {
		return map[string]any{"projectID": project, "location": location, "maxTokens": int64(8000)}
	}
	for name, tc := range map[string]struct {
		provider          string
		stored            map[string]any
		changes           ModelChanges
		project, location string
		refused           string
	}{
		"a new model takes both": {
			provider: "GeminiVertexAI",
			changes:  ModelChanges{ProjectID: ptr.To("acme-models"), Location: ptr.To("global")},
			project:  "acme-models", location: "global",
		},
		"a new model without a location": {
			provider: "AnthropicVertexAI",
			changes:  ModelChanges{ProjectID: ptr.To("acme-models")},
			refused:  "requires location",
		},
		"a new model without either": {
			provider: "AnthropicVertexAI",
			refused:  "requires projectID",
		},
		"the location alone": {
			provider: "AnthropicVertexAI", stored: stored("acme-models", "us-east5"),
			changes: ModelChanges{Location: ptr.To("europe-west1")},
			project: "acme-models", location: "europe-west1",
		},
		"the project alone": {
			provider: "AnthropicVertexAI", stored: stored("acme-models", "us-east5"),
			changes: ModelChanges{ProjectID: ptr.To("acme-other")},
			project: "acme-other", location: "us-east5",
		},
		"an empty location": {
			provider: "AnthropicVertexAI", stored: stored("acme-models", "us-east5"),
			changes: ModelChanges{Location: ptr.To("")},
			refused: "requires location",
		},
		"another change keeps a stored location this check does not know": {
			provider: "AnthropicVertexAI", stored: stored("acme-models", "Somewhere"),
			changes: ModelChanges{DisplayName: ptr.To("Renamed")},
			project: "acme-models", location: "Somewhere",
		},
		"the location alone keeps a stored project this check does not know": {
			provider: "AnthropicVertexAI", stored: stored("example.com:models", "us-east5"),
			changes: ModelChanges{Location: ptr.To("europe-west1")},
			project: "example.com:models", location: "europe-west1",
		},
		"a malformed location": {
			provider: "AnthropicVertexAI", stored: stored("acme-models", "us-east5"),
			changes: ModelChanges{Location: ptr.To("Europe")},
			refused: `location "Europe" is not a valid Google location`,
		},
		"another provider": {
			provider: "Anthropic",
			changes:  ModelChanges{Location: ptr.To("europe-west1")},
			refused:  "are for Vertex AI providers",
		},
	} {
		t.Run(name, func(t *testing.T) {
			spec := map[string]any{"provider": tc.provider}
			if tc.stored != nil {
				spec[vertexBlocks[tc.provider]] = tc.stored
			}
			object := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
			err := applyModelChanges(object, organization.Owner{}, tc.changes)
			if tc.refused != "" {
				require.ErrorIs(t, err, backend.ErrInvalid)
				require.ErrorContains(t, err, tc.refused)
				return
			}
			require.NoError(t, err)
			model := agentModel(view(object))
			require.Equal(t, tc.project, model.ProjectID)
			require.Equal(t, tc.location, model.Location)
			if tc.stored != nil {
				require.EqualValues(t, 8000, model.MaxTokens)
			}
		})
	}
}
