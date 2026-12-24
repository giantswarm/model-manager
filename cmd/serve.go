package cmd

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/giantswarm/mcp-toolkit/httpx"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/giantswarm/mcp-oauth/providers"
	oauthstorage "github.com/giantswarm/mcp-oauth/storage"
	oauthvalkey "github.com/giantswarm/mcp-oauth/storage/valkey"
	"github.com/giantswarm/mcp-toolkit/telemetry/metrics"
	"github.com/giantswarm/mcp-toolkit/telemetry/tracing"
	"github.com/giantswarm/mcp-toolkit/toolpolicy"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	valkey "github.com/valkey-io/valkey-go"
	"github.com/valkey-io/valkey-go/valkeyotel"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/openapi"

	credentialclient "github.com/giantswarm/credential-api/client"

	"github.com/giantswarm/model-manager/internal/api"
	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/backend/kserve"
	"github.com/giantswarm/model-manager/internal/backend/lemonade"
	"github.com/giantswarm/model-manager/internal/backend/lmstudio"
	"github.com/giantswarm/model-manager/internal/backend/ollama"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/kube"
	"github.com/giantswarm/model-manager/internal/modelconfig"
	"github.com/giantswarm/model-manager/internal/registry"
	"github.com/giantswarm/model-manager/internal/server"
	"github.com/giantswarm/model-manager/internal/service"
	"github.com/giantswarm/model-manager/internal/wiring"
)

type serveOptions struct {
	listen string

	backendName           string
	backendNameSet        bool
	backends              string
	ollamaEndpoint        string
	ollamaAgentHost       string
	ollamaMemoryBudgetGiB string
	ollamaContextLength   int
	ollamaThink           string

	lemonadeEndpoint  string
	lemonadeAgentHost string

	lmstudioEndpoint  string
	lmstudioAgentHost string

	kserve kserveFlags

	namespace         string
	kubeconfig        string
	kubeContext       string
	inCluster         bool
	wiringDisabled    bool
	kagentNamespace   string
	kagentAPIVersion  string
	modelConfigPrefix string
	instance          string
	autoWire          bool
	defaultKeepAlive  string
	reconcileInterval time.Duration

	mcpEnabled       bool
	mcpPath          string
	toolTimeout      time.Duration
	maxResponseBytes int
	shutdownTimeout  time.Duration

	oauthEnabled                  bool
	oauthBaseURL                  string
	oauthProvider                 string
	dexIssuerURL                  string
	dexClientID                   string
	dexClientSecret               string
	dexCAFile                     string
	dexAllowPrivateIP             bool
	googleClientID                string
	googleClientSecret            string
	oauthTrustedAudiences         string
	ssoAllowPrivateIPs            bool
	ssoAllowPrivateIPJWKSHosts    string
	allowPublicClientRegistration bool
	downstreamOAuth               bool
	credentialAPIURL              string
	credentialAPITokenFile        string
	githubAPIURL                  string
	orgsFluxNamespace             string
	githubOAuthClientID           string
	githubOAuthClientIDFile       string
	githubOAuthClientSecretFile   string
	githubExchangeEndpoint        string
	githubExchangeClient          string
	githubExchangeClientFile      string
	githubExchangeSecretFile      string
	githubExchangeAudience        string
	githubExchangeCAFile          string

	jobRetention          time.Duration
	sharedJobs            bool
	staticBackendInstance string
}

// kserveFlags are the kserve driver's settings. Empty serving-layer values are
// taken from the platform's discovery ConfigMap (kind ModelServingConfig).
type kserveFlags struct {
	discoveryNamespace  string
	discoveryConfigMap  string
	namespace           string
	gpuResourceName     string
	cacheClaim          string
	cacheMountPath      string
	cacheNodes          string
	cacheIndexConfigMap string
	presetNamespace     string
	presetSelector      string
	hfEndpoint          string
	hfTokenSecret       string
	hfTokenSecretKey    string
	hfTimeout           time.Duration
	registryConfig      string
	registryCAFile      string
	registryCAHosts     string
	downloadImage       string
	downloadIgnore      string
	downloadStall       time.Duration
	downloadEphRequest  string
	downloadEphLimit    string
	initImage           string
	jobTTL              time.Duration
	inventoryTTL        time.Duration
	inventoryTimeout    time.Duration
	inventoryMode       string
	inventorySelector   string
	inventoryAgentPort  int
	budgetSource        string
	defaultOverheadGiB  float64
	unifiedHeadroomGiB  float64
	readyTimeout        time.Duration
	scaleUpTimeout      time.Duration
	pollInterval        time.Duration
}

func newServeCmd() *cobra.Command {
	o := &serveOptions{}
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the REST + MCP server",
		Long: `Run the model-manager server. Every flag can also be set through the
environment variable named next to it; flags win over the environment.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o.backendNameSet = cmd.Flags().Changed("backend") || os.Getenv("MODEL_MANAGER_BACKEND") != ""
			o.staticBackendInstance = staticBackendInstance(cmd.Flags())
			return runServe(cmd.Context(), o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.listen, "listen", envOr("MODEL_MANAGER_LISTEN", ":8080"), "Listen address (MODEL_MANAGER_LISTEN)")
	f.DurationVar(&o.toolTimeout, "tool-timeout", envDuration("MODEL_MANAGER_TOOL_TIMEOUT", 30*time.Second), "MCP tool deadline; nonpositive disables (MODEL_MANAGER_TOOL_TIMEOUT)")
	f.IntVar(&o.maxResponseBytes, "max-response-bytes", envInt("MODEL_MANAGER_MAX_RESPONSE_BYTES", 128*1024), "Maximum complete JSON MCP tool result; nonpositive disables (MODEL_MANAGER_MAX_RESPONSE_BYTES)")
	f.DurationVar(&o.shutdownTimeout, "shutdown-timeout", envDuration("MODEL_MANAGER_SHUTDOWN_TIMEOUT", defaultShutdownTimeout), "Total shutdown budget, including five seconds reserved for telemetry; must exceed 5s (MODEL_MANAGER_SHUTDOWN_TIMEOUT)")
	f.StringVar(&o.backendName, "backend", envOr("MODEL_MANAGER_BACKEND", ""), "Static serving backend: ollama|kserve|lemonade|lmstudio — the one-backend form of --backends. Empty, like --backends, starts with no backend: backends are then registered at runtime with add_serving_backend (MODEL_MANAGER_BACKEND)")
	f.StringVar(&o.namespace, "namespace", envOr("MODEL_MANAGER_NAMESPACE", envOr("POD_NAMESPACE", "")), "model-manager's own namespace, where backend documents (ConfigMaps labelled agent-platform.giantswarm.io/model-backend=true) are watched and written; empty disables runtime registration (MODEL_MANAGER_NAMESPACE, POD_NAMESPACE)")
	f.StringVar(&o.backends, "backends", envOr("MODEL_MANAGER_BACKENDS", ""), "Comma-separated serving backends to run at once (ollama,lemonade,lmstudio,kserve), each at most once, in the operator's order: the first is the default backend, the one GET /api/v1/backend describes and an unqualified pull goes to. Empty runs --backend alone; when both are set the single value must be listed (MODEL_MANAGER_BACKENDS)")
	f.StringVar(&o.ollamaEndpoint, "ollama-endpoint", envOr("OLLAMA_ENDPOINT", "http://127.0.0.1:11434"), "Ollama API base URL as reached by model-manager (OLLAMA_ENDPOINT)")
	f.StringVar(&o.ollamaAgentHost, "ollama-agent-host", envOr("OLLAMA_AGENT_HOST", ""), "Ollama host written into kagent ModelConfigs, as reached by agent pods; defaults to --ollama-endpoint (OLLAMA_AGENT_HOST)")
	f.IntVar(&o.ollamaContextLength, "ollama-context-length", envInt("MODEL_MANAGER_OLLAMA_CONTEXT_LENGTH", ollama.DefaultContextLength), "Context window in tokens that agents run Ollama models at: written into every Ollama ModelConfig as options.num_ctx and used by loads, capped at each model's own context length. Ollama reserves the KV cache for the whole window in the host's memory at load. 0 writes none, and Ollama's own default applies, which it derives from the host's VRAM: 4096 tokens below 24 GiB, too few for an agent's system prompt and tool schemas (MODEL_MANAGER_OLLAMA_CONTEXT_LENGTH)")
	f.StringVar(&o.ollamaThink, "ollama-think", envSet("MODEL_MANAGER_OLLAMA_THINK", ollama.DefaultThink), "Think field that agents send to Ollama models with the thinking capability, written into their ModelConfigs as spec.ollama.think: false has them answer directly, true has them reason before every answer. Empty writes none, and Ollama's default applies, under which such a model thinks: 1.5–2k tokens per model call, minutes on a CPU, and a small model can put its whole answer into the thinking, leaving the agent's reply empty. Models without the capability get none, since Ollama refuses true for them (MODEL_MANAGER_OLLAMA_THINK; set and empty writes none)")
	f.StringVar(&o.ollamaMemoryBudgetGiB, "ollama-memory-budget-gib", envOr("MODEL_MANAGER_OLLAMA_MEMORY_BUDGET_GIB", ""), "Memory budget of the proxied host in GiB (decimals allowed), reported on /api/v1/nodes as budgetSource=override instead of MemTotal of the pod's /proc/meminfo — for Docker Desktop, another VM-backed runtime or an Ollama on another machine; empty or 0: the pod's view (MODEL_MANAGER_OLLAMA_MEMORY_BUDGET_GIB)")
	f.StringVar(&o.lemonadeEndpoint, "lemonade-endpoint", envOr("LEMONADE_ENDPOINT", lemonade.DefaultEndpoint), "Lemonade Server base URL as reached by model-manager; its API is under /api/v1 (LEMONADE_ENDPOINT)")
	f.StringVar(&o.lemonadeAgentHost, "lemonade-agent-host", envOr("LEMONADE_AGENT_HOST", ""), "Lemonade Server base URL as reached by agent pods, written into kagent ModelConfigs as the OpenAI-compatible baseUrl with /api/v1 appended; defaults to --lemonade-endpoint (LEMONADE_AGENT_HOST)")
	f.StringVar(&o.lmstudioEndpoint, "lmstudio-endpoint", envOr("LMSTUDIO_ENDPOINT", lmstudio.DefaultEndpoint), "LM Studio base URL as reached by model-manager; its API is under /api/v1 (LMSTUDIO_ENDPOINT)")
	f.StringVar(&o.lmstudioAgentHost, "lmstudio-agent-host", envOr("LMSTUDIO_AGENT_HOST", ""), "LM Studio base URL as reached by agent pods, written into kagent ModelConfigs as the OpenAI-compatible baseUrl with /v1 appended; defaults to --lmstudio-endpoint (LMSTUDIO_AGENT_HOST)")

	k := &o.kserve
	f.StringVar(&k.discoveryNamespace, "kserve-discovery-namespace", envOr("KSERVE_DISCOVERY_NAMESPACE", envOr("POD_NAMESPACE", "")), "Namespace of the model-serving discovery ConfigMap; defaults to the pod's namespace (KSERVE_DISCOVERY_NAMESPACE, POD_NAMESPACE)")
	f.StringVar(&k.discoveryConfigMap, "kserve-discovery-configmap", envOr("KSERVE_DISCOVERY_CONFIGMAP", kserve.DefaultDiscoveryConfigMap), "Name of the discovery ConfigMap (kind ModelServingConfig, key config.yaml) (KSERVE_DISCOVERY_CONFIGMAP)")
	f.StringVar(&k.namespace, "kserve-namespace", envOr("KSERVE_NAMESPACE", ""), "Serving namespace for LLMInferenceServices, download Jobs and the cache claim; empty: discovery, else "+kserve.DefaultNamespace+" (KSERVE_NAMESPACE)")
	f.StringVar(&k.gpuResourceName, "kserve-gpu-resource", envOr("KSERVE_GPU_RESOURCE", ""), "Accelerator resource name; empty: discovery, else "+kserve.DefaultGPUResourceName+" (KSERVE_GPU_RESOURCE)")
	f.StringVar(&k.cacheClaim, "kserve-cache-claim", envOr("KSERVE_CACHE_CLAIM", ""), "PersistentVolumeClaim of the Hugging Face cache in the serving namespace; empty: discovery, else "+kserve.DefaultCacheClaim+" (KSERVE_CACHE_CLAIM)")
	f.StringVar(&k.cacheMountPath, "kserve-cache-mount-path", envOr("KSERVE_CACHE_MOUNT_PATH", ""), "Where predictors mount the cache; empty: discovery, else "+kserve.DefaultCacheMountPath+" (KSERVE_CACHE_MOUNT_PATH)")
	f.StringVar(&k.cacheNodes, "kserve-cache-nodes", envOr("KSERVE_CACHE_NODES", ""), "Comma-separated nodes holding the cache; empty derives them from the bound PersistentVolume's node affinity (KSERVE_CACHE_NODES)")
	f.StringVar(&k.cacheIndexConfigMap, "kserve-cache-index-configmap", envOr("KSERVE_CACHE_INDEX_CONFIGMAP", kserve.DefaultCacheIndexConfigMap), "ConfigMap in the serving namespace that remembers which Hugging Face repository filled which cache directory: recorded while an LLMInferenceService serves from it, kept after it is gone (KSERVE_CACHE_INDEX_CONFIGMAP)")
	f.StringVar(&k.presetNamespace, "kserve-preset-namespace", envOr("KSERVE_PRESET_NAMESPACE", ""), "Namespace of the serving-preset ConfigMaps; empty: discovery, else the discovery namespace (KSERVE_PRESET_NAMESPACE)")
	f.StringVar(&k.presetSelector, "kserve-preset-selector", envOr("KSERVE_PRESET_SELECTOR", ""), "Label selector of the serving-preset ConfigMaps; empty: discovery, else "+kserve.DefaultPresetSelector+" (KSERVE_PRESET_SELECTOR)")
	f.StringVar(&k.hfEndpoint, "kserve-hf-endpoint", envOr("KSERVE_HF_ENDPOINT", kserve.DefaultHFEndpoint), "Hugging Face Hub base URL (KSERVE_HF_ENDPOINT)")
	f.StringVar(&k.hfTokenSecret, "kserve-hf-token-secret", envOr("KSERVE_HF_TOKEN_SECRET", ""), "Secret in the serving namespace holding a Hugging Face token for gated repositories (KSERVE_HF_TOKEN_SECRET)")
	f.StringVar(&k.hfTokenSecretKey, "kserve-hf-token-secret-key", envOr("KSERVE_HF_TOKEN_SECRET_KEY", kserve.DefaultHFTokenSecretKey), "Key of the token in that Secret (KSERVE_HF_TOKEN_SECRET_KEY)")
	f.DurationVar(&k.hfTimeout, "kserve-hf-timeout", envDuration("KSERVE_HF_TIMEOUT", kserve.DefaultHFTimeout), "Time budget of the Hugging Face Hub lookups of one fit check (repository metadata, file tree, safetensors index) or search; a hub that does not answer (egress blocked) lets check_model_fit fall back to the preset's requirements within a client's meta-tool deadline. Download Jobs are not affected (KSERVE_HF_TIMEOUT)")
	f.StringVar(&k.registryConfig, "kserve-model-registry-config", envOr("KSERVE_MODEL_REGISTRY_CONFIG", ""), "A Docker config file, the .dockerconfigjson of a kubernetes.io/dockerconfigjson Secret: check_model_fit reads a model image (oci://) of a registry it has credentials for with them, over HTTPS only, and sends them to that host only. Read again for every image; a file that does not exist holds none (KSERVE_MODEL_REGISTRY_CONFIG)")
	f.StringVar(&k.registryCAFile, "kserve-model-registry-ca-file", envOr("KSERVE_MODEL_REGISTRY_CA_FILE", ""), "PEM CA bundle trusted, beside the system's, for the model image registries of --kserve-model-registry-ca-hosts (KSERVE_MODEL_REGISTRY_CA_FILE)")
	f.StringVar(&k.registryCAHosts, "kserve-model-registry-ca-hosts", envOr("KSERVE_MODEL_REGISTRY_CA_HOSTS", ""), "Comma-separated registries (host[:port]) --kserve-model-registry-ca-file is trusted for; empty: those --kserve-model-registry-config has credentials for (KSERVE_MODEL_REGISTRY_CA_HOSTS)")
	f.StringVar(&k.downloadImage, "kserve-download-image", envOr("KSERVE_DOWNLOAD_IMAGE", kserve.DefaultDownloadImage), "Image of the pre-warm download Job (the KServe storage-initializer) (KSERVE_DOWNLOAD_IMAGE)")
	f.DurationVar(&k.downloadStall, "kserve-download-stall-timeout", envDuration("KSERVE_DOWNLOAD_STALL_TIMEOUT", kserve.DefaultDownloadStallTimeout), "A download Job that writes nothing to its target directory for this long fails with a reason the pull job shows instead of hanging; partial files stay for a retry (KSERVE_DOWNLOAD_STALL_TIMEOUT)")
	f.StringVar(&k.downloadEphRequest, "kserve-download-ephemeral-storage-request", envOr("KSERVE_DOWNLOAD_EPHEMERAL_STORAGE_REQUEST", kserve.DefaultDownloadStorageRequest), "ephemeral-storage request of the download Job's container (KSERVE_DOWNLOAD_EPHEMERAL_STORAGE_REQUEST)")
	f.StringVar(&k.downloadEphLimit, "kserve-download-ephemeral-storage-limit", envOr("KSERVE_DOWNLOAD_EPHEMERAL_STORAGE_LIMIT", kserve.DefaultDownloadStorageLimit), "ephemeral-storage limit of the download Job's container, also the sizeLimit of its tmp emptyDir; the weights land on the cache claim, not here (KSERVE_DOWNLOAD_EPHEMERAL_STORAGE_LIMIT)")
	f.StringVar(&k.downloadIgnore, "kserve-download-ignore-patterns", envOr("KSERVE_DOWNLOAD_IGNORE_PATTERNS", ""), "Comma-separated file patterns downloads skip (STORAGE_IGNORE_PATTERNS); empty downloads the whole repository like an LLMInferenceService does (KSERVE_DOWNLOAD_IGNORE_PATTERNS)")
	f.StringVar(&k.initImage, "kserve-init-image", envOr("KSERVE_INIT_IMAGE", kserve.DefaultInitImage), "Image that prepares cache directories and scans the cache (KSERVE_INIT_IMAGE)")
	f.DurationVar(&k.jobTTL, "kserve-job-ttl", envDuration("KSERVE_JOB_TTL", kserve.DefaultJobTTL), "ttlSecondsAfterFinished of download Jobs (KSERVE_JOB_TTL)")
	f.DurationVar(&k.inventoryTTL, "kserve-inventory-ttl", envDuration("KSERVE_INVENTORY_TTL", kserve.DefaultInventoryTTL), "How long a cache scan is reused (KSERVE_INVENTORY_TTL)")
	f.DurationVar(&k.inventoryTimeout, "kserve-inventory-timeout", envDuration("KSERVE_INVENTORY_TIMEOUT", kserve.DefaultInventoryTimeout), "Time budget of one cache scan (scan pod or cache-agent request) (KSERVE_INVENTORY_TIMEOUT)")
	f.StringVar(&k.inventoryMode, "kserve-inventory-mode", envOr("KSERVE_INVENTORY_MODE", kserve.InventoryModePod), "How a node's cache is read: pod (a short-lived scan pod per node) or daemonset (the cache-agent DaemonSet pod on the node, `model-manager cache-agent`) (KSERVE_INVENTORY_MODE)")
	f.StringVar(&k.inventorySelector, "kserve-inventory-agent-selector", envOr("KSERVE_INVENTORY_AGENT_SELECTOR", kserve.DefaultInventoryAgentSelector), "Label selector of the cache-agent pods in the serving namespace (daemonset mode) (KSERVE_INVENTORY_AGENT_SELECTOR)")
	f.IntVar(&k.inventoryAgentPort, "kserve-inventory-agent-port", envInt("KSERVE_INVENTORY_AGENT_PORT", kserve.DefaultInventoryAgentPort), "Port of the cache-agent pods (daemonset mode) (KSERVE_INVENTORY_AGENT_PORT)")
	f.StringVar(&k.budgetSource, "kserve-budget-source", envOr("KSERVE_BUDGET_SOURCE", kserve.DefaultBudgetSource), "Node memory budget: auto (GPU labels when present, else allocatable memory), gpu-labels, allocatable; the node annotation "+kserve.BudgetAnnotation+" (GiB) overrides it per node (KSERVE_BUDGET_SOURCE)")
	f.Float64Var(&k.defaultOverheadGiB, "kserve-default-overhead-gib", envFloat("KSERVE_DEFAULT_OVERHEAD_GIB", kserve.DefaultOverheadGiB), "Serving overhead added to the weights when the preset has none (KSERVE_DEFAULT_OVERHEAD_GIB)")
	f.Float64Var(&k.unifiedHeadroomGiB, "kserve-unified-host-headroom-gib", envFloat("KSERVE_UNIFIED_HOST_HEADROOM_GIB", kserve.DefaultUnifiedHostHeadroomGiB), "Memory a unified-memory GPU node (GPUs without memory of their own, a GB10) keeps for its host beside vLLM's --gpu-memory-utilization share of the whole memory; a preset whose share leaves less is refused (KSERVE_UNIFIED_HOST_HEADROOM_GIB)")
	f.DurationVar(&k.readyTimeout, "kserve-ready-timeout", envDuration("KSERVE_READY_TIMEOUT", kserve.DefaultReadyTimeout), "How long a load job waits for an LLMInferenceService to become ready (KSERVE_READY_TIMEOUT)")
	f.DurationVar(&k.scaleUpTimeout, "kserve-scale-up-timeout", envDuration("KSERVE_SCALE_UP_TIMEOUT", kserve.DefaultScaleUpTimeout), "The GPU pool's scale-up budget: how long a predictor may wait for a node while Karpenter refuses to launch one (InsufficientInstanceCapacity) before its scheduling step and the phase read failed naming the refusal, counted from the pod's creation (KSERVE_SCALE_UP_TIMEOUT)")
	f.DurationVar(&k.pollInterval, "kserve-poll-interval", envDuration("KSERVE_POLL_INTERVAL", kserve.DefaultPollInterval), "Poll period for Job progress and readiness (KSERVE_POLL_INTERVAL)")

	f.StringVar(&o.kubeconfig, "kubeconfig", envOr("KUBECONFIG", ""), "Kubeconfig path for agent wiring; empty uses the default loading rules or in-cluster auth (KUBECONFIG)")
	f.StringVar(&o.kubeContext, "kube-context", envOr("KUBE_CONTEXT", ""), "Kubeconfig context override (KUBE_CONTEXT)")
	f.BoolVar(&o.inCluster, "in-cluster", envBool("KUBERNETES_IN_CLUSTER", false), "Force in-cluster Kubernetes auth (KUBERNETES_IN_CLUSTER)")
	f.BoolVar(&o.wiringDisabled, "disable-wiring", envBool("MODEL_MANAGER_DISABLE_WIRING", false), "Do not touch kagent ModelConfigs at all; the wire capability reports false (MODEL_MANAGER_DISABLE_WIRING)")
	f.StringVar(&o.kagentNamespace, "kagent-namespace", envOr("KAGENT_NAMESPACE", "kagent"), "Namespace where ModelConfigs are created (KAGENT_NAMESPACE)")
	f.StringVar(&o.kagentAPIVersion, "kagent-api-version", envOr("KAGENT_API_VERSION", "auto"), "ModelConfig API version: auto discovers group and version, a bare version (v1alpha3) discovers the group serving it, a group/version (api.kagent.dev/v1alpha3) pins both. Discovery prefers api.kagent.dev over kagent.dev and re-runs every minute (KAGENT_API_VERSION)")
	f.StringVar(&o.modelConfigPrefix, "modelconfig-prefix", envOr("MODELCONFIG_PREFIX", ""), "Prefix for generated ModelConfig names (MODELCONFIG_PREFIX)")
	f.StringVar(&o.instance, "instance", envOr("MODEL_MANAGER_INSTANCE", hostname()), "Name of this model-manager among those writing ModelConfigs into the kagent namespace: written as the model-manager.giantswarm.io/instance label on every ModelConfig it creates, and only ModelConfigs carrying it are deleted on unload or unwire. Defaults to the host name; the chart sets <release namespace>-<release name>. Give each process on one host its own (MODEL_MANAGER_INSTANCE)")
	f.BoolVar(&o.autoWire, "auto-wire", envBool("MODEL_MANAGER_AUTO_WIRE", true), "Create a ModelConfig after a supported download or when serving starts. Retry serve_model to repair missing wiring once the model is ready (MODEL_MANAGER_AUTO_WIRE)")
	f.StringVar(&o.defaultKeepAlive, "default-keep-alive", envOr("MODEL_MANAGER_DEFAULT_KEEP_ALIVE", ollama.DefaultKeepAlive), "Default keep-alive for load requests (ollama; on lemonade only -1 has a meaning: it pins the model) (MODEL_MANAGER_DEFAULT_KEEP_ALIVE)")
	f.DurationVar(&o.reconcileInterval, "reconcile-interval", envDuration("MODEL_MANAGER_RECONCILE_INTERVAL", 30*time.Second), "How often to reconcile serving routes and, when authorized, cache metadata and ModelConfigs. Set to 0 to disable (MODEL_MANAGER_RECONCILE_INTERVAL)")
	f.BoolVar(&o.mcpEnabled, "mcp-enabled", envBool("MODEL_MANAGER_MCP_ENABLED", true), "Serve the MCP streamable-HTTP endpoint (MODEL_MANAGER_MCP_ENABLED)")
	f.StringVar(&o.mcpPath, "mcp-path", envOr("MODEL_MANAGER_MCP_PATH", "/mcp"), "MCP endpoint path (MODEL_MANAGER_MCP_PATH)")
	f.BoolVar(&o.oauthEnabled, "enable-oauth", envBool("MODEL_MANAGER_OAUTH_ENABLED", false), "Require an OAuth 2.1 bearer token on the MCP endpoint and the REST API (mcp-oauth, configured by the OAUTH_* variables); the caller's identity travels with every request (MODEL_MANAGER_OAUTH_ENABLED)")
	f.StringVar(&o.oauthBaseURL, "oauth-base-url", envOr("MODEL_MANAGER_OAUTH_BASE_URL", ""), "Deprecated: set OAUTH_ISSUER, the public base URL of this server (MODEL_MANAGER_OAUTH_BASE_URL)")
	f.StringVar(&o.oauthProvider, "oauth-provider", envOr("MODEL_MANAGER_OAUTH_PROVIDER", ""), "Deprecated: set OAUTH_PROVIDER (dex, the default, or google) (MODEL_MANAGER_OAUTH_PROVIDER)")
	f.StringVar(&o.dexIssuerURL, "dex-issuer-url", envOr("DEX_ISSUER_URL", ""), "Deprecated: set OAUTH_DEX_ISSUER_URL (DEX_ISSUER_URL)")
	f.StringVar(&o.dexClientID, "dex-client-id", envOr("DEX_CLIENT_ID", ""), "Deprecated: set OAUTH_DEX_CLIENT_ID (DEX_CLIENT_ID)")
	f.StringVar(&o.dexClientSecret, "dex-client-secret", envOr("DEX_CLIENT_SECRET", ""), "Deprecated: set OAUTH_DEX_CLIENT_SECRET or OAUTH_DEX_CLIENT_SECRET_FILE (DEX_CLIENT_SECRET)")
	f.StringVar(&o.dexCAFile, "dex-ca-file", envOr("DEX_CA_FILE", ""), "Deprecated: set OAUTH_DEX_CA_FILE, the PEM CA bundle of a Dex with a private certificate (DEX_CA_FILE)")
	f.BoolVar(&o.dexAllowPrivateIP, "allow-private-oauth-urls", envBool("MODEL_MANAGER_OAUTH_ALLOW_PRIVATE_URLS", false), "Deprecated, no effect: the Dex client reaches private addresses and follows HTTP_PROXY, HTTPS_PROXY and NO_PROXY without it (MODEL_MANAGER_OAUTH_ALLOW_PRIVATE_URLS)")
	f.StringVar(&o.googleClientID, "google-client-id", envOr("GOOGLE_CLIENT_ID", ""), "Deprecated: set OAUTH_GOOGLE_CLIENT_ID (GOOGLE_CLIENT_ID)")
	f.StringVar(&o.googleClientSecret, "google-client-secret", envOr("GOOGLE_CLIENT_SECRET", ""), "Deprecated: set OAUTH_GOOGLE_CLIENT_SECRET or OAUTH_GOOGLE_CLIENT_SECRET_FILE (GOOGLE_CLIENT_SECRET)")
	f.StringVar(&o.oauthTrustedAudiences, "oauth-trusted-audiences", envOr("OAUTH_TRUSTED_AUDIENCES", ""), "Deprecated flag: set OAUTH_TRUSTED_AUDIENCES, the comma-separated OAuth client IDs whose IdP id_tokens are accepted as bearer tokens")
	f.BoolVar(&o.ssoAllowPrivateIPs, "sso-allow-private-ips", envBool("SSO_ALLOW_PRIVATE_IPS", false), "Deprecated, no effect: the issuer host of the configured provider may resolve to a private address for its JWKS without it; list any other JWKS host in --sso-allow-private-ip-jwks-hosts (SSO_ALLOW_PRIVATE_IPS)")
	f.StringVar(&o.ssoAllowPrivateIPJWKSHosts, "sso-allow-private-ip-jwks-hosts", envOr("SSO_ALLOW_PRIVATE_IP_JWKS_HOSTS", ""), "Deprecated: set OAUTH_ALLOW_PRIVATE_IP_JWKS_HOSTS (SSO_ALLOW_PRIVATE_IP_JWKS_HOSTS)")
	f.BoolVar(&o.allowPublicClientRegistration, "allow-public-client-registration", envBool("MODEL_MANAGER_OAUTH_ALLOW_PUBLIC_REGISTRATION", false), "Deprecated: set OAUTH_ALLOW_PUBLIC_CLIENT_REGISTRATION (MODEL_MANAGER_OAUTH_ALLOW_PUBLIC_REGISTRATION)")
	f.BoolVar(&o.downstreamOAuth, "downstream-oauth", envBool("MODEL_MANAGER_DOWNSTREAM_OAUTH", false), "Use the caller's provider ID token for request-scoped Kubernetes operations. Local gateway reconciliation uses the ServiceAccount. Requires --enable-oauth and an API server that trusts the provider (MODEL_MANAGER_DOWNSTREAM_OAUTH)")
	f.StringVar(&o.githubOAuthClientID, "github-oauth-client-id", envOr("MODEL_MANAGER_GITHUB_OAUTH_CLIENT_ID", ""), "GitHub App OAuth client ID")
	f.StringVar(&o.githubOAuthClientIDFile, "github-oauth-client-id-file", envOr("MODEL_MANAGER_GITHUB_OAUTH_CLIENT_ID_FILE", ""), "File containing the GitHub App OAuth client ID")
	f.StringVar(&o.githubOAuthClientSecretFile, "github-oauth-client-secret-file", envOr("MODEL_MANAGER_GITHUB_OAUTH_CLIENT_SECRET_FILE", ""), "File containing the GitHub App OAuth client secret")
	f.StringVar(&o.credentialAPIURL, "credential-api-url", envOr("MODEL_MANAGER_CREDENTIAL_API_URL", ""), "Base URL of credential-api")
	f.StringVar(&o.credentialAPITokenFile, "credential-api-token-file", envOr("MODEL_MANAGER_CREDENTIAL_API_TOKEN_FILE", ""), "Projected ServiceAccount token file for credential-api")
	f.StringVar(&o.githubExchangeEndpoint, "github-token-exchange-endpoint", envOr("MODEL_MANAGER_GITHUB_TOKEN_EXCHANGE_ENDPOINT", ""), "RFC 8693 endpoint (muster's broker) that releases the person's GitHub App user access token for commit mode, in place of the App-pinned registration (MODEL_MANAGER_GITHUB_TOKEN_EXCHANGE_ENDPOINT)")
	f.StringVar(&o.githubExchangeClient, "github-token-exchange-client-id", envOr("MODEL_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_ID", ""), "Confidential token exchange client ID; wins over --github-token-exchange-client-id-file (MODEL_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_ID)")
	f.StringVar(&o.githubExchangeClientFile, "github-token-exchange-client-id-file", envOr("MODEL_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_ID_FILE", ""), "Mounted confidential client ID file, read at startup when --github-token-exchange-client-id is empty (MODEL_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_ID_FILE)")
	f.StringVar(&o.githubExchangeSecretFile, "github-token-exchange-client-secret-file", envOr("MODEL_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_SECRET_FILE", ""), "Mounted confidential client secret file (MODEL_MANAGER_GITHUB_TOKEN_EXCHANGE_CLIENT_SECRET_FILE)")
	f.StringVar(&o.githubExchangeAudience, "github-token-exchange-audience", envOr("MODEL_MANAGER_GITHUB_TOKEN_EXCHANGE_AUDIENCE", ""), "RFC 8693 audience: the provider App (muster's aggregator.providerApps name) whose grant the broker releases, named in grant_required answers (MODEL_MANAGER_GITHUB_TOKEN_EXCHANGE_AUDIENCE)")
	f.StringVar(&o.githubExchangeCAFile, "github-token-exchange-ca-file", envOr("MODEL_MANAGER_GITHUB_TOKEN_EXCHANGE_CA_FILE", ""), "Additional CA bundle for token exchange (MODEL_MANAGER_GITHUB_TOKEN_EXCHANGE_CA_FILE)")
	f.StringVar(&o.githubAPIURL, "github-api-url", envOr("MODEL_MANAGER_GITHUB_API_URL", server.DefaultGitHubAPIURL), "GitHub REST API base URL for GET /user on the fetched user access token and commit mode's pull request (MODEL_MANAGER_GITHUB_API_URL)")
	f.BoolVar(&o.sharedJobs, "shared-jobs", envBool("MODEL_MANAGER_SHARED_JOBS", false), "Keep jobs in the Valkey of the OAuth storage, so every replica reads and cancels them (MODEL_MANAGER_SHARED_JOBS)")
	f.StringVar(&o.orgsFluxNamespace, "organizations-flux-namespace", envOr("MODEL_MANAGER_ORGANIZATIONS_FLUX_NAMESPACE", ""), "The namespace whose Flux Kustomizations commit mode follows into a namespace without Flux labels, such as an organization namespace, by spec.targetNamespace: agent-platform-operator's Kustomizations of the organization namespaces. model-manager's ServiceAccount lists them there only, and reads there the Kustomization an existing object's labels name where the caller may not. Empty: such a namespace has no commit target (MODEL_MANAGER_ORGANIZATIONS_FLUX_NAMESPACE)")
	f.DurationVar(&o.jobRetention, "job-retention", envDuration("MODEL_MANAGER_JOB_RETENTION", 24*time.Hour), "How long finished jobs stay listed (MODEL_MANAGER_JOB_RETENTION)")
	return cmd
}

func warnDeprecatedOAuthOptions(o *serveOptions, log *slog.Logger) {
	if o.dexAllowPrivateIP {
		log.Warn("--allow-private-oauth-urls (MODEL_MANAGER_OAUTH_ALLOW_PRIVATE_URLS) has no effect and remains accepted throughout 1.x: the Dex client reaches private addresses and follows HTTP_PROXY, HTTPS_PROXY and NO_PROXY without it")
	}
	if o.ssoAllowPrivateIPs {
		log.Warn("--sso-allow-private-ips (SSO_ALLOW_PRIVATE_IPS) has no effect and remains accepted throughout 1.x: the issuer host of the configured provider may resolve to a private address for its JWKS without it; list any other JWKS host in OAUTH_ALLOW_PRIVATE_IP_JWKS_HOSTS")
	}
}

func runServe(ctx context.Context, o *serveOptions) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The root command owns the budget so log flushing shares its deadline.
	budget, ok := ctx.Value(shutdownBudgetKey{}).(*shutdownBudget)
	if !ok {
		return errors.New("serve requires the root command's shutdown budget")
	}
	stopBudget := context.AfterFunc(ctx, budget.Start)
	defer stopBudget()
	log := slog.Default()
	warnDeprecatedOAuthOptions(o, log)
	shutdownTracing, err := tracing.Init(ctx, tracing.WithServiceName("model-manager"), tracing.WithServiceVersion(build.Version))
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	otel.SetTextMapPropagator(propagation.TraceContext{})
	defer func() {
		flushCtx, cancel := context.WithTimeout(budget.Context(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(flushCtx); err != nil {
			log.Warn("flushing traces", "error", err)
		}
	}()
	shutdownMetrics, err := metrics.Init(ctx, metrics.WithServiceName("model-manager"), metrics.WithServiceVersion(build.Version))
	if err != nil {
		return fmt.Errorf("metrics: %w", err)
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(budget.Context(), 5*time.Second)
		defer cancel()
		if err := shutdownMetrics(flushCtx); err != nil {
			log.Warn("flushing metrics", "error", err)
		}
	}()
	if o.downstreamOAuth && !o.oauthEnabled {
		return fmt.Errorf("--downstream-oauth needs --enable-oauth: without OAuth there is no caller token to present to the Kubernetes API")
	}

	if !o.wiringDisabled && strings.TrimSpace(o.instance) == "" {
		return fmt.Errorf("--instance is empty: agent wiring records the instance that creates a ModelConfig, so it deletes only its own; name this model-manager or set --disable-wiring")
	}

	var credentialAPI *credentialclient.Client
	if o.credentialAPIURL != "" || o.credentialAPITokenFile != "" {
		if o.credentialAPIURL == "" || o.credentialAPITokenFile == "" || !o.downstreamOAuth || o.wiringDisabled {
			return fmt.Errorf("credential-api requires its URL, projected token file, downstream OAuth and agent wiring")
		}
		credentialAPI, err = newCredentialAPIClient(o.credentialAPIURL, o.credentialAPITokenFile)
		if err != nil {
			return fmt.Errorf("configure credential-api: %w", err)
		}
	}

	var oauthSettings oauthconfig.Settings
	if o.oauthEnabled {
		if oauthSettings, err = loadOAuthSettings(o, log); err != nil {
			return fmt.Errorf("oauth: %w", err)
		}
	}
	if err := validateGitHubExchange(o, oauthSettings.Dex != nil); err != nil {
		return err
	}

	names, err := backendNames(o.backendName, o.backendNameSet, o.backends)
	if err != nil {
		return err
	}
	if o.sharedJobs && (oauthSettings.Valkey == nil || oauthSettings.Valkey.Username == "" || oauthSettings.Valkey.KeyPrefix == "") {
		return errors.New("--shared-jobs requires Valkey OAuth storage with its own ACL user and key prefix")
	}
	hasKServe := slices.Contains(names, backend.NameKServe)
	ollamaThink, err := ollama.ParseThink(o.ollamaThink)
	if err != nil {
		return err
	}

	// Kubernetes access: required by the kserve driver and by runtime
	// backend registration (the documents are ConfigMaps), optional (wiring
	// only) otherwise.
	var clients *kube.Factory
	if c, err := kube.New(kube.Config{Kubeconfig: o.kubeconfig, Context: o.kubeContext, InCluster: o.inCluster}); err != nil {
		if hasKServe {
			return fmt.Errorf("the kserve backend needs Kubernetes access: %w", err)
		}
		log.Warn("no Kubernetes access: agent wiring and runtime backend registration are off", "error", err)
	} else {
		clients = c
	}

	backend.Register(backend.NameOllama, ollama.Factory)
	backend.Register(backend.NameKServe, kserve.Factory)
	backend.Register(backend.NameLemonade, lemonade.Factory)
	backend.Register(backend.NameLMStudio, lmstudio.Factory)
	opts := backend.Options{
		Ollama:   backend.OllamaOptions{Endpoint: o.ollamaEndpoint, AgentHost: o.ollamaAgentHost, MemoryBudgetGiB: o.ollamaMemoryBudgetGiB, ContextLength: int64(o.ollamaContextLength), Think: ollamaThink},
		KServe:   o.kserve.options(),
		Lemonade: backend.LemonadeOptions{Endpoint: o.lemonadeEndpoint, AgentHost: o.lemonadeAgentHost},
		LMStudio: backend.LMStudioOptions{Endpoint: o.lmstudioEndpoint, AgentHost: o.lmstudioAgentHost},
	}
	opts.KServe.LLMEndpointNamespace = o.namespace
	if clients != nil {
		opts.KServe.Dynamic = clients.Dynamic
		opts.KServe.Clientset = clients.Clientset
		// Per-call clients: the caller's own when the request carries the
		// caller's token (downstream OAuth), the ServiceAccount's otherwise.
		opts.KServe.ClientsFor = func(ctx context.Context) (kubernetes.Interface, dynamic.Interface, error) {
			caller, err := clients.For(ctx)
			if err != nil {
				return nil, nil, err
			}
			return caller.Clientset, caller.Dynamic, nil
		}
		// A remote target's backend gets the target's clients in place of
		// these (backendBuilder) and reads the Flux objects that apply there
		// on this cluster, as the caller, as commit mode does.
		opts.KServe.FluxDynamic = func(ctx context.Context) (dynamic.Interface, error) {
			caller, err := clients.For(ctx)
			if err != nil {
				return nil, err
			}
			return caller.Dynamic, nil
		}
	}
	staticOptions := opts
	staticOptions.Instance = o.staticBackendInstance
	backends := make([]backend.Backend, 0, len(names))
	for _, name := range names {
		b, err := backend.New(name, staticOptions)
		if err != nil {
			return err
		}
		log.Info("backend ready", "backend", b.Name(), "capabilities", b.Capabilities(), "default", len(backends) == 0)
		backends = append(backends, b)
	}

	var (
		wirer        wiring.Wirer
		wiringInfo   *service.WiringInfo
		modelConfigs *modelconfig.Service
	)
	switch {
	case o.wiringDisabled:
		log.Info("agent wiring disabled by flag")
	case clients == nil:
		// Already warned above.
	default:
		setting, err := wiring.ParseAPIVersionSetting(o.kagentAPIVersion)
		if err != nil {
			return fmt.Errorf("--kagent-api-version: %w", err)
		}
		discover := func() (string, error) { return wiring.DiscoverAPIVersion(clients.Discovery, setting.Version) }
		apiVersion := setting.Pinned
		if apiVersion == "" {
			apiVersion, err = discover()
			if err != nil {
				log.Warn("kagent API discovery failed, using the fallback", "fallback", setting.Fallback(), "error", err)
				apiVersion = setting.Fallback()
			}
		}
		k := wiring.NewKagent(clients.Dynamic, openapi.ToClientWithContext(clients.Discovery.OpenAPIV3()), o.kagentNamespace, apiVersion, o.modelConfigPrefix, o.instance).
			WithClientFor(func(ctx context.Context) (dynamic.Interface, error) {
				caller, err := clients.For(ctx)
				if err != nil {
					return nil, err
				}
				return caller.Dynamic, nil
			})
		if setting.Pinned == "" {
			// A group or version cut-over under the running process is
			// followed within a minute, and at once by a call that misses the
			// version in use.
			k.WithDiscovery(discover, log)
		}
		wirer = k
		wiringInfo = &service.WiringInfo{Namespace: k.Namespace(), APIVersion: k.APIVersion(), Instance: k.Instance()}
		modelConfigs, err = modelconfig.New(modelconfig.Config{
			CredentialAPI:         credentialAPI,
			Own:                   clients.Clients,
			Callers:               clients.For,
			InstallationNamespace: k.Namespace(),
			APIVersion:            k.APIVersion,
			ChatGPTLogin:          k.ServesChatGPTLogin,
		})
		if err != nil {
			return err
		}
		log.Info("agent wiring enabled", "namespace", k.Namespace(), "apiVersion", k.APIVersion(), "instance", k.Instance(), "autoWire", o.autoWire)
	}

	jobOptions := []jobs.Option{jobs.WithRetention(o.jobRetention), jobs.WithLifetime(ctx), jobs.WithAnonymousAccess(!o.oauthEnabled)}
	if o.sharedJobs {
		store, closeStore, err := newJobStore(ctx, oauthSettings.Valkey)
		if err != nil {
			return err
		}
		defer closeStore()
		jobOptions = append(jobOptions, jobs.WithValkey(store))
	}
	jm := jobs.NewManager(jobOptions...)
	defer func() {
		stop()
		if err := jm.Shutdown(budget.WorkContext()); err != nil {
			log.Warn("job shutdown deadline reached", "error", err)
		}
	}()
	// Backend documents are watched in --namespace, given a cluster.
	documentNamespace := o.namespace
	if clients == nil {
		documentNamespace = ""
	}
	svc := service.New(backends, jm, wirer, wiringInfo, service.Config{AutoWire: o.autoWire, DefaultKeepAlive: o.defaultKeepAlive, ReconcileInterval: o.reconcileInterval, CallerOnly: o.downstreamOAuth, Instance: o.instance, Version: build.Version, DocumentNamespace: documentNamespace}, log)
	if clients != nil {
		// The serving presets published on this cluster answer check_model_fit
		// while no backend is registered (giantswarm/model-manager#274).
		catalog, err := kserve.NewCatalog(opts.KServe)
		if err != nil {
			return err
		}
		svc.WithCatalog(catalog)
	}

	var githubUser gitops.GitHubUser
	if o.githubExchangeEndpoint != "" && clients != nil && wirer != nil {
		githubUser, err = server.NewGitHubExchange(o.gitHubExchangeConfig(), log)
		if err != nil {
			return err
		}
	}
	var mcpOpts []api.Option
	elicitor, err := o.urlElicitor(log)
	if err != nil {
		return err
	}
	if elicitor != nil {
		mcpOpts = append(mcpOpts, api.WithURLElicitor(elicitor))
	} else if credentialAPI != nil {
		return errors.New("credential-api requires OAUTH_ENCRYPTION_KEY or OAUTH_ENCRYPTION_KEY_FILE to ask for a model key")
	}
	var githubGrants *server.GitHubGrants
	grantApp := o.githubExchangeAudience
	if o.githubOAuthClientID != "" || o.githubOAuthClientIDFile != "" || o.githubOAuthClientSecretFile != "" {
		clientID := strings.TrimSpace(o.githubOAuthClientID)
		if !o.downstreamOAuth || (clientID == "" && o.githubOAuthClientIDFile == "") || o.githubOAuthClientSecretFile == "" {
			return errors.New("GitHub App authorization requires downstream OAuth, a GitHub App client ID and a client secret file")
		}
		if clientID != "" && o.githubOAuthClientIDFile != "" {
			return errors.New("set only one of --github-oauth-client-id and --github-oauth-client-id-file")
		}
		if !o.mcpEnabled || clients == nil || wirer == nil {
			return errors.New("GitHub App authorization requires MCP, Kubernetes access, and agent wiring")
		}
		if err := server.ValidateGitHubAPIURL(o.githubAPIURL); err != nil {
			return err
		}
		if clientID == "" {
			content, err := os.ReadFile(o.githubOAuthClientIDFile)
			clientID = strings.TrimSpace(string(content))
			if err != nil || clientID == "" {
				return errors.New("GitHub App client ID file is unreadable or empty")
			}
		}
		if elicitor == nil {
			return errors.New("GitHub App authorization requires OAUTH_ENCRYPTION_KEY or OAUTH_ENCRYPTION_KEY_FILE")
		}
		githubGrants = &server.GitHubGrants{ClientID: clientID, ClientSecretFile: o.githubOAuthClientSecretFile, APIURL: o.githubAPIURL, Fallback: githubUser}
		githubUser, grantApp = githubGrants.User, ""
	}
	if githubUser != nil && clients != nil && wirer != nil {
		committer := gitops.NewCommitter(func(token string) (gitops.Remote, error) {
			return gitops.NewGitHub(token, o.githubAPIURL)
		}, func(ctx context.Context) (dynamic.Interface, error) {
			caller, err := clients.For(ctx)
			if err != nil {
				return nil, err
			}
			return caller.Dynamic, nil
		}, func(ctx context.Context) (discovery.DiscoveryInterface, error) {
			caller, err := clients.For(ctx)
			if err != nil {
				return nil, err
			}
			return caller.Discovery, nil
		}).WithGitHubUser(grantApp, githubUser).WithOrganizationsFluxNamespace(clients.Dynamic, o.orgsFluxNamespace)
		svc.WithCommitter(committer)
		if modelConfigs != nil {
			modelConfigs.WithCommitter(committer)
		}
	}

	var reg *registry.Registry
	toolTimeout := o.toolTimeout
	if toolTimeout == 0 {
		toolTimeout = -1
	}
	mcpOpts = append(mcpOpts, api.WithToolPolicy(toolpolicy.Options{Timeout: toolTimeout, MaxResultBytes: o.maxResponseBytes, Logger: log, User: handler.UserLogValuer}))
	if modelConfigs != nil {
		mcpOpts = append(mcpOpts, api.WithModelConfigs(modelConfigs))
	}
	switch {
	case clients == nil:
		// Already warned above.
	case o.namespace == "":
		log.Warn("runtime backend registration off: --namespace (POD_NAMESPACE) is empty")
	default:
		reg = registry.New(clients.Clientset, o.namespace, backendBuilder(opts, o.downstreamOAuth, log), svc, log)
		store := registry.NewStore(func(ctx context.Context) (kubernetes.Interface, error) {
			caller, err := clients.For(ctx)
			if err != nil {
				return nil, err
			}
			return caller.Clientset, nil
		}, o.namespace)
		mcpOpts = append(mcpOpts, api.WithBackendStore(store))
	}
	if len(backends) == 0 {
		log.Info("no static backend: waiting for backend documents", "namespace", o.namespace, "registration", reg != nil)
	}

	cfg := server.Config{Addr: o.listen, MCPEnabled: o.mcpEnabled, MCPPath: o.mcpPath, Origins: httpx.OriginPolicyFromEnv(), ShutdownContext: budget.WorkContext, GitHubGrants: githubGrants}
	if o.oauthEnabled {
		cfg.OAuth = &server.OAuthConfig{Settings: oauthSettings, DownstreamOAuth: o.downstreamOAuth}
	}
	srv, err := server.New(cfg, svc, api.NewREST(svc, build, log, mcpOpts...), api.NewMCPServer(svc, build, mcpOpts...), log)
	if err != nil {
		return err
	}
	log.Info("model-manager starting", "version", build.Version, "commit", build.Commit, "listen", o.listen, "rest", api.Prefix, "mcp", o.mcpPath, "mcpEnabled", o.mcpEnabled, "oauth", o.oauthEnabled, "downstreamOAuth", o.downstreamOAuth, "commit", githubUser != nil && clients != nil && wirer != nil, "organizationsFluxNamespace", o.orgsFluxNamespace)

	serviceDone := make(chan struct{})
	backgroundDone := []<-chan struct{}{serviceDone}
	backgroundErrors := make(chan error, 1)
	go func() { defer close(serviceDone); svc.Run(ctx) }()
	if reg != nil {
		registryDone := make(chan struct{})
		backgroundDone = append(backgroundDone, registryDone)
		go func() {
			defer close(registryDone)
			if err := reg.Run(ctx); err != nil && ctx.Err() == nil {
				log.Error("backend document watch stopped", "error", err)
				backgroundErrors <- err
				stop()
			}
		}()
	}
	defer func() {
		stop()
		cleanupContext := budget.WorkContext()
		for _, done := range backgroundDone {
			select {
			case <-done:
			case <-cleanupContext.Done():
				log.Warn("background shutdown deadline reached")
				return
			}
		}
	}()
	serveError := srv.Run(ctx)
	select {
	case err := <-backgroundErrors:
		return errors.Join(serveError, err)
	default:
		return serveError
	}
}

// backendNames is the ordered list of drivers to run: --backends when set,
// else --backend alone. Names must be distinct; an explicit --backend next to
// --backends must be one of them.
func backendNames(single string, singleSet bool, list string) ([]backend.Name, error) {
	raw := splitList(list)
	if len(raw) == 0 {
		if strings.TrimSpace(single) == "" {
			return nil, nil
		}
		raw = []string{strings.TrimSpace(single)}
	} else if singleSet && !slices.Contains(raw, strings.TrimSpace(single)) {
		return nil, fmt.Errorf("--backend=%s is not in --backends=%s: name it in the list or drop the flag", single, list)
	}
	names := make([]backend.Name, 0, len(raw))
	for _, r := range raw {
		n := backend.Name(r)
		if slices.Contains(names, n) {
			return nil, fmt.Errorf("--backends lists %s twice: one process runs each driver at most once", n)
		}
		names = append(names, n)
	}
	return names, nil
}

func (k kserveFlags) options() backend.KServeOptions {
	return backend.KServeOptions{
		DiscoveryNamespace:  k.discoveryNamespace,
		DiscoveryConfigMap:  k.discoveryConfigMap,
		Namespace:           k.namespace,
		GPUResourceName:     k.gpuResourceName,
		CacheClaim:          k.cacheClaim,
		CacheMountPath:      k.cacheMountPath,
		CacheNodes:          splitList(k.cacheNodes),
		CacheIndexConfigMap: k.cacheIndexConfigMap,
		PresetNamespace:     k.presetNamespace,
		PresetSelector:      k.presetSelector,
		HFEndpoint:          k.hfEndpoint,
		HFTokenSecret:       k.hfTokenSecret,
		HFTokenSecretKey:    k.hfTokenSecretKey,
		HFTimeout:           k.hfTimeout,

		ModelRegistryConfigFile: k.registryConfig,
		ModelRegistryCAFile:     k.registryCAFile,
		ModelRegistryCAHosts:    splitList(k.registryCAHosts),

		DownloadImage:          k.downloadImage,
		DownloadIgnorePatterns: splitList(k.downloadIgnore),
		DownloadStallTimeout:   k.downloadStall,
		DownloadStorageRequest: k.downloadEphRequest,
		DownloadStorageLimit:   k.downloadEphLimit,
		InitImage:              k.initImage,
		JobTTL:                 k.jobTTL,
		InventoryTTL:           k.inventoryTTL,
		InventoryTimeout:       k.inventoryTimeout,
		InventoryMode:          k.inventoryMode,
		InventoryAgentSelector: k.inventorySelector,
		InventoryAgentPort:     k.inventoryAgentPort,
		BudgetSource:           k.budgetSource,
		DefaultOverheadGiB:     k.defaultOverheadGiB,
		UnifiedHostHeadroomGiB: k.unifiedHeadroomGiB,
		ReadyTimeout:           k.readyTimeout,
		ScaleUpTimeout:         k.scaleUpTimeout,
		PollInterval:           k.pollInterval,
	}
}

func splitList(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// hostname is the host's name, the default --instance; empty when the OS
// does not tell.
func hostname() string {
	h, _ := os.Hostname()
	return h
}

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// envSet is like envOr but takes a variable that is set to the empty string
// at its word, for a setting whose empty value means none.
func envSet(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

func envDuration(key string, def time.Duration) time.Duration {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}

func envInt(key string, def int) int {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envFloat(key string, def float64) float64 {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
}

// backendBuilder constructs the backend a registered document describes:
// the document's driver block over the static flags' defaults, and for a
// kserve document with a remote target, clients toward that apiserver that
// present the caller's token; the Flux objects that apply to the target are
// still read on model-manager's own cluster (base's FluxDynamic). A remote
// target needs callerOnly
// (--downstream-oauth): model-manager holds no credential for it, so without
// the caller's token every call there would be anonymous. A refusal is the
// document's build error: a new document is reported and not loaded, a
// registered one edited into it is dropped and reported in one step.
func backendBuilder(base backend.Options, callerOnly bool, log *slog.Logger) registry.Builder {
	return func(doc *backend.Document, instance string) (backend.Backend, error) {
		opts := doc.Options(base)
		opts.Instance = instance
		if doc.Spec.Kind == backend.NameKServe {
			if t := doc.Spec.KServe.Target; !t.Local() {
				if !callerOnly {
					return nil, fmt.Errorf("kserve target %s: --downstream-oauth is off, and a remote target is reached only with the caller's token (model-manager holds no credential for it): every call there would be anonymous", t.Cluster)
				}
				tc, err := kube.NewForTarget(t.APIServer, []byte(t.CABundle))
				if err != nil {
					return nil, err
				}
				opts.KServe.Dynamic, opts.KServe.Clientset = tc.Dynamic, tc.Clientset
				opts.KServe.ClientsFor = func(ctx context.Context) (kubernetes.Interface, dynamic.Interface, error) {
					caller, err := tc.For(ctx)
					if err != nil {
						return nil, nil, err
					}
					return caller.Clientset, caller.Dynamic, nil
				}
			} else if opts.KServe.Clientset == nil {
				return nil, fmt.Errorf("the kserve backend needs Kubernetes access")
			}
		}
		return backend.New(doc.Spec.Kind, opts)
	}
}

func (o *serveOptions) gitHubExchangeConfig() server.GitHubExchangeConfig {
	return server.GitHubExchangeConfig{TokenEndpoint: o.githubExchangeEndpoint, ClientID: o.githubExchangeClient, ClientIDFile: o.githubExchangeClientFile, ClientSecretFile: o.githubExchangeSecretFile, Audience: o.githubExchangeAudience, CAFile: o.githubExchangeCAFile, APIURL: o.githubAPIURL}
}

// validateGitHubExchange checks the token exchange options: the subject
// token is the caller's ID token, so they need Dex and downstream OAuth.
func validateGitHubExchange(o *serveOptions, dex bool) error {
	if o.githubExchangeEndpoint == "" {
		if o.githubExchangeClient != "" || o.githubExchangeClientFile != "" || o.githubExchangeSecretFile != "" || o.githubExchangeAudience != "" || o.githubExchangeCAFile != "" {
			return errors.New("GitHub token exchange options require --github-token-exchange-endpoint")
		}
		return nil
	}
	if !o.oauthEnabled || !o.downstreamOAuth || !dex {
		return errors.New("GitHub token exchange requires Dex OAuth and downstream OAuth")
	}
	return o.gitHubExchangeConfig().Validate()
}

// urlElicitor asks a tool's caller to open model-manager's pages (the GitHub
// App's consent, credential-api's model key form) with requestState sealed by
// a key mcp-oauth derives from OAUTH_ENCRYPTION_KEY (or _FILE); nil without
// OAuth, which leaves no caller to seal the state for, or without the key.
func (o *serveOptions) urlElicitor(log *slog.Logger) (*urlelicitationmcpgo.Elicitor[*providers.UserInfo], error) {
	if !o.oauthEnabled {
		return nil, nil
	}
	sealer, err := oauthconfig.NewRequestStateSealerFromEnv()
	if err != nil {
		return nil, fmt.Errorf("request state key: %w", err)
	}
	if sealer == nil {
		return nil, nil
	}
	return urlelicitationmcpgo.New[*providers.UserInfo](sealer, urlelicitationmcpgo.WithLogger(log))
}

// staticBackendInstance identifies the configuration of the backends the flags
// define: equal on every replica of one configuration, so a job started on one
// is the same backend instance's job on the others, and changed by any flag
// change, so a job never outlives the configuration it ran under.
func staticBackendInstance(flags *pflag.FlagSet) string {
	hash := sha256.New()
	flags.VisitAll(func(f *pflag.Flag) {
		_, _ = fmt.Fprintf(hash, "%s=%s\n", f.Name, f.Value.String())
	})
	return "static:" + hex.EncodeToString(hash.Sum(nil))
}

// newCredentialAPIClient calls credential-api with a client span, the HTTP
// client metrics and the caller's trace context.
func newCredentialAPIClient(url, tokenFile string) (*credentialclient.Client, error) {
	return credentialclient.New(url, credentialclient.TokenFile(tokenFile), &http.Client{
		Timeout: 30 * time.Second, Transport: otelhttp.NewTransport(nil),
	})
}

// newJobStore uses the OAuth storage connection settings and key prefix.
func newJobStore(ctx context.Context, settings *oauthvalkey.Config) (*jobs.ValkeyStore, func(), error) {
	timeout := cmp.Or(settings.OperationTimeout, oauthstorage.DefaultOperationTimeout)
	startupTimeout := cmp.Or(settings.StartupTimeout, oauthvalkey.DefaultStartupTimeout)
	if startupTimeout < 0 {
		return nil, nil, fmt.Errorf("job store startup timeout must be non-negative")
	}
	startupCtx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	options := valkey.ClientOption{
		InitAddress: []string{settings.Address}, Username: settings.Username, Password: settings.Password,
		SelectDB: settings.DB, TLSConfig: settings.TLS, DisableCache: true,
		Dialer:           net.Dialer{Timeout: timeout, KeepAlive: valkey.DefaultTCPKeepAlive},
		ConnWriteTimeout: timeout,
	}
	for backoff := 100 * time.Millisecond; ; backoff = min(backoff*2, 2*time.Second) {
		if err := startupCtx.Err(); err != nil {
			return nil, nil, fmt.Errorf("connecting the job store: %w", err)
		}
		client, err := valkeyotel.NewClient(options, valkeyotel.WithOperationMetricAttr())
		if err == nil {
			pingCtx, cancelPing := context.WithTimeout(startupCtx, timeout)
			err = client.Do(pingCtx, client.B().Ping().Build()).Error()
			cancelPing()
			if err == nil {
				return jobs.NewValkeyStore(client, settings.KeyPrefix), client.Close, nil
			}
			client.Close()
		}
		if !retryJobStoreStartup(err) {
			return nil, nil, fmt.Errorf("connecting the job store: %w", err)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-startupCtx.Done():
			timer.Stop()
			return nil, nil, fmt.Errorf("connecting the job store: %w", errors.Join(startupCtx.Err(), err))
		}
	}
}

func retryJobStoreStartup(err error) bool {
	if reply, ok := errors.AsType[*valkey.ValkeyError](err); ok {
		return reply.IsLoading() || reply.IsTryAgain() || reply.IsClusterDown()
	}
	if _, ok := errors.AsType[*net.AddrError](err); ok {
		return false
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return false
	}
	_, networkError := errors.AsType[net.Error](err)
	return networkError || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}
