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

## Canvas script runs as the viewer

A canvas is HTML an agent wrote, and the hub serves it from the hub's own
origin, in an iframe that is not sandboxed. Its script therefore runs with the
viewer's browser session and can call any endpoint the viewer's browser can.
`SameSite=Lax` stops other *sites* from riding that session; it does nothing
about a canvas, which is the same site. Neither would an `Origin` check, since
canvas requests are same-origin. A prompt-injected agent that writes a canvas
gets whatever a session gets.

- **Mitigation (persistent credentials):** a session alone cannot mint a user
  token. Minting runs an OIDC step-up: the person signs in again at the IdP
  (`prompt=login`, `max_age=0`, verified from the ID token's `auth_time`), and
  the token is minted in the response to that step-up's callback. That response
  is refused to `fetch()` and frames, and is isolated from any window a canvas
  opened (`Cross-Origin-Opener-Policy: same-origin`). Script alone cannot
  complete the IdP sign-in, and it cannot read the page that shows the secret.
  Details and the remaining gaps are in
  [identity.md](identity.md#minting-needs-a-fresh-sign-in).
- **Still exposed:** everything else the session plane allows. A canvas can
  share, duplicate, or delete canvases the viewer may write, claim admin-owned
  canvases the viewer can see, revoke the viewer's tokens, and sign out their
  browsers or agent connections. A canvas can also make the IdP ask the person
  to sign in again. The real fix is to take canvas script off the hub's origin
  (a sandboxed iframe), tracked in jedwards1230/scrim#138. Until then, open a
  canvas from an agent you don't trust the way you would open any untrusted
  page while signed in.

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
- **Unchanged otherwise:** with no change in the window, the re-check admits
  exactly what the gate admitted. It can only narrow a decision, never widen it.
