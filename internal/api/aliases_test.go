package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
)

func TestDownloadedToolsExcludeUncachedModelsBeforeResolving(t *testing.T) {
	ollama := newFakeBackend()
	ollama.models["shared"] = backend.Model{Name: "shared"}
	kserve := newFakeServing()
	kserve.models["shared"] = backend.Model{Name: "shared", Downloaded: ptr(false)}
	kserve.models["preset-only"] = backend.Model{Name: "preset-only", Downloaded: ptr(false)}
	fixture := newMultiFixture(t, ollama, kserve)
	server := NewMCPServer(fixture.svc, buildinfo.Info{})

	text, failed := callTool(t, server, ToolListDownloadedModels, nil)
	require.False(t, failed, text)
	require.NotContains(t, text, "preset-only")
	require.NotContains(t, text, `"downloaded":false`)
	text, failed = callTool(t, server, ToolGetDownloadedModel, map[string]any{"model": "shared"})
	require.False(t, failed, text)
	require.Contains(t, text, `"backend":"ollama"`)
	text, failed = callTool(t, server, ToolGetDownloadedModel, map[string]any{"model": "preset-only"})
	require.True(t, failed, text)
	require.Contains(t, text, "not_found")

	require.True(t, *server.GetTool(ToolGetModel).Tool.Annotations.ReadOnlyHint)
	status, body := fixture.do(t, http.MethodGet, Prefix+"/models/preset-only", nil)
	require.Equal(t, http.StatusNotFound, status, body)
}

func TestDeprecatedToolsAnswerAsTheirReplacement(t *testing.T) {
	svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	tools := NewMCPServer(svc, buildinfo.Info{Version: "test"}).ListTools()
	for name, replacement := range deprecatedTools {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, ToolNames(), name)
			alias, current := tools[name], tools[replacement]
			require.NotNil(t, alias)
			require.NotNil(t, current)
			require.Equal(t, deprecationNotice(replacement), alias.Tool.Description)
			require.Equal(t, current.Tool.Annotations, alias.Tool.Annotations)
		})
	}
}

func TestDownloadedInventoryAndModelListingHaveDistinctSchemas(t *testing.T) {
	svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	tools := NewMCPServer(svc, buildinfo.Info{}).ListTools()
	models := tools[ToolListModels].Tool
	downloaded := tools[ToolListDownloadedModels].Tool
	require.Contains(t, string(models.RawInputSchema), `"organization"`)
	require.Contains(t, string(models.RawOutputSchema), `"permissions"`)
	require.NotContains(t, string(models.RawOutputSchema), `"credentialSecret"`)
	require.NotContains(t, string(downloaded.RawInputSchema), `"organization"`)
	require.NotContains(t, string(downloaded.RawOutputSchema), `"modelConfigs"`)
}

func TestLegacyAddBackendTakesTheFlatArguments(t *testing.T) {
	current, err := legacyAddBackendInput{
		Kind: "kserve", Name: "kserve-wc1", Cluster: "wc1", Organization: "acme", APIServer: "https://wc1", CABundle: "PEM",
		ServingNamespace: "model-serving", DiscoveryName: "d", CredentialsSecret: "hf", CredentialsKey: "token",
		GPUPoolTaint: "nvidia.com/gpu:NoSchedule", GPUPoolNodeSelector: "pool=gpu",
	}.servingBackend()
	require.NoError(t, err)
	require.Equal(t, AddBackendInput{Kind: "kserve", Name: "kserve-wc1", KServe: &KServeInput{
		Cluster: "wc1", ClusterOrganization: "acme", APIServer: "https://wc1", CABundle: "PEM", ServingNamespace: "model-serving",
		Discovery:                 &DiscoveryInput{Name: "d"},
		GPUPool:                   &GPUPoolInput{Taint: "nvidia.com/gpu:NoSchedule", NodeSelector: map[string]string{"pool": "gpu"}},
		HuggingFaceTokenSecretRef: &SecretKeyReferenceInput{Name: "hf", Key: "token"},
	}}, current)

	current, err = legacyAddBackendInput{Kind: "ollama", Endpoint: "http://x", AgentEndpoint: "http://y"}.servingBackend()
	require.NoError(t, err)
	require.Equal(t, AddBackendInput{Kind: "ollama", Host: &HostBackendInput{Endpoint: "http://x", AgentEndpoint: "http://y"}}, current)

	_, err = (legacyAddBackendInput{Kind: "ollama", Endpoint: "http://x", CredentialsSecret: "unsupported"}).servingBackend()
	require.ErrorContains(t, err, "credentialsSecret is supported only for KServe backends")
}

func TestDeleteDownloadedModelDefaultsDeleteModelConfigToTrue(t *testing.T) {
	var in DeleteModelInput
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m"}`), &in))
	require.True(t, in.DeleteModelConfig)
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m","deleteModelConfig":false}`), &in))
	require.False(t, in.DeleteModelConfig)
}
