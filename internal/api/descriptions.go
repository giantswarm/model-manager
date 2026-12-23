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
		summary: "List downloaded models with their backend, size, serving state and ModelConfig.",
		details: "Without backend every backend is listed; one that fails to answer is reported under errors while the others' models are returned. " + inventoryEffects,
	},
	ToolGetDownloadedModel: {
		summary: "Get one downloaded model with its serving state and ModelConfig.",
		details: inventoryEffects,
	},
	ToolGetModel: {
		summary: "Get the configuration and serving status of a model agents can call.",
		details: "A Vertex AI model carries its Google projectID and location where they are set. Configuration acceptance is independent of the serving workload. Serving status is Unknown if the target cannot be identified or read.",
	},
	ToolListModels: {
		summary: "List the models agents can call in the installation or an organization.",
		details: "A Vertex AI model carries its Google projectID and location where they are set. Set public to list the organization's public models. The caller's Kubernetes permissions decide access.",
	},
	ToolDeleteModel: {
		summary: "Delete the ModelConfig of a model agents can call.",
		details: "Apply deletes a model as the caller. Commit proposes the removal in the owning Git repository. This leaves credential Secrets and model weights in place.",
	},
	ToolCreateModel: {
		summary: "Create a ModelConfig that agents can call.",
		details: "Select an existing credential reference, a ChatGPT subscription, or noCredential for an endpoint that takes no key. baseUrl points an installation model at a custom endpoint. requestId opens a credential-api form for a new key. Repeat the same request after saving the key. A Vertex AI model requires projectID and location. Apply writes as the caller. Commit proposes the configuration and any new encrypted Secret together in Git.",
	},
	ToolReplaceModelKey: {
		summary: "Replace the key used by one model.",
		details: "Enter the new key on credential-api, then repeat the same request. baseUrl moves an installation model to another endpoint in the same write. The model uses a new Secret. Other models that reference the previous Secret keep using it. Commit proposes the encrypted Secret and updated ModelConfig together.",
	},
	ToolSetDefaultModel: {
		summary: "Select the default model for the installation or an organization.",
		details: "Selects an existing ModelConfig and clears any other default marks in that namespace. Commit proposes the changes together in one GitOps source. Change Helm-owned defaults in Helm values.",
	},
	ToolUpdateModel: {
		summary: "Change a model's provider model ID, display name, settings, Vertex AI location, or existing credential reference.",
		details: "Omitted properties keep their current values. A model with a key changes its baseUrl through replace_model_key. A Vertex AI location cannot be empty, and the Google project ID stays: create a model for another project. Commit changes the manifest in Git. Models owned by Helm are edited through Helm values.",
	},
	ToolListServedModels: {
		summary: "List models in the serving lifecycle, including models starting, serving, failed or stopping.",
		details: "If wiring.reason is \"model config missing\", call wire_model to restore the ModelConfig. " +
			"A ready deployment can report the runtime and its supported inference APIs. " +
			"On the platform's LLM endpoint publicName is the model name clients send there. " +
			"gitops names the Flux object applying a serving object from git: change it there.",
	},
	ToolDownloadModel: {
		summary: "Download a model onto a backend and return its download job. Poll get_job for progress.",
		details: "The reference is an Ollama tag or hf.co/… GGUF (ollama), a Lemonade catalog name such as Qwen3-0.6B-GGUF (lemonade), " +
			"an LM Studio hub reference such as ibm/granite-4-micro (lmstudio), or a Hugging Face repository owner/name " +
			"(kserve: a download Job into a node's cache after a fit check). " +
			"Host backends can create a ModelConfig on download. Cluster deployments create it when serving starts and auto-wiring is enabled.",
	},
	ToolServeModel: {
		summary: "Start serving a model. Depending on the backend, load it into memory or deploy it from a serving preset.",
		details: "kserve: refused with unavailable, nothing created, without the llm-d control plane, and refused before anything is created where no node (or GPU pool size) can host the preset. " +
			"With auto-wiring enabled, a serving job follows the deployment to readiness and refreshes the ModelConfig. " +
			"A preset served already answers alreadyServing and servingNodes; placement copies on more nodes adds copies there, another node is conflict. mode commit is kserve only.",
	},
	ToolListServingPresets: {
		summary: "List the kserve serving presets, the only way to serve a model there: model, runtime, GPUs and memory requirements.",
		details: "A preset states no API interfaces; list_served_models reads them from the running server. " +
			"kserve: unavailable, naming the backend and what it waits on, while it publishes no preset and its llm-d control plane is not ready.",
	},
	ToolSearchModelCatalog: {
		summary: "Search the model hub (kserve: Hugging Face Hub) by free text; each hit with gated and private flags and its presets.",
		details: "Run check_model_fit before downloading.",
	},
	ToolCheckModelFit: {
		summary: "Check whether a model or serving preset fits a node before download or deployment.",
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
		summary: "Delete a downloaded model and, by default, its ModelConfig.",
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
		summary: "List your download and serving jobs, newest first, with backend, phase and progress.",
		details: "Jobs are bound to the validated user, client and actor. Kubernetes-backed jobs require current access to their backing resource.",
	},
	ToolGetJob: {
		summary: "Get one of your jobs, including its backend, phase, progress and outcome.",
		details: "Other callers' job IDs return not_found. Kubernetes resource access is checked on every request.",
	},
	ToolCancelJob: {
		summary: "Cancel your download or serving job. Shared Kubernetes work continues independently.",
		details: "Cancelling a Kubernetes-backed job stops tracking and follow-up wiring. Use stop_model_download or stop_serving_model to stop the backing work.",
	},
	ToolStopModelDownload: {
		summary: "Stop a running kserve download for everyone: delete its download Job as you.",
		details: "Every job observing the download fails with download stopped; cancel_job only detaches your own job. " +
			"Your Kubernetes RBAC decides (delete on batch/jobs in the serving namespace); without downstream OAuth it answers unsupported. " +
			"Partial files stay in the cache for the next download_model.",
	},
	ToolAddServingBackend: {
		summary: "Register a serving backend at runtime by writing its backend document, a ConfigMap in model-manager's namespace, as you.",
		details: "One backend per name (default: the kind); kserve takes one per serving cluster, named kserve-<cluster> beside the installation's own kserve. " +
			"An existing document is replaced, unless the chart or another manager owns the name. " +
			"Host backends (ollama, lmstudio, lemonade) take host.endpoint. KServe takes kserve.servingNamespace and defaults to the local cluster. A remote target takes kserve.cluster, kserve.apiServer and kserve.caBundle. " +
			"mode commit is not available yet.",
	},
	ToolRemoveServingBackend: {
		summary: "Remove a backend registered at runtime: unwire model-manager's ModelConfigs for it, then delete its backend document.",
		details: "Refused with conflict, nothing removed, while a ModelConfig of the backend no model-manager deletes (no instance label, or applied by Flux) would be left pointing at nothing; the refusal names each and where it is removed. " +
			"Its served models keep running. Use stop_serving_model first. A backend the chart or another manager (cluster-manager) owns cannot be removed here. dryRun reports what would go and blockedBy.",
	},
}

// describe is tool's description option.
func describe(tool string) mcp.ToolOption {
	d := toolDocs[tool]
	return tooldescmcpgo.Describe(d.summary, d.details)
}
