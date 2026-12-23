package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/gitops/gitopstest"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/modelconfig"
	"github.com/giantswarm/model-manager/internal/service"
)

func TestUpdateVertexAILocationThroughMCPAndREST(t *testing.T) {
	const apiVersion = "api.kagent.dev/v1alpha3"
	configs := schema.GroupVersionResource{Group: "api.kagent.dev", Version: "v1alpha3", Resource: "modelconfigs"}
	dynamic := gitopstest.NewFakeDynamicClient(map[schema.GroupVersionResource]string{configs: "ModelConfigList"})
	clients := &toolkitk8s.Clients{Dynamic: dynamic, Clientset: fake.NewClientset()}
	modelConfigs, err := modelconfig.New(modelconfig.Config{
		Own: clients, Callers: func(context.Context) (*toolkitk8s.Clients, error) { return clients, nil },
		InstallationNamespace: "kagent", APIVersion: func() string { return apiVersion },
	})
	require.NoError(t, err)
	svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	options := WithModelConfigs(modelConfigs)
	mcp := NewMCPServer(svc, buildinfo.Info{}, options)
	mux := http.NewServeMux()
	NewREST(svc, buildinfo.Info{}, nil, options).Register(mux)
	stored := func() map[string]any {
		object, err := dynamic.Resource(configs).Namespace("kagent").Get(t.Context(), "vertex", metav1.GetOptions{})
		require.NoError(t, err)
		block, _, err := unstructured.NestedMap(object.Object, "spec", "anthropicVertexAI")
		require.NoError(t, err)
		return block
	}

	body, failed := callTool(t, mcp, ToolCreateModel, map[string]any{
		"name": "vertex", "provider": "AnthropicVertexAI", "model": "claude", "projectID": "acme-models", "location": "us-east5",
		"credential": map[string]any{"name": "vertex", "key": "key"},
	})
	require.False(t, failed, body)

	body, failed = callTool(t, mcp, ToolUpdateModel, map[string]any{"name": "vertex", "location": "europe-west1"})
	require.False(t, failed, body)
	require.Equal(t, map[string]any{"projectID": "acme-models", "location": "europe-west1"}, stored())

	request := httptest.NewRequest(http.MethodPost, Prefix+"/model-configs/update",
		strings.NewReader(`{"name":"vertex","location":"global"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Equal(t, map[string]any{"projectID": "acme-models", "location": "global"}, stored())

	server := httptest.NewServer(mux)
	defer server.Close()
	tr := &transports{rest: server, mcp: mcp}
	empty := map[string]any{"name": "vertex", "location": ""}
	require.Equal(t, "invalid_request", tr.mcpCall(t, ToolUpdateModel, empty).code)
	status, refused := tr.restCall(t, http.MethodPost, Prefix+"/model-configs/update", empty)
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, "invalid_request", refused.code)
	require.Equal(t, map[string]any{"projectID": "acme-models", "location": "global"}, stored())
	readJSON := func(path string) any {
		response, err := http.Get(server.URL + Prefix + path)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		require.Equal(t, http.StatusOK, response.StatusCode)
		var body any
		require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
		return body
	}
	list := tr.mcpCall(t, ToolListModels, map[string]any{}).body
	require.Equal(t, list, readJSON("/model-configs"))
	got := tr.mcpCall(t, ToolGetModel, map[string]any{"name": "vertex"}).body
	require.Equal(t, got, readJSON("/model-configs/vertex"))
	for _, model := range []any{got, list.(map[string]any)["models"].([]any)[0]} {
		require.Subset(t, model, map[string]any{"projectID": "acme-models", "location": "global"})
	}
}
