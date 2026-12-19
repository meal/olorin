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

{{/*
What triage adds to the target Roles: "" (nothing), "triage" (the three lists
of config.triage.enabled) or "logs" (those and the read of container logs of
config.triage.logs.enabled). The operator reads the same two switches from
the same block, so a value that is not true or false, which the two could
read differently, and logs without triage, which stop the operator at
start-up, fail the render. An absent or null block or switch is off.
*/}}
{{- define "olorin.triage" -}}
{{- $triage := .Values.config.triage -}}
{{- $on := false -}}
{{- $logsOn := false -}}
{{- if not (kindIs "invalid" $triage) -}}
{{- if not (kindIs "map" $triage) -}}
{{- fail "config.triage must be an object with enabled and, optionally, logs" -}}
{{- end -}}
{{- $enabled := index $triage "enabled" -}}
{{- if not (kindIs "invalid" $enabled) -}}
{{- if not (kindIs "bool" $enabled) -}}
{{- fail "config.triage.enabled must be true or false, not a string or a number" -}}
{{- end -}}
{{- $on = $enabled -}}
{{- end -}}
{{- $logs := index $triage "logs" -}}
{{- if not (kindIs "invalid" $logs) -}}
{{- if not (kindIs "map" $logs) -}}
{{- fail "config.triage.logs must be an object with enabled and, optionally, tailLines" -}}
{{- end -}}
{{- $enabled := index $logs "enabled" -}}
{{- if not (kindIs "invalid" $enabled) -}}
{{- if not (kindIs "bool" $enabled) -}}
{{- fail "config.triage.logs.enabled must be true or false, not a string or a number" -}}
{{- end -}}
{{- $logsOn = $enabled -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if and $logsOn (not $on) -}}
{{- fail "config.triage.logs.enabled needs config.triage.enabled: log excerpts are read only for a workload triage found in trouble" -}}
{{- end -}}
{{- if $logsOn -}}logs{{- else if $on -}}triage{{- end -}}
{{- end -}}

{{/*
The name of the ConfigMap that holds the CA bundle, or empty. The chart mounts
one file of it, /etc/olorin/ca/ca.crt, in the operator pod. A caFile of the
configuration that points into that directory but at no file the chart mounts
would make every call to that source fail at the first incident, so it fails
the render. So does the directory itself, and so does any other spelling of a
path in it (a doubled slash, a . or .. element): the path is cleaned before it
is compared, and the operator takes none but the clean spelling of the mounted
file. A caFile elsewhere is the installer's own business. An absent caBundle
value is an empty one: `helm upgrade --reuse-values` from a chart that had
none renders this one without the defaults of values.yaml.
*/}}
{{- define "olorin.caBundle" -}}
{{- $bundle := (.Values.caBundle | default dict).existingConfigMap | default "" -}}
{{- $files := dict -}}
{{- $advisor := .Values.config.advisor -}}
{{- if kindIs "map" $advisor -}}
{{- $_ := set $files "config.advisor.caFile" (index $advisor "caFile") -}}
{{- end -}}
{{- $evidence := .Values.config.evidence -}}
{{- if kindIs "map" $evidence -}}
{{- $prometheus := index $evidence "prometheus" -}}
{{- if kindIs "map" $prometheus -}}
{{- $_ := set $files "config.evidence.prometheus.caFile" (index $prometheus "caFile") -}}
{{- end -}}
{{- end -}}
{{- range $field, $file := $files -}}
{{- if and (kindIs "string" $file) $file -}}
{{- $clean := clean $file -}}
{{- if or (eq $clean "/etc/olorin/ca") (hasPrefix "/etc/olorin/ca/" $clean) -}}
{{- if not $bundle -}}
{{- fail (printf "%s is %s, but nothing is mounted there: set caBundle.existingConfigMap to the ConfigMap that holds the CA bundle" $field $file) -}}
{{- end -}}
{{- if ne $file "/etc/olorin/ca/ca.crt" -}}
{{- fail (printf "%s is %s, but the only file the chart mounts from caBundle.existingConfigMap is /etc/olorin/ca/ca.crt" $field $file) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $bundle -}}
{{- end -}}

{{/*
The names of the metrics Services. A Service name holds at most 63
characters and the full name may already fill them, so the full name is cut
to leave room for the suffix: a long release name still installs.
*/}}
{{- define "olorin.metricsServiceName" -}}
{{- printf "%s-metrics" (include "olorin.fullname" . | trunc 55 | trimSuffix "-") -}}
{{- end -}}

{{- define "olorin.slackMetricsServiceName" -}}
{{- printf "%s-slack-metrics" (include "olorin.fullname" . | trunc 49 | trimSuffix "-") -}}
{{- end -}}

{{/*
The labels of a monitoring object: the chart's own, the labels of the values
(.extra, as strings: a Prometheus or a Grafana sidecar selects by them) and
the defaults (.defaults). A chart label is never replaced, a default gives way
to the values, and no key is written twice.
Call with (dict "root" $ "extra" <map> "what" <value name> "defaults" <map>).
*/}}
{{- define "olorin.monitoringLabels" -}}
{{- $extra := .extra | default dict -}}
{{- if not (kindIs "map" $extra) -}}
{{- fail (printf "%s must be an object of label names and values" .what) -}}
{{- end -}}
{{- $labels := dict -}}
{{- range $k, $v := (.defaults | default dict) -}}
{{- $_ := set $labels $k (toString $v) -}}
{{- end -}}
{{- range $k, $v := $extra -}}
{{- $_ := set $labels $k (toString $v) -}}
{{- end -}}
{{- range $k, $v := (include "olorin.labels" .root | fromYaml) -}}
{{- $_ := set $labels $k (toString $v) -}}
{{- end -}}
{{- range $k, $v := $labels }}
{{ $k | quote }}: {{ $v | quote }}
{{- end -}}
{{- end -}}
