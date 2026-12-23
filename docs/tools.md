# The tools

Generated from the registered tools (`make tools-doc`); through muster every tool is `x_<server>_<name>`. Every configuration registers all of them; `add_serving_backend` and `remove_serving_backend` refuse without Kubernetes access.

| Tool | Kind |
|---|---|
| `add_backend` | write, destructive |
| `add_serving_backend` | write, destructive |
| `cancel_job` | write, destructive |
| `check_fit` | write |
| `check_model_fit` | write |
| `create_model` | write |
| `delete_downloaded_model` | write, destructive |
| `delete_model` | write, destructive |
| `download_model` | write |
| `get_backend` | read-only |
| `get_downloaded_model` | write |
| `get_info` | read-only |
| `get_job` | read-only |
| `get_model` | read-only |
| `get_serving_backend` | read-only |
| `list_backends` | read-only |
| `list_downloaded_models` | write |
| `list_jobs` | read-only |
| `list_loaded_models` | read-only |
| `list_models` | read-only |
| `list_nodes` | write |
| `list_presets` | read-only |
| `list_served_models` | read-only |
| `list_serving_backends` | read-only |
| `list_serving_nodes` | write |
| `list_serving_presets` | read-only |
| `load_model` | write |
| `pull_model` | write |
| `remove_backend` | write, destructive |
| `remove_serving_backend` | write, destructive |
| `replace_model_key` | write, destructive |
| `search_model_catalog` | read-only |
| `search_models` | read-only |
| `serve_model` | write |
| `set_default_model` | write, destructive |
| `stop_download` | write, destructive |
| `stop_model_download` | write, destructive |
| `stop_serving_model` | write, destructive |
| `unload_model` | write, destructive |
| `unwire_model` | write, destructive |
| `update_model` | write, destructive |
| `wire_model` | write, destructive |

## `add_backend`

```text
Deprecated: call add_serving_backend instead; model-manager 3.0 removes this name.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "agentEndpoint": {
      "description": "Host backend base URL as reached by agent pods (default: endpoint)",
      "type": "string"
    },
    "apiServer": {
      "description": "kserve: the target apiserver URL (required unless cluster is local)",
      "type": "string"
    },
    "caBundle": {
      "description": "kserve: the target apiserver's CA bundle, PEM (required unless cluster is local)",
      "type": "string"
    },
    "cluster": {
      "description": "kserve: target cluster name; local (default) is the cluster model-manager runs on",
      "type": "string"
    },
    "credentialsKey": {
      "description": "Key in that Secret (default token)",
      "type": "string"
    },
    "credentialsSecret": {
      "description": "kserve: Secret in the serving namespace holding the Hugging Face token (optional)",
      "type": "string"
    },
    "discoveryName": {
      "description": "kserve: name of the discovery ConfigMap (default agent-platform-model-serving)",
      "type": "string"
    },
    "discoveryNamespace": {
      "description": "kserve: namespace of the model-serving discovery ConfigMap (default: the serving namespace)",
      "type": "string"
    },
    "dryRun": {
      "description": "Render the document and the ConfigMap without writing (default false)",
      "type": "boolean"
    },
    "endpoint": {
      "description": "Host backend base URL as reached by model-manager (ollama, lmstudio, lemonade)",
      "type": "string"
    },
    "gpuPoolNodeSelector": {
      "description": "kserve: the GPU pool's node labels, key=value[,key=value] (giantswarm.io/machine-pool=<cluster>-<pool>); replaces the discovery's gpuPool.nodeSelector",
      "type": "string"
    },
    "gpuPoolTaint": {
      "description": "kserve: the GPU pool's taint, key[=value][:effect] (nvidia.com/gpu:NoSchedule); replaces the discovery ConfigMap's gpuPool.taint",
      "type": "string"
    },
    "kind": {
      "description": "Backend kind: ollama|lmstudio|lemonade|kserve",
      "type": "string"
    },
    "mode": {
      "description": "apply (default): write the ConfigMap as you. commit is not available yet",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Backend name (default: the kind); kserve also takes kserve-<cluster>, one backend per serving cluster",
      "type": "string"
    },
    "organization": {
      "description": "kserve: target organization, naming Secret org-<organization>/<cluster>-kubeconfig (none: no commit target; Flux-labelled objects not unloaded live)",
      "type": "string"
    },
    "servingNamespace": {
      "description": "kserve: the serving namespace on the target (required)",
      "type": "string"
    },
    "source": {
      "description": "Who registers it: person (default) or cluster-manager",
      "type": "string"
    }
  },
  "required": [
    "kind"
  ],
  "type": "object"
}
```

## `add_serving_backend`

```text
Register a serving backend at runtime by writing its backend document, a ConfigMap in model-manager's namespace, as you.

One backend per name (default: the kind); kserve takes one per serving cluster, named kserve-<cluster> beside the installation's own kserve. An existing document is replaced, unless the chart or another manager owns the name. Host backends (ollama, lmstudio, lemonade) take host.endpoint. KServe takes kserve.servingNamespace and defaults to the local cluster. A remote target takes kserve.cluster, kserve.apiServer and kserve.caBundle. mode commit is not available yet.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "dryRun": {
      "description": "Render the document and the ConfigMap without writing (default false)",
      "type": "boolean"
    },
    "host": {
      "additionalProperties": false,
      "description": "ollama, lmstudio and lemonade: where the server runs",
      "properties": {
        "agentEndpoint": {
          "description": "Base URL as reached by agent pods (default: endpoint)",
          "type": "string"
        },
        "endpoint": {
          "description": "Base URL as reached by model-manager",
          "type": "string"
        }
      },
      "required": [
        "endpoint"
      ],
      "type": "object"
    },
    "kind": {
      "description": "Backend kind: ollama|lmstudio|lemonade|kserve",
      "type": "string"
    },
    "kserve": {
      "additionalProperties": false,
      "description": "kserve: the cluster and namespace models are served in",
      "properties": {
        "apiServer": {
          "description": "The target apiserver URL (required unless cluster is local)",
          "type": "string"
        },
        "caBundle": {
          "description": "The target apiserver's CA bundle, PEM (required unless cluster is local)",
          "type": "string"
        },
        "cluster": {
          "description": "Target cluster name; local (default) is the cluster model-manager runs on",
          "type": "string"
        },
        "clusterOrganization": {
          "description": "Organization owning the target cluster, naming Secret org-<organization>/<cluster>-kubeconfig (none: no commit target)",
          "type": "string"
        },
        "discovery": {
          "additionalProperties": false,
          "description": "The model-serving discovery ConfigMap (default: agent-platform-model-serving in the serving namespace)",
          "properties": {
            "name": {
              "description": "Its name (default agent-platform-model-serving)",
              "type": "string"
            },
            "namespace": {
              "description": "Its namespace (default: the serving namespace)",
              "type": "string"
            }
          },
          "type": "object"
        },
        "gpuPool": {
          "additionalProperties": false,
          "description": "The GPU pool, replacing the discovery ConfigMap's gpuPool",
          "properties": {
            "nodeSelector": {
              "additionalProperties": {
                "type": "string"
              },
              "description": "Node labels (giantswarm.io/machine-pool: <cluster>-<pool>)",
              "type": "object"
            },
            "taint": {
              "description": "key[=value][:effect] (nvidia.com/gpu:NoSchedule)",
              "type": "string"
            }
          },
          "type": "object"
        },
        "huggingFaceTokenSecretRef": {
          "additionalProperties": false,
          "description": "Secret in the serving namespace holding the Hugging Face token",
          "properties": {
            "key": {
              "description": "Key in the Secret (default token)",
              "type": "string"
            },
            "name": {
              "description": "Secret name",
              "type": "string"
            }
          },
          "required": [
            "name"
          ],
          "type": "object"
        },
        "servingNamespace": {
          "description": "The serving namespace on the target",
          "type": "string"
        }
      },
      "required": [
        "servingNamespace"
      ],
      "type": "object"
    },
    "mode": {
      "description": "apply (default): write the ConfigMap as you. commit is not available yet",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Backend name (default: the kind); kserve also takes kserve-<cluster>, one backend per serving cluster",
      "type": "string"
    }
  },
  "required": [
    "kind"
  ],
  "type": "object"
}
```

## `cancel_job`

```text
Cancel your download or serving job. Shared Kubernetes work continues independently.

Cancelling a Kubernetes-backed job stops tracking and follow-up wiring. Use stop_model_download or stop_serving_model to stop the backing work.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "dryRun": {
      "description": "Write nothing; return the plan: the job it would cancel",
      "type": "boolean"
    },
    "id": {
      "description": "Job id",
      "type": "string"
    }
  },
  "required": [
    "id"
  ],
  "type": "object"
}
```

## `check_fit`

```text
Deprecated: call check_model_fit instead; model-manager 3.0 removes this name.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to check on; required when several backends offer fit checks, as list_serving_backends names it; optional with one backend",
      "type": "string"
    },
    "model": {
      "description": "Hugging Face repository owner/name (required unless preset is given)",
      "type": "string"
    },
    "node": {
      "description": "Node to check against; default: the best eligible node",
      "type": "string"
    },
    "nodes": {
      "description": "kserve: split, the nodes to split across (default: the first fast link hosting the model); copies, one copy on each, fitting when every copy does",
      "items": {
        "type": "string"
      },
      "type": [
        "array",
        "null"
      ]
    },
    "placement": {
      "description": "kserve: copies (default; each holds the whole model) or split across one fast link's nodes (each its share); the answer recommends one",
      "enum": [
        "copies",
        "split"
      ],
      "type": "string"
    },
    "preset": {
      "description": "Serving preset (overhead, model id)",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `check_model_fit`

```text
Check whether a model or serving preset fits a node before download or deployment.

Sizes hub weights (OCI presets from the image), adds serving overhead and vLLM's KV cache at --max-model-len, and compares with the node's free budget less what served models reserve. fits covers the checks made: skippedChecks names those it could not make, reason any estimate. A GPU pool with no ready node is judged on its instance shapes (unverified without them). Says whether the model is cached there and needs a hub token. Cache inventory may create scan Pods that mount the model cache read-only.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to check on; required when several backends offer fit checks, as list_serving_backends names it; optional with one backend",
      "type": "string"
    },
    "model": {
      "description": "Hugging Face repository owner/name (required unless preset is given)",
      "type": "string"
    },
    "node": {
      "description": "Node to check against; default: the best eligible node",
      "type": "string"
    },
    "nodes": {
      "description": "kserve: split, the nodes to split across (default: the first fast link hosting the model); copies, one copy on each, fitting when every copy does",
      "items": {
        "type": "string"
      },
      "type": [
        "array",
        "null"
      ]
    },
    "placement": {
      "description": "kserve: copies (default; each holds the whole model) or split across one fast link's nodes (each its share); the answer recommends one",
      "enum": [
        "copies",
        "split"
      ],
      "type": "string"
    },
    "preset": {
      "description": "Serving preset (overhead, model id)",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `create_model`

```text
Create a ModelConfig that agents can call.

Select an existing credential reference, a ChatGPT subscription, or noCredential for an endpoint that takes no key. baseUrl points an installation model at a custom endpoint. requestId opens a credential-api form for a new key. Repeat the same request after saving the key. A Vertex AI model requires projectID and location. Apply writes as the caller. Commit proposes the configuration and any new encrypted Secret together in Git.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "baseUrl": {
      "description": "Custom endpoint of an installation model (OpenAI, Anthropic, Ollama). Empty removes it. With a stored key, change it through replace_model_key",
      "type": "string"
    },
    "branch": {
      "description": "mode commit: the base branch of repository",
      "type": "string"
    },
    "cacheTTL": {
      "description": "Prompt cache lifetime. Empty removes the override",
      "type": "string"
    },
    "credential": {
      "additionalProperties": false,
      "description": "Existing Secret reference. Omit to keep the current reference on update",
      "properties": {
        "key": {
          "description": "Key in the existing Secret",
          "type": "string"
        },
        "name": {
          "description": "Name of an existing credential Secret in the model's namespace",
          "type": "string"
        }
      },
      "required": [
        "name",
        "key"
      ],
      "type": "object"
    },
    "displayName": {
      "description": "Display name, trimmed. Empty or blank removes it",
      "type": "string"
    },
    "dryRun": {
      "description": "Check the change without writing",
      "type": "boolean"
    },
    "location": {
      "description": "Vertex AI only: a region such as europe-west1, the us or eu multi-region, or global, with no guarantee of where requests run. Checked for syntax only",
      "type": "string"
    },
    "maxTokens": {
      "description": "Maximum output tokens. Zero uses the provider default",
      "format": "int64",
      "minimum": 0,
      "type": "integer"
    },
    "mode": {
      "default": "apply",
      "description": "Apply directly or propose the change in Git",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "model": {
      "description": "Provider's model identifier",
      "type": "string"
    },
    "name": {
      "description": "ModelConfig name",
      "type": "string"
    },
    "noCredential": {
      "description": "The endpoint takes no key: an installation model of Ollama, or of OpenAI with a baseUrl. Removes the reference to a stored key",
      "type": "boolean"
    },
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Its ModelConfigs; without it, the platform's.",
      "type": "string"
    },
    "path": {
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under <path>/model-manager/",
      "type": "string"
    },
    "projectID": {
      "description": "Google Cloud project ID, required with location for Vertex AI. For the Anthropic Vertex AI Claude harness, service-account project_id must match",
      "type": "string"
    },
    "promptCaching": {
      "description": "Enable prompt caching on a provider that supports it",
      "type": "boolean"
    },
    "provider": {
      "description": "Kagent ModelConfig provider, such as Anthropic or OpenAI",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    },
    "repository": {
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found",
      "type": "string"
    },
    "requestId": {
      "description": "Request a secure form to enter a new key. Repeat the same model request with this ID after saving the key",
      "maxLength": 128,
      "type": "string"
    },
    "subscription": {
      "description": "Use the session owner's ChatGPT subscription with OpenAI",
      "type": "boolean"
    }
  },
  "required": [
    "name",
    "provider"
  ],
  "type": "object"
}
```

## `delete_downloaded_model`

```text
Delete a downloaded model and, by default, its ModelConfig.

lmstudio answers unsupported (LM Studio removes models only with `lms rm` on the host): check list_serving_backends' delete capability, and use unwire_model there to drop only the ModelConfig.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend holding the model; without it the model is resolved across backends, as list_serving_backends names it; optional with one backend",
      "type": "string"
    },
    "deleteModelConfig": {
      "default": true,
      "description": "Also delete the kagent ModelConfig (default true)",
      "type": "boolean"
    },
    "dryRun": {
      "description": "Write nothing; return the plan: whether the model is loaded and the ModelConfig the delete would unwire, or the backend's refusal",
      "type": "boolean"
    },
    "mode": {
      "description": "apply only: mode commit answers unsupported, naming what to do instead",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "model": {
      "description": "Model reference",
      "type": "string"
    }
  },
  "required": [
    "model"
  ],
  "type": "object"
}
```

## `delete_model`

```text
Delete the ModelConfig of a model agents can call.

Apply deletes a model as the caller. Commit proposes the removal in the owning Git repository. This leaves credential Secrets and model weights in place.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "dryRun": {
      "description": "Check the deletion without writing",
      "type": "boolean"
    },
    "mode": {
      "default": "apply",
      "description": "Delete live or propose the removal in Git",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Name of the model agents call",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Its ModelConfigs; without it, the platform's.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `download_model`

```text
Download a model onto a backend and return its download job. Poll get_job for progress.

The reference is an Ollama tag or hf.co/… GGUF (ollama), a Lemonade catalog name such as Qwen3-0.6B-GGUF (lemonade), an LM Studio hub reference such as ibm/granite-4-micro (lmstudio), or a Hugging Face repository owner/name (kserve: a download Job into a node's cache after a fit check). Host backends can create a ModelConfig on download. Cluster deployments create it when serving starts and auto-wiring is enabled.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to pull on; default: the first configured, as list_serving_backends names it; optional with one backend",
      "type": "string"
    },
    "createModelConfig": {
      "description": "Create a kagent ModelConfig once downloaded (ollama, lemonade, lmstudio; default: the server's autoWire setting)",
      "type": "boolean"
    },
    "dryRun": {
      "description": "Write nothing; return the plan: whether the model is there, on kserve the fit verdict and target node, and the ModelConfig it would wire",
      "type": "boolean"
    },
    "mode": {
      "description": "apply only: mode commit answers unsupported, naming what to do instead",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "model": {
      "description": "Model reference to pull",
      "type": "string"
    },
    "node": {
      "description": "kserve: node whose cache receives the download; default: the cache node or the node with the largest budget",
      "type": "string"
    },
    "preset": {
      "description": "kserve: the serving preset the download is for, whose serving object mounts the cache; default: the one preset serving the model",
      "type": "string"
    }
  },
  "required": [
    "model"
  ],
  "type": "object"
}
```

## `get_backend`

```text
Deprecated: call get_serving_backend instead; model-manager 3.0 removes this name.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to describe, as list_serving_backends names it; optional with one backend",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `get_downloaded_model`

```text
Get one downloaded model with its serving state and ModelConfig.

Cache inventory may create scan Pods that mount the model cache read-only.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend holding the model; else resolved across backends (conflict when several hold it), as list_serving_backends names it; optional with one backend",
      "type": "string"
    },
    "model": {
      "description": "Model reference, e.g. smollm2:135m or hf.co/org/repo:Q4_K_M",
      "type": "string"
    }
  },
  "required": [
    "model"
  ],
  "type": "object"
}
```

## `get_info`

```text
Report this server's build, its tool names, the configured backends and, with agent wiring on, where ModelConfigs go.
```

```json
{
  "additionalProperties": false,
  "type": "object"
}
```

## `get_job`

```text
Get one of your jobs, including its backend, phase, progress and outcome.

Other callers' job IDs return not_found. Kubernetes resource access is checked on every request.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "id": {
      "description": "Job id from download_model",
      "type": "string"
    }
  },
  "required": [
    "id"
  ],
  "type": "object"
}
```

## `get_model`

```text
Get the configuration and serving status of a model agents can call.

A Vertex AI model carries its Google projectID and location where they are set. Configuration acceptance is independent of the serving workload. Serving status is Unknown if the target cannot be identified or read.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "name": {
      "description": "Name of the model agents call",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Its ModelConfigs; without it, the platform's.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `get_serving_backend`

```text
Report one serving backend (default: the first configured): health, version, load semantics and capability flags.

Clients must honor the capability flags.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to describe, as list_serving_backends names it; optional with one backend",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `list_backends`

```text
Deprecated: call list_serving_backends instead; model-manager 3.0 removes this name.
```

```json
{
  "additionalProperties": false,
  "type": "object"
}
```

## `list_downloaded_models`

```text
List downloaded models with their backend, size, serving state and ModelConfig.

Without backend every backend is listed; one that fails to answer is reported under errors while the others' models are returned. Cache inventory may create scan Pods that mount the model cache read-only.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to list, as list_serving_backends names it; optional with one backend",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `list_jobs`

```text
List your download and serving jobs, newest first, with backend, phase and progress.

Jobs are bound to the validated user, client and actor. Kubernetes-backed jobs require current access to their backing resource.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to list jobs of, as list_serving_backends names it; optional with one backend",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `list_loaded_models`

```text
Deprecated: call list_served_models instead; model-manager 3.0 removes this name.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to list, as list_serving_backends names it; optional with one backend",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `list_models`

```text
List the models agents can call in the installation or an organization.

A Vertex AI model carries its Google projectID and location where they are set. Set public to list the organization's public models. The caller's Kubernetes permissions decide access.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Its ModelConfigs; without it, the platform's.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    }
  },
  "type": "object"
}
```

## `list_nodes`

```text
Deprecated: call list_serving_nodes instead; model-manager 3.0 removes this name.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to list nodes of, as list_serving_backends names it; optional with one backend",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `list_presets`

```text
Deprecated: call list_serving_presets instead; model-manager 3.0 removes this name.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to list presets of, as list_serving_backends names it; optional with one backend",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `list_served_models`

```text
List models in the serving lifecycle, including models starting, serving, failed or stopping.

If wiring.reason is "model config missing", call wire_model to restore the ModelConfig. A ready deployment can report the runtime and its supported inference APIs. On the platform's LLM endpoint publicName is the model name clients send there. gitops names the Flux object applying a serving object from git: change it there.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to list, as list_serving_backends names it; optional with one backend",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `list_serving_backends`

```text
List the serving backends this model-manager runs, in order (the first is the default), with health and capabilities.

Call it first: most tools take an optional backend. An empty list comes with backendsReason: no backend is registered and how to register one. A ModelConfig labelled with a backend not listed is left over from one that went.
```

```json
{
  "additionalProperties": false,
  "type": "object"
}
```

## `list_serving_nodes`

```text
List the nodes a backend serves on, with memory budget, what loaded models reserve and the download cache each holds.

kserve: accelerator nodes only; eligible and eligibilityReason say whether a model can be served there, and serve_model, download_model and check_model_fit refuse an ineligible node with that reason. modelImageEligible says the same for a preset served from an OCI model image. ollama and lemonade: the proxied host, always eligible. lmstudio answers unsupported: LM Studio exposes no host hardware. Cache inventory may create scan Pods that mount the model cache read-only.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to list nodes of, as list_serving_backends names it; optional with one backend",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `list_serving_presets`

```text
List the kserve serving presets, the only way to serve a model there: model, runtime, GPUs and memory requirements.

A preset states no API interfaces; list_served_models reads them from the running server. kserve: unavailable, naming the backend and what it waits on, while it publishes no preset and its llm-d control plane is not ready.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to list presets of, as list_serving_backends names it; optional with one backend",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `load_model`

```text
Deprecated: call serve_model instead; model-manager 3.0 removes this name.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend holding the model; without it the model is resolved across backends, as list_serving_backends names it; optional with one backend",
      "type": "string"
    },
    "branch": {
      "description": "mode commit: the base branch of repository",
      "type": "string"
    },
    "dryRun": {
      "description": "Write nothing; return the plan: the fit verdict, the serving object it would create or where it serves already, and the ModelConfig it would wire",
      "type": "boolean"
    },
    "keepAlive": {
      "description": "Keep the model loaded this long after the last request: ollama a duration (10m) or -1 forever; lemonade only -1 (pins it); lmstudio ignores it",
      "type": "string"
    },
    "mode": {
      "description": "apply (default): write live as you (gitops_owned where Flux applies it from git). commit: open a pull request as you in its GitOps repository",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "model": {
      "description": "Model reference (required unless preset is given)",
      "type": "string"
    },
    "node": {
      "description": "kserve: pin the workload to this node",
      "type": "string"
    },
    "nodes": {
      "description": "kserve: split, the nodes in rank order, the first serving the API (default: the first fast link hosting the model); copies, one copy on each",
      "items": {
        "type": "string"
      },
      "type": [
        "array",
        "null"
      ]
    },
    "path": {
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under <path>/model-manager/",
      "type": "string"
    },
    "placement": {
      "description": "kserve: copies (default: one per node in nodes, else on node or the fit check's pick) or split: one model across one fast link's nodes",
      "enum": [
        "copies",
        "split"
      ],
      "type": "string"
    },
    "preset": {
      "description": "kserve: serving preset to compose the LLMInferenceService from; default: the single preset serving the model",
      "type": "string"
    },
    "repository": {
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found (remote kserve: serving object only)",
      "type": "string"
    },
    "tracing": {
      "description": "kserve: export the served model's traces under the caller's trace (default false: costs throughput); switching on a served preset answers conflict",
      "type": "boolean"
    }
  },
  "type": "object"
}
```

## `pull_model`

```text
Deprecated: call download_model instead; model-manager 3.0 removes this name.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend to pull on; default: the first configured, as list_backends names it; optional with one backend",
      "type": "string"
    },
    "dryRun": {
      "description": "Write nothing; return the plan: whether the model is there, on kserve the fit verdict and target node, and the ModelConfig it would wire",
      "type": "boolean"
    },
    "mode": {
      "description": "apply only: mode commit answers unsupported, naming what to do instead",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "model": {
      "description": "Model reference to pull",
      "type": "string"
    },
    "node": {
      "description": "kserve: node whose cache receives the download; default: the cache node or the node with the largest budget",
      "type": "string"
    },
    "preset": {
      "description": "kserve: the serving preset the download is for, whose serving object mounts the cache; default: the one preset serving the model",
      "type": "string"
    },
    "wire": {
      "description": "Create a kagent ModelConfig when the pull completes (ollama, lemonade, lmstudio; default: the server's autoWire setting)",
      "type": "boolean"
    }
  },
  "required": [
    "model"
  ],
  "type": "object"
}
```

## `remove_backend`

```text
Deprecated: call remove_serving_backend instead; model-manager 3.0 removes this name.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "dryRun": {
      "description": "Report the ConfigMap and ModelConfigs that would be removed (default false)",
      "type": "boolean"
    },
    "kind": {
      "description": "Backend kind, the name of a backend registered under its kind (ollama|lmstudio|lemonade|kserve)",
      "type": "string"
    },
    "mode": {
      "description": "apply (default): delete as you. commit is not available yet",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Backend name as list_serving_backends shows it (kserve, kserve-<cluster>, ollama, ...); required unless kind is given",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `remove_serving_backend`

```text
Remove a backend registered at runtime: unwire model-manager's ModelConfigs for it, then delete its backend document.

Refused with conflict, nothing removed, while a ModelConfig of the backend no model-manager deletes (no instance label, or applied by Flux) would be left pointing at nothing; the refusal names each and where it is removed. Its served models keep running. Use stop_serving_model first. A backend the chart or another manager (cluster-manager) owns cannot be removed here. dryRun reports what would go and blockedBy.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "dryRun": {
      "description": "Report the ConfigMap and ModelConfigs that would be removed (default false)",
      "type": "boolean"
    },
    "kind": {
      "description": "Backend kind, the name of a backend registered under its kind (ollama|lmstudio|lemonade|kserve)",
      "type": "string"
    },
    "mode": {
      "description": "apply (default): delete as you. commit is not available yet",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Backend name as list_serving_backends shows it (kserve, kserve-<cluster>, ollama, ...); required unless kind is given",
      "type": "string"
    }
  },
  "type": "object"
}
```

## `replace_model_key`

```text
Replace the key used by one model.

Enter the new key on credential-api, then repeat the same request. baseUrl moves an installation model to another endpoint in the same write. The model uses a new Secret. Other models that reference the previous Secret keep using it. Commit proposes the encrypted Secret and updated ModelConfig together.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "baseUrl": {
      "description": "New address of an installation model's custom endpoint, changed together with the key. Empty returns to the provider's own. Omit to keep the address",
      "type": "string"
    },
    "branch": {
      "description": "mode commit: the base branch of repository",
      "type": "string"
    },
    "dryRun": {
      "description": "Check the change without writing",
      "type": "boolean"
    },
    "etag": {
      "description": "The etag get_model or list_models answered: refused (conflict) when the model changed since; read it again with get_model",
      "type": "string"
    },
    "mode": {
      "default": "apply",
      "description": "Apply directly or propose the change in Git",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Name of the existing ModelConfig whose key to replace",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Its ModelConfigs; without it, the platform's.",
      "type": "string"
    },
    "path": {
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under <path>/model-manager/",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    },
    "repository": {
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found",
      "type": "string"
    },
    "requestId": {
      "description": "Request ID for the key entry form. Repeat the same ID after saving the key",
      "maxLength": 128,
      "type": "string"
    }
  },
  "required": [
    "name",
    "requestId"
  ],
  "type": "object"
}
```

## `search_model_catalog`

```text
Search the model hub (kserve: Hugging Face Hub) by free text; each hit with gated and private flags and its presets.

Run check_model_fit before downloading.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend whose hub to search, as list_serving_backends names it; optional with one backend",
      "type": "string"
    },
    "limit": {
      "description": "Maximum results (default 20, max 50)",
      "format": "int64",
      "type": "integer"
    },
    "query": {
      "description": "Search text",
      "type": "string"
    }
  },
  "required": [
    "query"
  ],
  "type": "object"
}
```

## `search_models`

```text
Deprecated: call search_model_catalog instead; model-manager 3.0 removes this name.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend whose hub to search, as list_serving_backends names it; optional with one backend",
      "type": "string"
    },
    "limit": {
      "description": "Maximum results (default 20, max 50)",
      "format": "int64",
      "type": "integer"
    },
    "query": {
      "description": "Search text",
      "type": "string"
    }
  },
  "required": [
    "query"
  ],
  "type": "object"
}
```

## `serve_model`

```text
Start serving a model. Depending on the backend, load it into memory or deploy it from a serving preset.

kserve: refused with unavailable, nothing created, without the llm-d control plane, and refused before anything is created where no node (or GPU pool size) can host the preset. With auto-wiring enabled, a serving job follows the deployment to readiness and refreshes the ModelConfig. A preset served already answers alreadyServing and servingNodes; placement copies on more nodes adds copies there, another node is conflict. mode commit is kserve only.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend holding the model; without it the model is resolved across backends, as list_serving_backends names it; optional with one backend",
      "type": "string"
    },
    "branch": {
      "description": "mode commit: the base branch of repository",
      "type": "string"
    },
    "dryRun": {
      "description": "Write nothing; return the plan: the fit verdict, the serving object it would create or where it serves already, and the ModelConfig it would wire",
      "type": "boolean"
    },
    "keepAlive": {
      "description": "Keep the model loaded this long after the last request: ollama a duration (10m) or -1 forever; lemonade only -1 (pins it); lmstudio ignores it",
      "type": "string"
    },
    "mode": {
      "description": "apply (default): write live as you (gitops_owned where Flux applies it from git). commit: open a pull request as you in its GitOps repository",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "model": {
      "description": "Model reference (required unless preset is given)",
      "type": "string"
    },
    "node": {
      "description": "kserve: pin the workload to this node",
      "type": "string"
    },
    "nodes": {
      "description": "kserve: split, the nodes in rank order, the first serving the API (default: the first fast link hosting the model); copies, one copy on each",
      "items": {
        "type": "string"
      },
      "type": [
        "array",
        "null"
      ]
    },
    "path": {
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under <path>/model-manager/",
      "type": "string"
    },
    "placement": {
      "description": "kserve: copies (default: one per node in nodes, else on node or the fit check's pick) or split: one model across one fast link's nodes",
      "enum": [
        "copies",
        "split"
      ],
      "type": "string"
    },
    "preset": {
      "description": "kserve: serving preset to compose the LLMInferenceService from; default: the single preset serving the model",
      "type": "string"
    },
    "repository": {
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found (remote kserve: serving object only)",
      "type": "string"
    },
    "tracing": {
      "description": "kserve: export the served model's traces under the caller's trace (default false: costs throughput); switching on a served preset answers conflict",
      "type": "boolean"
    }
  },
  "type": "object"
}
```

## `set_default_model`

```text
Select the default model for the installation or an organization.

Selects an existing ModelConfig and clears any other default marks in that namespace. Commit proposes the changes together in one GitOps source. Change Helm-owned defaults in Helm values.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "branch": {
      "description": "mode commit: the base branch of repository",
      "type": "string"
    },
    "dryRun": {
      "description": "Check the change without writing",
      "type": "boolean"
    },
    "etag": {
      "description": "The etag get_model or list_models answered: refused (conflict) when the model changed since; read it again with get_model",
      "type": "string"
    },
    "mode": {
      "default": "apply",
      "description": "Apply directly or propose the change in Git",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Name of the existing ModelConfig to select",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Its ModelConfigs; without it, the platform's.",
      "type": "string"
    },
    "path": {
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under <path>/model-manager/",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    },
    "repository": {
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found",
      "type": "string"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `stop_download`

```text
Deprecated: call stop_model_download instead; model-manager 3.0 removes this name.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend running the download, as list_backends names it; optional with one backend",
      "type": "string"
    },
    "dryRun": {
      "description": "Write nothing; return the plan: the download Job it would delete, with the cluster checking your delete permission",
      "type": "boolean"
    },
    "model": {
      "description": "Repository (owner/name[:revision]) or preset name, as pull_model took it",
      "type": "string"
    },
    "node": {
      "description": "Only the download to this node's cache; required when the model downloads to several",
      "type": "string"
    },
    "preset": {
      "description": "Only the download for this preset",
      "type": "string"
    },
    "uid": {
      "description": "Stop only the download Job with this uid (a job's object.uid)",
      "type": "string"
    }
  },
  "required": [
    "model"
  ],
  "type": "object"
}
```

## `stop_model_download`

```text
Stop a running kserve download for everyone: delete its download Job as you.

Every job observing the download fails with download stopped; cancel_job only detaches your own job. Your Kubernetes RBAC decides (delete on batch/jobs in the serving namespace); without downstream OAuth it answers unsupported. Partial files stay in the cache for the next download_model.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend running the download, as list_serving_backends names it; optional with one backend",
      "type": "string"
    },
    "downloadJobUid": {
      "description": "Stop only this download, as get_job reports it (object.uid): never one started again under the same name",
      "type": "string"
    },
    "dryRun": {
      "description": "Write nothing; return the plan: the download Job it would delete, with the cluster checking your delete permission",
      "type": "boolean"
    },
    "model": {
      "description": "Repository (owner/name[:revision]) or preset name, as download_model took it",
      "type": "string"
    },
    "node": {
      "description": "Only the download to this node's cache; required when the model downloads to several",
      "type": "string"
    },
    "preset": {
      "description": "Only the download for this preset",
      "type": "string"
    }
  },
  "required": [
    "model"
  ],
  "type": "object"
}
```

## `stop_serving_model`

```text
Unload a model from memory, or on kserve stop serving it and unwire its ModelConfig; the download stays.

On kserve only a ModelConfig this model-manager created is unwired; any other is named in modelConfigLeft. next says what list_served_models shows meanwhile. mode commit is kserve only.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend holding the model; without it the model is resolved across backends, as list_serving_backends names it; optional with one backend",
      "type": "string"
    },
    "branch": {
      "description": "mode commit: the base branch of repository",
      "type": "string"
    },
    "dryRun": {
      "description": "Write nothing; return the plan: on kserve the serving objects it would delete and the ModelConfig to unwire, elsewhere whether it is loaded",
      "type": "boolean"
    },
    "mode": {
      "description": "apply (default): write live as you (gitops_owned where Flux applies it from git). commit: open a pull request as you in its GitOps repository",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "model": {
      "description": "Model reference",
      "type": "string"
    },
    "path": {
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under <path>/model-manager/",
      "type": "string"
    },
    "repository": {
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found (remote kserve: serving object only)",
      "type": "string"
    }
  },
  "required": [
    "model"
  ],
  "type": "object"
}
```

## `unload_model`

```text
Deprecated: call stop_serving_model instead; model-manager 3.0 removes this name.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend holding the model; without it the model is resolved across backends, as list_serving_backends names it; optional with one backend",
      "type": "string"
    },
    "branch": {
      "description": "mode commit: the base branch of repository",
      "type": "string"
    },
    "dryRun": {
      "description": "Write nothing; return the plan: on kserve the serving objects it would delete and the ModelConfig to unwire, elsewhere whether it is loaded",
      "type": "boolean"
    },
    "mode": {
      "description": "apply (default): write live as you (gitops_owned where Flux applies it from git). commit: open a pull request as you in its GitOps repository",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "model": {
      "description": "Model reference",
      "type": "string"
    },
    "path": {
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under <path>/model-manager/",
      "type": "string"
    },
    "repository": {
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found (remote kserve: serving object only)",
      "type": "string"
    }
  },
  "required": [
    "model"
  ],
  "type": "object"
}
```

## `unwire_model`

```text
Delete the kagent ModelConfig model-manager created for a model, and its placeholder Secret; the model stays.

Also removes a leftover without an instance label (written before model-manager recorded its creator) once no Agent, AgentTemplate or Harness references it; referenced, it answers conflict naming them. A ModelConfig Flux applies from git is never deleted live: gitops_owned names the Flux object.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "backend": {
      "description": "Backend the ModelConfig belongs to, as list_serving_backends names it; else found among the wired ones (conflict when ambiguous)",
      "type": "string"
    },
    "branch": {
      "description": "mode commit: the base branch of repository",
      "type": "string"
    },
    "dryRun": {
      "description": "Write nothing; return the plan: the ModelConfig and Secret it would delete and the Flux object applying the ModelConfig from git",
      "type": "boolean"
    },
    "mode": {
      "description": "apply (default): write live as you (gitops_owned where Flux applies it from git). commit: open a pull request as you in its GitOps repository",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "model": {
      "description": "Model reference",
      "type": "string"
    },
    "path": {
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under <path>/model-manager/",
      "type": "string"
    },
    "repository": {
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found (remote kserve: serving object only)",
      "type": "string"
    }
  },
  "required": [
    "model"
  ],
  "type": "object"
}
```

## `update_model`

```text
Change a model's provider model ID, display name, settings, Vertex AI location, or existing credential reference.

Omitted properties keep their current values. A model with a key changes its baseUrl through replace_model_key. A Vertex AI location cannot be empty, and the Google project ID stays: create a model for another project. Commit changes the manifest in Git. Models owned by Helm are edited through Helm values.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "baseUrl": {
      "description": "Custom endpoint of an installation model (OpenAI, Anthropic, Ollama). Empty removes it. With a stored key, change it through replace_model_key",
      "type": "string"
    },
    "branch": {
      "description": "mode commit: the base branch of repository",
      "type": "string"
    },
    "cacheTTL": {
      "description": "Prompt cache lifetime. Empty removes the override",
      "type": "string"
    },
    "credential": {
      "additionalProperties": false,
      "description": "Existing Secret reference. Omit to keep the current reference on update",
      "properties": {
        "key": {
          "description": "Key in the existing Secret",
          "type": "string"
        },
        "name": {
          "description": "Name of an existing credential Secret in the model's namespace",
          "type": "string"
        }
      },
      "required": [
        "name",
        "key"
      ],
      "type": "object"
    },
    "displayName": {
      "description": "Display name, trimmed. Empty or blank removes it",
      "type": "string"
    },
    "dryRun": {
      "description": "Check the change without writing",
      "type": "boolean"
    },
    "etag": {
      "description": "The etag get_model or list_models answered: refused (conflict) when the model changed since; read it again with get_model",
      "type": "string"
    },
    "location": {
      "description": "Vertex AI only: a region such as europe-west1, the us or eu multi-region, or global, with no guarantee of where requests run. Checked for syntax only",
      "type": "string"
    },
    "maxTokens": {
      "description": "Maximum output tokens. Zero uses the provider default",
      "format": "int64",
      "minimum": 0,
      "type": "integer"
    },
    "mode": {
      "default": "apply",
      "description": "Apply directly or propose the change in Git",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "model": {
      "description": "Provider's model identifier",
      "type": "string"
    },
    "name": {
      "description": "Name of the model agents call",
      "type": "string"
    },
    "noCredential": {
      "description": "The endpoint takes no key: an installation model of Ollama, or of OpenAI with a baseUrl. Removes the reference to a stored key",
      "type": "boolean"
    },
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Its ModelConfigs; without it, the platform's.",
      "type": "string"
    },
    "path": {
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under <path>/model-manager/",
      "type": "string"
    },
    "promptCaching": {
      "description": "Enable prompt caching on a provider that supports it",
      "type": "boolean"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    },
    "repository": {
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found",
      "type": "string"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `wire_model`

```text
Create or refresh the kagent ModelConfig for a downloaded model so agents can use it.

The backend decides how the ModelConfig authenticates (a kserve model on the models Gateway forwards the caller's token, a keyless in-cluster endpoint gets kagent's placeholder key) unless apiKeyPassthrough or apiKeySecret says otherwise; the two are mutually exclusive. A ModelConfig Flux applies from git is never written live: gitops_owned names the Flux object.
```

```json
{
  "additionalProperties": false,
  "properties": {
    "apiKeyPassthrough": {
      "description": "Forward the Bearer token of the agent's request as the API key, for an endpoint that admits the person's token (the models Gateway); no Secret",
      "type": "boolean"
    },
    "apiKeySecret": {
      "description": "Name of an existing Secret in the kagent namespace holding a static API key the endpoint checks; model-manager never creates or deletes it",
      "type": "string"
    },
    "apiKeySecretKey": {
      "description": "Key within apiKeySecret holding the API key (default OPENAI_API_KEY)",
      "type": "string"
    },
    "backend": {
      "description": "Backend holding the model; without it the model is resolved across backends, as list_serving_backends names it; optional with one backend",
      "type": "string"
    },
    "branch": {
      "description": "mode commit: the base branch of repository",
      "type": "string"
    },
    "dryRun": {
      "description": "Write nothing; return the plan: the manifests, the Flux object applying the ModelConfig from git, another owner's ModelConfig wiring it",
      "type": "boolean"
    },
    "mode": {
      "description": "apply (default): write live as you (gitops_owned where Flux applies it from git). commit: open a pull request as you in its GitOps repository",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "model": {
      "description": "Model reference or the KServe preset name of the serving endpoint",
      "type": "string"
    },
    "path": {
      "description": "mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under <path>/model-manager/",
      "type": "string"
    },
    "repository": {
      "description": "mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found (remote kserve: serving object only)",
      "type": "string"
    }
  },
  "required": [
    "model"
  ],
  "type": "object"
}
```
