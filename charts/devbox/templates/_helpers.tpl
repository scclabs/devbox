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
{{- $m := (.Values.defaults | default dict).snapshotClassByStorageClass -}}
{{- if kindIs "map" $m -}}
{{- $pairs := list -}}
{{- range $sc := keys $m | sortAlpha -}}
{{- $snap := index $m $sc -}}
{{- if and $sc $snap (not (kindIs "invalid" $snap)) -}}
{{- $pairs = append $pairs (printf "%s=%s" $sc (toString $snap)) -}}
{{- end -}}
{{- end -}}
{{- join "," $pairs -}}
{{- end -}}
{{- end }}

{{/* Rendered "host=mirror,..." mapping for pull-through registry mirrors. */}}
{{- define "devbox.registryMirrors" -}}
{{- $m := (.Values.defaults | default dict).registryMirrors -}}
{{- if kindIs "map" $m -}}
{{- $pairs := list -}}
{{- range $host := keys $m | sortAlpha -}}
{{- $mirror := index $m $host -}}
{{- if and $host $mirror (not (kindIs "invalid" $mirror)) -}}
{{- $pairs = append $pairs (printf "%s=%s" $host (toString $mirror)) -}}
{{- end -}}
{{- end -}}
{{- join "," $pairs -}}
{{- end -}}
{{- end }}

{{/* Effective GOMEMLIMIT value derived from controller.goMemLimit or ~80% of resources.limits.memory. */}}
{{- define "devbox.goMemLimit" -}}
{{- $ctrl := .Values.controller | default dict -}}
{{- $explicit := trim (toString ($ctrl.goMemLimit | default "")) -}}
{{- if eq (lower $explicit) "off" -}}
{{- else if $explicit -}}
{{- $explicit -}}
{{- else -}}
{{- $mem := trim (toString ((((.Values.resources | default dict).limits | default dict).memory) | default "")) -}}
{{- if hasSuffix "Gi" $mem -}}
{{- $num := trimSuffix "Gi" $mem -}}
{{- if regexMatch "^[0-9]+(\\.[0-9]+)?$" $num -}}
{{- $v := int (mulf (float64 $num) 1024 0.8) -}}
{{- if gt $v 0 }}{{ printf "%dMiB" $v }}{{ end -}}
{{- end -}}
{{- else if hasSuffix "Mi" $mem -}}
{{- $num := trimSuffix "Mi" $mem -}}
{{- if regexMatch "^[0-9]+(\\.[0-9]+)?$" $num -}}
{{- $v := int (mulf (float64 $num) 0.8) -}}
{{- if gt $v 0 }}{{ printf "%dMiB" $v }}{{ end -}}
{{- end -}}
{{- else if hasSuffix "Ki" $mem -}}
{{- $num := trimSuffix "Ki" $mem -}}
{{- if regexMatch "^[0-9]+(\\.[0-9]+)?$" $num -}}
{{- $v := int (mulf (float64 $num) 0.8) -}}
{{- if gt $v 0 }}{{ printf "%dKiB" $v }}{{ end -}}
{{- end -}}
{{- else if hasSuffix "G" $mem -}}
{{- $num := trimSuffix "G" $mem -}}
{{- if regexMatch "^[0-9]+(\\.[0-9]+)?$" $num -}}
{{- $v := int (mulf (float64 $num) 1000 0.8) -}}
{{- if gt $v 0 }}{{ printf "%dMB" $v }}{{ end -}}
{{- end -}}
{{- else if hasSuffix "M" $mem -}}
{{- $num := trimSuffix "M" $mem -}}
{{- if regexMatch "^[0-9]+(\\.[0-9]+)?$" $num -}}
{{- $v := int (mulf (float64 $num) 0.8) -}}
{{- if gt $v 0 }}{{ printf "%dMB" $v }}{{ end -}}
{{- end -}}
{{- else if regexMatch "^[0-9]+$" $mem -}}
{{- $v := int (mulf (float64 $mem) 0.8) -}}
{{- if gt $v 0 }}{{ printf "%dB" $v }}{{ end -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/* Rendered "key=value,..." selector for auto-managed ImagePrewarm Pods. */}}
{{- define "devbox.autoPrewarmNodeSelector" -}}
{{- $prewarm := .Values.prewarm | default dict -}}
{{- $auto := $prewarm.auto | default dict -}}
{{- $v := $auto.nodeSelector -}}
{{- if kindIs "map" $v -}}
{{- $pairs := list -}}
{{- range $k := keys $v | sortAlpha -}}
{{- $val := index $v $k -}}
{{- if and $k (not (kindIs "invalid" $val)) (ne (toString $val) "") -}}
{{- $pairs = append $pairs (printf "%s=%s" $k (toString $val)) -}}
{{- end -}}
{{- end -}}
{{- join "," $pairs -}}
{{- else if and (not (kindIs "invalid" $v)) (ne (toString $v) "") -}}
{{- toString $v -}}
{{- end -}}
{{- end }}

{{/* Rendered "key=value,..." selector for tenant NetworkPolicy gateway pods. */}}
{{- define "devbox.tenantNetPolGatewayPodSelector" -}}
{{- $netPol := .Values.networkPolicy | default dict -}}
{{- $tenant := $netPol.tenant | default dict -}}
{{- $v := $tenant.gatewayPodSelector -}}
{{- if kindIs "map" $v -}}
{{- $pairs := list -}}
{{- range $k := keys $v | sortAlpha -}}
{{- $val := index $v $k -}}
{{- if and $k (not (kindIs "invalid" $val)) (ne (toString $val) "") -}}
{{- $pairs = append $pairs (printf "%s=%s" $k (toString $val)) -}}
{{- end -}}
{{- end -}}
{{- join "," $pairs -}}
{{- else if and (not (kindIs "invalid" $v)) (ne (toString $v) "") -}}
{{- toString $v -}}
{{- end -}}
{{- end }}

{{/* Helper rendering a slice or string value as a comma-separated list, skipping nil/empty items. */}}
{{- define "devbox.csvList" -}}
{{- if kindIs "slice" . -}}
{{- $items := list -}}
{{- range . -}}
{{- if and (not (kindIs "invalid" .)) (ne (trim (toString .)) "") -}}
{{- $items = append $items (trim (toString .)) -}}
{{- end -}}
{{- end -}}
{{- join "," $items -}}
{{- else if and (not (kindIs "invalid" .)) (ne (trim (toString .)) "") -}}
{{- trim (toString .) -}}
{{- end -}}
{{- end }}

{{/* Rendered "resource[=runtimeClass],..." mapping for GPU/accelerator resources. */}}
{{- define "devbox.gpuResources" -}}
{{- $defaults := .Values.defaults | default dict -}}
{{- $v := $defaults.gpuResources -}}
{{- if kindIs "map" $v -}}
{{- $pairs := list -}}
{{- range $k := keys $v | sortAlpha -}}
{{- $rc := index $v $k -}}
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

{{/* Effective --wake-service-name value (empty when wake.service.create is false and wake.service.name is unset). */}}
{{- define "devbox.wakeServiceName" -}}
{{- $wake := .Values.wake | default dict -}}
{{- $wakeSvc := $wake.service | default dict -}}
{{- $createSvc := true -}}
{{- if hasKey $wakeSvc "create" -}}
{{- $createSvc = eq (toString $wakeSvc.create) "true" -}}
{{- end -}}
{{- if $wakeSvc.name -}}
{{- $wakeSvc.name -}}
{{- else if $createSvc -}}
{{- printf "%s-wake" (include "devbox.fullname" .) -}}
{{- end -}}
{{- end }}
