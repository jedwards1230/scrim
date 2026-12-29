package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/config"
)

const testToken = "test-capability-token-0123456789abcdef"

// newAuthTestServer returns a Server with auth enabled and a known,
// deterministic token (bypassing Run(), which would otherwise mint a random
// one), plus one real canvas ("report") so tests can exercise the static
// canvas route and the SSE route, not just the index page.
func newAuthTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Config{
		Dir:         dir,
		Host:        "127.0.0.1",
		Port:        0,
		IdleTimeout: time.Hour,
		NoAuth:      false,
	}
	s := New(cfg)
	s.token = testToken

	canvasDir := filepath.Join(s.canvasesDir, "report")
	if err := os.MkdirAll(canvasDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canvasDir, "index.html"), []byte("<html><body>hi</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return s, ts
}

// TestConstantTimeEqual exercises constantTimeEqual for correctness. The
// timing-attack resistance itself can't be asserted in a unit test (there's
// no reliable way to measure constant-time behavior here); that property
// comes from delegating to crypto/subtle.ConstantTimeCompare directly (see
// the implementation and its doc comment in auth.go) rather than a plain
// "==" or bytes.Equal comparison.
func TestConstantTimeEqual(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{name: "equal", a: "abc123", b: "abc123", want: true},
		{name: "different content, same length", a: "abc123", b: "abc124", want: false},
		{name: "different length", a: "abc", b: "abc123", want: false},
		{name: "both empty", a: "", b: "", want: true},
		{name: "one empty", a: "", b: "abc123", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := constantTimeEqual(tt.a, tt.b); got != tt.want {
				t.Errorf("constantTimeEqual(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

// noRedirectClient returns an http.Client that never automatically follows
// a redirect -- so a test can inspect the 302 response itself (status,
// Location, Set-Cookie) rather than whatever the followed request lands on.
func noRedirectClient() *http.Client {
	return &http.Client{
		Timeout: 2 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// TestWithAuthAcceptRejectMatrix is the accept/reject matrix for the auth
// middleware: a valid token in the query, a valid cookie, an invalid token,
// and missing-everything, each run against a representative sample of every
// browser-facing route the daemon serves -- the index page, a static canvas
// asset, and the SSE endpoint -- since the middleware must gate all of
// them, not just /api/*. A valid query token against these routes redirects
// (see TestWithAuthQueryTokenRedirectsAndStripsToken for the full
// redirect-then-cookie-auth flow); every other case is unaffected by that
// change.
func TestWithAuthAcceptRejectMatrix(t *testing.T) {
	_, ts := newAuthTestServer(t)

	routes := []string{"/", "/c/report/", "/c/report/__events"}

	tests := []struct {
		name       string
		query      string
		cookie     *http.Cookie
		wantStatus int
	}{
		{
			name:       "valid token in query redirects to strip it",
			query:      "?t=" + testToken,
			wantStatus: http.StatusFound,
		},
		{
			name:       "invalid token in query",
			query:      "?t=wrong-token",
			wantStatus: http.StatusUnauthorized,
		},
		{
			// Regression test for the documented interaction in auth.go: a
			// present-but-wrong "?t=" is rejected even when the request also
			// carries an otherwise-valid session cookie -- it must not fall
			// back to cookie auth.
			name:       "invalid token in query with an otherwise-valid cookie",
			query:      "?t=wrong-token",
			cookie:     &http.Cookie{Name: authCookieName, Value: testToken},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "valid cookie, no query token",
			cookie:     &http.Cookie{Name: authCookieName, Value: testToken},
			wantStatus: http.StatusOK,
		},
		{
			name:       "invalid cookie, no query token",
			cookie:     &http.Cookie{Name: authCookieName, Value: "wrong-token"},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "missing everything",
			wantStatus: http.StatusUnauthorized,
		},
	}

	client := noRedirectClient()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, route := range routes {
				req, err := http.NewRequest(http.MethodGet, ts.URL+route+tt.query, nil)
				if err != nil {
					t.Fatal(err)
				}
				if tt.cookie != nil {
					req.AddCookie(tt.cookie)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("GET %s: %v", route, err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != tt.wantStatus {
					t.Errorf("GET %s%s status = %d, want %d", route, tt.query, resp.StatusCode, tt.wantStatus)
				}
				if tt.wantStatus == http.StatusFound {
					loc := resp.Header.Get("Location")
					if strings.Contains(loc, tokenQueryParam+"=") {
						t.Errorf("GET %s%s Location %q still carries the token query param", route, tt.query, loc)
					}
				}
			}
		})
	}
}

// TestWithAuthQueryTokenRedirectsAndStripsToken exercises the full
// browser-facing flow end to end: a valid "?t=" hit gets a 302 to the same
// path with the token stripped (other query params preserved) and the
// cookie set, and the redirected request -- now cookie-authenticated, no
// token in the URL -- succeeds.
func TestWithAuthQueryTokenRedirectsAndStripsToken(t *testing.T) {
	_, ts := newAuthTestServer(t)
	client := noRedirectClient()

	resp, err := client.Get(ts.URL + "/c/report/?t=" + testToken + "&extra=kept")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusFound)
	}

	loc := resp.Header.Get("Location")
	if loc != "/c/report/?extra=kept" {
		t.Errorf("Location = %q, want %q (token stripped, other query params preserved)", loc, "/c/report/?extra=kept")
	}

	var found *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == authCookieName {
			found = c
			break
		}
	}
	if found == nil {
		t.Fatal("302 response did not set the auth cookie")
	}
	if found.Value != testToken {
		t.Errorf("cookie value = %q, want %q", found.Value, testToken)
	}

	// Follow the redirect manually, presenting only the cookie -- exactly
	// what a browser does automatically -- with no token in the URL at all.
	req, err := http.NewRequest(http.MethodGet, ts.URL+loc, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(found)
	resp2, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("redirected request status = %d, want 200", resp2.StatusCode)
	}
}

// TestWithAuthAPIRoutesNotRedirected confirms /api/* is exempted from the
// query-token redirect: the CLI's own apiclient always presents the token
// as a query param and expects a direct response on every call, never a
// 302 -- which would otherwise silently turn a POST/DELETE into a GET (or
// fail outright against a client with no cookie jar to carry the cookie
// across the hop).
func TestWithAuthAPIRoutesNotRedirected(t *testing.T) {
	_, ts := newAuthTestServer(t)
	client := noRedirectClient()

	resp, err := client.Get(ts.URL + "/api/status?t=" + testToken)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/status?t=<valid> status = %d, want 200 (no redirect)", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		t.Errorf("GET /api/status?t=<valid> set a Location header (%q); /api/* must never redirect", loc)
	}
}

// TestWithAuthNoAuthBypassesGating confirms --no-auth disables the auth
// check entirely: even the SSE endpoint (which is otherwise gated like
// everything else) must serve a request with no token and no cookie at all.
func TestWithAuthNoAuthBypassesGating(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		Dir:         dir,
		Host:        "127.0.0.1",
		Port:        0,
		IdleTimeout: time.Hour,
		NoAuth:      true,
	}
	s := New(cfg)
	canvasDir := filepath.Join(s.canvasesDir, "report")
	if err := os.MkdirAll(canvasDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canvasDir, "index.html"), []byte("<html><body>hi</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)

	client := &http.Client{Timeout: 2 * time.Second}
	for _, route := range []string{"/", "/c/report/", "/c/report/__events"} {
		resp, err := client.Get(ts.URL + route)
		if err != nil {
			t.Fatalf("GET %s: %v", route, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s with --no-auth status = %d, want 200 (auth should be fully bypassed)", route, resp.StatusCode)
		}
	}
}

// TestLocalDaemonRefusesOtherOrigins: a page from another server on localhost
// sends this daemon's cookie along, since cookies have no port.
func TestLocalDaemonRefusesOtherOrigins(t *testing.T) {
	for _, noAuth := range []bool{false, true} {
		s, ts := newAuthTestServer(t)
		s.cfg.NoAuth = noAuth
		h := s.routes()
		host := strings.TrimPrefix(ts.URL, "http://")
		post := func(hdr map[string]string) int {
			req := httptest.NewRequest(http.MethodPost, ts.URL+"/api/canvases", strings.NewReader(`{"id":"report"}`))
			req.AddCookie(&http.Cookie{Name: authCookieName, Value: testToken})
			for k, v := range hdr {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec.Code
		}
		for name, hdr := range map[string]map[string]string{
			"another port": {"Origin": "http://127.0.0.1:1", "Sec-Fetch-Site": "same-site"},
			"another site": {"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"},
			"old browser":  {"Origin": "https://evil.example"},
			"a canvas":     {"Origin": "null", "Sec-Fetch-Site": "cross-site"},
		} {
			if got := post(hdr); got != http.StatusForbidden {
				t.Errorf("noAuth %v, %s: %d, want 403", noAuth, name, got)
			}
		}
		for name, hdr := range map[string]map[string]string{
			"no browser":      nil,
			"its own pages":   {"Origin": "http://" + host, "Sec-Fetch-Site": "same-origin"},
			"old, own origin": {"Origin": "http://" + host},
		} {
			if got := post(hdr); got == http.StatusForbidden || got == http.StatusUnauthorized {
				t.Errorf("noAuth %v, %s: %d, want it let through", noAuth, name, got)
			}
		}
	}
}

// TestNoAuthChecksTheHostname: a web page can point its own hostname here.
func TestNoAuthChecksTheHostname(t *testing.T) {
	s, _ := newAuthTestServer(t)
	get := func(host string) int {
		req := httptest.NewRequest(http.MethodGet, "/c/report/", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		return rec.Code
	}
	if got := get("evil.example"); got != http.StatusUnauthorized {
		t.Errorf("with a token: %d, want 401 as for anybody without it", got)
	}
	s.cfg.NoAuth, s.cfg.AllowHost, s.cfg.Host = true, "a.example, b.example", "bind.example"
	for host, want := range map[string]int{
		"evil.example": http.StatusForbidden, "evil.example:7777": http.StatusForbidden, "": http.StatusForbidden,
		"127.0.0.1:7777": http.StatusOK, "localhost:7777": http.StatusOK, "scrim.local:7777": http.StatusOK,
		"192.168.1.5": http.StatusOK, "a.example": http.StatusOK, "b.example:7777": http.StatusOK,
		"bind.example:7777": http.StatusOK,
	} {
		if got := get(host); got != want {
			t.Errorf("--no-auth, Host %q: %d, want %d", host, got, want)
		}
	}
	// Another machine can claim scrim.local when this one doesn't advertise it.
	s.cfg.NoMDNS = true
	if got := get("scrim.local:7777"); got != http.StatusForbidden {
		t.Errorf("scrim.local with --no-mdns: %d, want 403", got)
	}
	s.cfg.NoMDNS, s.cfg.Host = false, "127.0.0.1"
	if got := get("scrim.local:7777"); got != http.StatusForbidden {
		t.Errorf("scrim.local on loopback: %d, want 403", got)
	}
}

// TestNoAuthFramesNeedTheirToken: any origin may read a frame route's answer, so
// it asks for its token even when nothing else does.
func TestNoAuthFramesNeedTheirToken(t *testing.T) {
	s, _ := newAuthTestServer(t)
	s.cfg.NoAuth = true
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "127.0.0.1:7777"
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		return rec
	}
	for _, path := range []string{"/c/report/__raw/x/", "/c/report/__raw/%2Fx/", "/c/report/__raw/%2F/", "/c/report/__raw/x%2Fy/"} {
		if got := get(path).Code; got != http.StatusNotFound {
			t.Errorf("%s, a made-up frame token = %d, want 404", path, got)
		}
	}
	src := iframeSrc(t, get("/c/report/").Body.String())
	if got := get(src).Code; got != http.StatusOK {
		t.Errorf("the shell's own frame = %d, want 200", got)
	}
}
