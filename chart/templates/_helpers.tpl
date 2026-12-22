{{/*
  Shared helpers. Built-in Helm functions only: no custom logic beyond these.
*/}}

{{/* Public host of the proxy: proxyEndpoint without its :port. */}}
{{- define "proxy.host" -}}
{{ regexReplaceAll ":[0-9]+$" .Values.proxyEndpoint "" }}
{{- end }}

{{/* Host of the tunnel endpoint: tunnel.<proxy host> (docs/tunnel-protocol.md). */}}
{{- define "proxy.tunnelHost" -}}
tunnel.{{ include "proxy.host" . }}
{{- end }}

{{/* Labels on every resource. The selector uses only "app" (proxy.selector). */}}
{{- define "proxy.labels" -}}
app: {{ .Values.k8s.name }}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end }}

{{- define "proxy.selector" -}}
app: {{ .Values.k8s.name }}
{{- end }}

{{/* A Lua list literal of quoted strings: {"a", "b"}. */}}
{{- define "proxy.luaList" -}}
{ {{- range $i, $e := . }}{{ if $i }}, {{ end }}{{ $e | quote }}{{ end -}} }
{{- end }}

{{/*
  Envoy: default route shared by both virtual hosts. Indentation matches its
  place in files/envoy.yaml.tmpl.
  Streams (SSE, chunked responses) and WebSockets: no buffering, timeout
  bounds the whole response (0s: none), idle_timeout closes a stream with no
  data in either direction (overrides the connection manager's 5m default).
*/}}
{{- define "envoy.defaultRoute" }}
              - match: { prefix: "/" }
                route:
                  cluster: dynamic_forward_proxy_cluster
                  timeout: {{ .Values.timeouts.request }}
                  idle_timeout: {{ .Values.timeouts.idle }}
                  upgrade_configs:
                  - upgrade_type: websocket
                typed_per_filter_config:
                  envoy.filters.http.buffer:
                    "@type": type.googleapis.com/envoy.extensions.filters.http.buffer.v3.BufferPerRoute
                    disabled: true
                  envoy.filters.http.cors:{{ include "envoy.corsPolicy" . }}
{{- end }}

{{/* Envoy: CORS policy shared by every route (single definition). */}}
{{- define "envoy.corsPolicy" }}
                    "@type": type.googleapis.com/envoy.extensions.filters.http.cors.v3.CorsPolicy
                    allow_origin_string_match:
{{- range .Values.cors.prefixOrigins }}
                    - prefix: {{ . | quote }}
{{- end }}
{{- range .Values.cors.exactOrigins }}
                    - exact: {{ . | quote }}
{{- end }}
                    allow_methods: "GET, PUT, DELETE, POST, PATCH, OPTIONS, HEAD"
                    allow_headers: "*"
                    expose_headers: "*"
                    max_age: "1728000s"
                    allow_credentials: true
                    # Every CORS preflight terminates here, allowed origin or not (never forwarded).
                    forward_not_matching_preflights: false
{{- end }}
