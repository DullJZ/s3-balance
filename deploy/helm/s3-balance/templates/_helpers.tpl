{{/*
Return the proper s3-balance image name
*/}}
{{- define "s3-balance.image" -}}
{{- $registryName := .Values.image.repository -}}
{{- $tag := .Values.image.tag | default .Chart.AppVersion -}}
{{- printf "%s:%s" $registryName $tag -}}
{{- end -}}

{{/*
Return the chart name
*/}}
{{- define "s3-balance.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Return the full name  
*/}}
{{- define "s3-balance.fullname" -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/*
Return the service account name
*/}}
{{- define "s3-balance.serviceAccountName" -}}
{{- default (include "s3-balance.fullname" .) .Values.serviceAccount.name -}}
{{- end -}}

{{/* Keep SQLite on persistent storage with one writer. External config is operator-owned. */}}
{{- define "s3-balance.validateDatabase" -}}
{{- $mode := .Values.database.mode -}}
{{- if eq $mode "sqlite" -}}
  {{- if ne (toString .Values.replicaCount) "1" -}}
    {{- fail "database.mode=sqlite requires replicaCount=1" -}}
  {{- end -}}
  {{- if .Values.autoscaling.enabled -}}
    {{- fail "database.mode=sqlite requires autoscaling.enabled=false" -}}
  {{- end -}}
  {{- if not .Values.persistence.enabled -}}
    {{- fail "database.mode=sqlite requires persistence.enabled=true" -}}
  {{- end -}}
  {{- if .Values.database.existingSecret -}}
    {{- fail "database.existingSecret is only supported with database.mode=external" -}}
  {{- end -}}
  {{- $config := fromYaml .Values.config.configYaml -}}
  {{- if hasKey $config "Error" -}}
    {{- fail "config.configYaml must be a valid YAML mapping" -}}
  {{- end -}}
  {{- if not (kindIs "map" $config.database) -}}
    {{- fail "config.configYaml must contain a database mapping" -}}
  {{- end -}}
  {{- if ne (toString $config.database.type) "sqlite" -}}
    {{- fail "database.mode=sqlite requires database.type=sqlite in config.configYaml" -}}
  {{- end -}}
  {{- if not (regexMatch `^/app/data/[A-Za-z0-9_][A-Za-z0-9._-]*$` (toString $config.database.dsn)) -}}
    {{- fail "database.mode=sqlite requires database.dsn to name a file directly under /app/data in config.configYaml" -}}
  {{- end -}}
{{- else if eq $mode "external" -}}
  {{- if not (trim .Values.database.existingSecret) -}}
    {{- fail "database.mode=external requires database.existingSecret with a config.yaml key" -}}
  {{- end -}}
  {{- if .Values.persistence.enabled -}}
    {{- fail "database.mode=external requires persistence.enabled=false" -}}
  {{- end -}}
{{- else -}}
  {{- fail "database.mode must be sqlite or external" -}}
{{- end -}}
{{- end -}}