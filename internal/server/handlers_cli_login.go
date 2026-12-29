package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/version"
)

// `scrim login` (#189): a CLI becomes a device of the person running it.
//
// The flow is an OAuth 2.0 native-app authorization-code grant with PKCE and
// a loopback redirect (RFC 8252 §7.3, RFC 7636), where the hub is the
// authorization server for its OWN device tokens and the person authenticates
// through the hub's existing OIDC login:
//
//  1. The CLI listens on 127.0.0.1:<random port>, makes a PKCE verifier,
//     S256 challenge and state, and opens the browser at GET /cli/login.
//  2. GET /cli/login validates the request and shows what is being
//     authorized; its Continue button POSTs to /cli/login, which starts a
//     FRESH login at the IdP (oidc.BeginFreshLogin: prompt=login, max_age=0,
//     auth_time checked) -- the bar the Devices page's step-up mint sets.
//  3. The IdP callback (completeCLILogin) records a short-lived, single-use
//     authorization code bound to the person, the challenge and the redirect
//     URI, and redirects the browser to the loopback with that code. The
//     device token never appears in a URL.
//  4. The CLI POSTs the code and its verifier to /cli/token, which checks
//     both and only then mints the device and returns its token.
//
// The IdP's tokens never leave the hub. Nothing here exists on an Open hub
// (no OIDC, no person to authenticate), and nothing here exists on the local
// daemon (hub-only routes).

const (
	// cliLoginPath is the browser half: GET shows the confirmation page, POST
	// starts the IdP sign-in.
	cliLoginPath = "/cli/login"
	// cliTokenPath is the CLI half: the code-for-token exchange.
	cliTokenPath = "/cli/token" //nolint:gosec // G101: a route path, not a credential

	// cliCallbackPath is the path the CLI's loopback listener serves
	// (callbackPath in internal/loginclient).
	cliCallbackPath = "/callback"

	// cliCodeTTL is how long an authorization code may wait for its exchange.
	// The CLI is already listening when the browser lands on the loopback, so
	// the exchange follows within a second; a minute is generous.
	cliCodeTTL = 60 * time.Second

	// maxCLICodes bounds the pending codes. A code exists only after a full
	// IdP sign-in, so this is reached only by an enormous number of real
	// logins in one minute.
	maxCLICodes = 256

	// maxCLIFormBytes bounds the confirmation form and the exchange body.
	maxCLIFormBytes = 8 * 1024

	// maxCLIStateLen and maxDeviceNameLen bound the two free-form fields the
	// CLI chooses.
	maxCLIStateLen   = 256
	maxDeviceNameLen = 100

	// defaultCLIDeviceName names a device whose CLI sent no name.
	defaultCLIDeviceName = "scrim cli"
)

//go:embed templates/cli-login.html.tmpl
var cliLoginTemplateSrc string

var cliLoginTemplate = mustPageTemplate("cli-login", cliLoginTemplateSrc)

// cliLoginRequest is what the CLI asks for, validated (validCLILoginRequest).
// It rides through the IdP round trip as the fresh login's payload.
type cliLoginRequest struct {
	RedirectURI string `json:"redirect_uri"`
	Challenge   string `json:"code_challenge"`
	State       string `json:"state"`
	Name        string `json:"name"`
}

// cliLoginRequestFrom reads and validates a login request from q (the GET
// query or the POST form, which carry the same fields).
func cliLoginRequestFrom(q url.Values) (cliLoginRequest, error) {
	req := cliLoginRequest{
		RedirectURI: q.Get("redirect_uri"),
		Challenge:   q.Get("code_challenge"),
		State:       q.Get("state"),
		Name:        strings.TrimSpace(q.Get("name")),
	}
	if m := q.Get("code_challenge_method"); m != "S256" {
		return req, errors.New("code_challenge_method must be S256")
	}
	if _, err := loopbackRedirectPort(req.RedirectURI); err != nil {
		return req, err
	}
	if !validChallenge(req.Challenge) {
		return req, errors.New("code_challenge must be a base64url S256 digest (43 characters)")
	}
	if req.State == "" || len(req.State) > maxCLIStateLen || !isURLSafe(req.State) {
		return req, errors.New("state must be 1-256 URL-safe characters")
	}
	if req.Name == "" {
		req.Name = defaultCLIDeviceName
	}
	if len(req.Name) > maxDeviceNameLen {
		return req, errors.New("name must be at most 100 bytes")
	}
	return req, nil
}

// loopbackRedirectPort validates a redirect URI as a loopback one and returns
// its port. Only http://127.0.0.1:<port>/callback and http://[::1]:<port>/callback
// are accepted (RFC 8252 §7.3): not "localhost", which a hosts file or resolver
// can point elsewhere; not https, which no CLI listener can serve; no
// credentials, query or fragment. The port must be explicit -- the CLI's
// listener has one.
func loopbackRedirectPort(raw string) (int, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return 0, errors.New("redirect_uri is not a URL")
	}
	if u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return 0, errors.New("redirect_uri must be http://127.0.0.1:<port>/callback or http://[::1]:<port>/callback")
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil || (host != "127.0.0.1" && host != "::1") {
		return 0, errors.New("redirect_uri must be http://127.0.0.1:<port>/callback or http://[::1]:<port>/callback")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portStr {
		return 0, errors.New("redirect_uri must carry an explicit port")
	}
	// The one path the CLI listens on. Anything else on a loopback port is some
	// other program, which has no business getting a sign-in code.
	if raw != "http://"+u.Host+cliCallbackPath {
		return 0, errors.New("redirect_uri must be http://127.0.0.1:<port>/callback or http://[::1]:<port>/callback")
	}
	return port, nil
}

// validChallenge reports whether c is a base64url (unpadded) SHA-256 digest.
func validChallenge(c string) bool {
	b, err := base64.RawURLEncoding.DecodeString(c)
	return err == nil && len(b) == sha256.Size
}

// isURLSafe reports whether s holds only RFC 3986 unreserved characters.
func isURLSafe(s string) bool {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '.', r == '_', r == '~':
		default:
			return false
		}
	}
	return true
}

// cliLoginPageData is the confirmation page's render context.
type cliLoginPageData struct {
	Version     string
	Action      string
	Name        string
	Port        int
	RedirectURI string
	Challenge   string
	State       string
}

// writeCLILoginHeaders sets what every /cli/login response carries: never
// cached, never framed (a canvas must not be able to dress the Continue
// button up as something else), no external loads. formTargets are origins its
// form may lead to besides the hub; they must be safe to put in a header.
func writeCLILoginHeaders(w http.ResponseWriter, formTargets ...string) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action "+
			strings.Join(append([]string{"'self'"}, formTargets...), " "))
}

// cliLoginFormTargets are the origins Continue is redirected through for a
// validated redirectURI. Chromium holds every redirect of a form submission to
// the page's form-action: first the IdP, then, when the IdP answers without
// showing a page, the CLI's loopback listener. Two cases stay blocked there: an
// IdP that redirects to another origin before showing a page, and a [::1]
// listener after an IdP that shows none (CSP cannot name an IPv6 address).
func (s *Server) cliLoginFormTargets(redirectURI string) []string {
	var targets []string
	if idp := s.oidcAuth.AuthorizationOrigin(); idp != "" {
		targets = append(targets, idp)
	}
	if port, err := loopbackRedirectPort(redirectURI); err == nil && strings.HasPrefix(redirectURI, "http://127.0.0.1:") {
		targets = append(targets, "http://127.0.0.1:"+strconv.Itoa(port))
	}
	return targets
}

// handleCLILoginPage serves GET /cli/login (OIDC hub only): the page that
// says which device is asking and where it returns to, with the button that
// starts the IdP sign-in. Showing it before anything happens is what gives
// the person the chance to notice a login they did not start (someone else's
// link, or another local user's listener on a loopback port).
func (s *Server) handleCLILoginPage(w http.ResponseWriter, r *http.Request) {
	writeCLILoginHeaders(w)
	req, err := cliLoginRequestFrom(r.URL.Query())
	if err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	port, _ := loopbackRedirectPort(req.RedirectURI)
	writeCLILoginHeaders(w, s.cliLoginFormTargets(req.RedirectURI)...)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	data := cliLoginPageData{
		Version:     version.Short(),
		Action:      cliLoginPath,
		Name:        req.Name,
		Port:        port,
		RedirectURI: req.RedirectURI,
		Challenge:   req.Challenge,
		State:       req.State,
	}
	if err := cliLoginTemplate.Execute(w, data); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// handleCLILoginStart serves POST /cli/login (OIDC hub only): the
// confirmation page's Continue. It must be a top-level form submission, as
// the browser mint is, so a script cannot start a sign-in in the background;
// the most it can do is navigate a window to the IdP's login page, in plain
// sight, where the person would have to sign in.
//
// It must also come from the hub's own origin (Sec-Fetch-Site: same-origin),
// i.e. from the confirmation page itself. Otherwise any site the person visits
// could auto-submit a cross-site form naming its own loopback port and PKCE
// challenge, skipping the page that shows which device and port the sign-in
// goes to. A browser that sends no Sec-Fetch-Site is refused (fail closed),
// as one without Fetch Metadata is by IsTopLevelNavigation.
func (s *Server) handleCLILoginStart(w http.ResponseWriter, r *http.Request) {
	writeCLILoginHeaders(w)
	if !oidc.IsTopLevelNavigation(r) || r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		http.Error(w, "forbidden: start scrim login from its confirmation page", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCLIFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request: invalid form", http.StatusBadRequest)
		return
	}
	req, err := cliLoginRequestFrom(r.PostForm)
	if err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	payload, err := json.Marshal(req)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := s.oidcAuth.BeginFreshLogin(w, r, payload); err != nil {
		if errors.Is(err, oidc.ErrFreshLoginPayloadTooLarge) {
			http.Error(w, "bad request: login request too large", http.StatusRequestEntityTooLarge)
			return
		}
		logging.Error(logging.CategoryAuth, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// completeCLILogin is the hub's oidc.Config.OnFreshLogin: it runs inside the
// IdP callback, after the oidc package has proven the person signed in during
// this flow and recorded their (enabled) account. It issues a short-lived,
// single-use authorization code for that person and sends the browser to the
// CLI's loopback with it. The device itself is minted at the exchange, so a
// code nobody redeems leaves nothing behind.
func (s *Server) completeCLILogin(w http.ResponseWriter, r *http.Request, fl oidc.FreshLogin) {
	writeCLILoginHeaders(w)
	var req cliLoginRequest
	if err := json.Unmarshal(fl.Payload, &req); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if fl.Profile.Email == "" {
		http.Error(w, "sign-in failed: your identity provider sent no email address, which a device's owner needs", http.StatusBadRequest)
		return
	}
	code, err := s.cliCodes.issue(cliCode{
		email:       fl.Profile.Email,
		subject:     fl.Profile.Subject,
		name:        req.Name,
		challenge:   req.Challenge,
		redirectURI: req.RedirectURI,
	})
	if err != nil {
		http.Error(w, "service unavailable: too many sign-ins in progress, try again shortly", http.StatusServiceUnavailable)
		return
	}
	// The redirect URI was validated as a loopback one before the sign-in
	// started and travelled signed; it is parsed again rather than trusted as
	// a string.
	u, err := url.Parse(req.RedirectURI)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	q := url.Values{"code": {code}, "state": {req.State}}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

// cliTokenResponse is what a successful exchange returns: the device token,
// once, and what it is.
type cliTokenResponse struct {
	Token   string        `json:"token"` // raw secret, shown ONCE
	Account whoamiAccount `json:"account"`
	Device  tokenResponse `json:"device"`
}

// isBrowserRequest reports whether r carries the headers a browser attaches
// to a script's request and a CLI never sends: Origin (every browser sends it
// on a POST) or any Fetch Metadata header.
func isBrowserRequest(r *http.Request) bool {
	for _, h := range []string{"Origin", "Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest"} {
		if r.Header.Get(h) != "" {
			return true
		}
	}
	return false
}

// handleCLIToken serves POST /cli/token (OIDC hub only): the CLI trades its
// authorization code and PKCE verifier for a device token.
//
// The code is taken out of the store on the first attempt, so a second
// attempt with it fails whatever the first did -- a guessed or replayed code
// is worthless, and so is one presented with the wrong verifier. The verifier
// must hash to the challenge the code was bound to (S256, compared in constant
// time), and the redirect URI must be the one the code was issued for.
//
// A browser request is refused outright. The CLI is a plain HTTP client and
// sends neither Origin nor Fetch Metadata; a page's script always does. This
// stops a script in the browser only: a code handed to anything that can make
// its own requests is protected by the redirect URI, which names nothing but
// the CLI's own listener (loopbackRedirectPort), and by the verifier.
func (s *Server) handleCLIToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if isBrowserRequest(r) {
		writeJSONError(w, http.StatusForbidden, "the token exchange is for the scrim CLI, not a browser")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCLIFormBytes)
	if err := r.ParseForm(); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	code := r.PostForm.Get("code")
	verifier := r.PostForm.Get("code_verifier")
	redirectURI := r.PostForm.Get("redirect_uri")
	if code == "" || verifier == "" || redirectURI == "" {
		writeJSONError(w, http.StatusBadRequest, "code, code_verifier and redirect_uri are required")
		return
	}
	c, ok := s.cliCodes.take(code)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid_grant: the code is unknown, used or expired; run scrim login again")
		return
	}
	sum := sha256.Sum256([]byte(verifier))
	if subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(c.challenge)) != 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid_grant: code_verifier does not match the challenge; run scrim login again")
		return
	}
	if subtle.ConstantTimeCompare([]byte(redirectURI), []byte(c.redirectURI)) != 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid_grant: redirect_uri does not match; run scrim login again")
		return
	}
	// The account may have been disabled in the seconds since the sign-in.
	if s.accounts != nil {
		disabled, err := s.accounts.SubjectDisabled(c.subject)
		if err != nil {
			writeJSONError(w, http.StatusServiceUnavailable, "account registry unreadable")
			return
		}
		if disabled {
			writeJSONError(w, http.StatusForbidden, "this account is disabled")
			return
		}
	}
	raw, d, err := s.devices.Mint(c.name, c.email, c.subject)
	if err != nil {
		logging.Error(logging.CategoryAuth, errors.New("cli login: minting device failed"))
		writeDeviceStoreError(w, s.devices, "minting device failed")
		return
	}
	writeJSON(w, http.StatusOK, cliTokenResponse{
		Token:   raw,
		Account: whoamiAccount{Email: d.OwnerEmail, Subject: d.OwnerSubject},
		Device:  s.toTokenResponse(d),
	})
}

// cliCode is one pending authorization code: who signed in, what the CLI
// asked for, and when it lapses.
type cliCode struct {
	email, subject, name   string
	challenge, redirectURI string
	expires                time.Time
}

// cliCodeStore holds the pending authorization codes, in memory only: a hub
// restart drops them, and the CLI simply runs scrim login again. Keyed by the
// SHA-256 of the code, so a heap dump holds nothing redeemable.
type cliCodeStore struct {
	mu  sync.Mutex
	m   map[string]cliCode
	now func() time.Time
}

func (s *cliCodeStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func cliCodeKey(code string) string {
	sum := sha256.Sum256([]byte(code))
	return string(sum[:])
}

// issue stores c under a fresh random code and returns the code.
func (s *cliCodeStore) issue(c cliCode) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	code := base64.RawURLEncoding.EncodeToString(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	if s.m == nil {
		s.m = make(map[string]cliCode)
	}
	for k, v := range s.m {
		if !now.Before(v.expires) {
			delete(s.m, k)
		}
	}
	if len(s.m) >= maxCLICodes {
		return "", errors.New("cli login: too many pending codes")
	}
	c.expires = now.Add(cliCodeTTL)
	s.m[cliCodeKey(code)] = c
	return code, nil
}

// take removes code and returns its entry if it had not expired. Either way
// the code is gone afterwards: single use, success or failure.
func (s *cliCodeStore) take(code string) (cliCode, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := cliCodeKey(code)
	c, ok := s.m[key]
	if !ok {
		return cliCode{}, false
	}
	delete(s.m, key)
	if !s.clock().Before(c.expires) {
		return cliCode{}, false
	}
	return c, true
}
