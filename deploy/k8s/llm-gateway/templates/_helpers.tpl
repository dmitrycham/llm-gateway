{{/* Release-scoped base name: "llm-gateway" when the release has the chart's name.
52 = the 63-character Kubernetes name limit minus the longest suffix the templates add
("-ai-service" and "-migrations", 11 characters each). */}}
{{- define "llm-gateway.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 52 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 52 | trimSuffix "-" -}}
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

{{/*
Worker shutdown budget: a claim in flight (10s), the running job (shutdownTimeoutSeconds), its
cancellation (10s) and the write of its end (10s; DB_TIMEOUT_S in ai_service/worker/runner.py),
plus 5s margin: 55s with the default, as stop_grace_period in compose.yaml. The budget is for
a database that answers; if its queries hang, the pod may be killed and the reaper takes the job.
*/}}
{{- define "llm-gateway.aiWorkerGracePeriodSeconds" -}}
{{- $s := int .Values.aiWorker.shutdownTimeoutSeconds -}}
{{- if lt $s 0 -}}
{{- fail "aiWorker.shutdownTimeoutSeconds must be 0 or more" -}}
{{- end -}}
{{- add 10 $s 10 10 5 -}}
{{- end -}}

{{/* Database TLS. CNPG signs its server certificate with its own CA (Secret <cluster>-ca),
and the default certificate names <cluster>-rw, so verify-full checks both the chain and the
host. Without a CA, sslmode=require encrypts but accepts any server, which could then ask for
the password in clear text. */}}
{{- define "llm-gateway.dbCaDir" -}}/etc/postgres-ca{{- end -}}

{{/* Query parameters for every database URL the chart builds. */}}
{{- define "llm-gateway.dbTlsParams" -}}
{{- printf "sslmode=%s&sslrootcert=%s/ca.crt" .Values.database.sslmode (include "llm-gateway.dbCaDir" .) -}}
{{- end -}}

{{/* Only ca.crt is mounted: the same Secret holds the CA's private key (ca.key). */}}
{{- define "llm-gateway.dbCaVolume" -}}
name: postgres-ca
secret:
  secretName: {{ required "database.caSecret is required: the CNPG cluster's CA Secret" .Values.database.caSecret }}
  items:
    - key: ca.crt
      path: ca.crt
{{- end -}}

{{- define "llm-gateway.dbCaVolumeMount" -}}
name: postgres-ca
mountPath: {{ include "llm-gateway.dbCaDir" . }}
readOnly: true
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
