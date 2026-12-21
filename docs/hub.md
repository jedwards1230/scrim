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

Both run happily on one box — separate data dirs and ports by design. `push` is
the only bridge between the two, and it's explicit per-canvas.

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
| Credentials        | Admin push token (can mint user tokens for a named owner), optional read token | Admin push token, OIDC browser sessions, user tokens |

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

`scrim push <id> --to URL --token TOKEN [--watch]` tars a **local** canvas
directory (read straight off disk via `--dir`/`SCRIM_DIR` — it never talks to a
local daemon) and POSTs it to a hub's push endpoint, printing the hub's canvas
URL on success. The hub extracts it into a staged temp dir (outside the
servable canvases tree) and atomically swaps it into place — one clean
filesystem event, one SSE reload, never a partial-serve.

`TOKEN` is a [user token](identity.md#ownership-sharing--tokens) or the admin
push token, and **it decides who owns the canvas**: a new canvas is owned by the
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

### Which token should an agent use

A **user token**, minted by the person the canvas is for on the hub's Devices &
access page (`<hub>/tokens`) while signed in. Canvases it creates are that
person's, so they can open them, and it can carry `auto_share` grants for
everyone else who should see them. The admin push token is the wrong credential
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

## Canvas storage

A canvas framed by the shell runs on an opaque origin, so `localStorage`,
`sessionStorage`, IndexedDB and cookies all throw inside it. On a hub, a canvas
gets **`scrim.storage`** instead: a small promise API injected at the top of the
framed page.

```js
await scrim.storage.set("prefs", { theme: "dark" });           // viewer scope
const prefs = await scrim.storage.get("prefs");                 // null when unset
await scrim.storage.set("board", cells, { scope: "shared" });
const keys = await scrim.storage.list({ scope: "shared" });    // [{key, size}]
await scrim.storage.delete("prefs");
```

The canvas never holds a credential. Its client posts each call to the shell
page, which checks the message came from its own frame and carries that frame's
bridge nonce (so a page navigated into the frame can't use it), makes the call against
`/api/canvases/<its own id>/data/...` with the viewer's session, and posts the
result back. Script in the framed canvas can reach its own canvas's data and
nothing else. That holds for the frame only: a deeper canvas path opened
directly (`/c/<id>/page.html`) still runs unsandboxed on the hub's origin with
the viewer's session, so script there can call these routes for any canvas the
viewer can see, like the rest of the session plane. See
[threat-model.md](threat-model.md#canvas-script-is-sandboxed-in-the-shell-not-on-deep-paths).

There are two scopes:

- **`viewer`** (the default) is private to the signed-in viewer, one copy per
  person per canvas, keyed by their IdP subject (`sub`) rather than their
  email. It is the replacement for `localStorage`. Only a browser
  session has one: a share-link visitor and every visitor to an **Open** hub
  have no principal, so calls reject with code `login_required`.
- **`shared`** is one copy per canvas. Anyone who can view the canvas reads it.
  Writing it needs write access to the canvas, so on an Open hub, where the
  browser plane is read-only, a browser can read it but not write it.

Who may do what in each scope is in
[identity.md](identity.md#canvas-storage-who-reads-and-writes).

**Limits.** Keys are 1-128 characters of `A-Z a-z 0-9 . _ : -`, starting with a
letter or digit. A value is any JSON document up to 64 KiB, nested at most 32
levels deep. A scope holds at most
256 keys and 512 KiB, and a canvas at most 4 MiB across all its scopes. Each
caller gets a burst of 120 requests, refilling at 20 a second; past that the hub
answers `429` with `Retry-After`. Failures reject with an `Error` whose `.code`
names the reason (`quota_exceeded`, `forbidden`, `rate_limited`, ...).

**Lifecycle.** Data belongs to the canvas id:

- Deleting the canvas deletes its data, every scope and every viewer.
- A **copy** starts with no data. An overwriting copy replaces the target's
  files but keeps the target's own data.
- **Snapshots** and **revert** cover files only. Data is not versioned, and a
  revert leaves it as it is.
- A **push** replaces files and leaves data alone.
- A viewer who loses access keeps their `viewer` data on disk but cannot reach
  it. Re-sharing with them brings it back.

**Storage.** Each canvas's data is one JSON file,
`<dir>/meta/canvas-data/<id>.json` (mode `0600`), written atomically and cached
in memory. It fails closed per canvas: a file that exists but cannot be read
answers `503 storage_unavailable` for that canvas until it is repaired and the
hub restarts, or the canvas is deleted. A missing file is empty data. At startup
the hub moves aside data whose canvas directory is confirmed gone, into
`<dir>/meta/canvas-data/orphaned/<id>.<unix-nanos>.json`, so a canvas deleted out
of band never hands its data to a later canvas with the same id. It moves rather
than deletes, and sweeps nothing when the canvases directory can't be listed, so
a volume that is missing or unreadable at boot costs no data.

**Machine API.** An agent reads and writes a canvas's `shared` data with the
credential it already pushes with (`GET`/`PUT`/`DELETE
/api/canvases/{id}/data/shared/{key}`, `GET /api/canvases/{id}/data/shared` to
list), for example to seed a canvas before a person opens it. The `viewer` scope
is browser-only. There is no MCP tool for it yet (#201).

**The local daemon has none of this.** Its frames get no `scrim.storage`
client and it serves no storage routes, so a canvas meant for both should
feature-detect `window.scrim?.storage` and fall back to memory.

## Machine API reference

The hub's machine API — the bearer-gated HTTP surface `scrim mcp --hub` drives
(canvas CRUD, per-file read/write/edit, push, copy, snapshots, and canvas
storage) — is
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
