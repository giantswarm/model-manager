package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

func TestDeleteAgentModelRoutesUseModelConfigs(t *testing.T) {
	const apiVersion = "api.kagent.dev/v1alpha3"
	configs := schema.GroupVersionResource{Group: "api.kagent.dev", Version: "v1alpha3", Resource: "modelconfigs"}
	model := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion, "kind": "ModelConfig",
		"metadata": map[string]any{"name": "example", "namespace": "kagent", "uid": "model-uid", "resourceVersion": "1"},
	}}
	dynamic := gitopstest.NewFakeDynamicClient(map[schema.GroupVersionResource]string{configs: "ModelConfigList"}, model)
	clients := &toolkitk8s.Clients{Dynamic: dynamic, Clientset: fake.NewClientset()}
	modelConfigs, err := modelconfig.New(modelconfig.Config{
		Own: clients, Callers: func(context.Context) (*toolkitk8s.Clients, error) { return clients, nil },
		InstallationNamespace: "kagent", APIVersion: func() string { return apiVersion },
	})
	require.NoError(t, err)
	svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	options := WithModelConfigs(modelConfigs)
	mcp := NewMCPServer(svc, buildinfo.Info{}, options)
	text, failed := callTool(t, mcp, ToolDeleteModel, map[string]any{"name": "example", "dryRun": true})
	require.False(t, failed, text)
	require.JSONEq(t, `{"name":"example","namespace":"kagent","deleted":false,"dryRun":true,"mode":"apply"}`, text)

	mux := http.NewServeMux()
	NewREST(svc, buildinfo.Info{}, nil, options).Register(mux)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, Prefix+"/model-configs/example", nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.JSONEq(t, `{"name":"example","namespace":"kagent","deleted":true,"dryRun":false,"mode":"apply"}`, response.Body.String())
	_, err = dynamic.Resource(configs).Namespace("kagent").Get(t.Context(), "example", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
}

func TestCreateAndUpdateAgentModelsThroughMCPAndREST(t *testing.T) {
	const apiVersion = "api.kagent.dev/v1alpha3"
	configs := schema.GroupVersionResource{Group: "api.kagent.dev", Version: "v1alpha3", Resource: "modelconfigs"}
	dynamic := gitopstest.NewFakeDynamicClient(map[schema.GroupVersionResource]string{configs: "ModelConfigList"})
	clients := &toolkitk8s.Clients{Dynamic: dynamic, Clientset: fake.NewClientset()}
	modelConfigs, err := modelconfig.New(modelconfig.Config{
		Own: clients, Callers: func(context.Context) (*toolkitk8s.Clients, error) { return clients, nil },
		InstallationNamespace: "kagent", APIVersion: func() string { return apiVersion },
		ChatGPTLogin: func(context.Context) (bool, error) { return false, nil },
	})
	require.NoError(t, err)
	svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	options := WithModelConfigs(modelConfigs)
	mcp := NewMCPServer(svc, buildinfo.Info{}, options)
	body, failed := callTool(t, mcp, ToolCreateModel, map[string]any{
		"name": "subscription", "provider": "OpenAI", "model": "initial-model", "subscription": true,
	})
	require.False(t, failed, body)
	require.Contains(t, body, `"subscription":true`)

	mux := http.NewServeMux()
	NewREST(svc, buildinfo.Info{}, nil, options).Register(mux)
	request := httptest.NewRequest(http.MethodPost, Prefix+"/model-configs/update", strings.NewReader(`{"name":"subscription","model":"new-model"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	object, err := dynamic.Resource(configs).Namespace("kagent").Get(t.Context(), "subscription", metav1.GetOptions{})
	require.NoError(t, err)
	model, _, err := unstructured.NestedString(object.Object, "spec", "model")
	require.NoError(t, err)
	require.Equal(t, "new-model", model)
}
