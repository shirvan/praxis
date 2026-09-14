{{/*
Chart name.
*/}}
{{- define "praxis.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Service account used by Praxis Core and driver packs.
*/}}
{{- define "praxis.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (printf "%s-workloads" (include "praxis.fullname" .)) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end }}

{{/*
Secret holding static AWS credentials.
*/}}
{{- define "praxis.credentialsSecretName" -}}
{{- default (printf "%s-credentials" (include "praxis.fullname" .)) .Values.account.existingSecret -}}
{{- end }}

{{/*
Secret holding the saved-plan HMAC key.
*/}}
{{- define "praxis.savedPlanSecretName" -}}
{{- default (printf "%s-plan-signing" (include "praxis.fullname" .)) .Values.savedPlans.existingSecret -}}
{{- end }}

{{/*
Fully qualified app name.
*/}}
{{- define "praxis.fullname" -}}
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
Chart version label.
*/}}
{{- define "praxis.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels applied to every resource.
*/}}
{{- define "praxis.labels" -}}
helm.sh/chart: {{ include "praxis.chart" . }}
app.kubernetes.io/part-of: praxis
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
{{- end }}

{{/*
Selector labels for a component.
Usage: {{ include "praxis.selectorLabels" (dict "root" . "component" "core") }}
*/}}
{{- define "praxis.selectorLabels" -}}
app.kubernetes.io/name: {{ include "praxis.fullname" .root }}-{{ .component }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
{{- end }}

{{/*
Resolve the bundled Restate ingress URL.
*/}}
{{- define "praxis.restateIngressUrl" -}}
http://{{ include "praxis.fullname" . }}-restate.{{ .Release.Namespace }}:8080
{{- end }}

{{/*
Resolve the bundled Restate admin URL.
*/}}
{{- define "praxis.restateAdminUrl" -}}
http://{{ include "praxis.fullname" . }}-restate.{{ .Release.Namespace }}:9070
{{- end }}

{{/*
Build the image reference for a component.
Usage: {{ include "praxis.image" (dict "component" "core" "image" .Values.core.image "global" .Values.global) }}
*/}}
{{- define "praxis.image" -}}
{{- $tag := default .global.imageTag .image.tag -}}
{{- if .image.repository -}}
{{- printf "%s:%s" .image.repository $tag -}}
{{- else -}}
{{- printf "%s/praxis-%s:%s" .global.imageRegistry .component $tag -}}
{{- end -}}
{{- end }}

{{/*
Image pull secrets.
*/}}
{{- define "praxis.imagePullSecrets" -}}
{{- with .Values.global.imagePullSecrets }}
imagePullSecrets:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end }}

{{/*
Pod rollout annotations. Release.Revision ensures same-tag alpha upgrades
replace pods, while checksums restart workloads when chart-managed config or
credentials change.
*/}}
{{- define "praxis.podAnnotations" -}}
checksum/config: {{ include (print .Template.BasePath "/configmap.yaml") . | sha256sum | quote }}
checksum/managed-secret: {{ include (print .Template.BasePath "/secret.yaml") . | sha256sum | quote }}
praxis.io/release-revision: {{ .Release.Revision | quote }}
{{- end }}
