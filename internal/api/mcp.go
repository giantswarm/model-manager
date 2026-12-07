package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	brandmcpgo "github.com/giantswarm/mcp-toolkit/brand/mcpgo"
	tooldescmcpgo "github.com/giantswarm/mcp-toolkit/tooldesc/mcpgo"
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
		tooldescmcpgo.Describe("Report this server's build, its tool names, the configured backends and, with agent wiring on, where ModelConfigs go.", ""),
		readOnly(),
		mcp.WithOpenWorldHintAnnotation(false),
	), o.getInfo)

	addTool(s, mcp.NewTool(ToolGetBackend,
		mcp.WithInputSchema[GetBackendInput](),
		mcp.WithOutputSchema[service.BackendResponse](),
		tooldescmcpgo.Describe("Report one serving backend (default: the first configured): health, version, load semantics and capability flags.",
			"Clients must honor the capability flags."),
		readOnly(),
	), o.getBackend)

	addTool(s, mcp.NewTool(ToolListBackends,
		mcp.WithInputSchema[ListBackendsInput](),
		mcp.WithOutputSchema[ListBackendsOutput](),
		tooldescmcpgo.Describe("List the serving backends this model-manager runs, in order (the first is the default), with health and capabilities.",
			"Call it first: most tools take an optional backend. An empty list comes with backendsReason: no backend is registered and how to register one. "+
				"A ModelConfig labelled with a backend not listed is left over from one that went."),
		readOnly(),
	), o.listBackends)

	addTool(s, mcp.NewTool(ToolListModels,
		mcp.WithInputSchema[ListModelsInput](),
		mcp.WithOutputSchema[ListModelsOutput](),
		tooldescmcpgo.Describe("List downloaded models with backend, size, family and parameters, whether each is loaded, and its kagent ModelConfig.",
			"Without backend every backend is listed; one that fails to answer is reported under errors while the others' models are returned. "+inventoryEffects),
		inventoryOperation(),
	), o.listModels)

	addTool(s, mcp.NewTool(ToolGetModel,
		mcp.WithInputSchema[GetModelInput](),
		mcp.WithOutputSchema[service.ModelView](),
		tooldescmcpgo.Describe("Get one downloaded model with its loaded state and kagent ModelConfig.", inventoryEffects),
		inventoryOperation(),
	), o.getModel)

	addTool(s, mcp.NewTool(ToolListLoadedModels,
		mcp.WithInputSchema[ListLoadedModelsInput](),
		mcp.WithOutputSchema[ListLoadedModelsOutput](),
		tooldescmcpgo.Describe("List the models loaded or serving now, with memory use and expiry; on kserve phase, steps, API interfaces and endpoint.",
			"On kserve, a managed served model without a ModelConfig is wired as you (wiring.reason \"wired on read\"). "+
				"A Ready kserve model carries runtime and interfaces, the APIs its server registered ([] with interfacesReason when unreadable); "+
				"on the platform's LLM endpoint publicName is the model name clients send there. "+
				"gitops names the Flux object applying a serving object from git: change it there. "+inventoryEffects),
		inventoryOperation(),
	), o.listLoadedModels)

	addTool(s, mcp.NewTool(ToolPullModel,
		mcp.WithInputSchema[PullModelInput](),
		mcp.WithOutputSchema[PullModelOutput](),
		tooldescmcpgo.Describe("Download a model onto a backend: start a pull job and return at once; poll get_job for progress.",
			"The reference is an Ollama tag or hf.co/… GGUF (ollama), a Lemonade catalog name such as Qwen3-0.6B-GGUF (lemonade), "+
				"an LM Studio hub reference such as ibm/granite-4-micro (lmstudio), or a Hugging Face repository owner/name "+
				"(kserve: a download Job into a node's cache after a fit check). "+
				"On ollama, lemonade and lmstudio the model is wired into kagent on success unless wire=false; on kserve it is wired when served."),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
	), o.pullModel)

	addTool(s, mcp.NewTool(ToolLoadModel,
		mcp.WithInputSchema[LoadModelInput](),
		mcp.WithOutputSchema[LoadModelOutput](),
		tooldescmcpgo.Describe("Load a model into memory, or on kserve serve it from a preset after a fit check; auto-wire writes its ModelConfig.",
			"kserve: refused with unavailable, nothing created, without the llm-d control plane, and refused before anything is created where no node (or GPU pool size) can host the preset. "+
				"With auto-wire on kserve the ModelConfig is written before the model is ready and a load job follows it to readiness. "+
				"A preset served already answers alreadyServing and servingNodes; placement copies on more nodes adds copies there, another node is conflict. mode commit is kserve only."),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
	), o.loadModel)

	addTool(s, mcp.NewTool(ToolListPresets,
		mcp.WithInputSchema[ListPresetsInput](),
		mcp.WithOutputSchema[ListPresetsOutput](),
		tooldescmcpgo.Describe("List the kserve serving presets, the only way to serve a model there: model, runtime, GPUs and memory requirements.",
			"A preset states no API interfaces; list_loaded_models reads them from the running server. "+
				"kserve: unavailable, naming the backend and what it waits on, while it publishes no preset and its llm-d control plane is not ready."),
		readOnly(),
	), o.listPresets)

	addTool(s, mcp.NewTool(ToolSearchModels,
		mcp.WithInputSchema[SearchModelsInput](),
		mcp.WithOutputSchema[SearchModelsOutput](),
		tooldescmcpgo.Describe("Search the model hub (kserve: Hugging Face Hub) by free text; each hit with gated and private flags and its presets.",
			"Run check_fit before pulling."),
		readOnly(),
	), o.searchModels)

	addTool(s, mcp.NewTool(ToolCheckFit,
		mcp.WithInputSchema[CheckFitInput](),
		mcp.WithOutputSchema[backend.FitResult](),
		tooldescmcpgo.Describe("Check whether a model or serving preset fits a kserve node before pulling or loading: the verdict load_model reaches.",
			"Sizes hub weights (OCI presets from the image), adds serving overhead and vLLM's KV cache at --max-model-len, "+
				"and compares with the node's free budget less what served models reserve. "+
				"fits covers the checks made: skippedChecks names those it could not make, reason any estimate. "+
				"A GPU pool with no ready node is judged on its instance shapes (unverified without them). Says whether the model is cached there and needs a hub token. "+inventoryEffects),
		inventoryOperation(),
	), o.checkFit)

	addTool(s, mcp.NewTool(ToolListNodes,
		mcp.WithInputSchema[ListNodesInput](),
		mcp.WithOutputSchema[ListNodesOutput](),
		tooldescmcpgo.Describe("List the nodes a backend serves on, with memory budget, what loaded models reserve and the download cache each holds.",
			"kserve: accelerator nodes only; eligible and eligibilityReason say whether a model can be served there, and load_model, pull_model and check_fit refuse an ineligible node with that reason. "+
				"modelImageEligible says the same for a preset served from an OCI model image. "+
				"ollama and lemonade: the proxied host, always eligible. lmstudio answers unsupported: LM Studio exposes no host hardware. "+inventoryEffects),
		inventoryOperation(),
	), o.listNodes)

	addTool(s, mcp.NewTool(ToolUnloadModel,
		mcp.WithInputSchema[UnloadModelInput](),
		mcp.WithOutputSchema[UnloadModelOutput](),
		tooldescmcpgo.Describe("Unload a model from memory, or on kserve stop serving it and unwire its ModelConfig; the download stays.",
			"On kserve only a ModelConfig this model-manager created is unwired; any other is named in modelConfigLeft. "+
				"next says what list_loaded_models shows meanwhile. mode commit is kserve only."),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.unloadModel)

	addTool(s, mcp.NewTool(ToolDeleteModel,
		mcp.WithInputSchema[DeleteModelInput](),
		mcp.WithOutputSchema[DeleteModelOutput](),
		tooldescmcpgo.Describe("Delete a downloaded model and, by default, its kagent ModelConfig.",
			"lmstudio answers unsupported (LM Studio removes models only with `lms rm` on the host): check list_backends' delete capability, and use unwire_model there to drop only the ModelConfig."),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.deleteModel)

	addTool(s, mcp.NewTool(ToolWireModel,
		mcp.WithInputSchema[WireModelInput](),
		mcp.WithOutputSchema[WireModelOutput](),
		tooldescmcpgo.Describe("Create or refresh the kagent ModelConfig for a downloaded model so agents can use it.",
			"The backend decides how the ModelConfig authenticates (a kserve model on the models Gateway forwards the caller's token, a keyless in-cluster endpoint gets kagent's placeholder key) "+
				"unless apiKeyPassthrough or apiKeySecret says otherwise; the two are mutually exclusive. "+
				"A ModelConfig Flux applies from git is never written live: gitops_owned names the Flux object."),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.wireModel)

	addTool(s, mcp.NewTool(ToolUnwireModel,
		mcp.WithInputSchema[UnwireModelInput](),
		mcp.WithOutputSchema[UnwireModelOutput](),
		tooldescmcpgo.Describe("Delete the kagent ModelConfig model-manager created for a model, and its placeholder Secret; the model stays.",
			"Also removes a leftover without an instance label (written before model-manager recorded its creator) once no Agent, AgentTemplate or Harness references it; "+
				"referenced, it answers conflict naming them. A ModelConfig Flux applies from git is never deleted live: gitops_owned names the Flux object."),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.unwireModel)

	addTool(s, mcp.NewTool(ToolListJobs,
		mcp.WithInputSchema[ListJobsInput](),
		mcp.WithOutputSchema[ListJobsOutput](),
		tooldescmcpgo.Describe("List your pull and load tasks, newest first, with backend, phase and progress.",
			"Tasks are bound to the validated user, client and actor. Kubernetes tasks require current access to their backing resource."),
		readOnly(),
	), o.listJobs)

	addTool(s, mcp.NewTool(ToolGetJob,
		mcp.WithInputSchema[GetJobInput](),
		mcp.WithOutputSchema[jobs.Job](),
		tooldescmcpgo.Describe("Get one of your tasks: backend, phase, progress, error, and the ModelConfig created on success.", "Other callers' task IDs return not_found; Kubernetes resource access is checked on every request."),
		readOnly(),
	), o.getJob)

	addTool(s, mcp.NewTool(ToolCancelJob,
		mcp.WithInputSchema[CancelJobInput](),
		mcp.WithOutputSchema[CancelJobOutput](),
		tooldescmcpgo.Describe("Cancel your pull or load task; a KServe download or serving resource continues independently.", "KServe cancellation stops this task's tracking and follow-up wiring. Stop shared Kubernetes work through its resource API with the required RBAC permissions; unload_model stops serving."),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.cancelJob)

	addTool(s, mcp.NewTool(ToolStopDownload,
		mcp.WithInputSchema[StopDownloadInput](),
		mcp.WithOutputSchema[StopDownloadOutput](),
		tooldescmcpgo.Describe("Stop a running kserve download for everyone: delete its download Job as you.",
			"Every task observing the download fails with download stopped; cancel_job only detaches your own task. "+
				"Your Kubernetes RBAC decides (delete on batch/jobs in the serving namespace); without downstream OAuth it answers unsupported. "+
				"Partial files stay in the cache for the next pull_model."),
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
