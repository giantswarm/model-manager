package modelconfig

import (
	"testing"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/wiring"
)

func TestModelEndpoint(t *testing.T) {
	const address = "https://models.example.test/v1"
	otherKey := &ModelSecretRef{Name: "other-key", Key: "apiKey"}
	keyed := func(provider string, extra ...map[string]any) map[string]any {
		spec := map[string]any{"provider": provider, "apiKeySecret": "stored-key", "apiKeySecretKey": "apiKey"}
		for _, fields := range extra {
			for name, value := range fields {
				spec[name] = value
			}
		}
		return spec
	}
	for name, test := range map[string]struct {
		spec     map[string]any
		owner    organization.Owner
		changes  ModelChanges
		refusal  string
		key      string
		address  string
		keyState string
	}{
		"OpenAI without a key": {
			spec: map[string]any{"provider": "OpenAI"}, changes: ModelChanges{BaseURL: ptr.To(address), NoCredential: true},
			address: address, keyState: "not_required",
		},
		"Ollama without a key": {
			spec: map[string]any{"provider": "Ollama"}, changes: ModelChanges{BaseURL: ptr.To("http://ollama.models.svc:11434"), NoCredential: true},
			address: "http://ollama.models.svc:11434", keyState: "not_required",
		},
		"Anthropic with a new key": {
			spec: map[string]any{"provider": "Anthropic"}, changes: ModelChanges{BaseURL: ptr.To(address), Credential: otherKey},
			address: address, key: "other-key", keyState: "configured",
		},
		"new address with another key": {
			spec: keyed("OpenAI"), changes: ModelChanges{BaseURL: ptr.To(address), Credential: otherKey},
			address: address, key: "other-key", keyState: "configured",
		},
		"new address, key dropped": {
			spec: keyed("OpenAI"), changes: ModelChanges{BaseURL: ptr.To(address), NoCredential: true},
			address: address, keyState: "not_required",
		},
		"same address keeps the key": {
			spec:    keyed("OpenAI", map[string]any{"openAI": map[string]any{"baseUrl": address}}),
			changes: ModelChanges{BaseURL: ptr.To(address)}, address: address, key: "stored-key", keyState: "configured",
		},
		"stored key to a new address": {
			spec: keyed("OpenAI"), changes: ModelChanges{BaseURL: ptr.To(address)}, refusal: "needs a new key",
		},
		"stored key named again": {
			spec:    keyed("OpenAI"),
			changes: ModelChanges{BaseURL: ptr.To(address), Credential: &ModelSecretRef{Name: "stored-key", Key: "apiKey"}}, refusal: "needs a new key",
		},
		"stored key back to the provider": {
			spec:    keyed("OpenAI", map[string]any{"openAI": map[string]any{"baseUrl": address}}),
			changes: ModelChanges{BaseURL: ptr.To("")}, refusal: "needs a new key",
		},
		"person's token, kagent 1": {
			spec:    map[string]any{"provider": "OpenAI", "apiKeyPassthrough": true},
			changes: ModelChanges{BaseURL: ptr.To(address)}, refusal: "caller's identity",
		},
		"person's token, kagent 2": {
			spec:    map[string]any{"provider": "OpenAI", "tokenPassthrough": true},
			changes: ModelChanges{BaseURL: ptr.To(address)}, refusal: "caller's identity",
		},
		"agent's token": {
			spec:    map[string]any{"provider": "OpenAI", "actorJwt": map[string]any{}},
			changes: ModelChanges{BaseURL: ptr.To(address)}, refusal: "caller's identity",
		},
		"ChatGPT login": {
			spec:    map[string]any{"provider": "OpenAI", "openAI": map[string]any{"credentialType": wiring.ChatGPTLoginCredentialType, "apiFormat": "responses"}},
			changes: ModelChanges{BaseURL: ptr.To(address)}, refusal: "ChatGPT login",
		},
		"ChatGPT login, kagent 2": {
			spec:    map[string]any{"provider": "OpenAI", "openAI": map[string]any{"baseUrl": ChatGPTCodexBaseURL, "apiFormat": "responses"}},
			changes: ModelChanges{BaseURL: ptr.To(address)}, refusal: "ChatGPT login",
		},
		"organization address": {
			spec: keyed("OpenAI"), owner: organization.Owner{Organization: acme}, changes: ModelChanges{BaseURL: ptr.To(address)}, refusal: "installation models",
		},
		"organization without a key": {
			spec: keyed("OpenAI"), owner: organization.Owner{Organization: acme}, changes: ModelChanges{NoCredential: true}, refusal: "installation models",
		},
		"Anthropic without a key": {
			spec: map[string]any{"provider": "Anthropic"}, changes: ModelChanges{BaseURL: ptr.To(address), NoCredential: true}, refusal: "works without a key",
		},
		"OpenAI without a key or address": {
			spec: map[string]any{"provider": "OpenAI"}, changes: ModelChanges{NoCredential: true}, refusal: "works without a key",
		},
		"keyless model back to OpenAI": {
			spec:    map[string]any{"provider": "OpenAI", "openAI": map[string]any{"baseUrl": address}},
			changes: ModelChanges{BaseURL: ptr.To("")}, refusal: "works without a key",
		},
		"node identity": {
			spec: keyed("Bedrock"), changes: ModelChanges{NoCredential: true}, refusal: "works without a key",
		},
		"provider without a custom endpoint": {
			spec: map[string]any{"provider": "Mistral"}, changes: ModelChanges{BaseURL: ptr.To(address)}, refusal: "OpenAI, Anthropic and Ollama",
		},
		"credential in the URL": {
			spec: map[string]any{"provider": "OpenAI"}, changes: ModelChanges{BaseURL: ptr.To(address + "?token=hunter2"), NoCredential: true}, refusal: "must not carry a credential",
		},
		"key over plain HTTP": {
			spec:    map[string]any{"provider": "OpenAI"},
			changes: ModelChanges{BaseURL: ptr.To("HTTP://models.example.test/v1"), Credential: otherKey}, refusal: "needs an https baseUrl",
		},
		"key and no key": {
			spec: map[string]any{"provider": "OpenAI"}, changes: ModelChanges{Credential: otherKey, NoCredential: true}, refusal: "not both",
		},
	} {
		t.Run(name, func(t *testing.T) {
			object := modelConfig(installation, "example", test.spec, nil)
			err := applyModelChanges(object, test.owner, test.changes)
			if test.refusal != "" {
				require.ErrorIs(t, err, backend.ErrInvalid)
				require.ErrorContains(t, err, test.refusal)
				require.NotContains(t, err.Error(), "hunter2")
				return
			}
			require.NoError(t, err)
			got := view(object)
			require.Equal(t, test.address, got.BaseURL)
			require.Equal(t, test.key, got.CredentialSecret)
			require.Equal(t, test.keyState, agentModel(got).KeyState)
		})
	}
}

func TestViewRedactsACredentialWrittenIntoTheAddress(t *testing.T) {
	object := modelConfig(installation, "example", map[string]any{
		"provider": "OpenAI", "openAI": map[string]any{"baseUrl": "https://models.example.test/v1?token=hunter2"},
	}, nil)
	require.Equal(t, "https://models.example.test/v1?token=REDACTED", agentModel(view(object)).BaseURL)
}

func TestCreateModelWithoutAKey(t *testing.T) {
	s := service(t, everything)
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)
	request := CreateModel{Name: "local", Provider: "OpenAI", ModelChanges: ModelChanges{
		Model: ptr.To("qwen3"), BaseURL: ptr.To("https://models.example.test/v1"), NoCredential: true,
	}}
	result, err := s.CreateModel(t.Context(), place, request, ModelWriteOptions{})
	require.NoError(t, err)
	require.Equal(t, "https://models.example.test/v1", result.Model.BaseURL)

	request.RequestID = "request"
	_, err = s.CreateModel(t.Context(), place, request, ModelWriteOptions{})
	require.ErrorIs(t, err, backend.ErrInvalid)
	request.RequestID, request.Subscription = "", true
	_, err = s.CreateModel(t.Context(), place, request, ModelWriteOptions{})
	require.ErrorIs(t, err, backend.ErrInvalid)
}
