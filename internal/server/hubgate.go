package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/principal"
)

// pushAuthHeader is the header any bearer credential arrives in, as a standard
// "Bearer <token>" value: the hub's admin push token or a user token (see
// resolveClaims). Despite the name it is neither push-specific nor
// write-specific -- the admin push token authorizes machine-plane reads
// through this same header.
const pushAuthHeader = "Authorization"

// bearerPrefix is the value prefix pushAuthHeader must carry before the
// token itself.
const bearerPrefix = "Bearer "

// withHubGate replaces withAuth in hub mode (see routes.go): it gates
// writes (any method other than GET/HEAD -- POST and PUT /api/push, POST /api/stop,
// POST/DELETE under /api/canvases, PUT/PATCH on a canvas's files, POST/DELETE
// under /api/tokens) behind one of four credentials, and reads (GET/HEAD --
// the index, /c/..., SSE, favicon, /api/status) behind EITHER the OIDC session
// gate (when OIDC is configured) OR, otherwise, a CIDR allowlist check first
// and then, if configured, the hub's separate read token via checkToken (the
// same logic withAuth uses for the default daemon, just against a different
// expected token).
//
// The four write credentials are: the admin push token, a superuser bypass
// taken before any per-target check; the attestor, which writes as the person
// its X-Scrim-Actor-* headers name and is never admin (resolveClaims branch
// 1a); a user bearer token acting as its owner; and a browser
// session. serveWrite dispatches by PATH before credential, so the bound each
// one carries varies: transfer and the operator migration are the bare admin
// push token's alone (every other credential gets 403); /api/tokens* lists and
// revokes for a session only (a user token or the machine plane gets 403),
// while POST /api/tokens mints for the admin push token only, and only on an
// Open hub -- a session mints by starting the OIDC step-up at /tokens/mint,
// also session-only; grant mutation, canvas duplication, and whole-canvas
// deletion each need a session that OWNS the canvas; and every other write
// needs a bearer, bounded by userTokenMayWrite.
//
// On an Accounts hub the admin push token is recovery-only (#192): it reads,
// fixes, transfers and migrates, but creates nothing -- no canvas, no device
// (recoveryOnlyRefusal) -- and neither does a credential that would record
// what it creates as admin-owned. A canvas or a device belongs to the person
// who makes it.
//
// On every hub the admin push token speaks for no person: carrying any
// X-Scrim-Actor-* header it is refused outright (#215). Only the public routes
// exempted first below still answer it, as they answer anyone.
//
// OIDC vs CIDR is deliberately exclusive, not layered: when OIDC is on it is
// the whole read gate -- a valid session cookie is required and the CIDR/
// read-token path is not consulted, since OIDC proves identity regardless of
// the caller's network position (a self-hosted hub reached over the LAN, over
// Tailscale, or through a proxy all authenticate the same way). With no OIDC
// config the hub behaves EXACTLY as before -- this is the fail-closed,
// opt-in contract from issue #32.
//
// Whichever of those four a write presents, it is never LAYERED with the read
// gate: a write is deliberately not additionally CIDR- or OIDC-checked, since
// a legitimate push client is a machine holding a token, commonly outside any
// human read allowlist (e.g. a developer's laptop pushing to a self-hosted hub it
// isn't itself permitted to browse from).
func (s *Server) withHubGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Nothing on the hub may be framed unless its handler says so
		// (allowFraming), so a new page is covered without remembering to be.
		// The frame route is lifted here, so that a dead token's 404 is too.
		if _, _, framed := framePathParts(r.URL.Path); !framed {
			w.Header().Set("X-Frame-Options", "DENY")
		}

		// Every canvas storage response is inert data -- including the
		// gate's own refusals below, not only what the handlers write.
		if _, _, _, ok := storagePathOf(r.URL.Path); ok || isCommentPath(r.URL.Path) || r.URL.Path == inboxPath {
			storageHeaders(w)
		}

		// The OpenAPI spec is public (committed in the repo, carries no canvas
		// content) and must be fetchable by a non-browser OpenAPI tool without a
		// session or token -- exempt it from the gate entirely, regardless of
		// OIDC. Exact match only (same rationale as isAuthPath below): a prefix
		// would exempt paths it must not.
		if r.URL.Path == openAPISpecPath {
			next.ServeHTTP(w, r)
			return
		}

		// The liveness/readiness probe is public and reveals nothing (200, no
		// body) -- exempt it by EXACT match (same rationale as the spec and
		// isAuthPath below) so an orchestrator probe with no cookie/token/CIDR
		// membership isn't answered with the 401 the OIDC read gate would give
		// it. A prefix would exempt paths it must not (#47).
		if r.URL.Path == healthzPath {
			next.ServeHTTP(w, r)
			return
		}
		// The readiness probe likewise: it names an unreadable store by file
		// name and reveals nothing else (handlers_readyz.go).
		if r.URL.Path == readyzPath {
			next.ServeHTTP(w, r)
			return
		}

		// The markdown editor's page (editor.go) is a public asset too, and is
		// asked for by a sandboxed frame, which carries no cookie. Exact match,
		// and only where it is registered.
		if s.oidcAuth != nil && isEditorPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		// The OIDC login routes must be reachable by an unauthenticated
		// browser -- gating them would make logging in impossible. They are
		// registered only when oidcAuth is set (see routes.go), so this
		// exemption is inert for a non-OIDC hub. Match the exact three paths
		// rather than an "/auth/" prefix: a prefix would exempt any
		// /auth/-prefixed request (including "/auth/../c/secret" before the
		// mux cleans it), and there is no reason to exempt anything but the
		// real login endpoints.
		if s.oidcAuth != nil && isAuthPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		// `scrim login`'s routes (handlers_cli_login.go) are reached before any
		// credential exists: a browser that may have no session, and a CLI that
		// is about to get its first token. Each authenticates on its own terms
		// (a fresh IdP login; a single-use code plus PKCE verifier). Exact
		// matches, OIDC only, where the routes are registered.
		if s.oidcAuth != nil && isCLILoginPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		// The post-logout landing page must be reachable by someone whose
		// session was just destroyed -- that is the only state it is ever seen
		// in. Gating it would bounce them into the login flow, which is exactly
		// the "logout appears not to have worked" outcome the page exists to
		// avoid. It renders no identity and reads no session, so serving it
		// anonymously discloses nothing. Exact match, and guarded on oidcAuth
		// so it is inert on a hub with no OIDC (where the route is not
		// registered at all).
		if s.oidcAuth != nil && r.URL.Path == loggedOutPath {
			next.ServeHTTP(w, r)
			return
		}

		// The admin push token speaks for no person (#215): with ANY
		// X-Scrim-Actor-* header it is refused outright, on both hub modes and
		// whatever the headers say. Forwarding an actor is the attestor's job.
		// Only the BARE admin bearer is the machine/recovery credential.
		if s.hasValidPushToken(r) && hasActorHeaders(r) {
			http.Error(w, adminActorRefusal, http.StatusForbidden)
			return
		}

		// The attestor credential (#190) has exactly one power: to say "this
		// request is on behalf of the person in these actor headers". Without a
		// complete actor -- subject AND email -- it asserts nobody, so it is
		// refused outright: never admin (it has no bare form, unlike the push
		// token) and never anonymous (it must not quietly read a CIDR- or
		// read-token-gated hub as a bystander). Both refusals run before the
		// frame branch, so no path -- frame paths included -- serves them.
		if s.hasValidAttestor(r) && !completeForwardedActor(r) {
			http.Error(w, "forbidden: the attestor credential acts only for a forwarded actor with a subject and an email", http.StatusForbidden)
			return
		}

		// The shell's sandboxed canvas frame (#138). Its requests come from an
		// opaque origin with no cookie, so the frame token in the path is the
		// credential -- token-only, never a fall-through to the session or
		// bearer branches below. frameAccess re-checks, per request, the
		// credential the shell was loaded with (session liveness, user-token
		// and agent-connection revocation, the canvas's current grants), so the token is never
		// broader than the shell request that minted it. Without OIDC the CIDR
		// allowlist still applies first: it is the non-OIDC hub's whole read
		// boundary, and a frame token must not route around it.
		if id, tok, ok := framePathParts(r.URL.Path); ok {
			if s.oidcAuth == nil {
				ip, err := clientIP(r)
				if err != nil || !ipAllowed(ip, s.hubCfg.allowedNets) {
					http.Error(w, "forbidden: client is not in the allowed range", http.StatusForbidden)
					return
				}
			}
			s.serveFrameRead(w, r, next, id, tok)
			return
		}

		// A device bearer cannot be checked while the device store is in its
		// fail-closed state (an unreadable or corrupt file): answer 503 rather
		// than let the request fall through as anonymous or onto a session
		// cookie it also carries. The bare admin push token never consults the
		// store and is unaffected -- it is the recovery path -- and neither does
		// the attestor, whose actor is checked by the account and agent
		// registries, not the device store.
		if s.deviceStoreFailed(r) {
			http.Error(w, "service unavailable: device store unreadable", http.StatusServiceUnavailable)
			return
		}

		// Resolve the request's identity ONCE and stash it (plus the resolving
		// user token, if any) in the context so every downstream handler
		// (gallery/list filtering, owner attribution, the frame binding) reads the same
		// claims without re-deriving them.
		c, tok, sess := s.resolveClaims(r)
		ctx := withClaims(r.Context(), c)
		if tok != nil {
			ctx = withDevice(ctx, tok)
		}
		if sess != nil {
			ctx = withSessionID(ctx, sess.ID)
		}
		r = r.WithContext(ctx)

		// A disabled account is refused whatever credential it presents --
		// session, user token, or forwarded actor -- and BEFORE its session is
		// renewed, so a disabled session never slides forward. Re-enabling
		// restores access on the next request: nothing is deleted.
		if !s.admitAccount(w, r, c, tok, sess) {
			return
		}

		// On an Accounts hub a device or forwarded actor that acts as no
		// account is refused, saying what to do (#208).
		if !s.admitAccountless(w, r, c, tok) {
			return
		}

		// A browser session that just authenticated slides forward: its idle
		// deadline is pushed out and its cookie re-issued to match. This lives
		// here, not in resolveClaims, for one reason -- resolveClaims takes
		// only the request, and re-issuing a cookie needs the writer. Keeping
		// it here also keeps resolveClaims a pure identity decision, with the
		// one mutation the gate performs in the gate. It runs before any
		// read/write branch so a session is kept alive by whatever the
		// request turns out to be, including one the authorization check
		// later refuses. Sessions only: the admin push token resolves in
		// branch 1 and never reaches here (sess is nil), and the user-token
		// and forwarded-actor planes are renewed by nothing.
		if sess != nil {
			s.renewSession(w, r, *sess)
		}

		// A forwarded actor is an AGENT CONNECTION, and a
		// principal may cut one off from the devices page. Enforced here, before
		// any read or write branch, so a revoked agent is blocked on its very
		// next request whatever it asks for. The admin push token resolves to
		// Admin:true and never reaches this check.
		if !s.admitAgentConn(w, r, c, tok) {
			return
		}
		// Only now is the actor somebody this hub admits.
		if s.agentActorOf(r, c, tok) != nil {
			s.observeForwardedActor(c)
		}

		// Agent discovery is account metadata, not a way to use a browser's
		// tool grants. Neither anonymous requests nor the recovery token are
		// agents acting for a known account.
		if r.URL.Path == connectedServersPath {
			w.Header().Set("Cache-Control", "no-store")
			if s.tools == nil {
				http.NotFound(w, r)
				return
			}
			if c.Admin || c.Account == "" || sess != nil || tok == nil && s.agentActorOf(r, c, tok) == nil {
				http.Error(w, "forbidden: an account's agent credential is required", http.StatusForbidden)
				return
			}
			c.Subject = c.Account
			next.ServeHTTP(w, r.WithContext(withClaims(r.Context(), c)))
			return
		}

		// A person's tool connections, and what a page reads through them, are for
		// their own browser session, reads and writes alike. Decided before the admin bypass below, since the
		// admin push token is refused too.
		if s.tools != nil && (isToolConnPath(r.URL.Path) || isPageToolPath(r.URL.Path)) {
			if s.admitToolConn(w, r, c, sess) {
				next.ServeHTTP(w, r)
			}
			return
		}

		// On an Accounts hub the admin push token creates nothing, and neither
		// does a credential that would record what it creates as admin-owned
		// (recoveryOnly). Refused
		// here, before any handler runs, so a refused push never uploads; the
		// creating handlers decide again under the canvas lock
		// (refuseRecoveryCreate).
		if s.recoveryOnly(r, c, tok) {
			if msg, refused := s.recoveryOnlyRefusal(r); refused {
				writeNeedsLogin(w, http.StatusForbidden, msg)
				return
			}
		}

		// The admin push token is the machine/bootstrap credential: it
		// authorizes ANY method, reads included, and is a visibility superuser
		// (see identity.Claims.Can). It is distinct from the browser read gate
		// (OIDC / CIDR / read-token) below. A forwarded actor is Admin=false
		// (resolveClaims branch 1a), so it does NOT hit this bypass: it is
		// authorized as the actor -- writes via serveWrite's machine-plane
		// branch, reads via serveOIDCRead.
		if c.Admin {
			next.ServeHTTP(w, r)
			return
		}

		// whoami and self-logout describe or revoke the presenting bearer, so
		// they are bearer-plane routes on either hub mode: a device token is
		// answered here, before the Open hub's CIDR read gate (which never
		// looks at a bearer) could refuse a laptop outside the allowlist, and
		// before the write rules (which have no branch for a device acting on
		// itself). The admin push token was served just above.
		if isBearerSelfPath(r) {
			if tok != nil {
				next.ServeHTTP(w, r)
				return
			}
			writeJSONError(w, http.StatusUnauthorized, "a device token is required; "+loginHint)
			return
		}

		// Writes (any method other than GET/HEAD). A page sending what it
		// measured changes no canvas: whoever may read the hub's pages may send
		// it, from one of those pages (see handleBrowserTelemetry).
		measured := s.telemetry.Browser() && r.Method == http.MethodPost && r.URL.Path == telemetryPath && s.sameOrigin(r)
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !measured {
			s.serveWrite(w, r, next, c, tok)
			return
		}

		// The session plane is an account action for reads exactly as for
		// writes: listing browser sign-ins, agent connections or tokens is
		// refused to a user token and to the machine plane (the attestor
		// with an actor), as serveWrite refuses revoking them.
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			if !s.admitSessionPlaneRead(w, r, c, tok) {
				return
			}
		}

		// Reads. OIDC, when configured, makes the hub private by default:
		// visibility is decided from the canvas's owner+grants and the request's
		// claims, never the caller's network position.
		if s.oidcAuth != nil {
			s.serveOIDCRead(w, r, next, c)
			return
		}

		// No OIDC: the hub keeps its exact legacy read gate -- a CIDR allowlist
		// match plus, if configured, a separate read token. There is no
		// per-canvas visibility here (no identity to enforce against); the CIDR
		// gate is the whole read security, as it was before #49.
		ip, err := clientIP(r)
		if err != nil || !ipAllowed(ip, s.hubCfg.allowedNets) {
			http.Error(w, "forbidden: client is not in the allowed range", http.StatusForbidden)
			return
		}
		if s.hubCfg.readToken == "" {
			next.ServeHTTP(w, r)
			return
		}
		checkToken(w, r, next, s.hubCfg.readToken, s.hubCfg.secureCookies)
	})
}

// Forwarded actor attribution headers. scrim-mcp derives the caller from a
// validated OAuth JWT and sends the verified principal to the hub as these
// headers, on top of its hub bearer (see internal/mcpserver's backend_hub.go).
// The hub trusts them ONLY when they ride the attestor (resolveClaims branch
// 1a). It refuses them on the admin push token (#215), and ignores them on any
// other request, so a spoofed header on a tokenless (or session/user-token)
// request buys nothing.
//
// Two-sided defense: this bearer trust rule is one half. The other is a
// network policy pinning the hub's machine-API ingress to scrim-mcp, so only
// the trusted attributor can even present these headers. Neither alone suffices
// -- together they bound actor attribution to "scrim-mcp, holding the
// attestor, on the allowed network path".
const (
	actorHeaderID     = "X-Scrim-Actor-Id"
	actorHeaderEmail  = "X-Scrim-Actor-Email"
	actorHeaderGroups = "X-Scrim-Actor-Groups"
	// The OAuth client the token was minted for. It names an agent connection;
	// it is absent when the token names no client, and such a caller keys on
	// the principal's client-less row in agentconn.
	actorHeaderClientID = "X-Scrim-Actor-Client-Id"
	// The issuer (`iss`) of the token: which identity provider the actor id
	// belongs to (see attestedAccount).
	actorHeaderIssuer = "X-Scrim-Actor-Issuer"

	// actorHeaderPrefix is what every header above starts with, in canonical
	// form.
	actorHeaderPrefix = "X-Scrim-Actor-"
)

// hasActorHeaders reports whether r carries any X-Scrim-Actor-* header at all:
// one present with an empty value counts, and so does one this hub does not
// know, since either way the sender means to speak for someone.
func hasActorHeaders(r *http.Request) bool {
	for h := range r.Header {
		if strings.HasPrefix(h, actorHeaderPrefix) {
			return true
		}
	}
	return false
}

// completeForwardedActor reports whether r names a usable actor: a non-blank
// subject AND a non-blank email that is not the admin owner string. It is the
// only shape the attestor credential is ever honored with: an actor with no
// email can own nothing and match no grant, and one with no subject is an
// agent connection that can never be recorded or revoked.
//
// "admin" is what ownerOrAdmin calls a legacy canvas's owner, and an Open hub
// matches an owner against the caller's email, so an actor asserting that email
// would read, write and delete every admin-owned canvas. No person has that
// address, so it is refused like a missing email.
func completeForwardedActor(r *http.Request) bool {
	email := strings.TrimSpace(r.Header.Get(actorHeaderEmail))
	return email != "" && !isAdminOwner(email) &&
		strings.TrimSpace(r.Header.Get(actorHeaderID)) != ""
}

// forwardedActorClaims builds the claims a forwarded actor's headers name,
// trimmed exactly as completeForwardedActor checks them, so the identity it
// produces is the one that check approved. Its callers have already
// established that r rides the attestor and names a complete actor.
func forwardedActorClaims(r *http.Request) identity.Claims {
	return identity.Claims{
		Subject: strings.TrimSpace(r.Header.Get(actorHeaderID)),
		Email:   strings.TrimSpace(r.Header.Get(actorHeaderEmail)),
		Groups:  splitActorGroups(r.Header.Get(actorHeaderGroups)),
	}
}

// resolveClaims determines the identity a hub request carries, in precedence
// order, returning the resolving user token too (nil unless a user bearer token
// matched) and the browser session that resolved it (nil unless branch 3
// matched -- the caller renews that session, which needs a ResponseWriter this
// function deliberately does not take). It never calls out to the IdP -- it
// reads the presented credential only, and has no side effects.
//
// On an Accounts hub each person's claims carry the account the credential
// acts as (withAccount), which is all ownership and user grants match
// (identity.Claims.Is). A device or forwarded actor that acts as no account is
// refused by the gate (admitAccountless); a browser session whose subject has
// no account record is anonymous.
func (s *Server) resolveClaims(r *http.Request) (identity.Claims, *device.Device, *oidc.Session) {
	// 1. The global admin push token: the machine/bootstrap credential.
	if s.hasValidPushToken(r) {
		// Actor headers on it never become Admin, nor the actor. withHubGate
		// refuses such a request before it gets here; this keeps resolveClaims
		// fail-closed on its own (anonymous, not superuser) all the same.
		if hasActorHeaders(r) {
			return identity.Claims{}, nil, nil
		}
		return identity.Claims{Admin: true}, nil, nil
	}

	// 1a. The attestor: scrim-mcp speaking for the person in the actor headers.
	// It is never Admin, in any shape. A complete actor becomes that person's
	// claims; anything less resolves anonymous (withHubGate has already
	// refused it -- this keeps resolveClaims fail-closed on its own).
	if s.hasValidAttestor(r) {
		if !completeForwardedActor(r) {
			return identity.Claims{}, nil, nil
		}
		fc := forwardedActorClaims(r)
		c := s.withAccount(fc, s.attestedAccount(r, fc.Subject))
		return c, nil, nil
	}

	// 2. A live device token acts AS its owner. Looked up ABOVE the session
	// check so a machine client presenting a device token is attributed to
	// that device's owner, not to any session cookie it also happens to carry.
	// A store in its fail-closed state matches nothing here (withHubGate has
	// already answered such a request 503, see deviceStoreFailed).
	if raw, ok := bearerToken(r); ok && s.devices != nil {
		if d, ok, err := s.devices.Authenticate(raw); err == nil && ok {
			return s.withAccount(identity.Claims{Email: d.OwnerEmail}, s.deviceAccount(d)), &d, nil
		}
	}

	// 3. A valid OIDC session cookie whose id is still live in the server-side
	// session registry. The cookie proves the login happened; the registry is
	// what makes that login revocable before the cookie expires (a signed-out
	// device, or one signed out remotely from the devices page, has no record
	// left and authenticates nothing).
	if s.oidcAuth != nil {
		if sess, ok := s.oidcAuth.SessionFromRequest(r); ok && s.sessionLive(sess.ID) {
			if s.sessionHasNoAccount(sess.Subject) {
				return identity.Claims{}, nil, nil
			}
			return s.withAccount(identity.Claims{
				Subject: sess.Subject,
				Email:   sess.Email,
				Name:    sess.Name,
				Groups:  s.sessionGroups(sess),
			}, sess.Subject), nil, &sess
		}
	}

	// 4. Anonymous.
	return identity.Claims{}, nil, nil
}

// sessionGroups returns a browser session's groups: the ones in its cookie, or
// the account record's when they were too long for one. No record means none.
// A store that cannot be read also gives none, but admitAccount then answers the
// request 503, and logBrokenStores logs why.
func (s *Server) sessionGroups(sess oidc.Session) []string {
	if !sess.GroupsOmitted || s.accounts == nil {
		return sess.Groups
	}
	rec, ok, err := s.accounts.Lookup(sess.Subject)
	if err != nil || !ok {
		return nil
	}
	return rec.Groups
}

// sessionHasNoAccount reports whether, on an Accounts hub, a browser session's
// subject has no account record -- the record was lost, or the session
// predates the store. Such a session is anonymous: signing in again creates the
// account. A store that cannot be read is not "no account": the session stays
// authenticated, and admitAccount answers it 503.
func (s *Server) sessionHasNoAccount(subject string) bool {
	if s.HubMode() != HubModeAccounts || s.accounts == nil {
		return false
	}
	_, ok, err := s.accounts.Lookup(subject)
	return err == nil && !ok
}

// deviceStoreFailed reports whether r presents a bearer that is neither the
// admin push token nor the attestor while the device store is in its
// fail-closed state -- a device token the hub cannot currently check.
func (s *Server) deviceStoreFailed(r *http.Request) bool {
	if s.devices == nil || s.devices.Err() == nil {
		return false
	}
	_, ok := bearerToken(r)
	return ok && !s.hasValidPushToken(r) && !s.hasValidAttestor(r)
}

// renewSession slides a just-authenticated browser session forward: the
// registry record's idle deadline moves out to now+idleTTL (clamped to the
// absolute cap), and when that actually moves the cookie is re-issued to
// match, so the cookie's own signed expiry never becomes the binding
// constraint on a session the registry considers live.
//
// Both halves are governed by the SAME throttle inside session.Renew
// (TouchInterval): inside that window there is no registry write and no
// Set-Cookie, which is what keeps this off the per-request cost of an
// authenticated browsing session.
//
// It is best-effort. The request has already authenticated -- Lookup said the
// session is live -- so a registry write that fails, or a store that has
// since gone fail-closed, must not turn a good request into an error; the
// session simply isn't extended this time. And Renew cannot resurrect: a
// record that expired or was revoked between Lookup and here is a miss, and
// nothing is written or re-issued.
func (s *Server) renewSession(w http.ResponseWriter, r *http.Request, sess oidc.Session) {
	if s.sessions == nil || s.oidcAuth == nil {
		return
	}
	rec, extended, err := s.sessions.Renew(sess.ID)
	if err != nil || !extended {
		return
	}
	s.oidcAuth.RenewSession(w, r, sess, rec.ExpiresAt)
	s.keepToolKey(w, r, sess.ID, rec.ExpiresAt)
}

// sessionLive reports whether id names a live (unrevoked, unexpired) sign-in in
// the hub's session registry. It is FAIL-CLOSED in both directions a caller
// might get wrong:
//
//   - a registry that could not be read or parsed (a corrupt file, not a
//     missing one -- see internal/session) makes every session-authenticated
//     request anonymous, rather than falling back to trusting the cookie alone
//     and silently un-revoking every session someone had signed out;
//   - a nil store (which OIDC is never configured without) is likewise a "no".
//
// The lookup is an in-memory map read, so it costs nothing per request; the
// store persists a LastSeen bump only when the recorded one has gone stale.
//
// Nothing here is on the admin push token's path: that credential resolves in
// branch 1 of resolveClaims and never reaches this function, which is what
// keeps it usable as the recovery path when the registry itself is broken.
func (s *Server) sessionLive(id string) bool {
	if s.sessions == nil {
		return false
	}
	_, ok, err := s.sessions.Lookup(id)
	return err == nil && ok
}

// admitAgentConn enforces (and records) agent connections on the
// forwarded-actor path, and ONLY there. It reports whether the request may
// proceed, having already written the response when it may not.
//
// The path is identified exactly as serveWrite identifies its machine actor: an
// authenticated caller presenting the attestor -- i.e. scrim mcp asserting a
// verified actor. Three callers are deliberately untouched by every revocation
// in the registry:
//
//   - the admin push token, which resolves to Admin:true and is the
//     machine/recovery credential;
//   - a user-token bearer, which is revoked from the tokens list instead;
//   - a browser session, which is revoked from the sessions list instead.
//
// A registry that cannot be read answers 503 rather than admitting the call:
// "we can't tell whether this agent was cut off" must not resolve to "let it
// in". That is the same fail-closed rule internal/session applies, and the
// admin token remains the way out of it.
func (s *Server) admitAgentConn(w http.ResponseWriter, r *http.Request, c identity.Claims, tok *device.Device) bool {
	a := s.agentActorOf(r, c, tok)
	if a == nil {
		return true
	}
	ok, err := s.admitAgent(*a)
	if err != nil {
		http.Error(w, "service unavailable: agent connection registry unreadable", http.StatusServiceUnavailable)
		return false
	}
	if !ok {
		// 403, not 404: the caller is an authenticated agent acting for a known
		// principal, and being told its access was revoked leaks nothing --
		// it is exactly what the principal chose to tell it.
		http.Error(w, "forbidden: this agent connection was revoked", http.StatusForbidden)
		return false
	}
	return true
}

// admitAccount enforces the hub-side account off switch (internal/account). It
// reports whether the request may proceed, having already written the response
// when it may not.
//
// On an Accounts hub a credential belongs to the account it acts as
// (identity.Claims.Account): a browser session's, a device's (deviceAccount)
// or an attested forwarded actor's. That account being disabled refuses it,
// and nothing else does: no address decides access there, so none decides the
// switch either.
//
// So on an Accounts hub a forwarded actor is decided by its account alone;
// the email it asserts is display only and is not consulted.
//
// Only on an Open hub, which records no accounts of its own (any record there
// predates a switch from Accounts), does the rule that held before enforcement
// moved onto the account still apply:
//
//   - a forwarded actor: its subject
//     when it has an account, AND its email through account.Store.EmailDisabled,
//     either one refusing -- the headers are asserted, not verified;
//   - a user token: the minting account's subject (Token.OwnerSubject), or --
//     for a token with none -- its owner email, through
//     account.Store.EmailDisabled.
//
// The BARE admin push token (Admin) and an anonymous caller carry no account
// and are untouched. A store in its fail-closed state answers 503 for every
// account-bearing request: "we can't tell whether this person was disabled"
// must not resolve to "let them in", and the bare admin token remains the way
// out of it.
func (s *Server) admitAccount(w http.ResponseWriter, r *http.Request, c identity.Claims, tok *device.Device, sess *oidc.Session) bool {
	forwarded := sess == nil && tok == nil && s.hasValidAttestor(r)
	disabled, err := s.accountDisabled(c, tok, sess != nil, forwarded)
	if err != nil {
		http.Error(w, "service unavailable: account registry unreadable", http.StatusServiceUnavailable)
		return false
	}
	if disabled {
		// 403, not 401: the credential is valid and signing in again changes
		// nothing; only an admin re-enabling the account does.
		http.Error(w, "forbidden: this account is disabled", http.StatusForbidden)
		return false
	}
	return true
}

// accountDisabled is admitAccount's decision without the response: whether the
// account behind an already-resolved credential is disabled. c is the
// credential's claims; tok is the user token it is, if any; session marks a
// browser session (whose claims carry its IdP subject); forwarded marks the
// forwarded-actor plane. It is shared with frameAccess, which re-checks the
// credential a shell was loaded with on every framed request, so the gate and
// the frame can't disagree about who is switched off. An error is the store's
// fail-closed state; callers treat it as a refusal.
func (s *Server) accountDisabled(c identity.Claims, tok *device.Device, session, forwarded bool) (bool, error) {
	if s.accounts == nil || c.Admin || (!c.Authenticated() && tok == nil) {
		return false, nil
	}
	if s.HubMode() == HubModeAccounts {
		if err := s.accounts.Err(); err != nil {
			return false, err
		}
		if c.Account == "" {
			// Acts as no account: refused by admitAccountless (or, a session,
			// resolved anonymous), not by the switch.
			return false, nil
		}
		return s.accounts.SubjectDisabled(c.Account)
	}
	switch {
	case session:
		return s.accounts.SubjectDisabled(c.Subject)
	case tok != nil && tok.OwnerSubject != "":
		return s.accounts.SubjectDisabled(tok.OwnerSubject)
	case tok != nil:
		return s.accounts.EmailDisabled(tok.OwnerEmail)
	case forwarded:
		// The actor headers are asserted by the attestor's holder,
		// not verified here, so the subject and the email are checked
		// independently: either one naming a disabled account refuses.
		_, known, err := s.accounts.Lookup(c.Subject)
		if err != nil {
			return false, err
		}
		if known {
			if off, err := s.accounts.SubjectDisabled(c.Subject); err != nil || off {
				return off, err
			}
		}
		return s.accounts.EmailDisabled(c.Email)
	}
	return false, nil
}

// adminActorRefusal is the 403 every hub gives the admin push token when it
// carries X-Scrim-Actor-* headers (#215).
const adminActorRefusal = "forbidden: the admin push token speaks for no person, so it is refused with X-Scrim-Actor-* headers; " +
	"a forwarded actor must arrive with the attestor credential (scrim mcp --hub-attestor-file; mcp.hubCredential: attestor in the Helm chart)"

// The 403s an Accounts hub gives a credential that names a person but acts
// as no account (admitAccountless). A device refusal also carries the
// `scrim login` hint (writeNeedsLogin).
const (
	adminDeviceRefusal = "forbidden: this device was minted for admin, which is no person; " +
		"on an Accounts hub a device acts as the signed-in person it belongs to"
	accountlessDeviceRefusal = "forbidden: this device acts as no account on this hub: " +
		"the address it was minted for is bound to no account, or its account has no record here"
	clientlessActorRefusal = "forbidden: on an Accounts hub an agent must be a named OAuth client; " +
		"the actor's token names none (no azp or client_id claim)"
	issuerActorRefusal      = "forbidden: the actor's token was not issued by this hub's identity provider"
	accountlessActorRefusal = "forbidden: this person has never signed in to this hub: " +
		"sign in to this hub once in a browser, then retry"
)

// admitAccountless refuses, on an Accounts hub, a credential that names a
// person but acts as no account (#208). It reports whether the request may
// proceed, having already written the 403 when it may not:
//
//   - a device whose owner is the admin label, or that was minted for an
//     address bound to no account (and was never pinned to one), or whose
//     account has no record on this hub;
//   - a forwarded actor whose token names no OAuth client, comes from another
//     issuer, or has a subject that has never signed in to the hub. Accounts
//     are created only by a hub sign-in.
//
// A device may still describe or revoke itself (whoami, logout). The bare
// admin push token, an anonymous caller and a browser session (anonymous when
// it has no account, see resolveClaims) pass, as does every credential on an
// Open hub. It runs after admitAccount, which answers 503 while the account
// store cannot be read.
func (s *Server) admitAccountless(w http.ResponseWriter, r *http.Request, c identity.Claims, tok *device.Device) bool {
	if s.HubMode() != HubModeAccounts || c.Admin || c.Account != "" {
		return true
	}
	if tok != nil {
		if isBearerSelfPath(r) {
			return true
		}
		msg := accountlessDeviceRefusal
		if tok.AccountSubject() == "" && isAdminOwner(tok.OwnerEmail) {
			msg = adminDeviceRefusal
		}
		writeNeedsLogin(w, http.StatusForbidden, msg)
		return false
	}
	if !c.Authenticated() || !s.hasValidAttestor(r) {
		return true
	}
	msg := accountlessActorRefusal
	switch {
	case strings.TrimSpace(r.Header.Get(actorHeaderClientID)) == "":
		msg = clientlessActorRefusal
	case s.attestedAccount(r, c.Subject) == "":
		msg = issuerActorRefusal
	}
	http.Error(w, msg, http.StatusForbidden)
	return false
}

// agentActor is the agent connection a forwarded-actor request speaks for:
// everything agentconn.Admit needs to decide whether it is still admitted.
type agentActor struct {
	subject, clientID, email string
}

// agentActorOf returns the agent connection r presents, or nil when r is not
// on the forwarded-actor path (see admitAgentConn for exactly which callers
// that excludes, and why).
func (s *Server) agentActorOf(r *http.Request, c identity.Claims, tok *device.Device) *agentActor {
	if c.Admin || tok != nil || !c.Authenticated() || !s.hasValidAttestor(r) {
		return nil
	}
	return &agentActor{
		subject:  c.Subject,
		clientID: strings.TrimSpace(r.Header.Get(actorHeaderClientID)), // normalized like subject and email
		email:    c.Email,
	}
}

// admitAgent asks the registry whether a is still admitted.
func (s *Server) admitAgent(a agentActor) (bool, error) {
	if s.agents == nil {
		return false, errors.New("agent connection registry not configured")
	}
	return s.agents.Admit(a.subject, a.clientID, a.email)
}

// splitActorGroups parses the comma-separated X-Scrim-Actor-Groups header into a
// trimmed, empty-free slice (nil when there are none).
func splitActorGroups(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if g := strings.TrimSpace(p); g != "" {
			out = append(out, g)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// observeForwardedActor feeds the display-only principal registry with a
// verified forwarded actor. Best-effort: a registry write failure is logged
// (scrubbed) but never fails the request, and enforcement never reads the
// registry.
//
// On an Accounts hub only an actor that acts as an account is recorded: one
// the gate refuses (admitAccountless) must not plant names in autocomplete.
func (s *Server) observeForwardedActor(c identity.Claims) {
	if s.principals == nil || c.Email == "" || (s.HubMode() == HubModeAccounts && c.Account == "") {
		return
	}
	if err := s.principals.Observe(c.Email, c.Name, c.Groups, principal.SourceForwardedHeader); err != nil {
		logging.Error(logging.CategoryAuth, fmt.Errorf("principal registry: %w", err))
	}
}

// serveWrite authorizes a write (a non-GET/HEAD request) for a non-admin caller
// (admin is served earlier). The token-management endpoints are open to any
// session for revoking its own tokens, and minting is open to a session only
// as the START of a step-up re-login (tokenMintPath); a session that OWNS a
// canvas may additionally mutate its grants, duplicate it, and delete it; every
// other write requires a user bearer token whose owner may write the target
// canvas.
func (s *Server) serveWrite(w http.ResponseWriter, r *http.Request, next http.Handler, c identity.Claims, tok *device.Device) {
	// A forwarded actor rides the attestor (the machine plane) but acts AS the
	// actor (no user token). It is distinguished from a browser session -- also
	// non-admin and tokenless -- by the presence of the valid attestor bearer,
	// so recompute it once here.
	machineActor := tok == nil && c.Authenticated() && s.hasValidAttestor(r)

	// Every write a browser session can make -- grants, copy, delete,
	// tokens, sessions, agent connections, the mint step-up, storage -- must
	// prove it came from this hub's own pages, failing closed. SameSite=Lax
	// keeps a cross-SITE page's cookie out but not a same-site page on another
	// origin (a sibling subdomain), and several of these writes now destroy
	// stored data (#202 review). A bearer (device token, admin token,
	// forwarded actor) is not ambient, so the machine plane is not subject
	// to it.
	if tok == nil && !machineActor && (c.Authenticated() || sessionIDFrom(r.Context()) != "") && !s.sameOrigin(r) {
		const msg = "forbidden: browser writes must come from this hub's own pages"
		if _, _, _, ok := storagePathOf(r.URL.Path); ok || isCanvasAppWrite(r.Method, r.URL.Path) {
			storageError(w, http.StatusForbidden, "cross_origin", msg)
			return
		}
		http.Error(w, msg, http.StatusForbidden)
		return
	}

	// Moving ownership is the operator's recovery power, and the bare admin
	// push token (served before serveWrite) is the only credential that has
	// it. A device, a session and the attestor are all refused here, before any
	// ownership rule could admit a device writing its own canvas; the handlers
	// check Admin again.
	if isOwnershipAdminPath(r.URL.Path) {
		if c.Authenticated() {
			http.Error(w, "forbidden: moving canvas ownership requires the admin push token", http.StatusForbidden)
			return
		}
		http.Error(w, "unauthorized: the admin push token is required", http.StatusUnauthorized)
		return
	}

	// Token management: a logged-in OIDC session lists/revokes its OWN tokens
	// (minting goes through the step-up -- see the tokenMintPath branch). A
	// user-token principal may not mint further tokens (no privilege
	// escalation); nor may the machine plane (a forwarded actor)
	// or an anonymous caller.
	// Session management: a logged-in OIDC session ends its OWN browser
	// sign-ins. Keyed on Subject rather than Email because a session record is
	// keyed on the IdP subject -- and because that is exactly what excludes the
	// two credentials that must not reach here: a user token and the machine
	// plane carry no subject of their own, so they get the same 403 they get on
	// /api/tokens.
	// Agent-connection management sits on that same session-only plane, for the
	// same reason: revoking an agent is an account action, and the two
	// credentials that must not reach it -- a user token and the machine plane
	// (an agent revoking its own revocation, or someone else's) -- carry no
	// subject of their own.
	if isSessionPath(r.URL.Path) || isAgentConnPath(r.URL.Path) {
		if c.Subject != "" && tok == nil && !machineActor {
			next.ServeHTTP(w, r)
			return
		}
		if c.Authenticated() {
			http.Error(w, "forbidden: session management requires a browser session", http.StatusForbidden)
			return
		}
		http.Error(w, "unauthorized: login required", http.StatusUnauthorized)
		return
	}

	// Starting a browser mint (POST /tokens/mint) is session-only, keyed on
	// Subject for the same reason the session plane is: a user token and the
	// machine plane carry no subject of their own, and neither has a person to
	// re-authenticate. Reaching the handler starts a step-up and nothing more;
	// the mint itself happens in the IdP callback that proves the person signed
	// in again (handlers_token_mint.go).
	if r.URL.Path == tokenMintPath {
		if c.Subject != "" && tok == nil && !machineActor {
			next.ServeHTTP(w, r)
			return
		}
		if c.Authenticated() {
			http.Error(w, "forbidden: minting a token requires a browser session", http.StatusForbidden)
			return
		}
		http.Error(w, "unauthorized: login required", http.StatusUnauthorized)
		return
	}

	if isTokenPath(r.URL.Path) {
		if s.personKey(c) != "" && tok == nil && !machineActor {
			// A session may list and revoke its tokens, but not mint one here.
			// A session alone must not turn into a credential that outlives it, so
			// minting goes through the step-up at tokenMintPath; POST /api/tokens
			// stays the admin push token's.
			if r.Method == http.MethodPost {
				http.Error(w, "forbidden: minting a token requires signing in again -- use the Devices & access page (/tokens)", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if c.Authenticated() {
			http.Error(w, "forbidden: token management requires a browser session", http.StatusForbidden)
			return
		}
		http.Error(w, "unauthorized: login required", http.StatusUnauthorized)
		return
	}

	// Recently deleted. The handlers answer for an item that isn't the caller's as
	// for one that never was. Restoring takes any credential the person has;
	// removing for good takes the person, at the page that asks them.
	if isDeletedPath(r.URL.Path) {
		switch {
		case !c.Authenticated():
			writeNeedsLogin(w, http.StatusUnauthorized, "unauthorized: missing or invalid token")
		case r.Method != http.MethodPost && (tok != nil || machineActor):
			http.Error(w, "forbidden: deleting a canvas for good takes a browser session, on the Recently deleted page", http.StatusForbidden)
		default:
			next.ServeHTTP(w, r)
		}
		return
	}

	// Feedback also admits Commenters. The handler repeats authorization
	// without link credentials under the same lock as grant changes.
	if isCommentPath(r.URL.Path) && c.Authenticated() {
		next.ServeHTTP(w, r)
		return
	}

	// Shared records and attachments are data, not canvas file edits.
	// Each handler decides the role, collection or upload policy and record
	// ownership, and rechecks them under the data lock at commit.
	if s.HubMode() == HubModeAccounts && isCanvasAppWrite(r.Method, r.URL.Path) && c.Account != "" {
		next.ServeHTTP(w, r)
		return
	}

	// A forwarded actor writes AS itself on the machine plane:
	// authorized by the same ownership check a user token uses (creating a new
	// canvas is always allowed; writing an existing one needs its role).
	if machineActor {
		if !s.userTokenMayWrite(r, c) {
			http.Error(w, "forbidden: your identity does not own this canvas", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
		return
	}

	// Grant mutation by a browser session. The session-cookie plane is otherwise
	// read-only (writes need a machine credential), but adding/removing a
	// canvas's OWN sharing grants is a legitimate owner action the share dialog
	// must perform natively in the browser -- so a session that OWNS the target
	// canvas may POST/DELETE its grants. The sameOrigin check above has already
	// refused requests that other pages make with the session's cookie.
	//
	// Ownership is the whole gate: a session owner is unrestricted over its own
	// canvas, exactly as its devices are. The admin (served earlier), device,
	// and forwarded-actor grant paths are handled above and stay unchanged.
	if isGrantMutationPath(r.Method, r.URL.Path) && s.personKey(c) != "" && tok == nil && !machineActor {
		id, ok := writeTargetCanvasID(r.URL.Path)
		if !ok {
			http.Error(w, "bad request: invalid canvas id", http.StatusBadRequest)
			return
		}
		owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
		if err != nil {
			http.Error(w, "forbidden: cannot determine canvas ownership", http.StatusForbidden)
			return
		}
		if !c.Can(identity.Share, ownerOrAdmin(owner), grants) {
			// 403, not 404: the caller is a logged-in principal that named the id,
			// so "not yours" leaks nothing it doesn't already know.
			http.Error(w, "forbidden: you do not own this canvas", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
		return
	}

	// Canvas duplication, deletion (#126) and restore by a browser session.
	// Modelled exactly on the grant-mutation branch above, sameOrigin check
	// included. A session that owns the canvas
	// named in the path may copy it or delete it -- the shell's Duplicate and
	// Delete menu items are the only callers.
	//
	// Delete is the destructive one, and it is bounded by the same rule
	// (identity.Delete): a view-only grantee gets 403, an anonymous caller 401,
	// and the shell renders the item only for a viewer the same decision
	// admits (shellData.CanDelete), so the control and the gate agree.
	//
	// This checks the SOURCE (the id in the path) and nothing else. The copy's
	// target is in the JSON body, so its handler authorizes it, under the lock.
	//
	// Restoring a saved version puts back files the canvas already had. It
	// takes Edit, like any other write to its files.
	//
	// Saving a markdown file and editing labels also take Edit. The markdown
	// handler holds the save to a file that exists and a version that was read.
	if (isCopyPath(r.Method, r.URL.Path) || isCanvasDeletePath(r.Method, r.URL.Path) || isRevertPath(r.Method, r.URL.Path) ||
		isEditorSavePath(r.Method, r.URL.Path) || (r.Method == http.MethodPatch && isLabelPath(r.URL.Path))) &&
		s.personKey(c) != "" && tok == nil && !machineActor {
		id, ok := writeTargetCanvasID(r.URL.Path)
		if !ok {
			http.Error(w, "bad request: invalid canvas id", http.StatusBadRequest)
			return
		}
		owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
		if err != nil {
			http.Error(w, "forbidden: cannot determine canvas ownership", http.StatusForbidden)
			return
		}
		if !c.Can(writeAction(r.Method, r.URL.Path, id), ownerOrAdmin(owner), grants) {
			// 403, not 404: the caller is a logged-in principal that named the id,
			// so "not yours" leaks nothing it doesn't already know.
			http.Error(w, "forbidden: you do not own this canvas", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
		return
	}

	// Canvas storage (#200) by a browser session: the shell's scrim.storage
	// bridge. Shared data needs write access to the canvas, a viewer's own data
	// needs view access; see serveStorageSessionWrite. The machine plane (user
	// token, forwarded actor -- handled above) reaches the same routes through
	// the ordinary write rule below, which covers the shared scope; the handler
	// refuses it the viewer scope.
	if id, scope, key, ok := storagePathOf(r.URL.Path); ok && s.personKey(c) != "" && tok == nil && !machineActor {
		s.serveStorageSessionWrite(w, r, next, c, id, scope, key)
		return
	}

	// Every other write is a machine-API mutation: it needs the admin push token
	// (served earlier) or a user bearer token. A session/anonymous write is
	// unauthorized -- all a browser may write is handled above.
	if tok == nil {
		writeNeedsLogin(w, http.StatusUnauthorized, "unauthorized: missing or invalid token")
		return
	}
	// A user token may write only canvases its owner owns (admin is a superuser,
	// handled earlier). Centralized here so every mutating machine-API route is
	// covered uniformly without per-handler checks.
	if !s.userTokenMayWrite(r, c) {
		// 403, not 404: the caller supplied a valid token and named the id, so a
		// "not yours" answer leaks nothing it doesn't already know.
		http.Error(w, "forbidden: your token does not own this canvas", http.StatusForbidden)
		return
	}
	next.ServeHTTP(w, r)
}

// userTokenMayWrite reports whether a user-token principal (or a forwarded
// actor, which serveWrite authorizes through the same check) may perform this
// write. Creating a brand-new canvas is always allowed (the principal will own
// it); the daemon-lifecycle stop is admin-only; every other write -- a create
// on an id that already exists included -- targets a canvas the principal must
// have the role for (writeAction; a not-yet-existing target is allowed -- it's
// a create, or the handler 404s: file writes/edits and snapshot create/revert
// all refuse a missing canvas). Every mutating handler re-checks under the canvas's lock
// (lockForWrite), since the id may be created, or change hands, between here
// and there.
func (s *Server) userTokenMayWrite(r *http.Request, c identity.Claims) bool {
	// Stopping the hub is an admin-only lifecycle operation.
	if r.URL.Path == "/api/stop" {
		return false
	}
	// POST /api/canvases names its canvas in the BODY, not the path. Creating a
	// brand-new canvas is allowed (the principal will own it); a create on an
	// id that already exists is a write to that canvas, authorized exactly like
	// one -- otherwise it would rewrite another principal's metadata.
	if r.Method == http.MethodPost && r.URL.Path == "/api/canvases" {
		id, ok := peekBodyString(r, "id")
		if !ok {
			return false
		}
		if canvas.CheckReserved(s.metaDir, id) != nil {
			return true // the handler answers 400 and says why (lockForWrite)
		}
		allowed, err := s.canIfExists(id, identity.Manage, c)
		return err == nil && allowed
	}
	id, ok := writeTargetCanvasID(r.URL.Path)
	if !ok {
		// An unrecognized write target -- fail closed.
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/api/push/") && canvas.CheckReserved(s.metaDir, id) != nil {
		return true // as for a create
	}
	// An owner that cannot be read refuses the write. Handlers re-run the same
	// decision under the canvas's lock (lockForWrite), since ownership can
	// change between here and there.
	allowed, err := s.canIfExists(id, writeAction(r.Method, r.URL.Path, id), c)
	return err == nil && allowed
}

// writeAction is the permission a machine-API write to canvas id needs. A
// route it doesn't know is an owner's. Each handler independently chooses its
// required permission under the lock, not from the spelling of the URL.
func writeAction(method, p, id string) identity.Action {
	base := "/api/canvases/" + id + "/"
	if (method == http.MethodPatch && p == base+"labels") ||
		((method == http.MethodPut || method == http.MethodPatch) && strings.HasPrefix(p, base+"files/")) ||
		(method == http.MethodPut && p == "/api/push/"+id) ||
		(method == http.MethodPost && (p == "/api/push/"+id || p == base+"snapshots" ||
			(strings.HasPrefix(p, base+"snapshots/") && strings.HasSuffix(p, "/revert")))) {
		return identity.Edit
	}
	if isGrantMutationPath(method, p) {
		return identity.Share
	}
	if isCanvasDeletePath(method, p) {
		return identity.Delete
	}
	if _, scope, _, ok := storagePathOf(p); ok && scope == string(canvasdata.Shared) {
		return identity.WriteShared
	}
	return identity.Manage
}

// denyWrite answers a write the caller may not make to a canvas that exists,
// with the 403 the gate gives that credential's plane for any forbidden write.
// It is shared with handlers that authorize a canvas named outside the path
// (the copy TARGET), so a refusal there is indistinguishable from one here.
func (s *Server) denyWrite(w http.ResponseWriter, r *http.Request, c identity.Claims, tok *device.Device) {
	switch {
	case tok != nil:
		http.Error(w, "forbidden: your token does not own this canvas", http.StatusForbidden)
	case c.Authenticated() && s.hasValidAttestor(r):
		http.Error(w, "forbidden: your identity does not own this canvas", http.StatusForbidden)
	default:
		http.Error(w, "forbidden: you do not own this canvas", http.StatusForbidden)
	}
}

// maxCreateBodyBytes bounds how much of a POST /api/canvases body the gate
// buffers to learn the target id. A create body is a few short strings.
const maxCreateBodyBytes = 64 << 10

// peekBodyString reads one top-level string field -- "id" (the target of a POST
// /api/canvases body) or "to" (a copy's target) -- from a JSON request body and
// restores the body so the handler decodes the very same bytes. ok=false means
// the body could not be read or exceeds maxCreateBodyBytes, and the gate fails
// closed. A body that is not valid JSON, or whose field is not a string, yields
// ("", true): the handler rejects the same bytes with 400, so nothing is
// created.
func peekBodyString(r *http.Request, field string) (string, bool) {
	if r.Body == nil {
		return "", true
	}
	buf, err := io.ReadAll(io.LimitReader(r.Body, maxCreateBodyBytes+1))
	if err != nil || len(buf) > maxCreateBodyBytes {
		return "", false
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{bytes.NewReader(buf), r.Body}
	// Decoded into a struct, exactly as the handlers decode it, so the key
	// matching (encoding/json accepts any letter case) is theirs too.
	var body struct {
		ID string `json:"id"`
		To string `json:"to"`
	}
	if json.NewDecoder(bytes.NewReader(buf)).Decode(&body) != nil {
		return "", true
	}
	if field == "to" {
		return body.To, true
	}
	return body.ID, true
}

// isTokenPath reports whether path addresses the token-management endpoints.
func isTokenPath(path string) bool {
	return path == "/api/tokens" || strings.HasPrefix(path, "/api/tokens/")
}

// isSessionPath reports whether path addresses the browser-session endpoints
// (GET /api/sessions, DELETE /api/sessions/{id}). They sit on the same plane as
// /api/tokens: a logged-in browser session listing and ending its OWN sign-ins.
func isSessionPath(path string) bool {
	return path == "/api/sessions" || strings.HasPrefix(path, "/api/sessions/")
}

// admitSessionPlaneRead gates a GET/HEAD on the session plane (/api/sessions*,
// /api/agent-connections*, /api/tokens*) with serveWrite's rules for the same
// paths: a browser session only -- keyed on Subject for sessions and agent
// connections, on the person (personKey) for tokens -- never a user token or
// the machine plane.
// It reports whether the request may proceed, having written the refusal when
// it may not; any other path passes. The bare admin token is served before this
// and keeps its answers.
func (s *Server) admitSessionPlaneRead(w http.ResponseWriter, r *http.Request, c identity.Claims, tok *device.Device) bool {
	var key string
	switch {
	case isSessionPath(r.URL.Path) || isAgentConnPath(r.URL.Path):
		key = c.Subject
	case isTokenPath(r.URL.Path):
		key = s.personKey(c)
	default:
		return true
	}
	machineActor := tok == nil && c.Authenticated() && s.hasValidAttestor(r)
	if key != "" && tok == nil && !machineActor {
		return true
	}
	if c.Authenticated() {
		http.Error(w, "forbidden: this requires a browser session", http.StatusForbidden)
		return false
	}
	http.Error(w, "unauthorized: login required", http.StatusUnauthorized)
	return false
}

// isDeletedPath reports whether path is an item in Recently deleted.
func isDeletedPath(path string) bool { return strings.HasPrefix(path, deletedPath+"/") }

// isAgentConnPath reports whether path addresses the agent-connection endpoints
// (GET /api/agent-connections, DELETE /api/agent-connections/{id}, POST
// /api/agent-connections/{id}/restore). Same plane
// as /api/sessions: a logged-in browser session listing and cutting off its OWN
// agent connections.
func isAgentConnPath(path string) bool {
	return path == agentConnsPath || strings.HasPrefix(path, agentConnsPath+"/")
}

// isOwnershipAdminPath reports whether path is one of the routes that move or
// re-record canvas ownership -- a transfer (POST /api/canvases/{id}/transfer),
// the operator migration, or the identity migration -- which only the bare
// admin push token may reach.
func isOwnershipAdminPath(path string) bool {
	if path == operatorMigrationPath || path == identityMigrationPath {
		return true
	}
	rest, ok := strings.CutPrefix(path, "/api/canvases/")
	return ok && strings.HasSuffix(rest, "/transfer") && !strings.Contains(strings.TrimSuffix(rest, "/transfer"), "/")
}

// isGrantMutationPath reports whether method+path addresses a per-canvas
// grant-mutation endpoint: POST /api/canvases/{id}/grants (add) or DELETE
// /api/canvases/{id}/grants/{grantRef} (remove). It's the discriminator
// serveWrite uses to let a session OWNER manage its own canvas's sharing --
// every other verb/shape on the grants routes is not a session-writable
// mutation and falls through to the machine-plane rules.
func isGrantMutationPath(method, path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/canvases/")
	if !ok {
		return false
	}
	// rest is "{id}/grants" (add) or "{id}/grants/{ref}" (remove); split off the id.
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return false
	}
	sub := rest[slash+1:]
	switch method {
	case http.MethodPost:
		return sub == "grants"
	case http.MethodDelete:
		// A non-empty grantRef must follow -- "grants/" with nothing after is not
		// a real delete target.
		return strings.HasPrefix(sub, "grants/") && len(sub) > len("grants/")
	default:
		return false
	}
}

// isCopyPath reports whether method+path addresses the canvas-duplication
// endpoint (POST /api/canvases/{id}/copy) -- the discriminator serveWrite uses
// to route a session write to the source-ownership branch. Every other
// verb/shape falls through to the machine-plane rules unchanged.
func isCopyPath(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	rest, ok := strings.CutPrefix(path, "/api/canvases/")
	if !ok {
		return false
	}
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return false
	}
	return rest[slash+1:] == "copy"
}

// isRevertPath reports whether method+path restores a saved version: POST
// /api/canvases/{id}/snapshots/{name}/revert.
func isRevertPath(method, path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/canvases/")
	parts := strings.Split(rest, "/")
	return ok && method == http.MethodPost && len(parts) == 4 && parts[1] == "snapshots" && parts[3] == "revert"
}

// isCanvasDeletePath reports whether method+path addresses whole-canvas
// deletion (DELETE /api/canvases/{id}) -- the discriminator serveWrite uses to
// let a session that owns a canvas delete it. Only the EXACT canvas path
// qualifies: DELETE /api/canvases/{id}/grants/{ref} is a grant mutation
// (handled by its own branch) and anything deeper is a machine-plane write.
func isCanvasDeletePath(method, path string) bool {
	if method != http.MethodDelete {
		return false
	}
	rest, ok := strings.CutPrefix(path, "/api/canvases/")
	if !ok {
		return false
	}
	return rest != "" && !strings.Contains(rest, "/")
}

// writeTargetCanvasID extracts the canvas id a write path mutates, covering the
// whole-canvas push route and the per-canvas machine-API routes.
func writeTargetCanvasID(p string) (string, bool) {
	for _, prefix := range []string{"/api/push/", "/api/canvases/"} {
		rest, ok := strings.CutPrefix(p, prefix)
		if !ok {
			continue
		}
		id := rest
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			id = rest[:i]
		}
		if id == "" || canvas.ValidateID(id) != nil {
			return "", false
		}
		return id, true
	}
	return "", false
}

// bearerToken returns the token presented in the Authorization: Bearer header,
// or ("", false) when absent/malformed.
func bearerToken(r *http.Request) (string, bool) {
	authz := r.Header.Get(pushAuthHeader)
	if !strings.HasPrefix(authz, bearerPrefix) {
		return "", false
	}
	return strings.TrimPrefix(authz, bearerPrefix), true
}

// serveOIDCRead applies private-by-default read enforcement for a hub with OIDC
// configured. A per-canvas path (a canvas view, its SSE stream or favicon, or a
// per-canvas machine-API read) is served only when the claims (or a presented
// share-link secret) allow identity.View; anything else is a general
// authenticated read (the index, the canvas list, status), served to any
// authenticated principal and privacy-filtered by the handler.
func (s *Server) serveOIDCRead(w http.ResponseWriter, r *http.Request, next http.Handler, c identity.Claims) {
	if id, ok := canvasIDFromURLPath(r.URL.Path); ok {
		// Strict: unreadable metadata must not read as admin-owned (and so as
		// visible to whatever acts as admin); it is a denial.
		owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
		if err == nil && c.WithLink(linkSecretFrom(r)).Can(identity.View, ownerOrAdmin(owner), grants) {
			next.ServeHTTP(w, r)
			return
		}
		s.denyRead(w, r, c)
		return
	}
	// A non-canvas read (index / list / status): any authenticated principal may
	// reach it; the handler filters what it returns (visibleTo).
	if c.Authenticated() {
		next.ServeHTTP(w, r)
		return
	}
	s.denyRead(w, r, c)
}

// denyRead answers a read the caller may not have. An unauthenticated caller
// (no session and no valid link) is sent into the login flow if it's a browser
// navigation, or given a plain 401 it can act on otherwise (an SSE EventSource,
// curl, an API client). An authenticated-but-not-permitted caller gets a 404 --
// never a 403 -- so the response never reveals that a canvas it can't see even
// exists. A browser navigation gets that 404 as a page saying who it is signed
// in as and what to do next (writeNotSharedPage); every other caller keeps the
// bare text 404. Either way the response is identical for a missing canvas and
// a not-shared one.
func (s *Server) denyRead(w http.ResponseWriter, r *http.Request, c identity.Claims) {
	if c.Authenticated() {
		if wantsHTML(r) {
			writeNotSharedPage(w, c)
			return
		}
		http.NotFound(w, r)
		return
	}
	if wantsHTML(r) {
		target := oidc.LoginPath + "?return_to=" + url.QueryEscape(r.URL.RequestURI())
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	http.Error(w, "unauthorized: OIDC login required", http.StatusUnauthorized)
}

// isCLILoginPath reports whether path is exactly one of `scrim login`'s
// routes. Exact matches only, for the reason isAuthPath gives.
func isCLILoginPath(path string) bool {
	return path == cliLoginPath || path == cliTokenPath
}

// loginHint is what the hub tells a client whose write needs a person behind
// it: sign this machine in as a device of that person.
const loginHint = "run `scrim login --hub <this hub's URL>` to sign this machine in as you, " +
	"or pass a device token from the hub's Devices & access page (/tokens)"

// writeNeedsLogin refuses a write a person should be making, telling the
// client how to become that person's device. It is the one place that text is
// attached, so every refusal of that kind -- a bearer-less machine write, and
// an admin-token create or device mint on an Accounts hub (#192) -- points old
// clients at `scrim login` the same way.
func writeNeedsLogin(w http.ResponseWriter, status int, msg string) {
	http.Error(w, msg+" -- "+loginHint, status)
}

// isAuthPath reports whether path is exactly one of the OIDC login routes the
// hub read gate must let through unauthenticated. Exact matches only -- see
// withHubGate's rationale for not using a prefix.
func isAuthPath(path string) bool {
	return path == oidc.LoginPath || path == oidc.CallbackPath || path == oidc.LogoutPath
}

// wantsHTML reports whether r looks like a top-level browser navigation --
// one whose Accept header includes text/html -- as opposed to a programmatic
// client (an EventSource, which sends text/event-stream; curl; the CLI's
// apiclient). It decides whether an unauthenticated OIDC read is answered with
// a redirect into the login flow (browser) or a plain 401 (everything else).
func wantsHTML(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// hasValidPushToken reports whether r carries the hub's push token as a
// standard "Authorization: Bearer <token>" header, compared in constant
// time.
func (s *Server) hasValidPushToken(r *http.Request) bool {
	authz := r.Header.Get(pushAuthHeader)
	if !strings.HasPrefix(authz, bearerPrefix) {
		return false
	}
	return constantTimeEqual(strings.TrimPrefix(authz, bearerPrefix), s.hubCfg.pushToken)
}

// hasValidAttestor reports whether r carries the hub's attestor credential
// (HubOptions.AttestorToken) as its bearer, compared in constant time. It is
// how the gate recognizes the forwarded-actor plane (agent-connection
// admission, the account switch, the machine-actor write branch) once claims
// are resolved. A hub with no attestor configured recognizes none -- an empty
// configured value never matches, not even an empty bearer.
func (s *Server) hasValidAttestor(r *http.Request) bool {
	if s.hubCfg.attestorToken == "" {
		return false
	}
	raw, ok := bearerToken(r)
	return ok && constantTimeEqual(raw, s.hubCfg.attestorToken)
}

// clientIP extracts the request's client IP from r.RemoteAddr, stripping
// the port net/http always attaches for a real network connection.
//
// X-Forwarded-For is deliberately NOT honored here: it's a plain request
// header any client can set to an arbitrary value, so trusting it would let
// any caller claim to be inside the allowlist. Running the hub behind a
// reverse proxy (e.g. Traefik) would need explicit trusted-proxy handling
// added before that header could be trusted; there is no such layer today,
// so it stays unused -- see docs/threat-model.md.
func clientIP(r *http.Request) (net.IP, error) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		// No port present (uncommon outside of tests using a synthetic
		// RemoteAddr) -- treat the whole value as the host.
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil, fmt.Errorf("hub: parsing client IP from remote addr %q", r.RemoteAddr)
	}
	return ip, nil
}

// ipAllowed reports whether ip falls inside any of nets.
func ipAllowed(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
