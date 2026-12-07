package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/giantswarm/mcp-toolkit/httpx"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/model-manager/internal/api"
	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
)

// downBackend is a backend whose upstream never answers.
type downBackend struct{}

func (downBackend) JobScope(context.Context) string { return "unavailable-backend" }

func (downBackend) Name() backend.Name                 { return backend.NameOllama }
func (downBackend) Capabilities() backend.Capabilities { return backend.Capabilities{} }
func (downBackend) Info(context.Context) backend.Info {
	return backend.Info{Backend: backend.NameOllama, Healthy: false, Message: "connection refused"}
}
func (downBackend) ListModels(context.Context) ([]backend.Model, error) { return nil, nil }
func (downBackend) GetModel(context.Context, string) (*backend.Model, error) {
	return nil, backend.ErrNotFound
}
func (downBackend) ListLoaded(context.Context) ([]backend.LoadedModel, error) { return nil, nil }
func (downBackend) Pull(context.Context, backend.PullRequest, func(backend.Progress)) error {
	return backend.ErrUnsupported
}
func (downBackend) Delete(context.Context, string) error            { return backend.ErrUnsupported }
func (downBackend) Load(context.Context, backend.LoadRequest) error { return backend.ErrUnsupported }
func (downBackend) Unload(context.Context, string) error            { return backend.ErrUnsupported }
func (downBackend) AgentEndpoint(model string) backend.AgentEndpoint {
	return backend.AgentEndpoint{Provider: "Ollama", Model: model}
}

func TestReadinessDoesNotTrackBackend(t *testing.T) {
	svc := service.New([]backend.Backend{downBackend{}}, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	srv, err := New(Config{Addr: "127.0.0.1:0", MCPEnabled: true}, svc, api.NewREST(svc, buildinfo.Info{Version: "test"}, nil), api.NewMCPServer(svc, buildinfo.Info{Version: "test"}), nil)
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	get := func(path string) int {
		resp, err := http.Get(ts.URL + path)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusOK, get("/healthz"))
	assert.Equal(t, http.StatusOK, get("/readyz"), "the API stays ready while the backend is down")
	assert.Equal(t, http.StatusServiceUnavailable, get("/backendz"), "the backend probe reports the outage")
	assert.Equal(t, http.StatusOK, get("/api/v1/backend"), "clients can still read healthy=false")
}

// A body beyond the bound is refused, and the endpoint keeps answering.
func TestMCPBodyIsBounded(t *testing.T) {
	svc := service.New([]backend.Backend{downBackend{}}, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	srv, err := New(Config{Addr: "127.0.0.1:0", MCPEnabled: true}, svc, api.NewREST(svc, buildinfo.Info{Version: "test"}, nil), api.NewMCPServer(svc, buildinfo.Info{Version: "test"}), nil)
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	post := func(body string) int {
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("x", maxBodyBytes) + `"}}`
	assert.GreaterOrEqual(t, post(big), 400)
	assert.Equal(t, http.StatusOK, post(`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`))
}

func TestMCPNativeStatelessCompatibilityAndOrigin(t *testing.T) {
	svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	server, err := New(Config{MCPEnabled: true}, svc, api.NewREST(svc, buildinfo.Info{Version: "test"}, nil), api.NewMCPServer(svc, buildinfo.Info{Version: "test"}), nil)
	require.NoError(t, err)
	host := httptest.NewServer(server.Handler())
	defer host.Close()
	post := func(version, body string) *http.Response {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, host.URL+"/mcp", strings.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("MCP-Protocol-Version", version)
		response, err := host.Client().Do(request)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, response.Body.Close()) })
		return response
	}
	for _, version := range []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"} {
		t.Run(version, func(t *testing.T) {
			initialized := post(version, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+version+`","capabilities":{},"clientInfo":{"name":"older-client","version":"test"}}}`)
			require.Equal(t, http.StatusOK, initialized.StatusCode)
			require.Empty(t, initialized.Header.Get("Mcp-Session-Id"))
			result := post(version, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_info","arguments":{}}}`)
			require.Equal(t, http.StatusOK, result.StatusCode)
			encoded, err := io.ReadAll(result.Body)
			require.NoError(t, err)
			require.Contains(t, string(encoded), "backends")
			require.NotContains(t, string(encoded), `"error":`)
		})
	}
	t.Run("2026-07-28", func(t *testing.T) {
		native, err := client.NewStreamableHttpClient(host.URL + "/mcp")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, native.Close()) })
		require.NoError(t, native.Start(t.Context()))
		initialized, err := native.Initialize(t.Context(), mcp.InitializeRequest{})
		require.NoError(t, err)
		require.Equal(t, mcp.ProtocolVersion20260728, initialized.ProtocolVersion)
		discovered, err := native.Discover(t.Context(), mcp.DiscoverRequest{})
		require.NoError(t, err)
		require.Contains(t, discovered.SupportedVersions, mcp.ProtocolVersion20260728)
		request := mcp.CallToolRequest{}
		request.Params.Name = api.ToolGetInfo
		result, err := native.CallTool(t.Context(), request)
		require.NoError(t, err)
		require.False(t, result.IsError)
		require.True(t, result.ResultType.IsComplete())
		require.Contains(t, result.Content[0].(mcp.TextContent).Text, "backends")
	})
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		request, err := http.NewRequestWithContext(t.Context(), method, host.URL+"/mcp", nil)
		require.NoError(t, err)
		request.Header.Set("Origin", "https://attacker.example")
		request.Header.Set("Sec-Fetch-Site", "same-origin")
		response, err := host.Client().Do(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusForbidden, response.StatusCode)
	}
}

// A proxy in the same pod forwards to the loopback listener with the public
// Host: refused until it is an allowed host, by the origin check and by
// mcp-go's DNS rebinding check alike. A trusted browser origin is served.
func TestMCPOriginPolicy(t *testing.T) {
	const publicHost = "model-manager.example.test"
	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`
	svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	post := func(t *testing.T, origins httpx.OriginPolicy, host, origin string) int {
		t.Helper()
		server, err := New(Config{MCPEnabled: true, Origins: origins}, svc, api.NewREST(svc, buildinfo.Info{Version: "test"}, nil), api.NewMCPServer(svc, buildinfo.Info{Version: "test"}), nil)
		require.NoError(t, err)
		listener := httptest.NewServer(server.Handler())
		defer listener.Close()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, listener.URL+"/mcp", strings.NewReader(initialize))
		require.NoError(t, err)
		request.Host = host
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		response, err := listener.Client().Do(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		return response.StatusCode
	}

	assert.Equal(t, http.StatusForbidden, post(t, httpx.OriginPolicy{}, publicHost, ""))
	assert.Equal(t, http.StatusOK, post(t, httpx.OriginPolicy{AllowedHosts: []string{publicHost}}, publicHost, ""))
	trusted := httpx.OriginPolicy{TrustedOrigins: []string{"https://portal.example.test"}}
	assert.Equal(t, http.StatusOK, post(t, trusted, "localhost", "https://portal.example.test"))
	assert.Equal(t, http.StatusForbidden, post(t, trusted, "localhost", "https://attacker.example.test"))

	_, err := New(Config{MCPEnabled: true, Origins: httpx.OriginPolicy{TrustedOrigins: []string{"portal.example.test"}}}, svc, api.NewREST(svc, buildinfo.Info{Version: "test"}, nil), api.NewMCPServer(svc, buildinfo.Info{Version: "test"}), nil)
	require.Error(t, err)
}

// The REST API answers the callers the MCP endpoint answers, with the same
// Host and Origin checks and body bound; the probes stay open.
func TestRESTOriginPolicyAndBodyBound(t *testing.T) {
	const publicHost = "model-manager.example.test"
	svc := service.New([]backend.Backend{downBackend{}}, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	serve := func(t *testing.T, origins httpx.OriginPolicy) *httptest.Server {
		t.Helper()
		server, err := New(Config{Origins: origins}, svc, api.NewREST(svc, buildinfo.Info{Version: "test"}, nil), nil, nil)
		require.NoError(t, err)
		listener := httptest.NewServer(server.Handler())
		t.Cleanup(listener.Close)
		return listener
	}
	call := func(t *testing.T, listener *httptest.Server, method, path, host string, header map[string]string, body io.Reader) int {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), method, listener.URL+path, body)
		require.NoError(t, err)
		if host != "" {
			request.Host = host
		}
		for name, value := range header {
			request.Header.Set(name, value)
		}
		response, err := listener.Client().Do(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		return response.StatusCode
	}

	open := serve(t, httpx.OriginPolicy{TrustedOrigins: []string{"https://portal.example.test"}})
	require.Equal(t, http.StatusOK, call(t, open, http.MethodGet, "/api/v1/backend", "", nil, nil), "a server-side caller sends no Origin")
	require.Equal(t, http.StatusOK, call(t, open, http.MethodGet, "/api/v1/backend", "", map[string]string{"Origin": "https://portal.example.test"}, nil))
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		require.Equal(t, http.StatusForbidden, call(t, open, method, "/api/v1/models/x", "", map[string]string{"Origin": "https://attacker.example.test"}, nil), method)
	}
	require.Equal(t, http.StatusForbidden, call(t, open, http.MethodGet, "/api/v1/backend", "", map[string]string{"Sec-Fetch-Site": "cross-site"}, nil))
	require.Equal(t, http.StatusOK, call(t, open, http.MethodGet, "/healthz", "", map[string]string{"Origin": "https://attacker.example.test"}, nil), "the probes stay open")

	big := `{"model":"` + strings.Repeat("x", maxBodyBytes) + `"}`
	require.Equal(t, http.StatusRequestEntityTooLarge, call(t, open, http.MethodPost, "/api/v1/models/pull", "", map[string]string{"Content-Type": "application/json"}, strings.NewReader(big)))

	listed := serve(t, httpx.OriginPolicy{AllowedHosts: []string{publicHost}})
	require.Equal(t, http.StatusOK, call(t, listed, http.MethodGet, "/api/v1/backend", publicHost, nil, nil))
	require.Equal(t, http.StatusForbidden, call(t, listed, http.MethodGet, "/api/v1/backend", "other.example.test", nil, nil))

	_, err := New(Config{Origins: httpx.OriginPolicy{TrustedOrigins: []string{"portal.example.test"}}}, svc, api.NewREST(svc, buildinfo.Info{Version: "test"}, nil), nil, nil)
	require.Error(t, err, "an invalid trusted origin fails with the MCP endpoint off too")
}
