#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
export HELM_PLUGINS="${HOME}/.cache/tmp/empty-helm-plugins"
mkdir -p "$HELM_PLUGINS"
chart=helm/model-manager
context="${CHART_KUBE_CONTEXT:-render-only}"
helm template model-manager "$chart" --kube-context "$context" >/dev/null
for removed in unknownTopLevel oauth.baseURL oauth.provider oauth.dex oauth.google oauth.existingSecret oauth.trustedAudiences oauth.sso oauth.allowPublicClientRegistration oauth.downstream mcp.enabled serviceMonitor networkPolicy.gatewayPeers tmpVolume; do
  if helm template model-manager "$chart" --kube-context "$context" --set "$removed=true" >/dev/null 2>&1; then
    printf 'schema accepted removed or unknown key: %s\n' "$removed" >&2
    exit 1
  fi
done
jq -e '."$ref" != null and .unevaluatedProperties == false and (has("additionalProperties") | not)' "$chart/values.schema.json" >/dev/null
printf 'chart defaults render; root schema rejects 15 removed or unknown keys\n'
