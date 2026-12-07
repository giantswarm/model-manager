package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	brandmcpgo "github.com/giantswarm/mcp-toolkit/brand/mcpgo"
	policymcpgo "github.com/giantswarm/mcp-toolkit/toolpolicy/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
)

// MCP tool names. Through muster they appear as x_<server>_<tool>, e.g.
// x_model-manager_list_models.
const (
	ToolGetInfo          = "get_info"
	ToolGetBackend       = "get_backend"
	ToolListBackends     = "list_backends"
	ToolListModels       = "list_models"
	ToolGetModel         = "get_model"
	ToolListLoadedModels = "list_loaded_models"
	ToolPullModel        = "pull_model"
	ToolLoadModel        = "load_model"
	ToolUnloadModel      = "unload_model"
	ToolDeleteModel      = "delete_model"
	ToolWireModel        = "wire_model"
	ToolUnwireModel      = "unwire_model"
	ToolListJobs         = "list_jobs"
	ToolGetJob           = "get_job"
	ToolCancelJob        = "cancel_job"
	ToolStopDownload     = "stop_download"
	// kserve capabilities; unsupported on other backends.
	ToolListPresets  = "list_presets"
	ToolSearchModels = "search_models"
	ToolCheckFit     = "check_fit"
	ToolListNodes    = "list_nodes"
)

// ToolNames lists every tool the MCP server registers.
func ToolNames() []string {
	return []string{
		ToolGetInfo, ToolGetBackend, ToolListBackends, ToolListModels, ToolGetModel, ToolListLoadedModels,
		ToolPullModel, ToolLoadModel, ToolUnloadModel, ToolDeleteModel,
		ToolWireModel, ToolUnwireModel, ToolListJobs, ToolGetJob, ToolCancelJob, ToolStopDownload,
		ToolListPresets, ToolSearchModels, ToolCheckFit, ToolListNodes,
		ToolAddBackend, ToolRemoveBackend,
	}
}

// readOnly annotates a tool that changes nothing; mcp-go defaults every tool
// to destructive and not idempotent.
func readOnly() mcp.ToolOption {
	return func(t *mcp.Tool) {
		mcp.WithReadOnlyHintAnnotation(true)(t)
		mcp.WithDestructiveHintAnnotation(false)(t)
		mcp.WithIdempotentHintAnnotation(true)(t)
		mcp.WithOpenWorldHintAnnotation(true)(t)
	}
}

const inventoryEffects = "KServe inventory may write Jobs and indexes."

// inventoryOperation marks reads whose KServe inventory creates scan Jobs and
// replaces model-manager's own index ConfigMaps: writes, but additive to the
// caller's environment and safe to repeat.
func inventoryOperation() mcp.ToolOption {
	return func(tool *mcp.Tool) {
		mcp.WithReadOnlyHintAnnotation(false)(tool)
		mcp.WithDestructiveHintAnnotation(false)(tool)
		mcp.WithIdempotentHintAnnotation(true)(tool)
		mcp.WithOpenWorldHintAnnotation(true)(tool)
	}
}

// NewMCPServer builds an MCP server exposing the same operations as the REST
// API as tools. Results are the REST bodies as structured content, with their
// compact JSON as the text copy.
// build is what get_info and the MCP server identity report as the version.
func NewMCPServer(svc *service.Service, build buildinfo.Info, opts ...Option) *mcpserver.MCPServer {
	o := newOperations(svc, build, opts...)
	s := mcpserver.NewMCPServer("model-manager", build.Version, append(tracingOptions(),
		policymcpgo.New(o.policy),
		mcpserver.WithInputSchemaValidation(),
		mcpserver.WithOutputSchemaValidation(),
		brandmcpgo.WithGiantSwarmIcon(),
		mcpserver.WithToolCapabilities(false),
		mcpserver.WithInstructions("Manage the models one or several serving backends (ollama, kserve, lemonade, lmstudio) hold: list downloaded and loaded models, pull with progress, load/unload, delete, and wire models into kagent ModelConfigs so agents can use them. Backends are registered at runtime with add_backend (remove_backend drops one); an installation may run none yet: list_backends and get_info then answer an empty list with backendsReason saying that no backend is registered and how to register one. Call list_backends first to learn which backends this installation runs and which capabilities each supports; every model carries its backend, and every tool takes an optional backend argument — required when the same model reference exists on several backends (the tool then answers conflict). On kserve also use list_presets, search_models, check_fit and list_nodes before pulling or loading."),
	)...)
	o.registerBackendTools(s)

	addTool(s, mcp.NewTool(ToolGetInfo,
		mcp.WithInputSchema[GetInfoInput](),
		mcp.WithOutputSchema[Info](),
		describe(ToolGetInfo),
		readOnly(),
		mcp.WithOpenWorldHintAnnotation(false),
	), o.getInfo)

	addTool(s, mcp.NewTool(ToolGetBackend,
		mcp.WithInputSchema[GetBackendInput](),
		mcp.WithOutputSchema[service.BackendResponse](),
		describe(ToolGetBackend),
		readOnly(),
	), o.getBackend)

	addTool(s, mcp.NewTool(ToolListBackends,
		mcp.WithInputSchema[ListBackendsInput](),
		mcp.WithOutputSchema[ListBackendsOutput](),
		describe(ToolListBackends),
		readOnly(),
	), o.listBackends)

	addTool(s, mcp.NewTool(ToolListModels,
		mcp.WithInputSchema[ListModelsInput](),
		mcp.WithOutputSchema[ListModelsOutput](),
		describe(ToolListModels),
		inventoryOperation(),
	), o.listModels)

	addTool(s, mcp.NewTool(ToolGetModel,
		mcp.WithInputSchema[GetModelInput](),
		mcp.WithOutputSchema[service.ModelView](),
		describe(ToolGetModel),
		inventoryOperation(),
	), o.getModel)

	addTool(s, mcp.NewTool(ToolListLoadedModels,
		mcp.WithInputSchema[ListLoadedModelsInput](),
		mcp.WithOutputSchema[ListLoadedModelsOutput](),
		describe(ToolListLoadedModels),
		inventoryOperation(),
	), o.listLoadedModels)

	addTool(s, mcp.NewTool(ToolPullModel,
		mcp.WithInputSchema[PullModelInput](),
		mcp.WithOutputSchema[PullModelOutput](),
		describe(ToolPullModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
	), o.pullModel)

	addTool(s, mcp.NewTool(ToolLoadModel,
		mcp.WithInputSchema[LoadModelInput](),
		mcp.WithOutputSchema[LoadModelOutput](),
		describe(ToolLoadModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
	), o.loadModel)

	addTool(s, mcp.NewTool(ToolListPresets,
		mcp.WithInputSchema[ListPresetsInput](),
		mcp.WithOutputSchema[ListPresetsOutput](),
		describe(ToolListPresets),
		readOnly(),
	), o.listPresets)

	addTool(s, mcp.NewTool(ToolSearchModels,
		mcp.WithInputSchema[SearchModelsInput](),
		mcp.WithOutputSchema[SearchModelsOutput](),
		describe(ToolSearchModels),
		readOnly(),
	), o.searchModels)

	addTool(s, mcp.NewTool(ToolCheckFit,
		mcp.WithInputSchema[CheckFitInput](),
		mcp.WithOutputSchema[backend.FitResult](),
		describe(ToolCheckFit),
		inventoryOperation(),
	), o.checkFit)

	addTool(s, mcp.NewTool(ToolListNodes,
		mcp.WithInputSchema[ListNodesInput](),
		mcp.WithOutputSchema[ListNodesOutput](),
		describe(ToolListNodes),
		inventoryOperation(),
	), o.listNodes)

	addTool(s, mcp.NewTool(ToolUnloadModel,
		mcp.WithInputSchema[UnloadModelInput](),
		mcp.WithOutputSchema[UnloadModelOutput](),
		describe(ToolUnloadModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.unloadModel)

	addTool(s, mcp.NewTool(ToolDeleteModel,
		mcp.WithInputSchema[DeleteModelInput](),
		mcp.WithOutputSchema[DeleteModelOutput](),
		describe(ToolDeleteModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.deleteModel)

	addTool(s, mcp.NewTool(ToolWireModel,
		mcp.WithInputSchema[WireModelInput](),
		mcp.WithOutputSchema[WireModelOutput](),
		describe(ToolWireModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.wireModel)

	addTool(s, mcp.NewTool(ToolUnwireModel,
		mcp.WithInputSchema[UnwireModelInput](),
		mcp.WithOutputSchema[UnwireModelOutput](),
		describe(ToolUnwireModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.unwireModel)

	addTool(s, mcp.NewTool(ToolListJobs,
		mcp.WithInputSchema[ListJobsInput](),
		mcp.WithOutputSchema[ListJobsOutput](),
		describe(ToolListJobs),
		readOnly(),
	), o.listJobs)

	addTool(s, mcp.NewTool(ToolGetJob,
		mcp.WithInputSchema[GetJobInput](),
		mcp.WithOutputSchema[jobs.Job](),
		describe(ToolGetJob),
		readOnly(),
	), o.getJob)

	addTool(s, mcp.NewTool(ToolCancelJob,
		mcp.WithInputSchema[CancelJobInput](),
		mcp.WithOutputSchema[CancelJobOutput](),
		describe(ToolCancelJob),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.cancelJob)

	addTool(s, mcp.NewTool(ToolStopDownload,
		mcp.WithInputSchema[StopDownloadInput](),
		mcp.WithOutputSchema[StopDownloadOutput](),
		describe(ToolStopDownload),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(false),
	), o.stopDownload)

	return s
}

// addTool registers an operation as a typed tool: mcp-go binds the arguments
// to I, which its input schema validation has checked. A refusal answers
// errResult, so the tool keeps its code and structured error content, and a
// result is O as structured content with its compact JSON as the text copy:
// the result size limit counts both.
func addTool[I, O any](s *mcpserver.MCPServer, tool mcp.Tool, run func(context.Context, I) (*O, error)) {
	s.AddTool(tool, mcp.NewTypedToolHandler(func(ctx context.Context, _ mcp.CallToolRequest, in I) (*mcp.CallToolResult, error) {
		out, err := run(ctx, in)
		if err != nil {
			return errResult(ctx, err), nil
		}
		return mcp.NewToolResultStructuredOnly(out), nil
	}))
}

// statusGrantRequired is muster's provider App contract: a tool result whose
// structured status it is names, under apps, the Apps the call needs.
const statusGrantRequired = "grant_required"

// errResult answers "<code>: <message>". A missing provider App grant also
// carries {"status": "grant_required", "apps": [<app>]} as structured
// content, which muster answers with the App's sign-in, and that object
// serialized in a second text block.
func errResult(ctx context.Context, err error) *mcp.CallToolResult {
	status, detail := classify(ctx, err)
	if grant, ok := errors.AsType[*gitops.ErrGrantRequired](err); ok {
		structured := map[string]any{"status": detail.Code, "apps": detail.Apps, "message": grant.Reason}
		if len(detail.PullRequests) > 0 {
			structured["pullRequests"] = detail.PullRequests
		}
		return withStructured(mcp.NewToolResultError(detail.Code+": "+grant.Reason), structured)
	}
	if status >= http.StatusInternalServerError {
		slog.ErrorContext(ctx, "tool call failed", "code", detail.Code, "error", err)
	}
	message := strings.TrimPrefix(detail.Message, detail.Code+": ")
	res := mcp.NewToolResultError(detail.Code + ": " + message)
	if len(detail.PullRequests) > 0 {
		// The pull requests a refused commit opened stay open: the caller
		// must see them even when the message itself is withheld.
		return withStructured(res, map[string]any{"status": detail.Code, "message": message, "pullRequests": detail.PullRequests})
	}
	return res
}

// withStructured adds structured to res, as structured content and as its
// JSON text for clients that read text only.
func withStructured(res *mcp.CallToolResult, structured map[string]any) *mcp.CallToolResult {
	if data, err := json.Marshal(structured); err == nil {
		res.Content = append(res.Content, mcp.NewTextContent(string(data)))
	}
	res.StructuredContent = structured
	return res
}
