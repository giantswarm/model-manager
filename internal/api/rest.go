// Package api exposes the service twice from one process: REST/JSON under
// /api/v1 for the portal backend, and MCP tools for muster. Both map onto the
// same service methods so behavior cannot drift between them.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/giantswarm/mcp-toolkit/httpx"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	spec "github.com/giantswarm/model-manager/api"
	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
)

// Prefix is the REST base path.
const Prefix = "/api/v1"

const maxBodyBytes = 1 << 20

// REST serves the JSON API.
type REST struct {
	svc *service.Service
	log *slog.Logger
}

// NewREST builds the REST handler set.
func NewREST(svc *service.Service, log *slog.Logger) *REST {
	if log == nil {
		log = slog.Default()
	}
	return &REST{svc: svc, log: log}
}

// Register mounts the routes on mux.
func (h *REST) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+Prefix+"/backend", h.getBackend)
	mux.HandleFunc("GET "+Prefix+"/backends", h.listBackends)
	mux.HandleFunc("GET "+Prefix+"/openapi.yaml", h.getOpenAPI)
	mux.HandleFunc("GET "+Prefix+"/models", h.listModels)
	mux.HandleFunc("GET "+Prefix+"/loaded", h.listLoaded)
	mux.HandleFunc("POST "+Prefix+"/models/pull", h.pull)
	mux.HandleFunc("POST "+Prefix+"/models/load", h.load)
	mux.HandleFunc("POST "+Prefix+"/models/unload", h.unload)
	mux.HandleFunc("POST "+Prefix+"/models/wire", h.wire)
	mux.HandleFunc("POST "+Prefix+"/models/unwire", h.unwire)
	mux.HandleFunc("POST "+Prefix+"/models/fit-check", h.fitCheck)
	mux.HandleFunc("POST "+Prefix+"/models/stop-download", h.stopDownload)
	mux.HandleFunc("GET "+Prefix+"/models/{name...}", h.getModel)
	mux.HandleFunc("DELETE "+Prefix+"/models/{name...}", h.deleteModel)
	mux.HandleFunc("GET "+Prefix+"/jobs", h.listJobs)
	mux.HandleFunc("GET "+Prefix+"/jobs/{id}", h.getJob)
	mux.HandleFunc("DELETE "+Prefix+"/jobs/{id}", h.cancelJob)
	// kserve capabilities (501 unsupported when the flag is false).
	mux.HandleFunc("GET "+Prefix+"/presets", h.listPresets)
	mux.HandleFunc("GET "+Prefix+"/search", h.search)
	mux.HandleFunc("GET "+Prefix+"/nodes", h.listNodes)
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

// backendQuery is the optional ?backend= filter of the read routes.
func backendQuery(r *http.Request) string {
	return strings.TrimSpace(r.URL.Query().Get(argBackend))
}

// withErrors adds the per-backend failures of an aggregate read to a body.
func withErrors(body map[string]any, errs service.Errors) map[string]any {
	if len(errs) > 0 {
		failures := make(map[backend.Name]string, len(errs))
		for name := range errs {
			failures[name] = "backend request failed"
		}
		body["errors"] = failures
	}
	return body
}

func (h *REST) getBackend(w http.ResponseWriter, r *http.Request) {
	resp, err := h.svc.Backend(r.Context(), backendQuery(r))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// backendsBody is the body of list_backends and GET /api/v1/backends: the
// backends read and, when there is none, backendsReason — the no_backend
// wording — so an empty list says no backend is registered rather than
// leaving a caller to guess whether the read missed one.
func backendsBody(svc *service.Service, backends []service.BackendResponse) map[string]any {
	body := map[string]any{"backends": backends}
	if len(backends) == 0 {
		body["backendsReason"] = svc.NoBackendReason()
	}
	return body
}

func (h *REST) listBackends(w http.ResponseWriter, r *http.Request) {
	backends, _ := h.svc.Backends(r.Context())
	writeJSON(w, http.StatusOK, backendsBody(h.svc, backends))
}

func (h *REST) getOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(spec.OpenAPI)
}

func (h *REST) listModels(w http.ResponseWriter, r *http.Request) {
	models, errs, err := h.svc.ListModels(r.Context(), backendQuery(r))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, withErrors(map[string]any{"models": models}, errs))
}

func (h *REST) getModel(w http.ResponseWriter, r *http.Request) {
	m, err := h.svc.GetModel(r.Context(), backendQuery(r), r.PathValue("name"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (h *REST) deleteModel(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	unwire := !strings.EqualFold(r.URL.Query().Get("unwire"), "false")
	b, err := h.svc.Delete(r.Context(), backendQuery(r), name, unwire)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{argBackend: b, argModel: name, "deleted": true, "unwired": unwire})
}

func (h *REST) listLoaded(w http.ResponseWriter, r *http.Request) {
	loaded, errs, err := h.svc.ListLoaded(r.Context(), backendQuery(r))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, withErrors(map[string]any{keyLoaded: loaded}, errs))
}

func (h *REST) pull(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeModelRequest(w, r)
	if !ok {
		return
	}
	job, created, err := h.svc.Pull(r.Context(), service.PullOptions{Backend: req.Backend, Model: req.Model, Wire: req.Wire, Preset: req.Preset, Node: req.Node})
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{keyJob: job, "created": created})
}

func (h *REST) load(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeModelRequest(w, r, true)
	if !ok {
		return
	}
	m, err := h.svc.Load(r.Context(), service.LoadOptions{Backend: req.Backend, Model: req.Model, KeepAlive: req.KeepAlive, Preset: req.Preset, Node: req.Node, Placement: req.Placement, Nodes: req.Nodes, Tracing: req.Tracing})
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (h *REST) fitCheck(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeModelRequest(w, r, true)
	if !ok {
		return
	}
	res, err := h.svc.FitCheck(r.Context(), req.Backend, backend.FitRequest{Model: req.Model, Preset: req.Preset, Node: req.Node, Placement: req.Placement, Nodes: req.Nodes})
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *REST) listPresets(w http.ResponseWriter, r *http.Request) {
	presets, errs, err := h.svc.Presets(r.Context(), backendQuery(r))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, withErrors(map[string]any{"presets": presets}, errs))
}

func (h *REST) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 0
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			h.writeError(w, fmt.Errorf("%w: limit must be a non-negative integer", backend.ErrInvalid))
			return
		}
		limit = n
	}
	hits, errs, err := h.svc.Search(r.Context(), backendQuery(r), q.Get("q"), limit)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, withErrors(map[string]any{"query": q.Get("q"), "results": hits}, errs))
}

func (h *REST) listNodes(w http.ResponseWriter, r *http.Request) {
	nodes, errs, err := h.svc.Nodes(r.Context(), backendQuery(r))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, withErrors(map[string]any{"nodes": nodes}, errs))
}

func (h *REST) unload(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeModelRequest(w, r)
	if !ok {
		return
	}
	view, err := h.svc.Unload(r.Context(), req.Backend, req.Model)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (h *REST) stopDownload(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeModelRequest(w, r)
	if !ok {
		return
	}
	b, stopped, err := h.svc.StopDownload(r.Context(), req.Backend, backend.StopDownloadRequest{Ref: req.Model, Preset: req.Preset, Node: req.Node, UID: req.UID, DryRun: req.DryRun})
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, stopDownloadView(b, stopped))
}

func (h *REST) wire(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeModelRequest(w, r)
	if !ok {
		return
	}
	ref, err := h.svc.Wire(r.Context(), req.Backend, req.Model, req.wireOptions())
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{argBackend: ref.Backend, argModel: req.Model, "modelConfig": ref})
}

func (h *REST) unwire(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeModelRequest(w, r)
	if !ok {
		return
	}
	u, err := h.svc.Unwire(r.Context(), req.Backend, req.Model)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, unwiredView(req.Model, u))
}

func (h *REST) listJobs(w http.ResponseWriter, r *http.Request) {
	list, err := h.svc.Jobs(r.Context(), backendQuery(r))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": list})
}

func (h *REST) getJob(w http.ResponseWriter, r *http.Request) {
	job, err := h.svc.Job(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (h *REST) cancelJob(w http.ResponseWriter, r *http.Request) {
	job, err := h.svc.CancelJob(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeError(w, err)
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
		h.writeError(w, fmt.Errorf("%w: read body: %w", backend.ErrInvalid, err))
		return req, false
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		h.writeError(w, fmt.Errorf("%w: JSON body with \"model\" is required", backend.ErrInvalid))
		return req, false
	}
	if err := json.Unmarshal(body, &req); err != nil {
		h.writeError(w, fmt.Errorf("%w: invalid JSON: %v", backend.ErrInvalid, err))
		return req, false
	}
	allowPreset := len(presetOK) > 0 && presetOK[0]
	if strings.TrimSpace(req.Model) == "" && (!allowPreset || strings.TrimSpace(req.Preset) == "") {
		h.writeError(w, fmt.Errorf("%w: \"model\" is required", backend.ErrInvalid))
		return req, false
	}
	return req, true
}

func (h *REST) writeError(w http.ResponseWriter, err error) {
	status, code := statusFor(err)
	if status >= http.StatusInternalServerError {
		h.log.Error("request failed", "status", status, "code", code, "error", err)
	}
	detail := errorDetail{Code: code, Message: publicErrorMessage(err)}
	if grant, ok := errors.AsType[*gitops.ErrGrantRequired](err); ok {
		detail.Apps = []string{grant.App}
	}
	detail.PullRequests = openedPullRequests(err)
	httpx.WriteProblem(w, httpx.Problem{Status: status, Detail: detail.Message, Extensions: map[string]any{"error": detail}})
}

// statusFor maps domain errors to HTTP status and a stable code clients can
// switch on.
func statusFor(err error) (int, string) {
	if _, oversized := errors.AsType[*http.MaxBytesError](err); oversized {
		return http.StatusRequestEntityTooLarge, "request_too_large"
	}
	switch {
	case errors.Is(err, jobs.ErrIdentityRequired):
		// The bearer is valid but names no single client or actor; signing in
		// again with the same client cannot change that.
		return http.StatusForbidden, "forbidden"
	case apierrors.IsUnauthorized(err):
		return http.StatusUnauthorized, "auth_required"
	case errors.Is(err, backend.ErrNotFound), errors.Is(err, jobs.ErrNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, backend.ErrNoBackend):
		return http.StatusPreconditionFailed, "no_backend"
	case errors.Is(err, backend.ErrInvalid):
		return http.StatusBadRequest, "invalid_request"
	case errors.Is(err, backend.ErrUnsupported):
		return http.StatusNotImplemented, "unsupported"
	case isGrantRequired(err):
		// The bearer is valid; the person has not granted a provider App.
		return http.StatusForbidden, statusGrantRequired
	case errors.Is(err, gitops.ErrAuthRequired):
		return http.StatusUnauthorized, "auth_required"
	case errors.Is(err, gitops.ErrRepositoryUnavailable):
		return http.StatusPreconditionFailed, "repository_unavailable"
	case errors.Is(err, backend.ErrGitOpsOwned):
		return http.StatusConflict, "gitops_owned"
	case errors.Is(err, backend.ErrConflict):
		return http.StatusConflict, "conflict"
	case errors.Is(err, backend.ErrUnfit):
		return http.StatusPreconditionFailed, "does_not_fit"
	case errors.Is(err, backend.ErrUnavailable), errors.Is(err, jobs.ErrShuttingDown):
		return http.StatusServiceUnavailable, "unavailable"
	case errors.Is(err, backend.ErrForbidden), apierrors.IsForbidden(err):
		// The cluster refused the caller: their own RBAC decides, not a
		// broken backend, so a client must not retry it.
		return http.StatusForbidden, "forbidden"
	default:
		return http.StatusBadGateway, "backend_error"
	}
}

// openedPullRequests are the URLs of the pull requests a refused commit
// opened before the refusal (gitops.OpenedError), none for any other error.
func openedPullRequests(err error) []string {
	opened, ok := errors.AsType[*gitops.OpenedError](err)
	if !ok {
		return nil
	}
	urls := make([]string, 0, len(opened.PullRequests))
	for _, pr := range opened.PullRequests {
		urls = append(urls, pr.URL)
	}
	return urls
}

func isGrantRequired(err error) bool {
	_, ok := errors.AsType[*gitops.ErrGrantRequired](err)
	return ok
}

func publicErrorMessage(err error) string {
	if errors.Is(err, service.ErrAllBackendsFailed) {
		return service.ErrAllBackendsFailed.Error()
	}
	if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
		return backend.PublicErrorMessage(err)
	}
	status, _ := statusFor(err)
	if status >= http.StatusInternalServerError {
		return backend.PublicErrorMessage(err)
	}
	return err.Error()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
