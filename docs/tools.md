# The tools

Generated from the registered tools (`make tools-doc`); through muster every tool is `x_<server>_<name>`. Every configuration registers all of them; `add_backend` and `remove_backend` refuse without Kubernetes access.

| Tool | Kind |
|---|---|
| `add_backend` | write, destructive |
| `cancel_job` | write, destructive |
| `check_fit` | write |
| `delete_model` | write, destructive |
| `get_backend` | read-only |
| `get_info` | read-only |
| `get_job` | read-only |
| `get_model` | write |
| `list_backends` | read-only |
| `list_jobs` | read-only |
| `list_loaded_models` | write |
| `list_models` | write |
| `list_nodes` | write |
| `list_presets` | read-only |
| `load_model` | write |
| `pull_model` | write |
| `remove_backend` | write, destructive |
| `search_models` | read-only |
| `stop_download` | write, destructive |
| `unload_model` | write, destructive |
| `unwire_model` | write, destructive |
| `wire_model` | write, destructive |

## `add_backend`

```text
Register a serving backend at runtime by writing its backend document, a ConfigMap in model-manager's namespace, as you.

One backend per name (default: the kind); kserve takes one per serving cluster, named kserve-<cluster> beside the installation's own kserve. An existing document of the name is replaced; a name the chart configures is refused. Host backends (ollama, lmstudio, lemonade) take endpoint; kserve takes the target cluster (local, else apiServer and caBundle, never credentials) and servingNamespace. mode commit is not available yet.
```

```json
{
  "type": "object",
  "properties": {
    "kind": {
      "type": "string",
      "description": "Backend kind: ollama|lmstudio|lemonade|kserve"
    },
    "name": {
      "type": "string",
      "description": "Backend name (default: the kind); kserve also takes kserve-\u003ccluster\u003e, one backend per serving cluster"
    },
    "endpoint": {
      "type": "string",
      "description": "Host backend base URL as reached by model-manager (ollama, lmstudio, lemonade)"
    },
    "agentEndpoint": {
      "type": "string",
      "description": "Host backend base URL as reached by agent pods (default: endpoint)"
    },
    "source": {
      "type": "string",
      "description": "Who registers it: person (default) or cluster-manager"
    },
    "credentialsSecret": {
      "type": "string",
      "description": "kserve: Secret in the serving namespace holding the Hugging Face token (optional)"
    },
    "credentialsKey": {
      "type": "string",
      "description": "Key in that Secret (default token)"
    },
    "cluster": {
      "type": "string",
      "description": "kserve: target cluster name; local (default) is the cluster model-manager runs on"
    },
    "organization": {
      "type": "string",
      "description": "kserve: target organization, naming Secret org-\u003corganization\u003e/\u003ccluster\u003e-kubeconfig (none: no commit target; Flux-labelled objects not unloaded live)"
    },
    "apiServer": {
      "type": "string",
      "description": "kserve: the target apiserver URL (required unless cluster is local)"
    },
    "caBundle": {
      "type": "string",
      "description": "kserve: the target apiserver's CA bundle, PEM (required unless cluster is local)"
    },
    "servingNamespace": {
      "type": "string",
      "description": "kserve: the serving namespace on the target (required)"
    },
    "discoveryNamespace": {
      "type": "string",
      "description": "kserve: namespace of the model-serving discovery ConfigMap (default: the serving namespace)"
    },
    "discoveryName": {
      "type": "string",
      "description": "kserve: name of the discovery ConfigMap (default agent-platform-model-serving)"
    },
    "gpuPoolTaint": {
      "type": "string",
      "description": "kserve: the GPU pool's taint, key[=value][:effect] (nvidia.com/gpu:NoSchedule); replaces the discovery ConfigMap's gpuPool.taint"
    },
    "gpuPoolNodeSelector": {
      "type": "string",
      "description": "kserve: the GPU pool's node labels, key=value[,key=value] (giantswarm.io/machine-pool=\u003ccluster\u003e-\u003cpool\u003e); replaces the discovery's gpuPool.nodeSelector"
    },
    "dryRun": {
      "type": "boolean",
      "description": "Render the document and the ConfigMap without writing (default false)"
    },
    "mode": {
      "type": "string",
      "description": "apply (default): write the ConfigMap as you. commit is not available yet",
      "enum": [
        "apply",
        "commit"
      ]
    }
  },
  "required": [
    "kind"
  ],
  "additionalProperties": false
}
```

## `cancel_job`

```text
Cancel your pull or load task; a KServe download or serving resource continues independently.

KServe cancellation stops this task's tracking and follow-up wiring. Stop shared Kubernetes work through its resource API with the required RBAC permissions; unload_model stops serving.
```

```json
{
  "type": "object",
  "properties": {
    "id": {
      "type": "string",
      "description": "Job id"
    },
    "dryRun": {
      "type": "boolean",
      "description": "Write nothing; return the plan: the job it would cancel"
    }
  },
  "required": [
    "id"
  ],
  "additionalProperties": false
}
```

## `check_fit`

```text
Check whether a model or serving preset fits a kserve node before pulling or loading: the verdict load_model reaches.

Sizes hub weights (OCI presets from the image), adds serving overhead and vLLM's KV cache at --max-model-len, and compares with the node's free budget less what served models reserve. fits covers the checks made: skippedChecks names those it could not make, reason any estimate. A GPU pool with no ready node is judged on its instance shapes (unverified without them). Says whether the model is cached there and needs a hub token. KServe inventory may write Jobs and indexes.
```

```json
{
  "type": "object",
  "properties": {
    "model": {
      "type": "string",
      "description": "Hugging Face repository owner/name (required unless preset is given)"
    },
    "backend": {
      "type": "string",
      "description": "Backend to check on; required when several backends offer fit checks, as list_backends names it; optional with one backend"
    },
    "preset": {
      "type": "string",
      "description": "Serving preset (overhead, model id)"
    },
    "node": {
      "type": "string",
      "description": "Node to check against; default: the best eligible node"
    },
    "placement": {
      "type": "string",
      "description": "kserve: copies (default; each holds the whole model) or split across one fast link's nodes (each its share); the answer recommends one",
      "enum": [
        "copies",
        "split"
      ]
    },
    "nodes": {
      "type": [
        "null",
        "array"
      ],
      "items": {
        "type": "string"
      },
      "description": "kserve: split, the nodes to split across (default: the first fast link hosting the model); copies, one copy on each, fitting when every copy does"
    }
  },
  "additionalProperties": false
}
```

## `delete_model`

```text
Delete a downloaded model and, by default, its kagent ModelConfig.

lmstudio answers unsupported (LM Studio removes models only with `lms rm` on the host): check list_backends' delete capability, and use unwire_model there to drop only the ModelConfig.
```

```json
{
  "type": "object",
  "properties": {
    "model": {
      "type": "string",
      "description": "Model reference"
    },
    "backend": {
      "type": "string",
      "description": "Backend holding the model; without it the model is resolved across backends, as list_backends names it; optional with one backend"
    },
    "unwire": {
      "type": "boolean",
      "description": "Also remove the ModelConfig (default true)"
    },
    "dryRun": {
      "type": "boolean",
      "description": "Write nothing; return the plan: whether the model is loaded and the ModelConfig the delete would unwire, or the backend's refusal"
    },
    "mode": {
      "type": "string",
      "description": "apply only: mode commit answers unsupported, naming what to do instead",
      "enum": [
        "apply",
        "commit"
      ]
    }
  },
  "required": [
    "model"
  ],
  "additionalProperties": false
}
```

## `get_backend`

```text
Report one serving backend (default: the first configured): health, version, load semantics and capability flags.

Clients must honor the capability flags.
```

```json
{
  "type": "object",
  "properties": {
    "backend": {
      "type": "string",
      "description": "Backend to describe, as list_backends names it; optional with one backend"
    }
  },
  "additionalProperties": false
}
```

## `get_info`

```text
Report this server's build, its tool names, the configured backends and, with agent wiring on, where ModelConfigs go.
```

```json
{
  "type": "object",
  "additionalProperties": false
}
```

## `get_job`

```text
Get one of your tasks: backend, phase, progress, error, and the ModelConfig created on success.

Other callers' task IDs return not_found; Kubernetes resource access is checked on every request.
```

```json
{
  "type": "object",
  "properties": {
    "id": {
      "type": "string",
      "description": "Job id from pull_model"
    }
  },
  "required": [
    "id"
  ],
  "additionalProperties": false
}
```

## `get_model`

```text
Get one downloaded model with its loaded state and kagent ModelConfig.

KServe inventory may write Jobs and indexes.
```

```json
{
  "type": "object",
  "properties": {
    "model": {
      "type": "string",
      "description": "Model reference, e.g. smollm2:135m or hf.co/org/repo:Q4_K_M"
    },
    "backend": {
      "type": "string",
      "description": "Backend holding the model; else resolved across backends (conflict when several hold it), as list_backends names it; optional with one backend"
    }
  },
  "required": [
    "model"
  ],
  "additionalProperties": false
}
```

## `list_backends`

```text
List the serving backends this model-manager runs, in order (the first is the default), with health and capabilities.

Call it first: most tools take an optional backend. An empty list comes with backendsReason: no backend is registered and how to register one. A ModelConfig labelled with a backend not listed is left over from one that went.
```

```json
{
  "type": "object",
  "additionalProperties": false
}
```

## `list_jobs`

```text
List your pull and load tasks, newest first, with backend, phase and progress.

Tasks are bound to the validated user, client and actor. Kubernetes tasks require current access to their backing resource.
```

```json
{
  "type": "object",
  "properties": {
    "backend": {
      "type": "string",
      "description": "Backend to list jobs of, as list_backends names it; optional with one backend"
    }
  },
  "additionalProperties": false
}
```

## `list_loaded_models`

```text
List the models loaded or serving now, with memory use and expiry; on kserve phase, steps, API interfaces and endpoint.

On kserve, a managed served model without a ModelConfig is wired as you (wiring.reason "wired on read"). A Ready kserve model carries runtime and interfaces, the APIs its server registered ([] with interfacesReason when unreadable); on the platform's LLM endpoint publicName is the model name clients send there. gitops names the Flux object applying a serving object from git: change it there. KServe inventory may write Jobs and indexes.
```

```json
{
  "type": "object",
  "properties": {
    "backend": {
      "type": "string",
      "description": "Backend to list, as list_backends names it; optional with one backend"
    }
  },
  "additionalProperties": false
}
```

## `list_models`

```text
List downloaded models with backend, size, family and parameters, whether each is loaded, and its kagent ModelConfig.

Without backend every backend is listed; one that fails to answer is reported under errors while the others' models are returned. KServe inventory may write Jobs and indexes.
```

```json
{
  "type": "object",
  "properties": {
    "backend": {
      "type": "string",
      "description": "Backend to list, as list_backends names it; optional with one backend"
    }
  },
  "additionalProperties": false
}
```

## `list_nodes`

```text
List the nodes a backend serves on, with memory budget, what loaded models reserve and the download cache each holds.

kserve: accelerator nodes only; eligible and eligibilityReason say whether a model can be served there, and load_model, pull_model and check_fit refuse an ineligible node with that reason. modelImageEligible says the same for a preset served from an OCI model image. ollama and lemonade: the proxied host, always eligible. lmstudio answers unsupported: LM Studio exposes no host hardware. KServe inventory may write Jobs and indexes.
```

```json
{
  "type": "object",
  "properties": {
    "backend": {
      "type": "string",
      "description": "Backend to list nodes of, as list_backends names it; optional with one backend"
    }
  },
  "additionalProperties": false
}
```

## `list_presets`

```text
List the kserve serving presets, the only way to serve a model there: model, runtime, GPUs and memory requirements.

A preset states no API interfaces; list_loaded_models reads them from the running server. kserve: unavailable, naming the backend and what it waits on, while it publishes no preset and its llm-d control plane is not ready.
```

```json
{
  "type": "object",
  "properties": {
    "backend": {
      "type": "string",
      "description": "Backend to list presets of, as list_backends names it; optional with one backend"
    }
  },
  "additionalProperties": false
}
```

## `load_model`

```text
Load a model into memory, or on kserve serve it from a preset after a fit check; auto-wire writes its ModelConfig.

kserve: refused with unavailable, nothing created, without the llm-d control plane, and refused before anything is created where no node (or GPU pool size) can host the preset. With auto-wire on kserve the ModelConfig is written before the model is ready and a load job follows it to readiness. A preset served already answers alreadyServing and servingNodes; placement copies on more nodes adds copies there, another node is conflict. mode commit is kserve only.
```

```json
{
  "type": "object",
  "properties": {
    "model": {
      "type": "string",
      "description": "Model reference (required unless preset is given)"
    },
    "backend": {
      "type": "string",
      "description": "Backend holding the model; without it the model is resolved across backends, as list_backends names it; optional with one backend"
    },
    "keepAlive": {
      "type": "string",
      "description": "Keep the model loaded this long after the last request: ollama a duration (10m) or -1 forever; lemonade only -1 (pins it); lmstudio ignores it"
    },
    "preset": {
      "type": "string",
      "description": "kserve: serving preset to compose the LLMInferenceService from; default: the single preset serving the model"
    },
    "node": {
      "type": "string",
      "description": "kserve: pin the workload to this node"
    },
    "placement": {
      "type": "string",
      "description": "kserve: copies (default: one per node in nodes, else on node or the fit check's pick) or split: one model across one fast link's nodes",
      "enum": [
        "copies",
        "split"
      ]
    },
    "nodes": {
      "type": [
        "null",
        "array"
      ],
      "items": {
        "type": "string"
      },
      "description": "kserve: split, the nodes in rank order, the first serving the API (default: the first fast link hosting the model); copies, one copy on each"
    },
    "tracing": {
      "type": "boolean",
      "description": "kserve: export the served model's traces under the caller's trace (default false: costs throughput); switching on a served preset answers conflict"
    },
    "dryRun": {
      "type": "boolean",
      "description": "Write nothing; return the plan: the fit verdict, the serving object it would create or where it serves already, and the ModelConfig it would wire"
    },
    "mode": {
      "type": "string",
      "description": "apply (default): write live as you (gitops_owned where Flux applies it from git). commit: open a pull request as you in its GitOps repository",
      "enum": [
        "apply",
        "commit"
      ]
    },
    "repository": {
      "type": "string",
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found (remote kserve: serving object only)"
    },
    "branch": {
      "type": "string",
      "description": "mode commit: the base branch of repository"
    },
    "path": {
      "type": "string",
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under \u003cpath\u003e/model-manager/"
    }
  },
  "additionalProperties": false
}
```

## `pull_model`

```text
Download a model onto a backend: start a pull job and return at once; poll get_job for progress.

The reference is an Ollama tag or hf.co/… GGUF (ollama), a Lemonade catalog name such as Qwen3-0.6B-GGUF (lemonade), an LM Studio hub reference such as ibm/granite-4-micro (lmstudio), or a Hugging Face repository owner/name (kserve: a download Job into a node's cache after a fit check). On ollama, lemonade and lmstudio the model is wired into kagent on success unless wire=false; on kserve it is wired when served.
```

```json
{
  "type": "object",
  "properties": {
    "model": {
      "type": "string",
      "description": "Model reference to pull"
    },
    "backend": {
      "type": "string",
      "description": "Backend to pull on; default: the first configured, as list_backends names it; optional with one backend"
    },
    "wire": {
      "type": [
        "null",
        "boolean"
      ],
      "description": "Create a kagent ModelConfig when the pull completes (ollama, lemonade, lmstudio; default: the server's autoWire setting)"
    },
    "preset": {
      "type": "string",
      "description": "kserve: the serving preset the download is for, whose serving object mounts the cache; default: the one preset serving the model"
    },
    "node": {
      "type": "string",
      "description": "kserve: node whose cache receives the download; default: the cache node or the node with the largest budget"
    },
    "dryRun": {
      "type": "boolean",
      "description": "Write nothing; return the plan: whether the model is there, on kserve the fit verdict and target node, and the ModelConfig it would wire"
    },
    "mode": {
      "type": "string",
      "description": "apply only: mode commit answers unsupported, naming what to do instead",
      "enum": [
        "apply",
        "commit"
      ]
    }
  },
  "required": [
    "model"
  ],
  "additionalProperties": false
}
```

## `remove_backend`

```text
Remove a backend registered at runtime: unwire model-manager's ModelConfigs for it, then delete its backend document.

Refused with conflict, nothing removed, while a ModelConfig of the backend no model-manager deletes (no instance label, or applied by Flux) would be left pointing at nothing; the refusal names each and where it is removed. Its served models keep running: unload them first. A backend the chart configures cannot be removed here. dryRun reports what would go and blockedBy.
```

```json
{
  "type": "object",
  "properties": {
    "name": {
      "type": "string",
      "description": "Backend name as list_backends shows it (kserve, kserve-\u003ccluster\u003e, ollama, ...); required unless kind is given"
    },
    "kind": {
      "type": "string",
      "description": "Backend kind, the name of a backend registered under its kind (ollama|lmstudio|lemonade|kserve)"
    },
    "dryRun": {
      "type": "boolean",
      "description": "Report the ConfigMap and ModelConfigs that would be removed (default false)"
    },
    "mode": {
      "type": "string",
      "description": "apply (default): delete as you. commit is not available yet",
      "enum": [
        "apply",
        "commit"
      ]
    }
  },
  "additionalProperties": false
}
```

## `search_models`

```text
Search the model hub (kserve: Hugging Face Hub) by free text; each hit with gated and private flags and its presets.

Run check_fit before pulling.
```

```json
{
  "type": "object",
  "properties": {
    "query": {
      "type": "string",
      "description": "Search text"
    },
    "backend": {
      "type": "string",
      "description": "Backend whose hub to search, as list_backends names it; optional with one backend"
    },
    "limit": {
      "type": "integer",
      "description": "Maximum results (default 20, max 50)"
    }
  },
  "required": [
    "query"
  ],
  "additionalProperties": false
}
```

## `stop_download`

```text
Stop a running kserve download for everyone: delete its download Job as you.

Every task observing the download fails with download stopped; cancel_job only detaches your own task. Your Kubernetes RBAC decides (delete on batch/jobs in the serving namespace); without downstream OAuth it answers unsupported. Partial files stay in the cache for the next pull_model.
```

```json
{
  "type": "object",
  "properties": {
    "model": {
      "type": "string",
      "description": "Repository (owner/name[:revision]) or preset name, as pull_model took it"
    },
    "backend": {
      "type": "string",
      "description": "Backend running the download, as list_backends names it; optional with one backend"
    },
    "preset": {
      "type": "string",
      "description": "Only the download for this preset"
    },
    "node": {
      "type": "string",
      "description": "Only the download to this node's cache; required when the model downloads to several"
    },
    "uid": {
      "type": "string",
      "description": "Stop only the download Job with this uid (a job's object.uid)"
    },
    "dryRun": {
      "type": "boolean",
      "description": "Write nothing; return the plan: the download Job it would delete, with the cluster checking your delete permission"
    }
  },
  "required": [
    "model"
  ],
  "additionalProperties": false
}
```

## `unload_model`

```text
Unload a model from memory, or on kserve stop serving it and unwire its ModelConfig; the download stays.

On kserve only a ModelConfig this model-manager created is unwired; any other is named in modelConfigLeft. next says what list_loaded_models shows meanwhile. mode commit is kserve only.
```

```json
{
  "type": "object",
  "properties": {
    "model": {
      "type": "string",
      "description": "Model reference"
    },
    "backend": {
      "type": "string",
      "description": "Backend holding the model; without it the model is resolved across backends, as list_backends names it; optional with one backend"
    },
    "dryRun": {
      "type": "boolean",
      "description": "Write nothing; return the plan: on kserve the serving objects it would delete and the ModelConfig to unwire, elsewhere whether it is loaded"
    },
    "mode": {
      "type": "string",
      "description": "apply (default): write live as you (gitops_owned where Flux applies it from git). commit: open a pull request as you in its GitOps repository",
      "enum": [
        "apply",
        "commit"
      ]
    },
    "repository": {
      "type": "string",
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found (remote kserve: serving object only)"
    },
    "branch": {
      "type": "string",
      "description": "mode commit: the base branch of repository"
    },
    "path": {
      "type": "string",
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under \u003cpath\u003e/model-manager/"
    }
  },
  "required": [
    "model"
  ],
  "additionalProperties": false
}
```

## `unwire_model`

```text
Delete the kagent ModelConfig model-manager created for a model, and its placeholder Secret; the model stays.

Also removes a leftover without an instance label (written before model-manager recorded its creator) once no Agent, AgentTemplate or Harness references it; referenced, it answers conflict naming them. A ModelConfig Flux applies from git is never deleted live: gitops_owned names the Flux object.
```

```json
{
  "type": "object",
  "properties": {
    "model": {
      "type": "string",
      "description": "Model reference"
    },
    "backend": {
      "type": "string",
      "description": "Backend the ModelConfig belongs to; else found among the wired ones (conflict when ambiguous), as list_backends names it; optional with one backend"
    },
    "dryRun": {
      "type": "boolean",
      "description": "Write nothing; return the plan: the ModelConfig and Secret it would delete and the Flux object applying the ModelConfig from git"
    },
    "mode": {
      "type": "string",
      "description": "apply (default): write live as you (gitops_owned where Flux applies it from git). commit: open a pull request as you in its GitOps repository",
      "enum": [
        "apply",
        "commit"
      ]
    },
    "repository": {
      "type": "string",
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found (remote kserve: serving object only)"
    },
    "branch": {
      "type": "string",
      "description": "mode commit: the base branch of repository"
    },
    "path": {
      "type": "string",
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under \u003cpath\u003e/model-manager/"
    }
  },
  "required": [
    "model"
  ],
  "additionalProperties": false
}
```

## `wire_model`

```text
Create or refresh the kagent ModelConfig for a downloaded model so agents can use it.

The backend decides how the ModelConfig authenticates (a kserve model on the models Gateway forwards the caller's token, a keyless in-cluster endpoint gets kagent's placeholder key) unless apiKeyPassthrough or apiKeySecret says otherwise; the two are mutually exclusive. A ModelConfig Flux applies from git is never written live: gitops_owned names the Flux object.
```

```json
{
  "type": "object",
  "properties": {
    "model": {
      "type": "string",
      "description": "Model reference"
    },
    "backend": {
      "type": "string",
      "description": "Backend holding the model; without it the model is resolved across backends, as list_backends names it; optional with one backend"
    },
    "apiKeyPassthrough": {
      "type": "boolean",
      "description": "Forward the Bearer token of the agent's request as the API key, for an endpoint that admits the person's token (the models Gateway); no Secret"
    },
    "apiKeySecret": {
      "type": "string",
      "description": "Name of an existing Secret in the kagent namespace holding a static API key the endpoint checks; model-manager never creates or deletes it"
    },
    "apiKeySecretKey": {
      "type": "string",
      "description": "Key within apiKeySecret holding the API key (default OPENAI_API_KEY)"
    },
    "dryRun": {
      "type": "boolean",
      "description": "Write nothing; return the plan: the manifests, the Flux object applying the ModelConfig from git, another owner's ModelConfig wiring it"
    },
    "mode": {
      "type": "string",
      "description": "apply (default): write live as you (gitops_owned where Flux applies it from git). commit: open a pull request as you in its GitOps repository",
      "enum": [
        "apply",
        "commit"
      ]
    },
    "repository": {
      "type": "string",
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found (remote kserve: serving object only)"
    },
    "branch": {
      "type": "string",
      "description": "mode commit: the base branch of repository"
    },
    "path": {
      "type": "string",
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under \u003cpath\u003e/model-manager/"
    }
  },
  "required": [
    "model"
  ],
  "additionalProperties": false
}
```
