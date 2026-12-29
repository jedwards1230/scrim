package server

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
)

// asNavigation marks req as a browser loading a top-level document -- the
// Fetch Metadata a form submission or an IdP redirect carries and a script's
// fetch() cannot.
func asNavigation(req *http.Request) {
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
}

// beginMint submits the Devices & access mint form as cookie. prepare, when
// set, adjusts the request (e.g. to make it a fetch instead of a navigation).
func beginMint(t *testing.T, s *Server, cookie *http.Cookie, form url.Values, prepare func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, tokenMintPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	asNavigation(req)
	if cookie != nil {
		req.AddCookie(cookie)
		req.Header.Set("Sec-Fetch-Site", "same-origin") // the hub's own pages
	}
	if prepare != nil {
		prepare(req)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

// deliverCallback hands the IdP's callback query to the hub as cookie's browser.
func deliverCallback(t *testing.T, s *Server, cookie *http.Cookie, query string, prepare func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, oidc.CallbackPath+"?"+query, nil)
	asNavigation(req)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if prepare != nil {
		prepare(req)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

var mintedSecretRE = regexp.MustCompile(`id="secret-value" class="secret" readonly value="([^"]+)"`)

// mintedSecret extracts the one-time secret from the token-minted page.
func mintedSecret(t *testing.T, body string) string {
	t.Helper()
	m := mintedSecretRE.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("token-minted page shows no secret (body: %q)", body)
	}
	return html.UnescapeString(m[1])
}

// mintTokenViaStepUp mints a token the way a person does: submit the mint
// form, sign in again at the IdP as subject/email, and land on the callback,
// which mints and shows the secret once. It returns that secret.
func mintTokenViaStepUp(t *testing.T, s *Server, idp *oidctest.IdP, cookie *http.Cookie, subject, email string, form url.Values) string {
	t.Helper()
	begin := beginMint(t, s, cookie, form, nil)
	if begin.Code != http.StatusSeeOther {
		t.Fatalf("POST %s = %d, want 303 to the IdP (body: %q)", tokenMintPath, begin.Code, begin.Body.String())
	}
	idp.Subject, idp.Email = subject, email
	cb := deliverCallback(t, s, cookie, idp.Authorize(t, begin.Header().Get("Location")), nil)
	if cb.Code != http.StatusOK {
		t.Fatalf("step-up callback = %d, want 200 (body: %q)", cb.Code, cb.Body.String())
	}
	return mintedSecret(t, cb.Body.String())
}

// mintDevice puts a device for ownerEmail straight into the hub's device store,
// carrying no owner subject -- the shape a device minted by the admin token
// had before #192 made that path Open-hub only. Tests that only need a device
// to exist use it instead of driving the step-up.
func mintDevice(t *testing.T, s *Server, name, ownerEmail string) string {
	t.Helper()
	raw, _, err := s.devices.Mint(name, ownerEmail, "")
	if err != nil {
		t.Fatalf("minting device %q for %s: %v", name, ownerEmail, err)
	}
	return raw
}

// TestTokenMintRequiresStepUp is the core property: a canvas's script holds
// the viewer's session, so nothing that session can do on its own may yield a
// token. Each row is one way to try; only the full step-up mints.
func TestTokenMintRequiresStepUp(t *testing.T) {
	const alice, aliceSub = "alice@example.com", "sub-alice"
	form := url.Values{"name": {"laptop"}}

	tests := []struct {
		name string
		// run performs the attempt and returns the final response.
		run      func(t *testing.T, s *Server, idp *oidctest.IdP, sess *http.Cookie) *httptest.ResponseRecorder
		wantCode int
		// wantTokens is how many tokens alice owns afterwards.
		wantTokens int
	}{
		{
			name: "session-only POST /api/tokens is refused",
			run: func(t *testing.T, s *Server, _ *oidctest.IdP, sess *http.Cookie) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/api/tokens", strings.NewReader(`{"name":"canvas-stole-this"}`))
				req.Header.Set("Content-Type", "application/json")
				req.AddCookie(sess)
				req.Header.Set("Sec-Fetch-Site", "same-origin") // the hub's own pages
				rec := httptest.NewRecorder()
				s.routes().ServeHTTP(rec, req)
				return rec
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "step-up with a fresh re-login mints",
			run: func(t *testing.T, s *Server, idp *oidctest.IdP, sess *http.Cookie) *httptest.ResponseRecorder {
				begin := beginMint(t, s, sess, form, nil)
				return deliverCallback(t, s, sess, idp.Authorize(t, begin.Header().Get("Location")), nil)
			},
			wantCode:   http.StatusOK,
			wantTokens: 1,
		},
		{
			name: "a stale auth_time (IdP reused its session) is refused",
			run: func(t *testing.T, s *Server, idp *oidctest.IdP, sess *http.Cookie) *httptest.ResponseRecorder {
				begin := beginMint(t, s, sess, form, nil)
				idp.AuthTime = time.Now().Add(-10 * time.Minute)
				return deliverCallback(t, s, sess, idp.Authorize(t, begin.Header().Get("Location")), nil)
			},
			wantCode: http.StatusUnauthorized,
		},
		{
			name: "a replayed step-up state is refused",
			run: func(t *testing.T, s *Server, idp *oidctest.IdP, sess *http.Cookie) *httptest.ResponseRecorder {
				begin := beginMint(t, s, sess, form, nil)
				query := idp.Authorize(t, begin.Header().Get("Location"))
				if first := deliverCallback(t, s, sess, query, nil); first.Code != http.StatusOK {
					t.Fatalf("first callback = %d, want 200", first.Code)
				}
				return deliverCallback(t, s, sess, query, nil)
			},
			wantCode:   http.StatusBadRequest, // no longer a step-up: falls to the login path, which has no flow cookie
			wantTokens: 1,                     // the first, legitimate one only
		},
		{
			name: "starting the step-up with fetch() is refused",
			run: func(t *testing.T, s *Server, _ *oidctest.IdP, sess *http.Cookie) *httptest.ResponseRecorder {
				return beginMint(t, s, sess, form, func(r *http.Request) {
					r.Header.Set("Sec-Fetch-Mode", "cors")
					r.Header.Set("Sec-Fetch-Dest", "empty")
				})
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "reading the callback with fetch() is refused",
			run: func(t *testing.T, s *Server, idp *oidctest.IdP, sess *http.Cookie) *httptest.ResponseRecorder {
				begin := beginMint(t, s, sess, form, nil)
				return deliverCallback(t, s, sess, idp.Authorize(t, begin.Header().Get("Location")), func(r *http.Request) {
					r.Header.Set("Sec-Fetch-Mode", "cors")
					r.Header.Set("Sec-Fetch-Dest", "empty")
				})
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "loading the callback in a frame is refused",
			run: func(t *testing.T, s *Server, idp *oidctest.IdP, sess *http.Cookie) *httptest.ResponseRecorder {
				begin := beginMint(t, s, sess, form, nil)
				return deliverCallback(t, s, sess, idp.Authorize(t, begin.Header().Get("Location")), func(r *http.Request) {
					r.Header.Set("Sec-Fetch-Dest", "iframe")
				})
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "a session signed out mid-step-up is refused",
			run: func(t *testing.T, s *Server, idp *oidctest.IdP, sess *http.Cookie) *httptest.ResponseRecorder {
				begin := beginMint(t, s, sess, form, nil)
				query := idp.Authorize(t, begin.Header().Get("Location"))
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				req.AddCookie(sess)
				live, _ := s.oidcAuth.SessionFromRequest(req)
				if err := s.sessions.End(live.ID); err != nil {
					t.Fatal(err)
				}
				return deliverCallback(t, s, sess, query, nil)
			},
			wantCode: http.StatusUnauthorized,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, auth, idp := newOIDCHub(t)
			sess := sessionFor(t, auth, idp, aliceSub, alice, nil)
			rec := tt.run(t, s, idp, sess)
			if rec.Code != tt.wantCode {
				t.Fatalf("status = %d, want %d (body: %q)", rec.Code, tt.wantCode, rec.Body.String())
			}
			if got := len(listDevices(t, s, alice)); got != tt.wantTokens {
				t.Fatalf("alice owns %d tokens, want %d", got, tt.wantTokens)
			}
			if tt.wantTokens == 0 && strings.Contains(rec.Body.String(), "secret-value") {
				t.Fatal("a refused attempt rendered a secret")
			}
		})
	}
}

// TestTokenMintStepUpResult pins what a successful step-up mints and how it
// shows it: the IdP was asked for a fresh login, the token acts as the
// session's owner with the form's settings, and the one page that holds the
// secret is shielded from the canvases that share its origin.
func TestTokenMintStepUpResult(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)

	// The removed allowance / auto-share fields are ignored if a stale form
	// still posts them: the device acts fully as its owner either way.
	form := url.Values{
		"name":               {" agent "},
		"allow_links":        {"on"},
		"allow_emails":       {"bob@example.com"},
		"autoshare_everyone": {"on"},
	}
	begin := beginMint(t, s, alice, form, nil)
	if begin.Code != http.StatusSeeOther {
		t.Fatalf("begin = %d, want 303", begin.Code)
	}
	cb := deliverCallback(t, s, alice, idp.Authorize(t, begin.Header().Get("Location")), nil)
	if cb.Code != http.StatusOK {
		t.Fatalf("callback = %d, want 200 (body %q)", cb.Code, cb.Body.String())
	}

	q := idp.LastAuthorizeQuery()
	if q.Get("prompt") != "login" || q.Get("max_age") != "0" {
		t.Errorf("IdP was asked prompt=%q max_age=%q, want login/0", q.Get("prompt"), q.Get("max_age"))
	}

	for header, want := range map[string]string{
		"Cross-Origin-Opener-Policy": "same-origin",
		"X-Frame-Options":            "DENY",
		"Cache-Control":              "no-store",
	} {
		if got := cb.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	if csp := cb.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("CSP = %q, want frame-ancestors 'none'", csp)
	}

	raw := mintedSecret(t, cb.Body.String())
	toks := listDevices(t, s, "alice@example.com")
	if len(toks) != 1 {
		t.Fatalf("alice owns %d tokens, want 1", len(toks))
	}
	tok := toks[0]
	if tok.Name != "agent" || tok.OwnerSubject != "sub-alice" {
		t.Errorf("minted device = %+v, want the form's trimmed name pinned to sub-alice", tok)
	}
	if !strings.HasPrefix(raw, device.TokenPrefix) {
		t.Errorf("minted token %q lacks the %q prefix", raw, device.TokenPrefix)
	}
	if code := createCanvasWithToken(t, s, raw, "made-by-stepup-token"); code != http.StatusCreated {
		t.Errorf("create with the minted token = %d, want 201", code)
	}
	// Nothing was shared automatically: the new canvas is owner-only.
	if _, grants, err := canvas.GetOwnerGrants(s.metaDir, "made-by-stepup-token"); err != nil || len(grants) != 0 {
		t.Errorf("grants on the device's canvas = %+v (err %v), want none", grants, err)
	}
	for _, field := range []string{"May share to", "Auto-shares to"} {
		if strings.Contains(cb.Body.String(), field) {
			t.Errorf("minted page still shows %q", field)
		}
	}

	// The login session is untouched: the step-up issued no cookies.
	if cs := cb.Result().Cookies(); len(cs) != 0 {
		t.Errorf("step-up callback set cookies %v, want none", cs)
	}
}

// TestTokenMintBeginGate pins who may even start a step-up: a browser session,
// and nobody else.
func TestTokenMintBeginGate(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	userTok := mintDevice(t, s, "cli", "alice@example.com")

	tests := []struct {
		name     string
		cookie   *http.Cookie
		bearer   string
		wantCode int
	}{
		{"browser session", alice, "", http.StatusSeeOther},
		{"anonymous", nil, "", http.StatusUnauthorized},
		{"user token", nil, userTok, http.StatusForbidden},
		{"admin push token (no person to re-authenticate)", nil, "test-push-token", http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := beginMint(t, s, tt.cookie, url.Values{"name": {"x"}}, func(r *http.Request) {
				if tt.bearer != "" {
					r.Header.Set("Authorization", "Bearer "+tt.bearer)
				}
			})
			if rec.Code != tt.wantCode {
				t.Fatalf("POST %s = %d, want %d (body %q)", tokenMintPath, rec.Code, tt.wantCode, rec.Body.String())
			}
		})
	}
}

// TestTokenMintRefusesUnprintableName: a device's name reaches terminals, so it
// is checked before the person is sent off to sign in.
func TestTokenMintRefusesUnprintableName(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	for _, name := range []string{"laptop\x1b[2J", "a\u202eb", strings.Repeat("n", 101)} {
		if rec := beginMint(t, s, alice, url.Values{"name": {name}}, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("mint of %q = %d, want 400", name, rec.Code)
		}
	}
}

// TestTokenMintRouteNeedsOIDC proves the step-up route exists only on a hub
// that has an IdP to step up with -- and never on the default daemon.
func TestTokenMintRouteNeedsOIDC(t *testing.T) {
	def, _ := newTestServer(t)
	plain, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	for name, s := range map[string]*Server{"default daemon": def, "non-OIDC hub": plain} {
		t.Run(name, func(t *testing.T) {
			rec := beginMint(t, s, nil, url.Values{"name": {"x"}}, func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer test-push-token")
			})
			// The admin bearer gets the hub request past the gate, so a 404 here
			// is the mux saying the route does not exist.
			if rec.Code != http.StatusNotFound {
				t.Fatalf("POST %s = %d, want 404 (route not registered)", tokenMintPath, rec.Code)
			}
		})
	}
}
