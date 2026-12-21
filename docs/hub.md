# Hub: a shared central store

The **hub** is scrim's optional, additive layer for sharing. A localhost-only
user never runs it and sees zero difference — the default daemon path gets no
new behavior, dependencies, or HTTP surface from hub mode (enforced by
`internal/server/hub_test.go`). Reach for a hub only when you want a durable,
network-reachable store that many machines push to and others can browse.

`scrim hub` runs the exact same serving engine as `scrim serve`, but at its own
data directory and port, with a push/read-token + CIDR gate in place of the
local daemon's capability-token auth. It serves its own durable storage at its
own root (`/c/<id>/`), so every URL it produces (SSE, favicon, redirects,
relative paths) is correct with zero rewriting — clients `push` canvases to it
rather than the hub reading from a remote filesystem.

```bash
scrim hub --push-token "$(openssl rand -hex 32)" --allow 192.168.1.0/24
```

## Local vs. hub

|                | Local daemon                      | Hub                                    |
|----------------|-----------------------------------|----------------------------------------|
| Purpose        | Live preview on *this* machine    | Durable, shared store for many machines |
| Starts         | Self-starts on first verb         | Run explicitly (`scrim hub`, container) |
| Data dir       | `~/.scrim`                        | `~/.scrim-hub` (`--data`, `/data` in the container) |
| Bind / port    | `127.0.0.1:7777`                  | `0.0.0.0:7788`                          |
| Reads gated by | Capability token → cookie         | CIDR allowlist (+ optional read token) on an [Open](#hub-modes) hub, OIDC login on an [Accounts](#hub-modes) hub |
| Writes gated by| Same token                        | Push bearer token (required, fail-closed) |
| Content source | Files you edit on disk (live)     | Whatever was last `push`ed, or authored directly over the machine API (`PUT`/`PATCH .../files/...`, `POST .../copy`) |
| Lifecycle      | Idles out after `--idle-timeout`  | Long-lived (idle-exit disabled)         |
| mDNS           | On when bound beyond loopback     | Off by default                          |
| Deep canvas paths | Served directly (`/c/<id>/page2.html`) | Never on the hub's origin: a page navigation is redirected into the shell, anything else is CSP-sandboxed |

Both run happily on one box — separate data dirs and ports by design. `push` is
the only bridge between the two, and it's explicit per-canvas.

### Canvas pages on a hub

Every canvas a hub serves runs on an opaque origin, so canvas script can never
act as the signed-in viewer. The shell at `/c/<id>/` frames the canvas in a
sandboxed iframe. A browser opening a deeper page directly (`/c/<id>/page2.html`)
is redirected to `/c/<id>/?page=page2.html` (the page's own query string, if
any, rides separately as `pq`), and the shell frames that page instead of the
root. Links between a canvas's pages keep working inside the
frame. Any other request for a deep path, such as `curl` or an agent reading
back its own output (no `Sec-Fetch-Dest: document`), gets the file's bytes with
`Content-Security-Policy: sandbox` and `X-Content-Type-Options: nosniff`. The
shell sends `Content-Security-Policy: frame-src 'self'`, so its frame only ever
holds this hub's pages. An authored `favicon.ico` and the machine API's file
read (`GET /api/canvases/<id>/files/<path>`, which a browser session may also
call) are sandboxed the same way. The local daemon keeps serving deep paths directly.
Rationale: [threat model](threat-model.md#canvas-script-never-runs-on-the-hubs-origin).

## Hub modes

A hub runs in one of two modes. An **Open** hub has no accounts: whoever passes
the network gate (the CIDR allowlist, plus the read token if you set one) can
read every canvas, and the admin push token is the root write credential.
An **Accounts** hub has people: they sign in through OIDC, each canvas belongs to
the person who made it and is private until shared, and writes come from a
person's own user tokens and browser session. You pick the mode by whether you
configure OIDC: set `--oidc-issuer` and the hub runs Accounts, leave it unset and
the hub runs Open.

|                    | Open                                         | Accounts                                     |
|--------------------|----------------------------------------------|----------------------------------------------|
| Selected by        | No `--oidc-issuer`                           | `--oidc-issuer` (plus client id/secret, redirect URL) |
| Who reads          | Anyone inside `--allow`, plus `--read-token` if set | Signed-in people, each seeing their own canvases and those shared with them |
| Who writes         | The admin push token, and any user tokens minted with it | User tokens and browser sessions, plus the admin push token |
| Canvas ownership   | Recorded, but not enforced on reads          | Enforced: private to the owner until shared  |
| Credentials        | Admin push token (can mint user tokens for a named owner), optional read token, optional attestor | Admin push token, OIDC browser sessions, user tokens, optional attestor |

`--mode open|accounts` (env `SCRIM_HUB_MODE`) is optional and only pins the mode
you expect. The hub refuses to start when it contradicts the config: `open` with
`--oidc-issuer` set, or `accounts` without it. Pinning `accounts` means a
deployment that loses its issuer setting fails loudly instead of coming up as an
Open hub. The hub prints its mode at startup and reports it as `hub_mode` in
[`GET /api/status`](#machine-api-reference).

On an Open hub the admin push token is the root write credential, so it always
keeps create there. An Open hub has no sign-in, so the self-service path for
minting user tokens (the Devices & access page, which needs a browser session)
is unavailable. The admin push token can still mint them for a named owner with
`POST /api/tokens`. User tokens minted while the hub ran Accounts keep working
if it later runs Open, so revoke any that should stop working before you switch.
The admin token's role on Accounts hubs is tracked in [#184](https://github.com/jedwards1230/scrim/issues/184).

## Hub flags

- `--data DIR` (env `SCRIM_HUB_DATA`, default `~/.scrim-hub`) — deliberately
  separate from the local daemon's `~/.scrim`, so both can run on one box.
- `--host` defaults to `0.0.0.0` — a hub binds beyond loopback by design; the
  CIDR allowlist below is the read security, not the bind address.
- `--port` (env `SCRIM_PORT`) defaults to `7788` — distinct from the local
  daemon's `7777`.
- `--push-token TOKEN` (env `SCRIM_PUSH_TOKEN`) is **required**: a hub fails
  closed (refuses to start) with no push token, rather than ever running a
  write-accepting server with no write gate.
- `--read-token TOKEN` (env `SCRIM_READ_TOKEN`) is optional, and additionally
  gates reads once the CIDR check below passes.
- `--attestor-token-file PATH` (env `SCRIM_ATTESTOR_TOKEN_FILE`), or
  `--attestor-token TOKEN` (env `SCRIM_ATTESTOR_TOKEN`; the file wins), is
  optional and turns on the [attestor credential](identity.md#the-attestor-credential)
  that `scrim mcp` presents instead of the admin push token. It must differ from
  the push and read tokens (the hub refuses to start otherwise), and an
  unreadable or empty file refuses to start too.
- `--allow CIDR[,CIDR...]` (env `SCRIM_HUB_ALLOW`) is the read allowlist,
  checked against the client's `RemoteAddr` (never `X-Forwarded-For` — that's
  trivially spoofable; a trusted-proxy layer is a later phase). Defaults to
  loopback-only (`127.0.0.0/8,::1/128`) when unset.
- The push token is a standard bearer credential (`Authorization: Bearer
  <token>`) and is **not** subject to the CIDR allowlist, since a legitimate
  machine client is commonly outside the read allowlist entirely (e.g. a laptop
  or in-cluster MCP server pushing to a hub it isn't itself permitted to browse
  from).
- Because a hub binds beyond loopback, hub mode adds two resource-exhaustion
  guards the local daemon doesn't have: request read timeouts
  (`ReadTimeout` 60s / `IdleTimeout` 120s, so a slow-trickle body can't pin a
  connection forever — SSE responses stay unbounded, `WriteTimeout` is 0) and a
  concurrent SSE (live-reload) connection cap (256 total, 32 per canvas;
  `/c/<id>/__events` returns 503 past the ceiling). Both are hub-only, so the
  local daemon is byte-identical.
- `--mode open|accounts` (env `SCRIM_HUB_MODE`) is optional and pins the
  [hub mode](#hub-modes). Unset, the mode follows `--oidc-issuer`; a value that
  contradicts it refuses to start.
- The hub is long-lived by default (`--idle-timeout` defaults to disabled) and
  doesn't advertise over mDNS by default (`--no-mdns` defaults to true).

The push token is **read+write, not write-only**, and is the hub's
admin/bootstrap credential — see the [threat model](threat-model.md#push-token-is-admin-readwrite)
for what that means and how to size its trust. It is for the operator, CI, and
recovery, **not** for agents publishing canvases to people: everything it creates
is owned by the pseudo-principal `admin`, which no person can sign in as (see
[Which token should an agent use](#which-token-should-an-agent-use)).

For OIDC login, per-user tokens, ownership, and sharing, see
[identity.md](identity.md).

## Push

`scrim push <id> --to URL [--token TOKEN] [--watch]` tars a **local** canvas
directory (read straight off disk via `--dir`/`SCRIM_DIR` — it never talks to a
local daemon) and POSTs it to a hub's push endpoint, printing the hub's canvas
URL on success. The hub extracts it into a staged temp dir (outside the
servable canvases tree) and atomically swaps it into place — one clean
filesystem event, one SSE reload, never a partial-serve.

The token is, in order: `--token`, else `SCRIM_PUSH_TOKEN`, else the login
[`scrim login`](#signing-in-scrim-login) stored for that hub. It is a
[device token](identity.md#devices-device-tokens) or the admin push token, and
**it decides who owns the canvas**: a new canvas is owned by the
principal the token resolves to (a re-push keeps the existing owner). `--watch`
re-pushes on every local change (200ms debounce) until interrupted. `push` never
launches a browser.

stdout carries exactly the canvas URL, so `url=$(scrim push …)` is safe. The
hub's answer about ownership goes to stderr: who owns the canvas, who can see
it, and a warning when nobody signed in can.

```console
$ scrim push report --to https://scrim.example --token "$USER_TOKEN"
https://scrim.example/c/report/
owner: alice@example.com
visible to: only alice@example.com

$ scrim push report --to https://scrim.example --token "$ADMIN_PUSH_TOKEN"
https://scrim.example/c/report/
owner: admin
visible to: no signed-in person (owned by the hub admin token and not shared)
warning: owned by the hub admin token: no signed-in person can see this canvas, including whoever you made it for. Push with a user token from https://scrim.example/tokens so a person owns it, or share it (share_canvas). A re-push keeps the existing owner, so remove the canvas first or use a new id.
```

The same `owner` and `visibility` fields come back on the push, create, and
copy responses of the [machine API](#machine-api-reference). The warning
appears only on a hub with OIDC: without it, visibility is not enforced and every
canvas is visible to anyone past the CIDR/read-token gate, whoever owns it.

### Signing in: scrim login

```bash
scrim login --hub https://scrim.example [--name NAME] [--no-browser]
scrim login --hub https://scrim.example --token-stdin < device-token.txt
scrim whoami [--hub URL]
scrim logout [--hub URL]
```

`scrim login` makes the machine one of your
[devices](identity.md#devices-device-tokens) on an Accounts hub, without
copying a token by hand. It listens on a random loopback port, opens
`<hub>/cli/login` in your browser (or prints it with `--no-browser`), and the
hub shows a confirmation page naming the device and the port. Continue sends you
to the identity provider for a fresh sign-in; the hub then redirects to the
loopback port with a one-time code, which the CLI exchanges (with its PKCE
verifier) for the device token. The device is named after the machine's hostname
plus `scrim cli` unless `--name` says otherwise, and it appears on your Devices
& access page like any other. Details and the reasoning are in
[identity.md](identity.md#scrim-login).

`--token-stdin` stores a device token you minted on the Devices & access page
instead, for SSH sessions and other places without a browser on the same
machine. It also works against an Open hub (with an admin-minted device). The
hub is asked about the token first: one it refuses, or the admin push token, is
not stored.

Logins live in one file, `<user config dir>/scrim/credentials.json`
(`$XDG_CONFIG_HOME` or `~/.config` on Linux, `~/Library/Application Support` on
macOS, `%AppData%` on Windows), one entry per hub keyed by its normalized URL,
so you can be logged in to several hubs at once. The file is written atomically
and owner-only (`0600`; on Windows an owner-only ACL), and scrim refuses to read
it if its permissions have been loosened. `SCRIM_CREDENTIALS_FILE` points
elsewhere; a directory you name that way is created `0700` if missing but never
re-permissioned. `scrim login` checks it can write the file before you sign
in. There is no OS keyring integration.

`scrim whoami` asks the hub who the token is: account (email and IdP `sub`),
device name and id, and expiry. With the hub down it prints the stored login,
labeled as such, and exits 1. `scrim logout` revokes the device on the hub
(`POST /api/logout`, which a device can call only on itself) and removes the
local entry. If the hub can't be reached it still removes the entry and says the
device is still active there, so you can revoke it from the Devices page.
`whoami` and `logout` pick the hub automatically when only one login is stored.

**Which credential wins.** Every client verb that talks to a hub resolves its
token the same way: an explicit flag (`scrim push --token`, `scrim mcp
--hub-token-file`), then `SCRIM_PUSH_TOKEN`, then the stored login. Explicit
beats ambient beats remembered, so a CI job or a Kubernetes Secret that sets the
env keeps working on a machine that also has a login. When a flag or the env
shadows a different stored login for the same hub, the CLI says so on stderr.
`scrim push` and `scrim mcp --hub` on stdio read the stored login; `scrim mcp
--http` does not (it is a shared server and takes only an explicit credential).

An older client that pushes with no token gets a `401` whose message says to
run `scrim login`.

### Which token should an agent use

A **device token** (the API calls it a user token) of the person the canvas is
for: from [`scrim login`](#signing-in-scrim-login) on their machine, or minted
on the hub's Devices & access page (`<hub>/tokens`) while signed in. The agent is then a [device of that person](identity.md#devices-device-tokens):
canvases it creates are theirs and owner-only until shared, so they can open
them, and the agent can share them exactly as the person could. A device stops
working after 90 days unused and a year after it was minted; revoke it from the
same page to cut it off at once. The admin push token is the wrong credential
for this: on a hub with OIDC, an admin-owned canvas that isn't shared is
invisible to every signed-in person, including the one who asked for it, while
every step of the push reports success. Keep the admin token for the operator,
CI, and recovery.

## Container image

A multi-arch (amd64/arm64) container image running `scrim hub` against a
`/data` volume is published to GHCR on every release:

```bash
docker run -p 7788:7788 -v scrim-hub-data:/data ghcr.io/jedwards1230/scrim:latest \
  --push-token "$(openssl rand -hex 32)" --allow 192.168.1.0/24
```

(Or build it yourself from the repo's `Dockerfile`: `docker build -t scrim-hub .`)

For Kubernetes, use the Helm chart at
[`deploy/charts/scrim`](../deploy/charts/scrim/README.md)
(`helm install scrim oci://ghcr.io/jedwards1230/charts/scrim`). The hub itself
stays fully usable standalone, chart or no chart.

## Machine API reference

The hub's machine API — the bearer-gated HTTP surface `scrim mcp --hub` drives
(canvas CRUD, per-file read/write/edit, push, copy, and snapshots) — is
documented as a hand-authored OpenAPI 3.1 spec at
[`../api/openapi.yaml`](../api/openapi.yaml). It is the canonical route
reference and is kept current with the handlers (a CI `vacuum lint` gate guards
its validity).

A running hub also serves the spec at `GET /api/openapi.yaml` (embedded in the
binary, gate-exempt, hub-only), so standard OpenAPI tooling can read the
contract straight from a live instance — `curl http://<hub>/api/openapi.yaml`.
Only YAML is served (scrim adds no YAML-to-JSON dependency; modern tools read
YAML natively).

The machine API is gated by a bearer token on **every** call, reads included,
separate from the browser read gate (CIDR/read-token or OIDC). The admin push
token is the credential that always suffices: it authorizes any method on any
hub. A [user token](identity.md#ownership-sharing--tokens) authorizes writes
the same way, but only authorizes *reads* on a hub configured with OIDC — with
no OIDC, every non-admin GET falls through to the browser read gate, which
inspects the client IP and the read token and never the bearer, so a user token
buys nothing there. Under OIDC, per-canvas machine-API reads are additionally
visibility-filtered: a user token only sees canvases its owner may view.

File PUTs may carry a
`Content-Encoding: gzip` body and GETs an `Accept-Encoding: gzip` request; the
hub inflates/deflates transparently (the per-file cap applies to the decoded
size).
