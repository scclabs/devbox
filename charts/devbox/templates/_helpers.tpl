{{/* Default name of the chart, overridable via nameOverride. */}}
{{- define "devbox.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Fully qualified release-scoped name. */}}
{{- define "devbox.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/* Chart label value. */}}
{{- define "devbox.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Common labels applied to every object. */}}
{{- define "devbox.labels" -}}
helm.sh/chart: {{ include "devbox.chart" . }}
{{ include "devbox.selectorLabels" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: devbox
{{- end }}

{{/* Selector labels: immutable, so they never include the chart version. */}}
{{- define "devbox.selectorLabels" -}}
app.kubernetes.io/name: {{ include "devbox.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/* Controller manager service account name. */}}
{{- define "devbox.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (printf "%s-controller-manager" (include "devbox.fullname" .)) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/* Image reference and pull policy. */}}
{{- define "devbox.image" -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) }}
{{- end }}

{{/* Rendered "storageClass=snapshotClass,..." mapping for online commit defaults. */}}
{{- define "devbox.defaultSnapshotClasses" -}}
{{- $pairs := list -}}
{{- range $sc, $snap := .Values.defaults.snapshotClassByStorageClass -}}
{{- $pairs = append $pairs (printf "%s=%s" $sc $snap) -}}
{{- end -}}
{{- join "," $pairs -}}
{{- end }}

{{/* Rendered "resource[=runtimeClass],..." mapping for GPU/accelerator resources. */}}
{{- define "devbox.gpuResources" -}}
{{- $defaults := .Values.defaults | default dict -}}
{{- $v := $defaults.gpuResources -}}
{{- if kindIs "map" $v -}}
{{- $pairs := list -}}
{{- range $k, $rc := $v -}}
{{- if $rc -}}
{{- $pairs = append $pairs (printf "%s=%s" $k $rc) -}}
{{- else -}}
{{- $pairs = append $pairs $k -}}
{{- end -}}
{{- end -}}
{{- join "," $pairs -}}
{{- else if kindIs "slice" $v -}}
{{- join "," $v -}}
{{- else if not (kindIs "invalid" $v) -}}
{{- toString $v -}}
{{- end -}}
{{- end }}

{{/* Target namespace for namespaced resources. */}}
{{- define "devbox.namespace" -}}
{{- .Values.namespaceOverride | default .Release.Namespace -}}
{{- end }}

{{/* Listener name on the chart-managed HTTP Gateway. */}}
{{- define "devbox.httpGatewayListenerName" -}}
{{- if .Values.access.gateway.listenerName -}}
{{- .Values.access.gateway.listenerName -}}
{{- else if .Values.access.gateway.tls.enabled -}}
https
{{- else -}}
http
{{- end -}}
{{- end }}

{{/* Listener hostname on the chart-managed HTTP Gateway. */}}
{{- define "devbox.httpGatewayHostname" -}}
{{- if .Values.access.gateway.hostname -}}
{{- .Values.access.gateway.hostname -}}
{{- else if and .Values.access.gateway.tls.enabled .Values.access.domain -}}
{{- printf "*.%s" .Values.access.domain -}}
{{- end -}}
{{- end }}

{{/* TLS Secret name referenced by the chart-managed HTTP Gateway and Certificate. */}}
{{- define "devbox.httpGatewayTLSSecretName" -}}
{{- default (printf "%s-tls" .Values.access.gateway.name) .Values.access.gateway.tls.secretName -}}
{{- end }}

{{/* Effective --access-http-gateway value. */}}
{{- define "devbox.httpGatewayRef" -}}
{{- if .Values.access.httpGateway -}}
{{- .Values.access.httpGateway -}}
{{- else if .Values.access.gateway.create -}}
{{- printf "%s/%s" (include "devbox.namespace" .) .Values.access.gateway.name -}}
{{- end -}}
{{- end }}

{{/* Effective --access-http-section value. */}}
{{- define "devbox.httpSection" -}}
{{- if .Values.access.httpSection -}}
{{- .Values.access.httpSection -}}
{{- else if .Values.access.gateway.create -}}
{{- include "devbox.httpGatewayListenerName" . -}}
{{- end -}}
{{- end }}

{{/* Effective --access-scheme value. */}}
{{- define "devbox.accessScheme" -}}
{{- if .Values.access.scheme -}}
{{- .Values.access.scheme -}}
{{- else if .Values.access.gateway.create -}}
{{- if .Values.access.gateway.tls.enabled -}}https{{- else -}}http{{- end -}}
{{- else -}}
https
{{- end -}}
{{- end }}

{{/* Effective --access-public-port value. */}}
{{- define "devbox.accessPublicPort" -}}
{{- if .Values.access.publicPort -}}
{{- .Values.access.publicPort -}}
{{- else if .Values.access.gateway.create -}}
{{- .Values.access.gateway.port -}}
{{- end -}}
{{- end }}
