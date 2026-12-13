{{/*
Expand the name of the chart.
*/}}
{{- define "atlas-operator.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "atlas-operator.fullname" -}}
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
{{- define "atlas-operator.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "atlas-operator.labels" -}}
helm.sh/chart: {{ include "atlas-operator.chart" . }}
{{ include "atlas-operator.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "atlas-operator.selectorLabels" -}}
app.kubernetes.io/name: {{ include "atlas-operator.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "atlas-operator.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "atlas-operator.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Name of the Service runner pods report their results to. A Service name is a
DNS label of at most 63 characters, so the full name is cut to leave room for
the suffix.
*/}}
{{- define "atlas-operator.resultsServiceName" -}}
{{- printf "%s-results" (include "atlas-operator.fullname" . | trunc 55 | trimSuffix "-") }}
{{- end }}

{{/*
Name of the Secret holding the CA of the runner certificates.
*/}}
{{- define "atlas-operator.runnerCASecretName" -}}
{{- .Values.execution.caSecretName | default (printf "%s-runner-ca" (include "atlas-operator.fullname" .)) }}
{{- end }}

{{- define "atlas-operator.managerRoleName" -}}
{{ include "atlas-operator.fullname" . }}-manager-role
{{- end }}

{{- define "atlas-operator.leaderElectionRole" -}}
{{ include "atlas-operator.fullname" . }}-leader-election-role
{{- end }}

{{/*
Whether the operator watches the Secrets it references (WATCH_SECRETS).

Defaults to rbac.clusterWideSecretAccess so that dropping the `secrets` rule from
the ClusterRole cannot leave the operator waiting on a Secret watch it is not
allowed to open. Set `watchSecrets` explicitly to override, for example when RBAC
is managed outside this chart.
*/}}
{{- define "atlas-operator.watchSecrets" -}}
{{- if kindIs "invalid" .Values.watchSecrets -}}
{{- .Values.rbac.clusterWideSecretAccess -}}
{{- else -}}
{{- .Values.watchSecrets -}}
{{- end -}}
{{- end }}
