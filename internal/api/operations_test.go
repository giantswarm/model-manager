package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
	"github.com/giantswarm/model-manager/internal/wiring"
)

// operationInputs are the input types both transports register.
var operationInputs = []any{
	GetInfoInput{}, GetBackendInput{}, ListBackendsInput{}, ListModelsInput{}, GetModelInput{},
	ListLoadedModelsInput{}, ListPresetsInput{}, SearchModelsInput{}, CheckFitInput{}, ListNodesInput{},
	ListJobsInput{}, GetJobInput{},
	PullModelInput{}, LoadModelInput{}, UnloadModelInput{}, DeleteModelInput{}, WireModelInput{}, UnwireModelInput{},
	CancelJobInput{}, StopDownloadInput{}, AddBackendInput{}, RemoveBackendInput{},
}

// huma and mcp-go read different tags for a field's description and enum:
// both must say the same, or the REST document and the tool schema differ.
func TestOperationTagsAgree(t *testing.T) {
	for _, input := range operationInputs {
		typ := reflect.TypeOf(input)
		for _, field := range reflect.VisibleFields(typ) {
			if field.Anonymous {
				continue
			}
			name := typ.Name() + "." + field.Name
			require.NotEmpty(t, field.Tag.Get("doc"), name)
			require.Equal(t, field.Tag.Get("doc"), field.Tag.Get("jsonschema_description"), name)

			var enums []string
			for part := range strings.SplitSeq(field.Tag.Get("jsonschema"), ",") {
				if value, ok := strings.CutPrefix(part, "enum="); ok {
					enums = append(enums, value)
				}
			}
			if enum := field.Tag.Get("enum"); enum != "" || len(enums) > 0 {
				require.Equal(t, strings.Split(enum, ","), enums, name)
			}
		}
	}

	limit, _ := reflect.TypeFor[SearchModelsInput]().FieldByName("Limit")
	require.Equal(t, fmt.Sprintf("Maximum results (default %d, max %d)", backend.SearchLimitDefault, backend.SearchLimitMax), limit.Tag.Get("doc"))
	placement, _ := reflect.TypeFor[CheckFitInput]().FieldByName("Placement")
	require.Equal(t, backend.PlacementCopies+","+backend.PlacementSplit, placement.Tag.Get("enum"))
}

// transports serves one service over REST and MCP.
type transports struct {
	rest *httptest.Server
	mcp  *mcpserver.MCPServer
}

// answer is one transport's answer: the JSON body (REST) or structured
// content (MCP) on success, the error code on failure.
type answer struct {
	body any
	code string
}

func (tr *transports) restCall(t *testing.T, method, path string, body any) (int, answer) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(t.Context(), method, tr.rest.URL+path, reader)
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	var decoded any
	require.NoError(t, json.NewDecoder(response.Body).Decode(&decoded))
	if response.StatusCode >= 400 {
		require.Equal(t, "application/problem+json", response.Header.Get("Content-Type"))
		return response.StatusCode, answer{code: decoded.(map[string]any)["error"].(map[string]any)["code"].(string)}
	}
	return response.StatusCode, answer{body: decoded}
}

func (tr *transports) mcpCall(t *testing.T, tool string, args map[string]any) answer {
	t.Helper()
	params := map[string]any{"name": tool}
	if args != nil {
		params["arguments"] = args
	}
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	require.NoError(t, err)
	encoded, err := json.Marshal(tr.mcp.HandleMessage(t.Context(), raw))
	require.NoError(t, err)
	var parsed struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			StructuredContent any `json:"structuredContent"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(encoded, &parsed), string(encoded))
	require.NotEmpty(t, parsed.Result.Content, string(encoded))
	text := parsed.Result.Content[0].Text
	if parsed.Result.IsError {
		code, _, found := strings.Cut(text, ": ")
		require.True(t, found, text)
		return answer{code: code}
	}
	var copied any
	require.NoError(t, json.Unmarshal([]byte(text), &copied))
	require.Equal(t, parsed.Result.StructuredContent, copied, "the text is a copy of the structured content")
	return answer{body: parsed.Result.StructuredContent}
}

// Every read operation answers the same body on both transports, and the same
// code when it fails.
func TestReadOperationsAnswerAlikeOnBothTransports(t *testing.T) {
	fb := newFakeBackend()
	fb.models["hf.co/org/repo:Q4_K_M"] = backend.Model{Name: "hf.co/org/repo:Q4_K_M", SizeBytes: 1, Family: "qwen3"}
	svc := service.New([]backend.Backend{fb}, jobs.NewManager(jobs.WithAnonymousAccess(true)), newFakeWirer(), &service.WiringInfo{Namespace: "kagent", APIVersion: wiring.DefaultAPIVersion}, service.Config{AutoWire: true}, nil)
	build := buildinfo.Info{Version: "test", Commit: "abc", Date: "today"}
	mux := http.NewServeMux()
	NewREST(svc, build, nil).Register(mux)
	rest := httptest.NewServer(mux)
	t.Cleanup(rest.Close)
	tr := &transports{rest: rest, mcp: NewMCPServer(svc, build)}

	for _, test := range []struct {
		tool   string
		args   map[string]any
		method string
		path   string
		body   any
		status int
		code   string
	}{
		{tool: ToolGetInfo, method: http.MethodGet, path: "/info", status: http.StatusOK},
		{tool: ToolGetBackend, method: http.MethodGet, path: "/backend", status: http.StatusOK},
		{tool: ToolGetBackend, args: map[string]any{"backend": "nope"}, method: http.MethodGet, path: "/backend?backend=nope", status: http.StatusBadRequest, code: "invalid_request"},
		{tool: ToolListBackends, method: http.MethodGet, path: "/backends", status: http.StatusOK},
		{tool: ToolListModels, method: http.MethodGet, path: "/models", status: http.StatusOK},
		{tool: ToolGetModel, args: map[string]any{"model": "hf.co/org/repo:Q4_K_M"}, method: http.MethodGet, path: "/models/hf.co%2Forg%2Frepo:Q4_K_M", status: http.StatusOK},
		{tool: ToolGetModel, args: map[string]any{"model": "missing:1b"}, method: http.MethodGet, path: "/models/missing:1b", status: http.StatusNotFound, code: "not_found"},
		{tool: ToolListLoadedModels, method: http.MethodGet, path: "/loaded", status: http.StatusOK},
		{tool: ToolListPresets, method: http.MethodGet, path: "/presets", status: http.StatusNotImplemented, code: "unsupported"},
		{tool: ToolSearchModels, args: map[string]any{"query": "tiny"}, method: http.MethodGet, path: "/search?q=tiny", status: http.StatusNotImplemented, code: "unsupported"},
		{tool: ToolSearchModels, args: map[string]any{"query": "tiny", "limit": -1}, method: http.MethodGet, path: "/search?q=tiny&limit=-1", status: http.StatusBadRequest, code: "invalid_request"},
		{tool: ToolCheckFit, args: map[string]any{"model": "org/tiny"}, method: http.MethodPost, path: "/models/fit-check", body: map[string]any{"model": "org/tiny"}, status: http.StatusNotImplemented, code: "unsupported"},
		{tool: ToolCheckFit, args: map[string]any{}, method: http.MethodPost, path: "/models/fit-check", body: map[string]any{}, status: http.StatusBadRequest, code: "invalid_request"},
		{tool: ToolListNodes, method: http.MethodGet, path: "/nodes", status: http.StatusNotImplemented, code: "unsupported"},
		{tool: ToolListJobs, method: http.MethodGet, path: "/jobs", status: http.StatusOK},
		{tool: ToolGetJob, args: map[string]any{"id": "nope"}, method: http.MethodGet, path: "/jobs/nope", status: http.StatusNotFound, code: "not_found"},
	} {
		t.Run(test.tool+" "+test.path, func(t *testing.T) {
			status, overREST := tr.restCall(t, test.method, Prefix+test.path, test.body)
			require.Equal(t, test.status, status)
			require.Equal(t, test.code, overREST.code)
			require.Equal(t, overREST, tr.mcpCall(t, test.tool, test.args))
		})
	}
}

// A body member no schema declares is refused on both transports before the
// operation runs: REST with 422 invalid_request, MCP with a tool error that
// names it (SEP-1303).
func TestUnknownMembersAreRefusedOnBothTransports(t *testing.T) {
	f := newFixture(t, true)
	status, body := f.do(t, http.MethodPost, Prefix+"/models/fit-check", map[string]any{"model": "org/tiny", "keepAlive": "5m"})
	require.Equal(t, http.StatusUnprocessableEntity, status)
	detail := body["error"].(map[string]any)
	require.Equal(t, "invalid_request", detail["code"])
	require.Contains(t, detail["message"], "keepAlive")
	require.NotContains(t, fmt.Sprint(body), "5m", "the refusal does not repeat the request's values")

	text, isErr := callTool(t, NewMCPServer(f.svc, buildinfo.Info{Version: "test"}), ToolCheckFit, map[string]any{"model": "org/tiny", "keepAlive": "5m"})
	require.True(t, isErr)
	require.Contains(t, text, "keepAlive")
}

// newTransports serves a fresh service holding one model over both
// transports.
func newTransports(t *testing.T) *transports {
	t.Helper()
	fb := newFakeBackend()
	fb.models["hf.co/org/repo:Q4_K_M"] = backend.Model{Name: "hf.co/org/repo:Q4_K_M", SizeBytes: 1, Family: "qwen3"}
	svc := service.New([]backend.Backend{fb}, jobs.NewManager(jobs.WithAnonymousAccess(true)), newFakeWirer(), &service.WiringInfo{Namespace: "kagent", APIVersion: wiring.DefaultAPIVersion}, service.Config{AutoWire: true}, nil)
	build := buildinfo.Info{Version: "test"}
	mux := http.NewServeMux()
	NewREST(svc, build, nil).Register(mux)
	rest := httptest.NewServer(mux)
	t.Cleanup(rest.Close)
	return &transports{rest: rest, mcp: NewMCPServer(svc, build)}
}

// Every write operation answers the same body on both transports, each
// from the same starting state, and the same code when it fails. REST takes
// dryRun and mode like the tools.
func TestWriteOperationsAnswerAlikeOnBothTransports(t *testing.T) {
	const model = "hf.co/org/repo:Q4_K_M"
	const encoded = "/models/hf.co%2Forg%2Frepo:Q4_K_M"
	for _, test := range []struct {
		name   string
		tool   string
		args   map[string]any
		method string
		path   string
		body   any
		status int
		code   string
		// schemaRefusal: mcp-go refuses the arguments before the handler
		// runs, with its own text and no invalid_request prefix.
		schemaRefusal bool
	}{
		{name: "pull dry run", tool: ToolPullModel, args: map[string]any{"model": "new:1b", "dryRun": true}, method: http.MethodPost, path: "/models/pull", status: http.StatusOK},
		{name: "pull commit", tool: ToolPullModel, args: map[string]any{"model": "new:1b", "mode": "commit"}, method: http.MethodPost, path: "/models/pull", status: http.StatusNotImplemented, code: "unsupported"},
		{name: "pull without model", tool: ToolPullModel, args: map[string]any{}, method: http.MethodPost, path: "/models/pull", status: http.StatusUnprocessableEntity, code: "invalid_request", schemaRefusal: true},
		{name: "load", tool: ToolLoadModel, args: map[string]any{"model": model}, method: http.MethodPost, path: "/models/load", status: http.StatusOK},
		{name: "load dry run", tool: ToolLoadModel, args: map[string]any{"model": model, "dryRun": true}, method: http.MethodPost, path: "/models/load", status: http.StatusOK},
		{name: "load commit without GitHub", tool: ToolLoadModel, args: map[string]any{"model": model, "mode": "commit"}, method: http.MethodPost, path: "/models/load", status: http.StatusNotImplemented, code: "unsupported"},
		{name: "load neither model nor preset", tool: ToolLoadModel, args: map[string]any{}, method: http.MethodPost, path: "/models/load", status: http.StatusBadRequest, code: "invalid_request"},
		{name: "unload", tool: ToolUnloadModel, args: map[string]any{"model": model}, method: http.MethodPost, path: "/models/unload", status: http.StatusOK},
		{name: "unload dry run", tool: ToolUnloadModel, args: map[string]any{"model": model, "dryRun": true}, method: http.MethodPost, path: "/models/unload", status: http.StatusOK},
		{name: "delete", tool: ToolDeleteModel, args: map[string]any{"model": model}, method: http.MethodDelete, path: encoded, status: http.StatusOK},
		{name: "delete keeping the ModelConfig", tool: ToolDeleteModel, args: map[string]any{"model": model, "unwire": false}, method: http.MethodDelete, path: encoded + "?unwire=false", status: http.StatusOK},
		{name: "delete dry run", tool: ToolDeleteModel, args: map[string]any{"model": model, "dryRun": true}, method: http.MethodDelete, path: encoded + "?dryRun=true", status: http.StatusOK},
		{name: "delete commit", tool: ToolDeleteModel, args: map[string]any{"model": model, "mode": "commit"}, method: http.MethodDelete, path: encoded + "?mode=commit", status: http.StatusNotImplemented, code: "unsupported"},
		{name: "delete missing", tool: ToolDeleteModel, args: map[string]any{"model": "missing:1b"}, method: http.MethodDelete, path: "/models/missing:1b", status: http.StatusNotFound, code: "not_found"},
		{name: "wire", tool: ToolWireModel, args: map[string]any{"model": model}, method: http.MethodPost, path: "/models/wire", status: http.StatusOK},
		{name: "wire dry run", tool: ToolWireModel, args: map[string]any{"model": model, "dryRun": true}, method: http.MethodPost, path: "/models/wire", status: http.StatusOK},
		{name: "unwire", tool: ToolUnwireModel, args: map[string]any{"model": model}, method: http.MethodPost, path: "/models/unwire", status: http.StatusOK},
		{name: "unwire dry run", tool: ToolUnwireModel, args: map[string]any{"model": model, "dryRun": true}, method: http.MethodPost, path: "/models/unwire", status: http.StatusOK},
		{name: "cancel missing job", tool: ToolCancelJob, args: map[string]any{"id": "nope"}, method: http.MethodDelete, path: "/jobs/nope", status: http.StatusNotFound, code: "not_found"},
		{name: "stop download", tool: ToolStopDownload, args: map[string]any{"model": "org/tiny"}, method: http.MethodPost, path: "/models/stop-download", status: http.StatusNotImplemented, code: "unsupported"},
		{name: "add backend without Kubernetes", tool: ToolAddBackend, args: map[string]any{"kind": "lmstudio", "endpoint": "http://lmstudio:1234"}, method: http.MethodPost, path: "/backends", status: http.StatusNotImplemented, code: "unsupported"},
		{name: "add backend commit", tool: ToolAddBackend, args: map[string]any{"kind": "ollama", "mode": "commit"}, method: http.MethodPost, path: "/backends", status: http.StatusNotImplemented, code: "unsupported"},
		{name: "remove backend without Kubernetes", tool: ToolRemoveBackend, args: map[string]any{"name": "other"}, method: http.MethodDelete, path: "/backends/other", status: http.StatusNotImplemented, code: "unsupported"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := test.body
			if body == nil && test.method == http.MethodPost {
				body = test.args
			}
			status, overREST := newTransports(t).restCall(t, test.method, Prefix+test.path, body)
			require.Equal(t, test.status, status)
			require.Equal(t, test.code, overREST.code)
			overMCP := newTransports(t).mcpCall(t, test.tool, test.args)
			if test.schemaRefusal {
				require.NotEmpty(t, overMCP.code)
				return
			}
			require.Equal(t, overREST, overMCP)
		})
	}
}

// A pull answers 202 over REST, the download running on, and the same job
// on MCP; its dry run answers 200.
func TestPullAnswersAcceptedOverREST(t *testing.T) {
	tr := newTransports(t)
	status, overREST := tr.restCall(t, http.MethodPost, Prefix+"/models/pull", map[string]any{"model": "new:1b"})
	require.Equal(t, http.StatusAccepted, status)
	answer := overREST.body.(map[string]any)
	require.Equal(t, false, answer["dryRun"])
	require.Equal(t, true, answer["created"])
	require.Equal(t, "new:1b", answer["job"].(map[string]any)["model"])

	overMCP := newTransports(t).mcpCall(t, ToolPullModel, map[string]any{"model": "new:1b"}).body.(map[string]any)
	require.Equal(t, true, overMCP["created"])
	require.Equal(t, "new:1b", overMCP["job"].(map[string]any)["model"])
}
