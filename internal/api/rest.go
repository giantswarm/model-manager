// Package api exposes the service twice from one process: REST/JSON under
// /api/v1 for the portal backend, and MCP tools for muster. Both map onto the
// same service methods so behavior cannot drift between them.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/giantswarm/mcp-toolkit/httpx"
	"github.com/giantswarm/mcp-toolkit/openapi"

	spec "github.com/giantswarm/model-manager/api"
	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/service"
)

// Prefix is the REST base path.
const Prefix = "/api/v1"

const maxBodyBytes = 1 << 20

// REST serves the JSON API.
type REST struct {
	ops *operations
	log *slog.Logger
}

// NewREST builds the REST handler set over the operations NewMCPServer
// registers as tools; build is what GET /api/v1/info reports.
func NewREST(svc *service.Service, build buildinfo.Info, log *slog.Logger, opts ...Option) *REST {
	if log == nil {
		log = slog.Default()
	}
	return &REST{ops: newOperations(svc, build, opts...), log: log}
}

// Register mounts the routes on mux.
func (h *REST) Register(mux *http.ServeMux) {
	config := openapi.Config("model-manager", "v1")
	config.Transformers = append(config.Transformers, h.refusal)
	api := humago.New(mux, config)

	get(h, api, ToolGetInfo, "/info", h.ops.getInfo)
	get(h, api, ToolGetBackend, "/backend", h.ops.getBackend)
	get(h, api, ToolListBackends, "/backends", h.ops.listBackends)
	get(h, api, ToolListModels, "/models", h.ops.listModels)
	get(h, api, ToolGetModel, "/models/{name}", h.ops.getModel)
	get(h, api, ToolListLoadedModels, "/loaded", h.ops.listLoadedModels)
	get(h, api, ToolListJobs, "/jobs", h.ops.listJobs)
	get(h, api, ToolGetJob, "/jobs/{id}", h.ops.getJob)
	// kserve capabilities (501 unsupported on other backends).
	get(h, api, ToolListPresets, "/presets", h.ops.listPresets)
	get(h, api, ToolSearchModels, "/search", h.ops.searchModels)
	get(h, api, ToolListNodes, "/nodes", h.ops.listNodes)
	post(h, api, ToolCheckFit, "/models/fit-check", h.ops.checkFit)

	mux.HandleFunc("GET "+Prefix+"/openapi.yaml", h.getOpenAPI)
	mux.HandleFunc("POST "+Prefix+"/models/pull", h.pull)
	mux.HandleFunc("POST "+Prefix+"/models/load", h.load)
	mux.HandleFunc("POST "+Prefix+"/models/unload", h.unload)
	mux.HandleFunc("POST "+Prefix+"/models/wire", h.wire)
	mux.HandleFunc("POST "+Prefix+"/models/unwire", h.unwire)
	mux.HandleFunc("POST "+Prefix+"/models/stop-download", h.stopDownload)
	mux.HandleFunc("DELETE "+Prefix+"/models/{name...}", h.deleteModel)
	mux.HandleFunc("DELETE "+Prefix+"/jobs/{id}", h.cancelJob)
}

// output is a REST answer: the operation's output as the JSON body.
type output[O any] struct {
	Body *O
}

// requestBody is the input of a route that takes the operation's input as
// its JSON body.
type requestBody[I any] struct {
	Body I
}

// get registers an operation as a GET route whose input is its path and
// query parameters.
func get[I, O any](h *REST, api huma.API, tool, path string, run func(context.Context, I) (*O, error)) {
	huma.Register(api, huma.Operation{OperationID: tool, Method: http.MethodGet, Path: Prefix + path}, func(ctx context.Context, in *I) (*output[O], error) {
		out, err := run(ctx, *in)
		if err != nil {
			return nil, h.problem(ctx, err)
		}
		return &output[O]{Body: out}, nil
	})
}

// post registers an operation as a POST route whose input is the JSON body.
func post[I, O any](h *REST, api huma.API, tool, path string, run func(context.Context, I) (*O, error)) {
	huma.Register(api, huma.Operation{OperationID: tool, Method: http.MethodPost, Path: Prefix + path, MaxBodyBytes: maxBodyBytes}, func(ctx context.Context, in *requestBody[I]) (*output[O], error) {
		out, err := run(ctx, in.Body)
		if err != nil {
			return nil, h.problem(ctx, err)
		}
		return &output[O]{Body: out}, nil
	})
}

// problem is err's problem details, logged when the fault is a server's.
func (h *REST) problem(ctx context.Context, err error) *problem {
	p := newProblem(ctx, err)
	if p.Status >= http.StatusInternalServerError {
		h.log.ErrorContext(ctx, "request failed", "status", p.Status, "code", p.Err.Code, "error", err)
	}
	return p
}

// refusal answers huma's own errors (a refused body or parameter, a response
// it could not write) like an operation's, through classify.
func (h *REST) refusal(ctx huma.Context, _ string, body any) (any, error) {
	if refused, ok := body.(*huma.ErrorModel); ok {
		return h.problem(ctx.Context(), refused), nil
	}
	return body, nil
}

// modelRequest is the body of the mutating model routes. Backend names the
// driver the request addresses; empty resolves the reference across the
// configured backends (pull: the default backend).
type modelRequest struct {
	Backend   string `json:"backend,omitempty"`
	Model     string `json:"model"`
	Wire      *bool  `json:"wire,omitempty"`
	KeepAlive string `json:"keepAlive,omitempty"`
	// Preset / Node are kserve concerns: the serving preset to use and the
	// node to pull to / serve on.
	Preset string `json:"preset,omitempty"`
	Node   string `json:"node,omitempty"`
	// Placement and Nodes place the model (kserve load, fit): split across
	// the nodes of a fast link, or copies, one on each of the nodes.
	Placement string   `json:"placement,omitempty"`
	Nodes     []string `json:"nodes,omitempty"`
	// Tracing switches the served model's trace export on (kserve load);
	// off by default.
	Tracing bool `json:"tracing,omitempty"`
	// The API-key shape of a wired ModelConfig (wire): the caller's token
	// forwarded, or a static key in a Secret of the caller's. Mutually
	// exclusive; neither leaves the decision to the backend.
	APIKeyPassthrough bool   `json:"apiKeyPassthrough,omitempty"`
	APIKeySecret      string `json:"apiKeySecret,omitempty"`
	APIKeySecretKey   string `json:"apiKeySecretKey,omitempty"`
	// UID and DryRun are stop-download's: the download Job's uid it must
	// match, and a delete the cluster checks without performing it.
	UID    string `json:"uid,omitempty"`
	DryRun bool   `json:"dryRun,omitempty"`
}

// wireOptions is the request's say on the wired ModelConfig's API key.
func (r modelRequest) wireOptions() backend.WireOptions {
	return backend.WireOptions{APIKeyPassthrough: r.APIKeyPassthrough, APIKeySecret: r.APIKeySecret, APIKeySecretKey: r.APIKeySecretKey}
}

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Apps are the provider Apps (muster's names) the person must grant,
	// with code grant_required.
	Apps []string `json:"apps,omitempty"`
	// PullRequests are the pull requests a commit opened in the repositories
	// before the one it was refused in: they stay open.
	PullRequests []string `json:"pullRequests,omitempty"`
}

func (h *REST) getOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(spec.OpenAPI)
}

func (h *REST) deleteModel(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	unwire := !strings.EqualFold(r.URL.Query().Get("unwire"), "false")
	b, err := h.ops.svc.Delete(r.Context(), backendQuery(r), name, unwire)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{argBackend: b, argModel: name, "deleted": true, "unwired": unwire})
}

func (h *REST) pull(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeModelRequest(w, r)
	if !ok {
		return
	}
	job, created, err := h.ops.svc.Pull(r.Context(), service.PullOptions{Backend: req.Backend, Model: req.Model, Wire: req.Wire, Preset: req.Preset, Node: req.Node})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{keyJob: job, "created": created})
}

func (h *REST) load(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeModelRequest(w, r, true)
	if !ok {
		return
	}
	m, err := h.ops.svc.Load(r.Context(), service.LoadOptions{Backend: req.Backend, Model: req.Model, KeepAlive: req.KeepAlive, Preset: req.Preset, Node: req.Node, Placement: req.Placement, Nodes: req.Nodes, Tracing: req.Tracing})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (h *REST) unload(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeModelRequest(w, r)
	if !ok {
		return
	}
	view, err := h.ops.svc.Unload(r.Context(), req.Backend, req.Model)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (h *REST) stopDownload(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeModelRequest(w, r)
	if !ok {
		return
	}
	b, stopped, err := h.ops.svc.StopDownload(r.Context(), req.Backend, backend.StopDownloadRequest{Ref: req.Model, Preset: req.Preset, Node: req.Node, UID: req.UID, DryRun: req.DryRun})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, stopDownloadView(b, stopped))
}

func (h *REST) wire(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeModelRequest(w, r)
	if !ok {
		return
	}
	ref, err := h.ops.svc.Wire(r.Context(), req.Backend, req.Model, req.wireOptions())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{argBackend: ref.Backend, argModel: req.Model, "modelConfig": ref})
}

func (h *REST) unwire(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeModelRequest(w, r)
	if !ok {
		return
	}
	u, err := h.ops.svc.Unwire(r.Context(), req.Backend, req.Model)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, unwiredView(req.Model, u))
}

func (h *REST) cancelJob(w http.ResponseWriter, r *http.Request) {
	job, err := h.ops.svc.CancelJob(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// decodeModelRequest reads the JSON body. presetOK lets "preset" stand in for
// "model" (load / fit-check on preset-driven backends).
func (h *REST) decodeModelRequest(w http.ResponseWriter, r *http.Request, presetOK ...bool) (modelRequest, bool) {
	var req modelRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		h.writeError(w, r, fmt.Errorf("%w: read body: %w", backend.ErrInvalid, err))
		return req, false
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		h.writeError(w, r, fmt.Errorf("%w: JSON body with \"model\" is required", backend.ErrInvalid))
		return req, false
	}
	if err := json.Unmarshal(body, &req); err != nil {
		h.writeError(w, r, fmt.Errorf("%w: invalid JSON: %v", backend.ErrInvalid, err))
		return req, false
	}
	allowPreset := len(presetOK) > 0 && presetOK[0]
	if strings.TrimSpace(req.Model) == "" && (!allowPreset || strings.TrimSpace(req.Preset) == "") {
		h.writeError(w, r, fmt.Errorf("%w: \"model\" is required", backend.ErrInvalid))
		return req, false
	}
	return req, true
}

func (h *REST) writeError(w http.ResponseWriter, r *http.Request, err error) {
	p := h.problem(r.Context(), err)
	httpx.WriteProblem(w, httpx.Problem{Status: p.Status, Detail: p.Detail, Extensions: map[string]any{"error": p.Err}})
}

// backendQuery is the optional ?backend= filter.
func backendQuery(r *http.Request) string {
	return strings.TrimSpace(r.URL.Query().Get(argBackend))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
