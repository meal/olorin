{{- define "olorin.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "olorin.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "olorin.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/*
"true" when knowledge is set, else empty. Playbooks without a catalogue are an
error, so a half-set value never installs.
*/}}
{{- define "olorin.knowledgeEnabled" -}}
{{- if and .Values.knowledge.playbooks (not .Values.knowledge.queries) -}}
{{- fail "knowledge.playbooks is set but knowledge.queries is empty: set knowledge.queries to the text of queries.yaml" -}}
{{- end -}}
{{- if .Values.knowledge.queries -}}true{{- end -}}
{{- end -}}

{{/*
The distinct namespaces of the configured services, sorted, as a JSON array.
*/}}
{{- define "olorin.targetNamespaces" -}}
{{- $spaces := list -}}
{{- range $i, $src := .Values.config.sources -}}
{{- range $j, $svc := $src.services -}}
{{- if not (kindIs "map" $svc) -}}
{{- fail (printf "config.sources[%d].services[%d] must be an object with name and namespace" $i $j) -}}
{{- end -}}
{{- $spaces = append $spaces (required (printf "config.sources[%d].services[%d].namespace is required" $i $j) $svc.namespace) -}}
{{- end -}}
{{- end -}}
{{- $spaces | uniq | sortAlpha | toJson -}}
{{- end -}}

{{/*
The Slack pods' selector labels. The name differs from the operator's, so
neither Deployment selects the other's pods and the webhook Service never
sends to the Slack pod.
*/}}
{{- define "olorin.slackSelectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}-slack
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}
