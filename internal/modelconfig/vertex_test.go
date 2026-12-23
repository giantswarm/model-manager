package modelconfig

import (
	"encoding/json"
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
		key               bool
		changes           ModelChanges
		project, location string
		refused           string
	}{
		"a new model takes both": {
			provider: "GeminiVertexAI",
			changes:  ModelChanges{ProjectID: ptr.To("acme-models"), Location: ptr.To("global")},
			project:  "acme-models", location: "global",
		},
		"the location alone": {
			provider: "AnthropicVertexAI", stored: stored("acme-models", "us-east5"),
			changes: ModelChanges{Location: ptr.To("europe-west1")},
			project: "acme-models", location: "europe-west1",
		},
		"the project alone, with a stored key": {
			provider: "AnthropicVertexAI", stored: stored("acme-models", "us-east5"), key: true,
			changes: ModelChanges{ProjectID: ptr.To("acme-other")},
			refused: "the stored key belongs to another Google project",
		},
		"the project with a key of its own": {
			provider: "AnthropicVertexAI", stored: stored("acme-models", "us-east5"), key: true,
			changes: ModelChanges{ProjectID: ptr.To("acme-other"), Credential: &ModelSecretRef{Name: "other", Key: "key"}},
			project: "acme-other", location: "us-east5",
		},
		"the project and location a model with a key was stored without": {
			provider: "GeminiVertexAI", key: true,
			changes: ModelChanges{ProjectID: ptr.To("acme-models"), Location: ptr.To("global")},
			project: "acme-models", location: "global",
		},
		"the project, with the stored Secret named again": {
			provider: "AnthropicVertexAI", stored: stored("acme-models", "us-east5"), key: true,
			changes: ModelChanges{ProjectID: ptr.To("acme-other"), Credential: &ModelSecretRef{Name: "stored", Key: "key"}},
			project: "acme-other", location: "us-east5",
		},
		"the stored project and a new location, with a stored key": {
			provider: "AnthropicVertexAI", stored: stored("acme-models", "us-east5"), key: true,
			changes: ModelChanges{ProjectID: ptr.To("acme-models"), Location: ptr.To("global")},
			project: "acme-models", location: "global",
		},
		"another change of a model stored without a location": {
			provider: "AnthropicVertexAI", stored: map[string]any{"projectID": "acme-models", "maxTokens": int64(8000)},
			changes: ModelChanges{DisplayName: ptr.To("Renamed")},
			project: "acme-models",
		},
		"an empty location": {
			provider: "AnthropicVertexAI", stored: stored("acme-models", "us-east5"),
			changes: ModelChanges{Location: ptr.To("")},
			refused: `location "" is not a valid Google location`,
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
				spec[vertexBlock(tc.provider)] = tc.stored
			}
			if tc.key {
				spec["apiKeySecret"], spec["apiKeySecretKey"] = "stored", "key"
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

func TestCreateVertexModelRequiresProjectAndLocation(t *testing.T) {
	s := service(t, everything)
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)
	for _, changes := range []ModelChanges{{}, {ProjectID: ptr.To("acme-models")}, {Location: ptr.To("global")}} {
		changes.Model = ptr.To("claude")
		changes.Credential = &ModelSecretRef{Name: "vertex", Key: "key"}
		_, err := s.CreateModel(t.Context(), place, CreateModel{Name: "vertex", Provider: "AnthropicVertexAI", ModelChanges: changes}, ModelWriteOptions{})
		require.ErrorIs(t, err, backend.ErrInvalid)
		require.ErrorContains(t, err, "requires projectID and location")
	}
}

// The ID of an open key form is a digest of these bytes: another order opens
// a second form for a request the person already answered.
func TestCreateVertexModelRequestKeepsItsFieldOrder(t *testing.T) {
	request, err := json.Marshal(CreateModel{
		RequestID: "request", Name: "vertex", Provider: "AnthropicVertexAI",
		ModelChanges: ModelChanges{Model: ptr.To("claude"), ProjectID: ptr.To("acme-models"), Location: ptr.To("global")},
	})
	require.NoError(t, err)
	require.Equal(t, `{"requestId":"request","name":"vertex","provider":"AnthropicVertexAI","projectID":"acme-models","location":"global","model":"claude"}`, string(request))
}
