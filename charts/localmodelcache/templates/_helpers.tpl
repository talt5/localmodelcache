{{/*
Expand the name of the chart.
*/}}
{{- define "localmodelcache.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "localmodelcache.fullname" -}}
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

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "localmodelcache.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "localmodelcache.labels" -}}
helm.sh/chart: {{ include "localmodelcache.chart" . }}
{{ include "localmodelcache.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "localmodelcache.selectorLabels" -}}
app.kubernetes.io/name: {{ include "localmodelcache.deploymentName" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the deployment name
*/}}
{{- define "localmodelcache.deploymentName" -}}
localmodelcache-controller-manager
{{- end }}

{{/*
kernelcache.runtimeCaches as JSON. An entry that cannot work would have no effect in the cluster, so
this refuses it. values.schema.json checks the names, and this what it cannot say.
ResolveCacheFolders in pkg/kernelcache/runtimecaches.go has the same rules and reasons.
*/}}
{{- define "localmodelcache.runtimeCaches" -}}
{{- $builtIn := list "nv" "triton" "inductor" "flashinfer" "tilelang" "cutedsl" "cutile" "flashattention" "humming" "trtllm_dg" "b12x" "quack" "minfer_fmha" "minfer_mm_sparse_attn" "sglang_jit" "sglang" -}}
{{- $caches := .Values.localmodelcache.kernelcache.runtimeCaches | default dict -}}
{{- $owners := dict -}}
{{- range $folder, $cache := $caches -}}
  {{- if $cache -}}
    {{- $entry := printf "localmodelcache.kernelcache.runtimeCaches.%s" $folder -}}
    {{- $off := eq (toString $cache.enabled) "false" -}}
    {{- if not $cache.folderEnv -}}
      {{- if not (has $folder $builtIn) -}}
        {{- fail (printf "%s: there is no built-in cache of this name, so folderEnv must name the variable that places the cache. The built-in ones are %s." $entry (join ", " $builtIn)) -}}
      {{- else if and $cache.env (not $off) -}}
        {{- fail (printf "%s: folderEnv must name the variable that places the cache" $entry) -}}
      {{- end -}}
    {{- else if not $off -}}
      {{- $env := $cache.env | default dict -}}
      {{- if hasKey $env $cache.folderEnv -}}
        {{- fail (printf "%s: env must not set %s, which the webhook points to the folder" $entry $cache.folderEnv) -}}
      {{- end -}}
      {{- range $name := prepend (keys $env | sortAlpha) $cache.folderEnv -}}
        {{- if hasKey $owners $name -}}
          {{- fail (printf "%s: %s also sets %s" $entry (get $owners $name) $name) -}}
        {{- end -}}
        {{- $_ := set $owners $name $folder -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $caches | toJson -}}
{{- end }}
