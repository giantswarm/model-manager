package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/gitops/gitopstest"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
)

func TestWireAndUnwireDryRunWriteNothing(t *testing.T) {
	fb := newFakeBackend()
	fb.models["qwen3:0.6b"] = backend.Model{Name: "qwen3:0.6b"}
	fw := newFakeWirer()
	svc := service.New([]backend.Backend{fb}, jobs.NewManager(jobs.WithAnonymousAccess(true)), fw, &service.WiringInfo{Namespace: "kagent"}, service.Config{}, nil)
	srv := NewMCPServer(svc, buildinfo.Info{Version: "test"})

	text, isErr := callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b", "dryRun": true})
	require.False(t, isErr, text)
	var answer map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &answer))
	assert.Equal(t, true, answer["dryRun"])
	plan := answer["plan"].(map[string]any)
	assert.Equal(t, "qwen3-0-6b", plan["modelConfig"])
	manifests, _ := plan["manifests"].([]any)
	require.Len(t, manifests, 1)
	assert.Equal(t, "ModelConfig", manifests[0].(map[string]any)["kind"])
	assert.Zero(t, fw.count(), "the dry run wrote no ModelConfig")

	text, isErr = callTool(t, srv, ToolUnwireModel, map[string]any{"model": "qwen3:0.6b", "dryRun": true})
	require.False(t, isErr, text)
	require.NoError(t, json.Unmarshal([]byte(text), &answer))
	plan = answer["plan"].(map[string]any)
	assert.Empty(t, plan["manifests"], "nothing wired, nothing to remove")

	text, isErr = callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b"})
	require.False(t, isErr, text)
	text, isErr = callTool(t, srv, ToolUnwireModel, map[string]any{"model": "qwen3:0.6b", "dryRun": true})
	require.False(t, isErr, text)
	require.NoError(t, json.Unmarshal([]byte(text), &answer))
	plan = answer["plan"].(map[string]any)
	assert.Len(t, plan["manifests"], 1)
	assert.Equal(t, "qwen3-0-6b", plan["modelConfig"], "the dry run names the ModelConfig it would remove")
	assert.Equal(t, "kagent", plan["namespace"])
	assert.Equal(t, "apply", answer["mode"])
	assert.Equal(t, 1, fw.count(), "the unwire dry run removed nothing")

	text, isErr = callTool(t, srv, ToolUnwireModel, map[string]any{"model": "qwen3:0.6b"})
	require.False(t, isErr, text)
	var done map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &done))
	assert.Equal(t, map[string]any{"name": "qwen3-0-6b", "namespace": "kagent"}, done["modelConfig"], "the answer names the ModelConfig it deleted")
	assert.Equal(t, true, done["removed"])
	assert.Equal(t, "apply", done["mode"])
	assert.Zero(t, fw.count())
}

func TestGitOpsOwnedAnswersItsOwnCode(t *testing.T) {
	status, code := statusFor(fmt.Errorf("%w: ModelConfig kagent/x is applied from git", backend.ErrGitOpsOwned))
	assert.Equal(t, 409, status)
	assert.Equal(t, "gitops_owned", code)
}

func TestCommitModeRefusals(t *testing.T) {
	fb := newFakeBackend()
	fb.models["qwen3:0.6b"] = backend.Model{Name: "qwen3:0.6b"}
	svc := service.New([]backend.Backend{fb}, jobs.NewManager(jobs.WithAnonymousAccess(true)), newFakeWirer(), &service.WiringInfo{Namespace: "kagent"}, service.Config{}, nil)
	srv := NewMCPServer(svc, buildinfo.Info{Version: "test"})

	text, isErr := callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b", "mode": "commit"})
	require.True(t, isErr)
	assert.Contains(t, text, "unsupported: ")
	assert.Contains(t, text, "github.enabled")

	// The input schema refuses it before the tool runs (SEP-1303), as REST
	// refuses it in a body: invalid_request, naming the argument.
	text, isErr = callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b", "mode": "live"})
	require.True(t, isErr)
	assert.Equal(t, `invalid_request: validation failed: arguments.mode: expected value to be one of "apply, commit"`, text)
	text, isErr = callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b", "bogus": true})
	require.True(t, isErr)
	assert.Equal(t, "invalid_request: validation failed: arguments.bogus: unexpected property", text)

	text, _ = callTool(t, srv, ToolGetServingBackend, nil)
	assert.Contains(t, text, `"commit":false`)

	// Flux applies the kagent namespace, so commit mode finds the commit
	// target before it asks for the person's GitHub authorization.
	client := fluxClient(t, fluxKustomization("flux", labGitops.Name, kagentNamespaceID))
	svc.WithCommitter(gitops.NewCommitter(func(string) (gitops.Remote, error) { return forgetest.NewRemote(), nil }, func(context.Context) (dynamic.Interface, error) { return client, nil }, gitopstest.DiscoveryFor))
	text, _ = callTool(t, srv, ToolGetServingBackend, nil)
	assert.Contains(t, text, `"commit":true`)

	text, isErr = callTool(t, srv, ToolUnwireModel, map[string]any{"model": "qwen3:0.6b", "mode": "commit"})
	require.False(t, isErr, text)
	assert.Contains(t, text, "nothing is wired: nothing to commit")

	text, isErr = callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b", "mode": "commit", "dryRun": true})
	require.True(t, isErr)
	assert.Contains(t, text, "auth_required: ")
	assert.Contains(t, text, "this call carries none")
	assert.NotContains(t, text, "core_auth_login")
}

func TestOperationalDryRunsDoNothing(t *testing.T) {
	fb := newFakeBackend()
	fb.models["qwen3:0.6b"] = backend.Model{Name: "qwen3:0.6b"}
	fw := newFakeWirer()
	svc := service.New([]backend.Backend{fb}, jobs.NewManager(jobs.WithAnonymousAccess(true)), fw, &service.WiringInfo{Namespace: "kagent"}, service.Config{AutoWire: true}, nil)
	srv := NewMCPServer(svc, buildinfo.Info{Version: "test"})

	for tool, args := range map[string]map[string]any{
		ToolDownloadModel:         {"model": "smollm2:135m", "dryRun": true},
		ToolServeModel:            {"model": "qwen3:0.6b", "dryRun": true},
		ToolStopServingModel:      {"model": "qwen3:0.6b", "dryRun": true},
		ToolDeleteDownloadedModel: {"model": "qwen3:0.6b", "dryRun": true},
	} {
		text, isErr := callTool(t, srv, tool, args)
		require.False(t, isErr, "%s: %s", tool, text)
		var plan map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &plan))
		assert.Equal(t, true, plan["dryRun"], tool)
	}
	assert.Contains(t, fb.models, "qwen3:0.6b", "the delete dry run deleted nothing")
	assert.NotContains(t, fb.models, "smollm2:135m", "the pull dry run pulled nothing")
	assert.Empty(t, fb.loaded, "the load dry run loaded nothing")
	assert.Zero(t, fw.count(), "no dry run wired anything")

	text, _ := callTool(t, srv, ToolServeModel, map[string]any{"model": "qwen3:0.6b", "dryRun": true})
	assert.Contains(t, text, `"wiring"`, "the load plan names the ModelConfig the auto-wire would ensure")

	for _, tool := range []string{ToolDownloadModel, ToolDeleteDownloadedModel} {
		text, isErr := callTool(t, srv, tool, map[string]any{"model": "qwen3:0.6b", "mode": "commit"})
		require.True(t, isErr, tool)
		assert.Contains(t, text, "unsupported: ", tool)
	}
	svc.WithCommitter(gitops.NewCommitter(func(string) (gitops.Remote, error) { return forgetest.NewRemote(), nil }, func(context.Context) (dynamic.Interface, error) { return nil, nil }, gitopstest.DiscoveryFor))
	text, isErr := callTool(t, srv, ToolServeModel, map[string]any{"model": "qwen3:0.6b", "mode": "commit"})
	require.True(t, isErr)
	assert.Contains(t, text, "only kserve")
}

func TestForbiddenAnswers403(t *testing.T) {
	denied := apierrors.NewForbidden(schema.GroupResource{Group: "kagent.dev", Resource: "modelconfigs"}, "", fmt.Errorf("RBAC: access denied"))
	status, code := statusFor(fmt.Errorf("list ModelConfigs in kagent: %w", denied))
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "forbidden", code)

	status, code = statusFor(fmt.Errorf("list ModelConfigs in kagent: %w", apierrors.NewInternalError(fmt.Errorf("etcd"))))
	assert.Equal(t, http.StatusBadGateway, status, "any other apiserver failure stays a backend error")
	assert.Equal(t, "backend_error", code)
}
