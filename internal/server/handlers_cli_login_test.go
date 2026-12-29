package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
)

// cliPKCE is a CLI's half of a login: its verifier, the challenge sent to the
// hub, its state, and its loopback redirect URI.
type cliPKCE struct {
	verifier, challenge, state, redirectURI string
}

func newCLIPKCE(redirectURI string) cliPKCE {
	verifier := "test-verifier-0123456789-abcdefghijklmnopqrstuvwxyz"
	sum := sha256.Sum256([]byte(verifier))
	return cliPKCE{
		verifier:    verifier,
		challenge:   base64.RawURLEncoding.EncodeToString(sum[:]),
		state:       "cli-state-123",
		redirectURI: redirectURI,
	}
}

func (p cliPKCE) params(name string) url.Values {
	return url.Values{
		"redirect_uri":          {p.redirectURI},
		"code_challenge":        {p.challenge},
		"code_challenge_method": {"S256"},
		"state":                 {p.state},
		"name":                  {name},
	}
}

// cliLoginStart submits the confirmation page's form as a same-origin
// top-level navigation and returns the response (a 303 to the IdP on success).
func cliLoginStart(t *testing.T, s *Server, form url.Values, prepare func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, cliLoginPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	asNavigation(req)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if prepare != nil {
		prepare(req)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

// cliLoginToCode drives a person through the browser half of `scrim login` as
// subject/email: Continue, sign in at the IdP, land on the callback. It returns
// the callback's response (a 303 to the loopback with a code on success).
func cliLoginToCode(t *testing.T, s *Server, idp *oidctest.IdP, p cliPKCE, subject, email string) *httptest.ResponseRecorder {
	t.Helper()
	start := cliLoginStart(t, s, p.params("laptop scrim cli"), nil)
	if start.Code != http.StatusSeeOther {
		t.Fatalf("POST %s = %d, want 303 (body %q)", cliLoginPath, start.Code, start.Body.String())
	}
	var fresh *http.Cookie
	for _, c := range start.Result().Cookies() {
		if c.Name == "scrim_oidc_fresh" {
			fresh = c
		}
	}
	if fresh == nil {
		t.Fatal("POST /cli/login set no fresh-login cookie")
	}
	idp.Subject, idp.Email = subject, email
	return deliverCallback(t, s, fresh, idp.Authorize(t, start.Header().Get("Location")), nil)
}

// codeFrom extracts the code from the callback's loopback redirect, checking
// it goes to the CLI's redirect URI and echoes its state.
func codeFrom(t *testing.T, rec *httptest.ResponseRecorder, p cliPKCE) string {
	t.Helper()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("callback = %d, want 303 to the loopback (body %q)", rec.Code, rec.Body.String())
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if got := loc.Scheme + "://" + loc.Host + loc.Path; got != p.redirectURI {
		t.Fatalf("callback redirected to %q, want %q", got, p.redirectURI)
	}
	if loc.Query().Get("state") != p.state {
		t.Errorf("loopback state = %q, want %q", loc.Query().Get("state"), p.state)
	}
	if strings.Contains(loc.RawQuery, "scrim_dev_") {
		t.Fatal("the loopback redirect carries a device token")
	}
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatal("loopback redirect carries no code")
	}
	return code
}

// exchange POSTs a code-for-token exchange as the CLI would.
func exchange(t *testing.T, s *Server, code, verifier, redirectURI string, prepare func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"code": {code}, "code_verifier": {verifier}, "redirect_uri": {redirectURI}}
	req := httptest.NewRequest(http.MethodPost, cliTokenPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if prepare != nil {
		prepare(req)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

// TestCLILoginFlow is the whole `scrim login` round trip: the confirmation
// page, a fresh IdP sign-in, a loopback redirect carrying only a code, and a
// PKCE-checked exchange that mints a device of the person -- whose pushes the
// person then owns.
func TestCLILoginFlow(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	p := newCLIPKCE("http://127.0.0.1:53682/callback")

	// The confirmation page names the device and the port, and its form
	// carries the request through unchanged.
	page := httptest.NewRequest(http.MethodGet, cliLoginPath+"?"+p.params("laptop scrim cli").Encode(), nil)
	pageRec := httptest.NewRecorder()
	s.routes().ServeHTTP(pageRec, page)
	if pageRec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d (body %q)", cliLoginPath, pageRec.Code, pageRec.Body.String())
	}
	body := pageRec.Body.String()
	for _, want := range []string{"laptop scrim cli", "port 53682", `name="code_challenge" value="` + p.challenge + `"`} {
		if !strings.Contains(body, want) {
			t.Errorf("confirmation page lacks %q", want)
		}
	}
	if xfo := pageRec.Header().Get("X-Frame-Options"); xfo != "DENY" {
		t.Errorf("confirmation page X-Frame-Options = %q, want DENY", xfo)
	}

	start := cliLoginStart(t, s, p.params("laptop scrim cli"), nil)
	authorize, err := url.Parse(start.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if q := authorize.Query(); q.Get("prompt") != "login" || q.Get("max_age") != "0" {
		t.Errorf("IdP redirect prompt/max_age = %q/%q, want a fresh login", q.Get("prompt"), q.Get("max_age"))
	}

	code := codeFrom(t, cliLoginToCode(t, s, idp, p, "sub-alice", "alice@example.com"), p)
	rec := exchange(t, s, code, p.verifier, p.redirectURI, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("exchange = %d (body %q)", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("exchange Cache-Control = %q, want no-store", cc)
	}
	var got cliTokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got.Token, "scrim_dev_") {
		t.Errorf("exchanged token %q lacks the device prefix", got.Token)
	}
	if got.Account.Email != "alice@example.com" || got.Account.Subject != "sub-alice" || got.Device.Name != "laptop scrim cli" {
		t.Errorf("exchange account/device = %+v / %+v", got.Account, got.Device)
	}
	d, ok, err := s.devices.Get(got.Device.ID)
	if err != nil || !ok || d.OwnerSubject != "sub-alice" || d.OwnerEmail != "alice@example.com" {
		t.Fatalf("minted device = %+v, %v, %v; want alice's, pinned to her sub", d, ok, err)
	}

	// A push with the new token is the person's canvas.
	push := bearerDo(t, s, http.MethodPost, "/api/push/from-cli", got.Token, "application/x-tar",
		buildTar(t, []tarEntry{regFile("index.html", "hi")}))
	if push.Code != http.StatusOK {
		t.Fatalf("push with the login token = %d (body %q)", push.Code, push.Body.String())
	}
	if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "from-cli"); owner.Address != "alice@example.com" {
		t.Errorf("pushed canvas owner = %q, want alice@example.com", owner)
	}

	// No browser session was created along the way.
	for _, c := range start.Result().Cookies() {
		if c.Name == oidc.SessionCookieName {
			t.Error("scrim login set a browser session cookie")
		}
	}
}

// TestCLILoginRefusesNonLoopbackRedirect: the hub sends a code only to the
// CLI's own loopback listener -- 127.0.0.1 or [::1], plain http, an explicit
// port, the one path it serves -- on both the page and the form.
func TestCLILoginRefusesNonLoopbackRedirect(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	good := newCLIPKCE("http://127.0.0.1:53682/callback")
	for _, uri := range []string{
		"http://localhost:53682/callback",
		"https://127.0.0.1:53682/callback",
		"http://127.0.0.2:53682/callback",
		"http://evil.example:53682/callback",
		"http://127.0.0.1.evil.example:53682/callback",
		"http://127.0.0.1/callback",
		"http://127.0.0.1:0/callback",
		"http://127.0.0.1:99999/callback",
		"http://user@127.0.0.1:53682/callback",
		"http://127.0.0.1:53682/callback?x=1",
		"http://127.0.0.1:53682/callback#frag",
		"http://127.0.0.1:53682",
		"http://127.0.0.1:53682/",
		"http://127.0.0.1:53682/c/x/",
		"http://127.0.0.1:53682/callback/",
		"http://127.0.0.1:53682/callback?",
		"http://127.0.0.1:53682/%63allback",
		"http://127.0.0.1:53682//callback",
		"//127.0.0.1:53682/callback",
		"javascript:alert(1)",
		"",
	} {
		t.Run(uri, func(t *testing.T) {
			p := good
			p.redirectURI = uri
			req := httptest.NewRequest(http.MethodGet, cliLoginPath+"?"+p.params("x").Encode(), nil)
			rec := httptest.NewRecorder()
			s.routes().ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("GET with redirect_uri %q = %d, want 400", uri, rec.Code)
			}
			if start := cliLoginStart(t, s, p.params("x"), nil); start.Code != http.StatusBadRequest {
				t.Errorf("POST with redirect_uri %q = %d, want 400", uri, start.Code)
			}
		})
	}
	// Both loopback forms are accepted.
	for _, uri := range []string{"http://127.0.0.1:53682/callback", "http://[::1]:53682/callback"} {
		p := good
		p.redirectURI = uri
		if start := cliLoginStart(t, s, p.params("x"), nil); start.Code != http.StatusSeeOther {
			t.Errorf("POST with redirect_uri %q = %d, want 303", uri, start.Code)
		}
	}
}

// TestCLILoginRequestValidation covers the other fields the CLI chooses.
func TestCLILoginRequestValidation(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	p := newCLIPKCE("http://127.0.0.1:53682/callback")
	tests := map[string]func(url.Values){
		"plain challenge method": func(v url.Values) { v.Set("code_challenge_method", "plain") },
		"missing method":         func(v url.Values) { v.Del("code_challenge_method") },
		"short challenge":        func(v url.Values) { v.Set("code_challenge", "abc") },
		"missing state":          func(v url.Values) { v.Del("state") },
		"state with spaces":      func(v url.Values) { v.Set("state", "a b") },
		"state too long":         func(v url.Values) { v.Set("state", strings.Repeat("a", 257)) },
		"name too long":          func(v url.Values) { v.Set("name", strings.Repeat("n", 101)) },
		"name with an escape":    func(v url.Values) { v.Set("name", "laptop\x1b[2J") },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			v := p.params("x")
			mutate(v)
			if rec := cliLoginStart(t, s, v, nil); rec.Code != http.StatusBadRequest {
				t.Errorf("POST = %d, want 400", rec.Code)
			}
		})
	}
}

// TestCLILoginStartRequiresNavigation: a script's fetch() cannot start the
// sign-in in the background.
func TestCLILoginStartRequiresNavigation(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	p := newCLIPKCE("http://127.0.0.1:53682/callback")
	for _, tc := range []struct {
		name    string
		prepare func(*http.Request)
	}{
		{"fetch()", func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Mode", "cors")
			r.Header.Set("Sec-Fetch-Dest", "empty")
		}},
		// Another site auto-submitting a form at the hub: a real top-level
		// navigation, but it skips the confirmation page.
		{"cross-site form", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }},
		{"same-site form", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }},
		{"no Sec-Fetch-Site", func(r *http.Request) { r.Header.Del("Sec-Fetch-Site") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := cliLoginStart(t, s, p.params("x"), tc.prepare)
			if rec.Code != http.StatusForbidden {
				t.Errorf("POST %s = %d, want 403", cliLoginPath, rec.Code)
			}
			if rec.Header().Get("Set-Cookie") != "" {
				t.Errorf("a refused start set a cookie: %q", rec.Header().Get("Set-Cookie"))
			}
		})
	}
}

// TestCLILoginRefusesStaleAuthentication: an IdP that reused an old sign-in
// instead of re-authenticating yields no code -- the same bar as minting.
func TestCLILoginRefusesStaleAuthentication(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	idp.AuthTime = time.Now().Add(-time.Hour)
	p := newCLIPKCE("http://127.0.0.1:53682/callback")
	rec := cliLoginToCode(t, s, idp, p, "sub-alice", "alice@example.com")
	if rec.Code == http.StatusSeeOther {
		t.Fatalf("callback with a stale auth_time redirected to %q, want a refusal", rec.Header().Get("Location"))
	}
}

// TestCLITokenExchangeRefusals is the security-negative matrix for the
// exchange: each row would hand a device token to someone who should not get
// one if it were accepted.
func TestCLITokenExchangeRefusals(t *testing.T) {
	const redirect = "http://127.0.0.1:53682/callback"
	tests := []struct {
		name string
		// run gets a fresh code issued to the PKCE p and returns the attempt.
		run      func(t *testing.T, s *Server, p cliPKCE, code string) *httptest.ResponseRecorder
		wantCode int
	}{
		{
			name: "wrong verifier",
			run: func(t *testing.T, s *Server, p cliPKCE, code string) *httptest.ResponseRecorder {
				return exchange(t, s, code, "some-other-verifier-0123456789-abcdefghijklmnop", p.redirectURI, nil)
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "code reuse",
			run: func(t *testing.T, s *Server, p cliPKCE, code string) *httptest.ResponseRecorder {
				if first := exchange(t, s, code, p.verifier, p.redirectURI, nil); first.Code != http.StatusOK {
					t.Fatalf("first exchange = %d (body %q)", first.Code, first.Body.String())
				}
				return exchange(t, s, code, p.verifier, p.redirectURI, nil)
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "a failed attempt burns the code",
			run: func(t *testing.T, s *Server, p cliPKCE, code string) *httptest.ResponseRecorder {
				_ = exchange(t, s, code, "wrong-verifier-0123456789-abcdefghijklmnopqrstu", p.redirectURI, nil)
				return exchange(t, s, code, p.verifier, p.redirectURI, nil)
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "expired code",
			run: func(t *testing.T, s *Server, p cliPKCE, code string) *httptest.ResponseRecorder {
				s.cliCodes.now = func() time.Time { return time.Now().Add(cliCodeTTL + time.Second) }
				return exchange(t, s, code, p.verifier, p.redirectURI, nil)
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "different redirect_uri",
			run: func(t *testing.T, s *Server, p cliPKCE, code string) *httptest.ResponseRecorder {
				return exchange(t, s, code, p.verifier, "http://127.0.0.1:1111/callback", nil)
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "unknown code",
			run: func(t *testing.T, s *Server, p cliPKCE, _ string) *httptest.ResponseRecorder {
				return exchange(t, s, "made-up-code", p.verifier, p.redirectURI, nil)
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "browser fetch (Origin)",
			run: func(t *testing.T, s *Server, p cliPKCE, code string) *httptest.ResponseRecorder {
				return exchange(t, s, code, p.verifier, p.redirectURI, func(r *http.Request) {
					r.Header.Set("Origin", "http://127.0.0.1:7788")
				})
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "browser fetch (Fetch Metadata)",
			run: func(t *testing.T, s *Server, p cliPKCE, code string) *httptest.ResponseRecorder {
				return exchange(t, s, code, p.verifier, p.redirectURI, func(r *http.Request) {
					r.Header.Set("Sec-Fetch-Site", "same-origin")
				})
			},
			wantCode: http.StatusForbidden,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _, idp := newOIDCHub(t)
			p := newCLIPKCE(redirect)
			code := codeFrom(t, cliLoginToCode(t, s, idp, p, "sub-alice", "alice@example.com"), p)
			rec := tt.run(t, s, p, code)
			if rec.Code != tt.wantCode {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tt.wantCode, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "scrim_dev_") {
				t.Error("a refused exchange returned a token")
			}
			// Exactly the devices a successful first exchange made, no more.
			devices, err := s.devices.ListFunc(func(d device.Device) bool { return d.OwnerEmail == "alice@example.com" })
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if tt.name == "code reuse" {
				want = 1
			}
			if len(devices) != want {
				t.Errorf("alice has %d devices, want %d", len(devices), want)
			}
		})
	}
}

// TestCLILoginRoutesOnlyOnAccountsHubs: an Open hub has no person to sign in,
// so the routes do not exist there.
func TestCLILoginRoutesOnlyOnAccountsHubs(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	for _, mr := range []struct{ method, path string }{
		{http.MethodGet, cliLoginPath},
		{http.MethodPost, cliLoginPath},
		{http.MethodPost, cliTokenPath},
	} {
		req := httptest.NewRequest(mr.method, mr.path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s on an Open hub = %d, want 404 (or the gate's 401)", mr.method, mr.path, rec.Code)
		}
	}
}

// The confirmation page's form may lead only to the hub, the IdP and the CLI's
// own listener. No other response from the route allows more than the hub.
func TestCLILoginFormAction(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	const base = "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
	get := func(redirectURI string) *httptest.ResponseRecorder {
		q := newCLIPKCE(redirectURI).params("laptop")
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, cliLoginPath+"?"+q.Encode(), nil))
		return rec
	}
	start := cliLoginStart(t, s, newCLIPKCE("http://127.0.0.1:53682/callback").params("laptop"), nil)
	for name, tc := range map[string]struct {
		rec  *httptest.ResponseRecorder
		code int
		want string
	}{
		"page":     {get("http://127.0.0.1:53682/callback"), http.StatusOK, base + " " + idp.Issuer() + " http://127.0.0.1:53682"},
		"odd path": {get("http://127.0.0.1:53682/a; script-src *"), http.StatusBadRequest, base},
		// CSP cannot name an IPv6 address.
		"IPv6 listener": {get("http://[::1]:53682/callback"), http.StatusOK, base + " " + idp.Issuer()},
		"other host":    {get("http://evil.example:53682/callback"), http.StatusBadRequest, base},
		"Continue":      {start, http.StatusSeeOther, base},
	} {
		if got := tc.rec.Header().Get("Content-Security-Policy"); tc.rec.Code != tc.code || got != tc.want {
			t.Errorf("%s: %d with CSP %q, want %d with %q", name, tc.rec.Code, got, tc.code, tc.want)
		}
	}
}
