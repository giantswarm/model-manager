package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
	valkey "github.com/valkey-io/valkey-go"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
)

type sharedTestBackend struct {
	*fakeBackend
	revision   string
	restricted atomic.Bool
}

func (b *sharedTestBackend) JobScope(context.Context) string { return b.revision }

func (b *sharedTestBackend) CheckJobAccess(context.Context, *backend.JobObject) error {
	if b.restricted.Load() {
		return backend.ErrForbidden
	}
	return nil
}

func TestMCPJobsAcrossValkeyReplicas(t *testing.T) {
	address := os.Getenv("MODEL_MANAGER_TEST_VALKEY")
	if address == "" {
		t.Skip("MODEL_MANAGER_TEST_VALKEY is unset")
	}
	prefix := "model-manager-test:" + rand.Text() + ":"
	replica := func(revision string) (*httptest.Server, *sharedTestBackend) {
		client, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{address}, DisableCache: true})
		require.NoError(t, err)
		t.Cleanup(client.Close)
		manager := jobs.NewManager(jobs.WithValkey(jobs.NewValkeyStore(client, prefix)), jobs.WithRetention(time.Second))
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
			defer cancel()
			require.NoError(t, manager.Shutdown(ctx))
		})
		driver := &sharedTestBackend{fakeBackend: newFakeBackend(), revision: revision}
		driver.pullBlock = make(chan struct{})
		svc := service.New([]backend.Backend{driver}, manager, nil, nil, service.Config{}, nil)
		mcp := mcpserver.NewStreamableHTTPServer(NewMCPServer(svc, buildinfo.Info{Version: "test"}), mcpserver.WithStateLess(true))
		host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := &providers.UserInfo{Issuer: "https://issuer.example.test", ID: r.Header.Get("X-Test-Subject"), ClientID: "test-client"}
			mcp.ServeHTTP(w, r.WithContext(handler.ContextWithUserInfo(r.Context(), user)))
		}))
		t.Cleanup(host.Close)
		return host, driver
	}
	invoke := func(host *httptest.Server, subject, name string, args map[string]any) (map[string]any, bool) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, host.URL, bytes.NewReader(payload))
		require.NoError(t, err)
		request.Header.Set("X-Test-Subject", subject)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("MCP-Protocol-Version", "2025-11-25")
		response, err := host.Client().Do(request)
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		require.Equal(t, http.StatusOK, response.StatusCode)
		var body struct {
			Result *struct {
				Content map[string]any `json:"structuredContent"`
				Failed  bool           `json:"isError"`
			} `json:"result"`
		}
		require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
		require.NotNil(t, body.Result)
		return body.Result.Content, body.Result.Failed
	}

	first, _ := replica("original")
	second, driver := replica("original")
	replacement, _ := replica("replacement")
	model := map[string]any{"model": "shared-model"}
	started, failed := invoke(first, "alice", ToolDownloadModel, model)
	require.False(t, failed)
	id := started["job"].(map[string]any)["id"].(string)
	job := map[string]any{"id": id}
	same, failed := invoke(second, "alice", ToolDownloadModel, model)
	require.False(t, failed)
	require.Equal(t, id, same["job"].(map[string]any)["id"])
	for _, tool := range []string{ToolGetJob, ToolCancelJob} {
		_, failed := invoke(second, "bob", tool, job)
		require.True(t, failed)
		_, failed = invoke(replacement, "alice", tool, job)
		require.True(t, failed)
		driver.restricted.Store(true)
		_, failed = invoke(second, "alice", tool, job)
		require.True(t, failed)
		driver.restricted.Store(false)
	}
	snapshot, failed := invoke(second, "alice", ToolGetJob, job)
	require.False(t, failed)
	require.Equal(t, id, snapshot["id"])
	_, failed = invoke(second, "alice", ToolCancelJob, job)
	require.False(t, failed)
	require.Eventually(t, func() bool {
		snapshot, failed := invoke(second, "alice", ToolGetJob, job)
		return !failed && snapshot["phase"] == "cancelled"
	}, 5*time.Second, 25*time.Millisecond)
	require.Eventually(t, func() bool {
		_, failed := invoke(second, "alice", ToolGetJob, job)
		return failed
	}, 5*time.Second, 50*time.Millisecond)
}
