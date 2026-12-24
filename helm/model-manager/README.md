# model-manager

CIMD is enabled by default. DCR is deprecated by MCP 2026-07-28 and remains a
compatibility fallback; see the [OAuth registration guide](../../docs/oauth-client-registration.md).

Shared chart values follow [helm-mcp-lib v0.5.0](https://github.com/giantswarm/helm-mcp-lib/tree/v0.5.0/docs).
See the [2.0 upgrade notes](../../UPGRADE.md) for removed values and replacements.

Model management service for the Agent Platform — backend-abstracted (ollama, kserve, lemonade) inventory, pull with progress, load/unload, delete and kagent ModelConfig wiring, exposed as REST and MCP

The chart deploys one Deployment that serves the REST/JSON API under `/api/v1`
(contract: `/api/v1/openapi.yaml`) and the MCP streamable-HTTP endpoint under
`/mcp`. Pick the serving backend with `backend`, or several at once with
`backends` (one process in front of every server the host runs, e.g.
`[ollama, lemonade]`); the API reports each backend and its capability flags
at `GET /api/v1/backends` so clients render only what the installation
supports. `GET /api/v1/backend` describes the first (default) backend and
names the others.

- `ollama` — proxies a host Ollama (`ollama.endpoint`, reached from pods; on
  kind the docker network gateway). Agent wiring uses kagent's native keyless
  `Ollama` provider with `ollama.agentHost` (defaults to the endpoint).
- `lemonade` — proxies a host Lemonade Server (`lemonade.endpoint`; FastFlowLM
  on AMD Ryzen AI NPUs, llama.cpp on GPU and CPU). Agent wiring uses kagent's
  `OpenAI` provider against `lemonade.agentHost` plus `/api/v1`.
- `lmstudio` — proxies a host LM Studio (`lmstudio.endpoint`, 0.4.0 or newer;
  llama.cpp on GPU and CPU, MLX on Apple silicon). Agent wiring uses kagent's
  `OpenAI` provider against `lmstudio.agentHost` plus `/v1`. It serves no
  delete: that call answers `501 unsupported`, and a model is removed with
  `lms rm` on the host.
- `kserve` — LLMInferenceServices composed from the platform's serving presets,
  the per-node Hugging Face cache (scanned by short-lived pods), pre-warm
  download Jobs with progress, Hugging Face Hub search and node fit checks.
  Agent wiring uses kagent's `OpenAI` provider against the predictor URL with
  a placeholder API-key Secret, created when the LLMInferenceService is ready.

A component of the [`giantswarm/agent-platform`](https://github.com/giantswarm/agent-platform)
meta chart (`components.model-manager.enabled`), which sets `backend`, the
backend endpoints (`ollama.*`, `lemonade.*`, `lmstudio.*`), `kagent.namespace`,
`oauth.*` and `muster.mcpServer.*`.

### Several backends at once

`backends: [ollama, lemonade]` runs both drivers in one process: the Deployment
passes `--backends` and the flags of every listed driver (each reads its own
block — `ollama.*`, `lemonade.*`, `lmstudio.*`, `kserve.*`), the ServiceAccount token, the
kserve Roles, the cache-agent DaemonSet and the Hugging Face token Secret
render when kserve is listed. The order is the operator's: the first backend
is the **default backend** — the one `GET /api/v1/backend` describes and the
one `POST /api/v1/models/pull` uses when the request names none (a pull names a
model that does not exist yet, so nothing else can pick). Every model, loaded
entry, job, node and ModelConfig reference carries `backend`; reads take
`?backend=`, mutations a `backend` field, and an unqualified reference that
exists on two backends answers `409 conflict`. `backend: ollama` alone renders
exactly what it always did.

### kserve backend

`backend: kserve` needs the KServe CRDs and the platform's model-serving layer
(`components.modelServing` of the `agent-platform` meta chart, rendered by its
connectivity chart): the discovery
ConfigMap `agent-platform-model-serving` (`kserve.discovery.*`), the
`ServingPreset` ConfigMaps and the cache `PersistentVolumeClaim` in the serving
namespace. `kserve.namespace` must equal the platform's serving namespace: the
Role for LLMInferenceServices, Jobs, pods and the claim is created there. Every
other `kserve.*` value is an override of what the discovery ConfigMap says and
can stay empty.

- Downloads run as Jobs in the serving namespace with the KServe
  storage-initializer image (`kserve.download.image`), into
  `<claim>/<preset name>` — the directory the preset's LLMInferenceService mounts
  — after a fit check against the node's memory budget (`kserve.budget.*`;
  the node annotation `model-manager.giantswarm.io/memory-budget-gib: "96"`
  overrides one node's budget, e.g. a unified-memory node without GPU memory
  labels). Gated repositories need `kserve.hf.tokenSecret` (a Secret in the
  serving namespace).
- The cache inventory (`kserve.inventory.*`) reads each cache node either with
  a short-lived scan pod (`mode: pod`, the default; results are reused for
  `kserve.inventory.ttl`) or, with `mode: daemonset`, through a DaemonSet in
  the serving namespace that runs `model-manager cache-agent` — the same
  image, mounting the claim read-only and serving its contents over HTTP — so
  no pods are created per read. Daemonset mode needs `kserve.cache.claimName`
  and usually `kserve.inventory.agent.nodeSelector` (a node-local claim mounts
  on its node only). Add native egress rules for the cache-agent port in
  `ciliumNetworkPolicy.egress` or `networkPolicy.egress`. Deletes keep using a
  one-shot pod.
- The inventory names a cache directory after the repository known to have
  filled it: the marker of a pre-warm download, else the **cache index** — the
  ConfigMap `kserve.cache.indexConfigMap` (default `model-manager-cache-index`)
  in the serving namespace, in which model-manager records, while an
  LLMInferenceService exists, that its name is the directory the
  storage-initializer fills and its `hf://` storageUri the repository — so a
  directory keeps its repository and preset after its LLMInferenceService is
  deleted. Directories whose top level holds no model (no `config.json`, no
  weights file: Hugging Face client internals such as `hf-home`, `xet`) are
  not listed as downloads.
- RBAC: a Role in the serving namespace (LLMInferenceServices, Jobs, pods, the
  claim, `create` on ConfigMaps and `update`/`patch` on the cache index
  ConfigMap), a Role for the ConfigMaps in the discovery/preset namespace when
  it differs, and a ClusterRole for nodes and PersistentVolumes.
- With OAuth enabled, serving and wiring calls use the person's token. The
  ServiceAccount watches backend ConfigMaps in the release namespace only.
  Without OAuth, local development uses the ServiceAccount for these operations.

**Homepage:** <https://github.com/giantswarm/model-manager>

## Maintainers

| Name | Email | URL |
| ---- | ------ | --- |
| Giant Swarm | <team-bumblebee@giantswarm.io> |  |

## Source Code

* <https://github.com/giantswarm/model-manager>

## Requirements

| Repository | Name | Version |
|------------|------|---------|
| oci://gsoci.azurecr.io/charts/giantswarm | helm-mcp-lib | 0.14.2 |

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| backend | string | `""` | Serving backend driver: `ollama` (host Ollama — laptop/agentlab dev loop), `kserve` (KServe/llm-d on GPU installs: LLMInferenceServices from serving presets, per-node Hugging Face cache, pre-warm download Jobs, fit checks) or `lemonade` (a Lemonade Server on the host — FastFlowLM on AMD Ryzen AI NPUs, llama.cpp on GPU and CPU; the same proxying shape as ollama) or `lmstudio` (an LM Studio on the host — llama.cpp on GPU and CPU, MLX on Apple silicon; proxied like ollama, but it serves no delete). The API reports the backend and its capability flags at /api/v1/backend. The one-backend form of `backends`. Empty (the default), like an empty `backends`, starts with no static backend: backends are then registered at runtime with the `add_backend` tool as backend documents — ConfigMaps in the release namespace labelled `agent-platform.giantswarm.io/model-backend=true` — and listed with `source: person` or `cluster-manager` (see docs/backends.md); a static value here is listed as `source: static` and cannot be registered again at runtime. |
| backends | list | `[]` | Serving backends to run at once, in the operator's order — one process in front of several servers, for example `[ollama, lemonade]` on a host running both. Each driver at most once; every listed driver reads its own block (`ollama.*`, `lemonade.*`, `lmstudio.*`, `kserve.*`). The first is the default backend: the one `GET /api/v1/backend` describes and an unqualified pull goes to; every model, job and node the API returns names its backend, every request may name one (`GET /api/v1/backends` lists them). Empty runs `backend` alone — and with `backend` empty too, no static backend at all. |
| ollama.endpoint | string | `"http://host.docker.internal:11434"` | Ollama API base URL as reached from pods. On kind this is the docker network gateway (for example http://172.21.0.1:11434 — agentlab sets it); Docker Desktop resolves host.docker.internal. |
| ollama.agentHost | string | `""` | Ollama host written into kagent ModelConfigs, as reached by agent pods; reported as `agentEndpoint` by `GET /api/v1/backend`. Empty means the same as `ollama.endpoint`. |
| ollama.memoryBudgetGiB | int | `0` | Memory budget of the proxied host in GiB (a number; decimals allowed, also as a string so `--set` can carry them), reported as `budgetBytes` on `GET /api/v1/nodes` with `budgetSource: override` instead of `MemTotal` of the pod's `/proc/meminfo` (`host-meminfo`). Set it where the pod's view is not the host's: Docker Desktop or another VM-backed runtime (the pod sees the VM's memory), an Ollama on another machine. 0 is off; a value that is not a positive number of GiB is ignored and named in the node's `message`. The ollama counterpart of the kserve node annotation `model-manager.giantswarm.io/memory-budget-gib`. |
| ollama.contextLength | int | `32768` | Context window in tokens that agents run Ollama models at: written into every Ollama ModelConfig model-manager creates or re-wires as `spec.ollama.options.num_ctx`, used by loads, and capped at each model's own context length; reported as `modelConfig.contextLength`. Without it Ollama picks its default from the host's VRAM (4096 tokens below 24 GiB, which is every CPU-only host, 32768 up to 48 GiB, 262144 above) and a longer prompt silently loses its front: the agent's system prompt and tool schemas. Ollama reserves the KV cache for the whole window in the host's memory when it loads a model, for example about 2.5 GiB at 32768 for a 3B model that keeps 80 KiB per token; lower it on a host short of memory. 0 writes none and leaves the window to the server (`OLLAMA_CONTEXT_LENGTH` on the host). |
| ollama.think | bool | `false` | Think field that agents send to Ollama models with the thinking capability (Qwen3.5, Qwen3, DeepSeek-R1, Granite 4.2, ...): written into their ModelConfigs as `spec.ollama.think` whenever model-manager creates or re-wires them, and reported as `modelConfig.think`. `false` has them answer directly. `true` has them reason before every answer. `""` writes none and leaves Ollama's default, under which such a model thinks. Thinking costs 1.5–2k tokens per model call, minutes on a CPU, and a small model such as `qwen3.5:2b` can put its whole answer into the thinking, which the agent runtime does not read, so the agent replies with nothing. Models without the capability get none, since Ollama refuses `true` for them. Needs kagent 1.0.3 or newer; on an older kagent, whose ModelConfig has no `think`, none is written. |
| lemonade.endpoint | string | `"http://host.docker.internal:13305"` | Lemonade Server base URL as reached from pods (its API is under `/api/v1`; Lemonade listens on 13305 by default). Bind Lemonade to every interface (`lemonade config set host=0.0.0.0`, or `host` in its config.json) so the kind docker network gateway reaches it, for example http://172.21.0.1:13305; Docker Desktop resolves host.docker.internal. |
| lemonade.agentHost | string | `""` | Lemonade Server base URL as reached by agent pods, written into kagent ModelConfigs as the OpenAI-compatible `openAI.baseUrl` with `/api/v1` appended; reported as `agentEndpoint` by `GET /api/v1/backend`. Empty means the same as `lemonade.endpoint`. |
| lmstudio.endpoint | string | `"http://host.docker.internal:1234"` | LM Studio base URL as reached from pods (its API is under `/api/v1`; LM Studio listens on 1234 by default). Serve it on the local network rather than loopback — `LMS_SERVER_HOST=0.0.0.0`, or the app's "Serve on Local Network" toggle — so the kind docker network gateway reaches it, for example http://172.21.0.1:1234; Docker Desktop resolves host.docker.internal. LM Studio 0.4.0 or newer is required — the `/api/v1` API is what this driver speaks. |
| lmstudio.agentHost | string | `""` | LM Studio base URL as reached by agent pods, written into kagent ModelConfigs as the OpenAI-compatible `openAI.baseUrl` with `/v1` appended; reported as `agentEndpoint` by `GET /api/v1/backend`. Empty means the same as `lmstudio.endpoint`. |
| kagent.namespace | string | `"kagent"` | Namespace where kagent ModelConfigs are created (RBAC is scoped here). |
| kagent.apiVersion | string | `"auto"` | ModelConfig API version. `auto` discovers group and version; a bare version such as `v1alpha3` discovers the group serving it; a group/version such as `api.kagent.dev/v1alpha3` pins both. Discovery prefers `api.kagent.dev` (kagent 1.3 and later) over `kagent.dev` and re-runs every minute and when a call fails NotFound, so a running process follows a kagent upgrade. |
| kagent.modelConfigPrefix | string | `""` | Prefix for generated ModelConfig names (empty: the sanitized model name, e.g. smollm2:135m -> smollm2-135m). |
| kagent.autoWire | bool | `true` | Create a ModelConfig automatically when a pull completes or a model is loaded. |
| kagent.disableWiring | bool | `false` | Disable all ModelConfig management; the `wire` capability reports false. Backend registration keeps Kubernetes access regardless of wiring. With OAuth enabled, serving and wiring use the caller's permissions; the ServiceAccount only reads backend configuration. |
| jobs.shared | bool | `false` | Keep hosting jobs in the Valkey of `oauth.storage` (type valkey, with its own username and keyPrefix), so every replica reports and cancels them. Off: each replica knows only the jobs it started. |
| organizations.fluxNamespace | string | `""` | The namespace whose Flux Kustomizations commit mode follows into a namespace without Flux labels, by `spec.targetNamespace`: agent-platform-operator's Kustomizations of the organization namespaces (the agent-platform chart's `agentPlatformOrganizations.fluxNamespace`). A new object there goes to the directory of the one Kustomization here that applies into its namespace. An organization's members may not read those Kustomizations, so the ServiceAccount reads them: the chart grants `get` and `list` on Kustomizations and `get` on GitRepositories in this namespace only. Name one that only the platform writes. Empty: such a namespace has no commit target. |
| oauth | object | `{"enabled":false}` | OAuth is off only for local development. With OAuth enabled, Kubernetes requests use the caller's credentials; the ServiceAccount watches backend configuration. |
| credentials.apiURL | string | `""` |  |
| credentials.audience | string | `"credential-api"` |  |
| githubOAuth.provider | string | `""` |  |
| githubOAuth.clientID | string | `""` |  |
| githubOAuth.clientSecretRef.name | string | `""` |  |
| githubOAuth.clientSecretRef.key | string | `"clientSecret"` |  |
| github.oauth.client.id | string | `""` |  |
| github.oauth.client.secretKeyRef.name | string | `""` |  |
| github.oauth.client.secretKeyRef.key | string | `"clientSecret"` |  |
| github.oauth.tokenExchange.tokenEndpoint | string | `""` |  |
| github.oauth.tokenExchange.audience | string | `""` | RFC 8693 audience: muster's name for the provider App whose grant the broker releases (its `aggregator.providerApps` key), installed with contents and pull-request write on every repository a commit targets. Also the App named in `grant_required` and the MCPServer's `auth.providerApps`, so muster answers with that App's sign-in link. Required with `tokenEndpoint`. |
| github.oauth.tokenExchange.clientID | string | `""` | Confidential broker client ID, allowed to retrieve only that App grant. Empty: read from the Secret's `client-id` key. |
| github.oauth.tokenExchange.clientSecret | string | `""` | Confidential broker client secret, rendered into the `<fullname>-github-token-exchange` Secret when `existingSecret` is empty. Prefer `existingSecret`. |
| github.oauth.tokenExchange.existingSecret | string | `""` | Existing Secret in the release namespace with `client-secret` (and `client-id` when `clientID` is empty); mounted whole. |
| github.oauth.tokenExchange.caSecretName | string | `""` | Optional existing Secret with `ca.crt` for the broker's private CA. |
| github.enabled | bool | `false` | Enable commit mode with the legacy `oauthClient` or `tokenExchange` settings. Direct authorization via `githubOAuth` enables commit mode independently. |
| github.apiURL | string | `"https://api.github.com"` | GitHub's REST API, for `GET /user` and the pull request. |
| github.oauthClient.existingSecret | string | `""` | Secret with client-id and client-secret for model-manager's GitHub App. Register the OAuth issuer plus /connect/github/callback on that App. |
| github.tokenExchange.tokenEndpoint | string | `""` | RFC 8693 token endpoint (muster's broker) that releases the person's GitHub App user access token for a commit: only commit mode asks for GitHub, and a commit without the grant answers `grant_required` naming `audience`. Needs `github.enabled`, `oauth.enabled` with Dex, `muster.mcpServer.auth.forwardToken`. With `auth.providerApps`, muster also attaches the person's App token to every call until giantswarm/giantswarm#39227. Used during the grant overlap. |
| github.tokenExchange.audience | string | `""` | RFC 8693 audience: muster's name for the provider App whose grant the broker releases (its `aggregator.providerApps` key), installed with contents and pull-request write on every repository a commit targets. Also the App named in `grant_required` and the MCPServer's `auth.providerApps`, so muster answers with that App's sign-in link. Required with `tokenEndpoint`. |
| github.tokenExchange.clientID | string | `""` | Confidential broker client ID, allowed to retrieve only that App grant. Empty: read from the Secret's `client-id` key. |
| github.tokenExchange.clientSecret | string | `""` | Confidential broker client secret, rendered into the `<fullname>-github-token-exchange` Secret when `existingSecret` is empty. Prefer `existingSecret`. |
| github.tokenExchange.existingSecret | string | `""` | Existing Secret in the release namespace with `client-secret` (and `client-id` when `clientID` is empty); mounted whole. |
| github.tokenExchange.caSecretName | string | `""` | Optional existing Secret with `ca.crt` for the broker's private CA. |
| muster.mcpServer.name | string | `"model-manager"` | MCPServer CR name (drives the tool prefix). |
| muster.mcpServer.displayName | string | `"Model Manager"` | Human-friendly name the Dev Portal shows for this server, rendered as the `ui.giantswarm.io/display-name` annotation. Empty renders none. |
| muster.mcpServer.description | string | `"Model management (inventory, pull, load/unload, delete, kagent wiring) for the Agent Platform"` | Human-readable description shown by muster. |
| muster.mcpServer.labels | object | `{"agent-platform.giantswarm.io/tool-group":"agent-platform"}` | Labels on the MCPServer CR, beside the chart's labels and `muster.giantswarm.io/type`: the Agent Platform tier, the platform's own management surface that the portal, the toolset presets and the docs group this server under. |
| muster.mcpServer.approval | object | `{"rule":"Allow","tools":{"add_backend":"Ask","add_serving_backend":"Ask","cancel_job":"Allow","check_fit":"Allow","check_model_fit":"Allow","create_model":"Ask","delete_downloaded_model":"Allow","delete_model":"Ask","download_model":"Allow","get_backend":"Allow","get_downloaded_model":"Allow","get_info":"Allow","get_job":"Allow","get_model":"Allow","get_serving_backend":"Allow","list_backends":"Allow","list_downloaded_models":"Allow","list_jobs":"Allow","list_loaded_models":"Allow","list_models":"Allow","list_nodes":"Allow","list_presets":"Allow","list_served_models":"Allow","list_serving_backends":"Allow","list_serving_nodes":"Allow","list_serving_presets":"Allow","load_model":"Allow","pull_model":"Allow","remove_backend":"Allow","remove_serving_backend":"Allow","replace_model_key":"Ask","search_model_catalog":"Allow","search_models":"Allow","serve_model":"Allow","set_default_model":"Ask","stop_download":"Allow","stop_model_download":"Allow","stop_serving_model":"Allow","unload_model":"Allow","unwire_model":"Allow","update_model":"Ask","wire_model":"Allow"}}` | The connector's tool approval (the MCPServer's `spec.approval`). Every tool of this release is listed explicitly so the connector arrives reviewed. `rule` covers tools without their own entry, new ones included. Values: Allow | Ask | Block (Block hides and refuses). Override per tool in installation values; `null` renders none (`{}` does not: Helm merges it into the default) and the connector runs every tool, shown as not reviewed. On a governed platform muster asks an agent caller before every tool not on its safe list, whatever these settings say; on a trusted platform these settings apply. The connector requires approval for backend registration under either tool name, including outside a governed connector. Needs a muster whose MCPServer CRD carries `spec.approval`. Details: https://github.com/giantswarm/agent-platform/blob/main/docs/tool-approval.md |
| muster.mcpServer.auth | object | `{"forwardToken":true}` | How muster authenticates to this server, helm-mcp-lib's `muster.mcpServer.auth` block: it forwards the person's ID token as the bearer. Every key of the lib's schema is accepted (`providerApps`, `requiredAudiences`, `grantScope`, `tokenExchange`, ...). |
| ciliumNetworkPolicy.egress[0].toEntities[0] | string | `"kube-apiserver"` |  |
| serviceAccount.automount | bool | `true` |  |
| rbac.create | bool | `true` | Create the Role/RoleBinding for ModelConfigs and Secrets in `kagent.namespace` (and, when kserve is among the backends, the Role in the serving namespace, the Role for the discovery/preset ConfigMaps and the ClusterRole for nodes and PersistentVolumes) — the ServiceAccount's own permissions. With `oauth.enabled`, only backend document reads are granted. |
| kserve.namespace | string | `"model-serving"` | Serving namespace: LLMInferenceServices, download Jobs, cache-tool pods and the cache claim live here and the kserve RBAC Role is created here. Must match the platform's `components.modelServing.namespace.name`. |
| kserve.discovery.configMap | string | `"agent-platform-model-serving"` | Name of the platform's model-serving discovery ConfigMap (kind `ModelServingConfig`, key `config.yaml`) that carries the runtime, GPU resource name, cache claim and preset selector. Empty `kserve.*` overrides below take their value from it. |
| kserve.discovery.namespace | string | `""` | Namespace of the discovery ConfigMap and, by default, of the preset ConfigMaps. Empty means the release namespace. |
| kserve.gpuResourceName | string | `""` | Accelerator resource name; empty takes the discovery value (default `nvidia.com/gpu`). |
| kserve.cache.claimName | string | `""` | PersistentVolumeClaim of the Hugging Face cache in the serving namespace; empty takes the discovery value (default `hf-cache`). |
| kserve.cache.mountPath | string | `""` | Where predictors mount the cache; empty takes the discovery value (default `/mnt/models`). |
| kserve.cache.nodes | list | `[]` | Nodes that hold the cache. Empty derives them from the node affinity of the PersistentVolume bound to the claim (a static local PV pins the cache to its node). |
| kserve.cache.indexConfigMap | string | `"model-manager-cache-index"` | ConfigMap in the serving namespace that remembers which Hugging Face repository filled which cache directory: recorded while an LLMInferenceService serves from the directory (its name), kept after the LLMInferenceService is gone, so the directory keeps its repository and preset in the inventory. The kserve Role grants `create` on ConfigMaps and `update`/`patch`/`delete` on this name. |
| kserve.presets.namespace | string | `""` | Namespace of the serving-preset ConfigMaps; empty takes the discovery value, else `kserve.discovery.namespace`. |
| kserve.presets.labelSelector | string | `""` | Label selector of the serving-preset ConfigMaps; empty takes the discovery value (default `agent-platform.giantswarm.io/serving-preset=true`). |
| kserve.hf.endpoint | string | `"https://huggingface.co"` | Hugging Face Hub base URL (search, repository metadata, sizes). |
| kserve.hf.timeout | string | `"4s"` | Time budget of the Hugging Face Hub lookups of one fit check (repository metadata, file tree, safetensors index) or search. The hub answers in well under a second when reachable; when it does not answer (egress blocked), `check_fit` falls back to the preset's requirements within this budget, so keep it below the caller's meta-tool deadline (muster: 10s). Download Jobs are not affected. |
| kserve.hf.tokenSecret.name | string | `""` | Secret in the serving namespace holding a Hugging Face token for gated repositories (read by model-manager, mounted into download Jobs). Empty: anonymous hub access, gated models refused. |
| kserve.hf.tokenSecret.key | string | `"token"` | Key of the token in that Secret. |
| kserve.hf.token | string | `""` | Render the token Secret (`kserve.hf.tokenSecret.name`, in the serving namespace) from this value. Prefer a pre-created Secret; this is for installs whose values are already secret-managed. |
| kserve.modelImages.registryConfig.secretName | string | `""` | A `kubernetes.io/dockerconfigjson` Secret in the release namespace: `check_model_fit` reads the model image (`oci://`) of a registry its `.dockerconfigjson` has credentials for with them (`--kserve-model-registry-config`), over HTTPS only, and sends them to that host and port only, never to a redirect or a token realm on another host. The nodes pull the images with their own pull secrets. Read again for every image. Optional: until the Secret exists, and when empty (the default), every registry is read anonymously. |
| kserve.modelImages.registryConfig.caSecretName | string | `""` | A Secret in the release namespace whose `ca.crt` signs the certificate of a private registry of model images: trusted beside the public authorities, for `caHosts` only (`--kserve-model-registry-ca-file`). |
| kserve.modelImages.registryConfig.caHosts | list | `[]` | The registries (`host[:port]`, as in the presets' `storageUri`) `caSecretName` is trusted for. Empty: those `secretName` has credentials for. |
| kserve.download.image | object | `{"name":"giantswarm/storage-initializer","registry":"gsoci.azurecr.io","tag":"v0.20.0"}` | Image of the pre-warm download Job. The KServe storage-initializer downloads exactly what an LLMInferenceService would, so a later start finds the files and skips the download. |
| kserve.download.ignorePatterns | list | `[]` | File patterns downloads skip (fnmatch, passed as STORAGE_IGNORE_PATTERNS). Empty downloads the whole repository like an LLMInferenceService does. |
| kserve.download.jobTTL | string | `"1h"` | ttlSecondsAfterFinished of download Jobs. |
| kserve.download.stallTimeout | string | `"10m"` | A download Job that writes nothing to its target directory for this long fails with a reason the pull job shows (`DOWNLOAD STALLED: no bytes written to <dir> for <N>s`) instead of hanging; partial files stay for a retry. The Job downloads with `HF_HUB_DISABLE_XET=1` and `HF_HUB_ENABLE_HF_TRANSFER=1`: the Xet client connects to CDN addresses a Cilium `toFQDNs` DNS proxy never resolved and hangs on the dropped SYNs, hf_transfer resolves per connection through the system resolver. |
| kserve.download.ephemeralStorage | object | `{"limit":"1Gi","request":"64Mi"}` | ephemeral-storage of the download Job's container: the request, and the limit, which is also the sizeLimit of its `tmp` emptyDir (the hub client's HF_HOME). The weights land on the cache claim, not here. |
| kserve.inventory.mode | string | `"pod"` | How the per-node cache contents are read. `pod`: a short-lived scan pod per cache node whenever the inventory is older than `ttl` (no long-running pods, but pod churn in the serving namespace). `daemonset`: the chart renders a DaemonSet (`kserve.inventory.agent.*`) in the serving namespace running `model-manager cache-agent`, which mounts the cache claim read-only and serves its contents over HTTP; model-manager asks the agent on the node instead of creating pods. Requires `kserve.cache.claimName` (the DaemonSet mounts the claim; the chart cannot read the discovery ConfigMap). Deletes still use a one-shot pod. |
| kserve.inventory.agent.port | int | `8081` | Port the cache agent listens on. |
| kserve.inventory.agent.nodeSelector | object | `{}` | Node selector of the DaemonSet. A node-local cache claim (static local PV, local-path) can only be mounted on its node: select it. |
| kserve.inventory.agent.tolerations | list | `[]` | Tolerations of the agent pods (GPU node taints). |
| kserve.inventory.agent.resources | object | `{"limits":{"cpu":"500m","memory":"256Mi"},"requests":{"cpu":"10m","memory":"32Mi"}}` | Resources of the agent container (a scan walks file metadata only). |
| kserve.inventory.agent.podAnnotations | object | `{}` | Annotations on the agent pods. |
| kserve.inventory.agent.podLabels | object | `{}` | Extra labels on the agent pods. |
| kserve.inventory.image | object | `{"name":"giantswarm/alpine","registry":"gsoci.azurecr.io","tag":"3.22.1"}` | Image that creates cache directories (download Job init container) and scans / cleans the cache (short-lived Jobs); needs sh, find, stat, awk (busybox). |
| kserve.inventory.ttl | string | `"2m"` | How long one cache scan is reused before a node is scanned again. |
| kserve.inventory.timeout | string | `"2m"` | Time budget of one scan (scan Job, or cache-agent request); a caller whose deadline leaves less is answered from the last scan while a new one runs in the background. |
| kserve.budget.source | string | `"auto"` | Node memory budget for fit checks: `auto` (GPU memory from the nvidia.com/gpu.memory x gpu.count labels when present, else allocatable memory — unified-memory nodes), `gpu-labels`, `allocatable`. A node annotation `model-manager.giantswarm.io/memory-budget-gib: "96"` (GiB) overrides the budget of that node whatever the source (reported as `budgetSource: annotation`). |
| kserve.budget.defaultOverheadGiB | int | `30` | Serving overhead (KV cache, activations, runtime) added to the weights when the preset has no `requirements.overheadGiB`. |
| kserve.budget.unifiedHostHeadroomGiB | int | `16` | GiB a unified-memory GPU node, one whose GPUs have no memory of their own like a GB10, keeps for its host beside what vLLM claims at start, the GPU memory utilization share of the node's whole memory. A preset whose claim leaves less is refused. |
| kserve.readyTimeout | string | `"2h"` | How long a load job waits for an LLMInferenceService to become ready before it gives up on wiring. |
| kserve.scaleUpTimeout | string | `"10m"` | The GPU pool's scale-up budget: how long a predictor may wait for a node while Karpenter refuses to launch one (`InsufficientInstanceCapacity`) before its `scheduling` step and the phase read `failed` naming the refusal (`CapacityUnavailable`), counted from the pod's creation. |
| logging.verbose | bool | `false` | Enable debug logging. |
| podSecurityContext.runAsUser | int | `1000` |  |
| podSecurityContext.runAsGroup | int | `1000` |  |
| securityContext.runAsUser | int | `1000` |  |
| securityContext.runAsGroup | int | `1000` |  |
