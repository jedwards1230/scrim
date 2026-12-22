# Identity: login, ownership & sharing

This covers the hub's identity plane: OIDC login for reads, canvas ownership and
sharing, per-user tokens, the trusted-gateway forwarded-identity mechanism, and
the optional Authentik directory feeder. All of it is hub-only and opt-in — a
localhost-only user never touches any of it.

Design rationale: [#48](https://github.com/jedwards1230/scrim/issues/48).

## OIDC login for reads

Setting `--oidc-issuer` puts the hub in [Accounts mode](hub.md#hub-modes) and
turns on native OpenID Connect login for hub **reads**,
replacing the CIDR/read-token gate with proven identity (so people can browse
from anywhere with a login, not just the allowlisted network). It's **opt-in and
fail-closed**: with no `--oidc-issuer` the hub behaves as documented in
[hub.md](hub.md); with it set the hub performs OIDC discovery at startup and
**refuses to start** if the issuer is unreachable or a required field is
missing, so there's no half-configured state. Writes are unaffected: they still
need a bearer token (the admin push token or a [device token](#devices-device-tokens)),
apart from the few session-plane writes listed below.

The flow is a standard authorization-code login with state, nonce, and PKCE; the
ID token is verified (signature via JWKS, issuer, audience, nonce) before a
signed, HttpOnly session cookie is minted. Unauthenticated reads redirect a
browser to `/auth/login` and return `401` to non-browser clients (the SSE stream
authenticates with the same cookie). Any user the IdP authenticates is accepted
on first login — identity keys on the standard `sub` claim, there's no user list
to pre-seed.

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
  --oidc-issuer https://auth.example.com/application/o/scrim/ \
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
  never signed out mid-use. *This flag's meaning changed*: it used to be a fixed
  12h lifetime from login, which signed people out every 12 hours regardless of
  activity.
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
  It has to be operator configuration rather than something derived from the
  request — a hub is normally behind a TLS-terminating proxy, so `r.TLS` is nil
  on exactly the requests that need `Secure` set.
- `--oidc-post-logout-redirect-url` (env `SCRIM_OIDC_POST_LOGOUT_REDIRECT_URL`) —
  optional, **off by default**; see [Logout](#logout) below.

### The canvas frame: sandboxed, and token-authorized

The canvas shell at `/c/<id>/` frames the canvas in an iframe sandboxed
**without `allow-same-origin`** (#138), so canvas script runs on an opaque origin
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

A `viewer` scope is keyed by the session's IdP subject, as the typed key
`sub:<base64url(subject)>` (encoded, so a subject with a space or non-ASCII
characters works too), not by its email. A subject is stable and never reassigned; an
email can be reused for a new person or, at an IdP that lets users edit it,
claimed by someone else, and neither should inherit another person's private
data. The `sub:` prefix leaves room for principals that are not an IdP subject
(#188). Only a browser session has one. A machine credential is not a person at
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
their last sign-in. A viewer the IdP removes from a group loses access at once
(the gate reads the session's groups) but keeps their stored data until the
canvas's grants next change. Dropping data needs a positive answer that the
viewer has lost access: when the canvas's metadata or the account records
cannot be read, a grant removal drops nothing and answers `500`, and retrying
once they are readable finishes the job.

Every write a browser session makes (storage, but also grant changes,
copy and delete, token, session and agent-connection revocation, and starting a
token mint) must prove it comes from the hub's own origin: `Sec-Fetch-Site:
same-origin`, or, from a browser without Fetch Metadata, an `Origin` matching
the hub's external origin (scheme, host and port, taken from the OIDC redirect
URL). It is refused (`403`) when neither is sent. `SameSite=Lax` alone keeps out
a cross-site page but not a same-site one on another origin, and several of
these writes destroy stored data. Bearer credentials (device tokens, the admin
token, a forwarded actor) are not ambient and are not subject to the check.

**Why storage writes skip the canvas write lock.** Writes to a canvas's files
and metadata take its per-canvas lock through `lockForWrite`, which re-checks
`CanWrite` under it. Storage writes do not take that lock: the data is neither
files nor metadata, and the lock would queue every `scrim.storage.set` behind a
whole push or copy of the canvas. Each storage write instead re-checks under the
canvas's own **data** lock, against the canvas's current existence, owner and
grants: write access for `shared`, view access for `viewer`. Deleting the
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
  nothing else: a user token or the machine plane is `403`, on `GET` as on
  `DELETE`, and the admin push token — which has no
  sign-ins of its own — gets an empty list and `404`. Another principal's
  session id is `404`, never `403`, exactly like `DELETE /api/tokens/{id}`.
- **Fail closed, but only on a real failure.** A registry that exists and
  cannot be read or parsed rejects every session-authenticated request until an
  operator fixes it. A *missing* file is an empty registry — a hub's first
  boot — and permits logins normally. The admin push token never consults the
  registry, so it stays the recovery path either way.
- **The upgrade signs everyone out once.** A session cookie with no session id
  in it — every cookie minted before the registry existed — is rejected
  outright. That is intended: a cookie no record backs is a session nothing can
  revoke.

### Agent connections

A third thing can reach a principal's canvases, and until recently it appeared on
no list at all: an **MCP client authenticated by OAuth**. When an agent connects
to `scrim mcp --http` with `--oauth-issuer` set, its calls arrive at the hub as
scrim mcp's hub credential (the [attestor](#the-attestor-credential), or legacy
the admin push token) plus verified `X-Scrim-Actor-*` headers (see [the
forwarded-identity plane](#the-forwarded-identity-plane) below) — neither a
browser session nor a user token, so an agent holding a live refresh token had
ongoing access that nothing on the devices page mentioned.

`scrim mcp` therefore forwards one more verified value off the *already
validated* JWT, on that same trusted plane: the OAuth client (`azp`, falling
back to `client_id`) as `X-Scrim-Actor-Client-Id`. The hub keeps one record per
**(IdP subject, client id)** pair in `agent-connections.json` under its meta dir
— the `internal/agentconn` package, shaped exactly like `internal/session`,
in-memory with a throttled `last_seen` write — and the gate consults it on every
forwarded-actor request.

Because the gate is where recording happens, a record used to appear only once a
tool call actually reached the hub: a client that had authorized but not yet
called anything was still on no list, and so could not be pre-emptively revoked.
`scrim mcp` closes that window from its side — the first time it validates a
token for a connection it hasn't seen, it makes one cheap read-only hub call in
the background so the gate records the connection at connect. See
[mcp.md § OAuth 2.0 resource mode](mcp.md#oauth-20-resource-mode---http-only) for the dedupe and
fail-open rules; nothing about the hub's records or enforcement changes.

`GET /api/agent-connections`, `DELETE /api/agent-connections/{id}` and
`POST /api/agent-connections/{id}/restore` list, revoke and restore them from
the same session-only plane `/api/sessions*` uses; the devices page renders them
between the browser sign-ins and the tokens, with a Restore button on each
revoked one.

What revoking does, exactly:

- **It blocks that client at scrim, on its very next request** (`403`). That
  half is immediate and unconditional.
- **It stays until the owner restores it.** A refreshed token, or a new one from
  authorizing scrim again under the same client, is still the same
  (subject, client) pair and is still refused. Only the owner's own Restore on
  the devices page (`POST /api/agent-connections/{id}/restore`) clears it.
- **It blocks one client registration, not the person.** The record is keyed
  on the exact client id. An app that registers again, for example a connector
  removed and re-added under dynamic client registration, gets a new client id;
  that is a new connection, admitted and listed on the page, where the owner can
  revoke it too. Any other spelling of the id is a different client as well.
  Cutting a person off completely is done by disabling them, at the identity
  provider or on the hub (see [Account records](#account-records)).
- **It does not touch the identity provider.** The client keeps the grant and
  the refresh token it already holds; scrim simply refuses what it presents. The
  page says so outright, because a control that looks like it did more than it
  did is precisely the bug
  [#146](https://github.com/jedwards1230/scrim/pull/146) had to fix. Removing
  scrim's authorization at the IdP as well is still the way to end the grant
  itself.
- **It binds the honest scrim mcp, not the forwarding credential.** The client
  id reaches the hub as an actor header that scrim mcp copies from a token it
  verified. The hub never sees that token: it trusts the credential the headers
  ride on (the attestor, or the admin push token). Whoever holds that credential
  can assert a fresh client id, so a revocation is no barrier against a stolen
  attestor. Two things are: disabling the account
  (see [Account records](#account-records); both its `sub` and its email are
  refused whatever the headers claim), and rotating the attestor.

The same three properties the session registry has hold here, for the same
reasons:

- **Session-only plane**, for listing as well as revoking. A user token and the
  machine plane (including the agent itself) get `403`, on `GET` as on
  `DELETE`; the admin push token, which has no agent connections
  of its own, gets an empty list and `404`. Another principal's connection id
  is `404`, never `403`.
- **Fail closed, but only on a real failure.** An unreadable or corrupt registry
  refuses every forwarded-actor request (`503`) until an operator fixes it; a
  *missing* file is an empty registry. The bare admin push token — no actor
  headers — never consults the store and is unaffected by every revocation in
  it, which is what keeps `scrim push` and CI working while the rest fails
  closed.
- **A revocation is never silently unenforceable.** A caller with no client id
  (the HMAC forwarded-identity plane, which carries no JWT) keys on the
  principal's empty-client row, so revoking that row cuts off that whole plane
  for the principal until it is restored.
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

**Accounts start at the next login after the upgrade.** Nothing is backfilled,
since the hub never recorded who held a pre-existing session or token. Until a
person signs in again they have no record, `PATCH /api/accounts/{sub}` is `404`
for them, and the disable switch cannot reach what they already hold. Their
existing browser sessions are bounded by `--oidc-session-max-lifetime`. Their
existing user tokens carry no `sub` and match by email only once the account
exists, and they have **no expiry**. To cut off someone who hasn't signed in
since the upgrade, revoke their tokens and sessions directly.

**The owner key is `sub`.** A record is keyed on the IdP's `sub` claim, the one
identifier OIDC guarantees is stable and unique per issuer. The email is a
display and lookup attribute: it can change, be reassigned, or be asserted
unverified. Devices and canvas owners will reference the account by `sub`.
Today canvas owners and user grants are still matched on the request's email;
moving them onto `sub` is a later change
([#208](https://github.com/jedwards1230/scrim/issues/208)), and this record is
what it reads. The record already decides where the operator's ownership moves
may send a canvas: a [transfer](#transfer-and-the-operator-migration) or the
operator migration goes only to an address bound to an enabled account, and
records that account's email as the owner.

**What an unverified email may do.** `email_verified` never gates signing in:
any subject the IdP authenticates gets an account, whatever the claim says. It
gates only **email binding**, the one place an address is allowed to stand for
a person:

- A grant written to an address before its holder has ever signed in is a
  *pending* grant. The first time an account signs in with that address **and**
  `email_verified=true`, the address is bound to that account's `sub`, and a
  pending grant to it resolves to that account.
- Binding is **first-come and sticky**. A later account asserting the same
  verified address cannot take it over, and an account keeps its bindings when
  it changes its email.
- An **unverified** address is recorded on the account for display and binds
  nothing, so the account record never resolves a pending grant to it. A
  disabled account binds nothing either, because its logins are refused before
  the record is touched.
- Matching ignores case and surrounding whitespace.

The claim is read strictly: a JSON `true`, or the string `"true"` that some IdPs
send, is verified. A missing claim, `false`, or anything else is unverified.

> **Partly enforced.** Owner and user-grant checks still compare the email
> string; moving them onto the account `sub` is
> [#208](https://github.com/jedwards1230/scrim/issues/208). Until then an
> Accounts hub applies a stopgap: when a credential's email is **bound to a
> different account**, the credential is not matched by that address. That
> covers a browser session (its IdP `sub`), a device minted from a session (the
> `sub` it is pinned to), and a forwarded actor whose id is not that account,
> whether or not the id is an account on this hub. Such a credential keeps its subject and groups, so group
> and `everyone` grants still apply, but it owns nothing and matches no user
> grant through the address, and on an Accounts hub it creates nothing (it
> would record the canvas as admin's). The hub logs a constant-string warning
> when it withholds an address. Viewer data kept through a grant to the address
> is dropped at the next reconcile, by the same rule.
>
> What the stopgap does **not** cover: an address that is bound to nobody yet
> (an unverified browser claimant of it still matches grants to it), and a
> device minted for an address with no `sub` on record. Those still match by
> email until #208; the protection for them is an IdP that verifies addresses
> or does not allow self-registration. Ownership moves use the bindings too: a
> transfer or the operator migration never sends a canvas to an unbound or
> unverified address. On an Accounts hub a device minted for an address with
> no account bound to it creates nothing (see [recovery-only](#the-admin-push-token-is-recovery-only-on-an-accounts-hub)),
> but it still reads and writes what that address owns.
>
> **Through MCP, the address must be verified.** `scrim mcp` refuses an OAuth
> token whose `email_verified` claim is not true (`403`, see
> [mcp.md](mcp.md#oauth-20-resource-mode---http-only)), so an agent can only
> act under an address the IdP has verified for that person. A verified
> address bound to an account matches only that account, by the stopgap above;
> one bound to nobody yet matches whoever the IdP verified it for. The
> forwarded-identity HMAC plane carries no such claim, and its actor id is the
> gateway's own user id, so on an Accounts hub it matches only group and
> `everyone` grants for an address bound to an account (see
> [the forwarded-identity plane](#the-forwarded-identity-plane)).

**The address `admin`.** `admin` is the owner recorded for what the admin push
token made, and owners are matched on the email string, so an identity whose
email is literally `admin` would own all of it. The hub never matches one by it:
a forwarded actor naming `admin` is refused (`403`), and a browser session or a
device minted from one whose email is `admin` -- trimmed and in any case -- has
the email withheld. It is still signed in, as nobody who owns anything; on an
Accounts hub it creates nothing. A device the admin token minted for `admin`
(no `sub`) stays the admin-owned device it was minted as.

**Disabling an account.** Disabling a person in the IdP does not revoke what
the hub already issued: their sessions, user tokens, and agent connections would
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
a user token, or a forwarded agent gets `403`, so nobody can list everyone who
has signed in or re-enable themselves. An unknown `sub` is `404`, because an
account is created by a login, never by this endpoint.

A disabled account is refused at the hub gate on its very next request, whatever
it presents, with a `403`:

- a **browser session**, matched by its `sub`, and refused before the session is
  renewed;
- a **user token** a person minted on the Devices & access page (the step-up
  mint), matched by the minting account's `sub`, which the token records at
  mint time (`owner_subject`). Its
  email plays no part, so it is reached whatever the account's email does later,
  and nobody else's account state affects it;
- a user token with no `sub` recorded (one the admin minted for a named owner,
  or one minted before tokens were pinned), matched by its owner email. An
  address **bound** to an account is decided by that account alone: the token
  is refused exactly when that account is disabled, and disabling some other
  account that once signed in asserting the address unverified does not touch
  it. The flip side: a token with no `sub` that such a claimant was handed for
  the holder's address (one minted before tokens were pinned) keeps acting as
  the holder while the holder's account is enabled, so revoke it from the
  holder's Devices & access page or by the operator rather than relying on the
  claimant's disable. An **unbound** address errs toward refusing: the token is refused when
  any disabled account has ever signed in with that address, verified or not,
  since an email cannot say which account minted it. Minting a fresh token on
  the Devices & access page gives one pinned to the minter's own `sub`. A mint
  whose account is disabled while its holder is at the IdP is refused too;
- an **agent connection** (forwarded actor, on the attestor or the admin push
  token alike), refused when its `sub` names a disabled account **or** its email
  does (by the same rule as an email-only user token). Both are checked because
  the hub doesn't verify the actor headers, it trusts the credential they ride
  on: an enabled `sub` paired with a disabled person's email is refused, since
  enforcement still matches on email. The HMAC gateway plane's actor id need not
  be the IdP `sub`, so there the email is what matches. The switch checks the
  **asserted** email, so an unbound address errs toward refusing exactly as for
  an email-only user token; a bound one is decided by its account alone, so
  disabling an unverified claimant of a bound address leaves the holder's
  agents working;
- the **canvas frame** the shell embeds. Its frame token re-checks the
  credential the shell was loaded with on every request, using the same rule,
  so a frame opened before the disable stops loading (as `404`, like a revoked
  session's frame) rather than living out the frame token's lifetime;
- a **new login**, which the callback refuses with a `403` before any session
  exists, and without refreshing the record, so a refused login cannot rewrite
  the identity an admin disabled.

Disabling deletes nothing, so re-enabling restores every one of those on the
next request. The bare admin push token is never affected.

**Fail closed.** An `accounts.json` that exists but cannot be read or parsed,
or that binds one address to two accounts, is never reset to empty: empty would
mean "nobody is disabled". The hub logs it once and still starts, then refuses
every account-bearing request (`503` for sessions, user tokens, and agent
connections; logins fail) and never writes over the file. A *missing* file is
an empty registry, which is a hub's first boot. The bare admin push token never
consults the registry, so it stays the recovery path. Repair the file in place
or restore it from a backup, then restart the hub.

Do **not** "start over" by moving the file aside. A missing file is an empty
registry, so every disabled account is silently re-enabled and its live
sessions, tokens, and agents work again. A clean start cannot simply be
followed by re-disabling them either: an account reappears only at its owner's
next login, so `PATCH /api/accounts/{sub}` is `404` until then, and in the
meantime its sessions, tokens, and agents are admitted. If a clean start is
unavoidable anyway, revoke those sessions and tokens first, then disable each
account as it reappears in `GET /api/accounts`.

`internal/principal` is unchanged and separate. It is the display-only
autocomplete feeder behind `GET /api/principals`, which tolerates a corrupt file
by design and also lists grant targets and directory entries that are not
accounts. The two have opposite failure rules, so they are not merged.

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
exact URL with the IdP (in Keycloak, the client's `post.logout.redirect.uris`
attribute; in Authentik, the provider's allowed redirect URIs). The URL is
validated at startup, so a value that could never work fails the hub at boot
rather than at someone's first logout.

Logout is `POST`-only — a `GET` logout is CSRF-able via an `<img>` or a link, so
the route answers `GET` with `405`. A session-less `POST` (what a forged
cross-site request produces, since `SameSite=Lax` withholds the cookie) clears
cookies but does **not** redirect to the IdP, so scrim can't be used as an open
"end this person's IdP session" redirector.

[rpl]: https://openid.net/specs/openid-connect-rpinitiated-1_0.html

**Authentik gotcha:** Authentik's default scope mapping returns
`email_verified: false` unless you fix it per-application. scrim does **not**
gate on `email_verified`, so this locks nobody out and needs no workaround. Note
that ownership and `user` grants match the `email` claim (not `sub`), and the
value is trusted as the IdP issues it, verified or not.

## Ownership, sharing & tokens

Every canvas has an **owner** (a principal's email, or `admin` for the admin push
token and legacy canvases) and a **grant list** — private by default, visible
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

- **Devices** (the "Devices & access" page at `/tokens`; `GET /api/tokens`,
  `DELETE /api/tokens/{id}`, both browser-session only) — a person mints a named device token that acts AS
  them on the Direct plane: canvases it creates or writes (via
  `scrim push --token` or `scrim mcp --hub`) are owned by that principal, not
  the shared admin credential. Minting **asks the person to sign in again** at
  the IdP first — see [Minting needs a fresh sign-in](#minting-needs-a-fresh-sign-in).
  On an Open hub the admin push token mints for any named owner through
  `POST /api/tokens`, which is admin-only (`owner_email` is trimmed; omit it
  for a device owned by `admin`, since a blank one is a `400`, and any spelling
  of `admin` is recorded as `admin`); on an Accounts hub that endpoint
  refuses the admin token too (`403`, pointing at `scrim login`), and a device
  cannot mint at all (no privilege escalation).
  See [Devices](#devices-device-tokens) for what a device is and how it
  expires. The page reads as an account's "devices / active sessions" view —
  it leads with what currently has access, ordered most-recently-used first,
  shows each device's created, last-used and expiry times, flags one never
  used or about to expire, collapses revoked and expired ones behind a
  disclosure, and keeps minting below the list. Browser sign-ins lead the page
  above the devices, each individually signable-out — see
  [Browser sessions](#browser-sessions-devices).
- **Sharing** — `GET`/`POST /api/canvases/{id}/grants`,
  `DELETE .../grants/{grantRef}`. Grant kinds: `user` (one email), `group`,
  `everyone` (any authenticated viewer), `link` (an unguessable secret, shown
  once at creation, redeemed as `?k=<secret>`). The browser's share dialog drives
  these natively for a session that owns the canvas — safe against CSRF because
  the session cookie is HttpOnly + SameSite=Lax. The `share_canvas`/`list_grants`
  MCP tools do the same over the machine API. Grantee autocomplete comes from
  `GET /api/principals?q=` — principals the hub has *observed* (logins, verified
  forwarded-identity headers, grant targets), display-only, never an
  authorization source.
- **Duplicate & delete from the canvas shell** — `POST /api/canvases/{id}/copy`
  and `DELETE /api/canvases/{id}`. Both accept a browser session that may
  *write* the canvas named in the path (CSRF-safe for the same reason sharing
  is: HttpOnly + SameSite=Lax), and the shell renders each menu item only for a
  viewer that same decision admits — so a view-only grantee is offered neither
  and would be `403` if they forged the call anyway. Delete always confirms in
  the browser first, naming the canvas.

**Two planes attribute identity differently.** Direct requests (a browser
session, or `scrim push --token <user-token>`) carry identity natively.
Forwarded-identity-plane requests (agent → trusted gateway → scrim-mcp) carry it
via HMAC-signed headers that scrim-mcp itself must verify (see below).

Private-by-default *visibility* (owner/admin/grant matching) is enforced on
reads only when `--oidc-issuer` is set — without OIDC the hub's CIDR/read-token
gate is unchanged and every canvas stays visible to anyone who passes it.
Ownership always governs *writes*: a user token (or a forwarded actor) may only
create or mutate a canvas its owner can write; the admin push token may write
any canvas, and on an Accounts hub creates none. That decision is made twice: once by the request gate,
and again by the handler while it holds the canvas's lock, so a canvas that
changes hands mid-request is refused rather than written (see
[threat-model.md](threat-model.md#writes-are-re-authorized-under-the-canvas-lock)).

### The admin push token is recovery-only on an Accounts hub

On an Accounts (OIDC) hub a canvas belongs to the person who creates it, and a
device to the person it acts as, so the admin push token creates neither --
bare, or carrying a forwarded actor in `X-Scrim-Actor-*` headers (whoever holds
the token asserts that actor, so it could name anyone; the attestor is the
plane that speaks for a person, and it is unaffected). It **reads, fixes,
transfers and migrates**:

| With the admin push token, on an Accounts hub | |
|---|---|
| Read anything (canvases, files, snapshots, grants, accounts) | allowed |
| Fix an existing canvas: push to it, write or edit its files, copy over it (`overwrite`), snapshot and revert it, change its grants, delete it | allowed |
| Transfer a canvas, run the operator migration, disable an account, revoke a device | allowed |
| Create a canvas: `POST /api/canvases` with a new id, a push of a new id, a copy to a new id | `403` |
| Mint a device: `POST /api/tokens` | `403` |

A refused create or mint is a `403` whose body says to run `scrim login --hub
<this hub's URL>` (or to use a device token from the Devices & access page), so
an old client that still publishes with the admin token is told what to do
rather than failing silently. The gate refuses it before a push body is read,
and the handler decides again under the canvas lock, so a canvas deleted between
the two is not re-created. An Open hub is unchanged: there, the admin token is
the root write credential and keeps create and mint.

Three other credentials are held to the same create and mint refusal. Two
would record what they created as admin-owned: a **device whose owner is
`admin`** in any spelling (`Admin`, ` admin `; what `POST /api/tokens` minted
with no owner before this change), and a credential whose address is withheld
because it is bound to another account or is `admin` itself (above). The third
is a **device the admin token minted for an address no account is bound to**:
nobody has proved they hold that address, so what it created would belong to
whoever first signs in with it. An admin-owned device still fixes admin-owned
canvases until the operator migration moves them, and an unbound device still
fixes what its address owns; once a person signs in with that address verified,
it creates again. The migration lists both kinds so the operator can revoke
them.

### Transfer and the operator migration

A re-push keeps a canvas's existing owner, and re-creating an existing canvas
(`POST /api/canvases`) or copying over one (`.../copy` with `overwrite`) is a
write to it, refused unless you may write it, that never changes its owner.
Copying over a canvas with a **different** owner (the admin token's power)
replaces its content but not its sharing: the target keeps its own grants,
share links included, and none of the source's come across, since a grant is
the sharing decision of the canvas's own owner. A copy between two canvases of
one owner carries the source's grants, as it always has.

A canvas whose metadata cannot be read or parsed has no owner anyone can act
as: on a hub every read, write, share and delete of it by anything but the bare
admin push token is refused, and a grant, owner or overwrite-copy write over it
fails (`500`) and leaves the file as it is. It is never read as ownerless (which
would make it admin-owned). The admin token can still fix the files or delete
the canvas.
Ownership moves in exactly two ways, both the bare admin push token's alone (a
device, a session, the attestor and a forwarded actor are refused, the canvas's
own owner included), and both only on an Accounts hub (`409` on an Open one):

- **Transfer**, `POST /api/canvases/{id}/transfer` with `{"to": email}` and an
  optional `"from"` (a compare-and-set: `409` when the canvas no longer has that
  owner). `to` must be an address **bound** to an **enabled** account (its holder
  signed in once with the IdP reporting it verified) and still the address that
  account signs in with; otherwise `409` says which. The canvas is recorded as
  owned by that account's email. A transfer is a change of author, so it drops
  the canvas's stored data (`shared` and every viewer scope) under the canvas's
  data lock **before** it changes the owner, and a purge that fails aborts it
  with owner and data untouched (`500`). Transferring to the current owner is a
  `200` no-op that drops nothing. The target account is checked again once the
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
  an account, and a user grant to a bound address. A forwarded actor acts as
  an account only on the OAuth plane, with a token from the hub's own OIDC
  issuer (`X-Scrim-Actor-Issuer`). **Access is still decided by
  address**: nothing reads these fields yet, and the move onto them is a later
  release (#208). The runbook is in [hub.md](hub.md#identity-migration).

On every hub startup, any canvas whose metadata predates ownership is stamped
`owner: admin`. The gallery's Claim button and `POST /api/canvases/{id}/claim`
are gone: a grant never makes anyone an owner. The runbook for an existing hub
is in [hub.md](hub.md#operator-migration).

### Devices (device tokens)

A device is a device **of a person**: a CLI, an agent, or an MCP client the
person handed a token to. It acts fully as them. There is no per-device
allowance; the control is revocation. (The API, `/api/tokens`, and older
docs call a device token a *user token*; they are the same thing.)

- **One opaque token.** It is stored only as its SHA-256 hash and shown once,
  at mint. New tokens start `scrim_dev_`, so GitHub and other secret scanners
  can match a leaked one. There is no access/refresh pair: rotating refresh
  secrets would break a static token in a plugin config or a Kubernetes
  Secret, and parallel `scrim mcp` processes would race each other on rotation.
- **Owner.** Each device records its owner's email and, when a signed-in
  person minted it, their account `sub` (`owner_subject`), which the
  [account disable switch](#account-records) keys on. A
  device the admin push token minted for a named owner (on an Open hub, or on
  an Accounts hub before it became recovery-only) has no `sub` and is matched
  by email. The [identity migration](hub.md#identity-migration) records the
  account its address is bound to as `pinned_subject` (with `pinned_at`),
  apart from `owner_subject`: nothing decides on it yet, so a pinned device is
  still matched by email, and an older binary drops the pin whole.
- **Expiry.** A device stops working **90 days after its last use** (or its
  creation, if never used), and in any case **a year after it was minted**,
  however busy it is. Neither is stored: both are derived from the created
  and last-used timestamps, and the Devices page shows the result. Last-used
  is persisted at most once every five minutes, so a busy device does not
  write the file on every request.
- **Revocation** takes effect on the device's very next request, including
  the canvas frame it loaded.

The store (`internal/device`) is the file the old user-token store wrote,
`tokens.json` under the meta dir, in the same record shape. **Existing user
tokens are devices unchanged**: their ids, hashes, owners, and timestamps are
read as they are, so a token already deployed to an agent keeps working with
no re-mint. The two fields the device model dropped, `auto_share` and
`allowed_grant_targets`, are ignored when the file is loaded and disappear the
next time it is written. A device that used to carry an allowance can now
share anything its owner can, and one that used to auto-share no longer does:
canvases it creates are owner-only until shared. The expiries apply to
upgraded tokens too, from the timestamps the old store recorded, with no grace
period: a token whose last use (or creation, if never used) is more than 90
days old stops working on upgrade. Before upgrading, check the "Last used"
times on the Devices & access page and re-mint any token you still need that
has sat idle that long. `POST /api/tokens` refuses a
request that still sends either field with `400`, rather than minting a
device broader than the caller asked for.

Like the session and account registries it holds its records in memory and
writes through with an atomic temp-file rename, so authenticating a device
never reads the disk. It **fails closed**: a `tokens.json` that exists but
cannot be read or parsed, or that repeats a device id or token hash, puts the
store in an error state, every device bearer gets `503`, and nothing (not even
an admin mint) overwrites the file. While broken, the store re-reads the file
on each request, so repairing or restoring it from a backup recovers the hub
with no restart.
The old store read a corrupt file as empty, so the next mint replaced it and
wiped every token. A *missing* file is an empty store. The admin push token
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
with `403`. It is the admin push token's endpoint on an Open hub only: on an
Accounts hub it refuses the admin token too, which is recovery-only there. A person mints from the
Devices & access page instead, and the page's form runs an **OIDC step-up**:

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
  delete, revoke tokens, sign out browsers, cut off agent connections)
  is kept from canvas script by the sandbox alone: the shell's frame
  (jedwards1230/scrim#138) and, for deep paths, the redirect into the shell
  plus the CSP sandbox on every other deep-path response. Canvases still share
  the hub's origin; a separate content origin is tracked under
  jedwards1230/scrim#184.
- **A canvas can still trigger the prompt.** By navigating a window to the
  mint flow, a canvas can make the IdP ask the person to sign in again. If they
  do, a token is minted, but it is shown only to them, on the shielded page
  above. That page names the token, says what it may share, and links to revoke
  it. A canvas that then asks the person to paste the token somewhere is
  social engineering this change cannot stop.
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
   only `http://127.0.0.1:<port>/...` or `http://[::1]:<port>/...` with an
   explicit port and nothing else in the URL. `localhost` is refused, since a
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

## The forwarded-identity plane

When scrim mcp sits behind a trusted gateway, an end-user's identity reaches the
hub through a signed-header handoff rather than a shared credential. The gateway
authenticates the end user and forwards the principal as HMAC-signed
`X-Forwarded-User-*` headers (shared secret in
`SCRIM_MCP_IDENTITY_HMAC_SECRET`); scrim mcp verifies them and re-emits the
verified principal to the hub as `X-Scrim-Actor-*` on top of its own hub bearer,
so a canvas is attributed to the real caller rather than the shared credential.
On an Accounts hub this plane matches only group and `everyone` grants for an
address bound to an account, because its actor id is the gateway's own user id
and never that account's subject; the plane is slated for removal in
[#221](https://github.com/jedwards1230/scrim/issues/221).

The mechanism is generic and names no particular product: the gateway is any
reverse proxy that authenticates the end user and forwards a signed principal in
scrim's wire format — the `X-Forwarded-User-*` header names plus the
canonicalization + HMAC scheme in `internal/mcpserver/identity.go`. Pointing a
given gateway at it is a configuration/adapter task, not a code change.

An unset secret is fail-closed: identity is not verified and every call is
attributed to whatever hub credential scrim mcp itself holds. This is why a
deployment that wants agent output visible to a human *without* wiring up
per-request header signing instead mints the agent a [device
token](#devices-device-tokens) for that human — the agent is then a device of
the person, and the canvases it creates are theirs, rather than depending on
per-request forwarded identity.

On the OAuth path the same handoff additionally carries the OAuth client id
(`X-Scrim-Actor-Client-Id`), which is what makes the connection listable and
revocable — see [Agent connections](#agent-connections). The HMAC plane has no
JWT, so it does not set it, and its connection is the principal's
empty-client row.

The hub trusts the re-emitted `X-Scrim-Actor-*` headers ONLY when they ride a
forwarding credential — the [attestor](#the-attestor-credential), or (legacy)
the admin push token; a spoofed header on any other request is ignored by
construction. A forwarded actor must carry an email and a subject: a request on
either credential with any `X-Scrim-Actor-*` header but an empty
`X-Scrim-Actor-Email` or `X-Scrim-Actor-Id` is refused with `403`, never treated
as the bare admin push token. scrim mcp likewise refuses to forward a verified
identity missing either, whether it came from an OAuth token or a signed
gateway header. A network policy pinning the hub's ingress to scrim-mcp is the
second half of the defense — see the
[threat model](threat-model.md#cidr-checked-on-remoteaddr).

### The attestor credential

Riding the admin push token made scrim-mcp a root-credential holder: a bug or
compromise there was a full admin compromise. The **attestor** is the narrow
replacement (#190). The hub accepts it (`--attestor-token-file`, see
[hub.md](hub.md#hub-flags)) and scrim mcp presents it (`--hub-attestor-file` /
`SCRIM_ATTESTOR_TOKEN`, see [mcp.md](mcp.md#the-attestor-shared-servers)).
Its whole power is "this request is on behalf of the person in these actor
headers":

| Request | Result |
|---|---|
| Attestor + complete actor (subject and email) | Acts **as that person**: owns what it creates, writes only what the person may write, reads only what the person may see |
| Attestor alone, or with a partial actor (or the email `admin`, a legacy canvas's owner string) | `403`. Never admin, never anonymous |
| Attestor + actor on an admin-only endpoint (minting, the accounts API, `/api/stop`), the session plane, or the device-self routes (`/api/whoami`, `/api/logout`: the attestor is no device, so it is never described as admin and can revoke nothing) | Refused |
| Attestor + actor of a disabled account (by `sub` or by email) | `403`, exactly as on the admin-bearer plane |
| Attestor + actor of a revoked agent connection | `403` for what scrim mcp forwards, until the owner restores it. A holder of the attestor itself can assert a fresh client id, so revocation does not stop a stolen attestor (see [what revoking does](#agent-connections)) |

Agent-connection keying is unchanged: a connection is still (IdP subject, OAuth
client id), and the credential it rode in on plays no part. The attestor is
configured, never minted, so it is not a device and cannot be created from the
Devices & access page; the hub refuses to start when it equals the push or read
token. Token passthrough stays forbidden: scrim mcp never forwards the client's
own bearer to the hub.

**The HMAC plane rides the attestor too.** The hub cannot tell the two identity
planes apart and doesn't need to: both arrive as the same `X-Scrim-Actor-*`
headers, and the HMAC plane already carries a subject and an email (scrim mcp
refuses to forward it otherwise). What it lacks — the OAuth client id — makes
its connection the principal's empty-client row in the agent-connection
registry. So a
gateway-fronted scrim mcp swaps to the attestor exactly as an OAuth one does,
and nothing about the HMAC verification changes.

The admin push token still accepts actor headers, so a deployment can switch the
mcp workload to the attestor without a flag day; dropping that compatibility path
is a later step of #184. A bare admin push token remains the machine and
recovery credential; on an Accounts hub it is recovery-only (see
[above](#the-admin-push-token-is-recovery-only-on-an-accounts-hub)).

## Authentik directory (optional, and dead in practice)

> **This feeder names an IdP scrim no longer uses.** With the three variables
> below unset, grantee autocomplete runs on the observed-principal
> registry alone: you get people the hub has already seen, and type a full email
> address for anyone else. The flags still work if you point them at an Authentik
> that exists — nothing was removed — but nothing here is exercised today.
> Replacing it with an IdP-neutral source is
> [#132](https://github.com/jedwards1230/scrim/issues/132); the reasoning is PRD §13.11.

Setting **both** `--authentik-url` and `--authentik-token` turns on a read-only
pull of Authentik users/groups that enriches `GET /api/principals` with display
names and groups for people who haven't shown up in the observed registry yet.
Setting only one of the pair leaves the feeder off (a startup warning is
logged).

- `--authentik-url` (env `SCRIM_AUTHENTIK_URL`) — the Authentik instance's base
  URL.
- `--authentik-token` (env `SCRIM_AUTHENTIK_TOKEN`) — a **read-only** Authentik
  API token; the client only ever issues GETs.
- `--authentik-cache-ttl` (env `SCRIM_AUTHENTIK_CACHE_TTL`, default `5m`) — how
  long pulled entries are cached in memory.

Pulled data is cached in memory only, **never persisted**, and **never consulted
for enforcement** — an unreachable or misconfigured Authentik silently degrades
autocomplete and never fails a request or the hub.
