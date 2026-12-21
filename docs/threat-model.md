# Threat model

scrim's local daemon is a loopback-only, single-user tool; its threat surface is
small (a random capability token, owner-only file permissions, no request-path
logging — see the README's "Auth & privacy"). The **hub** is the network-facing
surface, and it makes four deliberate trade-offs worth stating plainly. Each is
a conscious choice with a mitigation, not an oversight. One invariant of its
write path closes the document.

## Push token is admin (read+write)

The hub's `--push-token` is **read+write, not write-only**, and it's the hub's
**admin/bootstrap** credential. A holder is unrestricted over the whole machine
API (`scrim mcp --hub`): it can read canvas content and file bytes
(`GET /api/canvases/{id}/files/...`), list, snapshot, and copy — not just push —
and it owns every legacy canvas.

- **Mitigation:** size its trust accordingly when you distribute it (e.g. to an
  in-cluster MCP deployment), and rotate it as a read-capable secret. A
  logged-in principal that wants its own scoped credential should mint a [user
  token](identity.md#ownership-sharing--tokens) instead of sharing the admin
  token. Browser reads remain separately gated either way — by OIDC login plus
  per-canvas visibility when `--oidc-issuer` is set (which replaces the CIDR
  allowlist and read token entirely; `scrim hub` warns that both are then
  ignored), and by that CIDR allowlist (+ optional read token) when it isn't —
  so the push token isn't the only thing standing between the network and
  canvas content.

## CIDR checked on RemoteAddr

The read allowlist (`--allow`) is checked against the client's transport
`RemoteAddr` — **never** `X-Forwarded-For`, which is trivially spoofable by any
client. This means the allowlist is only meaningful about the *directly
connected* peer.

- **Consequence:** if you front the hub with a reverse proxy, every request
  arrives from the proxy's address, so the CIDR gate can no longer distinguish
  clients — a trusted-proxy layer that consumes a validated forwarded address is
  a later phase. Until then, run the CIDR gate against direct connections, or
  gate reads with OIDC login instead.
- **Mitigation (actor attribution):** the re-emitted `X-Scrim-Actor-*` identity
  headers are trusted ONLY when they ride a valid admin push token, and a
  network policy pins the hub's machine-API ingress to scrim-mcp — so a peer
  that can't reach the hub over the allowed path can't present forged actor
  headers in the first place. Neither half suffices alone; together they bound
  attribution to "scrim-mcp, holding the admin token, on the allowed path."

## Canvas script is sandboxed in the shell, not on deep paths

Canvas content is agent-authored HTML and is never trusted. Before
jedwards1230/scrim#138 the canvas shell framed it in a same-origin iframe, so
canvas script ran with the viewer's hub session and could call any endpoint the
viewer's browser can. `SameSite=Lax` stops other *sites* from riding that
session; it does nothing about a page on the hub's own origin, and neither
would an `Origin` check.

The shell's iframe is now sandboxed **without `allow-same-origin`**
(`allow-scripts allow-forms allow-popups allow-modals allow-downloads`, and no
top navigation or popup escape), so the framed canvas runs on an opaque origin:

- its requests to the hub are cross-origin and carry **no cookie** (the session
  and capability cookies are `SameSite=Lax`, which a browser withholds from an
  opaque origin), so a call to `/api/tokens` or any other endpoint is
  unauthenticated, and CORS stops it reading any response;
- it cannot reach `parent.document`, so it cannot read or rewrite the shell;
- a window it opens inherits the sandbox, and it cannot navigate the tab, so it
  cannot hand its script to a page that runs on the hub's origin.

Because the frame sends no cookie, its own files are authorized by a **frame
token** in the frame URL (`/c/{id}/__raw/{token}/`) rather than by the session.
The token is random, held in memory, read-only (GET/HEAD), and valid for one
canvas. The gate re-checks, on every framed request, the credential that loaded
the shell: the session must still be live, a user token or agent connection
must still be unrevoked, and on an OIDC hub the canvas's current grants must
still admit the viewer. The local daemon's capability token and a non-OIDC
hub's `--read-token` are not re-checked per request: both are fixed for the
process's lifetime, so rotating either means a restart, which forgets every
frame token. Framed responses send `Access-Control-Allow-Origin: *` without
credentials, so the canvas can `fetch()` its own files, and
`Content-Security-Policy: sandbox`, so the frame URL opened in a tab of its own
is opaque too. Canvas script can read its own frame token. That gives it read
access to the canvas it already is, which is nothing new.

- **Residual gap:** only the canvas root is framed. A deeper path opened
  directly — `/c/{id}/page2.html` from a link someone sent — is still served
  unsandboxed on the hub's origin, with the viewer's session. Treat a link to a
  deep canvas path from someone you don't trust like any other link to their
  code. Closing this means framing every HTML document navigation, or serving
  canvases from a separate origin (jedwards1230/scrim#184).
- **Mitigation for deep paths (persistent credentials):** a session alone
  cannot mint a user token. Minting runs an OIDC step-up: the person signs in
  again at the IdP (`prompt=login`, `max_age=0`, verified from the ID token's
  `auth_time`), and the token is minted in the response to that step-up's
  callback. That response
  is refused to `fetch()` and frames, and is isolated from any window a canvas
  opened (`Cross-Origin-Opener-Policy: same-origin`). Script alone cannot
  complete the IdP sign-in, and it cannot read the page that shows the secret.
  Details and the remaining gaps are in
  [identity.md](identity.md#minting-needs-a-fresh-sign-in).
- **Still exposed on deep paths:** everything else the session plane allows. A
  canvas page opened directly can share, duplicate, or delete canvases the
  viewer may write, claim admin-owned canvases the viewer can see, revoke the
  viewer's tokens, sign out their browsers or agent connections, and read or
  write the `scrim.storage` data of any canvas the viewer can see. A canvas
  can also make the IdP ask the person to sign in again. Open a deep link to a
  canvas from an agent you don't trust the way you would open any untrusted
  page while signed in.
- **Cost to canvases:** in the frame, `localStorage`/`sessionStorage`/IndexedDB
  and `document.cookie` throw, fetches by absolute path or to other hub URLs
  fail (relative URLs work), and pages opened from a canvas stay sandboxed. On
  a hub, `scrim.storage` replaces the lost storage (see
  [hub.md](hub.md#canvas-storage)).
- **The storage bridge is the one channel back.** The shell answers
  `scrim.storage` messages from its own frame window, for its own canvas id,
  with the viewer's session. So canvas script can read and write the viewer's
  `viewer` data for that canvas, and its `shared` data if the viewer may write
  the canvas. That is the feature. It cannot name another canvas, reach any
  other endpoint, or see the credential. The shell also requires a per-frame
  nonce that only the HTML the hub served into the frame carries (keyed by a
  per-process secret, derived from the frame token). That matters because the
  frame's window stays the same object when the frame navigates: a third-party
  page the canvas links to, opened inside the frame, passes the window check
  but lacks the nonce and is ignored. What is left: a reply to a call that was
  already in flight when the frame navigated away reaches the new page. Only the
  canvas's own navigation opens that window, and the canvas could have sent the
  same data there itself.
- **Recovery:** frame tokens do not survive a restart. The shell sees a frame
  that never reports `ready` after a reload and reloads itself, which mints a
  new token.

## Revocable OIDC sessions, at the cost of a piece of state

> **Reversed 2026-09-08.** This section previously described sessions as
> stateless and non-revocable, with secret rotation as the only kill switch.
> Sessions are now server-side records; what follows is the trade-off that
> replaced it, not the one that was accepted before.

Every login is recorded in a registry under the hub's meta dir
(`internal/session`) and the request gate consults it, so a session can be
ended before its cookie expires — from `/tokens`, or by logging out, which now
drops the record as well as clearing the cookie. A cookie copied elsewhere dies
with the session rather than outliving it to its TTL. Only the User-Agent
string and the timestamps are recorded; **no IP address, ever**.

The cost is a piece of hub state on the authentication path, which brings its
own failure mode: if `sessions.json` exists but cannot be read or parsed, the
hub **fails closed** and refuses every session-authenticated request until an
operator repairs or removes it. A *missing* file is deliberately NOT that case —
it is an empty registry, which is exactly a hub's first boot. Getting those two
backwards would lock every user out permanently, so the distinction carries its
own test.

- **Mitigation:** writes are atomic (temp file + rename), so a reader only ever
  sees a whole file and a torn write can't wedge the store. The **admin push
  token never consults the registry at all** — it resolves before the session
  branch — so it stays usable as the recovery credential precisely when the
  registry is broken. `--oidc-session-ttl` still bounds a session nobody signs
  out — but it is now an **idle** window (default 168h), so it bounds an *unused*
  session, not a used one; the bound on a session in continuous use is
  `--oidc-session-max-lifetime` (default 720h), an absolute cap from login that
  renewal can never cross. An attacker holding a stolen cookie therefore keeps
  it alive by using it, up to that cap — which is why the revocable registry,
  not the TTL, is the real answer to a compromised session. Rotating
  `--oidc-session-secret` remains the all-at-once lever
  (every existing cookie's HMAC then fails to verify). Setting a stable secret
  (≥32 bytes) is still what lets sessions survive a restart.

## Canvas script is sandboxed in the shell, not on deep paths

Canvas content is agent-authored HTML and is never trusted. Before #138 the
canvas shell framed it in a same-origin iframe, so canvas script ran with the
viewer's hub session: it could call `/api/*` as the viewer, including minting
a user token for itself.

The shell's iframe is now sandboxed **without `allow-same-origin`**
(`allow-scripts allow-forms allow-popups allow-modals allow-downloads`, and no
top navigation or popup escape), so the framed canvas runs on an opaque origin:

- its requests to the hub are cross-origin and carry **no cookie** (the session
  and capability cookies are `SameSite=Lax`, which a browser withholds from an
  opaque origin), so a call to `/api/tokens` or any other endpoint is
  unauthenticated, and CORS stops it reading any response;
- it cannot reach `parent.document`, so it cannot read or rewrite the shell;
- a window it opens inherits the sandbox, and it cannot navigate the tab, so it
  cannot hand its script to a page that runs on the hub's origin.

Because the frame sends no cookie, its own files are authorized by a **frame
token** in the frame URL (`/c/{id}/__raw/{token}/`) rather than by the session.
The token is random, held in memory, read-only (GET/HEAD), and valid for one
canvas. The gate re-checks, on every framed request, the credential that loaded
the shell: the session must still be live, a user token or agent connection
must still be unrevoked, and on an OIDC hub the canvas's current grants must
still admit the viewer. The local daemon's capability token and a non-OIDC
hub's `--read-token` are not re-checked per request: both are fixed for the
process's lifetime, so rotating either means a restart, which forgets every
frame token. Framed responses send `Access-Control-Allow-Origin: *` without
credentials, so the canvas can `fetch()` its own files, and
`Content-Security-Policy: sandbox`, so the frame URL opened in a tab of its own
is opaque too. Canvas script can read its own frame token. That gives it read
access to the canvas it already is, which is nothing new.

- **Residual gap:** only the canvas root is framed. A deeper path opened
  directly — `/c/{id}/page2.html` from a link someone sent — is still served
  unsandboxed on the hub's origin, with the viewer's session. Treat a link to a
  deep canvas path from someone you don't trust like any other link to their
  code. Closing this means framing every HTML document navigation, or serving
  canvases from a separate origin.
- **Cost to canvases:** in the frame, `localStorage`/`sessionStorage`/IndexedDB
  and `document.cookie` throw, fetches by absolute path or to other hub URLs
  fail (relative URLs work), and pages opened from a canvas stay sandboxed. On
  a hub, `scrim.storage` replaces the lost storage (see
  [hub.md](hub.md#canvas-storage)).
- **The storage bridge is the one channel back.** The shell answers
  `scrim.storage` messages from its own frame window, for its own canvas id,
  with the viewer's session. So canvas script can read and write the viewer's
  `viewer` data for that canvas, and its `shared` data if the viewer may write
  the canvas. That is the feature. It cannot name another canvas, reach any
  other endpoint, or see the credential. The shell also requires a per-frame
  nonce that only the HTML the hub served into the frame carries (keyed by a
  per-process secret, derived from the frame token). That matters because the
  frame's window stays the same object when the frame navigates: a third-party
  page the canvas links to, opened inside the frame, passes the window check
  but lacks the nonce and is ignored. What is left: a reply to a call that was
  already in flight when the frame navigated away reaches the new page. Only the
  canvas's own navigation opens that window, and the canvas could have sent the
  same data there itself.
- **Recovery:** frame tokens do not survive a restart. The shell sees a frame
  that never reports `ready` after a reload and reloads itself, which mints a
  new token.

## Writes are re-authorized under the canvas lock

The request gate decides whether a caller may write a canvas before the handler
runs, and the handler takes that canvas's lock later, after it has read and
staged the request body. In between, the canvas can change hands: another
principal can create the id the gate saw as free, or an ownership change can
move it away from the caller. A write authorized against the old state would
then land on a canvas the caller may no longer write.

**Invariant:** every handler that mutates a canvas re-decides the gate's write
check while holding that canvas's lock, and refuses with the gate's own `403`
if the answer changed. This covers push, file write and edit, snapshot create
and revert, create, copy (source and target), delete, and grant add and remove.
One helper, `lockForWrite` in `internal/server/writelock.go`, is the only code
allowed to take the per-canvas lock, and a test fails if a handler takes it
directly. So a new mutating handler cannot serialize its write without also
re-checking it.

- **Scope:** the guarantee holds against every change that takes the same lock.
  Creating a canvas (create, push, copy) does. Claim does not take it, and for
  authorization it does not need to: it only moves an `admin`-owned canvas,
  which only the admin push token may write, and that token passes every write
  check. It does leave a lost update: an admin push, or an admin copy over an
  existing canvas, reads the owner under the lock and writes it back
  (`handlePush`, `CopyMetaKeepOwner`), so one already in flight when a claim
  returns 200 can restore `admin` and undo the claim. That narrows access
  rather than widening it, and the claimer can claim again. An ownership change
  that can move a canvas away from a non-admin writer, such as an admin
  transfer, must take the lock.
- **Canvas storage is outside this lock, deliberately.** `scrim.storage`
  writes touch neither files nor metadata, so they re-check under the canvas's
  own data lock instead (current existence, owner and grants), and canvas
  deletion purges the data under that lock after removing the files. See
  [identity.md](identity.md#canvas-storage-who-reads-and-writes).
- **Unchanged otherwise:** with no change in the window, the re-check admits
  exactly what the gate admitted. It can only narrow a decision, never widen it.
