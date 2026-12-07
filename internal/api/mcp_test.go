package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/giantswarm/gitops-commit/forge"
	brandmcpgo "github.com/giantswarm/mcp-toolkit/brand/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
)

func callTool(t *testing.T, srv interface {
	HandleMessage(ctx context.Context, message json.RawMessage) mcp.JSONRPCMessage
}, name string, args map[string]any) (string, bool) {
	t.Helper()
	params := map[string]any{"name": name}
	if args != nil {
		params["arguments"] = args
	}
	req := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params}
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	resp := srv.HandleMessage(context.Background(), raw)
	out, err := json.Marshal(resp)
	require.NoError(t, err)
	var parsed struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(out, &parsed))
	if parsed.Error != nil {
		return parsed.Error.Message, true
	}
	require.NotEmpty(t, parsed.Result.Content, string(out))
	return parsed.Result.Content[0].Text, parsed.Result.IsError
}

func TestMCPToolsMirrorREST(t *testing.T) {
	fb := newFakeBackend()
	fw := newFakeWirer()
	svc := service.New([]backend.Backend{fb}, jobs.NewManager(jobs.WithAnonymousAccess(true)), fw, &service.WiringInfo{Namespace: "kagent"}, service.Config{AutoWire: true}, nil)
	srv := NewMCPServer(svc, buildinfo.Info{Version: "test"})

	// tools/list exposes every tool.
	listReq, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	resp := srv.HandleMessage(context.Background(), listReq)
	out, _ := json.Marshal(resp)
	var listed struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(out, &listed))
	names := map[string]bool{}
	for _, tool := range listed.Result.Tools {
		names[tool.Name] = true
	}
	for _, want := range ToolNames() {
		assert.True(t, names[want], "tool %s missing", want)
	}
	assert.Len(t, listed.Result.Tools, len(ToolNames()))

	text, isErr := callTool(t, srv, ToolGetBackend, nil)
	require.False(t, isErr, text)
	var be map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &be))
	assert.Equal(t, "ollama", be["backend"])
	assert.Equal(t, true, be["capabilities"].(map[string]any)["wire"])

	text, isErr = callTool(t, srv, ToolPullModel, map[string]any{"model": "smollm2:135m"})
	require.False(t, isErr, text)
	var pulled map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &pulled))
	id := pulled["job"].(map[string]any)["id"].(string)

	var job map[string]any
	for i := 0; i < 500; i++ {
		text, isErr = callTool(t, srv, ToolGetJob, map[string]any{"id": id})
		require.False(t, isErr, text)
		require.NoError(t, json.Unmarshal([]byte(text), &job))
		if job["phase"] == "succeeded" || job["phase"] == "failed" {
			break
		}
	}
	require.Equal(t, "succeeded", job["phase"], fmt.Sprint(job))
	assert.Equal(t, "smollm2-135m", job["result"].(map[string]any)["name"])
	assert.NotContains(t, job, "node", "ollama jobs carry no placement")
	assert.NotContains(t, job, "preset")

	text, isErr = callTool(t, srv, ToolListModels, nil)
	require.False(t, isErr, text)
	assert.Contains(t, text, `"smollm2:135m"`)
	assert.Contains(t, text, `"modelConfig"`)

	text, isErr = callTool(t, srv, ToolLoadModel, map[string]any{"model": "smollm2:135m", "keepAlive": "1m"})
	require.False(t, isErr, text)
	text, isErr = callTool(t, srv, ToolListLoadedModels, nil)
	require.False(t, isErr, text)
	assert.Contains(t, text, `"smollm2:135m"`)
	text, isErr = callTool(t, srv, ToolUnloadModel, map[string]any{"model": "smollm2:135m"})
	require.False(t, isErr, text)

	text, isErr = callTool(t, srv, ToolWireModel, map[string]any{"model": "smollm2:135m", "apiKeyPassthrough": true})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"apiKeyPassthrough": true`, "wire_model takes the shape explicitly")
	text, isErr = callTool(t, srv, ToolWireModel, map[string]any{"model": "smollm2:135m", "apiKeyPassthrough": true, "apiKeySecret": "my-key"})
	require.True(t, isErr, text)
	assert.Contains(t, text, "mutually exclusive", "refused with the reason")

	text, isErr = callTool(t, srv, ToolGetModel, map[string]any{"model": "missing:1b"})
	assert.True(t, isErr)
	assert.Contains(t, text, "not_found")

	text, isErr = callTool(t, srv, ToolDeleteModel, map[string]any{"model": "smollm2:135m"})
	require.False(t, isErr, text)
	assert.Zero(t, fw.count(), "delete unwires")

	text, isErr = callTool(t, srv, ToolPullModel, map[string]any{})
	assert.True(t, isErr, text)
}

func TestGetInfo(t *testing.T) {
	build := buildinfo.Info{Version: "0.24.0", Commit: "6e3caf2", Date: "2026-09-16T08:00:00Z"}

	t.Run("a backend and wiring", func(t *testing.T) {
		svc := service.New([]backend.Backend{newFakeBackend()}, jobs.NewManager(jobs.WithAnonymousAccess(true)), newFakeWirer(), &service.WiringInfo{Namespace: "kagent", APIVersion: "kagent.dev/v1alpha3"}, service.Config{AutoWire: true}, nil)
		text, isErr := callTool(t, NewMCPServer(svc, build), ToolGetInfo, nil)
		require.False(t, isErr, text)
		var info Info
		require.NoError(t, json.Unmarshal([]byte(text), &info))
		assert.Equal(t, Info{
			Version: "0.24.0", Commit: "6e3caf2", Built: "2026-09-16T08:00:00Z",
			Tools:    ToolNames(),
			Backends: []backend.Name{"ollama"},
			Wiring:   &service.WiringInfo{Namespace: "kagent", APIVersion: "kagent.dev/v1alpha3", AutoWire: true},
		}, info)
	})

	t.Run("no backend, no wiring", func(t *testing.T) {
		svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
		text, isErr := callTool(t, NewMCPServer(svc, buildinfo.Info{Version: "dev", Commit: "abcdef1-dirty", Date: "unknown"}), ToolGetInfo, nil)
		require.False(t, isErr, text)
		var raw map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &raw))
		assert.Equal(t, "dev", raw["version"])
		assert.Equal(t, "abcdef1-dirty", raw["commit"])
		assert.Equal(t, []any{}, raw["backends"], "an installation without backends answers an empty list, not null")
		reason, _ := raw["backendsReason"].(string)
		assert.True(t, strings.HasPrefix(reason, "no backend registered"), "the empty list says why (giantswarm/model-manager#284): %q", reason)
		assert.Contains(t, reason, "configure --backends")
		assert.NotContains(t, raw, "wiring")
	})
}

// The initialize result advertises the Giant Swarm logo as the server's icon,
// which muster stores on the MCPServer and the developer portal shows.
func TestNewMCPServer_AdvertisesTheGiantSwarmIcon(t *testing.T) {
	initReq := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	raw, err := json.Marshal(NewMCPServer(nil, buildinfo.Info{Version: "test"}).HandleMessage(t.Context(), initReq))
	require.NoError(t, err)
	var resp struct {
		Result mcp.InitializeResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(raw, &resp), string(raw))
	assert.Equal(t, "model-manager", resp.Result.ServerInfo.Name)
	assert.Equal(t, []mcp.Icon{brandmcpgo.GiantSwarmIcon()}, resp.Result.ServerInfo.Icons)
}

func TestErrResultNamesTheMissingGrant(t *testing.T) {
	res := errResult(t.Context(), fmt.Errorf("wire: %w", &gitops.ErrGrantRequired{App: "github", Reason: "grant it"}))
	require.True(t, res.IsError)
	require.Len(t, res.Content, 2)
	require.Equal(t, "grant_required: grant it", res.Content[0].(mcp.TextContent).Text)
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	var wire struct {
		StructuredContent map[string]any `json:"structuredContent"`
	}
	require.NoError(t, json.Unmarshal(raw, &wire))
	require.Equal(t, map[string]any{"status": "grant_required", "apps": []any{"github"}, "message": "grant it"}, wire.StructuredContent)
	var serialized map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Content[1].(mcp.TextContent).Text), &serialized), "the second text block is the structured content")
	require.Equal(t, wire.StructuredContent, serialized)
}

// TestARefusedCommitNamesThePullRequestsItOpened: a commit refused in its
// second repository answers the refusal's code on both transports and names
// the pull request the first repository got, even where the message itself
// is withheld.
func TestARefusedCommitNamesThePullRequestsItOpened(t *testing.T) {
	const url = "https://github.com/giantswarm/lab-fleet/pull/7"
	opened := []forge.PullRequest{{Repository: forge.Repository{Owner: "giantswarm", Name: "lab-fleet"}, Number: 7, URL: url}}
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"conflict":            {err: &gitops.OpenedError{PullRequests: opened, Err: fmt.Errorf("%w: the file was added on the base meanwhile; call again", backend.ErrConflict)}, status: http.StatusConflict, code: "conflict"},
		"transport, withheld": {err: &gitops.OpenedError{PullRequests: opened, Err: errors.New("create branch: connection reset")}, status: http.StatusBadGateway, code: "backend_error"},
	} {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			NewREST(nil, buildinfo.Info{}, slog.New(slog.DiscardHandler)).writeError(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/models", nil), tc.err)
			require.Equal(t, tc.status, recorder.Code)
			var body errorBody
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
			require.Equal(t, tc.code, body.Error.Code)
			require.Equal(t, []string{url}, body.Error.PullRequests)

			res := errResult(t.Context(), tc.err)
			require.True(t, res.IsError)
			require.True(t, strings.HasPrefix(res.Content[0].(mcp.TextContent).Text, tc.code+": "))
			structured, ok := res.StructuredContent.(map[string]any)
			require.True(t, ok)
			require.Equal(t, tc.code, structured["status"])
			require.Equal(t, []string{url}, structured["pullRequests"])
		})
	}
}

func TestRESTErrorStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
		apps   []string
	}{
		"missing grant":    {err: fmt.Errorf("wire: %w", &gitops.ErrGrantRequired{App: "github", Reason: "grant it"}), status: http.StatusForbidden, code: "grant_required", apps: []string{"github"}},
		"delegated caller": {err: fmt.Errorf("%w: not an agent", backend.ErrForbidden), status: http.StatusForbidden, code: "forbidden"},
		"pinned token":     {err: fmt.Errorf("%w: connect", gitops.ErrAuthRequired), status: http.StatusForbidden, code: "auth_required"},
		"no client bound":  {err: jobs.ErrIdentityRequired, status: http.StatusForbidden, code: "forbidden"},
	} {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			NewREST(nil, buildinfo.Info{}, slog.New(slog.DiscardHandler)).writeError(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/models", nil), tc.err)
			require.Equal(t, tc.status, recorder.Code)
			var body errorBody
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
			require.Equal(t, tc.code, body.Error.Code)
			require.Equal(t, tc.apps, body.Error.Apps)
			require.Equal(t, tc.err.Error(), body.Error.Message)
		})
	}
}
