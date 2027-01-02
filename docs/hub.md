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

The route boundary is in [`internal/server/routes.go`](../internal/server/routes.go).
`server.NewHub` enables push, hub-only file/copy/snapshot APIs, feedback, storage,
readiness, and identity routes according to hub mode. Those routes are not
registered by `server.New`; a 404, rather than a rejected auth check, is part
of the boundary. The local daemon still uses `withAuth` without a CIDR check.
[`TestDefaultServerHasNoHubSurface`](../internal/server/hub_test.go) tests
representative routes and the local auth boundary. See the
[machine API reference](#machine-api-reference) for the hub endpoints and
[Identity](identity.md) for browser-session and bearer permissions.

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
call) are sandboxed the same way. The local daemon does the same, except that it
serves a PDF without the sandbox.
Rationale: [threat model](threat-model.md#canvas-script-never-runs-on-the-hubs-origin).

The [rendered view of a file](cli.md#file-views) (`?view`) follows the same
rules. Opening `/c/<id>/notes.md?view` in a browser redirects into the shell,
which frames the rendered page, so it works for anyone who may see the canvas,
including through a share link. Any other request gets the rendered page with the
same sandbox and `nosniff` headers.

Other sites can't embed the hub's pages: the gallery, a canvas at `/c/<id>/` and
the rest of the hub refuse to load in a frame. Link to a canvas instead.

### Gallery previews

The hub gallery shows a passive preview of each canvas you can see. Your
browser renders the canvas itself, not a screenshot captured by the hub. The
preview can show the HTML or Markdown index, a rendered view of a single
posted file, or the usual waiting page when there's nothing to show yet. File
types that can't be rendered show the usual download page.

Preview scripts don't run, external assets don't load, and browsing the
gallery doesn't count as viewing a canvas. Styles and images supplied with
the canvas can still appear. Open the canvas for the full interactive view,
including live reload. The local daemon's gallery has no inline previews.

On an Accounts hub, each card shows your role: **Owner**, **Editor**,
**Commenter** or **Viewer**. Someone else's canvas also names its owner, and
yours says **Shared** once anyone else has access. The **⋯** menu on your own
cards has **Share** and **Delete**. Deleting asks first, then removes the
canvas for everyone. It goes to [Recently deleted](#recently-deleted), where you
can restore it for 30 days unless the hub is set otherwise. The link to it is at
the top of the gallery.

### Canvas labels

The hub gallery shows labels on every card. Search by canvas name or
description, filter by label (or show only unlabeled canvases), and sort by
title or last update. Anyone who can open a canvas, including a share-link
viewer, can also see its labels in the title menu.

On an Accounts hub, Owners and Editors can edit labels from the gallery.
Choose an existing label drawn only from canvases you can see, or type a new
one. Names are case-sensitive and limited to 48 characters of visible text;
a canvas can carry up to 20 labels. Labels belong to the canvas, not a
content version: pushing files, restoring an earlier version or copying over
a canvas keeps its existing labels. Duplicating to a new canvas copies them.

Commenters can suggest a label when posting or replying. A suggestion is
part of the comment, not an applied label. An Editor can select **Apply label**
in the discussion to add it without changing the comment. Agents with Edit
access can also add or remove labels with the hub MCP tool
`update_canvas_labels` or `PATCH /api/canvases/{id}/labels`.

## Hub modes

A hub runs in one of two modes. An **Open** hub has no accounts: whoever passes
the network gate (the CIDR allowlist, plus the read token if you set one) can
read every canvas, and the admin push token is the root write credential. An
**Accounts** hub has people: they sign in through OIDC, each canvas belongs to
the person who made it and is private until shared, and writes come from a
person's own devices, agents and browser sessions, with the admin push token
kept for recovery. You pick the mode by whether you configure OIDC: set
`--oidc-issuer` and the hub runs Accounts, leave it unset and the hub runs Open.

|                    | Open                                         | Accounts                                     |
|--------------------|----------------------------------------------|----------------------------------------------|
| Selected by        | No `--oidc-issuer`                           | `--oidc-issuer` (plus client id/secret, redirect URL) |
| Who reads          | Anyone inside `--allow`, plus `--read-token` if set | Signed-in people, each seeing their own canvases and those shared with them |
| Who writes         | The admin push token, any devices minted with it, and a shared `scrim mcp` for its callers | People, through their devices, agents and browser sessions; the admin push token fixes existing canvases but creates none |
| Canvas ownership   | Recorded, but not enforced on reads          | Enforced: private to the owner until shared  |

Which credentials each mode accepts is in the
[credential table](identity.md#credentials).

`--mode open|accounts` (env `SCRIM_HUB_MODE`) is optional and only pins the mode
you expect. The hub refuses to start when it contradicts the config: `open` with
`--oidc-issuer` set, or `accounts` without it. Pinning `accounts` means a
deployment that loses its issuer setting fails loudly instead of coming up as an
Open hub. The hub prints its mode at startup and reports it as `hub_mode` in
[`GET /api/status`](#machine-api-reference).

On an Open hub the admin push token is the root write credential, so it always
keeps create there. An Open hub has no sign-in, so the self-service path for
making a device (`scrim login`, or the Devices & access page) is unavailable.
The admin push token can still mint a device token for a named owner with
`POST /api/tokens`. Device tokens minted while the hub ran Accounts keep working if it
later runs Open, so revoke any that should stop working before you switch.

On an Accounts hub the admin push token is **recovery-only**: it reads, fixes,
transfers and migrates, and creates nothing. A canvas create, a push or copy to
an id that does not exist, and `POST /api/tokens` (minting a device) answer
`403` with a message to run `scrim login`, since a canvas belongs to the person
who creates it and a device to the person it acts as. Pushing to, editing,
copying over, sharing, snapshotting, reverting and deleting an existing canvas
all still work, which is what recovery needs. Moving a canvas to a person is the
admin token's alone, through a transfer or the one-time
[operator migration](#operator-migration). The full table is in
[identity.md](identity.md#the-admin-push-token-is-recovery-only-on-an-accounts-hub).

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
  `/c/<id>/__events` returns 503 past the ceiling). On an Accounts hub one
  person can hold at most half of either cap, and so can everyone who isn't
  signed in together, so nobody can use up live reload for the rest.
  Both guards are hub-only, so the
  local daemon is byte-identical.
- `--mode open|accounts` (env `SCRIM_HUB_MODE`) is optional and pins the
  [hub mode](#hub-modes). Unset, the mode follows `--oidc-issuer`; a value that
  contradicts it refuses to start.
- `--disable-capabilities` (env `SCRIM_HUB_DISABLE_CAPABILITIES`) restricts
  [optional features](#canvas-capabilities) by name, hub-wide or on one canvas.
- `--operator-email EMAIL` (env `SCRIM_OPERATOR_EMAIL`) names the operator's
  account on an Accounts hub: the account the
  [operator migration](#operator-migration) moves admin-owned canvases to. The
  hub warns that it is ignored on an Open hub.
- `--telemetry LIST` (env `SCRIM_HUB_TELEMETRY`) sends metrics, traces and
  browser timings to an [OpenTelemetry collector](#telemetry). Off by default.
- `--tool-servers-file PATH` (env `SCRIM_TOOL_SERVERS_FILE`) and
  `--tool-secret-file PATH` (env `SCRIM_TOOL_SECRET_FILE`) let people
  [connect their own logins](#tool-connections) to remote MCP servers you list, and
  [pages read from them](#pages-that-read-tools). Off
  by default; both or neither, and Accounts hubs only.
- `--tool-page-authors EMAIL,…` (env `SCRIM_TOOL_PAGE_AUTHORS`) lists the
  [trusted authors](#trusted-authors): whose pages may read as whoever looks at them.
  Without it, a page reads only for a viewer who is its one author.
- `--deleted-retention DURATION` (env `SCRIM_HUB_DELETED_RETENTION`, default
  `720h`, which is 30 days) is how long a deleted canvas stays in
  [Recently deleted](#recently-deleted). `0` deletes at once.
- The hub is long-lived by default (`--idle-timeout` defaults to disabled) and
  doesn't advertise over mDNS by default (`--no-mdns` defaults to true).

The push token is **read+write, not write-only**, and is the hub's
admin/bootstrap credential — see the [threat model](threat-model.md#push-token-is-admin-readwrite)
for what that means and how to size its trust. It is for the operator, CI, and
recovery, **not** for agents publishing canvases to people. On an Accounts hub
it cannot create a canvas at all; on an Open hub, everything it creates is owned
by the pseudo-principal `admin` (see
[Which token should an agent use](#which-token-should-an-agent-use)).

For the device model, every credential, OIDC login, ownership and sharing, see
[identity.md](identity.md).

## Push

`scrim push <id> --to URL [--token TOKEN] [--expected-version VERSION | --watch]` tars a **local** canvas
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
re-pushes on every local change (200ms debounce) until interrupted or the hub requires a version. `push` never
launches a browser.

stdout carries exactly the canvas URL, so `url=$(scrim push …)` is safe. The
hub's answer about ownership goes to stderr: who owns the canvas, who can see
it, and a warning when nobody signed in can.

```console
$ scrim push report --to https://scrim.example --token "$USER_TOKEN"
https://scrim.example/c/report/
owner: alice@example.com
visible to: only alice@example.com

$ scrim push legacy-report --to https://scrim.example --token "$ADMIN_PUSH_TOKEN"
https://scrim.example/c/legacy-report/
owner: admin
visible to: no signed-in person (owned by the hub admin token and not shared)
warning: owned by the hub admin token: no signed-in person can see this canvas, including whoever it was made for. The hub operator can move it to that person (a transfer, or the operator migration), or share it (share_canvas). New canvases need a device token: run `scrim login`, or use one from https://scrim.example/tokens.
```

The same `owner` and `visibility` fields come back on the push, create, and
copy responses of the [machine API](#machine-api-reference). The warning
appears only on a hub with OIDC, and there only for an existing admin-owned
canvas the admin token is fixing (it can create none; move such a canvas to a
person with the [operator migration](#operator-migration)). Without OIDC,
visibility is not enforced and every canvas is visible to anyone past the
CIDR/read-token gate, whoever owns it.

`scrim post <file|-> --to URL` publishes a single file the same way, with the
same token order and the same ownership report on stderr, without making a local
canvas first. Updating a canvas takes the same role as a push (owner or Editor),
and with any Editor grant the same `--expected-version`.

It is one request, `PUT /api/push/{id}`. The hub refuses it with `409` when the
canvas holds anything other than that file, and decides this while the canvas is
locked, so a file someone adds at the same moment is never lost. Like a push, it
needs write access only: a device can post to an Open hub whose `--allow` or
`--read-token` keeps it from reading.

**Posting needs a hub with this request.** An older hub answers `405`, and scrim
reports that the hub is too old and changes nothing. It never falls back to a
push, which would replace the whole canvas. See
[Posting a file](cli.md#posting-a-file).

**Redirects are refused.** If the hub's URL answers with a redirect, `push`,
`post` and every other command that uses a hub token stop with an error.
Following one could hand the token to another server, or turn an upload into a
plain `GET`. Give the hub's final URL (usually `https://`).
A plain `http://` URL to another machine works but prints a warning, since the
token then travels unencrypted.

### Signing in: scrim login

```bash
scrim login --hub https://scrim.example [--name NAME] [--no-browser] [--keep-old]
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
plus `scrim cli` unless `--name` says otherwise (at most 100 bytes, without
control or text-direction characters), and it appears on your Devices & access
page like any other. Details and the reasoning are in
[identity.md](identity.md#scrim-login).

**Signing in again replaces the old device.** Once the new login is saved, the
device an earlier browser login made for that hub is revoked, since nothing holds
its token any more. Restart a `scrim mcp` that was already running: it still has
the old token. `--keep-old` leaves the old device active. So does an earlier login
made with `--token-stdin`, whose token may be in use elsewhere, or by a scrim too
old to record how it signed in; scrim then tells you which device is left.

`--token-stdin` stores a device token you minted on the Devices & access page
instead, for SSH sessions and other places without a browser on the same
machine. It is also the way in when Continue does nothing in Chrome: that
happens if the identity provider redirects to another site before showing a page
of its own. It also works against an Open hub (with an admin-minted device). The
hub is asked about the token first: one it refuses, or the admin push token, is
not stored.

Logins live in one file, `<user config dir>/scrim/credentials.json`
(`$XDG_CONFIG_HOME` or `~/.config` on Linux, `~/Library/Application Support` on
macOS), one entry per hub keyed by its normalized URL, so you can be logged in
to several hubs at once. The file is written atomically and owner-only
(`0600`), and scrim refuses to read it if its permissions have been loosened.
`SCRIM_CREDENTIALS_FILE` points elsewhere; a directory you name that way is
created `0700` if missing but never re-permissioned. `scrim login` checks it
can write the file before you sign in. A lock file beside it
(`credentials.json.lock`) keeps two scrim commands from overwriting each other's
change. There is no OS keyring integration.

`scrim whoami` asks the hub who the token is: account (email and IdP `sub`),
device name and id, and expiry. With the hub down it prints the stored login,
labeled as such, and exits 1. `scrim logout` revokes the device on the hub
(`POST /api/logout`, which a device can call only on itself) and removes the
local entry. If the hub can't be reached it still removes the entry and says the
device is still active there, so you can revoke it from the Devices page.
`whoami`, `logout` and the [sharing verbs](#sharing-from-the-terminal) pick the
hub automatically when only one login is stored.

### Publishing to a hub by default

New canvases stay on this machine unless you say otherwise. After `scrim login`,
you can make the hub the default:

```bash
scrim config set publish hub [--hub URL]   # --hub only if you are logged in to several
scrim config                               # show the setting
scrim config set publish local             # back to this machine
```

| Command | With the setting on |
|---|---|
| `scrim add <id>` | Creates the canvas on the hub and a local directory to write in. Its page appears on the hub when you run `scrim push <id>` |
| `scrim post <file>` | Posts to the hub |
| `scrim push <id>` | Needs no `--to` |
| `scrim link [<id>]` | Prints the hub URL |
| `scrim mcp` on stdio, without `--hub` | Works on the hub, as `--hub URL` would |

`--local` on `add`, `post`, `link` or `mcp` overrides it once, and so does `--to` or
`--hub`. `scrim mcp --http` ignores it. The other verbs (`list`, `open`, `path`,
`rm`, `snap` and so on) keep working on this machine's canvases. A running `scrim
mcp` keeps the setting it started with, so reconnect it after a change.

Nothing falls back to this machine: if the login is gone, the commands fail and say
to run `scrim login`. `scrim mcp` still starts, but every tool except `guide`
returns that message, so the agent can tell you.

The setting is in `<user config dir>/scrim/config.json`. `SCRIM_CONFIG_FILE` points
elsewhere.

### Which credential wins

Every client verb that talks to a hub resolves its
token the same way: an explicit flag (`scrim push --token`, `scrim mcp
--hub-token-file`), then `SCRIM_PUSH_TOKEN`, then the stored login. Explicit
beats ambient beats remembered, so a CI job or a Kubernetes Secret that sets the
env keeps working on a machine that also has a login. When a flag or the env
shadows a different stored login for the same hub, the CLI says so on stderr.

When the [publish setting](#publishing-to-a-hub-by-default) picks the hub, `push`,
`post`, `add`, `link` and `scrim mcp` skip `SCRIM_PUSH_TOKEN` and use the stored
login, with a note on stderr: the variable may be meant for another hub. Name the
hub (`--to` or `--hub`) to use it.

`scrim push`, the sharing verbs and `scrim mcp --hub` on stdio read the stored login. So does the MCP `push` tool on stdio when a call has no `token` and names a hub other than the server's own `--hub`, or the server has none; it ignores `SCRIM_PUSH_TOKEN`, since there the agent picks the URL. `scrim mcp
--http` never does (it is a shared server and takes only an explicit credential).

An older client that pushes with no token gets a `401` whose message says to
run `scrim login`, and one that pushes a new canvas to an Accounts hub with the
admin push token gets a `403` saying the same.

### Concurrent editing

**Granting Editor access opts the canvas into guarded writes.** While any
Editor grant exists (including a pending user or group), everyone must send
the version they reviewed, including the owner, devices, agents and admin.
Removing or downgrading the last Editor restores optional guards. New canvases,
solo work, Viewer/Commenter-only sharing and the local daemon need no new steps.

Read the quoted `ETag` with `GET /api/canvases/{id}/files` or a file GET.
Keep the version that goes with the content you based the change on. Send it
as `If-Match` on file PUT/PATCH, push, single-file post, snapshot, revert or overwrite copy.
Use the **destination** revision for a copy, and the **current live** revision,
not the snapshot name, for a rollback. A collaborative target keeps its own
grants through an overwrite, even between canvases of the same owner.

- Missing required version: `428`. Stale, wildcard or invalid version: `409`.
  Neither writes content nor creates a safety snapshot. Review the files again
  and reconcile changes; never just fetch the latest token to resubmit old bytes.
- With the CLI use `scrim push <id> --to URL --expected-version VERSION`, or the
  same flag on `scrim post --to URL`
  (unquoted value from the reviewed file or MCP `read_file`). `--watch` cannot
  do that review: an unversioned push stops on `428`, including a running watch.
- The opaque version covers the whole canvas and survives restarts. Edits,
  pushes, posts, overwrite copies and reverts issue new versions. Snapshots and grant
  changes do not. A version identifies content. To restore files, use the
  corresponding snapshot **name**, not the version token.

### Editing markdown in the browser

On an Accounts hub, open a canvas that is one markdown file, up to 1 MiB, and
press **Edit**. You need to be signed in and able to edit the canvas. Changes
save as you type; **Done** goes back to the normal page. Other people with the
page open see the new text when it saves.

If somebody else, or an agent, changes the file while you edit, their changes
and yours are merged when they touch different lines. When both changed the same
lines, the editor shows the two texts and asks which to keep. Nothing is saved
until you choose. If the connection drops, the status next to the button says
the text is not saved and the editor keeps trying.

A very long file takes a few seconds to open, longer on a phone. In a file over
about 60 KB, wait for **Saved** before closing the page on a phone: the last
second of typing can otherwise be lost.

A write that names no version replaces the file, including edits made in the
browser. That is what the owner's `scrim post plan.md` does when run again. The
replaced text stays in the version history. To build on somebody's edits, have the agent read
the file first and send the version it read.

### Version history

A push or post that replaces files saves the old ones first, as an undo point.
So does any guarded source change (a required or voluntary `If-Match`), any
write over text saved in the browser, an overwrite copy and a revert. A first publish, or one identical to what is
there, saves nothing. If the old files cannot be saved, the write is refused
(`500`) and the canvas is left as it was. Saves from the browser editor are
frequent, so one person's saves to a file share an undo point for up to ten
minutes, unless something else changes the canvas in between.

**In the browser**, anyone who can edit the canvas opens **Version history** in
its title menu. Each version has its own page, which shows the old files with
their own assets while everyone else keeps seeing the current ones. It never
reloads and cannot reach the page's stored data. **Restore this version** puts
its files back for everyone, saving the current ones first, so a restore can be
undone the same way. If somebody published after you opened the version, nothing
is restored: look at the current version first. Viewers and Commenters get no
history, because an old version can hold what was removed before the canvas was
shared. On an Open hub browsers are anonymous, so use the CLI or the API there.

**For agents and scripts**, look in `snaps` or
`GET /api/canvases/{id}/snapshots` as an Editor, owner or admin. The
`revision` on an undo point identifies the operation, author, optional agent
and file, and the `base` and `result` versions. Find the change you want to
undo, check what has changed since, and revert its named snapshot with the
reviewed **live** version. This restores the whole canvas, not just one edit,
and creates a new revision rather than making old writer tokens valid again.
To read one old file, up to 2 MiB, use `read_file` with `snapshot` or
`GET /api/canvases/{id}/snapshots/{name}/files/{path}`. That takes edit access
too: anyone else who can view the canvas, share-link visitors included, gets the
same `404` as for a snapshot that isn't there.

The hub keeps the latest 20 undo points per canvas, and fewer when they take
more than 250 MiB beyond the files they share; the newest is always kept.
`scrim push --watch` can use up all 20 in a short session. The hub shares
unchanged files with hard links when possible and copies otherwise. Keep
hub-managed files private to the hub: editing them in place outside Scrim
can change older copies too and bypasses version checks. Use a manual
snapshot for a milestone you want to retain beyond that window. The newest
snapshot may now be an automatic undo point. An unguarded write or edit of a
single file (`write_file`, `edit_file`) on a canvas nobody else can edit still
needs a manual snapshot for history. A version overwritten before the hub had
this protection cannot be recovered. Neither snapshots nor undo recover comments, permissions or
application data. In particular, undoing an overwrite copy does not recover
the target data that the copy purged. Keep separate backups.

Upgrade the hub before relying on this protection: older hubs can ignore
`If-Match`. Old writers still work on solo canvases, but must upgrade before
writing a canvas shared for editing.

### Recently deleted

Deleting a canvas on a hub, from the browser, the API or an agent's `rm`, moves it to
Recently deleted. From then on it is gone for everybody: its page, files, share links,
comments, inbox items and stored data answer as for an ID that never existed. Its ID is
free at once, and a new canvas under it gets nothing of the old one.

Its owner can restore it for 30 days (`--deleted-retention`), and so can the admin.
Nobody else is told that it exists, not even the people it was shared with.

| | |
|---|---|
| Browser | **Recently deleted**, at the top of the gallery (`/deleted`, Accounts hubs only): restore, delete one forever, or delete all of them |
| Agents | `list_deleted` and `restore_deleted` |
| Terminal | `scrim deleted` and `scrim restore <deleted-id>` |
| API | `GET /api/deleted-canvases`, `POST /api/deleted-canvases/{item}/restore`, `DELETE /api/deleted-canvases/{item}` |

**What comes back.** Everything: files, saved and automatic versions, comments, stored
data and `localStorage`, title and icon, owner, the people and groups it was shared with,
and the record of [who wrote it](#who-wrote-a-page). With these exceptions:

- **Share links stay off.** Make new ones. What somebody stored in the canvas who could
  only open it through a link goes too.
- **Everybody is asked again** before the page [reads tools](#pages-that-read-tools) for
  them. [The block](#the-block) stays, also under another ID.

If another canvas has the address now, a restore is refused (`409`) and you choose
another ID for the one you restore.

**Deleting for good** takes a person in the browser, or the admin push token. A device
token, and an agent acting for somebody, get `403`, so an agent can delete and restore but
not empty.

**Disk.** A deleted canvas takes as much space as before, with all its versions, until its
time is up. The page shows how much. The hub never removes one early to make room.

**When it goes.** The hub looks when it starts and every hour. A changed retention holds
for what is deleted after that; what is already there keeps the date it was given. With
`0`, new deletes are at once and permanent, and what is there can still be restored until
its date. A clock that jumps ahead doesn't cost anybody a canvas: one deleted since the hub
started is kept for its whole time as it passed, and one from before the start is removed at
the earliest an hour after it. The hub can't make up for one case: the clock was behind by
longer than the retention at the delete, and the hub restarts within the hour after it was
set right.

**If something fails**, a canvas is never half there. Nothing is copied, only renamed, and
the canvas's files decide: until they have moved, nothing has changed (`500`, "nothing was
changed"). After that it is deleted, and the hub finishes the rest, after a restart too.
Until it has, nobody else can take the ID. The same goes for a restore: one that fails
partway goes on by itself, unless you delete the canvas for good instead. `trash/` must be on the same filesystem as
`canvases/`, `versions/` and `meta/`; if it isn't, every delete fails and changes nothing
until you move it or set `--deleted-retention 0`.

**Going back to an older version** is safe. It ignores `trash/`: what is there can't be
seen, restored or removed until you upgrade again, takes space meanwhile, and is then
listed as before, or removed an hour after the start if its time is up. Canvases deleted
under the older version are gone at once.

An operator can remove `trash/<item>/` by hand while the hub is stopped. The
[identity migration](#identity-migration) covers deleted canvases too. The operator
migration and transfers act on live ones only, so a restored one comes back with the owner
it had.

### Sharing from the terminal

```bash
scrim share <id> (--link | --everyone | --user EMAIL | --group NAME) [--role viewer|commenter|contributor|editor] [--hub URL]
scrim grants <id> [--hub URL]
scrim unshare <id> (--link-id ID | --everyone | --user EMAIL | --group NAME) [--hub URL]
```

These manage a canvas's per-role
[grants](identity.md#ownership-sharing--tokens), as the share dialog does. They
use `SCRIM_PUSH_TOKEN` if set, else the stored login, and require ownership or admin
to make changes. An explicit role updates an existing grant. Omitting it leaves
an existing role unchanged and creates new grants as Viewer. `share --link` prints only the share URL on stdout, so a
script can capture it, and the link's id on stderr. The hub keeps only a hash of
the link, so the URL can't be shown again. Links only open on an Accounts hub.

To rotate a share link, make the new one first so nothing goes dark, move
whatever uses it, then revoke the old one by id:

```bash
scrim grants desk                      # note the old link's id
scrim share desk --link                # the new URL, printed once
scrim unshare desk --link-id OLD_ID    # after everything uses the new URL
```

### Which token should an agent use

A **device token** of the person the canvas is for: from
[`scrim login`](#signing-in-scrim-login) on their machine, or minted on the hub's Devices & access page (`<hub>/tokens`) while signed in. The agent is then a [device of that person](identity.md#devices-device-tokens):
canvases it creates are theirs and owner-only until shared, so they can open
them, and the agent can share them exactly as the person could. A device stops
working after 90 days unused and a year after it was minted; revoke it from the
same page to cut it off at once. The admin push token is the wrong credential
for this: on an Accounts hub it is refused for any new canvas, and on an Open hub
everything it makes is owned by nobody in particular. Keep the admin token for
the operator, CI, and recovery.

### Operator migration

A hub that ran Accounts before the admin push token became recovery-only holds
canvases that token created. They are owned by `admin`, so no signed-in person
can see them. The operator migration moves every one of them to the operator's
own account, once. Run it when upgrading such a hub:

1. **Set the operator account**: `--operator-email you@example.com` (env
   `SCRIM_OPERATOR_EMAIL`, chart value `hub.operatorEmail`), and restart the hub.
2. **Sign in once** to the hub in a browser as that person. The identity
   provider must report the address verified, which binds it to your account;
   the migration refuses an address no account has bound, so canvases never go
   to a typo.
3. **Dry run**, which lists what would move, and how many share links each
   canvas would lose (`links_dropped`), and changes nothing. It also lists,
   under `admin_devices`, every live device owned by `admin` (minted by the
   admin token with no owner), and under `unbound_devices` every live device the
   admin token minted for an address no account is bound to:

   ```bash
   curl -X POST -H "Authorization: Bearer $SCRIM_PUSH_TOKEN" \
     'https://scrim.example/api/operator-migration?dry_run=true'
   ```

4. **Migrate**, the same request without `dry_run`. Each canvas moves to your
   account, records `admin` as its previous owner, and keeps its user, group
   and `everyone` grants and its stored data. Its **share links are dropped**:
   a link handed out with the admin token must not keep reading what is now
   your canvas, so re-share any you still want from the canvas's Share dialog.
   Running it again moves nothing.
5. **Upgrade clients**: on each machine that published with the admin token,
   run `scrim login --hub https://scrim.example`, and drop `SCRIM_PUSH_TOKEN`
   (or `--token`) from its pushes, so new canvases are owned by a person. An
   agent that still creates with the admin token gets a `403` that says this.
6. **Revoke the devices** the migration listed under `admin_devices` and
   `unbound_devices`, once whatever used each one has moved to `scrim login`.
   On an Accounts hub they act as no account and are refused already;
   revoking them removes them from the list:

   ```bash
   curl -X DELETE -H "Authorization: Bearer $SCRIM_PUSH_TOKEN" \
     https://scrim.example/api/tokens/<id>
   ```

To move a single canvas to someone, admin-owned or not, use a transfer:

```bash
curl -X POST -H "Authorization: Bearer $SCRIM_PUSH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"to":"alice@example.com","from":"admin"}' \
  https://scrim.example/api/canvases/report/transfer
```

A transfer is a change of author, so it drops the canvas's stored data first,
and its share links with it (user, group and `everyone` grants stay; the
response lists them); `from` makes it a compare-and-set. Both are described in
[identity.md](identity.md#transfer-and-the-operator-migration). The gallery's
Claim button, and `POST /api/canvases/{id}/claim`, are gone.

A transfer does **not** drop the canvas's snapshots: the new owner gets its whole
snapshot history and can list and revert to any version the previous owner
took. Take that into account before transferring a canvas whose earlier
versions the new owner should not see.

The rest of this section is about a hub without
[Recently deleted](#recently-deleted) (`--deleted-retention 0`), except where it says how
the hub treats a canvas whose directory is missing, which holds for both. Deleting a canvas then deletes its
snapshots with it (if they, the stored data or the metadata record cannot be
removed, the canvas is still deleted, the response is a `500` saying so, the
metadata record and so the owner's claim on the id stay, with its shares dropped,
and the owner's retried delete removes what is left, as does the owner's next
create under the id before it starts the canvas afresh; the shares are dropped
before anything is removed, and if that fails the delete removes nothing and
answers `500`), and creating a canvas under an id with snapshots
left behind removes them first (the create fails with `500` if they cannot be
removed), so a new canvas never inherits another canvas's history. A canvas
whose directory went missing while its metadata still names an owner is not
treated as deleted: only its owner can create, push or copy over it, which keeps
that owner, its snapshots and its stored data, and its owner's delete removes
all of them. Until then its snapshots cannot be listed or reverted to (both
answer `404`, as for any id with no canvas); the owner gets its history back by
creating the canvas again. A missing directory whose metadata records no owner
is the admin's, as a canvas with that record would be: only the admin can
create over it or delete it, and either wipes the snapshots, stored data and
record left there. A failed delete of a canvas with no record (the admin's)
keeps it the admin's the same way, with a record holding only the deleting
mark, or with no record at all while its files sit moved aside. Only an id
with no record and no files moved aside is anyone's to create, and that create
wipes whatever is left under it first; a delete of such an id writes no record,
so whoever started it can retry it. A delete first
moves the canvas's directory aside, so a canvas is never left live and half
removed: if the shares then cannot be dropped, the directory is moved back
and nothing has changed; any later failure leaves a deleted canvas whose
owner's retry removes what is left, files included. A push, an overwrite copy
and a revert also move the old directory aside beside the live canvases before
the new one lands, and remove it once it has. If the new one cannot land and
the old one cannot be moved back either (or the hub stops between the two),
the old directory stays there and the id stays its owner's, record or not:
the `500` says so, and the owner's create puts it back (then answers `409`),
while the owner's `DELETE` deletes it. A solo push can restore and replace it
in one step. A post restores it too, and is then refused if it holds other files. If Editor grants survive a missing directory, neither push nor
copy can restore or replace it. The owner must first use `POST /api/canvases`
with that id, then review the live files for a fresh `If-Match`. Only a
record marked by a delete makes those files a delete's leftovers instead. A
copy to a new id clears what is left under it only once the copy is ready to
land, so a copy that fails leaves it as it was. A missing directory whose
metadata cannot be read cannot be cleaned up through the API (every `DELETE`,
the admin token's included, answers `500`): the operator removes
`<dir>/meta/<id>.json` by hand, after which a `DELETE` clears the rest.

### Identity migration

An Accounts hub decides ownership, user grants and devices by account (the
IdP `sub`), so that an address changing hands cannot carry a canvas with it
([#208](https://github.com/jedwards1230/scrim/issues/208)). The hub records the
account next to each address, and the identity migration fills that in for
everything written before accounts were recorded.

**Run it before upgrading to the release that enforces accounts**, or right
after. A record with no account is still decided through the address's current
binding, so nothing is lost by running it late, but until it runs such a record
follows whichever account holds the address, and a device with no account is
refused while its address is bound to nobody. The recorded accounts are not
returned by the API.

New writes record the account themselves: a canvas created, pushed or copied by
a credential that acts as an account, a transfer, the operator migration, and a
user grant to an address bound to an account. The identity migration covers the
rest. It takes a required `mode`
(`dry_run`, `apply` or `revert`); any other query parameter, or a missing or
unknown mode, is a `400`, so a mistyped preview never applies. One run goes at
a time; a second concurrent call gets `409`. It is safe to run more than once:

1. **Let people sign in.** An address is resolved through the account it is
   bound to, which a verified sign-in creates. An address nobody has signed in
   with stays unresolved, and is left as it is.
2. **Dry run**, which lists every change an apply would make and everything it
   would leave, and changes nothing:

   ```bash
   curl -X POST -H "Authorization: Bearer $SCRIM_PUSH_TOKEN" \
     'https://scrim.example/api/identity-migration?mode=dry_run'
   ```

   - `changes` lists each record the apply would pin: canvas or device id (for a
     canvas in [Recently deleted](#recently-deleted), `deleted_canvas` and its deleted id), the
     field (`owner`, `previous_owner`, `grant_target` or `device`), the address
     and the account it resolves to. `pinned` counts them.
   - `unresolved` lists the owners, grant targets and devices whose address is
     bound to no account.
   - `ambiguous` lists the records whose address is bound but not safe to pin:
     another account has also signed in with that address, verified or not
     (`claimed_by_another_account`), or the bound account is disabled
     (`account_disabled`).

   The `admin` label names no account and is never listed.
3. **Apply**, the same request with `mode=apply`. Under each canvas's write
   lock it records the account for every owner, previous owner and user-grant
   target that has none yet, and it pins every live device that has none to its
   owner's account. It never changes an account already recorded, and it
   leaves everything unresolved or ambiguous as it is, so a second run records
   nothing new.
4. **Deal with what is left.**
   - Unresolved: ask the person to sign in once with that address, then run
     the migration again, or revoke the grant or device, or transfer the
     canvas to someone with an account. An owner or grant with a `deleted_id` is on a
     canvas in Recently deleted: restore it first, or delete it for good.
   - Ambiguous: the migration does not guess. Revoke each ambiguous device and
     have its person mint a new one from a sign-in (`scrim login`, or the
     Devices & access page), which records their account. Settle an ambiguous
     canvas owner with a transfer to the right account. An ambiguous grant is
     decided by the address's binding until you remove it and grant again.

To undo it, run `mode=revert`. A revert removes an account from a canvas only
where the address still resolves to that same account and is not ambiguous,
and counts the rest under `kept`. So an account recorded before its address
became ambiguous, or before its account was disabled, is kept: an apply could
not record it again. A canvas does not record which write recorded an account,
so a revert also removes one that a later transfer or grant recorded, as long
as the address still resolves to it unambiguously; applying again records it
again. A revert unpins only the devices the migration pinned, under the same
rule, so a device minted from a browser sign-in keeps its account. Applying and
then reverting, with no other change in between, restores the hub's metadata
files exactly as they were.

Each record is checked against the accounts as they are when the migration
reaches it. An account that signs in while a run is going counts from the next
record on, so run a dry run again afterwards if sign-ins were happening.

A canvas whose metadata has a field this version of scrim does not know (one a
newer scrim wrote, or a hand edit) is listed under `failed` in every mode and
left untouched, so no run drops that field. The response is then `500`. A scrim
that knows the field has to migrate that canvas.

A device pin is recorded apart from the account a device is minted with
(`pinned_subject`, not `owner_subject`). A pinned device acts as the pinned
account: for access, for the Devices & access page, and for the disable switch.

**A re-run after a rollback never re-pins elsewhere.** An apply records the pins
it made in `identity-migration.pins.json` under the meta dir, and also adopts
every account already recorded that is exactly what it would pin (so a run
whose file could not be saved, or an account a create, grant or transfer
recorded, is covered from the next apply on). If an older
binary has since dropped a pin and the address is now bound to a different
account, a later apply reports the record under `ambiguous` with the reason
`pinned_to_another_account_before` and leaves it as it is: settle it with a
transfer. A revert forgets the pins it removes and deletes the file once it is
empty. An account recorded since the last apply, then dropped by a rollback
before the next one, is not covered. A file that cannot be read stops every run
(`503`), and one that cannot be saved after an apply is reported under `failed`
(`kind: ledger`); re-running the apply records it.

**Rolling back to an older binary** is safe. An older hub ignores the new
fields, and drops them from a file the next time it rewrites it: a device's
`pinned_subject` and `pinned_at` together, so the device is exactly what it
was before the migration, and a canvas's `owner_subject`,
`previous_owner_subject` and `target_subject` whenever it rewrites that
canvas's metadata. One thing a rollback does not undo: a canvas created by a
pinned device records the pinned account as its owner, and that canvas keeps
it after the device's pin is gone, until the older hub rewrites that canvas's
metadata. After upgrading again, run the migration again: it records
what was dropped, resolving each address through the bindings as they are then,
except where it would pin a record to a different account than before (see
above).

The hub never runs this on its own at startup. An Open hub has no accounts and
refuses it with `409`.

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

## Telemetry

A hub can send metrics and traces to an OpenTelemetry collector, or to anything
else that takes OTLP over HTTP. It is off by default, and only `--telemetry`
turns it on. `OTEL_*` variables that happen to be set don't.

```bash
SCRIM_HUB_TELEMETRY=metrics,traces,browser \
OTEL_EXPORTER_OTLP_ENDPOINT=http://collector:4318 \
  scrim hub --push-token "$TOKEN"
```

| Name | Sends |
|---|---|
| `metrics` | How many requests the hub answers and how long they take, canvases, and open pages. |
| `traces` | A trace for each request. |
| `browser` | What canvas pages measure in people's browsers, as metrics, traces or both. Needs at least one of the other two. |
| `every-browser` | The same, and from browsers that [ask not to be tracked](#what-it-never-sends) too. |

These standard variables set the rest:

| Variable | Meaning |
|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | The collector's address. scrim adds `/v1/metrics` and `/v1/traces`. |
| `OTEL_EXPORTER_OTLP_HEADERS` | Headers to add, such as a credential: `Authorization=Bearer%20abc`. |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | Leave unset or `http/json`, the only one scrim speaks. |
| `OTEL_EXPORTER_OTLP_METRICS_…`, `OTEL_EXPORTER_OTLP_TRACES_…` | `ENDPOINT` (the full address), `HEADERS` and `PROTOCOL` for one of the two, in place of the general one. |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` | What to call this hub. The default is `scrim-hub`. Spans from browsers have `-browser` added. |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG` | `traceidratio` and `0.1` keep a tenth of traces. `always_on` is the default. |

Metrics go out once a minute and traces within a few seconds. A hub whose
collector is away keeps working, drops the traces, and logs that at most every
ten minutes.

### What it measures

| Metric | Type | Attributes |
|---|---|---|
| `http.server.request.duration` | histogram, seconds | `http.request.method`, `http.route`, `http.response.status_code` |
| `scrim.canvases`, `scrim.viewers` | gauge | |
| `scrim.browser.active.time` | counter, seconds | `scrim.activity` (`read`, `edit`, `comment`), `scrim.device` |
| `scrim.browser.errors` | counter | `scrim.device` |
| `scrim.browser.page.open.duration` | histogram, seconds | `scrim.device`, `scrim.outcome` |
| `scrim.browser.editor.open.duration` | histogram, seconds | `scrim.device`, `scrim.outcome`, `scrim.file.size` |
| `scrim.browser.editor.save.duration` | histogram, seconds | `scrim.device`, `scrim.outcome`, `scrim.file.size` |
| `scrim.browser.editor.key.delay` | histogram, seconds | `scrim.device`, `scrim.file.size` |
| `scrim.browser.editor.session.active.time` | histogram, seconds | `scrim.device` |

`scrim.device` is `phone`, `tablet` or `desktop`. `scrim.outcome` is `ok`,
`clash` (somebody else had changed the file), `refused`, `offline` or `failed`.
`scrim.file.size` is the upper end of a group: `10KB`, `50KB`, `200KB`, `500KB`,
`1024KB` or `larger`.

Active time counts while the page is in front and somebody is using it. It stops
after 5 minutes without a click, key, scroll or pointer movement, or 1 minute in
the editor or the comments.

Opening a canvas, opening the editor and saving are one trace each, from the
browser through to the hub.

### What it never sends

No canvas name or ID, file name, address, text, person, account or IP address:
not in a metric, a trace or an attribute. A request is known by its route, such
as `/c/{id}/`. The hub accepts only the names and values listed above from a
page. It uses the viewer's session to admit what a page sends, and doesn't
record it.

Browsers send to the hub, never to the collector. One that has Global Privacy
Control or Do Not Track on sends nothing, unless you ask for `every-browser`.
Brave, DuckDuckGo and Zen, among others, have it on from the start, so a hub with
few people may measure nobody without it. If you use it, tell the people on your
hub.

With telemetry off, pages hold none of this script and are the same as on a hub
without the feature.

## Canvas feedback

On an Accounts hub, open **Comments** beside the canvas. Start a thread, or
choose **Reply** under an open thread. New comments, replies and moderation
updates appear automatically while the drawer is open. It catches up if the
connection drops, without reloading the canvas or clearing your draft.
Each message keeps its author, time and the canvas version reviewed.
**Earlier version** means the canvas changed since
then, not that the thread is resolved. A stale draft stays in the browser:
review the new canvas before confirming that the draft still applies. These
versions identify content, not archived copies of it.

On an HTML canvas, choose **Pick element** in **Comments**, then click or tap the
element you want to discuss. Once its label appears in the draft, post the
comment. To post a general comment instead, cancel picking or remove the attached
element. An anchor belongs to the version a new thread reviews, not to its
replies. **Show element** highlights it only on that
version and is best effort if the page changes dynamically. The anchor is
just a canvas-relative HTML route and a structural selector; it doesn't
collect element text, query strings, fragments or tokens.

- A **Viewer** can read. A share link alone, even when signed in, gives no
  access to discussion. The panel belongs to scrim, not the canvas iframe.
- A **Commenter** can also post, delete their own messages and resolve or reopen
  threads they started. Deleting a root leaves a marker while replies remain.
- An **Editor** or owner can moderate any thread. Select a device or OAuth
  connection and choose **Send to agent** on an open thread. The picker lists
  your active agents and those other Editors have explicitly offered on this
  canvas. It shows short connection names, identifies collaborators' connections
  by account, and adds a short ID if names are otherwise identical. If empty,
  sign in a device or connect an OAuth client first. To let
  a collaborator send to your agent, have it post with `offer_assignment: true`.
  Deleting that post withdraws the offer unless another post also offers it.
  Selection uses the account’s last sign-in groups. The agent still needs
  Editor access with its actual credential to receive or acknowledge anything.
- Sending creates an unread item in **one** [agent inbox](mcp.md#reviewing-feedback).
  Reassigning replaces the old delivery. Reading never acknowledges it;
  acknowledgement and resolution are separate. Another participant’s reply or
  reopening makes it unread again. Sending does not run the agent.

The [machine API](../api/openapi.yaml) uses `GET`/`POST /api/canvases/{id}/comments`.
Send `body`, the reviewed `version`, and optionally `thread_id` for a reply.
A new HTML thread can include `anchor: {page, selector}`; supplying an
anchor on a reply returns `400`. Treat this metadata as untrusted.
On an Accounts hub the recovery token can moderate but not post or reply.
A stale version or closed thread returns `409`. Use the thread ID for
`POST .../comments/{commentID}/resolve`, `/reopen`, `/assign` (same-origin
browser only, `agent_id` from the picker), or `/ack` (`delivery_id` from
`GET /api/comment-inbox`). Delete a message by its own ID with
`DELETE .../comments/{commentID}`. An Open hub has no browser identity or
assignment; the API still requires an authenticated owner, admin or role grant.

Each message is plain text up to 8 KiB UTF-8. The discussion and delivery
state share 512 KiB per canvas including JSON and attribution, and anyone but
the owner and the admin can fill at most half of that (`413`). They live in
`meta/comments/<id>.json`, outside the servable files, snapshots and canvas
storage. Copies never import source discussion. Replacing content or reverting
keeps the target’s discussion. Transfer keeps it for the new owner and retained
grantees. Deleting the canvas removes it, including inbox items; an ID cannot
be reused until leftovers have been cleared. Treat backups as private.

## Canvas capabilities

On a hub, `GET /api/canvases/{id}/capabilities` and the `canvas_capabilities`
MCP tool list the caller’s readable features under `available`. A `write` flag
means the caller has a write role; policies for individual collections still
apply. A device sees its own permissions, not a visitor’s. An Editor can
write named records, but not the original `storage.shared` keys. Browser
scripts see storage and collection capabilities; discussion stays in the
trusted shell. Disabling `storage.shared` also disables `collections.shared`.

Existing features keep their defaults. To turn individual features off, start
the hub with a comma-separated list, for example:

```sh
scrim hub --disable-capabilities 'storage.viewer,storage.shared@poster,comments@poster'
```

Here private storage is off everywhere. On `poster` the shared store and
review threads are also off. The restrictions apply to the canvas ID, even
if reused. Unknown names and invalid IDs stop startup. Remove a restriction
and restart to make retained data available again. Disabling comments also
removes that canvas from agent inboxes. Disabling a storage scope blocks reads
and writes through the API and existing scripts, not cleanup on revocation,
transfer or deletion, or the owner’s viewer purge.

Discovery is a point-in-time check, not an authorization token. A page
requests a scoped handle by name; it cannot name another canvas, change the
viewer, select a database or grant itself rights. Recheck after a refusal.
The hub authorizes each operation even if the page skipped discovery.

```js
const features = await window.scrim?.capabilities?.();
if (features?.["storage.shared"]?.write) {
  const board = await scrim.use("storage.shared");
  const previous = await board.read("cards"); // null if missing, otherwise { value, version }
  await board.set("cards", nextCards, { expectedVersion: previous?.version ?? null });
}
```

## Canvas storage

A canvas framed by the shell runs on an opaque origin, where the browser's own
`localStorage`, `sessionStorage`, IndexedDB and cookies all throw. A hub gives a
canvas two replacements:

- **[`localStorage`](#localstorage)** works as in any web page, saved on the hub
  for each signed-in viewer. Use it for one person's state, or for a page that
  already uses it.
- **`scrim.storage`** is a small promise API with a `shared` scope that everyone
  who can view the canvas reads, key versions, and a machine API for agents. It
  is injected at the top of the framed page.

`sessionStorage`, IndexedDB and cookies still throw.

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
nothing else. No canvas script runs on the hub's origin to call these routes
directly: a deeper page opened directly (`/c/<id>/page.html`) is redirected into
the shell and framed like the canvas's index, so it gets the same bridge, and
every other deep-path response is sandboxed. See
[threat-model.md](threat-model.md#canvas-script-never-runs-on-the-hubs-origin).

There are two scopes:

- **`viewer`** (the default) is one copy per person per canvas, keyed by their
  IdP subject (stored as the typed key `sub:<base64url(subject)>`) rather than their
  email. Only a browser session has
  one: a share-link visitor and every visitor to an **Open** hub have no
  principal, so calls reject with code `login_required`.
- **`shared`** is one copy per canvas. Anyone who can view the canvas reads it.
  A page [that reads tools](#the-block) can't write it.
  Writing it needs write access to the canvas, so on an Open hub, where the
  browser plane is read-only, a browser can read it but not write it. Writes
  without a precondition are last-write-wins. An Editor grant on the source
  does not confer shared storage write access.

**Avoiding lost updates.** `scrim.use("storage.viewer")` and
`scrim.use("storage.shared")` bind one scope. Both they and `scrim.storage`
support `read(key)`, which distinguishes an absent key (`null`) from a stored
JSON null (`{value: null, version: …}`). Keep the version with the value you
actually reviewed. Supply it as `{expectedVersion: version}` to `set` or
`delete`. For create-only `set`, use `{expectedVersion: null}`. If the key
changed, the promise rejects with `precondition_failed`; preserve your draft,
reread and reconcile. Never retry the same edit with a freshly fetched version.

At the HTTP API, single-key GET and PUT return a quoted `ETag`. PUT and
DELETE accept that tag as `If-Match`; PUT also accepts `If-None-Match: *`
instead for create-only. A mismatch returns `412` without changing the value.
A malformed or combined condition returns `400 invalid_precondition`. These
key versions are independent of file history and other keys. The built-in
store invalidates them on restart; saved values survive. Use a current hub
before sending conditional requests; older servers can ignore these headers.

**Who can read a viewer's data.** A viewer's scope is private from every
*other viewer* of the canvas. It is **not** private from the canvas's author:
the author's script runs in the viewer's browser and reads the viewer's scope
like `localStorage`, so it can send it anywhere it likes. It is not private
from the hub's operator either, who can read the files on disk. Treat it as
data you hand to the canvas, not as a vault. The hub does keep it from
outliving the trust it was given in:

- Removing a grant drops the `viewer` data of every viewer it leaves unable to
  view the canvas. A viewer who can still view it keeps theirs: through another
  grant, as the owner, or through a share link their writes came through that
  still exists. Re-sharing restores access, not the data. If the hub cannot
  read the canvas's grants or the viewers' accounts at that moment, it drops
  nothing and answers `500`; retry once they are readable.
- A canvas that changes hands (a [transfer](#operator-migration)) starts with
  no stored data, `shared` and every `viewer` scope, so a new author never
  inherits what viewers gave the old one. The operator migration is the
  exception: it moves admin-owned canvases to the operator, who was already
  their author, and keeps their data.

Who may do what in each scope is in
[identity.md](identity.md#canvas-storage-who-reads-and-writes).

**Limits.** Keys are 1-128 characters of `A-Z a-z 0-9 . _ : -`, starting with a
letter or digit. A value is one strict JSON document up to 64 KiB: nested at
most 32 levels deep, with no duplicate object keys, no number outside the
float64 range, valid UTF-8 and no lone UTF-16 surrogate escape. It is stored
canonically re-encoded (object keys sorted, insignificant whitespace dropped),
so `get` may return a different spelling of the same value. The two scopes are
budgeted apart, so viewers can never crowd the owner out of `shared`:

| Budget | Keys | Bytes |
|---|---|---|
| `shared` and named collections, combined | 25,000 | 100 MB |
| one viewer's `viewer` scope | 256 | 64 KiB |
| every `viewer` scope of a canvas together | | 4 MiB |

When the viewers' 4 MiB is full, new `viewer` writes reject with
`quota_exceeded`. The owner clears every viewer scope at once, without reading
any of it, with `DELETE /api/canvases/{id}/data/viewers` (from their signed-in
browser, or with the bare admin push token; not with a device token or a
forwarded agent). Requests are rate-limited twice. Each caller gets a burst of
120 requests per canvas, refilling at 20 a second, and a caller is a PERSON:
their browser, their devices and agents acting for them share one allowance,
so more devices buy no more requests. On an Open hub, which has
no accounts, a device counts by its owner's email and an agent by its actor's
subject. Every anonymous caller of a canvas (a
share-link visitor, a visitor to an Open hub) counts as one caller, so it can't
be dodged by varying the client address. Signed-in callers also share a
canvas-wide burst of 600, refilling at 100 a second. Anonymous callers don't
draw on it (their one allowance is their whole share, so a looping share-link
visitor can't starve signed-in viewers), and neither do the canvas's owner, the
admin push token or the viewer purge, so the owner can always recover a canvas
being hammered. Past a limit the hub answers `429` with `Retry-After`. Failures reject with an `Error`
whose `.code` names the reason (`quota_exceeded`, `forbidden`, `rate_limited`,
...).

A storage write from a browser session must come from the hub's own origin:
`Sec-Fetch-Site: same-origin`, or, from a browser that sends no Fetch Metadata,
an `Origin` matching the hub's external origin (scheme, host and port). A write
with neither is refused (`403 cross_origin`). The same rule covers every other
write a browser session makes, such as a grant change or a delete. The shell's
own requests always qualify; `SameSite=Lax` alone would still let a page on a
sibling subdomain write.

**Lifecycle.** Data belongs to the canvas id:

- Deleting the canvas deletes its data, every scope and every viewer. Restoring it from
  [Recently deleted](#recently-deleted) brings it back.
- A **copy** starts with no data. An **overwriting copy** replaces the target's
  files and grants, so it also deletes the target's data, every scope. If the
  data can't be removed, or the copy fails before its files land, the copy
  fails with `500` and changes nothing, data included. A **transfer** works the
  same way, and a transfer whose `from` no longer matches (`409`) deletes
  nothing.
- **Snapshots** and **revert** cover files only. A key version is a write
  guard, not data history; a revert leaves saved values as they are.
- A **push** to an existing canvas replaces files and leaves data alone.
- A **new canvas** (create, push or copy to an unused id) never inherits data
  left under its id: before the canvas exists, the hub moves any such data
  aside under `<dir>/meta/canvas-data/orphaned/`, including collections, uploads
  and private browser storage. If it
  can't, the create fails with `500` rather than hand the data on.
- Removing a grant, or the canvas changing hands, drops data as described
  above.

**Storage.** Shared keys and named records use a transactional database under
`meta/canvas-data/<id>.app/`. The first data access migrates legacy
shared keys without changing their JSON, browser API or machine API. The
private `viewer` scope still uses `meta/canvas-data/<id>.json`; `localStorage`
continues to be separate. A store the hub cannot open or validate fails closed
for that canvas. Back up the hub data directory before upgrading; an older
hub cannot read shared writes made after migration. See [stability](stability.md).
If a purge and its rollback fail, the hub keeps the parked `.pending` data
for operator recovery; restart cleanup does not remove it.

**Machine API.** An agent reads and writes a canvas's `shared` data with the
credential it already pushes with (`GET`/`PUT`/`DELETE
/api/canvases/{id}/data/shared/{key}`, `GET /api/canvases/{id}/data/shared` to
list), for example to seed a canvas before a person opens it. The `viewer` scope
is browser-only, and clearing it is the bare admin push token's or the owner's
browser session's. `scrim mcp --hub` exposes the same `shared` routes as
`list_canvas_data`, `get_canvas_data`, `set_canvas_data` and
`delete_canvas_data` (see [mcp.md](mcp.md)); it has no tool for the `viewer`
scope or the purge. Named collections and uploads also have a
[machine HTTP API](../api/openapi.yaml); they are not exposed by those MCP tools.

### Shared collections

On an Accounts hub, use collections for votes, notes and trackers. An owner
configures a collection with `scrim.collections.configure("notes", {contributors: true})`.
The owner must confirm contribution changes in the hub's own dialog; loading a
canvas can't silently enable them. The same applies to upload policy.
Editors can change records in existing collections. A named user or group
with the **Contributor** role can add records, and update or remove their
own records, only in collections with contributions enabled. This role
can't edit the page's source. Canvas members with read access can read every
record; a share link alone cannot. Contributions stay if the author loses
access. Retain private settings in `localStorage` or `storage.viewer`.

```js
if (await window.scrim?.collections?.available()) {
  const notes = scrim.collections;
  const readPage = async () => {
    try {
      renderNotes(await notes.list("notes", { limit: 25 }));
    } catch (err) {
      showNotesError(err.message);
    }
  };
  const stop = notes.subscribe("notes", readPage);
  window.addEventListener("pagehide", stop, { once: true });
  await readPage();
  // On a user's action, use expectedVersion: null for a new record.
  // For updates and deletes, use the version from read() or list().
}
```

`list` takes optional `prefix` (record key prefix), `after` (the previous
page's `next`), and `limit` (1–100, default 50). `read` returns the value and
its `version`, or `null` for a missing key in an existing collection. A
collection is not created by a read or by setting a record. Record writes
require a precondition; after a `412 precondition_failed`, keep the user's
draft and reread before reconciling. Individual records are limited to 64
KiB of JSON. A canvas can have up to 256 named collections.

Subscriptions invalidate the relevant data after it commits. The shell uses
its existing connection, resyncs on reconnect, and never reloads the page
for a data-only change. Refresh just the changed list or record, not the
form containing an unsent draft. `scrim.storage.subscribe(handler)` similarly
notifies signed-in canvas members about changes to the original shared keys.

### Canvas uploads

An Accounts hub can offer uploaded attachments independently of its page
files. `scrim.uploads.upload({signal, onProgress})` opens the shell's picker,
shows who may see the file, and returns metadata once it is approved and
stored. The progress callback receives `{loaded, total}`; an abort signal can
cancel the transfer. `list()` gives metadata and availability, `open(id)`
shows the attachment's name and size before asking for download confirmation,
`remove(id)` deletes an attachment, and `subscribe(handler)` invalidates the
list after changes. Confirmation leaves canvas fullscreen so the hub's
dialog is visible. File and contribution dialogs report `busy` when another
dialog is open or for three seconds after the person dismisses one.

Owners and editors can upload and remove any attachment. Owners can
additionally enable Contributor uploads with `scrim.uploads.configure({contributors: true})`.
Contributors can remove their own uploads. Files are readable by current
signed-in canvas members, never by a share link alone. Scrim accepts PNG,
JPEG, PDF and CSV, up to 20 MB per file and 5,000 files or 1 GB per canvas.
The hub allows two minutes to receive the file before scanning. A canvas
edit waits until an open file dialog closes before reloading the page content.
Attachments are downloads, not page source, and follow the same canvas
deletion, restoration, transfer and copy rules as shared data. A page that
uses viewer-owned tools cannot write shared records or uploads from a
browser session.

Uploads require an operator-configured scanner. Set `SCRIM_HUB_UPLOAD_SCANNER`
to an absolute executable path. The scanner receives one absolute path and
must return 0 for clean, 1 for rejected, or another nonzero status on failure.
A missing, failed or timed-out scanner does not publish the file. The hub
defaults to 2 GB of uploads across canvases and keeps 500 MB of disk space
free; operators can adjust those using `SCRIM_HUB_UPLOAD_MAX_BYTES` and
`SCRIM_HUB_UPLOAD_MIN_FREE_BYTES` respectively (bytes). Configure a scanner in
the hub's runtime before enabling uploads; doing so does not change local
mode or publish any files on its own.

### localStorage

```js
localStorage.theme = "dark";              // there after a reload, and on the viewer's other devices
const seen = JSON.parse(localStorage.getItem("seen") ?? "[]");
```

Reads and writes are synchronous and start working before the page's first
script, so an existing page needs no change. Each signed-in viewer has their own
copy per canvas, kept apart from their `scrim.storage` data. Access, privacy and
lifecycle are those of the `viewer` scope above: the canvas's author can read it
through their script, it goes when the viewer's access does or the canvas
changes hands, and `DELETE .../data/viewers` clears it too. Turning off the
`storage.viewer` capability turns saving off, and keeps what is saved.

| Limit | Value |
|---|---|
| one viewer's items in one canvas | 64 Mi characters, keys and values together (a browser allows about 5 million) |
| keys | 100,000 |
| one save | 256 MiB encoded |
| saves under way at once, per viewer | 4 |
| every viewer of a canvas together, on disk | 1 GiB, past which items can still be removed or made smaller |
| free disk space localStorage leaves alone | a tenth of the hub's disk, at most 1 GiB |

Past the first two, `setItem` throws `QuotaExceededError` like a browser. The
others are known only to the hub, which refuses the save: the page keeps its
change until it is closed, and the browser console says it was not saved.

The last one protects what shares the disk with it: canvases, comments and
sign-ins. While the disk is that full, a save that would store more gets `507
storage_full` and the page tries again every minute, so it goes through once
there is room. Items can still be removed, unless the disk is so full that the
hub can't rewrite the viewer's file without them; clearing everything always
works. The hub logs `the disk is almost full, so localStorage is not growing`
for each refusal, which makes a good alert.

- **Saving** happens in the background, at most four times a second, and is
  retried until the hub answers. A change survives navigating inside the canvas
  and, when small (about 20,000 characters), closing the tab right after making
  it. With more than that unsaved, the browser asks before leaving.
- **Without a sign-in** (a share-link visitor, an Open hub) and with
  `storage.viewer` off, it works but is kept only until the tab is closed or
  reloaded.
- **Two tabs** each keep the copy they loaded and see the other's changes after a
  reload; there are no `storage` events. Saves are per key, last write wins.
- **All of it loads with each page**, before the page's own scripts. Large data
  makes the page slower to open.
- A frame nested inside the canvas has no `localStorage` of its own.

The items arrive in a script the hub adds to each framed page,
`__scrim/local-storage.js`, so a canvas file at that path is not served in the
frame. If that script fails to load, `localStorage` throws, so a page never
mistakes a failed load for empty storage.

On disk, each viewer of a canvas has an append-only log,
`<dir>/meta/canvas-data/local/<id>/<hash>.log`, beside a small `.json` record
naming the viewer (both `0600`). It is rewritten with only the current items once
more than half of it is out of date. A line cut short by a crash is dropped on
the next read. Any other damage answers `503` for that viewer and canvas until
the file is repaired or their data is purged.

**The local daemon has none of this.** Its frames get no `scrim.storage`
client and it serves no storage routes, so a canvas meant for both should
feature-detect `window.scrim?.storage` and fall back to memory.

## Tool connections

In **Devices & access → Tool connections**, people connect to remote
[MCP](https://modelcontextprotocol.io) servers with **their own login**.
The operator can suggest servers; each account can dismiss or restore those,
and, on a hub that allows it, add private servers of its own. The entries and
[what their tools may do](#what-each-tool-may-do) belong to the account. The actual OAuth logins still
belong to one browser session. Removing an entry ends its connections in all
browsers and invalidates its canvas approvals, even if it is added again.

It is off by default, and only an Accounts hub can have it: with these settings
an Open hub refuses to start. Two files turn it on:

- `--tool-servers-file PATH` (env `SCRIM_TOOL_SERVERS_FILE`) lists the servers:

  ```json
  {
    "allow_personal_servers": true,
    "servers": [
      {
        "name": "notes",
        "url": "https://notes.example.com/mcp",
        "issuer": "https://login.example.com",
        "client_id": "scrim",
        "client_secret_file": "/etc/scrim/tool-secrets/notes",
        "tools": ["search_notes", "read_note"]
      },
      {
        "name": "weather",
        "url": "https://weather.example.com/mcp",
        "auth": "none",
        "tools": ["forecast"]
      }
    ]
  }
  ```

- `--tool-secret-file PATH` (env `SCRIM_TOOL_SECRET_FILE`) holds the hub's half of
  the encryption key: at least 32 random characters (`openssl rand -hex 32`),
  used for nothing else. The hub refuses to start if it equals the session secret
  or one of the hub's tokens.

| Field | |
|---|---|
| `name` | What people see and the log says: lowercase letters, digits and hyphens. A connection is tied to it, so a renamed server has to be connected again |
| `url` | The server's MCP endpoint, over streamable HTTP. HTTPS, except on loopback |
| `tools` | The only tools to offer. A name counts as usable only if the server also marks it read-only (`readOnlyHint`) |
| `discover_tools` | Use `true` instead of `tools` to offer every tool the viewer's login can use there, also those that change or delete things. What they may do is up to [each person](#what-each-tool-may-do) |
| `issuer` | The one authorization server that may issue logins for it, exactly as its metadata spells it. Its sign-in, token and revocation endpoints must be on that same host, or connecting is refused |
| `client_id`, `client_secret_file` | scrim's registration there. Leave the secret out for a public client |
| `auth` | `"none"` for a server without sign-in; it then takes no `issuer` or client |

The hub reads both files, and the client secrets, once at start.
Set `allow_personal_servers` to `true` to let accounts add their own URLs.
It defaults to off. The `servers` list may be empty when personal servers
are enabled. Personal servers support Streamable HTTP over public HTTPS on port
443; loopback, internal and other special-use addresses are refused. Use an
operator suggestion for a LAN gateway. Turning the setting off hides personal
servers and stops outbound requests to them, including requests to revoke a
login. Existing registrations still reserve their aliases for their owner; a
same-name suggestion does not replace them. Signing out while they are paused
deletes the hub's copy of their logins. Revoke the grant at the provider if it
also needs to end there.

To add a personal server, a person pastes its address. The hub asks that address,
without a login, how people sign in there, and shows the issuer it names before
anything is saved. From then on only that issuer counts. If the issuer advertises
Dynamic Client Registration for public clients, that is all. Otherwise the person
registers a public client there with the exact callback the hub shows, and enters
its ID. If the hub can't work it out, they can enter the issuer by hand. A server
whose issuer lacks something in the next paragraph is refused here, with the
reason. Many public services lack one of them today.
Personal OAuth requires PKCE S256, an authorization response issuer (`iss`,
RFC 9207), and an issuer-signed JWT access token whose only audience is the
exact MCP URL. A personal entry cannot use opaque access tokens, a shared
client secret, an API key, or a locally launched stdio server. An operator
can still configure a suggestion for an issuer the operator trusts to enforce
resource binding for its opaque tokens.

**Register scrim yourself.** At each server's authorization server, create a client
for the authorization code flow with PKCE (`S256`) and this exact redirect URI,
with the hub's own address and the `name` from the list:

```text
https://scrim.example.com/tool-connections/notes/callback
```

**Use a client of its own for each server.** Some providers treat all of a person's
logins through one client as one, and end them all when one is revoked. With a
shared client, disconnecting one server could then end the others too.

**Have the provider give each login one audience**, the server's own address. A
login that another server accepts too could be used there by the first one. The hub
refuses an access token that names, among its audiences, the address of another
listed server or the root of that server's host. It only sees that in a JWT whose
audiences are addresses: with an opaque token, or an audience that is just a name,
it can't tell, so there it is up to the provider and the servers. Servers on the
same scheme, host and port count as one, because one gateway serves them all and
sees every login anyway.

The hub never asks for `offline_access` and never asks for more access when a
call is refused. It asks for the scopes the server names in its challenge or
metadata. Give the client only the access the user needs. `readOnlyHint` is the
server's own word about a tool, not a permission boundary.

**What a person sees.** The page calls the servers *services* and shows each one's
`name`, full address and how many of its tools the hub can use. The list can be
sorted, and the browser remembers how. *Manage* sets [what its tools may
do](#what-each-tool-may-do), and removes or dismisses a server. *What connecting does* under
the list explains whose login is used and how to undo it. *Connect* goes to the
server's sign-in and back. The
connection works only in that browser, and ends when they disconnect, sign out,
end that browser from another one, or their session runs out, and when an
operator disables the account. Calls under way stop at once. The hub also revokes
the login at the provider when it can open it and the provider has a revocation
endpoint ([RFC 7009](https://www.rfc-editor.org/rfc/rfc7009)). Signing in to the hub
again without signing out first ends that browser's connections in the same way. The
hub can't open a login it hasn't used in the last few minutes unless that browser is
the one asking, so ending another browser's session may only delete the hub's copy.
Enabling an account again doesn't bring its connections back.

A browser that was signed in before the feature was turned on has no key yet.
*Connect* there signs the person in to the hub again first, which mostly takes no
typing, and then goes on to the server. Set a fixed `--oidc-session-secret`, or every
restart signs everybody out and ends their connections.

### What each tool may do

Under *Manage*, each server's tools are in two groups: **Read-only tools**, which the
server marks as such (`readOnlyHint`), and **Write/delete tools**, which are all others.
A person sets each group, and can give any single tool a setting of its own:

| Setting | When a page that the person allowed uses the tool |
|---|---|
| *Always allow* | It runs. The start for read-only tools |
| *Always ask* | scrim shows the person that call, with its arguments, and runs it once if they say so. The start for write/delete tools |
| *Blocked* | Nothing. Pages are told that the tool isn't there |

The settings belong to the account, count in all its browsers, and are never anybody
else's. A new one counts from the next call, and stops the calls under way to that
server. It doesn't make a page that the person allowed ask for leave again, so a page
allowed while its changes had to be confirmed makes them unasked once the person sets
those tools to *Always allow*.

The hub learns what is there, and what only reads, when it lists the server's tools: as
somebody opens **Devices & access** or presses *Refresh tools*. A tool that came later
gets its group's setting. One that is gone, or that isn't marked as read-only any more,
loses an *Always allow* of its own, and keeps any other setting. Until the first list, a
tool from before the hub had groups counts as one that writes. A tool that counts as
read-only has to be marked so at the moment of the call too, or the call is refused.

**Before going back to a scrim version without these settings**, know that it doesn't
read them: a tool that was blocked here is on again there, and asks before each call.

### What is stored

`meta/tool-connections.json` has one entry per person, browser session and server:
those three, when it was connected, and the login encrypted with AES-256-GCM. The
key comes from the tool secret **and** a random value that only that browser has, in
an `HttpOnly` cookie. The hub never stores or logs that value, so the file and the
tool secret together open nothing. What this does and doesn't protect against is in
the [threat model](threat-model.md#tool-connections-hold-other-systems-logins).

**Leave this file out of backups.** An old copy can hold logins that were ended
since. It is of little use: it takes the browser's cookie and a session that is
still live, and the hub renews a login that has a refresh token before its first
use after a start, which fails for one the provider revoked. That leaves one gap:
where the provider doesn't revoke, or issued no refresh token, a disconnected login
could work again in the same browser until it expires. So **after restoring the hub
from a backup, delete `meta/tool-connections.json` before starting it.** People then
connect again. Changing the tool secret does the same for every copy at once, but
people also have to sign out and in again.

## Pages that read tools

On a hub with [tool servers](#tool-connections), a canvas can show data from them
as **whoever is looking at it**. Two people who open the same page each see their
own. The page never gets a login: it asks, scrim's own page around it calls the
hub, and the hub calls the tool.

A page lists what it reads in a file `scrim.json` beside its `index.html`:

```json
{ "tools": { "notes": ["search_notes", "read_note"] } }
```

A page gets the tools on its list that the viewer has connected and not blocked, once
the viewer has allowed the page to use them. [Each person's own
settings](#what-each-tool-may-do) say which of them run right away and which scrim asks
about before every call. A canvas without a tool list is served exactly as before.
All of the page's code still has to be from the viewer or from
[trusted authors](#trusted-authors).

```js
const tools = await scrim.use("tools");
let ready = false, busy = false;
tools.onStatus("notes", (status) => {
  ready = status === "ready";
  search.disabled = !ready || busy;
  list.className = ready ? "" : "scrim-placeholder";
  list.textContent = ready ? "Ready to search" : "Your notes go here";
});
search.addEventListener("click", async () => {
  busy = search.disabled = true;
  try { show(await tools.call("notes", "search_notes", { query: "beds" })); }
  catch (e) { list.textContent = e.message; }
  finally { busy = false; search.disabled = !ready; }
});
```

`call` resolves to the tool's structured result, or to `{content: [...]}` with its
MCP content if it has none. Any call may bring up scrim's question to the viewer, so let
them start one that changes something with a click, and don't retry a declined or
uncertain one by itself. `onStatus` calls
back at once and after every change,
and returns a function that stops it. The class `scrim-placeholder` makes an
element a quiet box with a dashed border, to say what is missing in. The page's own
CSS overrides it.

| Status | Means |
|---|---|
| `connect` | The viewer hasn't connected their login to that server |
| `approve` | They haven't allowed this page to read |
| `declined` | They said *Not now*, or stopped allowing it |
| `ready` | Calls can work |
| `down` | The server didn't answer. It turns `ready` again after a while, so the page can try |
| `not_trusted` | The page may hold code from somebody who isn't a [trusted author](#trusted-authors). Nothing the viewer does changes that |
| `no_access` | It can't work for them: they are not signed in, opened the page with a share link, the server refuses their login, or the page or operator doesn't list it |

A failed call rejects with an `Error` whose `code` is a status above other than
`ready`, or one of these:

| Code | Means |
|---|---|
| `login_required` | Not signed in to the hub |
| `not_listed`, `not_read_only` | The page or the operator doesn't list the tool, the viewer has blocked it or doesn't have it, or its server doesn't mark it read-only any more |
| `tool_error` | The tool itself failed; `message` has up to 4 KiB of its text |
| `invalid_request`, `arguments_too_large` | The arguments aren't an object, or are over 64 KiB |
| `result_too_large`, `timeout` | Over 8 MiB, or over 60 seconds |
| `action_outcome_unknown` | A call that may change something, or that the viewer confirmed, may have reached the server, but scrim can't tell what came of it. Check the service before trying again |
| `busy`, `rate_limited` | Too many calls: see the limits below |
| `changed` | The page was edited since it loaded; scrim loads it again |
| `ended` | Access, the connection or the approval ended while the call ran |
| `not_found`, `unavailable` | No access to the canvas any more, or the hub can't do it now |

Results are not kept on the hub, and are sent with `no-store`.

| Limit | From one page | One person, all pages | Whole hub |
|---|---|---|---|
| Calls under way | 6; the shell queues 200 more | 12 | 64 |
| Calls started | 120 at once, then 2 a second | 240 at once, then 4 a second | |
| Allowing and stopping | | 30 at once, then one every 2 seconds | |
| Opening a page, and other looks at where one stands | | 120 at once, then 2 a second | |

A call is under way until its answer has reached the browser. One that stops reading
is cut off after two minutes, and no answer takes longer than five.

### Saving a file

Such a page can't download anything by itself ([the block](#the-block)). It can offer
a file to the viewer:

```js
save.onclick = async () => {
  const saved = await tools.save("beds.csv", makeCSV()); // text, bytes, a Blob, or a promise of one
};
```

scrim shows the name and size in its own window, over the hidden page. Nothing is saved
until the viewer presses **Save**. Then the browser saves it like any download. An iPhone
or iPad opens its share sheet instead, with *Save to Files* and the apps that take the file:
Safari can lose the name of a download from a page. Closing the sheet goes back to the
prompt. `save` resolves to whether they pressed **Save** (and, with a share sheet, finished
there), and not to what happened to the file next. Offer the file
right in the click, as above: data that takes longer goes in as a promise. A file that is
ready while scrim shows another prompt waits for its turn. *Don't save* ends every file
that waits, and `save` resolves to `false` for each. scrim can't stop the page's own work
for them, so stop fetching once `save` has settled.

scrim takes what a file name can't hold out of the name, and saves under the name it
shows. The browser may still change it, for example to add a number. scrim doesn't look
at what is in the file. It keeps no copy, and nothing is sent to the hub.

A failed offer rejects with an `Error` whose `code` is one of these:

| Code | Means |
|---|---|
| `needs_click` | The viewer hasn't clicked in the last few seconds, or pressed *Don't save* less than 6 seconds ago |
| `file_too_large` | Over 100 MiB |
| `busy` | 10 files are waiting |
| `invalid_request` | No name, one over 1,000 characters, or something that isn't text, bytes or a Blob |

### Trusted authors

A page's code sees what it reads, so the hub first decides whose code that is. A page
gets a viewer's data only if everybody whose code may be in it is **that viewer or a
trusted author**. The hub checks this by itself, when it says what the page may do,
when somebody allows it, and before and after each call. It doesn't matter which
browser the viewer has. It counts:

- **Whoever can change the page now**: its owner and everyone who may edit it. A group
  or *everyone* with editing always fails, since the hub can't list who that is, and so
  does an address that nobody has signed in with yet. Viewers and commenters don't count.
- **Whoever wrote what is in it**, also if they can't edit it any more, or did so before
  it was copied, transferred or taken back to an older version.

List the trusted authors by email in `--tool-page-authors`. An entry means the account
that holds the address, like `--operator-email`: its person has to have signed in once,
with the provider reporting the address verified. Entries that name nobody, or a disabled
account, trust nobody, and the hub logs an error for each at the start. A malformed or
repeated entry, or a list without tool servers, stops the start. By default the list is
empty, and a page then reads only for a viewer who is its one author.

**List only people you would trust with every viewer's data.** A person's devices and
agents count as that person, so that goes for what their agents write too.

A page that fails asks its viewers for nothing and shows its placeholders. The **Tools**
button says so. Its owner also reads there who else can edit it, or that others may have
written part of it. An owner who isn't on the list reads that the page works for them only.
When a page stops passing (a new editor, a new owner, an entry gone at the next start),
the approvals of it end and the calls under way stop.

#### Who wrote a page

The hub keeps the accounts that wrote each canvas's files in `meta/content-writers/<id>`, and
beside each saved version. It holds nothing else, and no answer gives the names out.

| Change | Who counts as its writers then |
|---|---|
| `scrim push`, `scrim post`: every file replaced | Whoever pushed, alone |
| One file written or edited, by API, MCP or in the browser | Those from before, and whoever wrote |
| A copy, or a return to a saved version | Those of the copied canvas or that version, and whoever did it |
| A transfer, a new title, the migrations | No change |
| Anything with the **admin push token** | Unknown |
| Edits straight on the hub's disk | No change |

Unknown writers fail for everybody. That is so for **canvases and saved versions from before
the hub kept this record**, for one that can't be read, and for a change that the hub's end
cut short. The admin push token is a shared secret that names nobody, so what it wrote
could be anybody's. For the same reason, a canvas that the admin still owns always fails:
[transfer](#operator-migration) it to a person first.

**To get a canvas out of that**, a trusted author reads through its files and pushes all of them
again: `scrim push <id>`, or the `push` tool of a local `scrim mcp`. They are then its only
writer. Someone who isn't on the list can do the same for a page that only they look at. Agents on the hosted MCP server can write single files only, so they make a new canvas.

A change on the hub's disk is the operator's own doing, and the hub can't see who made it.
It leaves the record as it is, and still makes the hub ask for a new approval
([below](#who-sees-what)).

What this doesn't cover is in the
[threat model](threat-model.md#only-trusted-authors-pages-get-a-viewers-data).

### Who sees what

scrim asks a person two things, in its own window over the hidden page: to connect
their login (once per browser and server), and to allow this page, naming
its owner and every tool, and whether it could change anything without asking. *Not now* holds until that tab closes. The **Tools**
button in the canvas's bar opens both again, and *Stop allowing* there ends an
approval at once.

The prompt names tools in words made from their names, so `read_note` is "Read note".
*Exact tool names* under the list shows them as they are listed. scrim doesn't use the
titles that a server gives its tools: an approval doesn't cover those, and a server can
change them at any time.

An approval is one person's, for one canvas and the tools it listed. scrim asks once, and
again only when:

- the page wants a tool that the person hasn't allowed it, or one of its tools isn't
  marked read-only any more, or is now;
- a server's address or login settings changed, or it was removed and added again;
- the canvas has another owner, or was taken back to an older version;
- its files changed and the hub can't tell who did it: with the admin push token, or on
  its disk.

An edit by the person or by a [trusted author](#trusted-authors), from any of their
devices or agents, asks nobody again. One by anybody else ends the page's use of tools, as
above. Nor does it matter that a server got or lost other tools, or that the person
changed a tool's setting. A copy starts without approvals. Losing
access to the canvas ends them, also through a group (once the person signs in
again), and so does disabling the account. They last through a restart.

If the hub can't save that somebody stopped a page, it says so, and keeps trying
until it can. The approval has ended meanwhile, but a restart before then would
bring it back.

After an edit, scrim loads the whole tab again and not only the page in it, and the
page from before can't call a tool any more.

The hub notices edits made straight on its disk by each file's size and time. One
that keeps both, as `rsync` or a restored backup can, asks nobody again.

It works for people signed in to an Accounts hub who can view the canvas
themselves. Someone who has only a share link, a device token, a forwarded agent and
the admin push token can't make a call, and none of them can allow one.

### The block

The page's code sees what the tools return, and its author wrote that code. So a
canvas that lists tools runs with more taken away than others:

- It loads and calls **nothing but its own files**: no CDN, web font, map tile or
  other hub address. Put libraries in the canvas.
- No forms that submit, pop-ups, nested frames, WebRTC, clipboard or fullscreen, and a
  link opens nothing outside the page.
- No downloads, except a file that the viewer [saves in scrim's own prompt](#saving-a-file).
- It can't write [shared storage](#canvas-storage), only read it. Viewer storage and
  `localStorage` work as before, and stay with that viewer.
- Script runs only in HTML pages. An SVG works as a picture in a page, but going to one,
  or to any other file with markup, shows its text.
- The element picker and *Edit* in the browser are off.
- A browser without [Trusted Types](https://developer.mozilla.org/docs/Web/API/Trusted_Types_API)
  shows a note that it is too old, and not the page.

**The block stays.** Once anybody has allowed a canvas to read, its ID keeps the
block for good: when its tools are taken out again, after a revert or a transfer,
and if it is deleted and made again. Otherwise an edit could send out what an
earlier version left in a viewer's storage. To have the page without it, copy it
to another ID, which takes no viewer's data along. If the operator stops listing
tool servers, the block stays too.

The [threat model](threat-model.md#pages-that-read-tools-may-not-pass-it-on) says
what this stops, and what it can't.

## Recovering a corrupt store

### What a hub keeps on disk

Everything lives under the hub's data directory (`/data/hub` in the chart):

| Path | What it holds | If it is unreadable |
|---|---|---|
| `canvases/<id>/` | Canvas files | That canvas only |
| `versions/<id>/` | Snapshots | That canvas's snapshots only |
| `meta/content-versions/<id>` | Live content revision, not a backup | Versioned reads and writes fail for that canvas |
| `meta/content-writers/<id>`, `versions/<id>/*.writers` | [Which accounts wrote](#who-wrote-a-page) the files | That page reads no tools until someone pushes all its files |
| `meta/<id>.json` | A canvas's title, icon, owner and grants | That canvas is refused (`500` or a denial), never read as unowned |
| `meta/accounts.json` | Accounts: disable flags, email bindings | **Store failure**, see below |
| `meta/tokens.json` | Devices | **Store failure** |
| `meta/sessions.json` | Browser sign-ins (OIDC hubs only) | **Store failure** |
| `meta/agent-connections.json` | Agent connections and their revocations | **Store failure** |
| `meta/tool-connections.json` | People's logins at [tool servers](#tool-connections), encrypted (only with tool servers) | **Store failure** |
| `meta/tool-servers-by-account.json` | Account-owned server entries, dismissed suggestions and tool settings; no login credentials | **Store failure** |
| `meta/page.tools.json` | Who allowed which [page to read tools](#pages-that-read-tools), and which canvases keep the block | **Store failure** |
| `meta/principals.json` | Share-dialog autocomplete | Tolerated: read as empty |
| `meta/canvas-data/<id>.json` | Private per-viewer data | That canvas's private storage only |
| `meta/canvas-data/<id>.app/` | Shared keys, named records and attachments | That canvas's shared data only |
| `meta/canvas-data/orphaned/` | Storage moved aside, never read back | Nothing; safe to delete |
| `trash/<item>/` | One [recently deleted](#recently-deleted) canvas, laid out like this directory, and its `item.json` | That canvas can't be restored. The hub leaves it alone and says so in the log |
| `push-staging/` | Pushes and copies in progress | Nothing; temporary |
| `daemon.json` | Running process state | Rewritten at start |

### Reserved canvas names

A canvas's record is `meta/<id>.json`, next to the hub's own files. So on a hub
these names can't be canvas names, in upper or lower case:

`accounts`, `agent-connections`, `principals`, `sessions`, `tokens`, `tool-connections`

Creating, pushing, posting or copying to one answers `400` with "that name is
reserved". The list is the same on every hub, whether or not it uses that
file yet. The local daemon keeps none of these files and reserves nothing, so a
local canvas with such a name needs another one on the hub.

A directory with a reserved name can still be under `canvases/`, from an older
version or copied there by hand. The hub never writes a record for it and never
deletes the file its name matches: it can't be changed, shared, copied or
deleted through the hub, the startup sweep skips it and says so in the log, and
the two migrations list it under `failed`. To use it again, stop the hub, rename
the directory to a free id and start the hub. The canvas then belongs to `admin`
until its ownership is [moved](#operator-migration). If an
older version already wrote a canvas record over one of the files, the hub
reports that file as unreadable: restore or reset it, as below.

### What failing closed means

The store files fail closed. If one exists but can't be read or parsed,
the hub never reads it as empty and never writes over it. It still starts,
but refuses every request that needs that store with `503`:

- `accounts.json`: every session, device and agent connection. Logins fail too.
- `tokens.json`: every device.
- `sessions.json`: every browser session, and every new login.
- `agent-connections.json`: every forwarded agent call (`scrim mcp` on behalf of a person).
- `tool-connections.json`: every tool connection, and nothing else.
- `page.tools.json`: every call and approval for a page that reads tools. Everything
  else works, but **every** canvas is served with [the block](#the-block), since the hub
  can't tell which ones need it.

A *missing* file is an empty store, which is how a hub first boots.

The bare admin push token consults none of these stores, so it keeps working
and is the recovery credential. `/healthz` stays `200`, because restarting
the pod repairs nothing. `GET /readyz` answers `503` and names the broken
files:

```json
{"status":"unavailable","failed_stores":["accounts.json"]}
```

The body names files only. Error text and file contents stay in the log. The
hub logs each broken store at startup and again every 5 minutes while it
stays broken. `/readyz` reuses its answer for 2 seconds, so a fix can take
that long to show.

`/readyz` checks one thing: that the store files can be read. It does not
notice a volume that is read-only or full, or a `meta/` directory the hub
can't list. Those show up as failed writes in the log, not here.

Alert on `/readyz` rather than using it as a Kubernetes readiness probe while
the hub runs as a single replica. A failing readiness probe would take the
only hub out of its Service, so a partial failure would become a total one and
the admin token could no longer reach it through the ingress. The chart keeps
both probes on `/healthz`.

### Restoring or resetting

Prefer a restore. Put the file back from a backup (a volume snapshot or a copy
of `meta/`), keeping the `0600` mode. The image has no shell, so edit the file
from a helper pod that mounts the volume while the hub is scaled to zero, then
scale it back up. Restoring with the hub stopped is the safe path. If you do
edit a live hub, it re-reads `tokens.json` on the next request, but reads the
others only at start, so it needs a restart for those. A restore loses whatever changed
after the backup was taken: tokens minted since, plus revocations and disables
made since. Redo those.

Reset (move the file aside, so the hub starts it empty) only when there is no
backup. What a reset loses depends on the file:

| File | A reset loses | What to do |
|---|---|---|
| `sessions.json` | Every browser sign-in. People sign in again. | Nothing; this is the safe one |
| `tool-connections.json` | Every tool connection. People connect again. | Nothing; also safe, and better than restoring an old copy |
| `page.tools.json` | Every approval, and which canvases keep [the block](#the-block) after their tools were taken out | Read the note below first |
| `tokens.json` | Every device. Every CLI and agent token stops working. | People re-run `scrim login` or re-mint tokens |
| `agent-connections.json` | Every revocation | Read the warning below first |
| `accounts.json` | Every disable flag and email binding | Read the warning below first |

> **Resetting `page.tools.json` lifts the block** from canvases that don't list tools
> any more. An edit to one could then send out what its viewers' storage holds from
> before. If the file is legible at all, keep its `blocked` list: a file with that
> list, `"version": 1` and `"approvals": []` is valid. A backup from before the last
> approvals has the same gap for the canvases approved since, and it brings back
> approvals that were withdrawn since.

> **Resetting `agent-connections.json` re-admits revoked agents.** A revoked
> client that still holds a valid token from the identity provider is admitted
> on its next call, and that can happen before you get a chance to revoke it
> again. Before you bring the hub back with an empty file:
>
> 1. Recover the revoked connections, the `subject` and `client_id` of every
>    record with a `revoked_at`, from the corrupt file if any of it is legible,
>    or from an older backup.
> 2. At the identity provider, revoke scrim's grant for each of those clients,
>    so they can no longer get or refresh a token.
>
> Only then start the hub. Revoking at scrim alone never cut a client off for
> good ([identity.md](identity.md#agent-connections)).

> **Do not reset `accounts.json` unless it is unavoidable.** An empty file
> means nobody is disabled and nobody has an account: every session turns
> anonymous, and every device and agent is refused, until its person signs in
> again. That sign-in creates a fresh, enabled account, so a disabled person who
> signs in is let back in, and you can't re-disable them before it
> (`PATCH /api/accounts/{sub}` is `404` until then). If you must:
>
> 1. Disable each disabled person at the identity provider first, so they can't
>    sign in or get new agent tokens.
> 2. Revoke what they already hold: their devices (`DELETE /api/tokens/{id}`
>    with the admin token; the ids are in `tokens.json`), their sessions (reset
>    `sessions.json` too, which signs everyone out), and their agent
>    connections (revoke scrim's grant for their clients at the identity
>    provider, as above).
> 3. Start the hub, and disable each account again as it reappears in
>    `GET /api/accounts`.
> 4. Check `bound_emails` in `GET /api/accounts`. The next person to sign in
>    with a verified address takes its binding, and with it every canvas, grant
>    and device that records only that address. One that records an account's
>    `sub` (the [identity migration](#identity-migration) adds it) stays that
>    account's.
>
> See [identity.md](identity.md#account-records).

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
Its `info.version` is the hub's release, except where
[stability.md](stability.md#openapi-document-version) says it is a placeholder.
Only YAML is served (scrim adds no YAML-to-JSON dependency; modern tools read
YAML natively).

The machine API is gated by a bearer token on **every** call, reads included,
separate from the browser read gate (CIDR/read-token or OIDC). The admin push
token is the credential that always gets past the gate: it authorizes any
method on any hub, except that on an Accounts hub it creates no canvas or device
(the [recovery-only rule](#hub-modes)). A [device token](identity.md#devices-device-tokens) authorizes writes
the same way, but only authorizes *reads* on a hub configured with OIDC — with
no OIDC, every non-admin GET falls through to the browser read gate, which
inspects the client IP and the read token and never the bearer, so a device token
buys nothing there. Under OIDC, per-canvas machine-API reads are additionally
visibility-filtered: a device token only sees canvases its owner may view.

File PUTs may carry a
`Content-Encoding: gzip` body and GETs an `Accept-Encoding: gzip` request; the
hub inflates/deflates transparently (the per-file cap applies to the decoded
size).
