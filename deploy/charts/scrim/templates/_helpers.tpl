{{- define "scrim.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "scrim.fullname" -}}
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

{{- define "scrim.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* Labels on every object. */}}
{{- define "scrim.labels" -}}
helm.sh/chart: {{ include "scrim.chart" . }}
app.kubernetes.io/part-of: scrim
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
{{- end -}}

{{/*
Selector labels for one component. Call with (dict "ctx" $ "component" "hub").
Immutable on a Deployment, so these deliberately exclude version.
*/}}
{{- define "scrim.selectorLabels" -}}
app.kubernetes.io/name: {{ printf "%s-%s" (include "scrim.name" .ctx) .component }}
app.kubernetes.io/instance: {{ .ctx.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "scrim.image" -}}
{{- $tag := default .Chart.AppVersion .Values.image.tag -}}
{{- printf "%s:%s" .Values.image.repository $tag -}}
{{- end -}}

{{- define "scrim.hubFullname" -}}
{{- printf "%s-hub" (include "scrim.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "scrim.mcpFullname" -}}
{{- printf "%s-mcp" (include "scrim.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* Name of the Secret holding the push token and OIDC session secret. */}}
{{- define "scrim.hubTokensSecret" -}}
{{- .Values.secrets.tokensSecret | default (printf "%s-tokens" (include "scrim.hubFullname" .)) -}}
{{- end -}}

{{/*
Name of the Secret holding the attestor credential (#190): secrets.attestorSecret,
else the tokens Secret. A separate Secret keeps the mcp pod from referencing the
Secret that holds the admin push token at all.
*/}}
{{- define "scrim.attestorSecret" -}}
{{- .Values.secrets.attestorSecret | default (include "scrim.hubTokensSecret" .) -}}
{{- end -}}

{{/* Name of the Secret holding the OIDC client secret. */}}
{{- define "scrim.hubOidcSecret" -}}
{{- .Values.secrets.oidcSecret | default (printf "%s-oidc" (include "scrim.hubFullname" .)) -}}
{{- end -}}

{{/*
The credential the mcp workload presents to the hub (#190): "attestor" or
"pushToken". mcp.hubCredential pins it; empty derives it, and refuses to guess
once OAuth is on:

  - empty, mcp.oauth.issuer unset: "pushToken". An unauthenticated /mcp has no
    user to attest for, so it can only act with a credential of its own.
  - empty, mcp.oauth.issuer set: render FAILS. OAuth gives every call a user,
    so the mcp workload needs the attestor; the operator must add the attestor
    key to the tokens Secret and say so.
  - "pushToken" with mcp.oauth.issuer set: render FAILS. The admin push token
    speaks for no user, and scrim mcp refuses to start on it with OAuth (#215).
  - "attestor" with neither mcp.oauth.issuer nor any mcp.envFrom (which can
    supply SCRIM_MCP_OAUTH_*): render FAILS, since scrim mcp refuses to start an
    attestor with no way to authenticate a user.
*/}}
{{- define "scrim.mcpHubCredential" -}}
{{- $c := .Values.mcp.hubCredential | default "" -}}
{{- if eq $c "" -}}
{{- if .Values.mcp.oauth.issuer -}}
{{- fail (printf "mcp.hubCredential is unset while mcp.oauth.issuer is set. With OAuth the mcp workload acts for each user through the hub's attestor (#190): add key %s to Secret %s (or to a Secret named by secrets.attestorSecret; any random value, distinct from the push token) and set mcp.hubCredential=attestor" .Values.secrets.keys.attestorToken (include "scrim.attestorSecret" .)) -}}
{{- end -}}
pushToken
{{- else if eq $c "attestor" -}}
{{- if and (not .Values.mcp.oauth.issuer) (not .Values.mcp.envFrom) -}}
{{- fail "mcp.hubCredential=attestor acts only for an authenticated user, but nothing authenticates one: set mcp.oauth.issuer (or supply SCRIM_MCP_OAUTH_* through mcp.envFrom), or use mcp.hubCredential=pushToken" -}}
{{- end -}}
{{- /* The point of the attestor is that the admin token is not in this pod.
     envFrom naming the tokens Secret would import every key in it, push token
     included, and extraEnv could set it by name: refuse both rather than let
     an escape hatch quietly undo the switch. */ -}}
{{- /* The attestor Secret is refused too: the README points operators at it
     as "the mcp pod's Secret", and the chart cannot see whether it also
     carries the push token. */ -}}
{{- if eq .Values.secrets.keys.attestorToken .Values.secrets.keys.pushToken -}}
{{- fail (printf "secrets.keys.attestorToken must differ from secrets.keys.pushToken (both are %q): the mcp pod would read the admin token as its attestor" .Values.secrets.keys.pushToken) -}}
{{- end -}}
{{- $tokens := include "scrim.hubTokensSecret" . -}}
{{- $attestor := include "scrim.attestorSecret" . -}}
{{- range .Values.mcp.envFrom -}}
{{- $name := "" -}}
{{- if .secretRef -}}{{- $name = .secretRef.name | default "" -}}{{- end -}}
{{- if eq $name $tokens -}}
{{- fail (printf "mcp.hubCredential=attestor, but mcp.envFrom imports the admin push token: it names Secret %s, which holds %s. Put what the mcp needs in a separate Secret" $tokens $.Values.secrets.keys.pushToken) -}}
{{- end -}}
{{- if eq $name $attestor -}}
{{- fail (printf "mcp.hubCredential=attestor, but mcp.envFrom imports the attestor Secret %s whole; the chart cannot rule out the admin push token in it. Reference only the attestor key (the chart does), and put anything else the mcp needs in a separate Secret" $attestor) -}}
{{- end -}}
{{- end -}}
{{- range $k := list $.Values.secrets.keys.pushToken "SCRIM_PUSH_TOKEN" -}}
{{- if hasKey ($.Values.mcp.extraEnv | default dict) $k -}}
{{- fail (printf "mcp.hubCredential=attestor, but mcp.extraEnv imports the admin push token (%s). Remove it: the attestor replaces it" $k) -}}
{{- end -}}
{{- end -}}
attestor
{{- else if eq $c "pushToken" -}}
{{- if .Values.mcp.oauth.issuer -}}
{{- fail (printf "mcp.hubCredential=pushToken cannot be used with mcp.oauth.issuer: the admin push token speaks for no user, and scrim mcp refuses to start on it with OAuth (#215). Add key %s to Secret %s and set mcp.hubCredential=attestor" .Values.secrets.keys.attestorToken (include "scrim.attestorSecret" .)) -}}
{{- end -}}
pushToken
{{- else -}}
{{- fail (printf "mcp.hubCredential must be attestor, pushToken or empty, got %q" $c) -}}
{{- end -}}
{{- end -}}

{{/* "true" when the hub must be given the attestor credential. */}}
{{- define "scrim.hubNeedsAttestor" -}}
{{- if and .Values.hub.enabled .Values.mcp.enabled (eq (include "scrim.mcpHubCredential" .) "attestor") -}}true{{- end -}}
{{- end -}}

{{/*
SCRIM_MEMORY_LIMIT_BYTES for a container, read from its own memory limit
through the downward API (a plain byte count). At startup scrim sets the Go
runtime's soft memory limit to 90% of it, unless GOMEMLIMIT is set (README:
Memory limits). Rendered only when the container has a memory limit, and not
when the operator set SCRIM_MEMORY_LIMIT_BYTES through extraEnv.
Usage: include "scrim.memoryLimitEnv" (dict "container" "hub" "resources" .Values.hub.resources "extraEnv" .Values.hub.extraEnv)
*/}}
{{- define "scrim.memoryLimitEnv" -}}
{{- if and (dig "limits" "memory" "" (.resources | default dict)) (not (hasKey (.extraEnv | default dict) "SCRIM_MEMORY_LIMIT_BYTES")) }}
- name: SCRIM_MEMORY_LIMIT_BYTES
  valueFrom:
    resourceFieldRef:
      containerName: {{ .container }}
      resource: limits.memory
{{- end }}
{{- end }}

{{/*
The hub's connections file (docs/hub.md, Hub connections), as JSON. The hub
refuses to start on a file it doesn't fully understand, and its Recreate
strategy would then leave no hub running, so the mistakes the chart can see fail
the render instead. Tokens are never in it: each entry names the env var that
the Deployment fills from existingSecret.
*/}}
{{- define "scrim.hubConnections" -}}
{{- if not (or .Values.hub.oidc.issuer .Values.hub.envFrom (hasKey (.Values.hub.extraEnv | default dict) "SCRIM_OIDC_ISSUER")) -}}
{{- fail "hub.connections needs signed-in canvas owners: set hub.oidc.issuer" -}}
{{- end -}}
{{- $known := list "canvas" "owner" "name" "baseUrl" "existingSecret" "allow" "timeout" "maxRequestBytes" "maxResponseBytes" -}}
{{- $out := list -}}
{{- range $i, $c := .Values.hub.connections -}}
{{- range $k := keys $c | sortAlpha -}}
{{- if not (has $k $known) -}}
{{- fail (printf "hub.connections[%d]: unknown key %s (known: %s)" $i $k (join ", " $known)) -}}
{{- end -}}
{{- end -}}
{{- range $k := list "canvas" "owner" "name" "baseUrl" "allow" -}}
{{- if not (get $c $k) -}}{{- fail (printf "hub.connections[%d].%s is required" $i $k) -}}{{- end -}}
{{- end -}}
{{- $secret := $c.existingSecret | default dict -}}
{{- if not (and $secret.name $secret.key) -}}
{{- fail (printf "hub.connections[%d].existingSecret needs a name and a key: the Secret holding the service's bearer token" $i) -}}
{{- end -}}
{{- $e := dict "canvas" $c.canvas "owner" $c.owner "name" $c.name "base_url" $c.baseUrl "allow" $c.allow "token_env" (printf "SCRIM_CONNECTION_TOKEN_%d" $i) -}}
{{- with $c.timeout -}}{{- $_ := set $e "timeout" . -}}{{- end -}}
{{- if hasKey $c "maxRequestBytes" -}}{{- $_ := set $e "max_request_bytes" (int64 $c.maxRequestBytes) -}}{{- end -}}
{{- if hasKey $c "maxResponseBytes" -}}{{- $_ := set $e "max_response_bytes" (int64 $c.maxResponseBytes) -}}{{- end -}}
{{- $out = append $out $e -}}
{{- end -}}
{{- toPrettyJson (dict "connections" $out) -}}
{{- end -}}
