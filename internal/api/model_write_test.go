package api

import (
	"context"
	"net/http"
	"net/http/httptest"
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

func TestVertexAIModelWritesThroughMCPAndREST(t *testing.T) {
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

	server := httptest.NewServer(mux)
	defer server.Close()
	tr := &transports{rest: server, mcp: mcp}
	requireWritten := func(answer any, location string) {
		t.Helper()
		require.Subset(t, answer.(map[string]any)["model"], map[string]any{"projectID": "acme-models", "location": location})
	}

	create := map[string]any{
		"name": "vertex", "provider": "AnthropicVertexAI", "model": "claude", "projectID": "acme-models", "location": "us-east5",
		"credential": map[string]any{"name": "vertex", "key": "key"},
	}
	requireWritten(tr.mcpCall(t, ToolCreateModel, create).body, "us-east5")
	require.Equal(t, "already_exists", tr.mcpCall(t, ToolCreateModel, create).code)
	status, taken := tr.restCall(t, http.MethodPost, Prefix+"/model-configs", create)
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, "already_exists", taken.code)

	moved := tr.mcpCall(t, ToolUpdateModel, map[string]any{"name": "vertex", "location": "europe-west1"})
	requireWritten(moved.body, "europe-west1")
	require.Equal(t, map[string]any{"projectID": "acme-models", "location": "europe-west1"}, stored())

	status, updated := tr.restCall(t, http.MethodPost, Prefix+"/model-configs/update", map[string]any{"name": "vertex", "location": "global"})
	require.Equal(t, http.StatusOK, status, updated)
	requireWritten(updated.body, "global")
	require.Equal(t, map[string]any{"projectID": "acme-models", "location": "global"}, stored())

	empty := map[string]any{"name": "vertex", "location": ""}
	require.Equal(t, "invalid_request", tr.mcpCall(t, ToolUpdateModel, empty).code)
	status, refused := tr.restCall(t, http.MethodPost, Prefix+"/model-configs/update", empty)
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, "invalid_request", refused.code)

	stale := map[string]any{"name": "vertex", "location": "us-east5", "etag": "stale"}
	require.Equal(t, "conflict", tr.mcpCall(t, ToolUpdateModel, stale).code)
	status, refused = tr.restCall(t, http.MethodPost, Prefix+"/model-configs/update", stale)
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, "conflict", refused.code)
	require.Equal(t, map[string]any{"projectID": "acme-models", "location": "global"}, stored())
	readJSON := func(path string) any {
		status, read := tr.restCall(t, http.MethodGet, Prefix+path, nil)
		require.Equal(t, http.StatusOK, status)
		return read.body
	}
	list := tr.mcpCall(t, ToolListModels, map[string]any{}).body
	require.Equal(t, list, readJSON("/model-configs"))
	got := tr.mcpCall(t, ToolGetModel, map[string]any{"name": "vertex"}).body
	require.Equal(t, got, readJSON("/model-configs/vertex"))
	for _, model := range []any{got, list.(map[string]any)["models"].([]any)[0]} {
		require.Subset(t, model, map[string]any{"projectID": "acme-models", "location": "global"})
	}
}
