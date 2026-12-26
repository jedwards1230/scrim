# scrim Helm chart

Deploys scrim as **two workloads from one chart**:

| Workload | State | Role | Auth role |
|---|---|---|---|
| `hub` | **Stateful** — owns the canvases on a PVC | Serves the browser UI and the machine API | OIDC **relying party**: initiates login (client secret, redirect URL, session cookie) |
| `mcp` | **Stateless** — no PVC, read-only root | Runs the same image with the `mcp` verb; drives the hub's machine API with the attestor (or, without OAuth, the push token — see [The mcp workload's hub credential](#the-mcp-workloads-hub-credential)) | OAuth **resource server**: validates a bearer JWT someone else minted (audience + JWKS); never logs anyone in |

Both run the same image. The hub uses the image's default entrypoint; `mcp`
overrides the command.

## Why two workloads and not one

`mcp` is the internet-reachable component. Keeping it separate means the process
that terminates untrusted traffic holds **no user data**, has **no PVC**, and runs
with a **read-only root filesystem** — it can only reach canvases by calling the
hub's API with a token. Merging them would mount the canvas volume into that
process. `mcp.enabled` without `hub.enabled` is rejected at template time, because
the MCP server is a client of the hub, not a standalone service.

## Two auth surfaces, not one setting

`hub.oidc.*` and `mcp.oauth.*` are **opposite ends of OAuth** and share almost no
fields. A relying party has a client secret and a callback; a resource server has
an audience and a JWKS. This is why they need two IdP clients, not one.

`mcp.oauth.audience` is a **stable contract value**. It stays constant across an
IdP migration — only `issuer` moves. Don't change it to match a new provider's
naming.

## The mcp workload's hub credential

`mcp.hubCredential` picks what the `mcp` pod presents to the hub:

| Value | The `mcp` pod gets | When |
|---|---|---|
| `attestor` | `SCRIM_ATTESTOR_TOKEN` only — **no admin token** | OAuth authenticates each caller (`mcp.oauth.issuer`, or `SCRIM_MCP_OAUTH_*` via `mcp.envFrom`) |
| `pushToken` | `SCRIM_PUSH_TOKEN` | No OAuth: whoever reaches `/mcp` acts as admin. **Render fails** with `mcp.oauth.issuer` set |
| `""` (default) | `pushToken` when `mcp.oauth.issuer` is unset; **render fails** when it is set | — |

The [attestor](../../../docs/identity.md#the-attestor-credential) can only speak
for the person a call authenticated as: the hub honors it only with a complete
forwarded actor, never as admin, so a compromised `mcp` pod is not an admin
compromise. With `attestor` the hub pod reads the same key, and the chart
refuses to render if nothing could authenticate a caller (no `mcp.oauth.issuer`
and no `mcp.envFrom`). It also refuses an attestor install that would put the
admin token back in the pod some other way: an `mcp.envFrom` entry naming the
tokens Secret (every key in it becomes an env var), or an `mcp.extraEnv` entry
for the push token. An `mcp.envFrom` entry naming `secrets.attestorSecret` is
refused too, since the chart can't see what else that Secret holds. Keep what
the `mcp` needs from a Secret in a Secret of its own, and never put the push token in any Secret that `mcp.envFrom` names.

The hub's reference to the attestor key is `optional`. The hub uses the
`Recreate` strategy, so a key missing from the Secret must not stop the new hub
pod from starting: the hub then just doesn't accept the attestor, and the `mcp`
pod (whose reference is required) waits for the key rather than falling back to
another credential.

**Upgrading an OAuth install.** With `mcp.oauth.issuer` set and
`mcp.hubCredential` unset, the render fails with a message naming the Secret
and key to add — on purpose, so an upgrade doesn't silently need a key that isn't
there. With `mcp.hubCredential: pushToken` it fails too: the admin push token
speaks for no person, and scrim mcp refuses to start on it with OAuth. To
migrate:

1. Add `SCRIM_ATTESTOR_TOKEN` (a fresh random value, distinct from the push
   token) to the tokens Secret, or put it in a Secret of its own and name it in
   `secrets.attestorSecret` (then the `mcp` pod references no Secret that holds
   the admin token).
2. Set `mcp.hubCredential: attestor` and sync. Both pods restart; the hub now
   accepts the attestor, and the `mcp` pod no longer has the push token.

An Accounts hub accepts agents only for people who have signed in to the hub
once in a browser.

## Hub mode

The hub runs in one of two [modes](../../../docs/hub.md#hub-modes), and
`hub.oidc.issuer` selects it:

- **Open** (issuer empty): no accounts. `hub.allowCidrs` and the optional read
  token gate browser reads, and the push token is the root write credential
  (any device token on an Open hub is minted with it).
- **Accounts** (issuer set): people sign in through OIDC and own their canvases.
  The push token is recovery-only there: it reads, fixes, transfers and
  migrates, and creates no canvas or device. Ownership, sharing and devices go
  by account, not email: run the
  [identity migration](../../../docs/hub.md#identity-migration) when upgrading
  to the release that enforces it. Set `hub.operatorEmail`
  (`SCRIM_OPERATOR_EMAIL`) to the account that canvases the push token created
  earlier move to, through the one-time
  [operator migration](../../../docs/hub.md#operator-migration).

`hub.mode` is optional. Leave it empty to follow the issuer, or set `open` or
`accounts` to pin the mode you expect. A pinned mode that contradicts the issuer
makes the hub refuse to start, so an issuer lost from the values can't quietly
turn an Accounts hub into an Open one. The running mode is reported as
`hub_mode` by `GET /api/status` and in the hub's startup log.

### Hub connections

A [hub connection](../../../docs/hub.md#hub-connections) lets one canvas's owner
use an HTTP service from that canvas. `hub.connections` is empty by default, and
then nothing about it renders. Each entry needs:

| Key | Value |
|---|---|
| `canvas`, `owner`, `name`, `baseUrl` | The canvas id, its owner's email address, what the canvas calls the connection, and the service's URL |
| `allow` | The allowed requests, each a `method` (`GET` or `POST`) and a `path` in which `{x}` stands for one segment |
| `existingSecret.name`, `existingSecret.key` | The Secret key holding the bearer token the hub sends. The chart never takes the token itself |
| `timeout`, `maxRequestBytes`, `maxResponseBytes` | Optional; see [the limits](../../../docs/hub.md#hub-connections) |

```yaml
hub:
  oidc:
    issuer: https://sso.example.com/realms/example   # required: owners sign in
  connections:
    - canvas: parts-board
      owner: person@example.com
      name: parts
      baseUrl: http://parts.parts.svc.cluster.local:8080
      existingSecret:
        name: scrim-parts
        key: token
      allow:
        - method: GET
          path: /v1/items/{id}
```

The chart writes them to the ConfigMap `<hub fullname>-connections` and mounts it
at `/etc/scrim`. The hub reads the file and the tokens once, at start:

- A change to `hub.connections` restarts the hub, through a checksum annotation.
  A changed Secret value doesn't, unless something like Reloader does it.
- Create the Secrets first. The hub runs with strategy `Recreate`, so a missing
  Secret key, or an entry the hub refuses, leaves **no** hub running. The render
  catches a missing or unknown key; the hub checks the rest.

Read [what a connection does not prove](../../../docs/threat-model.md#a-connection-acts-for-the-owner-not-for-a-click)
before allowing any `POST`.

If the service has a NetworkPolicy, it must admit the hub's pods. To limit what
the hub itself may reach, use `networkPolicy.hubEgress` (below).

### Probes

Both workloads use `/healthz` for liveness and readiness. The hub also serves
`/readyz`, which answers `503` while one of its state stores (`accounts.json`,
`tokens.json`, `sessions.json`, `agent-connections.json`) can't be read. Use it
for monitoring and alerts, not as the readiness probe, while the hub runs as a
single replica. Failing readiness would take the only hub out of its Service:
a broken store that affects some requests would then fail all of them, and cut
off the admin token's recovery path too. See
[Recovering a corrupt store](../../../docs/hub.md#recovering-a-corrupt-store).

## Install

```bash
helm install scrim oci://ghcr.io/jedwards1230/charts/scrim -n scrim --create-namespace
```

Use the release name `scrim` to get object names `scrim-hub` / `scrim-mcp`.

## Secrets

The chart references Secrets **by name** and never creates them:

| Value | Default name | Keys |
|---|---|---|
| `secrets.tokensSecret` | `<hub fullname>-tokens` | `SCRIM_PUSH_TOKEN`, `SCRIM_OIDC_SESSION_SECRET`, and `SCRIM_ATTESTOR_TOKEN` when `mcp.hubCredential` resolves to `attestor` |
| `secrets.attestorSecret` (only read with `mcp.hubCredential: attestor`; empty means the tokens Secret) | — | `SCRIM_ATTESTOR_TOKEN` |
| `secrets.oidcSecret` (only read when `hub.oidc.issuer` is set) | `<hub fullname>-oidc` | `SCRIM_OIDC_CLIENT_SECRET` |

The hub fullname is `<release>-hub` when the release name contains `scrim`
(release `scrim` gives `scrim-hub-tokens` / `scrim-hub-oidc`) and
`<release>-scrim-hub` otherwise (release `foo` gives `foo-scrim-hub-tokens`).
Key names are configurable under `secrets.keys.*`. The push token and session
secret are always read by the hub, even with OIDC off; the attestor key is read
by both pods only with `mcp.hubCredential: attestor`.

Create them with whatever manages secrets in your cluster:

```bash
kubectl create secret generic scrim-hub-tokens -n scrim \
  --from-literal=SCRIM_PUSH_TOKEN="$(openssl rand -hex 32)" \
  --from-literal=SCRIM_OIDC_SESSION_SECRET="$(openssl rand -hex 32)" \
  --from-literal=SCRIM_ATTESTOR_TOKEN="$(openssl rand -hex 32)"
```

To ship a secrets-operator resource (External Secrets, Sealed Secrets, a
1Password operator item, ...) with the release, put it in `extraObjects`. Each
entry is rendered through `tpl`, so it can name the Secret with
`{{ include "scrim.hubTokensSecret" . }}` / `{{ include "scrim.hubOidcSecret" . }}`.
[`ci/example-values.yaml`](ci/example-values.yaml) shows the External Secrets form.

## Storage

`hub.persistence.storageClass` is **empty by default**, which omits the field from
the PVC entirely so the cluster's default StorageClass provisions it. Set a name
only to pin a specific class.

Empty here is not the same as a literal `storageClassName: ""` on a PVC — that
would disable dynamic provisioning. The template omits the key instead.

### `dataDir` vs `persistence.mountPath`

These are two different things and collapsing them breaks the hub:

| Value | Meaning |
|---|---|
| `hub.dataDir` | Where the hub keeps canvases (`SCRIM_HUB_DATA`) |
| `hub.persistence.mountPath` | Where the volume is **mounted**. Empty ⇒ mount at `dataDir` |

The simple case is to leave `mountPath` empty: the volume root *is* the data dir.

Set `mountPath` when `dataDir` must be a **subdirectory** of the volume. That is
required whenever the volume root is root-owned — which is typical for
dynamically-provisioned storage. scrim hardens its data dir to `0700` at startup
(`config.HardenPermissions`, **fatal** on failure) and `chmod` only succeeds on a
directory the process owns. `fsGroup` fixes the group, not the owner, so a hub
running as a non-root user cannot chmod the volume root and will not boot.
Mounting at `/data` with `dataDir: /data/hub` sidesteps it — the subdirectory is
created by the process, so it owns it.

> ⚠️ **Changing this on an existing install moves where the hub looks for
> canvases.** If they live at `<volume>/hub`, then `mountPath: /data` +
> `dataDir: /data/hub` finds them. Mounting at `/data/hub` instead makes the hub
> look for `<volume>/hub/hub` — the canvases are still on disk but appear to have
> vanished.

The chart refuses to render if `dataDir` is not under `mountPath`, since that
would silently put the canvases directory outside the volume.

## Safety rails

The chart refuses to render rather than ship an open door:

- `mcp.ingress.enabled` with an empty `mcp.oauth.issuer` **fails** — that
  combination would publish an unauthenticated MCP endpoint.
- `hub`/`mcp` ingress enabled with an empty `host` fails.
- `mcp.enabled` without `hub.enabled` fails.
- `mcp.oauth.issuer` set with `mcp.hubCredential` unset fails, naming the
  attestor key to add (see [above](#the-mcp-workloads-hub-credential)).
- `mcp.oauth.issuer` set with `mcp.hubCredential: pushToken` fails: the admin
  push token speaks for no person.
- `mcp.hubCredential: attestor` with nothing to authenticate a caller fails.
- `hub.connections` without an OIDC issuer fails, and so does an entry with a
  missing or unknown key.

`NOTES.txt` warns when either component is running unauthenticated, since both
are legitimate configurations for a private network but neither should be a
surprise.

## Memory limits

Both containers get their own `resources.limits.memory` in
`SCRIM_MEMORY_LIMIT_BYTES`, through the downward API. At startup scrim sets the
Go runtime's soft memory limit to 90% of it, leaving the rest for memory
outside the Go heap. Nothing is rendered when a container has no memory limit.

The soft limit makes the garbage collector run more often as the heap nears
it. It does not prevent an OOM kill when live memory exceeds the container
limit, and it does not cap total container memory.

To choose the value yourself, set `GOMEMLIMIT` in `hub.extraEnv` or
`mcp.extraEnv`; scrim then leaves the runtime's limit as you set it. That is
the supported override. A `SCRIM_MEMORY_LIMIT_BYTES` supplied through
`hub.envFrom` or `mcp.envFrom` is ignored while the container has a memory
limit: an `env` entry wins over `envFrom`, so the chart's downward-API value is
used.

The `mcp` workload defaults to a 256Mi limit. `/mcp` admits up to 16 requests
at once with bodies up to 4 MiB, at most two of them file-tool calls, whose
responses can be larger than that: a 2 MiB file can reach about 12 MB once
JSON-escaped. While they run, memory outside the Go heap grows too: socket
buffers, goroutine stacks and the runtime's own overhead. The soft limit
cannot see that memory. In a load run within those admission limits, a 128Mi
container at the 90% soft limit was OOM-killed, and a 256Mi container at 90%
ran it with a measured peak of 253 MiB. Don't set
`mcp.resources.limits.memory` below 256Mi, and don't lower the 90% share
instead.

## Optional integrations

Everything that depends on another controller is off or empty by default:

- **Ingress** — `hub.ingress` / `mcp.ingress` are disabled. `className` is empty,
  which omits `ingressClassName` so the cluster's default IngressClass applies;
  controller- or cert-manager-specific settings go in `annotations`.
- **NetworkPolicy** — `networkPolicy.enabled` renders a namespace default-deny
  plus allows. `hubFrom` / `mcpFrom` name the peers let in (usually your ingress
  controller) and are empty by default: the hub then admits only the `mcp`
  workload, and `mcp` admits nothing until a peer is listed. Egress is
  unrestricted unless `hubEgress` lists rules (a NetworkPolicy's
  `spec.egress`). Then the hub reaches those peers, DNS and nothing else, so
  include the OIDC issuer: without it nobody can sign in.
- **Browser CIDR gate** — `hub.allowCidrs` is empty, so the hub's own default
  (loopback only) applies until you widen it. It is ignored once OIDC is on.
- **Pod annotations** — `podAnnotations` is empty. Add e.g.
  `reloader.stakater.com/auto: "true"` if you run Stakater Reloader and want
  secret rotations to restart the pods.

## Migrating from raw manifests

A Deployment's `spec.selector` is **immutable**. If you are replacing
hand-written manifests whose selector differs from this chart's
(`app.kubernetes.io/name` + `instance` + `component`), the first apply fails
with a field-immutable error. Delete the old Deployments once before the first
Helm apply; that does not touch the PVC, so canvases survive. If the existing
claim is not named `<hub fullname>-data`, set `hub.persistence.existingClaim` so
the chart binds it instead of provisioning a new one.

## Values

See [`values.yaml`](values.yaml) — every key is commented.
[`ci/example-values.yaml`](ci/example-values.yaml) is a fully-featured example
(OIDC, OAuth on `/mcp`, ingress + TLS, NetworkPolicy peers, secrets via
`extraObjects`) that CI renders on every change.
