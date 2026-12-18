{{- define "model-manager.githubOAuth.direct" -}}
{{- $client := .Values.github.oauth.client -}}
{{- $legacy := .Values.githubOAuth -}}
{{- if or $client.id $client.secretKeyRef.name $client.providerName -}}
{{- if and $client.providerName (ne $client.providerName "github") -}}
{{- fail "github.oauth.client.providerName must be github" -}}
{{- end -}}
{{- if or $legacy.provider $legacy.clientID $legacy.clientSecretRef.name -}}
{{- fail "configure only one of github.oauth.client and githubOAuth" -}}
{{- end -}}
{{- dict "provider" "github" "clientID" (required "github.oauth.client.id is required" $client.id) "clientSecretRef" (dict "name" (required "github.oauth.client.secretKeyRef.name is required" $client.secretKeyRef.name) "key" (required "github.oauth.client.secretKeyRef.key is required" $client.secretKeyRef.key)) | toJson -}}
{{- else -}}
{{- $legacy | toJson -}}
{{- end -}}
{{- end -}}

{{- define "model-manager.githubOAuth.exchange" -}}
{{- $exchange := .Values.github.oauth.tokenExchange -}}
{{- $legacy := .Values.github.tokenExchange -}}
{{- if compact (values $exchange) -}}
{{- $_ := required "github.oauth.tokenExchange.tokenEndpoint is required" $exchange.tokenEndpoint -}}
{{- if compact (values $legacy) -}}
{{- fail "configure only one of github.oauth.tokenExchange and github.tokenExchange" -}}
{{- end -}}
{{- $exchange | toJson -}}
{{- else -}}
{{- $legacy | toJson -}}
{{- end -}}
{{- end -}}
