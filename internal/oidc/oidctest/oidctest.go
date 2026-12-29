// Package oidctest provides a faithful in-process fake OpenID Connect
// identity provider for exercising scrim's OIDC login without any real
// network, browser, or IdP. It serves discovery, JWKS, an authorization
// endpoint, and a token endpoint, signs real RS256 ID tokens with an
// ephemeral RSA key, and enforces PKCE -- so a test drives the same code
// paths a real IdP would.
//
// It is a test-support package: nothing in the production build imports it,
// only _test.go files do (the same relationship net/http has with
// net/http/httptest).
package oidctest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

// DefaultClientID / DefaultClientSecret are the credentials the fake IdP
// expects, for a test that doesn't care to customize them.
const (
	DefaultClientID     = "scrim-hub-test"
	DefaultClientSecret = "test-client-secret"
)

// AskCookie, in a browser's request to the authorization endpoint, makes it
// show a page with an Approve button first, as for someone not yet signed in.
// Without it the endpoint redirects straight back.
const AskCookie = "fakeidp_ask"

// IdP is a running fake identity provider. Construct it with New; read Issuer
// (and the client credentials) to build an oidc.Config against it. The knob
// fields alter the tokens it issues, to drive failure paths.
type IdP struct {
	server *httptest.Server
	key    *rsa.PrivateKey
	kid    string

	clientID     string
	clientSecret string

	// Subject is the `sub` claim placed in issued ID tokens. Defaults to
	// "user-abc"; set it to test a different identity.
	Subject string
	// Email, Name, and Groups, when set, are emitted as the corresponding ID
	// token claims -- so a test can drive the hub's email-keyed ownership and
	// group-based grants. Email defaults to "user@example.com" (see
	// signIDToken); Name and Groups are omitted from the token when empty.
	Email  string
	Name   string
	Groups []string
	// EmailVerified, when non-nil, is emitted verbatim as the email_verified
	// claim (a bool, or a string to model an IdP that sends "true"). Nil keeps
	// the default of false -- the unverified case scrim must still log in.
	EmailVerified any
	// UserAgent is the User-Agent header the simulated browser sends on the
	// callback -- what the hub records for a sign-in. Defaults to a Firefox
	// string (see DefaultUserAgent); a real browser always sends one, so the
	// fixture does too.
	UserAgent string
	// ForceNonce, when non-empty, overrides the nonce echoed into the ID
	// token, so a test can drive the callback's nonce-mismatch rejection.
	ForceNonce string
	// OmitIDToken, when true, makes the token endpoint return no id_token, so
	// a test can drive the callback's missing-id_token rejection.
	OmitIDToken bool
	// OmitEndSessionEndpoint, when true, drops `end_session_endpoint` from the
	// discovery document, modelling an IdP that does not support RP-initiated
	// logout -- the path where scrim's logout is local-only.
	OmitEndSessionEndpoint bool
	// PadIDTokenClaim, when non-empty, is emitted as an extra `pad` claim, so a
	// test can inflate an ID token past the retained-cookie size cap.
	PadIDTokenClaim string
	// AuthTime, when non-zero, is emitted as the ID token's auth_time claim in
	// place of the default (the moment the token is issued), so a test can
	// model an IdP that reused an old session instead of re-authenticating.
	AuthTime time.Time
	// EditClaims and EditHeader, when set, change an ID token's claims or header
	// just before it is signed, so a test can issue one a client must refuse.
	EditClaims, EditHeader func(map[string]any)
	// BreakSignature, when true, signs ID tokens with a key the IdP does not
	// publish.
	BreakSignature bool
	// OmitAuthTime, when true, drops auth_time from issued ID tokens.
	OmitAuthTime bool

	mu    sync.Mutex
	codes map[string]codeData
	// lastAuthorize is the query of the most recent /authorize request.
	lastAuthorize url.Values
}

// LastAuthorizeQuery returns the query parameters of the most recent request
// to the authorization endpoint, so a test can assert what the client asked
// for (prompt, max_age, ...).
func (i *IdP) LastAuthorizeQuery() url.Values {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.lastAuthorize
}

// Authorize follows authorizeURL (the Location a client redirected the
// browser to) through this IdP and returns the query string of the callback
// it redirects back with (code+state) -- the step a human would complete by
// signing in.
func (i *IdP) Authorize(t *testing.T, authorizeURL string) string {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Get(authorizeURL)
	if err != nil {
		t.Fatalf("GET authorize endpoint: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize status = %d, want 302", resp.StatusCode)
	}
	loc, err := resp.Location()
	if err != nil {
		t.Fatalf("authorize returned no Location: %v", err)
	}
	return loc.RawQuery
}

type codeData struct {
	nonce     string
	challenge string
}

// New starts a fake IdP and registers its shutdown with t.Cleanup.
func New(t *testing.T) *IdP {
	t.Helper()
	i, err := Start("127.0.0.1:0")
	if err != nil {
		t.Fatalf("oidctest: %v", err)
	}
	t.Cleanup(i.Close)
	return i
}

// Start runs a fake IdP listening on addr ("127.0.0.1:0" for any free port)
// outside a test, for a harness such as the e2e suite's fakeidp command.
// Close stops it.
func Start(addr string) (*IdP, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generating RSA key: %w", err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listening on %s: %w", addr, err)
	}
	i := &IdP{
		key:          key,
		kid:          "test-key-1",
		clientID:     DefaultClientID,
		clientSecret: DefaultClientSecret,
		Subject:      "user-abc",
		codes:        make(map[string]codeData),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", i.handleDiscovery)
	mux.HandleFunc("GET /jwks", i.handleJWKS)
	mux.HandleFunc("GET /authorize", i.handleAuthorize)
	mux.HandleFunc("POST /authorize", i.handleAuthorize)
	mux.HandleFunc("POST /token", i.handleToken)
	i.server = httptest.NewUnstartedServer(mux)
	_ = i.server.Listener.Close()
	i.server.Listener = ln
	i.server.Start()
	return i, nil
}

// RotateKey replaces the signing key and its id, as an IdP does now and then.
func (i *IdP) RotateKey(t *testing.T) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	i.key, i.kid = key, i.kid+"-next"
}

// Close shuts the IdP down.
func (i *IdP) Close() { i.server.Close() }

// Issuer is the IdP's issuer URL (its base URL); use it as oidc.Config.IssuerURL.
func (i *IdP) Issuer() string { return i.server.URL }

// ClientID / ClientSecret are the credentials the fake IdP expects.
func (i *IdP) ClientID() string     { return i.clientID }
func (i *IdP) ClientSecret() string { return i.clientSecret }

// EndSessionEndpoint is the RP-initiated-logout endpoint this IdP advertises
// in discovery (unless OmitEndSessionEndpoint is set). It deliberately carries
// a pre-existing query parameter, so a test proves scrim preserves rather than
// clobbers whatever the discovered URL already contains.
func (i *IdP) EndSessionEndpoint() string { return i.server.URL + "/logout?realm=test" }

func (i *IdP) handleDiscovery(w http.ResponseWriter, _ *http.Request) {
	doc := map[string]any{
		"issuer":                                i.server.URL,
		"authorization_endpoint":                i.server.URL + "/authorize",
		"token_endpoint":                        i.server.URL + "/token",
		"jwks_uri":                              i.server.URL + "/jwks",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"scopes_supported":                      []string{"openid", "profile", "email"},
	}
	if !i.OmitEndSessionEndpoint {
		doc["end_session_endpoint"] = i.EndSessionEndpoint()
	}
	writeJSON(w, doc)
}

func (i *IdP) handleJWKS(w http.ResponseWriter, _ *http.Request) {
	pub := i.key.Public().(*rsa.PublicKey)
	eBytes := big.NewInt(int64(pub.E)).Bytes()
	writeJSON(w, map[string]any{
		"keys": []map[string]any{{
			"kty": "RSA",
			"use": "sig",
			"alg": "RS256",
			"kid": i.kid,
			"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(eBytes),
		}},
	})
}

// handleAuthorize mimics the IdP's authorization endpoint: it records the
// nonce and PKCE challenge against a freshly minted code, then redirects the
// browser back to the client's redirect_uri with that code and the original
// state -- exactly as a real IdP does after the user authenticates.
func (i *IdP) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	if _, err := r.Cookie(AskCookie); err == nil && r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// No action: the form posts to this same URL, query included.
		_, _ = io.WriteString(w, `<!doctype html><title>fake IdP</title><form method="post"><button>Approve</button></form>`)
		return
	}
	q := r.URL.Query()
	redirectURI := q.Get("redirect_uri")
	state := q.Get("state")
	code := randString()

	i.mu.Lock()
	i.codes[code] = codeData{nonce: q.Get("nonce"), challenge: q.Get("code_challenge")}
	i.lastAuthorize = q
	i.mu.Unlock()

	u, _ := url.Parse(redirectURI)
	rq := u.Query()
	rq.Set("code", code)
	rq.Set("state", state)
	u.RawQuery = rq.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// handleToken mimics the token endpoint: it verifies the PKCE verifier against
// the stored challenge, then issues a signed ID token embedding the nonce it
// recorded at /authorize (or the ForceNonce override).
func (i *IdP) handleToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	code := r.PostForm.Get("code")

	i.mu.Lock()
	data, ok := i.codes[code]
	delete(i.codes, code)
	i.mu.Unlock()
	if !ok {
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
		return
	}

	// Enforce PKCE: S256(code_verifier) must equal the stored challenge.
	verifier := r.PostForm.Get("code_verifier")
	sum := sha256.Sum256([]byte(verifier))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != data.challenge {
		http.Error(w, `{"error":"invalid_grant","error_description":"pkce"}`, http.StatusBadRequest)
		return
	}

	resp := map[string]any{
		"access_token": "test-access-token",
		"token_type":   "Bearer",
		"expires_in":   3600,
	}
	if !i.OmitIDToken {
		nonce := data.nonce
		if i.ForceNonce != "" {
			nonce = i.ForceNonce
		}
		resp["id_token"] = i.signIDToken(nonce)
	}
	writeJSON(w, resp)
}

// signIDToken builds and RS256-signs an ID token for i.Subject with the given
// nonce, valid for an hour.
func (i *IdP) signIDToken(nonce string) string {
	now := time.Now()
	header := map[string]any{"alg": "RS256", "typ": "JWT", "kid": i.kid}
	email := i.Email
	if email == "" {
		email = "user@example.com"
	}
	claims := map[string]any{
		"iss":   i.server.URL,
		"sub":   i.Subject,
		"aud":   i.clientID,
		"exp":   now.Add(time.Hour).Unix(),
		"iat":   now.Unix(),
		"nonce": nonce,
		// email_verified defaults to false to prove scrim accepts the login
		// regardless (identity keys on sub); EmailVerified overrides it.
		"email":          email,
		"email_verified": false,
	}
	if i.EmailVerified != nil {
		claims["email_verified"] = i.EmailVerified
	}
	// name/groups are optional profile claims -- emitted only when the test set
	// them, so the "IdP omits them" path (empty session fields, still a valid
	// login) stays exercised by default.
	if i.Name != "" {
		claims["name"] = i.Name
	}
	if len(i.Groups) > 0 {
		claims["groups"] = i.Groups
	}
	if !i.OmitAuthTime {
		authTime := now
		if !i.AuthTime.IsZero() {
			authTime = i.AuthTime
		}
		claims["auth_time"] = authTime.Unix()
	}
	if i.PadIDTokenClaim != "" {
		claims["pad"] = i.PadIDTokenClaim
	}
	if i.EditHeader != nil {
		i.EditHeader(header)
	}
	if i.EditClaims != nil {
		i.EditClaims(claims)
	}
	key := i.key
	if i.BreakSignature {
		var err error
		if key, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic("oidctest: generating a stray key: " + err.Error())
		}
	}
	hb, _ := json.Marshal(header)
	cb, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		panic("oidctest: signing id_token: " + err.Error())
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func randString() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
