{{/* Chart name. */}}
{{- define "bilge-pump.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* Fully qualified app name. */}}
{{- define "bilge-pump.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "bilge-pump.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "bilge-pump.labels" -}}
helm.sh/chart: {{ include "bilge-pump.chart" . }}
{{ include "bilge-pump.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "bilge-pump.selectorLabels" -}}
app.kubernetes.io/name: {{ include "bilge-pump.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "bilge-pump.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "bilge-pump.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "bilge-pump.image" -}}
{{- $tag := default .Chart.AppVersion .Values.image.tag -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository $tag -}}
{{- end -}}
{{- end -}}

{{- define "bilge-pump.configMapName" -}}
{{- if .Values.config.create -}}
{{- include "bilge-pump.fullname" . -}}
{{- else -}}
{{- required "config.existingConfigMap is required when config.create=false" .Values.config.existingConfigMap -}}
{{- end -}}
{{- end -}}

{{- define "bilge-pump.pvcName" -}}
{{- default (printf "%s-data" (include "bilge-pump.fullname" .)) .Values.persistence.existingClaim -}}
{{- end -}}

{{/* Container env shared by server and cronjobs. */}}
{{- define "bilge-pump.env" -}}
- name: BILGE_PUMP_CONFIG
  value: /etc/bilge-pump/bilge-pump.yaml
- name: BILGE_PUMP_CACHE_DIR
  value: /data
- name: TMPDIR
  value: /tmp
{{- with .Values.extraEnv }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{- define "bilge-pump.envFrom" -}}
{{- range .Values.envFromSecrets }}
- secretRef:
    name: {{ . }}
{{- end }}
{{- end -}}

{{/* Volumes shared by server and cronjobs. */}}
{{- define "bilge-pump.volumes" -}}
- name: config
  configMap:
    name: {{ include "bilge-pump.configMapName" . }}
- name: data
{{- if .Values.persistence.enabled }}
  persistentVolumeClaim:
    claimName: {{ include "bilge-pump.pvcName" . }}
{{- else }}
  emptyDir: {}
{{- end }}
- name: tmp
  emptyDir:
    sizeLimit: {{ .Values.tmp.sizeLimit }}
{{- with .Values.extraVolumes }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{- define "bilge-pump.volumeMounts" -}}
- name: config
  mountPath: /etc/bilge-pump
  readOnly: true
- name: data
  mountPath: /data
- name: tmp
  mountPath: /tmp
{{- with .Values.extraVolumeMounts }}
{{ toYaml . }}
{{- end }}
{{- end -}}
