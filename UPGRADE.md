# Upgrade notes

What an operator has to do or decide when upgrading, newest first. The
release notes on GitHub list every change; this file covers the actions.

A section is headed with the version that ships it (`## 1.26.0 - <title>`).
A pull request that adds notes heads them `## Next - <title>`; the release
renames each `Next` to its version.

## Next - Model images in a private registry

`check_model_fit` reads a model image from a registry with a private CA or
basic auth once the chart values name the Secrets, both in the release
namespace. Without them nothing changes: the registry is read anonymously, on
the public certificate authorities.

```yaml
kserve:
  modelImages:
    registryConfig:
      secretName: registry-pull   # kubernetes.io/dockerconfigjson
      caSecretName: registry-ca   # key ca.crt
```

See [docs/backends.md](docs/backends.md#model-images-in-a-private-registry).

## Next - Shared error codes

The error codes that servers share now come from
[mcp-toolkit](https://github.com/giantswarm/mcp-toolkit/blob/main/docs/problems.md).
These answers change, on REST and in the code an MCP tool error starts with:

| Failure | Before | Now |
|---|---|---|
| GitHub refuses a commit with a 403: the App or the person lacks the permission | 403 `auth_required` | 403 `forbidden` |
| A commit from a caller without a verified platform identity | 403 `auth_required` | 403 `forbidden` |
| A commit to a repository the GitHub App is not installed on | 412 `repository_unavailable` | 409 `conflict` |

REST clients switch on `code`, not on `type`: `type` is now `about:blank` when
the status says it all, with the status text as `title`. `grant_required`,
`auth_required` and `gitops_owned` point to mcp-toolkit's documentation, and
only `no_backend` and `does_not_fit` stay in [docs/errors.md](docs/errors.md).

## Next - OAuth storage in `oauth.storage`

The chart uses helm-mcp-lib 0.14.0, where the OAuth state store, with the
people's GitHub grants, has its own block. Move a storage block you set:

| Old | New |
|---|---|
| `oauth.authorizationServer.storage` | `oauth.storage` |

The old key is still read while `oauth.storage` is unset; setting both fails
to render. With `type: memory` every restart loses the people's GitHub grants
and asks them to connect GitHub again: use `valkey` to keep them.

## Next - deleting model configuration and downloaded weights

`delete_model` removes the addressed ModelConfig, without deleting downloaded
weights or credential Secrets. Use `delete_downloaded_model` for cached
weights. The REST routes are `DELETE /api/v1/model-configs/{name}` and
`DELETE /api/v1/models/{name}` respectively. The weights route takes the
`deleteModelConfig` query parameter in place of `unwire`.

## 2.0.0 - one schema and one refusal on both transports

Tools state the input and output schemas huma generates for the REST
document, and huma validates their arguments. An argument the schema refuses
now answers `invalid_request: validation failed: arguments.<member>: <why>`,
where it answered mcp-go's `input schema validation failed: ...` without a
code. `delete_model`'s schema now states `unwire` defaults to true.

Error messages no longer repeat their code: `unsupported: load on ollama`, not
`unsupported: operation not supported: load on ollama`, and `invalid_request:
model is required`. A missing object says what is missing:
`remove_backend` on an unknown backend answers `not_found: no <name> backend
document in <namespace>`, where it began `model not found:`. REST `detail`
changes the same way. Codes and statuses are unchanged: clients that switch on
the code need nothing.

## 2.0.0 - REST errors and the generated contract

REST errors are plain RFC 9457 problems. The nested `error` object is gone; its
members move to the top level:

| Before | Now |
|---|---|
| `error.code` | `code`, and `type` names it: `https://github.com/giantswarm/model-manager/blob/main/docs/errors.md#<code>` |
| `error.message` | `detail` (it held the same text) |
| `error.apps` | `apps` |
| `error.pullRequests` | `pullRequests` |

Clients switch on `code` (or the last segment of `type`). The codes and their
statuses are unchanged and listed in [docs/errors.md](docs/errors.md).
`title` is now the problem type's summary (`Provider App grant required`),
not the HTTP status text.

`api/openapi.yaml`, served at `/api/v1/openapi.yaml`, is now generated from
the operations and kept current by a test. It names every schema after its Go
type (`BackendResponse`, `ModelView`, ...), states the problem as `Problem`,
and gives each operation `x-mcp-tool` and the tool's description. It declares
the `bearer` security scheme (optional, for installations with OAuth off) and
the 401 every operation can answer, with its `WWW-Authenticate` challenge, and
lists the probes `/healthz`, `/readyz` and `/backendz` without security.

## 2.0.0 - REST writes from the tools' types

The write routes and tools now share one input and one output type per
operation. Both transports take the same members and answer the same body.

Every write answer carries `dryRun`, and `mode` where the operation can
commit (load, unload, wire, unwire). Plans move under `plan`:

| Answer | Before | Now |
|---|---|---|
| A dry run of pull, load, unload, delete, wire or unwire | the plan's members at the top level | `{"dryRun": true, ..., "plan": {...}}` |
| Mode commit (load, unload, wire, unwire) | the plan's members, `commit` and `next` at the top level | `plan`, `commit` and `next` beside `dryRun` and `mode` |
| `load_model`, `POST /api/v1/models/load` | the loaded model at the top level | the loaded model under `result`, with `backend` and `model` (the reference) beside it, as every model write answers them |
| `unwire_model` with nothing wired | `"modelConfig": null` | no `modelConfig`; `removed` is false |
| `stop_download` applied | no `dryRun` | `"dryRun": false` |

Apply answers keep their members otherwise. `cancel_job` still answers the
job, now with `dryRun`; the dry runs of `stop_download`, `add_backend` and
`remove_backend` keep their members too. `unload_model` over MCP now names `modelConfigLeft`,
as REST did. `add_backend` and `remove_backend` refuse mode `commit` with 501
`unsupported`, like `pull_model` and `delete_model`, where they answered 400
`invalid_request`.

REST clients, such as the portal backend, must also change:

- The write routes take `dryRun` and `mode` (and `repository`, `branch`,
  `path` for mode commit) like the tools. Before, REST ignored them and always
  applied.
- `DELETE /api/v1/models/{name}` takes the model reference as one URL-encoded
  path segment, like `GET`. `dryRun` and `mode` are query parameters there and
  on `DELETE /api/v1/jobs/{id}`.
- Each write body accepts only its tool's arguments. Any other member, or a
  missing required one such as `model`, is refused with 422 `invalid_request`.
- New routes: `POST /api/v1/backends` (`add_backend`) and
  `DELETE /api/v1/backends/{name}` (`remove_backend`).

## 2.0.0 - REST reads from the tools' types

The REST read routes now take the same inputs and answer the same bodies as
the MCP tools. REST clients, such as the portal backend, must change:

- `GET /api/v1/models/{name}` takes the model reference as one URL-encoded
  path segment: `hf.co%2Forg%2Frepo:Q4_K_M`, not `hf.co/org/repo:Q4_K_M`.
  Unencoded slashes answer 404 (405 where a write route matches).
- `POST /api/v1/models/fit-check` accepts only `model`, `backend`, `preset`,
  `node`, `placement` and `nodes`. Any other member is refused with 422.
- A parameter or body that does not match its schema answers 422 with code
  `invalid_request`, where it answered 400 before. This includes
  `GET /api/v1/search` without `q` and a `limit` that is not an integer. The
  problem's `errors` member names each location. A body that is not JSON
  still answers 400.
- New route: `GET /api/v1/info`, the same answer as `get_info`.
- `GET /api/v1/backends` now also lists refused backend documents under
  `invalid`, as `list_backends` does.

MCP tools now validate their arguments against the input schema, and their
results against the output schema. An unknown or mistyped argument is
refused before the tool runs, with a tool error that names it (SEP-1303)
instead of an `invalid_request:` message. Results carry `structuredContent`
beside the JSON text.

## 2.0.0 - REST guard and error statuses

The REST API (`/api/v1`) now gets the same Host and Origin checks as the MCP
endpoint. A browser request from an origin not listed in `mcp.allowedOrigins`
is refused with 403, and with `mcp.allowedHosts` set, so is a request whose
Host is not listed. Server-side callers that send no `Origin` header, such as
the portal backend, are not affected. If a browser application calls the
REST API directly, add its origin to `mcp.allowedOrigins`.

Error statuses that clients may switch on have changed:

| Failure | Before | Now |
|---|---|---|
| The Kubernetes API rejects the caller's token (`--downstream-oauth`) | 401 `auth_required` | 401 `invalid_token`, with mcp-oauth's `WWW-Authenticate` challenge |
| The Kubernetes API rejects model-manager's ServiceAccount | 401 `auth_required` | 502 `backend_error` |
| A commit has no usable GitHub authorization | 401 `auth_required` | 403 `auth_required` |

## 2.0.0 - Shared chart values

The chart uses helm-mcp-lib v0.5.0. Regenerate installation values before upgrading;
unknown and removed keys fail schema validation. agent-platform supplies the new
layout and network rules for its managed releases.

| Removed value | Replacement |
|---|---|
| `oauth.baseURL` | `oauth.authorizationServer.issuer` |
| `oauth.authorizationServer.upstream`, the 1.x layout name | `oauth.authorizationServer.openIDProvider`, with the same keys |
| `oauth.provider` | `oauth.authorizationServer.openIDProvider.type` |
| `oauth.dex`, `oauth.google` | `oauth.authorizationServer.openIDProvider`, including client and CA Secret references |
| `oauth.existingSecret` | `oauth.authorizationServer.openIDProvider.client.secretKeyRef` |
| `oauth.trustedAudiences` | `oauth.resourceServer.trustedIssuers[].audiences`; the derived entry uses the client ID at the OpenID Provider and `global.identity.kubernetes.audiences` |
| `oauth.sso` | `oauth.resourceServer.trustedIssuers`, including `allowPrivateIPJWKSHosts` |
| `oauth.allowPublicClientRegistration` | `oauth.authorizationServer.dynamicClientRegistration`; client ID metadata documents remain enabled |
| `oauth.downstream` | Kubernetes requests use the caller's credentials whenever `oauth.enabled` |
| `mcp.enabled` | MCP is always enabled; `mcp.path` sets its endpoint |
| `serviceMonitor` | `observability.metrics.serviceMonitor` |
| `networkPolicy.ingressNamespaces`, `metricsNamespaces`, `gatewayPeers`, `metricsPeers`, `egressCIDRs`, `allowKubeAPI` | Native rules in `networkPolicy.ingress` / `egress` or `ciliumNetworkPolicy.ingress` / `egress` |
| `tmpVolume` | The library mounts an emptyDir at `/tmp`; use `volumes` and `volumeMounts` for a custom mount |

`image`, `service`, `resources` and the probes now use the library's schemas and
defaults. Image repositories use `image.repository` in place of `image.name`.
The library sets `GOMEMLIMIT` and `GOGC` from `resources` and `goSettings`.
OAuth files use one projected volume under `/etc/mcp-oauth/`. Dynamic client
registration defaults off; configure it explicitly if required.

The chart requires Helm 3.18.5 or later for strict validation of the bundled
schema. CiliumNetworkPolicy is enabled by default and requires the Cilium CRD.
Its egress allows DNS and the Kubernetes API only. Add native rules for the
identity provider, serving backends, Hugging Face, GitHub, token exchange and
the OTLP collector as needed. On another CNI, set
`ciliumNetworkPolicy.enabled: false` and `networkPolicy.enabled: true`, then
supply the equivalent Kubernetes egress rules. Disabling only
`networkPolicy.enabled` does not disable CiliumNetworkPolicy.

OAuth off is for local development. With OAuth on, the ServiceAccount keeps only
backend ConfigMap reads; request writes require the person's permissions. Shared
backend configuration is not tenant isolation (giantswarm/giantswarm#39787).
REST removal is tracked separately in giantswarm/model-manager#488 and must land
before stable 2.0 promotion.

## 2.0.0 — Flux provenance on a remote kserve target

- **`organization` on remote kserve documents.** Mode commit on a remote
  target now confirms the serving object's Flux provenance through the
  target's kubeconfig Secret, `<cluster>-kubeconfig` in `org-<organization>`.
  A remote kserve document without `spec.kserve.target.organization` finds no
  commit target on the cluster: `load_model` and `unload_model` in mode commit
  answer `invalid_request` unless the call names `repository`, `branch` and
  `path`. Set `organization` on such documents.
- **The Flux objects that apply to the target.** Only a Kustomization in
  `org-<organization>` that applies through that Secret
  (`spec.kubeConfig.secretRef`) and lists the object or its Namespace gives a
  target, and a HelmRelease that renders the serving namespace must apply
  through that Secret too. A fleet that applies to the cluster through another
  Secret finds none: the call needs `repository`, `branch` and `path`.
- **Live writes on a remote target.** `list_loaded_models`, `unload_model` in
  mode apply and a load that adds copies hold the serving object's
  Kustomization labels to the same Kustomization: one that applies through
  that Secret and lists the object is reported as its owner, `unload_model`
  answers `gitops_owned`, and a load that adds copies answers `conflict`. A
  Kustomization on the target itself still counts. Without `organization`, an
  object with Kustomization labels that the target's own Flux does not
  confirm is reported `unconfirmed` and is not unloaded live: set
  `organization`.
- **Reading those Kustomizations.** These calls read a Kustomization in
  `org-<organization>` that the serving object's labels name on
  model-manager's own cluster, as the caller. A caller who may not `get`
  Kustomizations there gets `forbidden` from them, unless a Kustomization on
  the target itself confirms the owner.

## 1.26.0 — allowed hosts and trusted origins

- **Browser and proxy access.** `/mcp` refuses cross-origin browser requests and,
  on a loopback listener, a foreign `Host`. A proxy in the same pod that keeps the
  public host needs `mcp.allowedHosts`; a web application on another origin
  needs `mcp.allowedOrigins`. Unset, nothing changes.
- **Tool approval on the muster MCPServer.** The chart renders
  `muster.mcpServer.approval` as `spec.approval`, every tool `Allow`, the same
  effect as before. Set `muster.mcpServer.approval: null` to render none; `{}`
  does not clear it, Helm merges it into the default.

## 1.25.0 — chart values on mcp-oauth's layout

The chart takes mcp-oauth's value names for MCP servers (`oauth.resourceServer`,
`oauth.authorizationServer`). The old names keep working, deprecated, throughout
1.x (since 1.25.2); an installation that sets only old names renders the same
issuer, client, CA and audiences. The install notes list each old name a
release sets. The flags and variables the chart sets have the same mapping; see
[the OAuth configuration guide](docs/sdk-upgrade.md#oauth-configuration).

| Old | New |
|---|---|
| `oauth.baseURL` | `oauth.authorizationServer.issuer` |
| `oauth.provider` | `oauth.authorizationServer.upstream.type` |
| `oauth.dex.issuerURL` | `oauth.authorizationServer.upstream.issuer` |
| `oauth.dex.clientID`, `oauth.google.clientID` | `oauth.authorizationServer.upstream.client.id` |
| `oauth.dex.clientSecret`, `oauth.google.clientSecret`, `oauth.existingSecret` | `oauth.authorizationServer.upstream.client.secretKeyRef` |
| `oauth.dex.caSecret` | `oauth.authorizationServer.upstream.certificateAuthority.secretKeyRef` |
| `oauth.trustedAudiences` | the `audiences` of an `oauth.resourceServer.trustedIssuers` entry |
| `oauth.sso.allowPrivateIPJWKSHosts` | the `allowPrivateIPJWKSHosts` of an `oauth.resourceServer.trustedIssuers` entry |
| `oauth.allowPublicClientRegistration` | nothing: MCP clients register with client ID metadata documents |
| `oauth.dex.allowPrivateURLs`, `oauth.sso.allowPrivateIPs` | nothing: they have no effect |

- **Trusted issuers and a private Dex.** The entry the chart builds for Dex
  lists the issuer host in `allowPrivateIPJWKSHosts`. An entry you write in
  `oauth.resourceServer.trustedIssuers` is used as written: list a private JWKS
  host in it, or every forwarded token is refused with 401.
- **No authorization server of its own.** With
  `oauth.authorizationServer.enabled: false` the chart needs a trusted issuer and
  `oauth.resourceServer.authorizationServers`, and fails to render without them.
  `oauth.authorizationServer.issuer` stays set: it is the server's public URL.
- **Binary configuration.** Outside the chart, set
  `OAUTH_INITIAL_ACCESS_TOKEN_FILE` instead of
  `OAUTH_REGISTRATION_ACCESS_TOKEN_FILE`; the old name is a deprecated fallback.

## 1.24.0 — OAuth through `OAUTH_*` variables

Nothing to do for chart users. Outside the chart, model-manager reads
mcp-oauth's `OAUTH_*` variables. The earlier flags and variables
(`--oauth-base-url`, `--oauth-provider`, `--dex-*`, `--google-*`, and their
`MODEL_MANAGER_OAUTH_*`, `DEX_*`, `GOOGLE_*` and `SSO_*` variables) keep
working throughout 1.x, log a warning naming the replacement, and lose to an
`OAUTH_*` variable. `OAUTH_PROVIDER=github` is refused at startup.

## 1.23.0 — network policy on, private tasks, limits

- **NetworkPolicy is on by default.** API ingress allows Muster and agentgateway
  pods in the same namespace; metrics ingress allows kube-system Alloy pods
  labelled `app.kubernetes.io/instance=alloy-metrics`. Another data plane or
  collector goes in `networkPolicy.gatewayPeers` or
  `networkPolicy.metricsPeers`. A backend on a port other than 443 and 6443,
  such as an Ollama, Lemonade or LM Studio endpoint, needs its address in
  `networkPolicy.egressCIDRs`.
- **Limits.** Tool calls stop after 30 seconds and return at most 128 KiB; set
  `MODEL_MANAGER_TOOL_TIMEOUT` and `MODEL_MANAGER_MAX_RESPONSE_BYTES` to change
  them. REST requests above 1 MiB get 413.
- **Shutdown.** The process takes up to 25 seconds to stop. Keep the pod's
  termination grace period above it.

See [the MCP policy and access upgrade guide](docs/sdk-upgrade.md) for
recovery.

## 1.22.0 — private JWKS hosts

`oauth.sso.allowPrivateIPs` has no effect: the issuer host of the configured
Dex may resolve to a private address without it. A JWKS on another private
host goes in `oauth.sso.allowPrivateIPJWKSHosts`. A token exchange endpoint
given as a private IP address is refused; use a hostname.

## 1.21.0 — GitHub App pin removed

Remove `github.authorizationServer`: the values schema refuses it.
`github.enabled` needs `github.tokenExchange.tokenEndpoint`, or the chart fails
to render.

## 1.20.2 — obsolete private-URL settings

`oauth.dex.allowPrivateURLs: true` fails chart rendering and startup in 1.20.2
only; 1.20.3 accepts it again as a no-op that logs a warning. Remove it. A Dex
on a private address needs no setting.
