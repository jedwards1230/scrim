// Package oidc implements generic OpenID Connect login for the scrim hub's
// read access: an authorization-code flow (with state, nonce, and PKCE)
// against any discovery-compliant IdP, a signed session cookie minted after a
// verified ID token, a stateless per-attempt flow cookie binding the callback
// to the browser that started it, and RP-initiated logout that ends the IdP's
// session too rather than only scrim's.
//
// It is deliberately IdP-agnostic: everything is driven by the issuer's
// /.well-known/openid-configuration document, with nothing specific to any
// one provider in the code. Identity is keyed on the standard `sub` claim;
// any user the IdP authenticates is accepted on first login (auto-
// registration -- there is no local user database to pre-seed). The optional
// email/email_verified claims are not consulted for the access decision, so
// an IdP that returns email_verified=false does not lock anyone out; both are
// handed to the hub's account record (Config.UpsertAccount), where
// email_verified decides only whether the address may stand for the person
// (see internal/account).
package oidc

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	coreoidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	// SessionCookieName is the cookie carrying a signed, authenticated session
	// after a completed login. The hub read gate authenticates a request by
	// verifying this cookie (see SessionFromRequest); the SSE endpoint, an
	// ordinary GET, authenticates by the very same cookie.
	//
	// This and the other names here are the plain-HTTP ones. With SecureCookies
	// every one of them gets hostCookiePrefix (see cookieName).
	SessionCookieName = "scrim_session"
	// hostCookiePrefix makes a browser accept the cookie only from this exact
	// host, over HTTPS and for the whole site. Without it another site under the
	// same parent domain could plant a cookie of that name here, and so sign the
	// visitor in to an account of its choosing.
	hostCookiePrefix = "__Host-"
	// flowCookieName carries the signed per-attempt login state between
	// /auth/login and /auth/callback. It is short-lived and cleared the moment
	// the callback consumes it.
	flowCookieName = "scrim_oidc_flow"
	// idTokenCookieName carries the raw ID token from the completed login so
	// logout can present it to the IdP as `id_token_hint`. It lives in its OWN
	// cookie rather than inside the session cookie deliberately: an ID token
	// carrying many group claims can be a kilobyte or more, and browsers
	// SILENTLY DROP an oversized cookie. Kept separate, an ID token too large
	// to store costs a smoother logout (see maxIDTokenCookieBytes) and nothing
	// else; folded into the session cookie it would break login itself.
	idTokenCookieName = "scrim_oidc_idt" //nolint:gosec // G101: a cookie NAME, not a credential; flagged only for containing "Token"

	// LoginPath initiates the auth-code flow; CallbackPath is the fixed
	// redirect URI the IdP returns to (it must match the redirect URL
	// registered with the IdP); LogoutPath clears the local session and, when
	// the IdP advertises an end-session endpoint, hands the browser on to it.
	// The hub read gate exempts exactly these three paths so an
	// unauthenticated browser can actually reach the login flow.
	LoginPath    = "/auth/login"
	CallbackPath = "/auth/callback"
	LogoutPath   = "/auth/logout"

	// flowTTL bounds how long a started login may sit before its callback: long
	// enough for a human to complete an IdP login (including MFA), short enough
	// that a leaked flow cookie is useless soon after.
	flowTTL = 10 * time.Minute

	// maxCookieBytes caps the value of the session and flow cookies, for the
	// reason below.
	maxCookieBytes = 3500
	// maxNameBytes and maxEmailBytes bound the profile claims a login keeps. An
	// address can't be longer than 254 bytes (RFC 5321).
	maxNameBytes  = 256
	maxEmailBytes = 254

	// maxIDTokenCookieBytes caps the retained-ID-token cookie's value. RFC 6265
	// only obliges a user agent to keep 4096 bytes per cookie counting name,
	// value, and attributes, and a browser over that limit drops the cookie
	// without telling anyone. The headroom below 4096 covers the name and the
	// Path/Max-Age/HttpOnly/Secure/SameSite attributes. Over the cap the token
	// simply isn't retained: logout still reaches the IdP, just without an
	// id_token_hint (see HandleLogout).
	maxIDTokenCookieBytes = 3500
)

// Config is the resolved OIDC configuration for a hub. It is populated from
// the hub's flags/env (see internal/cli) and validated by New.
type Config struct {
	// IssuerURL is the OIDC issuer; its /.well-known/openid-configuration is
	// fetched at startup to discover the authorization, token, and JWKS
	// endpoints. Required.
	IssuerURL string
	// ClientID and ClientSecret are the confidential client's credentials as
	// registered with the IdP. Both required.
	ClientID     string
	ClientSecret string //nolint:gosec // G117: operator-supplied config field, not a hardcoded secret
	// RedirectURL is the full external URL of CallbackPath (e.g.
	// https://scrim.example.com/auth/callback). It must be provided explicitly
	// -- behind a TLS-terminating proxy the hub cannot reliably derive its own
	// external scheme/host -- and must exactly match what is registered with
	// the IdP. Required.
	RedirectURL string
	// PostLogoutRedirectURL is an OPTIONAL full external URL the IdP sends the
	// browser back to after RP-initiated logout (OIDC RP-Initiated Logout 1.0
	// §2). Leave it EMPTY unless the URL is registered with the IdP as a valid
	// post-logout redirect: providers reject an unregistered value with an
	// error page, which is a worse logout than the provider's own "you are
	// logged out" page. Empty (the default) omits the parameter entirely and
	// needs no IdP-side registration.
	PostLogoutRedirectURL string
	// Scopes requested at authorization. "openid" is always included by New
	// even if absent here. Defaults to {"openid","profile","email"} upstream.
	Scopes []string
	// SessionSecret is the HMAC key for the session and flow cookies. If empty,
	// New generates a random one -- sessions then do not survive a hub restart
	// (a fresh key invalidates old cookies), which is a safe default, just not
	// a persistent one. Provide a stable secret to persist sessions across
	// restarts / replicas.
	SessionSecret []byte //nolint:gosec // G117: operator-supplied config field, not a hardcoded secret
	// SessionTTL is the session's IDLE window, not an absolute lifetime: a
	// session expires once it has gone unused for this long, and every
	// authenticated request slides the deadline out again (see the hub's
	// renewal path, which re-issues this cookie alongside the registry
	// record). Defaults to DefaultSessionTTL.
	SessionTTL time.Duration
	// SessionMaxLifetime is the absolute cap on a session, measured from the
	// moment it was created: renewal may never push a session past it, so a
	// session kept continuously warm still ends and its holder
	// re-authenticates. Defaults to DefaultSessionMaxLifetime; a negative
	// value disables the cap.
	SessionMaxLifetime time.Duration
	// SecureCookies sets the Secure attribute on issued cookies. It should be
	// true in production (the hub is served over TLS by its proxy); it exists
	// as a knob only so a plain-HTTP local test deployment can turn it off.
	SecureCookies bool
	// LogAuthFailure, if non-nil, is called with a COARSE, static reason on an
	// authentication failure (e.g. "callback: state mismatch"). Reasons never
	// contain tokens, URLs, claim values, or any request-derived text -- the
	// caller wires this to the hub's scrubbed logging surface.
	LogAuthFailure func(reason string)
	// RegisterSession, if non-nil, records a completed login in the hub's
	// server-side session registry (internal/session) so it can be listed on
	// the devices page and revoked before its cookie expires. It is called
	// with the minted Session (its ID already set), the browser's User-Agent
	// string, and the cookie's expiry -- BEFORE the session cookie is set, and
	// FAIL-CLOSED: an error aborts the login rather than issuing a cookie no
	// registry knows about (which would be unrevocable by construction). The
	// User-Agent is the only request-derived value passed; no IP address is
	// ever handed over.
	//
	// Nil leaves sessions unregistered: the cookie still carries an id, and
	// there is simply nothing to consult. That is the standalone-oidc case
	// (this package's own tests); the hub always wires it.
	RegisterSession func(sess Session, userAgent string, expiry time.Time) error
	// SessionStarted, if non-nil, is called right after a login's session cookie
	// was set, once per session, to set cookies that belong to that session. r is
	// the callback, with whatever cookies the browser had before.
	SessionStarted func(w http.ResponseWriter, r *http.Request, sess Session, expiry time.Time)
	// EndSession, if non-nil, is called on logout with the session id being
	// signed out, so the registry entry goes away at the same moment the
	// cookie does. Best-effort by contract: logout has already cleared the
	// cookie and must still reach the IdP.
	EndSession func(id string)
	// UpsertAccount, if non-nil, creates or refreshes the person's
	// authoritative account record (internal/account) from the verified ID
	// token's claims. It runs after the token verifies and BEFORE the session
	// is registered or any cookie is set, and it is FAIL-CLOSED like
	// RegisterSession: any error aborts the login. Returning an error that
	// wraps ErrAccountDisabled refuses the login as a disabled account (403)
	// rather than as a server failure (500).
	//
	// Nil records nothing -- the standalone-oidc case; the hub always wires it.
	UpsertAccount func(p Profile) error
	// OnLogin, if non-nil, is called after a successful login with the
	// authenticated principal's email, display name, and groups, so the hub can
	// feed its principal registry. It keeps oidc decoupled from the registry (a
	// nil-safe hook, not an import). Called synchronously in HandleCallback
	// after the session is minted; it must not block.
	OnLogin func(email, name string, groups []string)
	// OnStepUp, if non-nil, enables step-up re-authentication (see stepup.go)
	// and is what a completed one hands over to: it is called from the
	// callback, after every check has passed, with the response writer, so the
	// action the step-up gated is performed -- and its result rendered -- in
	// that one response. Nil leaves BeginStepUp refusing with
	// ErrStepUpUnavailable and every callback a plain login.
	OnStepUp func(w http.ResponseWriter, r *http.Request, su StepUp)
	// OnFreshLogin, if non-nil, enables fresh logins (see freshlogin.go) and
	// is what a completed one hands over to, from the callback, after every
	// check has passed and the account has been recorded. Nil leaves
	// BeginFreshLogin refusing with ErrFreshLoginUnavailable.
	OnFreshLogin func(w http.ResponseWriter, r *http.Request, fl FreshLogin)
}

// Profile is the identity a completed login asserts, taken from the verified
// ID token, as handed to Config.UpsertAccount.
type Profile struct {
	Subject string
	Email   string
	// EmailVerified is the token's email_verified claim. A missing claim, or a
	// value that is neither a JSON boolean nor the string "true"/"false", is
	// false -- an address is never treated as verified by default.
	EmailVerified bool
	Name          string
	Groups        []string
}

// ErrAccountDisabled is what Config.UpsertAccount wraps to refuse the login of
// an account the hub has disabled.
var ErrAccountDisabled = errors.New("oidc: account is disabled")

// DefaultSessionTTL is the IDLE window used when Config.SessionTTL is zero: a
// week of inactivity ends a session. It is deliberately generous because it is
// no longer an absolute lifetime -- an active user is never signed out by it,
// and DefaultSessionMaxLifetime is what bounds a session that never goes idle.
const DefaultSessionTTL = 7 * 24 * time.Hour

// DefaultSessionMaxLifetime is the absolute cap used when
// Config.SessionMaxLifetime is zero: however continuously a session is used,
// thirty days after it was created its holder authenticates again.
const DefaultSessionMaxLifetime = 30 * 24 * time.Hour

// SessionPolicy resolves the idle window and the absolute cap from cfg,
// applying the defaults. A negative SessionMaxLifetime means "no cap" and is
// returned as a non-positive duration, which every consumer reads that way.
// It is exported because the hub builds its session registry (which owns
// CreatedAt, and therefore the cap) before it builds the Authenticator, and
// the two must resolve the same policy from the same config.
func (c Config) SessionPolicy() (idle, max time.Duration) {
	idle = c.SessionTTL
	if idle <= 0 {
		idle = DefaultSessionTTL
	}
	max = c.SessionMaxLifetime
	if max == 0 {
		max = DefaultSessionMaxLifetime
	}
	return idle, max
}

// minSessionSecretLen is the smallest operator-supplied SessionSecret New
// accepts; it matches the size of the key New generates when none is given.
const minSessionSecretLen = 32

// Authenticator holds the discovered OIDC endpoints, the OAuth2 client
// config, the ID-token verifier, and the cookie signer. It is safe for
// concurrent use by multiple request handlers.
type Authenticator struct {
	oauth2   oauth2.Config
	verifier *coreoidc.IDTokenVerifier

	// endSessionEndpoint is the IdP's RP-initiated-logout endpoint, taken from
	// the DISCOVERY document (`end_session_endpoint`) -- never assembled from a
	// provider-specific URL shape, which is what keeps this package portable
	// across IdPs. Empty when the issuer advertises none, in which case logout
	// is local-only (see HandleLogout).
	endSessionEndpoint string
	// postLogoutRedirectURL mirrors Config.PostLogoutRedirectURL: empty means
	// the parameter is omitted from the logout request.
	postLogoutRedirectURL string

	// sessionSigner and flowSigner are keyed from the same secret but carry
	// distinct domain tags ("session" vs "flow"), so a session cookie can never
	// verify as a flow cookie or vice versa (domain separation, #38 review).
	sessionSigner signer
	flowSigner    signer
	// idTokenSigner is keyed from the same secret under its own domain tag, so
	// the retained-ID-token cookie can never verify as a session or flow cookie.
	idTokenSigner signer
	// freshSigner signs the fresh-login flow cookie (freshlogin.go) under its
	// own domain, so it can never verify as a login flow cookie or vice versa.
	freshSigner signer

	// sessionTTL is the idle window and sessionMax the absolute cap from
	// creation (non-positive = uncapped); see Config.SessionPolicy.
	sessionTTL      time.Duration
	sessionMax      time.Duration
	secure          bool
	logFailure      func(reason string)
	onLogin         func(email, name string, groups []string)
	upsertAccount   func(p Profile) error
	registerSession func(sess Session, userAgent string, expiry time.Time) error
	sessionStarted  func(w http.ResponseWriter, r *http.Request, sess Session, expiry time.Time)
	endSession      func(id string)
	onStepUp        func(w http.ResponseWriter, r *http.Request, su StepUp)
	onFreshLogin    func(w http.ResponseWriter, r *http.Request, fl FreshLogin)

	// stepUps holds the step-ups started and not yet completed (stepup.go).
	stepUps stepUpStore

	// now is time.Now in production; overridable in tests for deterministic
	// expiry.
	now func() time.Time
}

// New validates cfg, performs OIDC discovery against cfg.IssuerURL, and
// returns a ready Authenticator. It FAILS CLOSED: any missing required field,
// or a discovery failure, returns an error so the hub never starts a server
// that is "OIDC configured" but not actually enforcing it. Discovery is
// bounded by a short timeout derived from ctx so a hung IdP cannot hang hub
// startup indefinitely.
func New(ctx context.Context, cfg Config) (*Authenticator, error) {
	if cfg.IssuerURL == "" {
		return nil, errors.New("oidc: issuer URL is required")
	}
	if cfg.ClientID == "" {
		return nil, errors.New("oidc: client ID is required")
	}
	if cfg.ClientSecret == "" {
		return nil, errors.New("oidc: client secret is required")
	}
	if cfg.RedirectURL == "" {
		return nil, errors.New("oidc: redirect URL is required")
	}
	// The redirect URL is what the hub hands the IdP and what the IdP sends the
	// browser back to, so it must be a real absolute URL with a host (e.g.
	// https://scrim.example.com/auth/callback). Reject a relative or
	// host-less value at boot -- failing closed on misconfiguration rather
	// than starting a hub whose login flow can never complete. The path is
	// left unchecked on purpose so a prefix-stripping proxy (external
	// /prefix/auth/callback -> hub /auth/callback) still works.
	if u, err := url.Parse(cfg.RedirectURL); err != nil {
		return nil, fmt.Errorf("oidc: parsing redirect URL: %w", err)
	} else if !u.IsAbs() || u.Host == "" {
		return nil, fmt.Errorf("oidc: redirect URL %q must be absolute with a host (e.g. https://host/auth/callback)", cfg.RedirectURL)
	}

	// A post-logout redirect, when configured, is handed to the IdP and is what
	// the browser is sent to afterwards, so it gets the same absolute-URL check
	// the redirect URL gets -- a relative or host-less value could never work
	// and is better refused at boot than at the first logout.
	if cfg.PostLogoutRedirectURL != "" {
		u, err := url.Parse(cfg.PostLogoutRedirectURL)
		if err != nil {
			return nil, fmt.Errorf("oidc: parsing post-logout redirect URL: %w", err)
		}
		if !u.IsAbs() || u.Host == "" {
			return nil, fmt.Errorf("oidc: post-logout redirect URL %q must be absolute with a host (e.g. https://host/)", cfg.PostLogoutRedirectURL)
		}
	}

	discoveryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	provider, err := coreoidc.NewProvider(discoveryCtx, cfg.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("oidc: discovery against issuer failed: %w", err)
	}

	// RP-initiated logout is DISCOVERED, never constructed: `end_session_endpoint`
	// is read straight out of the issuer's discovery document, so this package
	// stays free of any provider-specific URL shape and works against whichever
	// IdP the deployment points at.
	//
	// An issuer that advertises NO end-session endpoint is fine and expected
	// (the field is optional in OpenID Provider Metadata) -- logout then clears
	// the local session only. An issuer that advertises an unusable one is a
	// broken discovery document, and is refused at boot for the same
	// fail-closed reason a discovery failure is: an operator should learn about
	// it at startup, not from a logout that quietly does half its job.
	var meta struct {
		EndSessionEndpoint string `json:"end_session_endpoint"`
	}
	if err := provider.Claims(&meta); err != nil {
		return nil, fmt.Errorf("oidc: reading issuer metadata: %w", err)
	}
	if meta.EndSessionEndpoint != "" {
		u, err := url.Parse(meta.EndSessionEndpoint)
		if err != nil {
			return nil, fmt.Errorf("oidc: parsing discovered end_session_endpoint: %w", err)
		}
		if !u.IsAbs() || u.Host == "" {
			return nil, fmt.Errorf("oidc: discovered end_session_endpoint %q is not an absolute URL with a host", meta.EndSessionEndpoint)
		}
	}

	// The session secret keys the HMAC over every session and flow cookie. An
	// operator-supplied one must carry real entropy, so a non-empty value
	// shorter than the generated 32-byte size is rejected at startup rather
	// than quietly signing cookies with a weak key -- fail closed, matching
	// the repo's secure-by-default rule. An empty value is the sanctioned
	// "generate one for me" path (non-persistent across restarts).
	secret := cfg.SessionSecret
	switch {
	case len(secret) == 0:
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, fmt.Errorf("oidc: generating session secret: %w", err)
		}
	case len(secret) < minSessionSecretLen:
		return nil, fmt.Errorf("oidc: session secret must be at least %d bytes when provided (got %d)", minSessionSecretLen, len(secret))
	}

	ttl, maxLife := cfg.SessionPolicy()

	return &Authenticator{
		oauth2: oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			Endpoint:     provider.Endpoint(),
			RedirectURL:  cfg.RedirectURL,
			Scopes:       withOpenID(cfg.Scopes),
		},
		verifier:              provider.Verifier(&coreoidc.Config{ClientID: cfg.ClientID}),
		endSessionEndpoint:    meta.EndSessionEndpoint,
		postLogoutRedirectURL: cfg.PostLogoutRedirectURL,
		sessionSigner:         signer{key: secret, domain: "session"},
		flowSigner:            signer{key: secret, domain: "flow"},
		idTokenSigner:         signer{key: secret, domain: "idtoken"},
		freshSigner:           signer{key: secret, domain: "fresh"},
		sessionTTL:            ttl,
		sessionMax:            maxLife,
		secure:                cfg.SecureCookies,
		logFailure:            cfg.LogAuthFailure,
		onLogin:               cfg.OnLogin,
		upsertAccount:         cfg.UpsertAccount,
		registerSession:       cfg.RegisterSession,
		sessionStarted:        cfg.SessionStarted,
		endSession:            cfg.EndSession,
		onStepUp:              cfg.OnStepUp,
		onFreshLogin:          cfg.OnFreshLogin,
		now:                   time.Now,
	}, nil
}

// AuthorizationOrigin is the origin (scheme://host[:port]) of the IdP's
// authorization endpoint, for a page whose form is redirected there to allow in
// its Content-Security-Policy. It comes from the discovery document, so it is
// returned only when it is plain enough to be one CSP source and nothing more:
// http(s), and a host of letters, digits, dots, hyphens and underscores. (Go
// accepts ";" and "," in a URL's host.) Otherwise it is "".
func (a *Authenticator) AuthorizationOrigin() string {
	u, err := url.Parse(a.oauth2.Endpoint.AuthURL)
	if err != nil || !cspOrigin.MatchString(u.Scheme+"://"+u.Host) {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

var cspOrigin = regexp.MustCompile(`^https?://[A-Za-z0-9._-]+(:[0-9]+)?$`)

// withOpenID returns scopes with "openid" guaranteed present (it is mandatory
// for an OIDC request) and, when the caller passed nothing, a sensible
// default set.
func withOpenID(scopes []string) []string {
	if len(scopes) == 0 {
		return []string{coreoidc.ScopeOpenID, "profile", "email"}
	}
	for _, s := range scopes {
		if s == coreoidc.ScopeOpenID {
			return scopes
		}
	}
	return append([]string{coreoidc.ScopeOpenID}, scopes...)
}

// SessionFromRequest reports whether r carries a valid, unexpired,
// correctly-signed session cookie, returning the authenticated Session (subject
// plus the captured email/name/groups claims) when it does. It is the hub read
// gate's authentication check and never mutates r or w.
func (a *Authenticator) SessionFromRequest(r *http.Request) (Session, bool) {
	cookie, err := r.Cookie(a.cookieName(SessionCookieName))
	if err != nil {
		return Session{}, false
	}
	sess, err := a.sessionSigner.decodeSession(cookie.Value, a.now())
	if err != nil {
		return Session{}, false
	}
	return sess, true
}

// HandleLogin initiates the authorization-code flow: it mints fresh state,
// nonce, and a PKCE verifier, stores them (with the sanitized post-login
// return path) in a signed, short-lived flow cookie, and redirects the
// browser to the IdP's authorization endpoint carrying the state, nonce, and
// S256 PKCE challenge.
func (a *Authenticator) HandleLogin(w http.ResponseWriter, r *http.Request) {
	state, err := randToken()
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "login: generating state")
		return
	}
	nonce, err := randToken()
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "login: generating nonce")
		return
	}
	verifier := oauth2.GenerateVerifier()
	returnTo := sanitizeReturnTo(r.URL.Query().Get("return_to"))

	fs := flowState{State: state, Nonce: nonce, Verifier: verifier, ReturnTo: returnTo}
	value := a.flowSigner.encodeFlow(fs, a.now().Add(flowTTL))
	if len(value) > maxCookieBytes {
		// The browser would drop the cookie and the callback would fail. Land on
		// the gallery instead.
		fs.ReturnTo = "/"
		value = a.flowSigner.encodeFlow(fs, a.now().Add(flowTTL))
	}
	a.setCookie(w, flowCookieName, value, flowTTL)
	a.clearOldNames(w, r)

	authURL := a.oauth2.AuthCodeURL(state,
		coreoidc.Nonce(nonce),
		oauth2.S256ChallengeOption(verifier),
	)
	http.Redirect(w, r, authURL, http.StatusFound)
}

// HandleCallback completes the flow: it reads and clears the flow cookie,
// rejects any callback whose state does not match the cookie, exchanges the
// code for tokens (presenting the PKCE verifier), verifies the ID token's
// signature/issuer/audience/expiry via JWKS, checks its nonce against the
// cookie, and -- only then -- mints the session cookie and redirects to the
// stored return path. Every failure branch is fail-closed: no session is
// issued.
//
// It also retains the raw ID token in its own signed cookie so logout can
// present it to the IdP as `id_token_hint`; failing to retain it degrades
// logout's smoothness, never the login (see setIDTokenCookie).
//
// The same redirect URI also completes a step-up (stepup.go): a callback whose
// state names a pending step-up is handed to completeStepUp instead, and
// never mints a session; so is a fresh login's (freshlogin.go). Sharing the URI is deliberate -- it is the one the
// operator already registered with the IdP, so step-up needs no IdP-side
// configuration change.
func (a *Authenticator) HandleCallback(w http.ResponseWriter, r *http.Request) {
	if a.onStepUp != nil {
		if p, ok := a.stepUps.take(r.URL.Query().Get("state")); ok {
			a.completeStepUp(w, r, p)
			return
		}
	}
	// A fresh login (freshlogin.go) shares the redirect URI too: its callback
	// is recognised by a fresh-login cookie whose state the IdP returned, and
	// it never mints a session either.
	if a.onFreshLogin != nil {
		if ff, ok := a.freshFlowFor(r); ok {
			a.completeFreshLogin(w, r, ff)
			return
		}
	}

	// Clear the single-use flow cookie unconditionally: whether this callback
	// succeeds or fails, its state/nonce/verifier must not be replayable.
	a.clearCookie(w, flowCookieName)

	cookie, err := r.Cookie(a.cookieName(flowCookieName))
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, "callback: missing flow cookie")
		return
	}
	fs, err := a.flowSigner.decodeFlow(cookie.Value, a.now())
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, "callback: invalid or expired flow cookie")
		return
	}

	if errParam := r.URL.Query().Get("error"); errParam != "" {
		a.fail(w, r, http.StatusUnauthorized, "callback: identity provider returned an error")
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("state")), []byte(fs.State)) != 1 {
		a.fail(w, r, http.StatusBadRequest, "callback: state mismatch")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		a.fail(w, r, http.StatusBadRequest, "callback: missing authorization code")
		return
	}

	// Bound the outbound calls to the IdP (token endpoint exchange, then JWKS
	// fetch during Verify) so a slow or hung IdP can't pin this handler open
	// indefinitely; derive from the request context so a client disconnect
	// still cancels promptly.
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	token, err := a.oauth2.Exchange(ctx, code, oauth2.VerifierOption(fs.Verifier))
	if err != nil {
		a.fail(w, r, http.StatusUnauthorized, "callback: token exchange failed")
		return
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		a.fail(w, r, http.StatusUnauthorized, "callback: no id_token in token response")
		return
	}
	idToken, err := a.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		a.fail(w, r, http.StatusUnauthorized, "callback: id_token verification failed")
		return
	}
	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(fs.Nonce)) != 1 {
		a.fail(w, r, http.StatusUnauthorized, "callback: nonce mismatch")
		return
	}
	if idToken.Subject == "" {
		a.fail(w, r, http.StatusUnauthorized, "callback: id_token has no subject")
		return
	}

	// Capture the profile claims the hub's ownership + grant enforcement needs.
	// The ACCESS decision still keys on `sub` only (auto-registration; any
	// subject the IdP authenticated is accepted, and email_verified does not
	// gate the login -- an IdP returning email_verified=false locks nobody
	// out; it only stops that address binding to the account, see
	// internal/account). email/name/groups are best-effort profile data: an
	// IdP that omits any of them yields empty fields, never a failed login.
	var claims struct {
		Email         string    `json:"email"`
		EmailVerified claimBool `json:"email_verified"`
		Name          string    `json:"name"`
		Groups        []string  `json:"groups"`
	}
	// A claims-extraction error is non-fatal: the token already verified, so
	// keep whatever decoded rather than rejecting an authenticated user. (An
	// email that failed to decode is empty, and an empty email binds nothing
	// however email_verified decoded.)
	_ = idToken.Claims(&claims)
	claims.Name, claims.Email = boundProfile(claims.Name, claims.Email)

	// Create or refresh the person's account record BEFORE anything is
	// registered or set, and fail the login if that fails: the record is what
	// the hub's disable switch and email binding read, so a login it does not
	// know about must not complete. A disabled account is refused here with a
	// 403 -- the gate would refuse its session on the very next request anyway.
	if a.upsertAccount != nil {
		err := a.upsertAccount(Profile{
			Subject:       idToken.Subject,
			Email:         claims.Email,
			EmailVerified: bool(claims.EmailVerified),
			Name:          claims.Name,
			Groups:        claims.Groups,
		})
		if errors.Is(err, ErrAccountDisabled) {
			a.fail(w, r, http.StatusForbidden, "callback: account is disabled")
			return
		}
		if err != nil {
			a.fail(w, r, http.StatusInternalServerError, "callback: recording account failed")
			return
		}
	}

	// Mint the session id the cookie will carry and the registry will key on.
	// It is generated here, alongside the cookie it lives in, so there is
	// exactly one place a session comes into existence.
	sid, err := randToken()
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, "callback: generating session id")
		return
	}
	sess := Session{
		ID:      sid,
		Subject: idToken.Subject,
		Email:   claims.Email,
		Name:    claims.Name,
		Groups:  claims.Groups,
	}

	// The initial deadline is one idle window out, but never beyond the
	// absolute cap -- an operator who configures an idle window longer than
	// the cap gets the cap, rather than a first session that outlives every
	// renewed one. (session.Store applies the same clamp on its own record,
	// from the same resolved policy.)
	now := a.now()
	expiry := now.Add(a.sessionTTL)
	if a.sessionMax > 0 && a.sessionTTL > a.sessionMax {
		expiry = now.Add(a.sessionMax)
	}

	value := a.sessionSigner.encodeSession(sess, expiry)
	if len(value) > maxCookieBytes {
		sess.Groups, sess.GroupsOmitted = nil, true
		value = a.sessionSigner.encodeSession(sess, expiry)
	}
	// JSON escapes some characters to six bytes, so a name within its limit can
	// still be too long here. It is only for display.
	if len(value) > maxCookieBytes {
		sess.Name = ""
		value = a.sessionSigner.encodeSession(sess, expiry)
	}
	if len(value) > maxCookieBytes {
		a.fail(w, r, http.StatusInternalServerError, "callback: the profile is too large for a session cookie")
		return
	}

	// Record the sign-in BEFORE handing out the cookie, and fail the login if
	// that fails. A cookie whose id no registry knows about authenticates
	// nothing (the gate rejects it), so issuing one anyway would look like a
	// successful login that immediately bounces back to /auth/login -- far
	// worse than a plain, honest failure.
	if a.registerSession != nil {
		if err := a.registerSession(sess, r.UserAgent(), expiry); err != nil {
			a.fail(w, r, http.StatusInternalServerError, "callback: recording session failed")
			return
		}
	}

	a.setCookie(w, SessionCookieName, value, expiry.Sub(now))
	if a.sessionStarted != nil {
		a.sessionStarted(w, r, sess, expiry)
	}

	// The new cookie replaces the one this browser had, so nobody could sign
	// that session out by logging out any more. End it.
	if old, ok := a.SessionFromRequest(r); ok && a.endSession != nil {
		a.endSession(old.ID)
	}

	// Retain the raw ID token for logout's id_token_hint. Deliberately AFTER
	// the session cookie and deliberately non-fatal: the user is authenticated
	// either way, and an unretained token only costs the IdP an extra logout
	// confirmation prompt.
	a.setIDTokenCookie(w, rawIDToken, expiry)

	// Feed the principal registry (display/autocomplete only; never consulted
	// by enforcement). Nil-safe and best-effort by contract -- a registry write
	// must never break a completed login.
	if a.onLogin != nil {
		a.onLogin(claims.Email, claims.Name, claims.Groups)
	}

	http.Redirect(w, r, sanitizeReturnTo(fs.ReturnTo), http.StatusFound)
}

// HandleLogout performs RP-initiated logout (OIDC RP-Initiated Logout 1.0):
// it clears scrim's own cookies and then hands the browser to the IdP's
// discovered end-session endpoint so the IdP session ends too. Clearing only
// the local session is NOT a logout while the IdP's SSO cookie survives -- the
// next request is silently re-authenticated, which reads to a user as "the
// logout button just refreshed me back in".
//
// It is registered POST-only (see routes.go): a plain GET logout is CSRF-able
// (any page could force a logout via an <img> or link), so the route requires
// POST and the mux answers a GET with 405.
//
// Two deliberate conditions on the hop to the IdP:
//
//   - No valid session, no hop. SameSite=Lax already withholds the session
//     cookie from a cross-site POST, so a forged logout arrives session-less;
//     answering it locally keeps scrim from being usable as an open "end this
//     person's IdP session" redirector. A stale or malformed cookie the
//     browser did send is still cleared.
//   - No discovered endpoint, no hop. An issuer advertising no
//     end_session_endpoint cannot be logged out of remotely; scrim clears what
//     it owns rather than guessing a provider-shaped URL.
func (a *Authenticator) HandleLogout(w http.ResponseWriter, r *http.Request) {
	// SameSite=Lax still sends the cookies with a POST from another host under
	// the same parent domain. A browser says so; one that says nothing (plain
	// HTTP, or an old one) is let through, since this is the way out.
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		a.fail(w, r, http.StatusForbidden, "logout: request from another site")
		return
	}

	// Read both cookies before clearing, so the hint survives the clear.
	sess, hadSession := a.SessionFromRequest(r)
	hint := a.idTokenHint(r)

	// Clear only what the browser sent. A POST from another site arrives
	// without the cookies, and must not remove them.
	for _, name := range []string{SessionCookieName, idTokenCookieName} {
		if _, err := r.Cookie(a.cookieName(name)); err == nil {
			a.clearCookie(w, name)
		}
	}

	// Revoke server-side too. Clearing the cookie only ends the session in the
	// browser that asked; dropping the registry entry ends it for a copy of
	// that cookie taken anywhere else, which is the whole point of keeping a
	// registry. Best-effort by contract (the hook swallows its own errors):
	// logout must still reach the IdP either way.
	if hadSession && a.endSession != nil {
		a.endSession(sess.ID)
	}

	if !hadSession || a.endSessionEndpoint == "" {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	http.Redirect(w, r, a.endSessionURL(hint), http.StatusFound)
}

// endSessionURL builds the IdP logout URL, preserving any query the discovered
// endpoint already carries. hint is the raw ID token, or "" when none was
// retained.
//
// post_logout_redirect_uri is sent ONLY when the operator configured one:
// providers validate it against a per-client registration list and answer an
// unregistered value with an error page. Omitted, the IdP ends the session and
// shows its own logged-out page -- a plainer landing, but one that needs no
// IdP-side registration and cannot fail that way.
func (a *Authenticator) endSessionURL(hint string) string {
	// Parsed and rejected at boot (see New), so this cannot fail here; the
	// guard exists so a future refactor can't turn that into a panic.
	u, err := url.Parse(a.endSessionEndpoint)
	if err != nil {
		return "/"
	}
	q := u.Query()
	if hint != "" {
		q.Set("id_token_hint", hint)
	} else {
		// client_id identifies the RP when no id_token_hint is available (OIDC
		// RP-Initiated Logout 1.0 §2). Alongside a hint it is redundant and
		// MUST agree with the token, so it is sent only in the hint-less case.
		q.Set("client_id", a.oauth2.ClientID)
	}
	if a.postLogoutRedirectURL != "" {
		q.Set("post_logout_redirect_uri", a.postLogoutRedirectURL)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// boundProfile limits the name and address a sign-in keeps. Both go in the
// account record, and a browser login's go in its cookie too, where a value that
// doesn't fit would lock the person out. Half an address is somebody else's, so
// an overlong one is dropped.
func boundProfile(name, email string) (string, string) {
	if len(name) > maxNameBytes {
		name = strings.ToValidUTF8(name[:maxNameBytes], "")
	}
	if len(email) > maxEmailBytes {
		email = ""
	}
	return name, email
}

// setIDTokenCookie stores raw for later use as an id_token_hint, signed under
// the idtoken domain and expiring with the session it belongs to -- expiry is
// passed in rather than recomputed so it tracks the session's SLID deadline,
// not a fresh idle window. An empty token, or one whose signed cookie would
// exceed maxIDTokenCookieBytes, is skipped: browsers drop an oversized cookie
// silently, so declining to set it is the difference between a logout without
// a hint (fine -- the IdP prompts instead) and a mystery. The skip is reported
// through the coarse failure log so it stays diagnosable.
func (a *Authenticator) setIDTokenCookie(w http.ResponseWriter, raw string, expiry time.Time) {
	if raw == "" {
		return
	}
	value := a.idTokenSigner.encodeIDToken(raw, expiry)
	if len(value) > maxIDTokenCookieBytes {
		if a.logFailure != nil {
			a.logFailure("login: id_token too large to retain for logout hint")
		}
		return
	}
	a.setCookie(w, idTokenCookieName, value, expiry.Sub(a.now()))
}

// RenewSession re-issues the session cookie for sess with a later expiry, so
// the cookie's own signed deadline never becomes the binding constraint once
// the hub's registry has slid the session's. It re-signs the SAME claims --
// renewal extends a session, it never re-authenticates or re-reads the IdP --
// and slides the retained id_token cookie alongside it, by re-encoding the
// raw token already held in r under the new expiry.
//
// The id_token half is best-effort by construction: if that cookie is absent,
// tampered with, or already lapsed there is simply nothing to re-encode, and
// a session that outlives its hint costs only an extra IdP confirmation
// prompt at logout. It is slid rather than dropped precisely so that cost is
// not paid on every long-lived session.
//
// The caller decides WHEN to renew (the hub throttles it through
// session.TouchInterval); this method only writes the cookies.
func (a *Authenticator) RenewSession(w http.ResponseWriter, r *http.Request, sess Session, expiry time.Time) {
	maxAge := expiry.Sub(a.now())
	if maxAge <= 0 {
		return
	}
	a.setCookie(w, SessionCookieName, a.sessionSigner.encodeSession(sess, expiry), maxAge)
	if raw := a.idTokenHint(r); raw != "" {
		a.setIDTokenCookie(w, raw, expiry)
	}
}

// idTokenHint returns the retained raw ID token from r, or "" if the cookie is
// absent, tampered with, signed for another domain, or expired. Every failure
// is the same empty result: a missing hint is a degraded logout, never a
// failed one.
func (a *Authenticator) idTokenHint(r *http.Request) string {
	cookie, err := r.Cookie(a.cookieName(idTokenCookieName))
	if err != nil {
		return ""
	}
	raw, err := a.idTokenSigner.decodeIDToken(cookie.Value, a.now())
	if err != nil {
		return ""
	}
	return raw
}

// claimBool decodes a boolean claim that some IdPs send as a JSON string
// ("true"/"false") rather than a JSON boolean. Anything else -- a number, an
// object, any other string -- decodes as false without failing the claims
// decode, so an odd value can only ever narrow what the claim grants.
type claimBool bool

// UnmarshalJSON implements json.Unmarshaler.
func (b *claimBool) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true", `"true"`:
		*b = true
	default:
		*b = false
	}
	return nil
}

// fail logs a coarse reason (if a logger is wired) and writes a plain,
// detail-free HTTP error. The client never sees the internal reason string,
// and the reason itself carries no request-derived data.
func (a *Authenticator) fail(w http.ResponseWriter, _ *http.Request, status int, reason string) {
	if a.logFailure != nil {
		a.logFailure(reason)
	}
	http.Error(w, "authentication failed", status)
}

// cookieName is the name the cookie called base has on the wire.
func (a *Authenticator) cookieName(base string) string {
	if a.secure {
		return hostCookiePrefix + base
	}
	return base
}

// clearOldNames expires the unprefixed cookies an older hub set, which this one
// no longer reads.
func (a *Authenticator) clearOldNames(w http.ResponseWriter, r *http.Request) {
	if !a.secure {
		return
	}
	for _, name := range []string{SessionCookieName, idTokenCookieName, flowCookieName, freshCookieName} {
		if _, err := r.Cookie(name); err == nil {
			a.expireCookie(w, name)
		}
	}
}

// setCookie writes a signed cookie scoped to the whole site, HttpOnly and
// SameSite=Lax (so it survives the top-level GET redirect back from the IdP
// yet is withheld from cross-site subrequests), with Secure per configuration.
func (a *Authenticator) setCookie(w http.ResponseWriter, name, value string, maxAge time.Duration) {
	//nolint:gosec // G124 false positive: HttpOnly/SameSite are set and Secure is a.secure, a runtime field gosec can't evaluate.
	http.SetCookie(w, &http.Cookie{
		Name:     a.cookieName(name),
		Value:    value,
		Path:     "/",
		MaxAge:   int(maxAge.Seconds()),
		HttpOnly: true,
		Secure:   a.secure,
		SameSite: http.SameSiteLaxMode,
	})
}

// clearCookie expires a cookie by name (MaxAge < 0), matching the attributes
// used to set it so the browser reliably removes it.
func (a *Authenticator) clearCookie(w http.ResponseWriter, name string) {
	a.expireCookie(w, a.cookieName(name))
}

// expireCookie is clearCookie by the exact name on the wire.
func (a *Authenticator) expireCookie(w http.ResponseWriter, name string) {
	//nolint:gosec // G124 false positive: same attributes as setCookie -- Secure is a.secure, a runtime field gosec can't evaluate.
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   a.secure,
		SameSite: http.SameSiteLaxMode,
	})
}

// randToken returns 32 bytes of cryptographically secure randomness, base64url
// encoded -- used for the anti-CSRF state and the anti-replay nonce.
func randToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("oidc: reading randomness: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// sanitizeReturnTo constrains a post-login redirect target to a local,
// same-origin path so the login endpoint can never be turned into an open
// redirect. Anything that isn't a plain rooted path ("/...", but not "//" or
// "/\" which browsers treat as protocol-relative/host-changing) collapses to
// "/".
func sanitizeReturnTo(raw string) string {
	if raw == "" || raw[0] != '/' {
		return "/"
	}
	if strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, "/\\") {
		return "/"
	}
	// Reject anything with a scheme/host or control characters by round-
	// tripping through url.Parse and keeping only a relative path+query.
	u, err := url.Parse(raw)
	if err != nil || u.IsAbs() || u.Host != "" {
		return "/"
	}
	out := u.EscapedPath()
	if out == "" {
		out = "/"
	}
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out
}
