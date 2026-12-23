package modelconfig

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/giantswarm/gitops-commit/dryrun/dryruntest"
	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/utils/ptr"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/gitops/gitopstest"
)

func TestUpdateVertexAILocation(t *testing.T) {
	stored := func(fields map[string]any) map[string]any {
		fields["maxTokens"] = int64(8000)
		return map[string]any{"provider": "AnthropicVertexAI", "apiKeySecret": "stored", "apiKeySecretKey": "key", "anthropicVertexAI": fields}
	}
	for name, tc := range map[string]struct {
		spec              map[string]any
		changes           ModelChanges
		project, location string
		refused           string
	}{
		"the location": {
			spec:    stored(map[string]any{"projectID": "acme-models", "location": "us-east5"}),
			changes: ModelChanges{Location: ptr.To("europe-west1")},
			project: "acme-models", location: "europe-west1",
		},
		"the location beside a project ID with a domain": {
			spec:    stored(map[string]any{"projectID": "example.com:models", "location": "us-east5"}),
			changes: ModelChanges{Location: ptr.To("global")},
			project: "example.com:models", location: "global",
		},
		"another field keeps a stored location this check does not know": {
			spec:    stored(map[string]any{"projectID": "acme-models", "location": "Somewhere"}),
			changes: ModelChanges{DisplayName: ptr.To("Renamed")},
			project: "acme-models", location: "Somewhere",
		},
		"another field of a model stored without a location": {
			spec:    stored(map[string]any{"projectID": "acme-models"}),
			changes: ModelChanges{DisplayName: ptr.To("Renamed")},
			project: "acme-models",
		},
		"an empty location": {
			spec:    stored(map[string]any{"projectID": "acme-models", "location": "us-east5"}),
			changes: ModelChanges{Location: ptr.To("")},
			refused: "location is not a valid Google location",
		},
		"a malformed location": {
			spec:    stored(map[string]any{"projectID": "acme-models", "location": "us-east5"}),
			changes: ModelChanges{Location: ptr.To("Europe")},
			refused: "location is not a valid Google location",
		},
		"another provider": {
			spec:    map[string]any{"provider": "Anthropic"},
			changes: ModelChanges{Location: ptr.To("europe-west1")},
			refused: "location is for Vertex AI providers",
		},
		"an empty location of another provider": {
			spec:    map[string]any{"provider": "Anthropic"},
			changes: ModelChanges{Location: ptr.To("")},
			refused: "location is for Vertex AI providers",
		},
	} {
		t.Run(name, func(t *testing.T) {
			object := &unstructured.Unstructured{Object: map[string]any{"spec": tc.spec}}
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
			require.EqualValues(t, 8000, model.MaxTokens)
		})
	}
}

func TestUpdateGeminiVertexAILocation(t *testing.T) {
	object := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"provider": "GeminiVertexAI", "geminiVertexAI": map[string]any{"projectID": "acme-models", "location": "us-east5"},
	}}}
	require.NoError(t, applyModelChanges(object, organization.Owner{}, ModelChanges{Location: ptr.To("global")}))
	require.Equal(t, map[string]any{
		"provider": "GeminiVertexAI", "geminiVertexAI": map[string]any{"projectID": "acme-models", "location": "global"},
	}, object.Object["spec"])
}

func TestCreateVertexAIModel(t *testing.T) {
	for name, tc := range map[string]struct {
		provider, project string
		location          *string
		refused           string
	}{
		"both":                                  {provider: "GeminiVertexAI", project: "acme-models", location: ptr.To("global")},
		"no location":                           {provider: "AnthropicVertexAI", project: "acme-models", refused: "requires projectID and location"},
		"an empty location":                     {provider: "AnthropicVertexAI", project: "acme-models", location: ptr.To(""), refused: "requires projectID and location"},
		"no project":                            {provider: "AnthropicVertexAI", location: ptr.To("global"), refused: "requires projectID and location"},
		"a malformed project":                   {provider: "AnthropicVertexAI", project: "Acme", location: ptr.To("global"), refused: "projectID is not a valid Google project ID"},
		"an empty location of another provider": {provider: "Anthropic", location: ptr.To("")},
		"another provider":                      {provider: "Anthropic", project: "acme-models", refused: "projectID is for Vertex AI providers"},
	} {
		t.Run(name, func(t *testing.T) {
			s := service(t, everything)
			place, err := s.Place(t.Context(), organization.Owner{})
			require.NoError(t, err)
			result, err := s.CreateModel(t.Context(), place, CreateModel{
				Name: "vertex", Provider: tc.provider, ProjectID: tc.project,
				ModelChanges: ModelChanges{Model: ptr.To("model"), Location: tc.location, Credential: &ModelSecretRef{Name: "vertex", Key: "key"}},
			}, ModelWriteOptions{})
			if tc.refused != "" {
				require.ErrorIs(t, err, backend.ErrInvalid)
				require.ErrorContains(t, err, tc.refused)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.project, result.Model.ProjectID)
			require.Equal(t, ptr.Deref(tc.location, ""), result.Model.Location)
		})
	}
}

// The requestId of an open key form is a digest of these bytes: another order opens
// a second form for a request the person already answered.
func TestCreateVertexAIModelRequestKeepsItsFieldOrder(t *testing.T) {
	request, err := json.Marshal(CreateModel{
		RequestID: "request", Name: "vertex", Provider: "AnthropicVertexAI", ProjectID: "acme-models",
		ModelChanges: ModelChanges{Model: ptr.To("claude"), Location: ptr.To("global")},
	})
	require.NoError(t, err)
	require.Equal(t, `{"requestId":"request","name":"vertex","provider":"AnthropicVertexAI","projectID":"acme-models","location":"global","model":"claude"}`, string(request))
}

func TestUpdateVertexAILocationInGit(t *testing.T) {
	model := func(location, name string) *unstructured.Unstructured {
		return modelConfig(installation, "vertex", map[string]any{
			"provider": "AnthropicVertexAI", "model": name, "apiKeySecret": "stored", "apiKeySecretKey": "key",
			"anthropicVertexAI": map[string]any{"projectID": "acme-models", "location": location, "maxTokens": int64(8000)},
		}, nil)
	}
	namespace := &unstructured.Unstructured{Object: map[string]any{"kind": "Namespace", "apiVersion": "v1"}}
	namespace.SetName(installation)
	s := service(t, everything, namespace, model("us-east5", "live"))
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)
	dryruntest.Answer(place.caller.Dynamic.(*dynamicfake.FakeDynamicClient))

	const path = "platform/model-manager/vertex.yaml"
	source, err := sigsyaml.Marshal(model("us-central1", "from-git").Object)
	require.NoError(t, err)
	repository := forge.Repository{Owner: "example", Name: "fleet"}
	remote := forgetest.NewRemote()
	remote.AddBranch(repository, "test", map[string][]byte{
		"platform/model-manager/kustomization.yaml": []byte("resources:\n- vertex.yaml\n"),
		path: source,
	})
	s.committer = gitops.NewCommitter(func(string) (gitops.Remote, error) {
		return remote, nil
	}, func(context.Context) (dynamic.Interface, error) {
		return place.caller.Dynamic, nil
	}, gitopstest.DiscoveryFor).WithGitHubUser("github", func(context.Context) (*gitops.GitHubUserAccessToken, error) {
		return &gitops.GitHubUserAccessToken{Login: "person", Token: "test-user-token"}, nil
	})

	ctx := handler.ContextWithUserInfo(t.Context(), &providers.UserInfo{Issuer: "https://identity.example", ID: "person", ClientID: "client"})
	result, err := s.UpdateModel(ctx, place, "vertex", ModelChanges{Location: ptr.To("europe-west1")}, "",
		ModelWriteOptions{Mode: "commit", Repository: repository.String(), Branch: "test", Path: "platform"})
	require.NoError(t, err)
	require.Equal(t, "europe-west1", result.Model.Location)

	proposed := &unstructured.Unstructured{}
	require.NoError(t, sigsyaml.Unmarshal(remote.Files(repository, "model-manager/update-vertex")[path], &proposed.Object))
	want, err := sigsyaml.Marshal(model("europe-west1", "from-git").Object)
	require.NoError(t, err)
	got, err := sigsyaml.Marshal(proposed.Object)
	require.NoError(t, err)
	require.YAMLEq(t, string(want), string(got))
}
