package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"

	brandmcpgo "github.com/giantswarm/mcp-toolkit/brand/mcpgo"
	policymcpgo "github.com/giantswarm/mcp-toolkit/toolpolicy/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/service"
)

// MCP tool names. Through muster they appear as x_<server>_<tool>, e.g.
// x_model-manager_list_models.
const (
	ToolGetInfo               = "get_info"
	ToolGetServingBackend     = "get_serving_backend"
	ToolListServingBackends   = "list_serving_backends"
	ToolListDownloadedModels  = "list_downloaded_models"
	ToolGetDownloadedModel    = "get_downloaded_model"
	ToolListServedModels      = "list_served_models"
	ToolDownloadModel         = "download_model"
	ToolServeModel            = "serve_model"
	ToolStopServingModel      = "stop_serving_model"
	ToolDeleteDownloadedModel = "delete_downloaded_model"
	ToolWireModel             = "wire_model"
	ToolUnwireModel           = "unwire_model"
	ToolListJobs              = "list_jobs"
	ToolGetJob                = "get_job"
	ToolCancelJob             = "cancel_job"
	ToolStopModelDownload     = "stop_model_download"
	// kserve capabilities; unsupported on other backends.
	ToolListServingPresets = "list_serving_presets"
	ToolSearchModelCatalog = "search_model_catalog"
	ToolCheckModelFit      = "check_model_fit"
	ToolListServingNodes   = "list_serving_nodes"
)

// ToolNames lists every tool the MCP server registers.
func ToolNames() []string {
	names := []string{
		ToolGetInfo, ToolGetServingBackend, ToolListServingBackends, ToolListDownloadedModels, ToolGetDownloadedModel, ToolListServedModels,
		ToolDownloadModel, ToolServeModel, ToolStopServingModel, ToolDeleteDownloadedModel,
		ToolWireModel, ToolUnwireModel, ToolListJobs, ToolGetJob, ToolCancelJob, ToolStopModelDownload,
		ToolListServingPresets, ToolSearchModelCatalog, ToolCheckModelFit, ToolListServingNodes,
		ToolAddServingBackend, ToolRemoveServingBackend,
	}
	return append(names, slices.Sorted(maps.Keys(deprecatedTools))...)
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
		mcpserver.WithOutputSchemaValidation(),
		brandmcpgo.WithGiantSwarmIcon(),
		mcpserver.WithToolCapabilities(false),
		mcpserver.WithInstructions("Manage the models one or several serving backends (ollama, kserve, lemonade, lmstudio) hold: list downloaded and loaded models, pull with progress, load/unload, delete, and wire models into kagent ModelConfigs so agents can use them. Backends are registered at runtime with add_serving_backend (remove_serving_backend drops one); an installation may run none yet: list_serving_backends and get_info then answer an empty list with backendsReason saying that no backend is registered and how to register one. Call list_serving_backends first to learn which backends this installation runs and which capabilities each supports; every model carries its backend, and every tool takes an optional backend argument — required when the same model reference exists on several backends (the tool then answers conflict). On kserve also use list_serving_presets, search_model_catalog, check_model_fit and list_serving_nodes before pulling or loading."),
	)...)
	o.registerBackendTools(s)

	addTool(s, mcp.NewTool(ToolGetInfo,
		describe(ToolGetInfo),
		readOnly(),
		mcp.WithOpenWorldHintAnnotation(false),
	), o.getInfo)

	addTool(s, mcp.NewTool(ToolGetServingBackend,
		describe(ToolGetServingBackend),
		readOnly(),
	), o.getBackend)

	addTool(s, mcp.NewTool(ToolListServingBackends,
		describe(ToolListServingBackends),
		readOnly(),
	), o.listBackends)

	addTool(s, mcp.NewTool(ToolListDownloadedModels,
		describe(ToolListDownloadedModels),
		inventoryOperation(),
	), o.listDownloadedModels)

	addTool(s, mcp.NewTool(ToolGetDownloadedModel,
		describe(ToolGetDownloadedModel),
		inventoryOperation(),
	), o.getModel)

	addTool(s, mcp.NewTool(ToolListServedModels,
		describe(ToolListServedModels),
		inventoryOperation(),
	), o.listLoadedModels)

	addTool(s, mcp.NewTool(ToolDownloadModel,
		describe(ToolDownloadModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
	), o.pullModel)

	addTool(s, mcp.NewTool(ToolServeModel,
		describe(ToolServeModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
	), o.loadModel)

	addTool(s, mcp.NewTool(ToolListServingPresets,
		describe(ToolListServingPresets),
		readOnly(),
	), o.listPresets)

	addTool(s, mcp.NewTool(ToolSearchModelCatalog,
		describe(ToolSearchModelCatalog),
		readOnly(),
	), o.searchModels)

	addTool(s, mcp.NewTool(ToolCheckModelFit,
		describe(ToolCheckModelFit),
		inventoryOperation(),
	), o.checkFit)

	addTool(s, mcp.NewTool(ToolListServingNodes,
		describe(ToolListServingNodes),
		inventoryOperation(),
	), o.listNodes)

	addTool(s, mcp.NewTool(ToolStopServingModel,
		describe(ToolStopServingModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.unloadModel)

	addTool(s, mcp.NewTool(ToolDeleteDownloadedModel,
		describe(ToolDeleteDownloadedModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.deleteModel)

	addTool(s, mcp.NewTool(ToolWireModel,
		describe(ToolWireModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.wireModel)

	addTool(s, mcp.NewTool(ToolUnwireModel,
		describe(ToolUnwireModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.unwireModel)

	addTool(s, mcp.NewTool(ToolListJobs,
		describe(ToolListJobs),
		readOnly(),
	), o.listJobs)

	addTool(s, mcp.NewTool(ToolGetJob,
		describe(ToolGetJob),
		readOnly(),
	), o.getJob)

	addTool(s, mcp.NewTool(ToolCancelJob,
		describe(ToolCancelJob),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.cancelJob)

	addTool(s, mcp.NewTool(ToolStopModelDownload,
		describe(ToolStopModelDownload),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(false),
	), o.stopDownload)

	o.registerLegacyTools(s)
	registerDeprecatedTools(s)
	return s
}

// addTool registers an operation as a tool whose input and output schemas
// are the operation's types as huma generates them for the REST document
// (schemaOf). Its arguments are validated against that schema by huma and
// decoded into I. A refusal answers errResult, so the tool keeps its code
// and structured error content, and a result is O as structured content
// with its compact JSON as the text copy: the result size limit counts both.
func addTool[I, O any](s *mcpserver.MCPServer, tool mcp.Tool, run func(context.Context, I) (*O, error)) {
	input := schemaOf[I]()
	mcp.WithRawInputSchema(input.raw)(&tool)
	mcp.WithRawOutputSchema(schemaOf[O]().raw)(&tool)
	s.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		in, err := bind[I](input, request)
		if err != nil {
			return errResult(ctx, err), nil
		}
		out, err := run(ctx, in)
		if err != nil {
			return errResult(ctx, err), nil
		}
		return mcp.NewToolResultStructuredOnly(out), nil
	})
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
	message := withoutCode(detail.Message, detail.Code)
	res := mcp.NewToolResultError(detail.Code + ": " + message)
	if len(detail.PullRequests) > 0 {
		// The pull requests a refused commit opened stay open: the caller
		// must see them even when the message itself is withheld.
		return withStructured(res, map[string]any{"status": detail.Code, "message": message, "pullRequests": detail.PullRequests})
	}
	return res
}

// withoutCode is message without a leading code: a sentinel's text spells
// its code in words (backend.ErrInvalid is "invalid request:" for
// invalid_request), which the answer already starts with.
func withoutCode(message, code string) string {
	for _, prefix := range []string{code + ": ", strings.ReplaceAll(code, "_", " ") + ": "} {
		message = strings.TrimPrefix(message, prefix)
	}
	return message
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
