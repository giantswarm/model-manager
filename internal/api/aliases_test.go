package api

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
)

func TestDeprecatedToolsAnswerAsTheirReplacement(t *testing.T) {
	svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	tools := NewMCPServer(svc, buildinfo.Info{Version: "test"}).ListTools()
	for name, replacement := range deprecatedTools {
		t.Run(name, func(t *testing.T) {
			require.NotContains(t, ToolNames(), name)
			alias, current := tools[name], tools[replacement]
			require.NotNil(t, alias)
			require.NotNil(t, current)
			require.Equal(t, deprecationNotice(replacement), alias.Tool.Description)
			require.Equal(t, current.Tool.Annotations, alias.Tool.Annotations)
		})
	}
}

func TestLegacyAddBackendTakesTheFlatArguments(t *testing.T) {
	current, err := legacyAddBackendInput{
		Kind: "kserve", Name: "kserve-wc1", Cluster: "wc1", Organization: "acme", APIServer: "https://wc1", CABundle: "PEM",
		ServingNamespace: "model-serving", DiscoveryName: "d", CredentialsSecret: "hf", CredentialsKey: "token",
		GPUPoolTaint: "nvidia.com/gpu:NoSchedule", GPUPoolNodeSelector: "pool=gpu",
	}.current()
	require.NoError(t, err)
	require.Equal(t, AddBackendInput{Kind: "kserve", Name: "kserve-wc1", KServe: &KServeInput{
		Cluster: "wc1", ClusterOrganization: "acme", APIServer: "https://wc1", CABundle: "PEM", ServingNamespace: "model-serving",
		Discovery:        &DiscoveryInput{Name: "d"},
		GPUPool:          &GPUPoolInput{Taint: "nvidia.com/gpu:NoSchedule", NodeSelector: map[string]string{"pool": "gpu"}},
		HuggingFaceToken: &SecretKeyInput{Secret: "hf", Key: "token"},
	}}, current)

	current, err = legacyAddBackendInput{Kind: "ollama", Endpoint: "http://x", AgentEndpoint: "http://y"}.current()
	require.NoError(t, err)
	require.Equal(t, AddBackendInput{Kind: "ollama", Host: &HostBackendInput{Endpoint: "http://x", AgentEndpoint: "http://y"}}, current)
}

func TestLegacyDeleteDefaultsUnwireToTrue(t *testing.T) {
	var in legacyDeleteInput
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m"}`), &in))
	require.True(t, in.Unwire)
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m","unwire":false}`), &in))
	require.False(t, in.Unwire)
}
