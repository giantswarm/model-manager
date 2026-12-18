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
	"github.com/giantswarm/model-manager/internal/modelconfig"
	"github.com/giantswarm/model-manager/internal/service"
)

// MCP tool names. Through muster they appear as x_<server>_<tool>, e.g.
// x_model-manager_list_models.
const (
	ToolGetInfo               = "get_info"
	ToolGetServingBackend     = "get_serving_backend"
	ToolListServingBackends   = "list_serving_backends"
	ToolListDownloadedModels  = "list_downloaded_models"
	ToolListModels            = "list_models"
	ToolGetDownloadedModel    = "get_downloaded_model"
	ToolGetModel              = "get_model"
	ToolCreateModel           = "create_model"
	ToolUpdateModel           = "update_model"
	ToolSetDefaultModel       = "set_default_model"
	ToolReplaceModelKey       = "replace_model_key"
	ToolDeleteModel           = "delete_model"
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
		ToolGetInfo, ToolGetServingBackend, ToolListServingBackends, ToolListDownloadedModels, ToolListModels, ToolGetDownloadedModel, ToolGetModel, ToolCreateModel, ToolUpdateModel, ToolSetDefaultModel, ToolReplaceModelKey, ToolDeleteModel, ToolListServedModels,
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

const inventoryEffects = "Cache inventory may create scan Pods that mount the model cache read-only."

// inventoryOperation marks operations that may start a read-only cache scan Pod.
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
		mcpserver.WithInstructions("Call list_serving_backends to discover the configured backends and their capabilities. Download models, track download and serving jobs with get_job, and serve downloaded models or available serving presets. ModelConfigs make models available to agents. Use list_serving_presets, search_model_catalog, check_model_fit and list_serving_nodes when the backend supports them. Supply backend when a model reference is ambiguous. add_serving_backend registers or replaces a runtime backend; remove_serving_backend removes its registration."),
	)...)
	o.registerBackendTools(s)

	addTool(o, s, mcp.NewTool(ToolGetInfo,
		describe(ToolGetInfo),
		readOnly(),
		mcp.WithOpenWorldHintAnnotation(false),
	), o.getInfo)

	addTool(o, s, mcp.NewTool(ToolGetServingBackend,
		describe(ToolGetServingBackend),
		readOnly(),
	), o.getBackend)

	addTool(o, s, mcp.NewTool(ToolListServingBackends,
		describe(ToolListServingBackends),
		readOnly(),
	), o.listBackends)

	addTool(o, s, mcp.NewTool(ToolListDownloadedModels,
		describe(ToolListDownloadedModels),
		inventoryOperation(),
	), o.listDownloadedModels)

	addTool(o, s, mcp.NewTool(ToolGetDownloadedModel,
		describe(ToolGetDownloadedModel),
		inventoryOperation(),
	), o.getDownloadedModel)

	addTool(o, s, mcp.NewTool(ToolGetModel, describe(ToolGetModel), readOnly()), o.getAgentModel)
	addTool(o, s, mcp.NewTool(ToolListModels, describe(ToolListModels), readOnly()), o.listAgentModels)
	addTool(o, s, mcp.NewTool(ToolCreateModel, describe(ToolCreateModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	), o.createAgentModel)
	addTool(o, s, mcp.NewTool(ToolUpdateModel, describe(ToolUpdateModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(true),
	), o.updateAgentModel)
	addTool(o, s, mcp.NewTool(ToolSetDefaultModel, describe(ToolSetDefaultModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(true),
	), o.setDefaultAgentModel)
	addTool(o, s, mcp.NewTool(ToolReplaceModelKey, describe(ToolReplaceModelKey),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(true),
	), o.replaceAgentModelKey)
	addTool(o, s, mcp.NewTool(ToolDeleteModel, describe(ToolDeleteModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(true),
	), o.deleteAgentModel)

	addTool(o, s, mcp.NewTool(ToolListServedModels,
		describe(ToolListServedModels),
		readOnly(),
	), o.listLoadedModels)

	addTool(o, s, mcp.NewTool(ToolDownloadModel,
		describe(ToolDownloadModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
	), o.pullModel)

	addTool(o, s, mcp.NewTool(ToolServeModel,
		describe(ToolServeModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
	), o.loadModel)

	addTool(o, s, mcp.NewTool(ToolListServingPresets,
		describe(ToolListServingPresets),
		readOnly(),
	), o.listPresets)

	addTool(o, s, mcp.NewTool(ToolSearchModelCatalog,
		describe(ToolSearchModelCatalog),
		readOnly(),
	), o.searchModels)

	addTool(o, s, mcp.NewTool(ToolCheckModelFit,
		describe(ToolCheckModelFit),
		inventoryOperation(),
	), o.checkFit)

	addTool(o, s, mcp.NewTool(ToolListServingNodes,
		describe(ToolListServingNodes),
		inventoryOperation(),
	), o.listNodes)

	addTool(o, s, mcp.NewTool(ToolStopServingModel,
		describe(ToolStopServingModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.unloadModel)

	addTool(o, s, mcp.NewTool(ToolDeleteDownloadedModel,
		describe(ToolDeleteDownloadedModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.deleteModel)

	addTool(o, s, mcp.NewTool(ToolWireModel,
		describe(ToolWireModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.wireModel)

	addTool(o, s, mcp.NewTool(ToolUnwireModel,
		describe(ToolUnwireModel),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.unwireModel)

	addTool(o, s, mcp.NewTool(ToolListJobs,
		describe(ToolListJobs),
		readOnly(),
	), o.listJobs)

	addTool(o, s, mcp.NewTool(ToolGetJob,
		describe(ToolGetJob),
		readOnly(),
	), o.getJob)

	addTool(o, s, mcp.NewTool(ToolCancelJob,
		describe(ToolCancelJob),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.cancelJob)

	addTool(o, s, mcp.NewTool(ToolStopModelDownload,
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
func addTool[I, O any](o *operations, s *mcpserver.MCPServer, tool mcp.Tool, run func(context.Context, I) (*O, error)) {
	input := schemaOf[I]()
	mcp.WithRawInputSchema(input.raw)(&tool)
	mcp.WithRawOutputSchema(schemaOf[O]().raw)(&tool)
	s.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ctx, result, err := o.githubConnectRetry(ctx, request)
		if result != nil || err != nil {
			return result, err
		}
		in, err := bind[I](input, request)
		if err != nil {
			return errResult(ctx, err), nil
		}
		out, err := run(ctx, in)
		if err != nil {
			return o.toolFailure(ctx, request, err)
		}
		var inputPage *modelconfig.ModelKeyInput
		switch result := any(out).(type) {
		case *modelconfig.ModelCreationResult:
			inputPage = result.KeyInput
		case *modelconfig.ModelKeyReplacementResult:
			inputPage = result.KeyInput
		}
		if inputPage != nil && supportsURLInput(ctx) {
			return nil, mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{{
				Mode: mcp.ElicitationModeURL, ElicitationID: inputPage.OperationID, URL: inputPage.URL,
				Message: "Enter the model key on credential-api, then repeat the same model request.",
			}}}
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
		slog.ErrorContext(ctx, "tool call failed", "code", detail.Code)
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

func supportsURLInput(ctx context.Context) bool {
	var capabilities *mcp.ClientCapabilities
	if info := mcpserver.RequestProtocolInfoFromContext(ctx); info != nil && info.Modern {
		capabilities = info.ClientCapabilities
	} else if session, ok := mcpserver.ClientSessionFromContext(ctx).(mcpserver.SessionWithClientInfo); ok {
		declared := session.GetClientCapabilities()
		capabilities = &declared
	}
	return capabilities != nil && capabilities.Elicitation != nil && capabilities.Elicitation.URL != nil
}
