{{/*
Expand the name of the chart.
*/}}
{{- define "pedro-bots.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "pedro-bots.fullname" -}}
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
{{- define "pedro-bots.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "pedro-bots.labels" -}}
helm.sh/chart: {{ include "pedro-bots.chart" . }}
{{ include "pedro-bots.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "pedro-bots.selectorLabels" -}}
app.kubernetes.io/name: {{ include "pedro-bots.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Name of the Secret holding the bots' credentials: an existing Secret when
secrets.existingSecret is set, otherwise the one this chart renders.
*/}}
{{- define "pedro-bots.secretName" -}}
{{- .Values.secrets.existingSecret | default (printf "%s-secrets" (include "pedro-bots.fullname" .)) -}}
{{- end }}

{{/*
Name of the PersistentVolumeClaim for the Twitch bot's kei-proxy state.
*/}}
{{- define "pedro-bots.twitchKeiStateClaim" -}}
pedro-twitch-kei-state
{{- end }}
