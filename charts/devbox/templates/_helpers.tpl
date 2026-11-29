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
{{- if and .Values.loopCSI.enabled .Values.loopCSI.snapshotClass.create -}}
{{- range .Values.loopCSI.storageClasses -}}
{{- if not (hasKey $.Values.defaults.snapshotClassByStorageClass .name) -}}
{{- $pairs = append $pairs (printf "%s=%s" .name $.Values.loopCSI.snapshotClass.name) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- join "," $pairs -}}
{{- end }}
