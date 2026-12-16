package api

import (
	tooldescmcpgo "github.com/giantswarm/mcp-toolkit/tooldesc/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
)

// toolDoc is an operation's summary and details: joined, the MCP tool's
// description; apart, the REST operation's summary and description.
type toolDoc struct {
	summary, details string
}

// toolDocs describe every operation, by tool name.
var toolDocs = map[string]toolDoc{
	ToolGetInfo: {
		summary: "Report this server's build, its tool names, the configured backends and, with agent wiring on, where ModelConfigs go.",
		details: "",
	},
	ToolGetServingBackend: {
		summary: "Report one serving backend (default: the first configured): health, version, load semantics and capability flags.",
		details: "Clients must honor the capability flags.",
	},
	ToolListServingBackends: {
		summary: "List the serving backends this model-manager runs, in order (the first is the default), with health and capabilities.",
		details: "Call it first: most tools take an optional backend. An empty list comes with backendsReason: no backend is registered and how to register one. " +
			"A ModelConfig labelled with a backend not listed is left over from one that went.",
	},
	ToolListDownloadedModels: {
		summary: "List downloaded models with backend, size, family and parameters, whether each is loaded, and its kagent ModelConfig.",
		details: "Without backend every backend is listed; one that fails to answer is reported under errors while the others' models are returned. " + inventoryEffects,
	},
	ToolGetDownloadedModel: {
		summary: "Get one downloaded model with its loaded state and kagent ModelConfig.",
		details: inventoryEffects,
	},
	ToolListServedModels: {
		summary: "List the models loaded or serving now, with memory use and expiry; on kserve phase, steps, API interfaces and endpoint.",
		details: "If wiring.reason is \"model config missing\", call wire_model to restore the ModelConfig. " +
			"A Ready kserve model carries runtime and interfaces, the APIs its server registered ([] with interfacesReason when unreadable); " +
			"on the platform's LLM endpoint publicName is the model name clients send there. " +
			"gitops names the Flux object applying a serving object from git: change it there. " + inventoryEffects,
	},
	ToolDownloadModel: {
		summary: "Download a model onto a backend: start a pull job and return at once; poll get_job for progress.",
		details: "The reference is an Ollama tag or hf.co/… GGUF (ollama), a Lemonade catalog name such as Qwen3-0.6B-GGUF (lemonade), " +
			"an LM Studio hub reference such as ibm/granite-4-micro (lmstudio), or a Hugging Face repository owner/name " +
			"(kserve: a download Job into a node's cache after a fit check). " +
			"On ollama, lemonade and lmstudio a successful download can create a kagent ModelConfig. On kserve, serving the model creates the ModelConfig when auto-wire is enabled.",
	},
	ToolServeModel: {
		summary: "Load a model into memory, or on kserve serve it from a preset after a fit check; auto-wire writes its ModelConfig.",
		details: "kserve: refused with unavailable, nothing created, without the llm-d control plane, and refused before anything is created where no node (or GPU pool size) can host the preset. " +
			"On kserve a load job follows the model to readiness. With auto-wire enabled, the ModelConfig is written before readiness. " +
			"A preset served already answers alreadyServing and servingNodes; placement copies on more nodes adds copies there, another node is conflict. mode commit is kserve only.",
	},
	ToolListServingPresets: {
		summary: "List the kserve serving presets, the only way to serve a model there: model, runtime, GPUs and memory requirements.",
		details: "A preset states no API interfaces; list_served_models reads them from the running server. " +
			"kserve: unavailable, naming the backend and what it waits on, while it publishes no preset and its llm-d control plane is not ready.",
	},
	ToolSearchModelCatalog: {
		summary: "Search the model hub (kserve: Hugging Face Hub) by free text; each hit with gated and private flags and its presets.",
		details: "Run check_model_fit before pulling.",
	},
	ToolCheckModelFit: {
		summary: "Check whether a model or serving preset fits a kserve node before pulling or loading: the verdict serve_model reaches.",
		details: "Sizes hub weights (OCI presets from the image), adds serving overhead and vLLM's KV cache at --max-model-len, " +
			"and compares with the node's free budget less what served models reserve. " +
			"fits covers the checks made: skippedChecks names those it could not make, reason any estimate. " +
			"A GPU pool with no ready node is judged on its instance shapes (unverified without them). Says whether the model is cached there and needs a hub token. " + inventoryEffects,
	},
	ToolListServingNodes: {
		summary: "List the nodes a backend serves on, with memory budget, what loaded models reserve and the download cache each holds.",
		details: "kserve: accelerator nodes only; eligible and eligibilityReason say whether a model can be served there, and serve_model, download_model and check_model_fit refuse an ineligible node with that reason. " +
			"modelImageEligible says the same for a preset served from an OCI model image. " +
			"ollama and lemonade: the proxied host, always eligible. lmstudio answers unsupported: LM Studio exposes no host hardware. " + inventoryEffects,
	},
	ToolStopServingModel: {
		summary: "Unload a model from memory, or on kserve stop serving it and unwire its ModelConfig; the download stays.",
		details: "On kserve only a ModelConfig this model-manager created is unwired; any other is named in modelConfigLeft. " +
			"next says what list_served_models shows meanwhile. mode commit is kserve only.",
	},
	ToolDeleteDownloadedModel: {
		summary: "Delete a downloaded model and, by default, its kagent ModelConfig.",
		details: "lmstudio answers unsupported (LM Studio removes models only with `lms rm` on the host): check list_serving_backends' delete capability, and use unwire_model there to drop only the ModelConfig.",
	},
	ToolWireModel: {
		summary: "Create or refresh the kagent ModelConfig for a downloaded model so agents can use it.",
		details: "The backend decides how the ModelConfig authenticates (a kserve model on the models Gateway forwards the caller's token, a keyless in-cluster endpoint gets kagent's placeholder key) " +
			"unless apiKeyPassthrough or apiKeySecret says otherwise; the two are mutually exclusive. " +
			"A ModelConfig Flux applies from git is never written live: gitops_owned names the Flux object.",
	},
	ToolUnwireModel: {
		summary: "Delete the kagent ModelConfig model-manager created for a model, and its placeholder Secret; the model stays.",
		details: "Also removes a leftover without an instance label (written before model-manager recorded its creator) once no Agent, AgentTemplate or Harness references it; " +
			"referenced, it answers conflict naming them. A ModelConfig Flux applies from git is never deleted live: gitops_owned names the Flux object.",
	},
	ToolListJobs: {
		summary: "List your pull and load tasks, newest first, with backend, phase and progress.",
		details: "Tasks are bound to the validated user, client and actor. Kubernetes tasks require current access to their backing resource.",
	},
	ToolGetJob: {
		summary: "Get one of your tasks: backend, phase, progress, error, and the ModelConfig created on success.",
		details: "Other callers' task IDs return not_found; Kubernetes resource access is checked on every request.",
	},
	ToolCancelJob: {
		summary: "Cancel your pull or load task; a KServe download or serving resource continues independently.",
		details: "KServe cancellation stops this task's tracking and follow-up wiring. Stop shared Kubernetes work through its resource API with the required RBAC permissions; stop_serving_model stops serving.",
	},
	ToolStopModelDownload: {
		summary: "Stop a running kserve download for everyone: delete its download Job as you.",
		details: "Every task observing the download fails with download stopped; cancel_job only detaches your own task. " +
			"Your Kubernetes RBAC decides (delete on batch/jobs in the serving namespace); without downstream OAuth it answers unsupported. " +
			"Partial files stay in the cache for the next download_model.",
	},
	ToolAddServingBackend: {
		summary: "Register a serving backend at runtime by writing its backend document, a ConfigMap in model-manager's namespace, as you.",
		details: "One backend per name (default: the kind); kserve takes one per serving cluster, named kserve-<cluster> beside the installation's own kserve. " +
			"An existing document of the name is replaced; a name the chart configures is refused. " +
			"Host backends (ollama, lmstudio, lemonade) take host.endpoint. KServe takes kserve.servingNamespace and defaults to the local cluster. A remote target takes kserve.cluster, kserve.apiServer and kserve.caBundle. " +
			"mode commit is not available yet.",
	},
	ToolRemoveServingBackend: {
		summary: "Remove a backend registered at runtime: unwire model-manager's ModelConfigs for it, then delete its backend document.",
		details: "Refused with conflict, nothing removed, while a ModelConfig of the backend no model-manager deletes (no instance label, or applied by Flux) would be left pointing at nothing; the refusal names each and where it is removed. " +
			"Its served models keep running: unload them first. A backend the chart configures cannot be removed here. dryRun reports what would go and blockedBy.",
	},
}

// describe is tool's description option.
func describe(tool string) mcp.ToolOption {
	d := toolDocs[tool]
	return tooldescmcpgo.Describe(d.summary, d.details)
}
