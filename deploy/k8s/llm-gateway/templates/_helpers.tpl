{{/* Release-scoped base name: "llm-gateway" when the release has the chart's name. */}}
{{- define "llm-gateway.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/* Selector labels; call with (dict "ctx" $ "component" "gateway"). */}}
{{- define "llm-gateway.selectorLabels" -}}
app.kubernetes.io/name: {{ .ctx.Chart.Name }}
app.kubernetes.io/instance: {{ .ctx.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "llm-gateway.labels" -}}
{{ include "llm-gateway.selectorLabels" . }}
app.kubernetes.io/version: {{ .ctx.Values.image.tag | quote }}
app.kubernetes.io/managed-by: {{ .ctx.Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .ctx.Chart.Name .ctx.Chart.Version }}
{{- end -}}

{{/* Image reference; call with (dict "ctx" $ "name" "gateway"). */}}
{{- define "llm-gateway.image" -}}
{{- /* toString after required: --set turns an all-digit commit into a number (use --set-string,
     which also keeps leading zeros), and toString of a missing value would be "<nil>". */}}
{{- $tag := required "image.tag is required: the git commit the images were built from" .ctx.Values.image.tag | toString -}}
{{- printf "%sllm-gateway-%s:%s" .ctx.Values.image.prefix .name $tag -}}
{{- end -}}

{{/*
Gateway shutdown budget, in seconds. On SIGTERM the gateway fails readiness, keeps both
listeners open for the pause (shutdownDelaySeconds), drains the public listener for
maxDeadlineSeconds + 5, closes the internal listener with /metrics (2s) and flushes traces
(5s): 5 + 60 + 5 + 2 + 5 = 77s with the defaults (services/gateway/cmd/gateway/main.go, run).
3s on top so the kubelet's SIGKILL never cuts the flush: 80s. The same values set
GATEWAY_MAX_DEADLINE and GATEWAY_SHUTDOWN_DELAY, so the grace period follows them.
*/}}
{{- define "llm-gateway.gatewayGracePeriodSeconds" -}}
{{- $g := .Values.gateway -}}
{{- if lt (int $g.shutdownDelaySeconds) 0 -}}
{{- fail "gateway.shutdownDelaySeconds must be 0 or more" -}}
{{- end -}}
{{- if lt (int $g.maxDeadlineSeconds) 1 -}}
{{- fail "gateway.maxDeadlineSeconds must be 1 or more" -}}
{{- end -}}
{{- add $g.shutdownDelaySeconds $g.maxDeadlineSeconds 5 2 5 3 -}}
{{- end -}}

{{/*
go-api shutdown budget: the preStop sleep (5s, see go-api.yaml), the drain and the trace flush
(shutdownTimeoutSeconds each, services/go-api/cmd/go-api/main.go), plus 5s margin.
*/}}
{{- define "llm-gateway.goApiGracePeriodSeconds" -}}
{{- $s := int .Values.goApi.shutdownTimeoutSeconds -}}
{{- if lt $s 1 -}}
{{- fail "goApi.shutdownTimeoutSeconds must be 1 or more" -}}
{{- end -}}
{{- add 5 $s $s 5 -}}
{{- end -}}

{{/* Pod-level hardening shared by every pod; all images run as UID 10001. */}}
{{- define "llm-gateway.podSecurityContext" -}}
runAsNonRoot: true
runAsUser: 10001
runAsGroup: 10001
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{- define "llm-gateway.containerSecurityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: [ALL]
{{- end -}}
