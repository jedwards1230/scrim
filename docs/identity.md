# Identity: login, ownership & sharing

Who can reach a scrim hub, who they count as, and how to cut them off. All of it
is hub-only and opt-in: the local daemon uses none of it, apart from the
rows of the [credential table](#credentials) that name it.

## The model

**Access belongs to people.** A person is an [account](#account-records), and
three kinds of thing act for them:

- a **browser session**: a browser they [signed in from](#browser-sessions-devices);
- a **device**: a CLI, an agent or an MCP client holding a token of theirs,
  usually made by [`scrim login`](#scrim-login) (see [Devices](#devices-device-tokens));
- an **agent connection**: an OAuth MCP client they let in through a shared
  `scrim mcp` (see [Agent connections](#agent-connections)).

A device or agent acts as its person, with no allowance of its own. What it
creates is theirs and, on an Accounts hub, private until shared.

The control is **revocation**. On an Accounts hub the person sees all three on
the Devices & access page (`/tokens`) and can cut off any one of them, and the
operator can [disable the whole account](#account-records). An Open hub has no
sign-in and so no such page: there, the operator or the device itself revokes a
device, and a single agent connection can't be cut off at the hub.

The **admin push token** is not a person. It is the operator's credential, for
running and recovering the hub.

Whether a hub has people at all is its [mode](hub.md#hub-modes):

| | Open | Accounts |
|---|---|---|
| Selected by | No OIDC configured (the default) | `--oidc-issuer` |
| People | None. An owner is an email string or `admin` | Accounts, keyed on the IdP's `sub` |
| Who reads | Whoever passes the network gate reads every canvas | The owner and the people it is shared with |
| Who writes | The admin push token, plus devices and agents within what their owner's email owns | People, through their sessions, devices and agents; the admin push token can fix existing canvases |
| Admin push token | Root write credential; mints devices | [Recovery-only](#the-admin-push-token-is-recovery-only-on-an-accounts-hub): creates no canvas or device |

Design rationale: [#48](https://github.com/jedwards1230/scrim/issues/48) and the
device model, [#184](https://github.com/jedwards1230/scrim/issues/184).

## Credentials

Every credential scrim accepts. The other docs link here rather than restating it.

| Credential | Who holds it | Acts as | Can and can't | Lifetime | How to revoke | Modes |
|---|---|---|---|---|---|---|
| **Browser session** (signed cookie) | A person's browser | The account of its `sub`; anonymous if there is no such account | Views what the person may see. Writes only from the hub's own pages: share, duplicate, delete, canvas storage, saving an existing markdown file or restoring a version on a canvas they can edit, and revoking the person's own sessions, devices and agents (or restoring an agent). Can't push, create or delete files, and can't mint a device without a [fresh sign-in](#minting-needs-a-fresh-sign-in) | 7 days idle, 30 days at most (both configurable) | Sign out, or the Devices & access page. For everyone: rotate the session secret and restart | Accounts |
| **Device token** (`scrim_dev_…`; older ones have no prefix) | A CLI, agent or MCP client | [Its person](#who-a-credential-acts-as) | Creates canvases, manages the person's own, and exercises their canvas roles. On Accounts, groups come from the last sign-in. Can't mint, list or revoke devices, or reach any viewer's private storage | 90 days idle, 1 year at most | `scrim logout` (itself only) or the admin's `DELETE /api/tokens/{id}`; on Accounts, also the Devices & access page | Both; on Open it adds no read access |
| **[Attestor](#the-attestor-credential)** | A shared `scrim mcp` | The person named in the `X-Scrim-Actor-*` headers it sends | Acts with the groups in the verified token. Never admin; refused without a complete actor | Until rotated | Rotate it and restart. One client, on Accounts only: revoke its agent connection | Both; on Open it adds no read access |
| **Admin push token** | The operator, CI | No person: `admin` | Open: everything except moving ownership. Accounts: reads, fixes, transfers and migrates, but creates nothing. Refused with any `X-Scrim-Actor-*` header. Never a viewer's private storage | Until rotated | Rotate it and restart | Both |
| **Share link** (`?k=…`) | Anyone with the URL | Nobody | Views one canvas and reads its shared storage. Never writes | Until deleted | Delete the grant; a transfer or the operator migration drops it too | Accounts; on Open every canvas is already readable |
| **Read token** (`?t=…`, then a cookie) | People browsing an Open hub | Nobody | Reads, once the CIDR check passes | Until rotated; the cookie lasts 24 hours | Rotate it and restart | Open; ignored with OIDC |
| **Frame token** (in the frame's URL) | The [canvas frame](#the-canvas-frame-sandboxed-and-token-authorized) | Read-only stand-in for whatever loaded the page | Reads one canvas's files | 12 hours idle, 7 days at most; gone on restart | Follows the credential that loaded the page and, on Accounts, the canvas's grants | Both, and the local daemon |
| **`scrim login` code** | The CLI, for one exchange | The person who just signed in | Buys one device token, with the matching PKCE verifier | About 60 seconds, one use | Expires | Accounts |
| **MCP OAuth token** | An MCP client | The person who authorized it | Presented to `scrim mcp`, never to the hub: `scrim mcp` verifies it, checks its `scrim:read`/`scrim:write` scope, and calls the hub with the attestor. It needs `--hub` (see [mcp.md](mcp.md#oauth-20-resource-mode---http-only)) | Set by the IdP | End the grant at the IdP; on Accounts, also revoke the agent connection | Both, through `scrim mcp --http` |
| **[Tool key](#tool-connections)** (cookie) | A person's browser, beside its session | Nobody on its own: it only counts with the session it was made for | Opens the person's encrypted logins at the [tool servers](hub.md#tool-connections) the operator listed. Every use needs it | As long as the session | Whatever ends the session. For everyone: change the tool secret and restart | Accounts, with tool servers |
| **Tool server login** (OAuth token) | The hub, encrypted; [never canvas script, a device or an agent](#tool-connections) | The person, at that tool server only | Calls that server's listed tools. The hub sends it only there, and to the provider that issued it | Set by the server's provider, and no longer than the session | Disconnect on the Devices & access page, whatever ends the session, or at the provider | Accounts, with tool servers |
| **Local capability token** (`?t=…`, then a cookie) | The person at that machine | n/a | Everything on that local daemon | Until the daemon restarts; the cookie lasts 24 hours | Restart the daemon | Local daemon only |

On an Accounts hub, [disabling an account](#account-records) refuses every
credential in the table that acts as it, at once. When a request carries both a
valid bearer and a session cookie, the bearer decides.

The CIDR allowlist is not a credential but a network position, and only an Open
hub checks it.

## OIDC login for reads

Setting `--oidc-issuer` puts the hub in Accounts mode and turns on OpenID
Connect login for **reads**, replacing the CIDR/read-token gate, so people can
browse from anywhere with a login. It works with any conforming IdP and **fails
closed**: the hub performs OIDC discovery at startup and **refuses to start** if
the issuer is unreachable or a required field is missing. Machine writes still
need a bearer token; the few writes a session may make are in the
[credential table](#credentials).

The flow is a standard authorization-code login with state, nonce, and PKCE; the
ID token is verified (signature via JWKS, issuer, audience, nonce) before a
signed, HttpOnly session cookie is minted. Unauthenticated reads redirect a
browser to `/auth/login` and return `401` to non-browser clients (the SSE stream
authenticates with the same cookie). Any user the IdP authenticates is accepted
on first login: identity keys on the standard `sub` claim, and there is no user
list to pre-seed.

scrim does not require `email_verified` to sign in, but an address counts for
nothing until the IdP reports it verified (see [Account records](#account-records)).
Some IdPs send `email_verified: false` by default (Authentik's default email
scope mapping is one). Map the claim to `true` for the addresses the IdP has
verified, or canvases and grants recorded under an address alone match nobody.

A signed-in viewer who opens a canvas they may not see gets a `404` either way.
A browser navigation (`Accept: text/html`) gets it as a page that names the
account they are signed in as, says the canvas doesn't exist or hasn't been
shared with that account, and offers the gallery and a **Switch account**
(logout) button. The page carries nothing about the canvas itself, so it is
byte-identical for a canvas that doesn't exist and one that isn't shared, which
keeps a `404` from revealing that a canvas exists. Every other caller (the API,
SSE, curl) keeps the bare `text/plain` `404`.

```bash
scrim hub \
  --push-token "$(openssl rand -hex 32)" \
  --oidc-issuer https://auth.example.com/realms/example \
  --oidc-client-id scrim-hub \
  --oidc-client-secret "$CLIENT_SECRET" \
  --oidc-redirect-url https://scrim.example.com/auth/callback
```

- `--oidc-issuer` (env `SCRIM_OIDC_ISSUER`) — the single switch that enables OIDC.
- `--oidc-client-id` / `--oidc-client-secret` (env `SCRIM_OIDC_CLIENT_ID` /
  `SCRIM_OIDC_CLIENT_SECRET`) — required when OIDC is on.
- `--oidc-redirect-url` (env `SCRIM_OIDC_REDIRECT_URL`) — the hub's full external
  `/auth/callback` URL; must match the IdP registration exactly (the hub can't
  derive it behind a TLS-terminating proxy). Required.
- `--oidc-scopes` (env `SCRIM_OIDC_SCOPES`, default `openid,profile,email`).
- `--oidc-session-secret` (env `SCRIM_OIDC_SESSION_SECRET`) — HMAC key for the
  session cookie; if empty a random one is generated (sessions then reset on
  restart). Set a stable value (**at least 32 bytes**, else the hub refuses to
  start) to persist sessions across restarts/replicas.
- `--oidc-session-ttl` (env `SCRIM_OIDC_SESSION_TTL`, default `168h` = 7 days) — the
  **idle window**, not an absolute lifetime. A session expires once it has gone
  unused for this long; every request that authenticates with it slides the
  deadline out again (and re-issues the cookie to match), so an active user is
  never signed out mid-use.
- `--oidc-session-max-lifetime` (env `SCRIM_OIDC_SESSION_MAX_LIFETIME`, default
  `720h` = 30 days) — the **absolute cap**, measured from login. Renewal never
  pushes a session past it, so a session in continuous use still ends here and
  its holder re-authenticates. A negative value disables the cap.

  Both are Go durations (`time.ParseDuration`), which has **no day unit** —
  write `168h`, not `7d`. An unparseable env value silently falls back to the
  default.

  Renewal is throttled to at most one registry write and one `Set-Cookie` every
  5 minutes (`session.TouchInterval`), the same throttle the `last_seen` bump
  has always used — the revocation check is on the hot path of every
  authenticated request and must not write per request. Sessions are
  **server-side records** and individually revocable; renewal only ever extends
  a record that is still live, so a revoked or lapsed session is never renewed
  back into existence. See [Browser sessions](#browser-sessions-devices)
  below and the [threat model](threat-model.md#revocable-oidc-sessions-at-the-cost-of-a-piece-of-state).
- `--oidc-secure-cookies` (env `SCRIM_OIDC_SECURE_COOKIES`, default `true`) —
  leave on in production; pass `=false` only for a plain-HTTP local test hub.
  Despite the `oidc-` prefix it governs **every** cookie the hub sets: the OIDC
  cookies *and* the `--read-token` capability cookie, so the two can't drift.
  With it on, the OIDC cookies are also named `__Host-scrim_…`, which a browser
  accepts only from this exact host over HTTPS, so another host under the same
  parent domain can't plant one. Turning it on or off signs everybody out.
  It has to be operator configuration rather than something derived from the
  request — a hub is normally behind a TLS-terminating proxy, so `r.TLS` is nil
  on exactly the requests that need `Secure` set.
- `--oidc-post-logout-redirect-url` (env `SCRIM_OIDC_POST_LOGOUT_REDIRECT_URL`) —
  optional, **off by default**; see [Logout](#logout) below.

### The canvas frame: sandboxed, and token-authorized

The canvas shell at `/c/<id>/` frames the canvas in an iframe sandboxed
**without `allow-same-origin`**, so canvas script runs on an opaque origin
and cannot act as the signed-in viewer: its requests to `/api/*` carry no session
cookie, and it cannot read the shell. A deeper canvas path opened directly
(`/c/<id>/page2.html`) is never served on the hub's origin either: a browser's
page navigation to one is redirected into the shell (`/c/<id>/?page=page2.html`),
which frames that page, and any other response from a deep path carries the same
CSP sandbox; see the
[threat model](threat-model.md#canvas-script-never-runs-on-the-hubs-origin).

An opaque origin's requests carry no `SameSite=Lax` cookie, so the session cannot
authorize the frame's own loads. The shell instead mints a **frame token** and
loads the frame from `/c/<id>/__raw/<token>/`. Relative URLs inside the canvas
inherit it. The token is bound to whatever authenticated the shell request, and
the gate re-checks that on **every** framed request:

| Shell loaded with | The frame stops working when |
|---|---|
| A browser session | the session is signed out or revoked from the devices page |
| A share link (`?k=`) | the link grant is deleted |
| A device token | the device is revoked or expires |
| A forwarded agent (OAuth via `scrim mcp`) | the agent connection is revoked from the devices page |
| Any of these | the canvas's current owner and grants no longer admit the viewer |
| Any of these | somebody loses the right to write the canvas, or it is deleted ([why](threat-model.md#canvas-script-never-runs-on-the-hubs-origin)); viewers who still have access get a new token when their page reloads |

The frame path accepts only its token. A session cookie never stands in for one,
and a token minted for one canvas is refused on any other. Tokens are random,
read-only, held in memory, and expire after 12h unused or 7 days in total. A
hub restart forgets them, and the shell recovers on its own by reloading itself
to mint a new one. A share-link viewer's secret no longer appears in the frame
URL, where canvas script could read it; it rides only on the shell's own SSE
connection.

### Canvas storage: who reads and writes

The framed canvas has no credential of its own, so its `scrim.storage` calls
(see [hub.md](hub.md#canvas-storage)) are made by the shell with the viewer's.
They are authorized like any other request from that viewer:

| Caller | `shared`: read | `shared`: write | `viewer` (own data) | Clear all viewers' data |
|---|---|---|---|---|
| Owner, browser session | yes | yes | yes | yes |
| View grantee (user, group or everyone grant), browser session | yes | no (`403`) | yes | no (`403`) |
| Signed in, holding the share link (`?k=`) | yes | no (`403`) | yes | no (`403`) |
| Signed in, no access | `404` | `404` | `404` | `404` |
| Share-link visitor (`?k=`, no sign-in) | yes | no (`401`) | no (`401 login_required`) | no (`401`) |
| Anonymous | `401` | `401` | `401` | `401` |
| Admin push token | yes | yes | no (`403 viewer_unavailable`) | yes |
| Device token / forwarded agent | as its owner | as its owner | no (`403 viewer_unavailable`) | no (`403`) |

Listing a scope (`GET .../data/{scope}`) is authorized exactly like reading
one of its keys. A request carrying both a session cookie and a bearer is the
bearer's: it gets the bearer's row, never the session's `viewer` scope.
`scrim mcp`'s storage tools (see [mcp.md](mcp.md)) take the row of the hub
credential they ride (the admin push token, a device token, or the attestor
for a forwarded agent) and are built to reach `shared` only: they never
request a `viewer` scope or the purge, even with a credential the purge would
accept.

[Named collections and file uploads](hub.md#shared-collections) are independent
of the original `shared` keys. Canvas members can read them; a share link alone
does not grant access. Owners configure contribution policies. Editors can
manage records and uploads, while named Contributors work with their own
records and uploads where enabled. Removing a Contributor grant doesn't
remove contributions they already made.

A canvas's [`localStorage`](hub.md#localstorage) follows the "`viewer`" column:
one copy per signed-in browser session that can view the canvas, and nobody
else.

A `viewer` scope is keyed by the session's IdP subject, as the typed key
`sub:<base64url(subject)>` (encoded, so a subject with a space or non-ASCII
characters works too), not by its email. A subject is stable and never reassigned; an
email can be reused for a new person or, at an IdP that lets users edit it,
claimed by someone else, and neither should inherit another person's private
data. The `sub:` prefix leaves room for principals that are not an IdP subject.
Only a browser session has one. A machine credential is not a person at
a browser, and a share-link visitor or a visitor to an Open hub has no
principal to key it by, so neither gets one. Such a canvas should use `shared`
for data everyone sees and treat `login_required` as "no private storage here".

**The privacy contract.** A viewer's scope is private from every other viewer.
It is not private from the canvas's author, whose script runs in the viewer's
browser and reads it, nor from the hub's operator. What the hub guarantees is
that the data does not outlive the access it was stored under: removing a grant
drops the scope of every viewer the change leaves unable to view the canvas
(kept: the owner, viewers with another grant, and viewers whose writes came
through a share link that still exists), and a transfer or an overwriting copy, which
put a new author's script in front of the same viewers, drops all of the
canvas's data. Group membership is read from the viewer's account record as of
their last sign-in, and a session keeps the groups it was signed in with. So a
viewer the IdP removes from a group keeps a `group` grant's access in each browser
until that session ends (signed out, or expired), and keeps their stored data
until the canvas's grants change after their next sign-in. Dropping data needs a positive answer that the
viewer has lost access: when the canvas's metadata or the account records
cannot be read, a grant removal drops nothing and answers `500`, and retrying
once they are readable finishes the job.

Every write a browser session makes (storage, but also a markdown save, grant changes,
copy and delete, token, session and agent-connection revocation, and starting a
token mint) must prove it comes from the hub's own origin: `Sec-Fetch-Site:
same-origin`, or, from a browser without Fetch Metadata, an `Origin` matching
the hub's external origin (scheme, host and port, taken from the OIDC redirect
URL). It is refused (`403`) when neither is sent. `SameSite=Lax` alone keeps out
a cross-site page but not a same-site one on another origin, and several of
these writes destroy stored data. Bearer credentials (device tokens, the admin
token, a forwarded actor) are not ambient and are not subject to the check.

**Why storage writes skip the canvas write lock.** Writes to a canvas's files
and metadata take its per-canvas lock through `lockForWrite`, which decides the
write again under it. Storage writes do not take that lock: the data is neither
files nor metadata, and the lock would queue every `scrim.storage.set` behind a
whole push or copy of the canvas. Each storage write instead re-checks under the
canvas's own **data** lock, against the canvas's current existence, owner and
grants: ownership for writing `shared`, view access for `viewer`. Deleting the
canvas and removing a grant commit their change first and then purge under
that data lock, so a write racing them either lands before the purge and is
purged, or re-checks after the change and is refused. A new author (a transfer,
an overwriting copy) holds the data lock across the whole change: it decides
under it (a transfer re-reads the owner and purges only if the canvas still has
the owner it expects and is really changing hands, so a transfer that loses a
race wipes nothing), purges before the change is final, and a purge that fails
leaves everything as it was (a transfer aborts; a copy swaps the old target
back). The operator migration is the one change of owner that purges nothing:
it moves only admin-owned canvases, to the operator who held the admin token and
so was already their author. Purging after the change was final
would leave, on a failure, the old viewers' data on disk under the new author,
and the failure was only remembered in memory, so a restart forgot it.

### Browser sessions (devices)

Every login is recorded server-side, in a whole-file JSON registry
(`sessions.json`) under the hub's meta dir — the `internal/session` package,
held in memory, since the gate consults them on every authenticated request
(the same storage pattern as `internal/agentconn`, `internal/account`, and the
[device store](#devices-device-tokens)).
Each record holds the session id its cookie carries, the principal, the
**User-Agent string**, and the created/last-seen/expiry timestamps. **No IP
address is recorded**, and none is displayed. `last_seen` is persisted at most
once every five minutes, so it lags slightly rather than costing a disk write
per request.

That registry is what makes a session revocable before it expires. The
"Devices & access" page at `/tokens` lists a principal's live sign-ins above
its tokens, labels the one making the request **This browser**, and offers a
sign-out per entry (`GET /api/sessions`, `DELETE /api/sessions/{id}` — see
[`api/openapi.yaml`](../api/openapi.yaml)). Ending a session takes effect on
that browser's very next request. The device label is derived from the
User-Agent with deliberately crude client-side parsing; an unrecognised agent
is shown raw rather than labeled with a guess.

Three properties are load-bearing:

- **Session-only plane.** `/api/sessions*` accepts a browser session and
  nothing else: a device token or a forwarded agent is `403`, on `GET` as on
  `DELETE`, and the admin push token, which has no
  sign-ins of its own, gets an empty list and `404`. Another principal's
  session id is `404`, never `403`, exactly like `DELETE /api/tokens/{id}`.
- **Fail closed, but only on a real failure.** A registry that exists and
  cannot be read or parsed rejects every session-authenticated request until an
  operator fixes it. A *missing* file is an empty registry — a hub's first
  boot — and permits logins normally. The admin push token never consults the
  registry, so it stays the recovery path either way.
- **No record, no session.** A cookie that names no live record is rejected
  outright, since nothing could revoke it.

### Tool connections

When the operator lists [tool servers](hub.md#tool-connections), a person can
connect one with a login of their own there. That login belongs to **one browser
session**, not to the account: another browser of the same person starts without it,
and it ends with the session.

- **Browser-session-only plane**, reads included. `/api/tool-connections*` and
  `/tool-connections/*` refuse the admin push token, device tokens, forwarded agents
  and share links. Changes must come from the hub's own pages.
- **A key of its own.** Signing in sets a second cookie, `__Host-scrim_tools`
  (`HttpOnly`, `SameSite=Lax`, no domain, and `Secure` unless
  `--oidc-secure-cookies=false`, where it is just `scrim_tools`), with a random value
  the hub doesn't keep. It is made once per sign-in, renewed unchanged when the
  session is, and bound to that session: another session's is refused.
- **Ending access ends it at once**: disconnecting, signing out, signing in again in
  the same browser, ending that browser from another one, the session running out, or
  disabling the account. Each removes the encrypted login and stops calls under way.
- **scrim's own sign-in is never used** at a tool server, and the hub never sends one
  server the login it holds for another. A server can still pass on its own: see the
  [threat model](threat-model.md#tool-connections-hold-other-systems-logins).

### Pages that read tools

A canvas can [read from those servers](hub.md#pages-that-read-tools) as the person
looking at it. The hub decides each call when it is made, and again before its
answer goes out. All of this has to hold:

- The request is from a live browser session of a signed-in person, and from the
  hub's own page. The admin push token, device tokens, forwarded agents and share
  links are refused, for calls and for approvals.
- That person can view the canvas themselves. Having opened its share link doesn't
  count.
- The canvas's `scrim.json` and the operator's list both name the tool, and its server
  marks it read-only.
- Everyone who can edit the canvas, and everyone who wrote what is in it, is that person or
  a [trusted author](hub.md#trusted-authors). A device or an agent counts as its person. The
  admin push token is no person, so what it wrote fails.
- That person allowed this canvas to read, and since then its files, owner and tools
  are the same but for their own edits.
- The page that asks is one the hub served to this session, with
  [the block](hub.md#the-block), from the files as they are now.

An approval is by account, so it holds in all of a person's browsers; the login it
uses is still each browser's own. It ends when they stop it, when the canvas is
deleted, when their account is disabled, and when they lose access to it. If the IdP
takes them out of a group, that is at their next sign-in, when the hub learns of it.
Getting access back doesn't restore an approval.
Approving gives nobody else anything: every viewer is asked, the owner too.

### Agent connections

An **agent connection** is an MCP client a person authorized by OAuth. When it
calls a shared `scrim mcp --http`, scrim mcp verifies its token and calls the hub
with the [attestor](#the-attestor-credential), naming the person and the OAuth
client in [`X-Scrim-Actor-*` headers](#forwarded-actors).

The client is the token's `azp`, falling back to `client_id`, sent as
`X-Scrim-Actor-Client-Id`. The hub keeps one record per **(IdP subject, client
id)** pair in `agent-connections.json` under its meta dir (the
`internal/agentconn` package, shaped like `internal/session`: in memory, with a
throttled `last_seen` write), and the gate consults it on every forwarded
request.

A client is listed as soon as it connects, before its first tool call, so it can
be revoked before it does anything: the first time scrim mcp validates a token
for a connection it hasn't seen, it makes one cheap read-only hub call in the
background so the gate records it. See
[mcp.md § OAuth 2.0 resource mode](mcp.md#oauth-20-resource-mode---http-only) for the dedupe and
fail-open rules.

`GET /api/agent-connections`, `DELETE /api/agent-connections/{id}` and
`POST /api/agent-connections/{id}/restore` list, revoke and restore them from
the same session-only plane `/api/sessions*` uses; the devices page lists them
between the browser sign-ins and the devices, with a Restore button on each
revoked one.

What revoking does, exactly:

- **It blocks that client at scrim, on its very next request** (`403`). That
  half is immediate and unconditional.
- **It stays until the owner restores it.** A refreshed token, or a new one from
  authorizing scrim again under the same client, is still the same
  (subject, client) pair and is still refused. Only the owner's own Restore on
  the devices page (`POST /api/agent-connections/{id}/restore`) clears it.
- **It blocks one client registration, not the person.** The record is keyed on
  the exact client id. An app that registers again, for example a connector
  removed and re-added under dynamic client registration, gets a new client id;
  that is a new connection, admitted and listed on the page, where the owner can
  revoke it too. Any other spelling of the id is a different client as well.
  Cutting a person off completely is done by [disabling their
  account](#account-records).
- **It does not touch the identity provider.** The client keeps the grant and
  the refresh token it already holds; scrim refuses what it presents, and the
  page says so. To end the grant itself, remove scrim's authorization at the IdP
  as well.
- **It binds the honest scrim mcp, not a holder of the attestor.** The client
  id reaches the hub as an actor header that scrim mcp copies from a token it
  verified, and the hub trusts it because of the attestor it rides on. So
  revoking a connection is no barrier against a stolen attestor. Two things are:
  [disabling the account](#account-records), which is refused whatever the
  headers claim, and rotating the attestor.

The session registry's properties hold here too, for the same reasons:

- **Session-only plane**, for listing as well as revoking. A device token and a
  forwarded agent (the one being listed included) get `403`, on `GET` as on
  `DELETE`; the admin push token, which has no agent connections of its own,
  gets an empty list and `404`. Another principal's connection id is `404`,
  never `403`.
- **Fail closed, but only on a real failure.** An unreadable or corrupt registry
  refuses every forwarded-actor request (`503`) until an operator fixes it; a
  *missing* file is an empty registry. The admin push token never consults the store and is unaffected by every revocation in
  it, which is what keeps `scrim push` and CI working while the rest fails
  closed.
- **A revocation is never silently unenforceable.** A caller with no client id
  (an OAuth token that names none, which only an Open hub accepts) keys on the
  principal's empty-client row, so revoking that row cuts off every client-less
  agent of the principal until it is restored.
- **Restoring is the owner's alone**, on the same session-only, same-origin
  plane: another principal's id, an unknown id, or a connection that is not
  revoked is `404`. A restore that cannot be saved admits nothing.

### Account records

Every person who signs in has an **account record**: the hub's authoritative
answer to "who is this, and are they allowed in at all". It is the
`internal/account` package, a whole-file JSON registry (`accounts.json`, `0600`)
under the hub's meta dir, held in memory and written through on every change,
the same way the session and agent-connection registries are.

A record holds `sub`, `email`, `email_verified`, `name`, `groups`, the
addresses bound to the account (`bound_emails`), a `disabled` flag, and the
created / updated / last-login timestamps. It is **created at a person's first
OIDC login and refreshed at every later one** from the verified ID token: the
email, `email_verified`, name, and groups are replaced from the token each time,
not merged, so a group someone was removed from at the IdP does not linger. The
`disabled` flag and the creation time survive every refresh.

**Accounts start at a person's first sign-in.** Until a person signs in they
have no record, and on an Accounts hub a credential with no account behind it
acts as nobody: a browser session is anonymous, and a device or agent is refused
with a `403` that says to sign in (see [Who a credential acts
as](#who-a-credential-acts-as)). One browser sign-in creates the record and
restores them. `PATCH /api/accounts/{sub}` is `404` until then.

**The owner key is `sub`.** A record is keyed on the IdP's `sub` claim, the one
identifier OIDC guarantees is stable and unique per issuer. The email is a
display and lookup attribute: it can change, be reassigned, or be asserted
unverified. On an Accounts hub every ownership, user-grant, device, and disable
decision goes by the account a credential acts as, never by the email it
asserts. An Open hub has no accounts and matches owners and user grants on the
email.

**What an unverified email may do.** `email_verified` never gates signing in:
any subject the IdP authenticates gets an account, whatever the claim says. It
gates only **email binding**, the one place an address is allowed to stand for
a person:

- The first account to sign in with an address **and** `email_verified=true`
  binds it to its `sub`. From then on the address stands for that account: a
  canvas recorded under the address, or a user grant to it, belongs to that
  account and to no other.
- Binding is **first-come and sticky**. A later account asserting the same
  verified address cannot take it over, and an account keeps its bindings when
  it changes its email.
- An **unverified** address is recorded on the account for display and binds
  nothing. Its claimant matches no canvas and no grant through it, by session,
  device, or agent. A disabled account binds nothing either, because its logins
  are refused before the record is touched.
- A user grant to an address bound to nobody yet is **pending**: it matches
  nobody, and `GET /api/canvases/{id}/grants` marks it `"pending": true`. The
  first verified sign-in with the address binds it, and the grant then matches
  that account. A grant to an address already bound records the account's `sub`
  when it is written.
- Matching ignores case and surrounding whitespace.

The claim is read strictly: a JSON `true`, or the string `"true"` that some IdPs
send, is verified. A missing claim, `false`, or anything else is unverified.

#### Who a credential acts as

The [credential table](#credentials) says who each one acts as. On an Accounts
hub that is always one account or none, and these are the details:

- **A device** acts as the account that minted it (`owner_subject`). One with no
  `sub` on record (minted by the admin token, or before devices recorded one)
  acts as the account the [identity migration](hub.md#identity-migration) pinned
  it to, else as the account its address is bound to. While its address is bound
  to nobody, or if its owner is `admin`, it acts as no account and is refused.
- **An agent** acts as the account of the actor's `sub`. It is refused if that
  person has never signed in to the hub, or if its token names no OAuth client
  or came from another issuer.
- **A session** whose `sub` has no record is anonymous until the person signs in
  again.

A canvas owner or user grant that records an account's `sub` matches that
account alone. One that records only an address matches the account the address
is bound to; an address bound to nobody matches nobody. The label `admin` never
matches an account, in any spelling, even one that a hand-edited
`accounts.json` lists as bound.

The refusals are `403`s, each with a message that says why. A device's says to
run `scrim login`, and `GET /api/whoami` and `POST /api/logout` still work, so
the device can describe and revoke itself. An agent's says to sign in to the
hub once in a browser.

What a person keeps when their email changes: everything. Their canvases, the
grants made to them, their devices, and their agents follow the account, and
so do canvases and grants recorded under an old address the account bound.

**Disabling an account.** Disabling a person in the IdP does not revoke what
the hub already issued: their sessions, devices, and agent connections would
keep working. The hub therefore has its own off switch, for the operator only:

```bash
# List every account (sub, email, email_verified, groups, bound_emails, disabled, ...).
curl -H "Authorization: Bearer $SCRIM_PUSH_TOKEN" https://scrim.example.com/api/accounts

# Disable one; {"disabled": false} re-enables it.
curl -X PATCH -H "Authorization: Bearer $SCRIM_PUSH_TOKEN" \
  -H 'Content-Type: application/json' -d '{"disabled": true}' \
  https://scrim.example.com/api/accounts/<sub>
```

Both endpoints accept the **bare admin push token** and nothing else: a session,
a device token, or a forwarded agent gets `403`, so nobody can list everyone who
has signed in or re-enable themselves. An unknown `sub` is `404`, because an
account is created by a login, never by this endpoint.

A disabled account is refused at the hub gate on its very next request, with a
`403`, through every credential that acts as it: its
browser sessions, its devices, its agent connections, and the **canvas frame**
the shell embeds (the frame token re-checks the shell's credential on every
request, so a frame opened before the disable stops loading, as `404`). A
**new login** is refused in the callback before any session exists, and without
refreshing the record, so a refused login cannot rewrite the identity an admin
disabled. The email a credential asserts plays no part: disabling an
unverified claimant of an address leaves the holder of that address untouched.

Disabling deletes nothing, so re-enabling restores every one of those on the
next request. The bare admin push token is never affected.

**Fail closed.** An `accounts.json` that exists but cannot be read or parsed,
or that binds one address to two accounts, is never reset to empty: empty would
mean "nobody is disabled". The hub logs it once and still starts, then refuses
every account-bearing request (`503` for sessions, devices, and agent
connections; logins fail) and never writes over the file. A *missing* file is
an empty registry, which is a hub's first boot. The bare admin push token never
consults the registry, so it stays the recovery path. Repair the file in place
or restore it from a backup, then restart the hub.

Do **not** "start over" by moving the file aside. A missing file is an empty
registry. Every browser session turns anonymous and every device and agent is
refused until its person signs in again, and each sign-in creates a fresh,
**enabled** record, so a disabled person who signs in is let back in, with
their own canvases and devices. What records an account's `sub` (canvases,
grants, and devices pinned by the [identity migration](hub.md#identity-migration)
or created since) stays that account's. What records only an address goes to
whoever next signs in with that address verified, which need not be the person
who held it. If a clean start is unavoidable anyway, run the identity migration
first so everything is pinned, and revoke a disabled person's sessions and
devices before they can sign in again.

`internal/principal` is separate. It is the display-only autocomplete feeder
behind `GET /api/principals`, which tolerates a corrupt file by design and also
lists grant targets that are not accounts. The two have opposite failure rules,
so they are not merged.

### Logout

Logging out performs **RP-initiated logout** ([OIDC RP-Initiated Logout 1.0][rpl]):
`POST /auth/logout` clears scrim's own cookies, **drops the session's registry
record** (so a copy of that cookie taken elsewhere stops working too), and then
redirects the browser to the IdP's `end_session_endpoint` so the **IdP session
ends too**.

That second half is the whole point. Clearing only scrim's cookie is not a
logout while the IdP's SSO cookie survives — the next request bounces through
`/auth/login`, the IdP recognises the still-valid SSO session, and the user is
silently signed back in. To anyone pressing the button, the app just refreshed
itself.

The endpoint is **discovered**, never constructed: scrim reads
`end_session_endpoint` from the issuer's `/.well-known/openid-configuration`,
so this works against whichever IdP the deployment points at, with no
provider-specific URL shape in the code. An issuer that advertises none gets a
local-only logout (scrim's cookies are cleared; the IdP session is untouched),
which is the honest best it can do.

To let the IdP end the exact session without prompting, scrim retains the login's
raw ID token in a separate signed, HttpOnly cookie and presents it as
`id_token_hint`. It is deliberately **not** folded into the session cookie: an ID
token carrying many group claims can exceed the ~4KB a browser will store, and
browsers drop an oversized cookie *silently*. Kept apart, a token too large to
retain costs a smoother logout and nothing else — the login still works, and
logout still reaches the IdP identifying itself by `client_id` instead.

**`post_logout_redirect_uri` is omitted by default**, and that default is the
recommended one. IdPs validate the parameter against a per-client registration
list and answer an unregistered value with an error page — a worse outcome than
the provider's own "you have been logged out" page, which is what omitting it
produces. Set `--oidc-post-logout-redirect-url` only *after* registering that
exact URL with the IdP as a post-logout redirect for this client (some IdPs keep
that list apart from the login redirect URIs). The URL is validated at startup,
so a value that could never work fails the hub at boot rather than at someone's
first logout.

Logout is `POST`-only — a `GET` logout is CSRF-able via an `<img>` or a link, so
the route answers `GET` with `405`. A `POST` the browser marks as coming from
another site or another host of the same parent domain gets a `403` and changes
nothing. A session-less `POST` (what any other forged request produces, since
`SameSite=Lax` withholds the cookie) clears only the scrim cookies it carried, and
does **not** redirect to the IdP, so scrim can't be used as an open "end this person's IdP session"
redirector.

[rpl]: https://openid.net/specs/openid-connect-rpinitiated-1_0.html

## Ownership, sharing & tokens

Every canvas has an **owner** (on an Accounts hub the account that created it,
recorded by `sub` with an address as its display label; on an Open hub an
email; `admin` for the admin push token and legacy canvases) and a **grant
list** — private by default, visible
only to the owner, the admin push token, and explicit grantees until shared.
`admin` is a pseudo-principal, not a person: nobody can sign in as it, so on an
OIDC hub an admin-owned canvas that isn't shared is visible to **no signed-in
person at all**. The create, push, and copy responses report `owner` and a
`visibility` summary for exactly this reason, and `scrim push` and the MCP tools
turn that case into a warning (see [hub.md](hub.md#push)).

**Which token should an agent use?** A device token: `scrim login --hub URL`
on the machine, or one the person the work is for mints on the "Devices &
access" page (`/tokens`). The agent is then a device of that person: whatever
it creates is theirs and owner-only until shared, so they can see it, and it
can share it exactly as they could. On an Accounts hub the admin push token
cannot create at all (see below); on an Open hub, which has no people, it is
the root write credential.

- **Devices** — listed, minted and revoked on the Devices & access page
  (`/tokens`), below the person's browser sign-ins and agent connections. See
  [Devices](#devices-device-tokens).
- **Sharing** — `GET`/`POST /api/canvases/{id}/grants`,
  `DELETE .../grants/{grantRef}` (`?kind=` limits it to one grant kind). Grant kinds: `user` (one email; on an
  Accounts hub it matches the account the address is bound to, and lists as
  `pending` while it is bound to nobody), `group`,
  `everyone` (any authenticated viewer), `link` (an unguessable secret, shown
  once at creation, redeemed as `?k=<secret>`). The browser's share dialog drives
  these natively for a session that owns the canvas. A browser's
  request must come from the hub's own pages (`Sec-Fetch-Site` or `Origin`). The
  `share_canvas`/`list_grants`/`unshare_canvas` MCP tools and the
  [`scrim share`/`grants`/`unshare`](hub.md#sharing-from-the-terminal) verbs do
  the same over the machine API. See [The share dialog](#the-share-dialog)
  for what it tells the person sharing. Grantee autocomplete comes from
  `GET /api/principals?q=` — people the hub has *seen* (logins, verified
  forwarded actors), display-only, never an
  authorization source. It leaves out addresses somebody only typed in, and tells nobody
  which groups another person is in. For anyone the hub has not seen yet, type the full email
  address.
- **Duplicate & delete from the canvas shell** — `POST /api/canvases/{id}/copy`
  and `DELETE /api/canvases/{id}`. Both accept a browser session that may
  *own* the canvas named in the path (from the hub's own pages, like
  sharing), and the shell renders each menu item only for a
  viewer that same decision admits — so even an Editor is offered neither
  and would be `403` if they forged the call anyway. Delete always confirms in
  the browser first, naming the canvas.
- **Restore a deleted canvas or remove it for good** —
  `POST /api/deleted-canvases/{item}/restore` and `DELETE /api/deleted-canvases/{item}`,
  from the hub's own pages. Both answer `404` for an item that isn't the caller's own,
  as for one that never was. A device or an agent acting for the owner may restore, but
  removing for good takes the browser session or the admin push token. See
  [Recently deleted](hub.md#recently-deleted).
- **Edit from the canvas shell** — `PUT /api/canvases/{id}/files/{path}`, for a
  markdown file only. It accepts a browser session that may *edit* the canvas.
  The file must exist and the request must carry the version that was read
  (`If-Match`), for the owner too. See
  [Editing markdown in the browser](hub.md#editing-markdown-in-the-browser).

Private-by-default *visibility* (owner/admin/grant matching) is enforced on
reads only when `--oidc-issuer` is set — without OIDC the hub's CIDR/read-token
gate is unchanged and every canvas stays visible to anyone who passes it.
Ownership always governs *writes*: a device (or a forwarded actor) may only
create or mutate a canvas its owner can write; the admin push token may write
any canvas, and on an Accounts hub creates none. That decision is made twice: once by the request gate,
and again by the handler while it holds the canvas's lock, so a canvas that
changes hands mid-request is refused rather than written (see
[threat-model.md](threat-model.md#writes-are-re-authorized-under-the-canvas-lock)).
What a role may do to a canvas is one table, `rules` in
`internal/identity/identity.go`: the role each action needs, and which kinds of
grant can give it. `Claims.Can` is the only function that reads it, and
`matrix_test.go` beside it writes out the answer for every kind of caller.

### The share dialog

The gallery and the canvas shell carry the same dialog, on an Accounts hub only
(an Open hub has no accounts to share with, and every canvas is readable by
whoever passes its network gate). It is offered to the canvas's owner, and to
the admin push token.

Its first line says who can see the canvas right now, and is rewritten from the
hub's own grant list each time access is added or revoked:

| The canvas | The line reads |
|---|---|
| Has no grants, and you own it | Only you can see this until you share it. |
| Has grants | Shared with 2 people, 1 group and anyone with the link. |
| Is shared with everyone | Shared with everyone who can sign in to this hub. |
| Has no grants, and an admin is looking at it | Not shared. Only its owner, `<address>`, and the hub admin can see this. |
| Is one whose grants couldn't be read | Couldn't check who can see this, so it may be shared. |

"Only you" is about people: whoever holds the admin push token can read every
canvas on the hub.

Choose **Viewer**, **Commenter**, **Contributor** or **Editor** per canvas. Viewer can read;
Commenter can also post and reply, delete their own messages and resolve or
reopen their own threads. A link alone never admits anyone to [feedback](hub.md#canvas-feedback).
Contributor can also [add data](hub.md#shared-collections) where the owner has
allowed it, but cannot edit the canvas itself. It is offered for user and group
grants only. Editor also moderates feedback, sends threads to agents, edits [canvas labels](hub.md#canvas-labels),
writes files, pushes, takes snapshots, and opens and restores [old versions](hub.md#version-history).
Use a device or agent to publish files from disk; a browser can edit Markdown and restore saved versions.
**Trust editors as authors**: they can replace the entire page and
its script, including code that reads the current viewer's canvas storage.
Shared storage still requires owner or admin rights to write. Only the owner or admin manages
grants, duplicates or deletes; transfer stays admin-only.

A canvas takes at most 200 grants, 32 of them links; adding another is a `409`.
One that already has more keeps them. To share with more people, use a group.

Old grants and new grants without a role are Viewer. Links are always Viewer.
If several grants match, the strongest applies; removing one immediately
leaves only the others. Send `role` (`viewer`, `commenter`, `contributor`, `editor`) on
POST to change the matching kind and target, or omit it to keep their role.
On an Accounts hub, changing or removing a user grant matches all spellings
of that address after trimming and lowercasing, including older duplicates.
Group names and Open-hub user labels still match exactly.
These are not IdP tiers. A device uses the account's last signed-in groups:
IdP group removal takes effect for devices at the next sign-in. Revoke a
canvas grant, device or account for immediate cutoff.
| Kind | Reaches |
|---|---|
| A person (`user`) | Whoever signs in to this hub with that email. If they haven't yet, access starts once they do and the email is verified; until then the entry says so. |
| A group (`group`) | Everyone the sign-in provider puts in the group of exactly that name. |
| Everyone signed in (`everyone`) | Everyone who can sign in to this hub. It lets in nobody who isn't signed in. |
| Anyone with a link (`link`) | Anyone who has the link, without signing in. Treat it like a password: it works until it is revoked, or until the canvas is transferred to a new owner, which drops it. It is shown once. |

A person's own agents and devices don't need a grant: they act as that person,
so they already have the canvases that person owns. If one can't open them, look
at its entry on the "Devices & access" page (`/tokens`).

### The admin push token is recovery-only on an Accounts hub

On an Accounts (OIDC) hub a canvas belongs to the person who creates it, and a
device to the person it acts as, so the bare admin push token creates neither.
(With `X-Scrim-Actor-*` headers it is refused altogether, on every hub: see
[Forwarded actors](#forwarded-actors).) Bare, it **reads, fixes, transfers and
migrates**:

| With the admin push token, on an Accounts hub | |
|---|---|
| Read anything (canvases, files, snapshots, grants, accounts) | allowed |
| Fix an existing canvas: push to it, write or edit its files, copy over it (`overwrite`), snapshot and revert it, change its grants, delete it | allowed |
| Transfer a canvas, run the operator migration, disable an account, revoke a device | allowed |
| Create a canvas: `POST /api/canvases` with a new id, a push of a new id, a copy to a new id | `403` |
| Mint a device: `POST /api/tokens` | `403` |
| Read, resolve, reopen or delete feedback | allowed |
| Start a thread or reply to one | `403` |

A refused create or mint is a `403` whose body says to run `scrim login --hub
<this hub's URL>` (or to use a device token from the Devices & access page), so
an old client that still publishes with the admin token is told what to do
rather than failing silently. The gate refuses it before a push body is read,
and the handler decides again under the canvas lock, so a canvas deleted between
the two is not re-created. An Open hub is unchanged: there, the admin token is
the root write credential and keeps create and mint.

Every other credential that acts as no account is refused outright, reads
included (see [Who a credential acts as](#who-a-credential-acts-as)): a
**device whose owner is `admin`** in any spelling (`Admin`, ` admin `; what
`POST /api/tokens` minted with no owner before accounts existed), a **device the
admin token minted for an address no account is bound to** (nobody has proved
they hold that address), and a forwarded actor that is not a named OAuth client
of someone who has signed in. Each `403` says what to do.
An unbound device works again once a person signs in with its address
verified, as that person. The operator migration lists both kinds of device so
the operator can revoke them.

An account that holds no verified address still owns what it creates: the
canvas records its `sub`, labelled with the address it asserted. If that
address is bound to another account, there is no label to record, and the
create is refused (`403`).

### Transfer and the operator migration

A re-push keeps a canvas's existing owner, and re-creating an existing canvas
(`POST /api/canvases`) or copying over one (`.../copy` with `overwrite`) is a
write to it, refused unless you may write it, that never changes its owner.
Copying over a canvas with a **different** owner (the admin token's power)
replaces its content but not its sharing: the target keeps its own grants,
share links included, and none of the source's come across, since a grant is
the sharing decision of the canvas's own owner. A copy between two canvases of
one owner normally carries the source's grants. A target with any Editor
grant keeps its own grants even then, so copying cannot turn off [guarded
writes](hub.md#concurrent-editing).

A canvas whose metadata cannot be read or parsed has no owner anyone can act
as: on a hub every read, write, share and delete of it by anything but the bare
admin push token is refused, and a grant, owner or overwrite-copy write over it
fails (`500`) and leaves the file as it is. It is never read as ownerless (which
would make it admin-owned); a canvas with *no* metadata file is, and is the
admin's. On an Accounts hub the canvas also drops out of everyone else's
gallery, list and status count, and a frame already open on it stops loading.
The bare admin token still sees it, with its owner shown as unknown in the
gallery and `owner` and `visibility` omitted from the API list, and can read and
write its files. For file and snapshot recovery, use `If-Match` with the ETag
from the files you reviewed: unreadable grants cannot prove a canvas is solo,
so an unguarded recovery gets `500`. The sharing list is a `500` for the admin token too.
Every change to its owner, sharing or existence, `DELETE` included, needs
`<dir>/meta/<id>.json` repaired or removed by hand first. The hub reads the file
on every request, so no restart is needed; removing it makes the canvas the
admin's.

Ownership moves in exactly two ways (the first two below), both the bare admin push token's alone (a
device, a session, the attestor and a forwarded actor are refused, the canvas's
own owner included), and both only on an Accounts hub (`409` on an Open one):

- **Transfer**, `POST /api/canvases/{id}/transfer` with `{"to": email}` and an
  optional `"from"` (a compare-and-set: `409` when the canvas no longer has that
  owner). `to` must be an address **bound** to an **enabled** account (its holder
  signed in once with the IdP reporting it verified), any of the account's
  bound addresses; otherwise `409` says which. The canvas is recorded as owned
  by that account's `sub`, labelled with the bound address. A transfer is a change of author, so it drops
  the canvas's stored data (`shared` and every viewer scope) under the canvas's
  data lock **before** it changes the owner, and a purge that fails aborts it
  with owner and data untouched (`500`). Transferring to the account that
  already owns the canvas drops nothing and changes no grant: it is a `200`
  no-op, or, for a canvas recorded only under an address bound to that account,
  it records the account's `sub` and answers `"subject_recorded": true`. The target account is checked again once the
  transfer holds the canvas's locks, so an account disabled in between gets
  nothing. A canvas with no owner on record is stamped `admin` before the purge,
  so a failed stamp also aborts with the data intact. One failure is not
  undone: if recording the new owner fails *after* the purge, the stored data is
  gone but the canvas keeps its old owner (`500`) -- data is lost, nothing
  leaks. The transfer drops the canvas's **share links** in the same write that
  changes the owner: a link is a read credential the previous owner holds. User,
  group and `everyone` grants are kept, and the response lists the surviving
  grants. The previous owner is recorded on the canvas (`previous_owner`); a
  re-push or re-create keeps it, and a copy does not carry it to the new canvas.
- **Operator migration**, `POST /api/operator-migration` (`?dry_run=true`
  lists without moving). It moves every admin-owned canvas -- owner `admin`, or
  no owner on record -- to the operator account named by `--operator-email`
  (`SCRIM_OPERATOR_EMAIL`, chart value `hub.operatorEmail`). It refuses (`409`,
  changing nothing) when no operator is configured or the operator's address is
  not bound to an enabled account, so canvases never go to a typo. Each moved
  canvas records `admin` as its previous owner. Its **share links are dropped**
  in the same write that changes the owner, as a transfer drops them: a link is
  a bearer read credential handed out by whoever held the admin token (or an
  admin-owned device), and it must not keep reading what is now a person's
  canvas. User, group and `everyone` grants are kept. Each canvas in the
  response says how many links it dropped (`links_dropped`; on a dry run, how
  many it would). It is idempotent: a re-run finds nothing admin-owned and
  moves nothing. The response (dry run included) lists the live devices owned
  by `admin` under `admin_devices`, and the live devices the admin token minted
  for an address no account is bound to under `unbound_devices`, id and name
  only; the migration revokes neither, so the operator revokes each
  (`DELETE /api/tokens/{id}`) once nothing depends on it. It **does not drop
  stored data**: the operator held the admin token, so was already the author of
  every canvas it moves, and their viewers' data stays with it.
- **Identity migration**, `POST /api/identity-migration`
  (`?mode=dry_run|apply|revert`). It moves nothing: it records, next to each
  owner, previous owner and user-grant target address on disk, the `sub` of the
  account that address is bound to (`owner_subject`, `previous_owner_subject`,
  `target_subject`), and pins each live device with no `sub` to its owner's
  account (`pinned_subject`). An address another account has also signed in
  with, or whose account is disabled, is reported as ambiguous and left
  unpinned. A transfer and the operator migration record the target account's
  `sub` themselves, as do a create, push or copy by a credential that acts as
  an account, and a user grant to a bound address. **Access is decided by
  these fields**: a recorded `sub` matches that account alone, whatever
  the address beside it, so run the migration before an address can change
  hands. It covers the canvases in [Recently deleted](hub.md#recently-deleted) as well,
  which their owners can restore. An apply also writes `identity-migration.pins.json` under the meta dir,
  the pins it made. If an older scrim later drops a pin and the address has
  since been bound to another account, a re-run reports the record as
  ambiguous (`pinned_to_another_account_before`) and leaves it for a transfer,
  rather than handing it to the new account. An apply also adopts into that
  file every account already recorded that it would have pinned, so a failed
  save, or an account a create, grant or transfer recorded, is covered from the
  next apply on. A revert forgets the pins it removes. The runbook is in [hub.md](hub.md#identity-migration).

On every hub startup, any canvas whose metadata predates ownership is stamped
`owner: admin`. Nobody can claim one: a grant never makes anyone an owner. The
runbook for an existing hub is in [hub.md](hub.md#operator-migration).

### Devices (device tokens)

A device is a CLI, an agent, or an MCP client a person handed a token to. It acts
as them. (Older docs, and some API and tool text, call a device token a
*user token*. They are the same thing.)

- **Getting one.** [`scrim login`](#scrim-login), or the Devices & access page
  (`/tokens`), which [asks for a fresh sign-in](#minting-needs-a-fresh-sign-in)
  first. A device can't mint another. On an Open hub, which has no sign-in, the
  admin push token mints one for a named owner through `POST /api/tokens`
  (`owner_email` is trimmed; omit it for a device owned by `admin`, since a blank
  one is a `400`, and any spelling of `admin` is recorded as `admin`).
- **A plain name.** At most 100 bytes, without control or text-direction
  characters, because it is shown on the sign-in page and printed in terminals.
- **One opaque token.** It is stored only as its SHA-256 hash and shown once,
  at mint. New tokens start `scrim_dev_`, so GitHub and other secret scanners
  can match a leaked one. There is no access/refresh pair: rotating refresh
  secrets would break a static token in a plugin config or a Kubernetes
  Secret, and parallel `scrim mcp` processes would race each other on rotation.
- **Owner.** Each device records its owner's email and, when a signed-in
  person minted it, their account `sub` (`owner_subject`). On an Accounts hub
  that account decides access, the Devices & access page, and the
  [disable switch](#account-records). A device the admin push token minted has no
  `sub` until the [identity migration](hub.md#identity-migration) pins one
  (`pinned_subject`, with `pinned_at`, which an older binary drops whole); see
  [Who a credential acts as](#who-a-credential-acts-as). On an Open hub a device
  is matched by its email.
- **Expiry.** A device stops working **90 days after its last use** (or its
  creation, if never used), and in any case **a year after it was minted**,
  however busy it is. Neither is stored: both are derived from the created
  and last-used timestamps, and the Devices page shows the result. Last-used
  is persisted at most once every five minutes, so a busy device does not
  write the file on every request.
- **Revocation** takes effect on the device's very next request, including
  the canvas frame it loaded.

The store (`internal/device`) is `tokens.json` under the meta dir.

**Upgrading from a release before the device model.** Existing tokens are devices
unchanged: ids, hashes, owners and timestamps are read as they are, so a deployed
token keeps working with no re-mint. The dropped fields `auto_share` and
`allowed_grant_targets` are ignored when the file is loaded and gone at the next
write, so a token with an allowance can now share anything its owner can, and one
that auto-shared now creates owner-only canvases. `POST /api/tokens` answers
`400` to a request that still sends either. The expiries apply from the recorded
timestamps with no grace period: before upgrading, re-mint any token you still
need whose "Last used" is more than 90 days ago.

Like the session and account registries it holds its records in memory and
writes through with an atomic temp-file rename, so authenticating a device
never reads the disk. It **fails closed**: a `tokens.json` that exists but
cannot be read or parsed, or that repeats a device id or token hash, puts the
store in an error state, every device bearer gets `503`, and nothing (not even
an admin mint) overwrites the file. While broken, the store re-reads the file
on each request, so repairing or restoring it from a backup recovers the hub
with no restart. A *missing* file is an empty store. The admin push token
never consults it and stays the recovery path.

### Minting needs a fresh sign-in

A canvas is HTML an agent wrote. The hub never runs it on its own origin: the
shell frames it sandboxed on an opaque origin (see
[the canvas frame](#the-canvas-frame-sandboxed-and-token-authorized)), and a
deeper canvas path is framed or CSP-sandboxed too. The step-up below predates
that deep-path sandbox and stays as a second line: if canvas script ever did run
on the hub's origin with the viewer's session, minting a token on the session
alone would hand it a long-lived credential acting as the viewer — one that
survives sign-out, since tokens are deliberately independent of sessions. A
prompt-injected agent writing a canvas is the realistic way that happens.

So the browser cannot mint on its session. `POST /api/tokens` refuses a session
with `403`, and an Accounts hub refuses the admin push token there too. A person
mints from the Devices & access page instead, and the page's form runs an **OIDC
step-up**:

1. The form posts to `POST /tokens/mint` as an ordinary top-level form
   submission. The hub stores the request server-side, keyed to a fresh
   `state` and to the browser session that sent it, and redirects to the IdP
   with `prompt=login` and `max_age=0`, the two standard ways to demand a fresh
   authentication.
2. The person signs in again at the IdP.
3. The IdP returns to the same `/auth/callback` the login flow uses, so
   operators register nothing new. That callback recognises the step-up by its
   `state`, consumes it (one use, success or failure), and verifies the code
   exchange, ID token, and nonce exactly as a login does. It then also checks
   that:
   - the request is a top-level document navigation (`Sec-Fetch-Mode: navigate`,
     `Sec-Fetch-Dest: document`), which a script's `fetch()` or a frame cannot
     produce. A request without these headers is refused;
   - it carries the same browser session that started the step-up, and that
     session is still live;
   - the ID token names the same subject;
   - the ID token's `auth_time` is present and no earlier than the moment the
     step-up started, allowing 30 seconds of clock skew. This does not rely on
     the IdP honouring `prompt`.
4. Only then is the token minted, **inside that callback's response**. The
   response is the page that shows the secret, once. It is sent with
   `Cross-Origin-Opener-Policy: same-origin`, `frame-ancestors 'none'`,
   `X-Frame-Options: DENY`, and `Cache-Control: no-store`.

There is no "recently re-authenticated" window during which an ordinary
session request may mint. A canvas could poll for such a window and land its
own request inside it right after a legitimate re-login.

The step-up uses only standard OpenID Connect (`prompt`, `max_age`,
`auth_time`), so it works with any conforming IdP. Pending step-ups live in
memory for 10 minutes, at most 4 per session. A hub restart drops them, and
the person starts again.

**What it does not protect.** Residual risks, stated plainly:

- **It guards minting only.** The step-up protects the *creation of
  persistent credentials*. Everything else a session can do (share, duplicate,
  delete, revoke devices, sign out browsers, cut off agent connections)
  is kept from canvas script by the sandbox alone: the shell's frame
  (jedwards1230/scrim#138) and, for deep paths, the redirect into the shell
  plus the CSP sandbox on every other deep-path response. Canvases still share
  the hub's origin; a separate content origin is tracked under
  jedwards1230/scrim#184.
- **A canvas can't trigger the prompt.** The mint form is accepted only from the
  hub's own pages, and a canvas's origin is opaque. A canvas can still ask the
  person to mint a token and paste it somewhere: that is social engineering this
  can't stop.
- **The shield relies on current browser features.** Fetch Metadata and COOP
  are supported by every current browser. On a browser too old to send Fetch
  Metadata the callback is refused outright rather than left unprotected, so
  minting fails there instead of becoming exposed.
- **The clipboard.** "Copy token" writes the secret to the system clipboard,
  where anything granted clipboard-read access can see it. Browsers gate that
  permission behind a prompt.

### scrim login

`scrim login --hub URL` mints a device for the person at the keyboard without
the copy-paste: the hub acts as the authorization server for its own device
tokens, using the OAuth native-app pattern (RFC 8252 loopback redirect, RFC 7636
PKCE with S256).

1. The CLI listens on a random port on `127.0.0.1` (or `[::1]`), makes a PKCE
   verifier and a `state`, and opens `GET /cli/login` with the challenge, the
   loopback `redirect_uri`, the `state`, and the device name. The hub accepts
   only `http://127.0.0.1:<port>/callback` or `http://[::1]:<port>/callback`
   with an explicit port and nothing else in the URL. `localhost` is refused, since a
   hosts file or resolver can point it elsewhere.
2. The hub shows a confirmation page: the device's name and the port the
   sign-in goes to, with a warning not to continue if you did not just run
   `scrim login`. Continue is a top-level form POST from that page itself:
   Fetch Metadata must say navigation, document and `same-origin`, so another
   site cannot auto-submit the form and skip the page.
3. The hub redirects to the IdP with `prompt=login` and `max_age=0` and keeps
   the request in a short-lived signed cookie, not in server memory. The shared
   `/auth/callback` recognises that cookie, verifies the code exchange, ID token
   and nonce as a login does, and requires an `auth_time` no earlier than the
   moment Continue was pressed (30 seconds of skew). It creates **no browser
   session**. A disabled account is refused here.
4. The callback issues a random code, valid for about 60 seconds and once,
   bound to the PKCE challenge and the `redirect_uri`, and redirects to the
   loopback port with it and the `state`. Codes live in hub memory only (at
   most 256 pending), keyed by their hash.
5. The CLI checks the `state` and posts the code, its verifier and the
   `redirect_uri` to `POST /cli/token`. The code is consumed on the first
   attempt, right or wrong. Only when the verifier hashes to the challenge and
   the redirect matches is the device minted, owned by the person's email and
   pinned to their `sub`, and its token returned in the response body.

6. The CLI saves the token and only then revokes the device its earlier browser
   login made for that hub, unless `--keep-old` was given. See
   [Signing in](hub.md#signing-in-scrim-login).

The device token never appears in a URL, and the IdP's tokens never reach the
CLI. A code that is never redeemed leaves nothing behind: no device exists
until the exchange.

**Why a fresh login, not a step-up.** Minting on the Devices page uses a
step-up, which needs an existing browser session. A CLI login often starts in a
browser with no hub session, so a step-up would mean signing in twice (once to
get a session, once to step up). The fresh login holds the same bar as the mint,
a sign-in that provably happened during this flow (`auth_time`), with one
prompt. It also keeps nothing server-side before the person has authenticated,
so an anonymous caller cannot fill a pending store, and it leaves no session
behind to revoke.

**What protects the exchange.** PKCE means a code read off the loopback
redirect is useless without the verifier, which never leaves the CLI. `POST
/cli/token` also refuses any request carrying `Origin` or a `Sec-Fetch-*`
header, which every browser adds to a page script's request and the CLI never
sends, so canvas script cannot complete an exchange even if it somehow held a
code and verifier. Residual risks are in the
[threat model](threat-model.md#scrim-login-and-the-loopback-redirect).

`scrim whoami` (`GET /api/whoami`) and `scrim logout` (`POST /api/logout`) are
the two calls a device makes about itself. Logout revokes only the presenting
device: the route takes no id.

## Forwarded actors

A shared scrim mcp serves many people through one hub connection. With
[OAuth](mcp.md#oauth-20-resource-mode---http-only) it validates each caller's
token and names that person to the hub in `X-Scrim-Actor-*` headers: `-Id` (the
token's `sub`), `-Email`, `-Groups`, `-Client-Id` (the OAuth client, which is
what makes the connection listable and revocable, see
[Agent connections](#agent-connections)) and `-Issuer` (the token's `iss`). The
hub then acts as that person rather than as scrim mcp's own credential. OAuth
is the only way scrim mcp learns who a caller is.

What the hub does with those headers depends only on the credential they ride:

- **The [attestor](#the-attestor-credential):** the request acts as the named
  person.
- **The admin push token:** refused (`403`) on both hub modes, even if a header
  is empty. Its holder could name anyone. (The hub's public routes, such as
  `/healthz` and the login pages, answer it as they answer anyone.)
- **A device token, a session, or none:** the headers are ignored.

**An Open hub accepts forwarded actors too**, through the attestor alone. It has
no accounts, so it takes the actor as asserted: the canvas is owned by the
actor's email, and a token that names no OAuth client is accepted (its
connection is the person's client-less row). An Accounts hub also requires the
client id, its own issuer, and a person who has signed in to it (see
[Who a credential acts as](#who-a-credential-acts-as)). The alternative was to
refuse actors on an Open hub outright. That would leave an OAuth scrim mcp no
credential an Open hub accepts, since a push or device token speaks only for
its own owner, for no gain: the attestor is as narrow there as on an Accounts
hub.

scrim mcp holds the other end of the rule. It refuses to start with OAuth on
any hub credential but the attestor, or with the attestor and no OAuth, and
refuses locally any call that would break the pairing (see
[mcp.md](mcp.md#the-attestor-shared-servers)). It never forwards an identity
missing an email or a subject. A network policy pinning the hub's ingress to
scrim-mcp is the second half of the defense: see the
[threat model](threat-model.md#cidr-checked-on-remoteaddr).

A server for one person needs none of this: give scrim mcp a
[device token](#devices-device-tokens) of theirs, and what it creates is theirs.

### The attestor credential

The **attestor** is the credential a shared scrim mcp holds instead of the admin
push token, so a bug or compromise there is not an admin compromise. The hub
accepts it (`--attestor-token-file`, see [hub.md](hub.md#hub-flags)) and scrim
mcp presents it (`--hub-attestor-file` / `SCRIM_ATTESTOR_TOKEN`, see
[mcp.md](mcp.md#the-attestor-shared-servers)). Its whole power is "this request
is on behalf of the person in these actor headers":

- **With a complete actor** (a subject and an email) it acts **as that person**:
  it owns what it creates, and reads and writes only what the person may. An
  Accounts hub also requires an OAuth client id, this hub's own issuer
  (`X-Scrim-Actor-Issuer`), and a person who has signed in to the hub once;
  otherwise `403`, saying which. The email is display only there.
- **Alone, or with a partial actor** (or the email `admin`): `403`. Never admin,
  never anonymous.
- **Never admin, never a device:** minting, the accounts API, `/api/stop`, the
  session plane, `/api/whoami` and `/api/logout` all refuse it.
- **A disabled account** or a **revoked agent connection**: `403`. A revocation
  stops what the honest scrim mcp forwards, not a stolen attestor (see
  [what revoking does](#agent-connections)).

The attestor is configured, never minted, so it is not a device and cannot be
created from the Devices & access page; the hub refuses to start when it equals
the push or read token. Token passthrough stays forbidden: scrim mcp never
forwards the client's own bearer to the hub.
