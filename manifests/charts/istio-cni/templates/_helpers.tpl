{{- define "name" -}}
    istio-cni
{{- end }}


{{- define "istio-tag" -}}
    {{ $imageTag := .Values.tag | default .Values.global.tag }}{{ $imageVariant := .Values.variant | default .Values.global.variant }}{{ $imageTag }}{{ if and $imageVariant (not (contains "@" (toString $imageTag))) }}-{{ $imageVariant }}{{ end }}
{{- end }}

{{/*
Render resource requirements, omitting any nil values.
*/}}
{{- define "istio-cni.resources" -}}
{{- range $key := list "limits" "requests" }}
  {{- $resources := index $ $key }}
  {{- if $resources }}
    {{- $hasValues := false }}
    {{- range $name, $value := $resources }}
      {{- if $value }}
        {{- $hasValues = true }}
      {{- end }}
    {{- end }}
    {{- if $hasValues }}
{{ $key }}:
      {{- range $name, $value := $resources }}
        {{- if $value }}
  {{ $name }}: {{ $value }}
        {{- end }}
      {{- end }}
    {{- end }}
  {{- end }}
{{- end }}
{{- end -}}
