{{/*
The serving backends the release runs, as a JSON list: `backends` when set,
else `[backend]`. The first is the default backend.
*/}}
{{- define "model-manager.backends" -}}
{{- if .Values.backends }}{{ .Values.backends | toJson }}{{ else }}{{ list .Values.backend | toJson }}{{ end }}
{{- end }}

{{/*
Truthy when the named driver is among the release's backends.
Usage: include "model-manager.hasBackend" (dict "root" . "name" "kserve")
*/}}
{{- define "model-manager.hasBackend" -}}
{{- if has .name (include "model-manager.backends" .root | fromJsonArray) }}true{{ end }}
{{- end }}

{{/*
Serving namespace of the kserve backend (LLMInferenceServices, download Jobs,
cache); defaults to the release namespace.
*/}}
{{- define "model-manager.kserveNamespace" -}}
{{- default .Release.Namespace .Values.kserve.namespace }}
{{- end }}

{{/*
Namespace of the model-serving discovery ConfigMap; defaults to the release
namespace (where the umbrella chart publishes it).
*/}}
{{- define "model-manager.kserveDiscoveryNamespace" -}}
{{- default .Release.Namespace .Values.kserve.discovery.namespace }}
{{- end }}

{{/*
Namespace of the serving-preset ConfigMaps; defaults to the discovery namespace.
*/}}
{{- define "model-manager.kservePresetNamespace" -}}
{{- default (include "model-manager.kserveDiscoveryNamespace" .) .Values.kserve.presets.namespace }}
{{- end }}

{{/*
Labels selecting this release's cache-agent pods (kserve.inventory.mode:
daemonset) — distinct from the API pods so the Service never routes to them.
*/}}
{{- define "model-manager.cacheAgentSelectorLabels" -}}
app.kubernetes.io/name: {{ include "helm-mcp-lib.name" . }}-cache-agent
app.kubernetes.io/instance: {{ .Release.Name }}
model-manager.giantswarm.io/component: cache-agent
{{- end }}

{{/*
Cache-agent pod labels, with ownership separate from the immutable selector.
*/}}
{{- define "model-manager.cacheAgentPodLabels" -}}
{{ include "model-manager.cacheAgentSelectorLabels" . }}
helm.sh/chart: {{ include "helm-mcp-lib.chart" . | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service | quote }}
application.giantswarm.io/team: {{ index .Chart.Annotations "io.giantswarm.application.team" | quote }}
{{- end }}

{{/*
The same selector as a label-selector string (passed to the Deployment).
*/}}
{{- define "model-manager.cacheAgentSelector" -}}
model-manager.giantswarm.io/component=cache-agent,app.kubernetes.io/instance={{ .Release.Name }}
{{- end }}

{{/*
"true" when github.tokenExchange is on (tokenEndpoint set), after refusing an
incomplete or contradictory configuration: github.enabled needs the exchange,
and the exchange needs github.enabled,
Dex OAuth and muster's forwardToken (the person's ID
token is the subject token), an audience, and a client secret (existingSecret or the inline clientSecret).
*/}}
{{- define "model-manager.githubTokenExchange" -}}
{{- $tokenExchange := (include "model-manager.githubOAuth.exchange" . | fromJson) -}}
{{- $direct := (include "model-manager.githubOAuth.direct" . | fromJson) -}}
{{- if $direct.provider -}}
{{- if .Values.github.oauthClient.existingSecret -}}{{- fail "configure only one of githubOAuth and github.oauthClient" -}}{{- end -}}
{{- if ne $direct.provider "github" -}}{{- fail "githubOAuth.provider must be github" -}}{{- end -}}
{{- $oauth := include "helm-mcp-lib.oauth.values" . | fromJson -}}
{{- if not (and $oauth.enabled $oauth.authorizationServer.enabled) -}}{{- fail "githubOAuth requires the Model Manager OAuth authorization server" -}}{{- end -}}
{{- end -}}
{{- if .Values.github.oauthClient.existingSecret -}}
{{- $oauth := include "helm-mcp-lib.oauth.values" . | fromJson -}}
{{- if not (and .Values.github.enabled $oauth.enabled $oauth.authorizationServer.enabled) -}}
{{- fail "github.oauthClient.existingSecret requires github.enabled and the model-manager OAuth authorization server" -}}
{{- end -}}
{{- end -}}
{{- if $tokenExchange.tokenEndpoint -}}
{{- if not (or .Values.github.enabled .Values.github.oauth.tokenExchange.tokenEndpoint) -}}
{{- fail "github.tokenExchange.tokenEndpoint is set and github.enabled is false: set github.enabled to offer commit mode with the token exchange" -}}
{{- end -}}
{{- $oauth := include "helm-mcp-lib.oauth.values" . | fromJson -}}
{{- $openIDProviderType := $oauth.authorizationServer.openIDProvider.type | default (dig "identity" "type" "" (.Values.global | default dict)) | default "dex" -}}
{{- if not (and $oauth.enabled (eq $openIDProviderType "dex")) -}}
{{- fail "github.tokenExchange exchanges the person's Dex ID token: set oauth.enabled with the dex provider (oauth.authorizationServer.openIDProvider.type)" -}}
{{- end -}}
{{- if not $tokenExchange.audience -}}
{{- fail "github.tokenExchange.audience is required with github.tokenExchange.tokenEndpoint" -}}
{{- end -}}
{{- $auth := (include "helm-mcp-lib.musterMCPServer.values" . | fromJson).auth -}}
{{- if or (not $auth.forwardToken) $auth.authorizationServer (dig "enabled" false $auth.tokenExchange) -}}
{{- fail "github.tokenExchange needs muster.mcpServer.auth.forwardToken=true without auth.authorizationServer or enabled auth.tokenExchange: those modes suppress the forwarded ID token required by auth.providerApps" -}}
{{- end -}}
{{- if not (or $tokenExchange.existingSecret $tokenExchange.clientSecret) -}}
{{- fail "github.tokenExchange needs existingSecret (preferred) or clientSecret" -}}
{{- end -}}
true
{{- else if or $tokenExchange.audience $tokenExchange.clientID $tokenExchange.clientSecret $tokenExchange.existingSecret $tokenExchange.caSecretName -}}
{{- fail "github.tokenExchange.tokenEndpoint is required when any other github.tokenExchange value is set" -}}
{{- else if and .Values.github.enabled (not .Values.github.oauthClient.existingSecret) (not $direct.provider) -}}
{{- fail "github.enabled needs github.oauthClient.existingSecret or github.tokenExchange.tokenEndpoint" -}}
{{- end -}}
{{- end }}

{{/*
Secret with the token exchange client's client-secret (and client-id):
github.tokenExchange.existingSecret, else the chart-rendered one.
*/}}
{{- define "model-manager.githubTokenExchangeSecretName" -}}
{{- (include "model-manager.githubOAuth.exchange" . | fromJson).existingSecret | default (printf "%s-github-token-exchange" (include "helm-mcp-lib.fullname" .)) }}
{{- end }}

{{/*
model-manager's arguments, as a YAML list. Call with a dict of the root context
as root and the merged oauth, mcp and service values, and githubExchange.
*/}}
{{- define "model-manager.args" -}}
{{- $root := .root }}
- serve
- --listen=:{{ int .service.port }}
{{- /*
The backends the process runs: the list when set (each listed
driver's flags follow), else the single backend.
*/}}
{{- if $root.Values.backends }}
- --backends={{ join "," $root.Values.backends }}
{{- else if $root.Values.backend }}
- --backend={{ $root.Values.backend }}
{{- end }}
{{- if include "model-manager.hasBackend" (dict "root" $root "name" "ollama") }}
- --ollama-endpoint={{ required "ollama.endpoint is required for the ollama backend" $root.Values.ollama.endpoint }}
{{- if $root.Values.ollama.agentHost }}
- --ollama-agent-host={{ $root.Values.ollama.agentHost }}
{{- end }}
{{- if $root.Values.ollama.memoryBudgetGiB }}
- --ollama-memory-budget-gib={{ $root.Values.ollama.memoryBudgetGiB }}
{{- end }}
- --ollama-context-length={{ int64 $root.Values.ollama.contextLength }}
{{- /* false, true, or empty (a "" or a null value) for none. */}}
- --ollama-think={{ if kindIs "bool" $root.Values.ollama.think }}{{ $root.Values.ollama.think }}{{ end }}
{{- end }}
{{- if include "model-manager.hasBackend" (dict "root" $root "name" "lemonade") }}
- --lemonade-endpoint={{ required "lemonade.endpoint is required for the lemonade backend" $root.Values.lemonade.endpoint }}
{{- if $root.Values.lemonade.agentHost }}
- --lemonade-agent-host={{ $root.Values.lemonade.agentHost }}
{{- end }}
{{- end }}
{{- if include "model-manager.hasBackend" (dict "root" $root "name" "lmstudio") }}
- --lmstudio-endpoint={{ required "lmstudio.endpoint is required for the lmstudio backend" $root.Values.lmstudio.endpoint }}
{{- if $root.Values.lmstudio.agentHost }}
- --lmstudio-agent-host={{ $root.Values.lmstudio.agentHost }}
{{- end }}
{{- end }}
{{- if include "model-manager.hasBackend" (dict "root" $root "name" "kserve") }}
{{- $k := $root.Values.kserve }}
- --kserve-namespace={{ include "model-manager.kserveNamespace" $root }}
- --kserve-discovery-configmap={{ $k.discovery.configMap }}
- --kserve-discovery-namespace={{ include "model-manager.kserveDiscoveryNamespace" $root }}
{{- with $k.gpuResourceName }}
- --kserve-gpu-resource={{ . }}
{{- end }}
{{- with $k.cache.claimName }}
- --kserve-cache-claim={{ . }}
{{- end }}
{{- with $k.cache.mountPath }}
- --kserve-cache-mount-path={{ . }}
{{- end }}
{{- with $k.cache.nodes }}
- --kserve-cache-nodes={{ join "," . }}
{{- end }}
{{- with $k.cache.indexConfigMap }}
- --kserve-cache-index-configmap={{ . }}
{{- end }}
{{- with $k.presets.namespace }}
- --kserve-preset-namespace={{ . }}
{{- end }}
{{- with $k.presets.labelSelector }}
- --kserve-preset-selector={{ . }}
{{- end }}
- --kserve-hf-endpoint={{ $k.hf.endpoint }}
- --kserve-hf-timeout={{ $k.hf.timeout }}
{{- with $k.hf.tokenSecret.name }}
- --kserve-hf-token-secret={{ . }}
- --kserve-hf-token-secret-key={{ $k.hf.tokenSecret.key }}
{{- end }}
- --kserve-download-image={{ $k.download.image.registry }}/{{ $k.download.image.name }}:{{ $k.download.image.tag }}
{{- with $k.download.ignorePatterns }}
- --kserve-download-ignore-patterns={{ join "," . }}
{{- end }}
- --kserve-job-ttl={{ $k.download.jobTTL }}
- --kserve-download-stall-timeout={{ $k.download.stallTimeout }}
- --kserve-download-ephemeral-storage-request={{ $k.download.ephemeralStorage.request }}
- --kserve-download-ephemeral-storage-limit={{ $k.download.ephemeralStorage.limit }}
- --kserve-init-image={{ $k.inventory.image.registry }}/{{ $k.inventory.image.name }}:{{ $k.inventory.image.tag }}
- --kserve-inventory-ttl={{ $k.inventory.ttl }}
- --kserve-inventory-timeout={{ $k.inventory.timeout }}
- --kserve-inventory-mode={{ $k.inventory.mode }}
{{- if eq $k.inventory.mode "daemonset" }}
- --kserve-inventory-agent-selector={{ include "model-manager.cacheAgentSelector" $root }}
- --kserve-inventory-agent-port={{ $k.inventory.agent.port }}
{{- end }}
- --kserve-budget-source={{ $k.budget.source }}
- --kserve-default-overhead-gib={{ $k.budget.defaultOverheadGiB }}
- --kserve-unified-host-headroom-gib={{ $k.budget.unifiedHostHeadroomGiB }}
- --kserve-ready-timeout={{ $k.readyTimeout }}
- --kserve-scale-up-timeout={{ $k.scaleUpTimeout }}
{{- end }}
- --in-cluster=true
{{- if $root.Values.kagent.disableWiring }}
- --disable-wiring=true
{{- else }}
- --kagent-namespace={{ $root.Values.kagent.namespace }}
- --instance={{ $root.Release.Namespace }}-{{ $root.Release.Name }}
- --kagent-api-version={{ $root.Values.kagent.apiVersion }}
- --auto-wire={{ $root.Values.kagent.autoWire }}
{{- if $root.Values.kagent.modelConfigPrefix }}
- --modelconfig-prefix={{ $root.Values.kagent.modelConfigPrefix }}
{{- end }}
{{- end }}
{{- with dig "fluxNamespace" "" ($root.Values.organizations | default dict) }}
- --organizations-flux-namespace={{ . }}
{{- end }}
- --mcp-enabled=true
- --mcp-path={{ .mcp.path }}
{{- if .oauth.enabled }}
- --enable-oauth=true
- --downstream-oauth=true
{{- if .githubExchange }}
{{- with (include "model-manager.githubOAuth.exchange" $root | fromJson) }}
- --github-token-exchange-endpoint={{ .tokenEndpoint }}
- --github-token-exchange-audience={{ .audience }}
{{- with .clientID }}
- --github-token-exchange-client-id={{ . }}
{{- end }}
- --github-token-exchange-client-id-file=/etc/model-manager/github-token-exchange/client-id
- --github-token-exchange-client-secret-file=/etc/model-manager/github-token-exchange/client-secret
{{- if .caSecretName }}
- --github-token-exchange-ca-file=/etc/model-manager/github-token-exchange-ca/ca.crt
{{- end }}
{{- end }}
{{- end }}
{{- if (include "model-manager.githubOAuth.direct" $root | fromJson).provider }}
- --github-oauth-client-id={{ required "githubOAuth.clientID is required" (include "model-manager.githubOAuth.direct" $root | fromJson).clientID }}
- --github-oauth-client-secret-file=/etc/model-manager/github-oauth-client/client-secret
{{- else if $root.Values.github.oauthClient.existingSecret }}
- --github-oauth-client-id-file=/etc/model-manager/github-oauth-client/client-id
- --github-oauth-client-secret-file=/etc/model-manager/github-oauth-client/client-secret
{{- end }}
{{- if or .githubExchange $root.Values.github.enabled (include "model-manager.githubOAuth.direct" $root | fromJson).provider }}
- --github-api-url={{ $root.Values.github.apiURL }}
{{- end }}
{{- end }}
{{- if $root.Values.logging.verbose }}
- --verbose
{{- end }}
{{- end }}
