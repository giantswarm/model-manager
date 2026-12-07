// Package api exposes the service twice from one process: REST/JSON under
// /api/v1 for the portal backend, and MCP tools for muster. Both map onto the
// same operations, with one input and one output type each, so behavior and
// schemas cannot drift between them.
package api

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/giantswarm/mcp-toolkit/openapi"

	spec "github.com/giantswarm/model-manager/api"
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

	post(h, api, ToolPullModel, "/models/pull", h.ops.pullModel)
	post(h, api, ToolLoadModel, "/models/load", h.ops.loadModel)
	post(h, api, ToolUnloadModel, "/models/unload", h.ops.unloadModel)
	post(h, api, ToolWireModel, "/models/wire", h.ops.wireModel)
	post(h, api, ToolUnwireModel, "/models/unwire", h.ops.unwireModel)
	post(h, api, ToolStopDownload, "/models/stop-download", h.ops.stopDownload)
	del(h, api, ToolDeleteModel, "/models/{name}", h.ops.deleteModel)
	del(h, api, ToolCancelJob, "/jobs/{id}", h.ops.cancelJob)
	post(h, api, ToolAddBackend, "/backends", h.ops.addBackend)
	del(h, api, ToolRemoveBackend, "/backends/{name}", h.ops.removeBackend)

	mux.HandleFunc("GET "+Prefix+"/openapi.yaml", h.getOpenAPI)
}

// output is a REST answer: the operation's output as the JSON body, with
// the status its output names (statused), else 200.
type output[O any] struct {
	Status int
	Body   *O
}

// statused is an output that names its REST status.
type statused interface{ status() int }

func respond[O any](out *O) *output[O] {
	answer := &output[O]{Status: http.StatusOK, Body: out}
	if s, ok := any(out).(statused); ok {
		answer.Status = s.status()
	}
	return answer
}

// requestBody is the input of a route that takes the operation's input as
// its JSON body.
type requestBody[I any] struct {
	Body I
}

// get registers an operation as a GET route whose input is its path and
// query parameters.
func get[I, O any](h *REST, api huma.API, tool, path string, run func(context.Context, I) (*O, error)) {
	params(h, api, http.MethodGet, tool, path, run)
}

// del registers an operation as a DELETE route whose input is its path and
// query parameters.
func del[I, O any](h *REST, api huma.API, tool, path string, run func(context.Context, I) (*O, error)) {
	params(h, api, http.MethodDelete, tool, path, run)
}

func params[I, O any](h *REST, api huma.API, method, tool, path string, run func(context.Context, I) (*O, error)) {
	huma.Register(api, huma.Operation{OperationID: tool, Method: method, Path: Prefix + path}, func(ctx context.Context, in *I) (*output[O], error) {
		out, err := run(ctx, *in)
		if err != nil {
			return nil, h.problem(ctx, err)
		}
		return respond(out), nil
	})
}

// post registers an operation as a POST route whose input is the JSON body.
func post[I, O any](h *REST, api huma.API, tool, path string, run func(context.Context, I) (*O, error)) {
	huma.Register(api, huma.Operation{OperationID: tool, Method: http.MethodPost, Path: Prefix + path, MaxBodyBytes: maxBodyBytes}, func(ctx context.Context, in *requestBody[I]) (*output[O], error) {
		out, err := run(ctx, in.Body)
		if err != nil {
			return nil, h.problem(ctx, err)
		}
		return respond(out), nil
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
