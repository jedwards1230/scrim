package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	coreoidc "github.com/coreos/go-oidc/v3/oidc"
)

// OAuth 2.0 protected-resource support for the streamable-HTTP transport
// (scrim#33). A remote MCP host (claude.ai, another agent runtime) presents an
// OAuth bearer JWT minted by an OIDC/OAuth authorization server; scrim validates its signature/issuer/audience/expiry
// against the AS's JWKS, enforces per-tool read/write scopes, and acts on the
// hub as the token's person (actor.go). This is the only way scrim mcp learns
// who a caller is: without OAuth there is no metadata endpoint, no bearer
// requirement and no actor, and every call acts as the hub token's owner. The
// stdio transport carries no HTTP request and is never touched by this layer
// (local trust).

const (
	// scopeRead / scopeWrite are the two OAuth scopes the resource advertises
	// and enforces: read tools (list/read/status/...) need scopeRead, mutating
	// tools (add/write/edit/share/push/...) need scopeWrite. A write-scoped
	// token also satisfies a read requirement (write strictly dominates read);
	// the reverse does not hold.
	scopeRead  = "scrim:read"
	scopeWrite = "scrim:write"

	// connectScope is the scope set a normal connection needs. Every 401
	// challenge names it (SEP-835) so a client asks for a correctly scoped
	// token up front, and the protected-resource metadata's scopes_supported
	// is derived from it so the two cannot drift.
	connectScope = scopeRead + " " + scopeWrite

	// protectedResourceMetadataPath is the RFC 9728 well-known location the
	// resource serves its protected-resource metadata at, UNAUTHENTICATED, so a
	// client can discover the authorization server before it holds any token.
	protectedResourceMetadataPath = "/.well-known/oauth-protected-resource"

	// maxRPCPeekBytes bounds how much of a POST /mcp body the scope gate buffers
	// to read the JSON-RPC method + tool name. It is the /mcp body cap itself
	// (maxRPCBodyBytes, admission.go), which the go-sdk enforces too: a larger
	// body is never a call the SDK would serve, so it is refused 413 rather than
	// buffered and parsed.
	maxRPCPeekBytes = maxRPCBodyBytes

	// oauthDiscoveryTimeout bounds the one-shot OIDC discovery at startup so a
	// hung AS cannot pin server bring-up open indefinitely (mirrors oidc.New).
	oauthDiscoveryTimeout = 15 * time.Second
)

// OAuthConfig is the resolved OAuth protected-resource configuration, populated
// from scrim mcp's flags/env (see internal/cli). A zero value (empty Issuer)
// disables OAuth entirely -- the transport then requires no bearer.
type OAuthConfig struct {
	// Issuer is the OIDC/OAuth authorization server's issuer URL. Its
	// /.well-known/openid-configuration is fetched once at startup to discover
	// the JWKS endpoint. A non-empty Issuer turns OAuth resource mode ON.
	Issuer string
	// Audiences are the accepted `aud` values -- the identifiers the AS mints
	// tokens for this resource under. A token must carry at least one. More than
	// one is for a server reached at several URLs, since an RFC 8707 token names
	// the URL its client connected to. At least one is required whenever Issuer
	// is set (a resource that doesn't pin its audience would accept any token
	// the AS ever issued, for any resource).
	Audiences []string
	// Resource is the canonical resource URL advertised in the protected-resource
	// metadata and pointed at by the WWW-Authenticate resource_metadata parameter.
	// Optional: when empty it is derived per-request from the inbound
	// scheme+host (honoring X-Forwarded-Proto behind a TLS-terminating proxy),
	// which is correct for a direct bind; set it explicitly when the external URL
	// cannot be derived from the request (the oidc.RedirectURL precedent).
	Resource string
}

// Enabled reports whether OAuth resource mode is on (an Issuer was configured).
func (c OAuthConfig) Enabled() bool { return c.Issuer != "" }

// Validate fails closed on a misconfiguration: an Issuer with no audience would
// leave the resource accepting any of the AS's tokens. A disabled config (no
// Issuer) is always valid; a stray Resource without an Issuer is a harmless
// no-op left for the CLI to warn about, not a hard error here.
func (c OAuthConfig) Validate() error {
	if c.Issuer == "" {
		return nil
	}
	if len(c.Audiences) == 0 || slices.ContainsFunc(c.Audiences, func(aud string) bool { return strings.TrimSpace(aud) == "" }) {
		return fmt.Errorf("oauth issuer is set but audience is missing (set the expected token aud); refusing to start an OAuth resource that pins no audience")
	}
	if c.Resource != "" {
		if u, err := url.Parse(c.Resource); err != nil {
			return fmt.Errorf("oauth resource URL %q is invalid: %w", c.Resource, err)
		} else if !u.IsAbs() || u.Host == "" {
			return fmt.Errorf("oauth resource URL %q must be absolute with a host (e.g. https://scrim-mcp.example)", c.Resource)
		}
	}
	return nil
}

// oauthValidator is the runtime OAuth gate: the resolved config plus the
// coreoidc verifier (signature via the AS's JWKS, issuer, audience, and expiry).
// It is safe for concurrent use. keySet caches and refreshes the signing keys.
type oauthValidator struct {
	cfg      OAuthConfig
	verifier *coreoidc.IDTokenVerifier
	// registrar registers a newly-seen agent connection with the hub as soon as
	// its token validates, rather than waiting for the first tool call to reach
	// the hub's gate (see agentreg.go). It is set by newHTTPHandler ONLY in hub
	// mode; nil everywhere else, and a nil registrar registers nothing.
	registrar *agentRegistrar
	// bodyScope is the HTTP scope pre-check; nil means requiredScopeForBody.
	// Tests replace it with a permissive one to prove the go-sdk-layer gate
	// (scopeGateMiddleware) holds on its own.
	bodyScope func(*http.Request) (string, bodyVerdict)

	// logTo gets a line about groups that could not be forwarded, at most once
	// an hour. nil: not logged.
	logTo    io.Writer
	logMu    sync.Mutex
	loggedAt time.Time
}

// noteDroppedGroups says that groups are missing, without naming them.
func (o *oauthValidator) noteDroppedGroups(n int) {
	o.logMu.Lock()
	defer o.logMu.Unlock()
	if o.logTo == nil || (!o.loggedAt.IsZero() && time.Since(o.loggedAt) < time.Hour) {
		return
	}
	o.loggedAt = time.Now()
	_, _ = fmt.Fprintf(o.logTo, "scrim mcp: left out %d group(s) of a user whose names hold a comma or control character, or start or end with a space; canvases shared with them stay closed to that user here\n", n)
}

// newOAuthValidator validates cfg and performs OIDC discovery against the issuer
// so a bad issuer fails FAST at startup (before the listener binds), exactly
// like oidc.New. Discovery is bounded by a short timeout derived from ctx: a
// hung AS cannot hang bring-up. Once running, the signing keys are fetched
// lazily (keyset.go), so a transient network blip degrades a single request's
// validation rather than crashing the server.
func newOAuthValidator(ctx context.Context, cfg OAuthConfig) (*oauthValidator, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	discCtx, cancel := context.WithTimeout(ctx, oauthDiscoveryTimeout)
	defer cancel()
	client := &http.Client{Timeout: keyFetchTimeout}
	provider, err := coreoidc.NewProvider(coreoidc.ClientContext(discCtx, client), cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("oauth discovery against issuer failed: %w", err)
	}
	var meta struct {
		JWKSURL string   `json:"jwks_uri"`
		Algs    []string `json:"id_token_signing_alg_values_supported"`
	}
	if err := provider.Claims(&meta); err != nil {
		return nil, fmt.Errorf("oauth discovery document: %w", err)
	}
	if meta.JWKSURL == "" {
		return nil, errors.New("oauth discovery document names no jwks_uri")
	}
	return &oauthValidator{
		cfg: cfg,
		// coreoidc's own audience check takes a single value, so it is off here
		// and verify makes it. Never call the verifier directly.
		verifier: coreoidc.NewVerifier(cfg.Issuer, newKeySet(meta.JWKSURL, client),
			&coreoidc.Config{SkipClientIDCheck: true, SupportedSigningAlgs: signingAlgs(meta.Algs)}),
	}, nil
}

// signingAlgs drops what coreoidc cannot verify from the algorithms an
// authorization server lists, as its own provider does ("none" and the HMACs
// among them). Empty means RS256 only.
func signingAlgs(listed []string) []string {
	return slices.DeleteFunc(listed, func(alg string) bool {
		switch alg {
		case coreoidc.RS256, coreoidc.RS384, coreoidc.RS512,
			coreoidc.ES256, coreoidc.ES384, coreoidc.ES512,
			coreoidc.PS256, coreoidc.PS384, coreoidc.PS512, coreoidc.EdDSA:
			return false
		}
		return true
	})
}

// verify validates a raw bearer token: signature, issuer and expiry through
// coreoidc, then that its `aud` names one of the configured audiences.
func (o *oauthValidator) verify(ctx context.Context, raw string) (*coreoidc.IDToken, error) {
	if err := o.precheck(raw, time.Now()); err != nil {
		return nil, err
	}
	idt, err := o.verifier.Verify(ctx, raw)
	if err != nil {
		return nil, err
	}
	if !o.accepts(idt.Audience) {
		return nil, errOtherAudience
	}
	return idt, nil
}

// precheck refuses a token that says itself it is not for this resource, before
// its signature is looked at: an unknown key id makes the key set ask the
// authorization server, which a token that could never pass must not cause. It
// accepts nothing; a token that gets through is still verified in full.
//
// It is also the only check of the payload's `typ`. Keycloak signs ID, refresh
// and logout tokens with the same key and marks them there, and only an access
// token is a credential for a resource. One without a `typ` passes.
func (o *oauthValidator) precheck(raw string, now time.Time) error {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return errors.New("malformed token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return errors.New("malformed token")
	}
	var c struct {
		Issuer   string          `json:"iss"`
		Audience json.RawMessage `json:"aud"`
		Expiry   json.Number     `json:"exp"`
		Type     any             `json:"typ"`
	}
	if err := json.Unmarshal(payload, &c); err != nil {
		return errors.New("malformed token")
	}
	if c.Issuer != o.cfg.Issuer {
		return errors.New("token is from another issuer")
	}
	var auds []string
	if json.Unmarshal(c.Audience, &auds) != nil {
		var one string
		if json.Unmarshal(c.Audience, &one) != nil {
			return errors.New("malformed token audience")
		}
		auds = []string{one}
	}
	if !o.accepts(auds) {
		return errOtherAudience
	}
	if exp, err := c.Expiry.Float64(); err != nil || float64(now.Unix()) > exp {
		return errors.New("token has expired")
	}
	if typ, ok := c.Type.(string); ok {
		switch strings.ToLower(typ) {
		case "id", "refresh", "offline", "logout":
			return errors.New("not an access token")
		}
	}
	return nil
}

var errOtherAudience = errors.New("token audience is not one this resource accepts")

// accepts reports whether one of auds is a configured audience.
func (o *oauthValidator) accepts(auds []string) bool {
	return slices.ContainsFunc(auds, func(aud string) bool { return slices.Contains(o.cfg.Audiences, aud) })
}

// protectedResourceMetadata is the RFC 9728 document shape scrim serves at
// protectedResourceMetadataPath. bearer_methods_supported is ["header"]: scrim
// reads the token only from the Authorization header, never a query string
// (which would leak into logs and referrers).
type protectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

// handleMetadata serves the protected-resource metadata UNAUTHENTICATED (200):
// it is the discovery document a client fetches to learn which authorization
// server to obtain a token from, so it must be reachable with no token.
func (o *oauthValidator) handleMetadata(w http.ResponseWriter, r *http.Request) {
	meta := protectedResourceMetadata{
		Resource:               o.resourceBase(r),
		AuthorizationServers:   []string{o.cfg.Issuer},
		ScopesSupported:        strings.Fields(connectScope),
		BearerMethodsSupported: []string{"header"},
	}
	w.Header().Set("Content-Type", "application/json")
	// A marshal failure on this tiny fixed struct is not reachable in practice;
	// encode directly to the response and ignore the write error like the
	// health handler does (the client simply sees a truncated body).
	_ = json.NewEncoder(w).Encode(meta)
}

// resourceBase returns the canonical resource URL: the configured Resource when
// set, else derived from the request's scheme+host. Behind a TLS-terminating
// proxy the scheme is taken from X-Forwarded-Proto (the proxy is trusted for
// this hint; the actual security boundary is JWT validation, not this URL).
func (o *oauthValidator) resourceBase(r *http.Request) string {
	if o.cfg.Resource != "" {
		return strings.TrimRight(o.cfg.Resource, "/")
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if xf := r.Header.Get("X-Forwarded-Proto"); xf != "" {
		scheme = xf
	}
	return scheme + "://" + r.Host
}

// metadataURL is the absolute URL of the protected-resource metadata document,
// used both as the WWW-Authenticate resource_metadata pointer and as what a
// client GETs for discovery.
func (o *oauthValidator) metadataURL(r *http.Request) string {
	return o.resourceBase(r) + protectedResourceMetadataPath
}

// middleware wraps the /mcp handler with OAuth validation. Every request must
// carry a valid bearer (signature/issuer/audience/expiry); a tools/call must
// additionally carry the tool's required scope. Authentication failures are 401
// and scope failures are 403, each with an RFC 6750 / RFC 9728 WWW-Authenticate
// challenge pointing at the metadata document. A 401 names connectScope; a 403
// names only the scope the refused request needed.
//
// Scope is enforced TWICE, from one classifier (scopeForMethod, scopegate.go):
//
//   - Here, at the HTTP layer, as a pre-check: only here can a scope failure
//     become a real HTTP 403 carrying a WWW-Authenticate: Bearer
//     error="insufficient_scope" challenge, which is what drives a client's
//     step-up (a JSON-RPC error rides a 200, which is not an OAuth challenge).
//     The method and tool are read from the JSON-RPC body STRICTLY: a body
//     with duplicate or case-variant method/params/name keys, or data after
//     the message, is refused 400, because encoding/json and the go-sdk's
//     decoder can resolve such a body to different calls.
//   - In the go-sdk's receiving middleware, against the method and tool name
//     the SDK itself decoded and is about to dispatch. That check is the
//     authoritative one: it cannot disagree with the dispatch, so a body the
//     pre-check misreads can at worst earn a JSON-RPC error, never a tool the
//     token's scopes do not cover.
//
// The body may be a SINGLE JSON-RPC message OR a batch array (the go-sdk accepts
// batches whenever the negotiated protocol version predates 2025-06-18, which is
// the default when the client sends no MCP-Protocol-Version header). A batch is
// gated by the most-privileged scope any of its elements requires -- so a
// scrim:read token cannot smuggle a write tool inside a one-element array.
// A present-but-unparseable body fails CLOSED (requires scopeWrite) rather than
// slipping through the gate; see requiredScopeForBody.
//
// middleware is authenticate followed by scopePrecheck. The HTTP transport
// composes the two itself, with the per-subject limit and admission between
// them (http.go), so a request is authenticated before it takes a slot and
// its body is read only once it holds one.
func (o *oauthValidator) middleware(next http.Handler) http.Handler {
	return o.authenticate(o.scopePrecheck(next))
}

// authenticate validates the bearer and puts the verified actor and the
// token's scopes in the request context. It reads no body.
func (o *oauthValidator) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metaURL := o.metadataURL(r)

		token, ok := bearerToken(r)
		if !ok {
			// No credentials presented: a challenge with no error code inviting
			// the client to discover the AS and retry with a connectScope token.
			o.challenge(w, http.StatusUnauthorized, metaURL, "", connectScope, "missing bearer token")
			return
		}
		idt, err := o.verify(r.Context(), token)
		if err != nil {
			// Signature/issuer/audience/expiry all funnel here as an invalid token.
			// The error is deliberately not surfaced to the client or logged --
			// it can echo token contents.
			o.challenge(w, http.StatusUnauthorized, metaURL, "invalid_token", connectScope, "invalid or expired bearer token")
			return
		}

		// Derive per-user attribution from the now-validated token and stash it in
		// the request context, where hubBackend reads it.
		a := actorFromToken(idt)
		var dropped int
		if a.Groups, dropped = forwardableGroups(a.Groups); dropped > 0 {
			o.noteDroppedGroups(dropped)
		}

		// A token that cannot be attributed -- no subject or no email -- is
		// refused here, at authentication. An Open hub keys ownership and grants
		// on email, and every hub keys agent connections on the subject. A token
		// missing either used to end up
		// as the admin superuser: an emailless actor fell through the hub's gate
		// to Admin, and a subjectless one was never stashed, so the call went out
		// on the bare admin bearer. Being validly signed does not make such a
		// token usable. coreoidc verifies sig/iss/aud/exp but enforces neither
		// claim, so this check is the only thing that does.
		// The subject is an opaque identifier, so it is checked for blankness
		// rather than rewritten: a whitespace-only `sub` is as unattributable as
		// a missing one.
		if strings.TrimSpace(a.ID) == "" {
			o.challenge(w, http.StatusUnauthorized, metaURL, "invalid_token", connectScope, "bearer token has no subject claim; scrim requires one to attribute the call")
			return
		}
		if a.Email == "" {
			o.challenge(w, http.StatusUnauthorized, metaURL, "invalid_token", connectScope, "bearer token has no email claim; scrim requires one to attribute the call")
			return
		}
		// An address the identity provider has not verified is not one this
		// endpoint will act as: it may be someone else's, and an Open hub knows
		// people by address alone. 403, not 401: the
		// token is valid, and authorizing again yields the same claim until the
		// address is verified at the IdP, so a re-auth challenge would only loop.
		if !tokenEmailVerified(idt) {
			http.Error(w, "forbidden: the identity provider has not verified this account's email address (email_verified is not true); scrim acts as a person by their email and refuses an unverified one", http.StatusForbidden)
			return
		}
		r = r.WithContext(ctxWithActor(r.Context(), a))
		// Register the connection at CONNECT time (this runs on every request,
		// `initialize` included) so a client that has authorized but not yet
		// called a tool is already listed -- and revocable -- on the hub's
		// devices page. Fire-and-forget by construction: it returns immediately
		// and a hub failure never touches this request.
		o.registrar.Register(a)

		// The token's scopes ride the request context to the go-sdk receiving
		// middleware (scopegate.go), which re-checks every message against the
		// method and tool the SDK actually decoded. That check is the
		// authoritative one; the pre-check below exists to answer an
		// under-scoped call with a real HTTP 403 step-up challenge before
		// anything is dispatched.
		scopes := tokenScopeClaim(idt)
		r = r.WithContext(ctxWithGrantedScopes(r.Context(), scopes))
		next.ServeHTTP(w, r)
	})
}

// scopePrecheck answers an under-scoped call with a real HTTP 403 step-up
// challenge before anything is dispatched. It runs after authenticate, which
// put the token's scopes in the context; with none there, any call that needs
// a scope is refused.
func (o *oauthValidator) scopePrecheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metaURL := o.metadataURL(r)
		scopes, _ := grantedScopesFromContext(r.Context())

		// Scope pre-check: derive the single scope this request requires -- the
		// most-privileged across every message in the (possibly batched)
		// JSON-RPC body -- and check the already-verified token holds it. The
		// body is read strictly (scopegate.go): a body the SDK could read
		// differently is refused outright. It is restored so the SDK reads it
		// intact.
		bodyScope := o.bodyScope
		if bodyScope == nil {
			bodyScope = requiredScopeForBody
		}
		need, verdict := bodyScope(r)
		switch verdict {
		case bodyTooLarge:
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		case bodyUnreadable:
			http.Error(w, "could not read request body", http.StatusBadRequest)
			return
		case bodyAmbiguous:
			http.Error(w, "ambiguous JSON-RPC body: duplicate or case-variant keys, or data after the message", http.StatusBadRequest)
			return
		}
		if need != "" && !satisfiesScope(scopes, need) {
			o.challenge(w, http.StatusForbidden, metaURL, "insufficient_scope", need, "insufficient scope")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// challenge writes an RFC 6750 WWW-Authenticate: Bearer challenge and the given
// status. Parameters are emitted in a fixed order (error, scope,
// resource_metadata) so the header is deterministic for tests; the human body
// is a short, token-free message.
func (o *oauthValidator) challenge(w http.ResponseWriter, status int, metaURL, errCode, scope, msg string) {
	parts := make([]string, 0, 3)
	if errCode != "" {
		parts = append(parts, fmt.Sprintf("error=%q", errCode))
	}
	if scope != "" {
		parts = append(parts, fmt.Sprintf("scope=%q", scope))
	}
	parts = append(parts, fmt.Sprintf("resource_metadata=%q", metaURL))
	w.Header().Set("WWW-Authenticate", "Bearer "+strings.Join(parts, ", "))
	http.Error(w, msg, status)
}

// bearerToken extracts the token from an "Authorization: Bearer <token>" header.
// It returns ok=false for a missing, malformed, or non-Bearer scheme so the
// caller issues the no-credentials challenge.
func bearerToken(r *http.Request) (string, bool) {
	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(fields) != 2 || !strings.EqualFold(fields[0], "bearer") {
		return "", false
	}
	return fields[1], true
}

// tokenScopeClaim reads a verified token's `scope` claim as a space-delimited
// list (RFC 8693 / OAuth). strings.Fields drops empty entries and any whitespace
// run. A claims-decode error yields no scopes (deny by default).
func tokenScopeClaim(idt *coreoidc.IDToken) []string {
	var c struct {
		Scope string `json:"scope"`
	}
	if err := idt.Claims(&c); err != nil {
		return nil
	}
	return strings.Fields(c.Scope)
}

// actorFromToken derives the attribution actor from an ALREADY-VALIDATED OAuth
// token. The subject (`sub`) claim is the stable principal identifier and is
// read directly from the verified IDToken's exported Subject field (never
// re-decoded). Email and groups are decoded from the remaining claims, each
// INDEPENDENTLY: a decode failure on one never costs the other. Groups are a
// best-effort enrichment (at worst nil). Email is not optional: this function
// leaves it empty when the claim is missing, not a string, or padded with
// whitespace, and the middleware then refuses the token, since such an actor
// cannot be attributed.
func actorFromToken(idt *coreoidc.IDToken) actor {
	a := actor{ID: idt.Subject}
	// Decode email on its own single-field struct so an exotic `groups` shape
	// (e.g. a number array or an object) can never fail the unmarshal and drop a
	// perfectly valid email alongside it.
	var ec struct {
		Email string `json:"email"`
	}
	if idt.Claims(&ec) == nil {
		// Refused, not rewritten: an address the IdP issued with surrounding
		// whitespace is not the string an Open hub (and the browser OIDC plane,
		// which keeps the raw claim) matches owners and grants by. Leaving it
		// empty makes the middleware reject the token.
		if ec.Email != strings.TrimSpace(ec.Email) {
			ec.Email = ""
		}
		a.Email = ec.Email
	}
	a.Groups = tokenGroupsClaim(idt)
	a.ClientID = tokenClientIDClaim(idt)
	// The verifier has checked `iss` against the configured issuer, so this is
	// the issuer the subject belongs to.
	a.Issuer = idt.Issuer
	return a
}

// tokenEmailVerified reports whether a validated token's `email_verified`
// claim is true. It is read exactly as the hub's browser sign-in reads it: a
// JSON true, or the string "true" some identity providers send. A missing
// claim, false, any other value, or a claims-decode failure is unverified.
func tokenEmailVerified(idt *coreoidc.IDToken) bool {
	var c struct {
		EmailVerified json.RawMessage `json:"email_verified"`
	}
	if idt.Claims(&c) != nil {
		return false
	}
	switch string(c.EmailVerified) {
	case "true", `"true"`:
		return true
	}
	return false
}

// tokenClientIDClaim reads the OAuth client a validated token was minted for.
// `azp` (authorized party) is the standard OIDC claim naming it and is
// preferred; `client_id` is the fallback for authorization servers that emit
// only that (it is the JWT-access-token profile's spelling, RFC 9068). A
// claims-decode failure or neither claim present yields "", and the hub decides:
// an Accounts hub refuses an actor with no client, an Open hub keys it on the
// person's client-less connection.
func tokenClientIDClaim(idt *coreoidc.IDToken) string {
	var c struct {
		AZP      string `json:"azp"`
		ClientID string `json:"client_id"`
	}
	if err := idt.Claims(&c); err != nil {
		return ""
	}
	if c.AZP != "" {
		return c.AZP
	}
	return c.ClientID
}

// tokenGroupsClaim extracts the `groups` claim from a validated token. The
// standard OIDC shape is a JSON array; a deployment that instead emits it as a
// delimited string is handled defensively (the array decode fails, so a second
// pass splits the string via parseGroups). Any other JSON shape (a number array,
// an object, ...) fails both decodes and yields nil -- attribution degrades to
// no groups rather than dropping the actor. An empty or absent claim leaves
// Groups nil.
func tokenGroupsClaim(idt *coreoidc.IDToken) []string {
	var arr struct {
		Groups []string `json:"groups"`
	}
	if idt.Claims(&arr) == nil && len(arr.Groups) > 0 {
		return arr.Groups
	}
	var str struct {
		Groups string `json:"groups"`
	}
	if idt.Claims(&str) == nil {
		return parseGroups(str.Groups)
	}
	return nil
}

// forwardableGroups returns the groups that survive the trip to the hub, and
// how many do not. The header that carries them is split at commas, so a group
// named "a,admins" would arrive as a membership in "admins"; the hub trims each
// name, so " admins" would too; and a control character would make the whole
// request unsendable.
func forwardableGroups(groups []string) ([]string, int) {
	kept := slices.DeleteFunc(slices.Clone(groups), func(g string) bool {
		return g != strings.TrimSpace(g) || strings.ContainsFunc(g, func(r rune) bool { return r == ',' || unicode.IsControl(r) })
	})
	return kept, len(groups) - len(kept)
}

// toolScopes maps each MCP tool to the scope its invocation requires. Read tools
// (pure lookups, no state change) need scopeRead; mutating tools need scopeWrite.
// A tool absent from this map defaults to scopeWrite via requiredScope (fail
// closed: a newly-added tool requires the stronger scope until classified here).
var toolScopes = map[string]string{
	// read
	"guide":                  scopeRead,
	"list":                   scopeRead,
	"list_connected_servers": scopeRead,
	"link":                   scopeRead,
	"status":                 scopeRead,
	"snaps":                  scopeRead,
	"show_versions":          scopeRead,
	"list_files":             scopeRead,
	"read_file":              scopeRead,
	"list_grants":            scopeRead,
	"path":                   scopeRead,
	// canvas storage (#201, hub mode only)
	"canvas_capabilities": scopeRead,
	"list_comments":       scopeRead,
	"show_canvas":         scopeRead,
	"show_comments":       scopeRead,
	"comment_inbox":       scopeRead,
	"list_deleted":        scopeRead,
	"restore_deleted":     scopeWrite,
	"post_comment":        scopeWrite,
	"resolve_comment":     scopeWrite,
	"reopen_comment":      scopeWrite,
	"delete_comment":      scopeWrite,
	"acknowledge_comment": scopeWrite,
	"list_canvas_data":    scopeRead,
	"get_canvas_data":     scopeRead,
	// write
	"add":            scopeWrite,
	"rm":             scopeWrite,
	"snap":           scopeWrite,
	"revert":         scopeWrite,
	"copy_canvas":    scopeWrite,
	"write_file":     scopeWrite,
	"edit_file":      scopeWrite,
	"post_file":      scopeWrite,
	"share_canvas":   scopeWrite,
	"unshare_canvas": scopeWrite,
	"push":           scopeWrite,
	// canvas storage (#201, hub mode only)
	"set_canvas_data":    scopeWrite,
	"delete_canvas_data": scopeWrite,
	// canvas labels (hub mode only)
	"update_canvas_labels": scopeWrite,
}

// requiredScope returns the scope a tool call requires, defaulting an unmapped
// tool to scopeWrite (fail closed).
func requiredScope(tool string) string {
	if s, ok := toolScopes[tool]; ok {
		return s
	}
	return scopeWrite
}

// satisfiesScope reports whether a token's scopes satisfy a requirement. A
// scopeWrite grant satisfies a scopeRead requirement (write strictly dominates
// read); every other match is exact.
func satisfiesScope(scopes []string, need string) bool {
	for _, s := range scopes {
		if s == need {
			return true
		}
		if need == scopeRead && s == scopeWrite {
			return true
		}
	}
	return false
}

// parseGroups splits a comma-separated groups claim into a trimmed,
// empty-free slice (nil when there are none).
func parseGroups(raw string) []string {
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
