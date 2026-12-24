package backend

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// Options carries per-driver configuration. Each driver reads its own block.
type Options struct {
	// Instance identifies the backend instance a job runs on, the same on
	// every replica: the serve flags' configuration for a static backend, the
	// ConfigMap's UID and resourceVersion for a registered one. Empty: a value
	// of the driver's own, unique to the process.
	Instance string
	Ollama   OllamaOptions
	KServe   KServeOptions
	Lemonade LemonadeOptions
	LMStudio LMStudioOptions
}

// KServeOptions configures the kserve driver. Empty strings mean "take it
// from the platform's discovery ConfigMap" (kind ModelServingConfig) where
// one exists; explicit values win over discovery.
type KServeOptions struct {
	Instance string
	// Name is the name the backend registers under (default kserve): a
	// cluster's backend document names it, kserve-<cluster> for a workload
	// cluster's (DocumentMeta).
	Name Name
	// Dynamic and Clientset are the Kubernetes clients (required): the
	// ServiceAccount's, used for everything that runs without a caller.
	Dynamic   dynamic.Interface
	Clientset kubernetes.Interface
	// ClientsFor, when set, returns the clients a call should use for ctx —
	// the caller's own (downstream OAuth: the request carries the caller's
	// ID token) or the ServiceAccount's. Nil always uses Dynamic/Clientset.
	ClientsFor func(ctx context.Context) (kubernetes.Interface, dynamic.Interface, error)
	// FluxDynamic returns the call's dynamic client of model-manager's own
	// cluster, where Flux runs: the caller's own under downstream OAuth. On a
	// remote target it reads the Kustomizations that apply there through the
	// target's kubeconfig Secret, which a serving object's Flux labels are
	// held to (gitops.ApplyingOn); the local target reads them with its own
	// client.
	FluxDynamic func(ctx context.Context) (dynamic.Interface, error)

	// DiscoveryNamespace / DiscoveryConfigMap locate the ModelServingConfig
	// ConfigMap (default: model-manager's own namespace,
	// agent-platform-model-serving).
	DiscoveryNamespace string
	DiscoveryConfigMap string
	// DiscoveryTTL bounds how long the discovery document is cached.
	DiscoveryTTL time.Duration

	// Namespace is the serving namespace (LLMInferenceServices, Jobs, cache).
	Namespace string
	// GPUResourceName is the accelerator resource (nvidia.com/gpu).
	GPUResourceName string
	// CacheClaim / CacheMountPath describe the HF cache claim in Namespace.
	CacheClaim     string
	CacheMountPath string
	// CacheNodes overrides the nodes that hold the cache (default: derived
	// from the bound PersistentVolume's node affinity).
	CacheNodes []string
	// CacheIndexConfigMap names the ConfigMap in Namespace that remembers
	// which repository filled which cache directory (default
	// model-manager-cache-index).
	CacheIndexConfigMap string
	// Target is the cluster the backend acts on (a registered document names
	// it; empty: the local cluster, reported without a target).
	Target Target
	// LLMEndpointNamespace is model-manager's own namespace, where the
	// platform's LLM endpoint document lives (a ConfigMap labelled
	// agent-platform.giantswarm.io/llm-endpoint=true); empty: served models
	// stay off the endpoint.
	LLMEndpointNamespace string
	// PresetNamespace / PresetSelector locate the ServingPreset ConfigMaps.
	PresetNamespace string
	PresetSelector  string
	// GPUPool overrides the discovery ConfigMap's spec.gpuPool — the pool
	// taint to tolerate (when Taint is set) and the pool label to select
	// (when NodeSelector is non-empty) on scan pods, download Jobs and
	// composed predictors. A registered document's spec.kserve.gpuPool
	// lands here.
	GPUPool GPUPool
	// GPUPools are the cluster's pools by name with their sizes, a
	// registered document's spec.kserve.gpuPools (several pools, no pool
	// pinning every predictor).
	GPUPools map[string]GPUPool
	// FastLinks, when set, replace the discovery ConfigMap's spec.fastLinks:
	// the node groups a model can be split across (a registered document's
	// spec.kserve.fastLinks).
	FastLinks []FastLink
	// Router is the router shape of the composed LLMInferenceServices: the
	// route alone by default, the llm-d endpoint picker beside it when
	// Scheduler is set. A registered document's spec.kserve.router lands
	// here; a preset's spec.router.scheduler overrides it for that preset.
	Router Router

	// HFEndpoint is the Hugging Face Hub base URL.
	HFEndpoint string
	// HFTokenSecret / HFTokenSecretKey name a Secret in Namespace holding a
	// hub token (optional; gated repositories).
	HFTokenSecret    string
	HFTokenSecretKey string
	// HFTimeout bounds the hub lookups of one fit check (repository metadata,
	// file tree, safetensors index) or search: interactive calls that must
	// answer — or fall back to the preset's requirements — within a client's
	// meta-tool deadline, also when the hub does not answer at all (egress
	// blocked). Download Jobs are not affected.
	HFTimeout time.Duration

	// ModelRegistryConfigFile is a Docker config file (the .dockerconfigjson
	// of a kubernetes.io/dockerconfigjson Secret): a model image of a registry
	// it has credentials for is read with them, any other anonymously.
	ModelRegistryConfigFile string
	// ModelRegistryCAFile is a PEM bundle trusted, beside the system's, for
	// the registries of ModelRegistryCAHosts (host[:port]); without hosts, for
	// those ModelRegistryConfigFile has credentials for.
	ModelRegistryCAFile  string
	ModelRegistryCAHosts []string

	// DownloadImage runs pre-warm downloads (default: the KServe
	// storage-initializer, so the cache holds exactly what an
	// LLMInferenceService would download).
	DownloadImage string
	// DownloadIgnorePatterns are passed as STORAGE_IGNORE_PATTERNS.
	DownloadIgnorePatterns []string
	// DownloadStallTimeout fails a download Job that wrote nothing to its
	// target directory for this long (the download script's stall clock)
	// with a reason naming the window and the bytes on disk, instead of
	// letting it hang.
	DownloadStallTimeout time.Duration
	// DownloadStorageRequest / DownloadStorageLimit are the download
	// container's ephemeral-storage request and limit (resource quantities);
	// the limit is also the sizeLimit of its tmp emptyDir (HF_HOME). The
	// weights land on the cache claim, not in either.
	DownloadStorageRequest string
	DownloadStorageLimit   string
	// InitImage creates cache directories and scans the cache (a busybox-like
	// image with sh, find, stat, awk).
	InitImage string
	// JobTTL is ttlSecondsAfterFinished of download Jobs.
	JobTTL time.Duration
	// InventoryTTL bounds how long a cache scan is reused.
	InventoryTTL time.Duration
	// InventoryTimeout bounds one cache scan.
	InventoryTimeout time.Duration
	// InventoryMode selects how a node's cache is read: "pod" runs a
	// short-lived scan pod on the node; "daemonset" asks the cache-agent
	// pod (the chart's DaemonSet, `model-manager cache-agent`) running there.
	InventoryMode string
	// InventoryAgentSelector is the label selector of the cache-agent pods in
	// the serving namespace (daemonset mode).
	InventoryAgentSelector string
	// InventoryAgentPort is the cache-agent's listen port (daemonset mode).
	InventoryAgentPort int

	// BudgetSource picks the node memory budget: auto (GPU labels when
	// present, else allocatable memory), gpu-labels, allocatable.
	BudgetSource string
	// DefaultOverheadGiB is the serving overhead when no preset says.
	DefaultOverheadGiB float64
	// UnifiedHostHeadroomGiB is the memory a unified-memory GPU node keeps
	// for its host beside vLLM's claim (--gpu-memory-utilization of the
	// whole memory): a preset whose claim leaves less is refused.
	UnifiedHostHeadroomGiB float64
	// ReadyTimeout bounds WaitReady.
	ReadyTimeout time.Duration
	// ScaleUpTimeout is the GPU pool's scale-up budget: how long a predictor
	// may wait for a node while Karpenter refuses to launch one
	// (InsufficientInstanceCapacity) before its scheduling step, and the
	// phase, fail naming the refusal. Counted from the pod's creation; 0
	// never fails it.
	ScaleUpTimeout time.Duration
	// PollInterval is the readiness / job progress poll period.
	PollInterval time.Duration
}

// OllamaOptions configures the ollama driver.
type OllamaOptions struct {
	Instance string
	// Endpoint is the Ollama API base URL as reached by model-manager.
	Endpoint string
	// AgentHost is the Ollama host written into kagent ModelConfigs (as
	// reached by agent pods). Defaults to Endpoint.
	AgentHost string
	// Timeout bounds non-streaming API calls.
	Timeout time.Duration
	// MemoryBudgetGiB is the operator's memory budget for the proxied host in
	// GiB (decimals allowed), reported on the host node instead of MemTotal of
	// the pod's /proc/meminfo — for installs where the pod's view is not the
	// host's. Empty or 0: none. Parsed by the driver so that an unusable value
	// is reported on the node rather than dropped.
	MemoryBudgetGiB string
	// ContextLength is the context window in tokens written into Ollama
	// ModelConfigs as options.num_ctx and used by loads, capped at each
	// model's own context length. Ollama reserves the KV cache for the whole
	// window in the host's memory when it loads the model. 0 writes none:
	// Ollama's own default applies, which depends on the host's VRAM.
	ContextLength int64
	// Think is the chat request's think field written into the ModelConfigs
	// of models with the thinking capability (spec.ollama.think): false has
	// them answer directly, true has them reason first. Nil writes none and
	// leaves Ollama's default, under which such a model thinks before every
	// answer.
	Think *bool
}

// LemonadeOptions configures the lemonade driver.
type LemonadeOptions struct {
	Instance string
	// Endpoint is the Lemonade Server base URL as reached by model-manager
	// (its API lives under /api/v1).
	Endpoint string
	// AgentHost is the Lemonade Server base URL as reached by agent pods; the
	// driver appends /api/v1 and writes it into kagent ModelConfigs as the
	// OpenAI-compatible baseUrl. Defaults to Endpoint.
	AgentHost string
	// Timeout bounds non-streaming API calls.
	Timeout time.Duration
	// LoadTimeout bounds a load: Lemonade starts the backend process and reads
	// the weights before it answers (0: 10 minutes).
	LoadTimeout time.Duration
}

// LMStudioOptions configures the lmstudio driver.
type LMStudioOptions struct {
	Instance string
	// Endpoint is the LM Studio base URL as reached by model-manager (its
	// API lives under /api/v1).
	Endpoint string
	// AgentHost is the LM Studio base URL as reached by agent pods; the
	// driver appends /v1 and writes it into kagent ModelConfigs as the
	// OpenAI-compatible baseUrl. Defaults to Endpoint.
	AgentHost string
	// Timeout bounds non-streaming API calls.
	Timeout time.Duration
	// LoadTimeout bounds a load: LM Studio reads the weights before it
	// answers (0: 10 minutes).
	LoadTimeout time.Duration
}

// Factory builds a Backend from Options.
type Factory func(opts Options) (Backend, error)

var (
	registryMu sync.RWMutex
	registry   = map[Name]Factory{}
)

// Register makes a driver available to New. Drivers are registered
// explicitly by the command wiring, not via init side effects.
func Register(name Name, f Factory) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[name] = f
}

// New builds the named driver.
func New(name Name, opts Options) (Backend, error) {
	registryMu.RLock()
	f, ok := registry[name]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown backend %q (available: %s)", name, strings.Join(Names(), ", "))
	}
	return f(opts)
}

// Names lists the registered drivers, sorted.
func Names() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, string(n))
	}
	sort.Strings(names)
	return names
}
