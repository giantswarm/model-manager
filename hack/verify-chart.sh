#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
export HELM_PLUGINS="${HOME}/.cache/tmp/empty-helm-plugins"
mkdir -p "$HELM_PLUGINS"
chart=helm/model-manager
context="${CHART_KUBE_CONTEXT:-render-only}"
helm template model-manager "$chart" --kube-context "$context" >/dev/null
removed_values=(unknownTopLevel oauth.baseURL oauth.provider oauth.dex oauth.google
  oauth.existingSecret oauth.trustedAudiences oauth.sso oauth.allowPublicClientRegistration
  oauth.downstream mcp.enabled serviceMonitor networkPolicy.gatewayPeers
  networkPolicy.ingressNamespaces networkPolicy.metricsPeers networkPolicy.metricsNamespaces
  networkPolicy.egressCIDRs networkPolicy.allowKubeAPI tmpVolume image.name)
for removed in "${removed_values[@]}"; do
  if helm template model-manager "$chart" --kube-context "$context" --set "$removed=true" >/dev/null 2>&1; then
    printf 'schema accepted removed or unknown key: %s\n' "$removed" >&2
    exit 1
  fi
done
for removed in oauth.dex oauth.google oauth.sso oauth.downstream oauth.authorizationServer.upstream serviceMonitor; do
  if helm template model-manager "$chart" --kube-context "$context" --set-json "$removed={}" >/dev/null 2>&1; then
    printf 'schema accepted removed object: %s\n' "$removed" >&2
    exit 1
  fi
done
for invalid in ollama.think=false kserve.unknown=true oauth.resourceServer.unknown=true; do
  if helm template model-manager "$chart" --kube-context "$context" --set-string "$invalid" >/dev/null 2>&1; then
    printf 'schema accepted invalid value: %s\n' "$invalid" >&2
    exit 1
  fi
done
jq -e '."$ref" != null and .unevaluatedProperties == false and (has("additionalProperties") | not)' "$chart/values.schema.json" >/dev/null

scratch=$(mktemp -d "${HOME}/.cache/tmp/model-manager-chart.XXXXXX")
trap 'rm -rf "$scratch"' EXIT
label_pattern='^(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?$'
for version in 0.1.0 \
  0.2.11-dev.renovate-golang-x.2026-09-22.14-54-24.h1a2b3c4 \
  0.2.11-dev.renovate-golang-x.2026-09-22.14-54-24+h1a2b3c4 \
  0.2.11-dev.renovate-golang-x.2026-09-22.14-54---.h1a2b3c4; do
  helm package "$chart" --kube-context "$context" --version "$version" -d "$scratch" >/dev/null
  labels=$(helm template model-manager "$scratch/model-manager-$version.tgz" --kube-context "$context" | sed -n 's/^ *helm\.sh\/chart: *//p' | sed 's/^"//; s/"$//' | sort -u)
  test -n "$labels"
  while IFS= read -r label; do
    if [[ ${#label} -gt 63 || ! $label =~ $label_pattern ]]; then
      printf 'invalid helm.sh/chart label for version %s: %s\n' "$version" "$label" >&2
      exit 1
    fi
  done <<<"$labels"
done
printf 'chart defaults and packaged labels render; schema rejects %s removed keys, removed objects and invalid nested values\n' "${#removed_values[@]}"
