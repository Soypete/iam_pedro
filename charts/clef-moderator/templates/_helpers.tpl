{{- define "clef.name" -}}clef-moderator{{- end }}
{{- define "clef.labels" -}}
app.kubernetes.io/name: clef-moderator
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end }}
{{- define "clef.selector" -}}
app.kubernetes.io/name: clef-moderator
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}
