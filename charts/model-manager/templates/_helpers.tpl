{{/* Release namespace is part of cluster-scoped names to avoid cross-namespace collisions. */}}
{{- define "model-manager.fullname" -}}
{{- $name := printf "%s-%s-%s" .Release.Namespace .Release.Name .Chart.Name -}}
{{- if le (len $name) 63 -}}
{{- $name -}}
{{- else -}}
{{- printf "%s-%s" ($name | trunc 54 | trimSuffix "-") ($name | sha256sum | trunc 8) -}}
{{- end -}}
{{- end -}}

{{- define "model-manager.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "model-manager.labels" -}}
{{ include "model-manager.selectorLabels" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | quote }}
{{- end -}}

{{/* Both images are immutable; shape validation cannot prove registry availability. */}}
{{- define "model-manager.image" -}}
{{- $repository := required (printf "%s.repository is required" .key) .image.repository -}}
{{- $digest := required (printf "%s.digest is required; supply a real pushed sha256 digest (see chart README)" .key) .image.digest -}}
{{- if not (regexMatch "^sha256:[a-f0-9]{64}$" $digest) -}}
{{- fail (printf "%s.digest must match sha256:<64 lowercase hex characters>" .key) -}}
{{- end -}}
{{- if not (regexMatch "^([a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?(:[0-9]{1,5})?/)?[a-z0-9]+(([._]|__|-+)[a-z0-9]+)*(/[a-z0-9]+(([._]|__|-+)[a-z0-9]+)*)*$" $repository) -}}
{{- fail (printf "%s.repository must be an image repository without a tag or digest" .key) -}}
{{- end -}}
{{- printf "%s@%s" $repository $digest -}}
{{- end -}}
