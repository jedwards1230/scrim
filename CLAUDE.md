# scrim

@CONTRIBUTING.md

A projection surface for coding agents: a shared self-starting daemon serves
agent-authored HTML canvases with SSE live-reload; a human views them in a
browser.

## Documentation map

[`docs/PRD.md`](docs/PRD.md) is the top of the tree: the product contract — goals, non-goals,
the full intended surface, locked decisions, and a §11 index of where intent and today differ.
Read it before proposing a feature or reversing a stated non-goal. `README.md` covers the local product only (add → edit → link, flags, auth). The
hub and its identity plane live under `docs/`: [`docs/hub.md`](docs/hub.md) (hub
server, push, CIDR gate, container, machine API), [`docs/mcp.md`](docs/mcp.md)
(`scrim mcp`: tools, local/hub mode, streamable HTTP, OAuth),
[`docs/identity.md`](docs/identity.md) (OIDC reads, ownership/sharing/tokens,
the trusted-gateway forwarded-identity plane, Authentik feeder),
[`docs/threat-model.md`](docs/threat-model.md) (the hub's five trade-offs), and
[`docs/stability.md`](docs/stability.md) (pre-1.0 policy), and
[`docs/testing-strategy.md`](docs/testing-strategy.md) (test doctrine, coverage gaps, and the
*proposed* benchmark regime — explicitly a proposal, not a gate). The hub machine-API
contract is the OpenAPI spec at [`api/openapi.yaml`](api/openapi.yaml).

Kubernetes deployment is the Helm chart at
[`deploy/charts/scrim`](deploy/charts/scrim/README.md) — one chart, two
workloads (`hub` stateful + browser-facing, `mcp` stateless + agent-facing).
Its README covers why they stay separate and the auth surface each one carries.

## Architecture

`scrim` is a single Go binary with no external services — the CLI and the
daemon are the same binary, dispatching on `os.Args`.

Key packages under `internal/`:

| Package | Responsibility |
|---------|---------------|
| `version` | Build-time version stamping via ldflags |
| `config` | Resolves --dir/--host/--port/--idle-timeout/--no-auth/--no-mdns from flags/env/defaults; derives on-disk paths; enforces owner-only filesystem permissions on --dir/state file/log file with each platform's native primitive (`harden_unix.go`: 0700/0600 mode bits; `harden_windows.go`: an inheritance-protected DACL granting only the owner, the process token user, SYSTEM, and Administrators, via `golang.org/x/sys/windows`). Exports `HardenDir`/`RequireOwnerOnly` for other owner-only files (the CLI's credential store): the latter refuses a file looser than 0600 on Unix and re-applies the owner-only ACL on Windows |
| `state` | Daemon state file (`daemon.json`): atomic read/write, corruption handling |
| `canvas` | Canvas directory CRUD, ID validation, per-canvas metadata (title, description, icon) stored externally under `config.Config.MetaDir()`, and deterministic default icon/color derivation from a canvas's ID |
| `apiclient` | Thin HTTP client for the daemon's `/api/*` control surface, plus the shared response types -- including `Visibility` (`visibility.go`), the descriptive owner/"who can see it" summary a hub returns on create/push/copy, and the one `AdminOwnedWarning` text `scrim push` and the MCP tools both print when an admin-owned canvas on an OIDC hub is visible to no signed-in person |
| `daemon` | CLI-side lifecycle: health-check, self-start (with a spawn lock), stop, version-skew restart |
| `server` | The daemon itself: HTTP server, static canvas serving + SSE injection, per-canvas SSE, the card-gallery index page, the **canvas shell** at `GET /c/{id}/` (a split title bar: the title itself is the trigger for a left-anchored canvas menu -- rename/pin disabled, duplicate/delete offered only to a viewer with write access -- while Share is promoted out of that menu to its own button in the right-hand action group, so one dialog keeps exactly one trigger; version history listed with ordinals + absolute-timestamp titles and deliberately non-interactive, plus the shared **account menu** partial carrying the viewer's identity, Devices & access, and Log out on the shell, the gallery, and the **devices-&-access page** (`GET /tokens`, route unchanged) alike -- that page is an audit view first: it leads with the viewer's **browser sign-ins** (device label crudely derived from the recorded User-Agent, the current one marked "This browser" and confirming before it signs you out here, backed by `GET /api/sessions` + `DELETE /api/sessions/{id}` -- session-only, another principal's id is 404), then its **agent connections** (`GET`/`DELETE /api/agent-connections*` -- the OAuth MCP clients that reach it through `scrim mcp`, named by their client id; the section says in as many words that Revoke blocks the client HERE and does not touch the IdP grant, which is exactly what the `iat` rule permits), then the person's **devices** (most-recently-used first, never-used said outright, each with created / last used / expiry, a neutral badge for never-used-in-30d or expiring-within-14d, revoked and expired devices collapsed behind a disclosure), and keeps minting below them. Relative-plus-`title`-absolute timestamps come from one shared `timefmt-js` partial used by both that page and the shell's version history -- rendered with `html/template` like the index page, wrapping an iframe sandboxed WITHOUT `allow-same-origin` (#138, `frameSandboxPolicy`) on `GET /c/{id}/__raw/{frame token}/{rest...}`: the frame runs on an opaque origin, so the SHELL holds the canvas's one EventSource and relays reloads by `postMessage` (the framed HTML gets `assets/frame.js` instead of the EventSource script and answers each load with `ready`; a reload with no `ready` reloads the shell), and the frame token (`frames.go`: random, in-memory, read-only, one canvas, re-checked per request against the shell's session/user token/agent connection/account/current grants) authorizes the cookie-less frame's requests, with `Access-Control-Allow-Origin: *` and `Content-Security-Policy: sandbox` on every framed response; the bare `/c/{id}/__raw/` redirects to the shell; deeper paths serve raw and unsandboxed on the local daemon only -- on a hub, `handleCanvas` redirects a browser page navigation (`Sec-Fetch-Dest: document`) to an HTML deep path into the shell as `/c/{id}/?page=<sub-path>` (plus `&pq=<its query>`, a separate parameter so a `?` in a file name is never re-split; the shell frames that page; `?page=` is ignored on the local daemon) and serves every other deep-path response with the same `Content-Security-Policy: sandbox` plus `X-Content-Type-Options: nosniff`, and the hub shell sends `Content-Security-Policy: frame-src 'self'; object-src 'none'; base-uri 'none'`, so canvas script never runs on the hub's origin), `/api/*`, per-canvas favicon (agent-authored or generated from the canvas's icon), idle reaper, capability-token auth middleware (redirects a valid query token to a token-stripped URL), mDNS advertisement (opt-out via --no-mdns). Serve-time only (files on disk are never modified): an `index.md` directory-index is rendered via `goldmark`, and a bare HTML fragment (no `<!doctype`/`<html>`) is wrapped -- both in an embedded skeleton (`assets/skeleton.html`: CSS reset, `prefers-color-scheme` theming, viewport meta) before reload-script injection. A complete HTML document passes through unwrapped. Also implements **hub mode** (`NewHub`/`HubOptions`, `hubgate.go`, `handlers_push.go`): the same engine, plus `POST /api/push/<id>` (tar extraction into a staged-then-renamed canvas dir) and `withHubGate`, a gate that replaces `withAuth` in hub mode only. A valid admin push-token bearer authorizes ANY method (the machine-API credential, reads included), and a user token authorizes the machine API bounded to canvases its owner may write; claim, `/api/tokens*` (list/revoke only -- a session `POST /api/tokens` is 403; minting from the browser is `POST /tokens/mint`, an OIDC step-up whose IdP callback mints the token and renders the secret once on a COOP/frame-denied page, see `handlers_token_mint.go`), `/api/sessions*` + `/api/agent-connections*` (both session-ONLY -- a user token or the machine plane is refused), mutating a canvas's own `grants*`, `POST /api/canvases/{id}/copy` (authorized against the SOURCE canvas, for the shell's Duplicate), and `DELETE /api/canvases/{id}` (same CanWrite check, for the shell's Delete) additionally accept a browser session. A forwarded actor (admin bearer + verified `X-Scrim-Actor-*`) is additionally run through `admitAgentConn` before any read/write branch: `internal/agentconn` records the connection and refuses it once revoked (503 when that registry is unreadable -- fail closed). The BARE admin push token carries no actor headers and is untouched by every revocation, which keeps it the machine/recovery credential. An authenticated viewer denied a canvas read gets a `404`; a browser navigation gets it as the `not-shared` page (`handlers_not_shared.go`: who you are signed in as, the gallery, Switch account), rendered from the viewer's identity alone so it is byte-identical for a missing and an unshared canvas. A decoded session cookie only becomes claims when its session id is still live in the `session` registry (`sessionLive`), so a signed-out or remotely-revoked browser is anonymous on its very next request -- fail-closed on an unreadable registry, and never on the admin push token's path. Browser reads go to the OIDC session gate when OIDC is configured, and otherwise to a CIDR-allowlist match plus an optional read token (the browser gate) -- the two are exclusive, not layered. Hub mode also exposes a bearer-gated **machine API** for remote MCP clients (`scrim mcp --hub`): reuses `/api/canvases` + `/api/status`, plus `GET /api/canvases/{id}/files` (recursive `{path,size,modified_at}` listing, no content), `GET/PUT/PATCH /api/canvases/{id}/files/{path...}` (atomic temp+rename write, `safeJoin` traversal guard, 2 MiB cap; PUT accepts a `Content-Encoding: gzip` body and GET honors `Accept-Encoding: gzip`, inflated/deflated under the cap via `internal/gzipx`; PATCH = server-side exact-string edit via `internal/fileedit`, single or a transactional `edits` array, conflicts as 409), `POST /api/canvases/{id}/copy` (staged recursive copy via `internal/dircopy` + atomic swap, 409 unless `overwrite` snapshots the target first) and `GET/POST /api/canvases/{id}/snapshots` + `POST .../snapshots/{name}/revert` -- all hub-only routes, so the local daemon gains none of them. **Device login** (`handlers_cli_login.go`, `handlers_whoami.go`, #189): on an OIDC hub, `GET /cli/login` renders a confirmation page for `scrim login` (device name + loopback port), `POST /cli/login` (same-origin top-level navigation only, so another site's auto-submitted form cannot skip the confirmation page) starts an `oidc` fresh login whose callback (`completeCLILogin`) issues a ~60s single-use code bound to the PKCE challenge and the loopback `redirect_uri` (only `http://127.0.0.1:<port>/…` or `http://[::1]:<port>/…`; codes in memory, hashed, ≤256), and `POST /cli/token` (refuses any request with `Origin`/`Sec-Fetch-*`, so no page script can complete it) consumes the code on any attempt, checks verifier and redirect, and only then mints the device (owner email + `sub`) and returns its token in the body -- never in a URL. All three are gate-exempt by exact match. On any hub, `GET /api/whoami` describes the presenting bearer (device or admin) and `POST /api/logout` revokes the presenting device itself (no id, so never another device); both are bearer-plane only, ahead of an Open hub's CIDR read gate. A bearer-less write's `401` says to run `scrim login` (`writeNeedsLogin`). A hub also serves its own contract at `GET /api/openapi.yaml` (the hand-authored `api/openapi.yaml` spec, embedded via the root `api` package, gate-exempt so tooling can fetch it token-free). `hub.go` itself (no relation to hub *mode*) is the unrelated SSE client tracker. |
| `snapshot` | Canvas versioning: copy a canvas directory's current contents into a timestamped snapshot, list them, and revert a canvas back to one -- a pure filesystem operation against `config.Config.VersionsDir()`, independent of the daemon |
| `mdns` | Loopback-vs-LAN bind detection, and starting/stopping the `scrim.local` mDNS advertisement (`github.com/hashicorp/mdns`) |
| `logging` | Sole sanctioned logging surface for `server`, plus `config`'s startup permission hardening and `authentik`'s directory feeder (`CategoryConfig`/`CategoryDirectory`): category+error only (no request paths/canvas IDs/tokens ever logged), wraps `http.Server.ErrorLog`. `daemon` does not use it |
| `identity` | The hub's request-time authorization policy: the `Claims` a request carries and the pure `CanView`/`CanWrite` decisions over a canvas's stored owner+grants. No I/O and no IdP calls, so access decisions hold with the IdP unreachable. See [`docs/identity.md`](docs/identity.md) for the plane as a whole |
| `oidc` | Generic OIDC login for hub reads (`github.com/coreos/go-oidc/v3` + `golang.org/x/oauth2`): discovery-driven authorization-code flow with state/nonce/PKCE, the `/auth/login`/`callback`/`logout` routes, and a signed session cookie carrying an opaque **session id** the hub's `session` registry keys on (a cookie without one -- every cookie predating the registry -- decodes as invalid, so the upgrade signs everyone out once). Registration is fail-closed: `RegisterSession` runs BEFORE the cookie is set and an error aborts the login rather than minting a session nothing can revoke. Logout is **RP-initiated** (OIDC RP-Initiated Logout 1.0): it clears scrim's cookies, drops the registry record (`EndSession`, so a copied cookie dies too), then redirects to the issuer's **discovered** `end_session_endpoint` so the IdP session ends too -- clearing only the local cookie leaves the IdP's SSO cookie alive and the user is silently re-authenticated on the next request. The raw ID token is retained in its own signed cookie (never folded into the session cookie, whose 4KB budget a group-heavy token would blow -- browsers drop an oversized cookie silently) to serve as `id_token_hint`; `post_logout_redirect_uri` is omitted unless an operator configures one, since IdPs reject an unregistered value -- when it IS configured it points at `GET /logged-out` (`server/handlers_logged_out.go`), scrim's own signed-out landing page: gate-exempt by exact match, reads no session and renders no identity, and today the only page an anonymous visitor can reach. **Step-up re-authentication** (`stepup.go`): `BeginStepUp` parks a request server-side (in memory, keyed by a fresh state, bound to the starting session, single-use, 10 min, ≤4 per session) and redirects with `prompt=login` + `max_age=0`; the shared `/auth/callback` dispatches a pending step-up's state to `completeStepUp`, which additionally requires a top-level navigation (Fetch Metadata, fail-closed when absent), the same live session and subject, and an `auth_time` no earlier than the step-up's start, then hands over to `Config.OnStepUp` -- the hub mints the user token there. It never sets a cookie or touches the login session. **Fresh login** (`freshlogin.go`, `scrim login`'s browser half): `BeginFreshLogin` needs NO session -- it carries the flow (state, nonce, PKCE verifier, start time, a ≤1 KiB caller payload) in a short-lived signed cookie, not server memory, and redirects with `prompt=login` + `max_age=0`; `/auth/callback` dispatches a request carrying that cookie with a matching state to `completeFreshLogin`, which requires a top-level navigation and an `auth_time` no earlier than the flow start, upserts the account (disabled ⇒ 403), sets no session, and hands the verified profile to `Config.OnFreshLogin`. IdP-agnostic -- nothing provider-specific in the code. **A session's TTL is an IDLE window, not a fixed lifetime** (`--oidc-session-ttl`, default 7d): `RenewSession` re-signs the session cookie -- and slides the retained id-token cookie with it, so a long-lived session keeps its logout hint -- at the later expiry the hub's `session` registry computed, which `Config.SessionPolicy` (the one resolver both packages read) bounds by `--oidc-session-max-lifetime`, default 30d |
| `session` | The hub's server-side registry of browser sign-ins -- what makes an OIDC session listable on the devices page and **revocable before its cookie expires**. Whole-file JSON (`sessions.json`) under the meta dir, atomic temp+rename writes under a mutex, with the parsed records held IN MEMORY and written through on mutation (the revocation check runs on every authenticated browser request, so it must not read disk each time); `last_seen` is persisted only when the recorded value is >5min stale. **Expiry slides**: `Renew` is the gate's per-request "mark used" call and pushes a LIVE record's `ExpiresAt` out to now+idleTTL, clamped to `CreatedAt`+maxLifetime, under that same 5-minute throttle -- so neither the file nor a `Set-Cookie` lands per request, an expiry never shrinks or crosses the cap, and a revoked/lapsed record is a miss rather than something renewal resurrects (`Lookup` stays a pure, write-free read for the revocation check). Records the User-Agent string and the timestamps -- **never an IP address**. Expired records are pruned on startup and on every write. **Fails closed**: a registry file that exists but cannot be read or parsed makes every operation error, so the gate refuses session-authenticated requests -- but a MISSING file is an empty store, not a failure (that is a hub's first boot; inverting the two would lock everyone out permanently, and it has its own test). The admin push token never consults this store, which is what keeps it the recovery path |
| `agentconn` | The hub's registry of **agent connections**: the OAuth-authenticated MCP clients that reach a principal's canvases through `scrim mcp`'s forwarded-actor plane, which carry neither a session nor a user token and so appeared on no access list before it existed. One record per (IdP subject, OAuth client id) with first/last seen and a revocation instant; `Admit` is both the enforcement check and the recording write, throttled like `session`'s `LastSeen`. Whole-file JSON (`agent-connections.json`) under the meta dir, atomic temp+rename under a mutex, in-memory records -- `session`'s shape exactly, including the fail-closed rule (an unreadable/corrupt file errors every operation; a MISSING one is an empty store). Revocation is compared against the presented token's `iat`: a token issued AFTER it is admitted and clears it, which is how re-authorizing at the IdP restores access; a missing client id or `iat` (the HMAC plane) can never satisfy that exemption, so a revocation is never silently unenforceable. A revoked record is never pruned. The BARE admin push token carries no actor and never consults this store |
| `account` | The hub's **authoritative per-person account record**, keyed on the IdP `sub` (the decided owner key; email is a display/lookup attribute). Created at a person's first OIDC login and refreshed at every later one from the verified ID token (`oidc.Config.UpsertAccount`, fail-closed: an error aborts the login, a disabled account's login is a 403): email, `email_verified`, name and groups are REPLACED, never merged; `disabled` and `created_at` survive. `email_verified` never gates sign-in -- it gates only **email binding**: the first account to sign in with an address VERIFIED binds it (first-come, sticky across an email change), and `ResolveEmail` is how a pending email-targeted grant resolves to an account; an unverified address binds nothing. Enforcement does not read the bindings yet (CanView/CanWrite still match on email until the #192 migration). Carries the hub's own off switch: `PATCH /api/accounts/{sub}` `{"disabled":bool}` and `GET /api/accounts`, bare admin push token only; the gate's `admitAccount` refuses a disabled account's session (by sub), device (by the minting account's sub, which a session-minted device records as `device.Device.OwnerSubject`; a device with none -- admin-minted or pre-pinning -- by owner email, refused when its bound account OR any disabled account that ever asserted it (`seen_emails`) is disabled), and forwarded actor (by sub, falling back to email when the sub has no account) with 403, and re-enabling restores them; a disabled account's login is refused WITHOUT refreshing its record. Whole-file JSON (`accounts.json`) under the meta dir, in memory, write-through, atomic temp+rename, `session`/`agentconn`'s shape -- and their fail-closed rule: an unreadable/corrupt file (or one email bound to two accounts) errors every operation, is never overwritten, and makes the gate answer 503 for every account-bearing request; a MISSING file is an empty store. The bare admin push token never consults it. `principal` stays a separate, corrupt-tolerant autocomplete feeder |
| `device` | The hub's **device store** (it replaced `usertoken`): the credentials a person hands a CLI, agent, or MCP client, each a device OF that person that acts fully as them -- no per-device allowance or auto-share (#184); revocation from the Devices page is the control. One opaque token per device, SHA-256 hash only (the raw value is returned once at mint), new ones prefixed `scrim_dev_` (`TokenPrefix`) for secret scanners. Records owner email, the minting account's `sub` when a session minted it (`OwnerSubject`, passed by the step-up mint in `completeTokenMint`; admin-minted devices carry none), name, created, last-used, revoked. Expires 90 days after last use and in any case 365 days after creation (`DefaultIdleTTL`/`DefaultMaxLifetime`), derived from the timestamps, never stored. Storage is the SAME `tokens.json` the old `usertoken` store wrote, same record shape, so existing user tokens are devices unchanged (no re-mint); the dropped `auto_share`/`allowed_grant_targets` fields are ignored on load and vanish at the next write, and `POST /api/tokens` refuses a request that still sends them (400). In memory, write-through, atomic temp+rename, `session`'s shape: `Authenticate` reads memory only and persists `last_used` at most every 5 min. **Fails closed**: an unreadable/corrupt file errors every operation (so no mint can overwrite it) and the gate answers 503 to every non-admin bearer (`deviceStoreFailed`); a MISSING file is an empty store. The global admin push token deliberately does NOT live here |
| `credstore` | The CLI's per-hub login store (`scrim login`): one JSON file, `<os.UserConfigDir>/scrim/credentials.json` (`SCRIM_CREDENTIALS_FILE` overrides), one `Credential` (device token + what the hub said about it) per hub keyed by `NormalizeHubURL` (lowercased scheme/host, default port and trailing slash dropped). Refuses to read a file looser than 0600 (`config.RequireOwnerOnly`), writes temp+fsync+rename; only the default `scrim/` dir is hardened to 0700 -- a dir named via `SCRIM_CREDENTIALS_FILE` is created 0700 if missing and never chmodded. `CheckWritable` lets `scrim login` refuse before signing in. No OS keyring |
| `loginclient` | Client side of `scrim login`/`whoami`/`logout`: `Begin` listens on a random `127.0.0.1` (else `[::1]`) port and builds the `/cli/login` URL with an S256 PKCE challenge and state; `Wait` takes the state-checked loopback redirect and exchanges code + verifier at `/cli/token`; `Whoami`/`Logout` call `/api/whoami` and `/api/logout` with a device token (401 ⇒ `ErrUnauthorized`). Self-contained like `pushclient`: no `internal/server` import, never launches a browser, never stores anything |
| `principal` | Lazily-populated, display-only registry of the principals the hub has seen (logins, verified forwarded actors, grant targets), backing `GET /api/principals` autocomplete. Enforcement NEVER reads it |
| `authentik` | OPTIONAL read-only Authentik users/groups pull that enriches that same autocomplete, behind an in-memory TTL cache. Never persisted, never enforced; an unreachable Authentik degrades autocomplete and nothing else |
| `fileedit` | Exact-string file-edit semantics (occurrence counting, single vs `replace_all`, the edited-size cap) shared by the machine API's `PATCH` and the `edit_file` MCP tool, so the two can't drift. Pure leaf package; every error message is deliberately path-free |
| `gzipx` | Tiny gzip helper shared by the same two callers for the `Content-Encoding`/`gzip+base64` paths. Exists chiefly for `Inflate`'s decompression cap -- one gzip-bomb guard rather than one per inflate site |
| `dircopy` | Bounded recursive directory copy (regular files and directories only, byte + entry caps) behind `POST /api/canvases/{id}/copy`; any other entry type refuses the copy |
| `openurl` | Cross-platform "launch the default browser" (`open`/`xdg-open`/`rundll32 url.dll,FileProtocolHandler`) |
| `pushclient` | Client side of `scrim push`: packs a local canvas directory into an uncompressed tar archive, POSTs it to a hub's push endpoint (returning the canvas URL plus the owner and visibility the hub reported; `scrim push` keeps stdout to the URL line and reports ownership on stderr), and (via `Watch`) debounced-re-pushes on local changes. Self-contained -- does not import `internal/server`, and is imported only by `cli`'s push verb. |
| `mcpserver` | The `scrim mcp` server (`github.com/modelcontextprotocol/go-sdk`): exposes the CLI verbs as MCP tools over stdio (default) or streamable HTTP (`--http ADDR`, a **stateless** handler -- no `Mcp-Session-Id`, GET/DELETE 405 -- so it serves MCP 2026-07-28; binds 127.0.0.1; a non-loopback bind needs `--allow-lan` unless OAuth authenticates it — see below). Dual-mode via a `backend` interface: `localBackend` drives the local daemon + on-disk canvas dir (the SAME `daemon`/`apiclient`/`canvas`/`snapshot` primitives the CLI verbs use); `hubBackend` (`--hub URL`, push-token auth via `SCRIM_PUSH_TOKEN`/`--hub-token-file`, fail-closed) drives a remote hub's machine API over HTTP, with optional `--hub-public-url URL`/`SCRIM_HUB_PUBLIC_URL` as a link-only public base (`hubBackend.linkBase()`) for when the API endpoint isn't browser-reachable — it changes the URLs returned to callers, never where a request goes. `list_files` (recursive listing of paths, sizes, and modification times, no content), `read_file`/`write_file` (inline content, ~2 MiB cap, optional `gzip+base64` encoding for large/binary payloads), `edit_file` (server-side exact-string replacement, single or a transactional `edits` batch, shared semantics in `internal/fileedit` — token cost scales with the change, not the file) and `copy_canvas` (server-side duplication) are the remote-authoring primitives and exist in both modes; `share_canvas`/`list_grants` manage a canvas's view-only sharing grants (user/group/everyone/link; a link grant's secret is returned once); `path` is local-only (absent in hub mode). In hub mode `add`/`list`/`link`/`copy_canvas` build the returned canvas URL from `--hub-public-url` when set, else from the `--hub` value itself — so an in-cluster `--hub` (`http://scrim-hub:7788`) needs the public base set, or it yields links that don't resolve outside the cluster. On the streamable-HTTP transport, `scrim mcp` verifies HMAC-signed `X-Forwarded-User-*` identity headers from a **trusted gateway** (shared secret in `SCRIM_MCP_IDENTITY_HMAC_SECRET`; canonicalization/wire format isolated in `internal/mcpserver/identity.go` — the gateway is any reverse proxy that authenticates the end user and forwards a signed principal in that format) and re-emits the verified principal to the hub as `X-Scrim-Actor-*` on top of the admin bearer, so a canvas is attributed to the real user rather than the shared push token — unset secret ⇒ anonymous ⇒ admin attribution (fail-closed). Orthogonally, `--http` can become an RFC 9728 OAuth 2.0 protected resource (`--oauth-issuer`/`SCRIM_MCP_OAUTH_ISSUER` + `--oauth-audience`, reference AS Authentik; `internal/mcpserver/oauth.go`): unauthenticated protected-resource metadata at `/.well-known/oauth-protected-resource`, per-request bearer-JWT validation (signature/issuer/audience/expiry via the AS JWKS) on `/mcp`, and per-tool `scrim:read`/`scrim:write` scope enforcement (401/403 with `WWW-Authenticate`). It authenticates the CLIENT connection AND, on the same validated-JWT path, derives per-user attribution from the token's `sub`/`email`/`groups` **plus the OAuth client (`azp`, falling back to `client_id`) and the token's `iat`**, re-emitted to the hub as the same `X-Scrim-Actor-*` headers (`-Client-Id`/`-Token-Issued-At` for the latter two, set only when present -- the HMAC plane has no JWT and asserts neither, which `internal/agentconn` reads fail-closed) — the JWT-derived actor is authoritative (independently verified), so the forwarded-identity HMAC header-trust plane is only the fallback when OAuth is off; stdio stays auth-free. On that same validated-JWT path, a connection the process has not seen is **registered with the hub at connect rather than at first tool call** (`agentreg.go`): the hub records agent connections inside its own gate, so an OAuth client that had authorized but not yet called anything was on no list and could not be pre-emptively revoked. The gate therefore fires ONE background `GET /api/status` through the same `hubBackend` (identical bearer + actor headers), so `admitAgentConn` records it with no new endpoint. Fire-and-forget by construction -- its own goroutine, its own context, error discarded -- so a down/slow/erroring hub can never turn a valid token into a 401/503, and a failed registration is not retried (the first real tool call still records it, as before). Dedupe is a bounded in-process set (1024 entries, oldest-inserted evicted) keyed on (subject, client id, token `iat`) -- the `iat` is in the key so a re-authorized token can register again and clear a stale revocation. Inert outside hub-mode OAuth: local mode has no remote hub, and stdio/OAuth-off never run the gate. Safety invariants identical either way: `link` returns URLs as data (never a browser), nothing logs URLs/content/tokens, `push` is local + one-shot. |
| `cli` | Verb parsing/dispatch for `add`, `path`, `list`, `link`, `open`, `rm`, `snap`, `snaps`, `revert`, `status`, `stop`, `serve`, `hub`, `push`, `mcp`, `login`, `logout`, `whoami`; hub client verbs resolve their token in one place (`resolveHubToken`): explicit flag, then `SCRIM_PUSH_TOKEN`, then the stored login (`push`, and `mcp --hub` on stdio only -- never `--http`), warning on stderr when an explicit token shadows a stored login for the same hub; prints `?t=<token>`-qualified URLs (and, whenever the daemon is bound beyond loopback, both the `scrim.local` and plain `ip:port` forms -- the bind host is the whole condition, so `--no-mdns` still gets the `scrim.local` line). `hub`/`push` are the two verbs that deliberately don't use the shared `commonFlags` (their defaults -- data dir, host, port -- differ on purpose) and don't self-start/talk to a local daemon at all. |

**Version-skew restart.** `internal/daemon.Ensure` compares its own
`internal/version.Short()` against a healthy daemon's reported version on
every self-start check; a mismatch stops that daemon and starts a fresh one
transparently (canvases are untouched -- they live on disk, independent of
the daemon process). The comparison is skipped entirely when the CLI's own
version is the "dev" sentinel (unset `Version` and no VCS revision, e.g. a
binary built outside a git checkout) -- otherwise every unversioned dev
build would restart any real daemon it found on every single invocation.

Data flow: `main.go` dispatches a verb → `cli` either talks to a
running daemon over its local HTTP API or starts one (`daemon`) → the daemon
serves canvases and pushes SSE reloads on file changes (`server`, via
`fsnotify`) → a browser (human) or an agent (`add`/`path`) is the other end.

### Architecture decisions

- **No CGO**: the binary must be cross-compilable without a C toolchain.
- **Dependencies stay minimal**: Go stdlib + `fsnotify` + one mDNS library +
  `goldmark` (serve-time markdown rendering) + the MCP SDK
  (`github.com/modelcontextprotocol/go-sdk`, for `scrim mcp` only) +
  `github.com/coreos/go-oidc/v3` and `golang.org/x/oauth2` (hub OIDC login and
  the MCP OAuth protected-resource mode) +
  `golang.org/x/sys` (Windows-only, for the `config` package's ACL hardening —
  there is no stdlib equivalent and CGO is off the table) only — that is the
  whole `require` block in `go.mod`. Don't add a dependency without a real
  need.
- **Single binary, self-starting daemon**: no separate install/systemd step —
  the first verb that needs the daemon starts it if it isn't running.

### Hub

`scrim hub` is the same serving engine as `scrim serve`, run at its own data
directory (`~/.scrim-hub` by default) and port (`7788`), with
`server.HubOptions`/`withHubGate` replacing the default daemon's
capability-token auth: the admin push-token bearer authorizes the entire
machine API (writes AND reads -- it's read+write, not write-only, since `scrim
mcp --hub` reads canvas/file/snapshot content with it), and a **user token**
minted by a logged-in principal authorizes the same API bounded to canvases
its owner may write. Browser reads require an OIDC session when
`--oidc-issuer` is set, and otherwise a CIDR-allowlist match (loopback-only by
default) plus an optional read token -- the two are exclusive, not layered, and
`scrim hub` warns that `--allow`/`--read-token` are dead config under OIDC.
That split has a name: the hub runs in one of two **hub modes**
(`server.HubMode`, `hubmodes.go`) -- **Open** (no OIDC: CIDR + read-token reads,
the admin push token is the root write credential; any user token there is
minted with it) or **Accounts** (OIDC
sign-in, per-person ownership). The mode is derived from whether OIDC is
configured; `--mode`/`SCRIM_HUB_MODE` only pins it, and a contradiction refuses
to start. Mode-dependent rules key off `Server.HubMode()`, never re-derive it
from `oidcAuth`; it is also `hub_mode` in `/api/status` (absent on the local
daemon).
Bearer-less writes are rejected except on the session plane: canvas claim,
`/api/tokens*`, `/api/sessions*` (listing and signing out the viewer's own
browser sign-ins -- session-only), and mutating a canvas's own `grants*` accept
a browser session cookie -- except `POST /api/tokens`, which is admin-only. A person mints
through `POST /tokens/mint` instead: an OIDC step-up re-login (`prompt=login`, `auth_time`
checked) that mints inside its own callback -- defense in depth, so a page on the hub's origin
holding only the viewer's session could never mint a persistent credential. `scrim push <id>
--to URL [--token TOKEN]` (backed by `internal/pushclient`; the token falls back to the env, then to the stored `scrim login` for that hub) tars a local
canvas and POSTs it to a hub, which extracts it into a staged temp dir
(outside the servable canvases tree) and atomically swaps it into place --
one clean filesystem event, one SSE reload, never a partial-serve. A
`Dockerfile` at the repo root packages `scrim hub` as a container
(`gcr.io/distroless/static-debian12:nonroot`, `/data` volume);
`release.yml` publishes it multi-arch (amd64/arm64) to
`ghcr.io/jedwards1230/scrim` on every release (a `semver:*` label, or a merged PR with at least one non-dev-only changed file). The Kubernetes
deployment surface is the Helm chart at `deploy/charts/scrim` (see the
documentation map above) -- CI-gated by the `chart-lint` job and pushed to
`oci://ghcr.io/jedwards1230/charts` by the same release. The chart stays
generic: per-cluster values, secrets-manager resources, and GitOps wiring belong
to the consumer (secrets are referenced by name, with `extraObjects` as the
escape hatch). The hub itself must stay fully usable standalone, chart or no
chart.

**Hard invariant**: the default daemon path (`scrim add`/`serve`/...) gets
zero new behavior, dependencies, or HTTP surface from hub mode --
`server.New`'s `hubCfg` is always nil, the push route is only ever
registered when `NewHub` was used, and `withAuth` (not `withHubGate`, and
no CIDR check) still gates the default daemon exactly as before. Enforced
by `internal/server/hub_test.go`.

## Conventions

### Package organization

All business logic lives under `internal/`. `main.go` stays thin — it only
dispatches to `internal/cli`.

### Adding a new internal package

1. Create `internal/<name>/<name>.go`.
2. Export only the types and functions used by other packages.
3. Write a `<name>_test.go` alongside — table-driven tests preferred.

## Test Isolation

Never point a manual test, script, or e2e run at the real `~/.scrim` (or the
default port `7777`) on a dev machine -- that's a developer's actual running
daemon and live canvases. A `scrim stop` (or `--dir ~/.scrim`) run against it
kills real work, not a fixture. Always use an isolated `--dir`/`SCRIM_DIR`
(e.g. a fresh `t.TempDir()` in Go tests, or a `mktemp -d` in shell) and a
non-default port for anything that starts a daemon; match it in anything new.

How each suite does it: Go tests bind `Port: 0` (the kernel picks a free one)
or never listen at all. `scripts/e2e.sh` gives **every** scenario its own port
via `use_port`, which allocates from a per-run block (base derived from the
run's PID, `SCRIM_E2E_PORT_BASE` to override) and exports it as `SCRIM_PORT`
for that scenario's verbs; `hub`/`push`, which don't take `commonFlags`, call
`alloc_port` and pass `--port` explicitly. None of it touches 7777 -- scenario 1
asserts that directly against the daemon's own state file, so the property is
tested rather than merely intended. New scenarios must call `use_port`, not
inherit a port from an earlier one.

Concurrent runs are *usually* safe, not guaranteed: the per-run block offset is
PID-derived, so two suites can land on the same block (~1/119) and collide. The
allocator narrows the race rather than closing it. A collision fails loudly
(exit 1) and can never produce a false green. Note that **exporting**
`SCRIM_E2E_PORT_BASE` collapses every run in that shell onto one block, which
makes collision certain rather than unlikely -- set it per-invocation if you set
it at all.

## Build Variables

Version info (`Version`, `Commit`, `Date`) is injected into `internal/version`
via `-ldflags` at build time. `make build` handles this automatically. Use
`internal/version.Short()` / `version.Info()` — never hardcode a version
string.
