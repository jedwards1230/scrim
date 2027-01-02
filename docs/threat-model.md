# Threat model

scrim's local daemon is a loopback-only, single-user tool; its threat surface is
small (a random capability token, owner-only file permissions, no request-path
logging — see [Auth & privacy](cli.md#auth--privacy)). The **hub** is the network-facing
surface, and it makes five deliberate trade-offs worth stating plainly. Each is
a conscious choice with a mitigation, not an oversight. One invariant of its
write path closes the document. What each credential can do is in one
[table](identity.md#credentials).

## The local daemon and the browser next to it

The daemon listens on loopback, but every page open in a browser on that machine
can send requests there.

- **A cookie has no port.** Any other server on `localhost` that you open gets the
  daemon's cookie with each request, and could use it until the daemon restarts.
  A cookie can't be limited to a port, so don't open pages from local servers you
  don't trust in the browser you use for scrim. A page from such a server can't
  read the cookie or the daemon's answers itself.
- **Writes from another origin are refused**, going by `Sec-Fetch-Site` and
  `Origin`. That covers a page on another port, whose requests carry the cookie,
  and a canvas, whose origin is opaque.
- **`--no-auth` checks the hostname.** Otherwise a web page could point its own
  hostname at the daemon and read it as part of its own site. Only IP addresses,
  the machine's own names, `--host` and `--allow-host` are answered. With a token
  this isn't needed: such a page has neither the token nor the cookie.
- **Canvas frames need their token even with `--no-auth`.** Any origin may read
  those routes, so without it every page you open could read a canvas whose id it
  knows.

## Push token is admin (read+write)

The hub's `--push-token` is **read+write, not write-only**, and it's the hub's
**admin/bootstrap** credential. A holder is unrestricted over the whole machine
API (`scrim mcp --hub`): it can read canvas content and file bytes
(`GET /api/canvases/{id}/files/...`), list, snapshot, and copy — not just push —
and it owns every legacy canvas. On an Accounts hub it can also move any canvas
to any person (a transfer, or the operator migration), and with a transfer it
drops that canvas's stored data.

- **Narrowed on Accounts hubs:** there it is recovery-only. It creates no canvas
  and mints no device (`403`), so a leaked push token cannot plant canvases or
  credentials in anyone's name; it can still read, rewrite, delete and move
  what exists. A device
  owned by `admin` (the admin token's mint before accounts existed), and one it
  minted for an address no account is bound to, act as no account and are
  refused; the operator migration lists those devices for revoking, and drops
  the share links on the canvases it moves. An Open hub has no people, so there it
  stays the root write credential.

- **It speaks for no person, on any hub:** with an `X-Scrim-Actor-*` header,
  which its holder could fill with any name, it is refused altogether (`403`).
  scrim mcp refuses to start with OAuth on it, so an authenticated shared
  server never needs it.

- **Mitigation:** don't distribute it to the MCP workload at all: give
  `scrim mcp` the [attestor](identity.md#the-attestor-credential) instead, which
  can act only for the person a call authenticated as and never as admin (the
  Helm chart does this with `mcp.hubCredential: attestor`). Where it must be
  distributed, size its trust accordingly and rotate it as a read-capable
  secret. A
  person should use a [device token](identity.md#devices-device-tokens) of their
  own instead of sharing the admin token. Browser reads remain separately gated either way — by OIDC login plus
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
  headers are trusted ONLY when they ride the attestor, and a network policy pins the hub's
  machine-API ingress to scrim-mcp — so a peer that can't reach the hub over the
  allowed path can't present forged actor headers in the first place. Neither
  half suffices alone; together they bound attribution to "scrim-mcp, holding
  the attestor, on the allowed path."
- **What a stolen attestor buys:** the ability to act as any person, by naming
  them in the actor headers — but only as that person: never admin, no minting,
  no account switch, no `/api/stop`, and every disabled account still refused.
  On an Accounts hub the actor is the account of the `sub` it names (the email
  decides nothing), and only a person who has signed in to the hub can be
  named; on an Open hub a disabled account is refused by its `sub` and by its
  email, so neither can be paired with an enabled other half. **Agent-connection revocation does not hold against it:** the
  client id that revocation keys on is a header the holder writes, so it can
  assert a fresh one. Revocation is a control on
  what the honest scrim mcp forwards; against a stolen attestor the controls
  are disabling the account and rotating the attestor. It is a narrower
  credential than the admin token, not a harmless one; protect and rotate it the
  same way, and keep the network policy that limits who can present it.
- **Addresses on an Accounts hub:** owners, user grants, devices and the
  disable switch go by account ([#208](https://github.com/jedwards1230/scrim/issues/208)).
  An address stands for the account that first signed in with it verified, and
  for no one while nobody has; an unverified claimant of it matches nothing.
  What remains is the IdP's word: an IdP that marks an address verified for
  the wrong person lets that person bind it, if they sign in before its
  holder. Pinning with the [identity migration](hub.md#identity-migration)
  takes canvases already recorded under an address out of reach of a later
  binding. See [identity.md](identity.md#account-records).

## The MCP endpoint and who can reach it

`scrim mcp --http` without OAuth lets whoever reaches it act with the server's
credential, so what keeps people out is the network. A browser inside that
network must not become a way in:

- **A name it doesn't know gets a `403`.** A web page can point its own hostname
  at an address on the reader's network, and the browser then treats the server
  as part of that site. The `Host` header still names the page's own hostname, so
  the server answers only to IP addresses, its own names and `--allow-host`. A
  request a browser marks as coming from another site is refused too.
- **OAuth needs `--hub`.** Local canvases have no owners, so signing in would
  keep nobody apart.
- **A shared server has no `push`.** It packs a canvas from the server's own disk,
  and a caller has no business there.

With OAuth, the token decides. Only access tokens for the right audience count,
withdrawn signing keys stop working within about an hour (longer only while the
authorization server doesn't answer), and unknown key ids can't make the server
flood the authorization server with requests.

In local mode the file tools stay inside the canvas directory, also when a file
in it is a symlink. That protects the rest of the disk from a canvas somebody
else prepared, not from the agent, which usually has a shell of its own.

## Access is re-checked, not only at the start

The gate decides when a request arrives, but some requests last. So the hub asks
again while they run:

- **A write** checks, under the canvas's lock and just before it changes
  anything, that the credential still works and may still do that. A long upload
  whose device was revoked, whose session was signed out or whose account was
  disabled meanwhile is refused and changes nothing.
- **An open event stream** checks before every event and every 15 seconds. One
  whose viewer lost access gets a last "reload" and ends.

A caller who may view a canvas but not read its sharing list learns neither its
owner nor who else it is shared with from `GET /api/canvases`. The page itself
still names the owner to anyone who can open it.

## Canvas script never runs on the hub's origin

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
the shell: the session must still be live, a device or agent connection
must still be unrevoked, and on an OIDC hub the canvas's current grants must
still admit the viewer. A share-link viewer's token remembers which link grant
their `?k=` secret opened, not the secret, and lapses when that grant is
deleted; a `?k=` that opens no link grant of the canvas (or is longer than any
secret scrim mints) is ignored, so it adds nothing to the in-memory token store.
A link grant with no id opens nothing at all, at the gate or in the frame. The
store holds 4096 tokens, and each principal may hold at most 256 of them. A
principal is the hub account or signed-in person (all of their sessions,
devices and agent connections together), or the session, token or agent
connection when it names neither. On an Accounts
hub, anonymous viewers of a canvas a person owns are charged to that owner:
one principal across all of the owner's canvases, with at most one token per
live share link of a canvas (at most 32) plus one without a link, so sharing
many canvases fills the owner's budget rather than the store. Anonymous
viewers of an admin-owned or ownerless canvas, of any canvas on an Open hub,
and on the local daemon are charged per canvas. A deleted link's token is not purged at once but ages out
after 12 idle hours. A principal at its share evicts its own
least-recently-used token, wherever its tokens are, and a full store evicts
the least-recently-used token among the principals holding the most (the
stalest one when several tie), so whoever loads heavily -- across one
canvas or many -- churns their own tokens rather than other viewers'. An
evicted tab recovers by reloading its shell. The local daemon's capability token and a non-OIDC
hub's `--read-token` are not re-checked per request: both are fixed for the
process's lifetime, so rotating either means a restart, which forgets every
frame token. Framed responses send `Access-Control-Allow-Origin: *` without
credentials, so the canvas can `fetch()` its own files, and
`Content-Security-Policy: sandbox`, so the frame URL opened in a tab of its own
is opaque too. Canvas script can read its own frame token, and
nothing stops it sending the token elsewhere, so whoever wrote the script may
come to hold its viewers' tokens. That adds nothing while they can write the
canvas. So that it adds nothing afterwards either, the hub ends every token of
a canvas when somebody loses the right to write it (an Editor's grant is removed
or lowered, the canvas is transferred, or an Editor's or the owner's account is
disabled) and when the id is freed for another canvas (a delete). Open pages
reload, once no dialog is open and no comment is unsent, and get a new token if
their viewer still has access. Two things are left. A person dropped from an
Editor group at the IdP, or a stolen device or an agent connection that wrote to
the canvas before it was revoked, ends no tokens on the hub, so one sent out
before then works until it lapses (12 hours unused, 7 days at most). And ending
the tokens does not remove the script: until somebody replaces the content, it
runs for each viewer and can send out their new token, which also works until it
lapses. So replace content you no longer trust **before** removing its author;
done the other way round, the tokens sent out in between stay good.

- **Gallery previews run nothing.** A card frames its canvas with an empty
  `sandbox` and a response policy of `default-src 'none'` that allows only the
  hub's own images, styles and fonts, so opening the gallery starts no canvas
  script and sends nothing to a third party. A preview the browser loads uses
  the same frame token, re-checked the same way, and counts against the
  viewer's share of the token store.
- **The element picker trusts the canvas with nothing.** On an Accounts hub,
  HTML framed for a signed-in viewer who may read its comments also gets a
  picker helper. Canvas script shares that document and can forge the picker's
  reply, so the shell accepts one only while the viewer is picking, checks its
  version and shape, and puts it in the draft. At worst a hostile canvas names
  the wrong element. It cannot read, write or post a comment.
- **Deep paths are sandboxed too.** A canvas URL below the shell —
  `/c/{id}/page2.html`, a link someone was sent — never serves canvas content on
  the hub's origin. A browser's page navigation to a deep HTML page
  (`Sec-Fetch-Dest: document`) is redirected into the shell
  (`/c/{id}/?page=page2.html`), which frames that page exactly as it frames the
  root; links between pages keep working inside the frame. Every other
  response from a deep path, whatever its type, carries the same
  `Content-Security-Policy: sandbox` (never `allow-same-origin`) plus
  `X-Content-Type-Options: nosniff`, so an HTML, SVG or XML document, or a file
  whose type a browser would sniff, is on an opaque origin wherever it is
  opened. The CSP is the boundary and the redirect is the convenience: a
  client sending no Fetch Metadata (curl, an agent checking its own output, an
  old browser) gets the bytes, sandboxed. The two other routes that hand
  canvas bytes to a browser session do the same: an authored
  `/c/{id}/favicon.ico` (sandboxed, `nosniff`, served as `image/x-icon` rather
  than a sniffed type) and the machine API's
  `GET /api/canvases/{id}/files/{path}` (`Content-Security-Policy: sandbox`, no
  scripts at all). The local daemon sandboxes the same paths. Its one exception
  is a PDF, which Chrome's viewer doesn't open in a sandbox: it is served as
  `application/pdf` with `nosniff`, so a file with that name can't be a page.
- **Rendered file views are canvas content.** `?view` turns a file into a page
  scrim generates, but the text in it is still the author's, so the response
  carries the same CSP sandbox and `nosniff` as any deep path and the page
  navigation goes through the shell. File contents, names and titles are
  escaped; terminal escape sequences become a fixed set of classes and hex
  colors, and everything else in them is dropped. Markdown keeps its raw-HTML
  passthrough, the trust model of an `.html` canvas, which is why the sandbox
  and not the escaping is the boundary. The file is resolved by the same guards
  as a raw read (no traversal, no symlink out of the canvas).
- **Rendering is bounded, not interruptible.** Highlighting and markdown run on
  the hub, and some small inputs take a highlighter regex or the markdown parser
  minutes. Neither library can be cancelled. So each render has a two-second
  budget, after which the viewer gets plain escaped text; identical content is
  rendered once at a time; content that overran is served plain for ten minutes
  without trying again; and at most a few renders run at once (two to four, by
  CPU count). What is left: someone who may write canvases can keep those few
  slots, and as many cores, busy with a series of different bad files. While
  they do, other file views fall back to plain text. Raw files, HTML canvases,
  the API and live reload never wait on a render.
- **A queued view shows what was authorized.** A view opens its file before it
  waits for its turn, and a hub never writes into an existing canvas file: every
  write puts a new one in place. So a reader who loses access while waiting gets
  the content they could read when they asked, never something written later. At
  most 64 views run or wait at once; past that they answer `503` immediately, so
  they cannot use up file descriptors.
- **A reader who doesn't read holds only their own connection.** A view gives up
  its place, and its file, once its page is built and before any of it is sent,
  so clients that ask for pages and never read them don't keep anyone else from
  theirs. A finished page stays in memory until it is sent, and a client that
  takes nothing for two minutes is cut off; a slow one that keeps reading gets
  the whole page. What is left: nothing caps how many finished pages wait at
  once, so someone who can read a canvas can take memory with many connections
  for as long as those two minutes, up to about 40 MB each for the worst 2 MB
  file. An HTML canvas or a raw file has no such time limit.
- **No hub page can be framed.** The shell, the gallery, `/tokens` and the
  hub's other pages act with the viewer's session, so each sends
  `frame-ancestors 'none'`, and the gate puts `X-Frame-Options: DENY` on every
  response by default. Only what is made to be framed lifts it, all of it on an
  opaque origin: canvas content, gallery previews and the markdown editor.
- **A window a canvas opens can count frames.** It gets a handle to the hub page
  it opened. The page's contents stay out of reach, but any window may read how
  many frames another has, which can tell a canvas the viewer may open from one
  they may not. Accepted: isolating the pages (`Cross-Origin-Opener-Policy`)
  would break canvases that link to each other in a new window.
- **The frame holds only this hub's pages.** The shell sends
  `Content-Security-Policy: frame-src 'self'`, so a canvas link cannot navigate
  the frame to a third-party page, which would then sit under the shell's
  `postMessage` relay.
- **Defense in depth (persistent credentials):** a session alone still
  cannot mint a device token. Minting runs an OIDC step-up: the person signs in
  again at the IdP (`prompt=login`, `max_age=0`, verified from the ID token's
  `auth_time`), and the token is minted in the response to that step-up's
  callback. That response is refused to `fetch()` and frames, and is isolated
  from any window a canvas opened (`Cross-Origin-Opener-Policy: same-origin`).
  It predates the deep-path sandbox and stays as a second line should a page on
  the hub's origin ever run canvas script again. Details are in
  [identity.md](identity.md#minting-needs-a-fresh-sign-in).
- **What remains is the shared origin.** Canvases are sandboxed, not on a
  separate origin, so the protection is only as strong as every response on
  the hub's origin carrying canvas bytes keeping its sandbox. A new route that
  serves canvas content must do the same; every canvas storage response
  (`/api/canvases/{id}/data/*`, named collections and attachments) does. A separate content origin
  (jedwards1230/scrim#184) would make that structural rather than per-route.
- **Cost to canvases:** in the frame, `localStorage`/`sessionStorage`/IndexedDB
  and `document.cookie` throw, fetches by absolute path or to other hub URLs
  fail (relative URLs work), and pages opened from a canvas stay sandboxed. On
  a hub, `scrim.storage` and a stand-in for `localStorage` replace the lost
  storage (see [hub.md](hub.md#canvas-storage)).
- **The frame URL also reads the viewer's `localStorage`.** Each framed page
  loads its viewer's items from `__scrim/local-storage.js` under the frame
  token, because the frame has no cookie. So the token gives whoever holds it
  that viewer's items for that canvas, as well as the canvas's files. The
  canvas's script can see the token, but it can already read the items
  directly. The gate re-checks the session behind the token on each request, and
  a token minted without a session gets no items. Saving never uses the token:
  it goes through the shell with the viewer's session, under the bridge's
  checks below.
- **`localStorage` can take disk space.** A viewer can store up to 64 Mi
  characters in each canvas they can see, and all viewers of one canvas up to
  1 GiB. Nothing caps the total across canvases, but it stops growing while
  less than a tenth of the disk (at most 1 GiB) is free, so it can't take the
  rest of the hub down with it. It can still keep others from saving, so watch
  the volume on a hub shared with people you don't trust.
- **The storage bridge is the one channel back.** The shell answers
  `scrim.storage` messages from its own frame window, for its own canvas id,
  with the viewer's session. So canvas script can read and write the viewer's
  `viewer` data for that canvas, and its `shared` data if the viewer may write
  the canvas. That is the feature, and it is why a viewer's `viewer` data is
  private from other viewers but not from the canvas's author, whose script
  this is (see [identity.md](identity.md#canvas-storage-who-reads-and-writes)
  for what the hub does about that: the data goes when the viewer's access
  does, and when the canvas gets a new author). It cannot name another canvas,
  reach any other endpoint, or see the credential. The shell also requires a per-frame
  nonce that only the HTML the hub served into the frame carries (keyed by a
  per-process secret, derived from the frame token). That matters because the
  frame's window stays the same object when the frame navigates: a third-party
  page the canvas links to, opened inside the frame, passes the window check
  but lacks the nonce and is ignored. What is left: a reply to a call that was
  already in flight when the frame navigated away reaches the new page. Only the
  canvas's own navigation opens that window, and the canvas could have sent the
  same data there itself.
- **Shared records and uploads require Accounts membership.** The shell's
  nonce-bound bridge can ask only for the frame's own canvas. A share link
  does not authorize access to these records or attachments. Contributor
  permissions apply to declared collections and the user's own data only,
  without letting the contributor change the script. Accepted uploads are
  attachments, not canvas source: file bytes are served as downloads, never
  sniffed or executed on the hub origin. Uploads stage outside served paths
  and are published only after validation, scanning, quota and permission checks.
  Tool-enabled pages cannot write shared records or attachments as a browser
  viewer. Live events carry invalidation rather than records or file content,
  and delivery checks whether the recipient still has canvas membership.
- **Old versions get less, and need more.** A saved version's page
  (`/c/{id}/__history/{name}`, hub only) frames it on an opaque origin with
  scripts only: no forms, popups or downloads, no storage bridge and no reload
  messages. Its frame token names that one version and is checked against
  *edit* access on every request, so a downgraded editor's open page stops
  loading. The page holds a Restore button that acts with the viewer's session,
  so it refuses to be framed itself (`frame-ancestors 'none'`).
- **Recovery:** frame tokens do not survive a restart. The shell sees a frame
  that never reports `ready` after a reload and reloads itself, which mints a
  new token.

## The markdown editor has a frame of its own

Editing in the browser needs three things in one place: text that may be
hostile, a large third-party editor, and the right to write. They are kept
apart.

- **Not in the canvas frame.** Canvas script could read or forge what the editor
  does there. The editor is a second frame, on its own opaque origin
  (`allow-scripts allow-popups`), and no canvas script runs in it.
- **Not in the shell.** The editor renders the document and is third-party code,
  so it gets no session and can't call the hub: its policy is
  `default-src 'none'` with one script, allowed by hash. Images load from
  anywhere, as they do on the page being read. For the canvas's own ones it is
  told the address of the page being read, with that page's read-only frame token.
- **The shell makes two calls for it**, read and save, with the viewer's session.
  The hub names the file in the shell; a message cannot. The shell hands one end
  of a `MessageChannel` to the frame it made, once, so other windows have
  nothing to post to. A compromised editor could therefore change that one file
  as that person while they edit it, and send its text elsewhere in an image
  address or a new window. The frame token could go the same way, and reads this
  canvas for as long as it is valid. No other canvas or account is in reach.
- **The hub decides again on every save.** A browser session may write only an
  existing markdown file, on a canvas it can edit now, from the hub's own origin,
  and only over the version it read. An owner's session gets no exception from
  the last rule. An undo point holds the text from before the edits.
- **The editor page is public** (`/__editor/{hash}`): an opaque frame has no
  cookie to ask with. It is a fixed part of the release, the same for everyone,
  and says nothing about a canvas or a person. The gate exempts that one exact
  path, only on a hub that has the route.

## Telemetry says nothing about anyone

[Telemetry](hub.md#telemetry) is off unless the operator turns it on. A collector
often has more readers than the hub, so it must not learn what is on the hub.

- **Requests are known by route.** The path, the query, the caller and their
  address never reach a metric or a span. A test sends requests that carry each
  of these and searches everything that goes out for them.
- **A page's word is held to closed sets.** `POST /__telemetry` accepts known
  names, a few fixed values and possible durations, and leaves out the rest, so a
  page can't put a name into the data or grow the number of series. It takes a
  browser session on an Accounts hub and passes the read gate on an Open one, is
  same-origin only, and is limited in size and rate. A viewer can still make up
  plausible numbers: these are for tuning, not for billing or audit.
- **Canvas script can't send anything itself.** The shell measures, and the
  canvas and the editor run on opaque origins, so neither can call the hub's
  endpoint. A canvas can tell the shell that it is ready or in use, so it can
  skew its own page-open and active time.
- **A caller doesn't choose what is recorded.** A `traceparent` header links a
  request to the caller's trace, but sampling is the hub's own decision.
- **The collector's credential stays with it.** `OTEL_EXPORTER_OTLP_HEADERS` goes
  only to the address given: redirects aren't followed, and neither the headers
  nor the address appear in a log.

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

- **Ending a session** takes effect at once even if the file can't be written.
  The request then reports the failure, and the hub retries the write every 30
  seconds and once more when it stops; only a hub that dies before one of those
  succeeds brings the session back. Signing in again in the same browser ends
  the session it replaces.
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

## Tool connections hold other systems' logins

With [tool servers](hub.md#tool-connections) configured, the hub holds OAuth tokens
that work somewhere else, as the people who connected them. That is a bigger prize
than anything else on its disk, so the feature is off by default, and a stored login
opens only with three things at once: the file, the tool secret, and the cookie of
the browser that connected it.

What that protects against:

- **A stolen disk, volume snapshot or backup**, even with the tool secret. The
  third part is in people's browsers.
- **Another person or another browser.** A login is encrypted for one person,
  session and server, and the cookie is bound to its session.
- **A tool server that wants more than its own login.** Every request is pinned to
  the listed address or its listed issuer, a redirect anywhere else is refused,
  responses are limited in size and time, and an answer that names another issuer is
  refused. The hub sends no server scrim's own sign-in, or the login it holds for
  another server.
- **An address somebody pastes.** Where personal servers are allowed, the hub contacts
  it, and the issuer it names, before it is saved. Both must be public HTTPS, checked
  again when the name resolves. The request carries no login, counts against the same
  limits as other checks, and the answer shown is the issuer or one of a fixed set of
  reasons, never the server's own text.
- **Another site.** Only a click on the hub's own page starts a sign-in at a tool
  server, and only the browser session that started one can finish it, once. Another
  site can't end somebody's connections by signing them in to the hub again either.

What it does **not** protect against:

- **A taken-over running hub.** Whoever controls the process, or the TLS proxy in
  front of it, sees the cookies people send and can use their logins from then on.
  Opened logins stay in memory for a few minutes after their last use, and Go can't
  promise to wipe them.
- **A stolen signed-in browser.** Whoever has both of its cookies is that person until
  the session ends. End it from another browser, which also ends its connections.
- **A tool server that lies.** `readOnlyHint` is its own word, and it decides whether a
  tool starts as *Always allow* or *Always ask*
  ([hub.md](hub.md#what-each-tool-may-do)). What limits a login is the access the operator
  gave scrim's client at the provider.
- **A login that more than one server accepts.** A tool server gets the person's login
  for it and can use that wherever else it is valid. The hub refuses one that says it
  is also for another listed server, but can't tell from an opaque token or from
  audiences that aren't addresses, and doesn't tell servers on one origin apart
  ([hub.md](hub.md#tool-connections)). The provider has to issue a login for one
  server, and each server has to refuse the others'.
- **A provider that doesn't revoke.** The hub deletes its copy, which was the only
  one, but can't make the token invalid. Revoking is best effort and never holds up a
  sign-out, and the hub can't do it for a login it has no key for.
- **A restored old file, fully.** See [What is stored](hub.md#what-is-stored) for what
  remains and the step that closes it.

The log gets a server's name, what was tried, how long it took and one of a fixed
set of reasons; never a token, code, cookie, person or any text a server sent. Go's
HTTP client can log a server's text by itself, so the hub gives each request a
connection of its own and leaves out what a library quotes in its log lines.

## Only trusted authors' pages get a viewer's data

A [page that reads tools](hub.md#pages-that-read-tools) gets what a tool returns to
whoever is looking, and its author may be someone else. So the hub decides first whose
code it is: everyone who can edit the page and everyone who wrote what it holds has to be
the viewer or a [trusted author](hub.md#trusted-authors) that the operator listed. What it
can't tell counts as someone who isn't.

**What this gives:** whatever browser the viewer has, and whatever they click, code by
someone the operator didn't list never gets their data. The hub refuses the call, so there
is nothing in the browser to get around.

**What it can't do:**

- **A trusted author's page can still go wrong**: by a mistake, by a library they put in, or by
  what their agent wrote for them. All of it counts as theirs. The same goes for a stolen
  device token or session of theirs.
- **Text that others put into a page.** People who write none of its files can still have
  written its shared storage. A page that shows such text as HTML may run it as its own code.
  Pages that list tools can't write shared storage themselves, but what is there from before
  stays, and devices and agents that may write it still can. Comments don't reach the page:
  scrim shows them outside it.
- **Whoever has the hub's disk** can change files, the list and the record of writers.
- **The identity provider** says who somebody is. A provider that lets a person take over
  another's verified account gives them that person's trust.

For those, the person is still asked once before a page uses any tool, and the page runs in the
block below. Neither replaces the list: they depend on the person and on their browser.

## Pages that read tools may not pass it on

The block is meant to keep what a page read from leaving the viewer's browser, for a trusted
author's mistakes and a library gone bad. **It is not a reason to list an author you don't
trust**: see what it can't stop below.

What the block does, on every document of a canvas that lists tools or ever had them
allowed:

- **Its own address only.** The policy names the page's own frame address, not
  `'self'`, for everything it can load, connect to or go to. `'self'` would be the
  whole hub, where another canvas's address or a planted token could take data in.
  Chromium also gets `Connection-Allowlist: (response-origin)`, which covers WebRTC.
- **Fewer rights.** The sandbox has only `allow-scripts allow-modals`: no forms, pop-ups or
  downloads. The frame gets no clipboard, fullscreen or other browser feature.
- **A guard that runs first.** A script that the hub puts ahead of everything in each
  HTML page removes WebRTC and WebTransport, nested frames wherever they appear,
  `document.write`, and clicks that would open a link in a tab of its own, with any
  such click through a closed shadow root taken for one. Of the methods that parse HTML
  it leaves only those known to make no shadow root, so one that a browser adds later is
  gone until someone has looked at it. `javascript:` addresses are refused through
  Trusted Types. A browser without those gets a note in place of the page.
- **Script only where the guard is.** Any other file, SVG and XHTML among them, is
  served with a policy that runs none, and as plain text where the browser says that the
  frame goes there, since a link in it would have no guard. The gallery's preview runs no
  script either, loads only the canvas's own files, and has an address of its own that the
  page doesn't get. A page can't start another document without the guard, and one opened
  outside scrim's page goes back into it.
- **No way through scrim.** The shell takes no shared data, line links, picked
  elements or activity from the page, and cuts off the window that opened it. It takes
  one thing: a file to save on the viewer's own device. The viewer sees its name and size
  in scrim's prompt, and only a real click on *Save* saves it. The shell never opens or
  shows the file, hands it to the browser as `application/octet-stream`, and doesn't send
  it anywhere. On an iPhone or iPad it goes to the share sheet, where the viewer may also
  pick an app or a person. The page can ask only after a click, and a *Don't save* ends every offer
  that waits.
- **For good.** The first approval marks the canvas's ID in `meta/page.tools.json`.
  A later edit that takes the tools out still runs in the block, so it can't send out
  what an earlier version left in `localStorage`, viewer storage or `window.name`. If
  the mark can't be read, every canvas is blocked.
- **No old tabs.** A page that was served without the block can't call a tool or reach
  viewer storage once its canvas has it. A frame address reads tools only for the content
  it was made for: after an edit the shell gets another one, and whatever the old one
  loads, its calls are refused.

The browser suite has a hostile page try the ways out we know how to run, beside an
ordinary canvas with the same code. In each browser, some of them don't get out of the
ordinary canvas either. There, the check shows nothing about the block, and the spec
lists those by browser (`UNSHOWN` in `page-tools-leaks.spec.js`). These suites run in
Chromium, Firefox and WebKit on every pull request; the rest of the browser suite runs
in Chromium then, and in all three nightly.

What it does **not** stop:

- **WebKit's preconnect.** `<link rel="preconnect">` still opens a connection to any
  host in WebKit (Safari, and every browser on iOS). It carries no content, but the
  host's name can.
- **DNS lookups.** A name that a browser looks up ahead of time can carry data to
  whoever runs that name's DNS server. The hub asks browsers not to, but we have not
  measured what they do.
- **WebRTC, in Firefox and WebKit, except by script.** No header turns it off there. The
  guard does, and a browser bug or a way around the guard would bring it back.
- **What a saved file does later.** It can hold what the page read, and none of the
  block goes with it. An HTML file or a program that the viewer opens can send that
  anywhere. scrim doesn't look inside. The prompt says so, and names the page and its owner.
- **What a person does themselves**: copying, screenshots, printing, or opening a
  link from its context menu or by dragging it. A page can make a link's address
  hold what it read.
- **Arguments.** What a page read from one tool it can send to another as a question.
  An operator who lists a tool that shows its questions to others opens that way.
- **Whoever learns the frame's address.** As on any canvas, it alone returns the
  page's files and [the viewer's `localStorage`](#canvas-script-never-runs-on-the-hubs-origin)
  for it, and a page may keep there what it read from a tool. The page itself can't send
  the address anywhere, but it is in the access logs of a proxy in front of the hub. It
  stops working when the viewer's session or access ends, 12 hours after its last use,
  or when the hub restarts.
- **Small signals.** Viewers' use of storage counts toward a canvas's limits, and an
  owner sees who has the page open, so a page has a few bits to signal with.
- **A tool that isn't read-only.** `readOnlyHint` is the server's own word. What a tool
  takes as its arguments can also carry data out, and a person who sets a server's
  write/delete tools to *Always allow* lets every page they allowed do that unasked.
- **A trusted author's later edits.** They ask nobody again, so an approval trusts
  whatever those people, and their agents, make of the page next.
- **A hub over plain HTTP** other than on localhost. Browsers ignore the header that
  cuts off the opening window there; the guard still ignores messages from it.
- **An edit on the hub's disk that hides itself**, by keeping the file's size and time:
  it asks nobody again. Who can write there can replace the approvals too.
- **A lost mark.** Restoring `meta/page.tools.json` from an old backup, or resetting
  it, forgets canvases marked since
  ([hub.md](hub.md#restoring-or-resetting)).

The hub logs none of a call: not the page, the person, the arguments or the result.

## scrim login and the loopback redirect

`scrim login` (see [identity.md](identity.md#scrim-login)) hands a sign-in to a
listener on a loopback port of the machine the browser runs on. Loopback ports
are not private to one user: any local process can listen on one or connect to
it.

- **A code on the loopback is worth little on its own.** It is single-use,
  expires after about 60 seconds, and is bound to a PKCE challenge whose
  verifier only the CLI that started the login holds. Reading the redirect (or
  the browser history that records it) yields nothing redeemable.
- **Another local user's listener.** A process that started its own `scrim
  login` flow, with its own verifier, and got the person to approve it, would
  receive a device for that person. That needs the person to sign in to the IdP
  for a flow they did not start. The confirmation page shows the device name
  and the port the sign-in will go to, and says not to continue if you did not
  just run `scrim login`. The remaining risk is a person who approves anyway: a
  phishing link to `/cli/login` is the same social engineering as asking them
  to mint a device and paste it.
- **Other programs on a loopback port.** The hub sends the code only to
  `/callback`, the one path the CLI serves, on `127.0.0.1` or `[::1]`. It can't be
  pointed at a page of some other local server.
- **The sign-in URL is visible locally.** The CLI passes it to the browser
  launcher as an argument, so other users of the machine can see it in the
  process list. It holds the challenge, the `state`, the port and the device's
  name, not the verifier, so it can't be used to redeem the code.
- **Canvas script.** A canvas cannot redeem a code: `POST /cli/token` refuses
  any request that carries `Origin` or a `Sec-Fetch-*` header, which a browser
  always adds to a script's request. It also cannot start a login silently: the
  confirmation form needs a same-origin top-level navigation (so neither a
  script nor another site's auto-submitted form can skip the confirmation
  page) and the IdP asks for a fresh sign-in.
- **The confirmation page's `form-action`.** It names the hub, the origin of the
  IdP's authorization endpoint and the CLI's `127.0.0.1` port, because Chromium
  applies it to every redirect that follows Continue. The IdP's origin comes
  from its discovery document and is left out unless it is a plain scheme, host
  and port. The listener's is rebuilt from the validated port. No other
  `/cli/login` response allows more than `'self'`.
- **The stored device token.** The CLI keeps it in a `0600` file under the
  user config dir and refuses a file whose permissions were loosened. Anything
  running as that user can read it, as with any CLI credential file; there is
  no OS keyring integration. The token's own lifetime (90 days idle, a year at
  most) and `scrim logout` or the Devices page bound the exposure.
- **Where the token is sent.** Only to the hub's own URL: the CLI follows no
  redirect on a request that carries it, warns before sending it over plain http
  to another machine, and keeps it out of error messages. When the publish
  setting picks the hub, `SCRIM_PUSH_TOKEN` is not sent there, so a token meant
  for another hub stays home. Text that comes from a hub is printed with control
  characters escaped, so it can't drive the terminal.
- **Replaced logins.** Signing in again revokes the device the earlier browser
  login made, so logins don't pile up on the hub with nobody holding them.
- **Unreachable hub on logout.** `scrim logout` removes the local copy even
  when it cannot reach the hub, and says the device is still active there; it
  stays valid until revoked from the Devices page or it expires.

## Deleted canvases stay on disk for a while

A hub keeps a deleted canvas for its owner to restore
([Recently deleted](hub.md#recently-deleted), 30 days by default). So a delete no longer
means that the bytes are gone, and the store of deleted canvases must not become a way
around the rules for live ones.

- **Deleted means gone, to everyone else.** What a delete keeps sits outside every
  directory the hub serves or lists from. No route takes a canvas ID and looks there. The
  item has a random ID of its own, and the canvas's ID is free at once.
- **Only the owner and the admin know.** The owner is read from the record kept with the
  canvas. Everybody else, Editors included, gets the same answer for somebody's item as for
  one that never was. If the record can't be read, only the admin gets at the item.
- **Restoring gives nobody access who lost it.** Share links aren't kept with a deleted
  canvas, so they don't come back. Neither do approvals of
  [tools](#pages-that-read-tools-may-not-pass-it-on), and the block on the page follows it to
  another ID. People and groups it was shared with do come back: the owner sees them in the
  share dialog.
- **Deleting can't launder a page.** Who wrote it is kept with the files it vouches for and
  comes back with them. If that record is missing or doesn't match, the page counts as written
  by nobody known, and reads no tools.
- **An agent can't destroy.** A device token or an agent acting for somebody can delete and
  restore. Removing for good takes a browser session, from the hub's own pages, or the admin
  push token.
- **What it costs.** Whoever can read the hub's disk or its backups can read deleted canvases
  until they are removed, and after that whatever the disk and the backups still hold. To get
  rid of something at once, delete it from Recently deleted too, or run the hub with
  `--deleted-retention 0`. Anybody who may create canvases can fill the disk with deleted
  ones, as they can with live ones; the hub has no quota and never removes one early.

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
and revert, create, copy (source and target), delete, restoring a deleted canvas (the ID it
goes to), and grant add and remove.
One helper, `lockForWrite` in `internal/server/writelock.go`, is the only code
allowed to take the per-canvas lock, and a test fails if a handler takes it
directly. So a new mutating handler cannot serialize its write without also
re-checking it.

- **Scope:** the guarantee holds against every change that takes the same lock.
  Creating a canvas (create, push, copy) does, and so does every change of
  owner: a transfer takes it before the canvas's data lock (the order an
  overwriting copy uses), and the operator migration takes it for each canvas
  it moves, re-reading the owner there. So a push or copy that reads the owner
  under the lock and writes it back (`handlePush`, `CopyMetaKeepOwner`) can no
  longer undo an ownership move made in between. On an Accounts hub the
  admin token's recovery-only rule is decided under it too: a create the gate
  let through because the id existed is refused if the canvas is gone by the
  time the lock is held.
- **Canvas storage is outside this lock, deliberately.** `scrim.storage`
  writes touch neither files nor metadata, so they re-check under the canvas's
  own data lock instead (current existence, owner and grants). Deleting a
  canvas and removing a grant hold this lock, commit their change, and then
  purge under the data lock, so a racing write is either purged or refused.
  A change of author decides, purges and changes under the canvas's data
  lock, which every change of an existing canvas's author (a transfer, an
  overwriting copy) takes. A transfer holds the write lock and, inside it, the
  data lock: it re-reads the owner, refuses (`409`, purging nothing) when its
  `from` no longer matches, does nothing when the canvas already belongs to
  the target, and otherwise purges and then writes the owner (`SetOwnerIf`). A
  failed purge aborts it with owner and data as they were. The operator
  migration is a change of owner but not of author (the operator held the
  admin token, so already authored those canvases) and purges nothing. An overwriting copy holds this lock and, inside it, the target's
  data lock while it reads the owner it keeps, snapshots the old target, swaps
  the copy in and only then purges; a purge that fails swaps the old target
  back. Either way a racing storage write waits, then re-checks against the
  result, and a failed purge leaves owner, content and data as they were
  rather than moving ownership onto old data. (Should the copy's swap-back
  itself fail, the target's data is closed until the hub restarts.) A new
  canvas id moves aside any data left under it, under this lock, before the
  canvas exists. See
  [identity.md](identity.md#canvas-storage-who-reads-and-writes).
- **Unchanged otherwise:** with no change in the window, the re-check admits
  exactly what the gate admitted. It can only narrow a decision, never widen it.
