{{/*
Expand the name of the chart.
*/}}
{{- define "akashi.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "akashi.fullname" -}}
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
{{- define "akashi.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels.
*/}}
{{- define "akashi.labels" -}}
helm.sh/chart: {{ include "akashi.chart" . }}
{{ include "akashi.selectorLabels" . }}
app.kubernetes.io/version: {{ .Values.image.tag | default .Chart.AppVersion | toString | replace "+" "_" | trunc 63 | trimAll "_.-" | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels.
*/}}
{{- define "akashi.selectorLabels" -}}
app.kubernetes.io/name: {{ include "akashi.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use.
*/}}
{{- define "akashi.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "akashi.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/* Reserve space for the suffix within the DNS label limit. */}}
{{- define "akashi.pgbouncerName" -}}
{{- printf "%s-pgbouncer" (include "akashi.fullname" . | trunc 53 | trimSuffix "-") }}
{{- end }}

{{- define "akashi.ollamaName" -}}
{{- printf "%s-ollama" (include "akashi.fullname" . | trunc 56 | trimSuffix "-") }}
{{- end }}

{{- define "akashi.ollamaUrl" -}}
{{- if .Values.ollama.enabled }}
{{- printf "http://%s:11434" (include "akashi.ollamaName" .) }}
{{- else }}
{{- "http://localhost:11434" }}
{{- end }}
{{- end }}

{{/* Escape URI components independently. Spaces in userinfo and paths are %20. */}}
{{- define "akashi.postgresUrl" -}}
{{- $user := required "database.user is required with PgBouncer" .db.user | urlquery | replace "+" "%20" }}
{{- $password := required "database.password is required with PgBouncer" .db.password | urlquery | replace "+" "%20" }}
{{- $name := required "database.name is required with PgBouncer" .db.name | urlquery | replace "+" "%20" }}
{{- printf "postgres://%s:%s@%s:%v/%s?sslmode=%s" $user $password .host .port $name (.sslMode | urlquery) }}
{{- end }}

{{- define "akashi.databaseUrl" -}}
{{- if .Values.pgbouncer.enabled }}
{{- include "akashi.postgresUrl" (dict "db" .Values.database "host" (include "akashi.pgbouncerName" .) "port" "5432" "sslMode" "disable") }}
{{- else }}
{{- required "database.url is required when PgBouncer is disabled" .Values.database.url }}
{{- end }}
{{- end }}

{{- define "akashi.notifyUrl" -}}
{{- if .Values.database.notifyUrl }}
{{- .Values.database.notifyUrl }}
{{- else if .Values.pgbouncer.enabled }}
{{- $db := .Values.database }}
{{- $host := $db.host | toString }}
{{- if and (contains ":" $host) (not (hasPrefix "[" $host)) }}
{{- $host = printf "[%s]" $host }}
{{- end }}
{{- include "akashi.postgresUrl" (dict "db" $db "host" $host "port" $db.port "sslMode" $db.sslMode) }}
{{- else }}
{{- .Values.database.url }}
{{- end }}
{{- end }}
