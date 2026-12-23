// Package api exposes the service twice from one process: REST/JSON under
// /api/v1 for the portal backend, and MCP tools for muster. Both map onto the
// same operations. REST keeps the published v1 request schemas.
package api

import (
	"context"
	"log/slog"
	"net/http"
	"reflect"
	"strings"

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
	h.mount(mux)
	mux.HandleFunc("GET "+Prefix+"/openapi.yaml", h.getOpenAPI)
}

// mount registers the operations on mux and answers the API they make up,
// whose document api/openapi.yaml is.
func (h *REST) mount(mux *http.ServeMux) huma.API {
	config := openapi.Config("model-manager API", "1.0.0")
	config.Components.Schemas = huma.NewMapRegistry("#/components/schemas/", func(t reflect.Type, hint string) string {
		switch t {
		case reflect.TypeFor[legacyAddBackendInput]():
			return "AddBackendInput"
		case reflect.TypeFor[legacyPullInput]():
			return "PullModelInput"
		case reflect.TypeFor[legacyStopDownloadInput]():
			return "StopDownloadInput"
		default:
			return huma.DefaultSchemaNamer(t, hint)
		}
	})
	config.Info.Description = apiDescription
	config.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		bearerScheme: {
			Type: "http", Scheme: "bearer",
			Description: "With OAuth on, an access token from the platform's authorization server (RFC 6750); mcp-oauth answers 401 with a WWW-Authenticate challenge (RFC 9728) without one. With OAuth off, no token is checked.",
		},
	}
	config.Security = []map[string][]string{{bearerScheme: {}}, {}}
	config.Components.Responses = map[string]*huma.Response{unauthorizedResponse: unauthorized()}
	api := humago.New(mux, config)
	documentProbes(api)

	get(h, api, ToolGetInfo, "/info", h.ops.getInfo)
	get(h, api, "get_backend", "/backend", h.ops.getBackend)
	get(h, api, "list_backends", "/backends", h.ops.listBackends)
	get(h, api, ToolListDownloadedModels, "/models", h.ops.listDownloadedModels)
	get(h, api, ToolListModels, "/model-configs", h.ops.listAgentModels)
	post(h, api, ToolCreateModel, "/model-configs", h.ops.createAgentModel)
	post(h, api, ToolUpdateModel, "/model-configs/update", h.ops.updateAgentModel)
	post(h, api, ToolSetDefaultModel, "/model-configs/default", h.ops.setDefaultAgentModel)
	post(h, api, ToolReplaceModelKey, "/model-configs/replace-key", h.ops.replaceAgentModelKey)
	get(h, api, ToolGetDownloadedModel, "/models/{name}", h.ops.getDownloadedModel)
	get(h, api, ToolGetModel, "/model-configs/{name}", h.ops.getAgentModel)
	del(h, api, ToolDeleteModel, "/model-configs/{name}", h.ops.deleteAgentModel)
	get(h, api, "list_loaded_models", "/loaded", h.ops.listLoadedModels)
	get(h, api, ToolListJobs, "/jobs", h.ops.listJobs)
	get(h, api, ToolGetJob, "/jobs/{id}", h.ops.getJob)
	// kserve capabilities (501 unsupported on other backends).
	get(h, api, "list_presets", "/presets", h.ops.listPresets)
	get(h, api, "search_models", "/search", h.ops.searchModels)
	get(h, api, "list_nodes", "/nodes", h.ops.listNodes)
	post(h, api, "check_fit", "/models/fit-check", h.ops.checkFit)

	post(h, api, "pull_model", "/models/pull", h.ops.legacyPullModel)
	post(h, api, "load_model", "/models/load", h.ops.loadModel)
	post(h, api, "unload_model", "/models/unload", h.ops.unloadModel)
	post(h, api, ToolWireModel, "/models/wire", h.ops.wireModel)
	post(h, api, ToolUnwireModel, "/models/unwire", h.ops.unwireModel)
	post(h, api, "stop_download", "/models/stop-download", h.ops.legacyStopDownload)
	del(h, api, ToolDeleteDownloadedModel, "/models/{name}", h.ops.deleteModel)
	del(h, api, ToolCancelJob, "/jobs/{id}", h.ops.cancelJob)
	post(h, api, "add_backend", "/backends", h.ops.legacyAddBackend)
	del(h, api, "remove_backend", "/backends/{name}", h.ops.removeBackend)
	return api
}

// operation is tool's REST operation: its summary and details as the tool
// describes them, and x-mcp-tool naming the tool.
func operation(method, tool, path string) huma.Operation {
	d := toolDocs[tool]
	if replacement, ok := deprecatedTools[tool]; ok {
		d = toolDocs[replacement]
	}
	if tool == "add_backend" {
		d.details = "Host backends take endpoint. KServe takes servingNamespace and defaults to the local cluster. A remote target takes cluster, apiServer and caBundle. An existing backend document with the same name is replaced, unless another manager (cluster-manager) owns it."
	}
	return huma.Operation{
		OperationID: tool, Method: method, Path: Prefix + path,
		Summary: d.summary, Description: d.details,
		Extensions: map[string]any{"x-mcp-tool": tool},
		Responses:  map[string]*huma.Response{"401": {Ref: "#/components/responses/" + unauthorizedResponse}},
	}
}

const (
	bearerScheme         = "bearer"
	unauthorizedResponse = "Unauthorized"
)

// unauthorized is the 401 every operation can answer: mcp-oauth refusing the
// bearer (an OAuth error, RFC 6750 Section 3), or the Kubernetes API refusing
// the caller's own token (the invalid_token problem). Both carry mcp-oauth's
// challenge.
func unauthorized() *huma.Response {
	text := &huma.Schema{Type: huma.TypeString}
	return &huma.Response{
		Description: "The bearer is missing or refused: sign in again",
		Headers: map[string]*huma.Param{"WWW-Authenticate": {
			Description: "The Bearer challenge, with resource_metadata (RFC 9728 Section 5.1) and, for a refused token, error=\"invalid_token\"",
			Schema:      text,
		}},
		Content: map[string]*huma.MediaType{
			"application/json": {Schema: &huma.Schema{
				Type:        huma.TypeObject,
				Description: "mcp-oauth's OAuth error (RFC 6749 Section 5.2 members)",
				Properties:  map[string]*huma.Schema{"error": text, "error_description": text},
			}},
			"application/problem+json": {Schema: &huma.Schema{Ref: "#/components/schemas/Problem"}},
		},
	}
}

// documentProbes adds the probes the server answers outside the API, with no
// bearer, to the document.
func documentProbes(api huma.API) {
	for path, summary := range map[string]string{
		"/healthz":  "Liveness: the process serves",
		"/readyz":   "Readiness: the server takes requests",
		"/backendz": "The backends answer",
	} {
		api.OpenAPI().AddOperation(&huma.Operation{
			OperationID: strings.TrimPrefix(path, "/"), Method: http.MethodGet, Path: path, Summary: summary,
			Security: []map[string][]string{},
			Responses: map[string]*huma.Response{
				"200": {Description: "ok", Content: map[string]*huma.MediaType{"text/plain": {Schema: &huma.Schema{Type: huma.TypeString}}}},
				"503": {Description: "Not ready", Content: map[string]*huma.MediaType{"text/plain": {Schema: &huma.Schema{Type: huma.TypeString}}}},
			},
		})
	}
}

// output is a REST answer: the operation's output as the JSON body, 202 for
// an accepting output that was not a dry run, else 200.
type output[O any] struct {
	Status int
	Body   *O
}

// accepting is an output whose operation answers 202 unless it was a dry
// run.
type accepting interface{ accepted() bool }

func respond[O any](out *O) *output[O] {
	answer := &output[O]{Status: http.StatusOK, Body: out}
	if a, ok := any(out).(accepting); ok && a.accepted() {
		answer.Status = http.StatusAccepted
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
	huma.Register(api, operation(method, tool, path), func(ctx context.Context, in *I) (*output[O], error) {
		out, err := run(ctx, *in)
		if err != nil {
			return nil, h.problem(ctx, err)
		}
		return respond(out), nil
	})
}

// post registers an operation as a POST route whose input is the JSON body.
func post[I, O any](h *REST, api huma.API, tool, path string, run func(context.Context, I) (*O, error)) {
	op := operation(http.MethodPost, tool, path)
	op.MaxBodyBytes = maxBodyBytes
	if tool == ToolUpdateModel {
		op.Errors = []int{http.StatusBadRequest, http.StatusConflict}
	}
	if _, ok := any((*O)(nil)).(accepting); ok {
		// Applied, the operation answers 202, its work running on; a dry run
		// answers 200 with the same body.
		op.DefaultStatus = http.StatusAccepted
		op.Responses["200"] = &huma.Response{
			Description: "Dry run",
			Content:     map[string]*huma.MediaType{"application/json": {Schema: api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[O](), true, "")}},
		}
	}
	huma.Register(api, op, func(ctx context.Context, in *requestBody[I]) (*output[O], error) {
		out, err := run(ctx, in.Body)
		if err != nil {
			return nil, h.problem(ctx, err)
		}
		return respond(out), nil
	})
}

// problem is err's problem details, logged when the fault is a server's.
func (h *REST) problem(ctx context.Context, err error) *Problem {
	p := newProblem(ctx, err)
	if p.Status >= http.StatusInternalServerError {
		h.log.ErrorContext(ctx, "request failed", "status", p.Status, "code", p.Code)
	}
	return p
}

// errorDetail is the error both transports report: the REST problem's code,
// detail, apps and pullRequests, the MCP tool error's code, text and
// structured content.
type errorDetail struct {
	Code    string
	Message string
	// Apps are the provider Apps (muster's names) the person must grant,
	// with code grant_required.
	Apps []string
	// PullRequests are the pull requests a commit opened in the repositories
	// before the one it was refused in: they stay open.
	PullRequests []string
}

func (h *REST) getOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(spec.OpenAPI)
}

// apiDescription is the document's info.description.
const apiDescription = `Backend-agnostic model management for the Giant Swarm Agent Platform.

One API over serving backends: ollama, kserve, lemonade and lmstudio (which
serves no delete). One model-manager runs one or several of them. Clients
call GET /api/v1/backends first and offer only what each backend's capability
flags allow: an operation behind a false flag answers 501 unsupported.

Every model, loaded entry, job, node, preset, fit result and ModelConfig
reference carries its backend. Reads take an optional backend and otherwise
read every backend: one that fails to answer is reported under errors while
the others' items are returned (502 only when every backend failed). A write
without backend is resolved to the one backend holding the reference; a
reference on several backends answers 409 conflict, one on none 404. A pull
without backend goes to the default backend, the first configured.

Model references are backend-native and may contain / and : (smollm2:135m,
hf.co/org/repo:Q4_K_M). In a path they are one URL-encoded segment
(hf.co%2Forg%2Frepo:Q4_K_M).

Every write takes dryRun, and load, unload, wire and unwire take mode commit
(a pull request opened as the caller). A dry run or a commit answers the plan
under plan, a commit also commit and next. Errors are RFC 9457 problem
details with a stable code, documented in docs/errors.md.

Each operation is also an MCP tool (streamable HTTP at /mcp), named by
x-mcp-tool; through muster it is x_<server>_<tool>. The server also answers
the probes GET /healthz, /readyz and /backendz, without a bearer, and serves
this document at GET /api/v1/openapi.yaml.`
