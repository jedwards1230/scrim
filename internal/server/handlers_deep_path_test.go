package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// writeCanvasFile writes body at rel (a slash path) inside canvas id,
// creating any parent directories.
func writeCanvasFile(t *testing.T, s *Server, id, rel, body string) {
	t.Helper()
	p := filepath.Join(s.canvasesDir, id, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// getWithHeaders performs a GET through s's full handler, with an optional
// cookie and extra request headers, and never follows a redirect.
func getWithHeaders(t *testing.T, s *Server, path string, cookie *http.Cookie, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

// navigate is the headers a browser sends for a top-level page load.
var navigate = map[string]string{
	"Sec-Fetch-Dest": "document",
	"Sec-Fetch-Mode": "navigate",
	"Accept":         "text/html,application/xhtml+xml,*/*;q=0.8",
}

// newDeepHub is a non-OIDC hub (loopback allowed, as httptest requests come
// from 192.0.2.1 -- so allow that too) with a multi-page canvas "deep".
func newDeepHub(t *testing.T) *Server {
	t.Helper()
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8", "192.0.2.0/24"}, "")
	writeCanvas(t, s, "deep", `<!doctype html><html><body>root <a href="page2.html">next</a></body></html>`)
	writeCanvasFile(t, s, "deep", "page2.html", `<!doctype html><html><body>page two <a href="sub/">sub</a></body></html>`)
	writeCanvasFile(t, s, "deep", "sub/index.html", `<!doctype html><html><body>sub index <a href="../page2.html">back</a></body></html>`)
	writeCanvasFile(t, s, "deep", "notes/index.md", "# Notes\n")
	writeCanvasFile(t, s, "deep", "with space.html", `<html><body>spaced</body></html>`)
	writeCanvasFile(t, s, "deep", "a?b.html", `<html><body>question</body></html>`)
	writeCanvasFile(t, s, "deep", "pic.svg", `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	writeCanvasFile(t, s, "deep", "feed.xml", `<?xml version="1.0"?><x/>`)
	writeCanvasFile(t, s, "deep", "data.json", `{"a":1}`)
	writeCanvasFile(t, s, "deep", "noext", `<html><body><script>alert(1)</script></body></html>`)
	return s
}

// TestHubDeepHTMLNavigationRedirectsIntoShell: on a hub, a browser's top-level
// navigation to a deeper HTML page lands on the shell, told which page to
// frame -- never on the page itself served on the hub's origin.
func TestHubDeepHTMLNavigationRedirectsIntoShell(t *testing.T) {
	s := newDeepHub(t)

	tests := []struct {
		path, wantPage, wantQuery string
	}{
		{"/c/deep/page2.html", "page2.html", ""},
		{"/c/deep/sub/", "sub/", ""},
		{"/c/deep/sub/index.html", "sub/index.html", ""},
		{"/c/deep/notes/", "notes/", ""}, // index.md renders to HTML, so it is a page too
		{"/c/deep/with%20space.html", "with space.html", ""},
		{"/c/deep/index.html", "index.html", ""},
		// The page's own query rides in its own parameter.
		{"/c/deep/page2.html?x=1&y=two", "page2.html", "x=1&y=two"},
		// A literal "?" in a file name is part of the page, never a query.
		{"/c/deep/a%3Fb.html", "a?b.html", ""},
	}
	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			rec := getWithHeaders(t, s, tc.path, nil, navigate)
			if rec.Code != http.StatusFound {
				t.Fatalf("GET %s = %d, want 302 into the shell; body:\n%s", tc.path, rec.Code, rec.Body.String())
			}
			loc, err := url.Parse(rec.Header().Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			if loc.Path != "/c/deep/" {
				t.Errorf("Location path = %q, want the shell /c/deep/", loc.Path)
			}
			if got := loc.Query().Get(shellPageParam); got != tc.wantPage {
				t.Errorf("Location page = %q, want %q", got, tc.wantPage)
			}
			if got := loc.Query().Get(shellPageQueryParam); got != tc.wantQuery {
				t.Errorf("Location pq = %q, want %q", got, tc.wantQuery)
			}
			// Following the redirect frames the page.
			shell := getWithHeaders(t, s, loc.String(), nil, navigate)
			if shell.Code != http.StatusOK {
				t.Fatalf("shell at %s = %d, want 200", loc, shell.Code)
			}
			if strings.Contains(rec.Body.String(), "<body>") && strings.Contains(rec.Body.String(), "page two") {
				t.Error("the redirect leaked the page's content")
			}
		})
	}
}

// TestHubShellFramesTheRequestedPage follows the redirect: the shell frames
// exactly the requested page on the frame route, which serves it sandboxed.
func TestHubShellFramesTheRequestedPage(t *testing.T) {
	s := newDeepHub(t)

	tests := []struct {
		page, query, wantSrcSuffix, wantBody string
	}{
		{"page2.html", "", "page2.html", "page two"},
		{"sub/", "", "sub/", "sub index"},
		{"notes/", "", "notes/", `<h1 id="notes">Notes</h1>`},
		{"with space.html", "", "with%20space.html", "spaced"},
		{"a?b.html", "", "a%3Fb.html", "question"},
		{"/page2.html", "", "page2.html", "page two"}, // a leading slash is not doubled
		{"page2.html", "x=1&y=two", "page2.html?x=1&y=two", "page two"},
		{"page2.html", "%zz", "page2.html", "page two"}, // a malformed query is dropped
	}
	for _, tc := range tests {
		t.Run(tc.page+"?"+tc.query, func(t *testing.T) {
			v := url.Values{shellPageParam: {tc.page}}
			if tc.query != "" {
				v.Set(shellPageQueryParam, tc.query)
			}
			rec := getWithHeaders(t, s, "/c/deep/?"+v.Encode(), nil, navigate)
			if rec.Code != http.StatusOK {
				t.Fatalf("shell for page %q = %d, want 200", tc.page, rec.Code)
			}
			src := iframeSrc(t, rec.Body.String())
			re := regexp.MustCompile(`^/c/deep/__raw/[A-Za-z0-9_-]{43}/` + regexp.QuoteMeta(tc.wantSrcSuffix) + `$`)
			if !re.MatchString(src) {
				t.Fatalf("iframe src = %q, want /c/deep/__raw/<token>/%s", src, tc.wantSrcSuffix)
			}
			frame := getWithHeaders(t, s, src, nil, map[string]string{"Sec-Fetch-Dest": "iframe"})
			if frame.Code != http.StatusOK {
				t.Fatalf("framed GET %s = %d, want 200", src, frame.Code)
			}
			if !strings.Contains(frame.Body.String(), tc.wantBody) {
				t.Errorf("framed page body = %q, want it to contain %q", frame.Body.String(), tc.wantBody)
			}
			if got := frame.Header().Get("Content-Security-Policy"); got != "sandbox "+frameSandboxPolicy {
				t.Errorf("framed page CSP = %q, want the sandbox", got)
			}
		})
	}
}

// TestHubShellRejectsBadPages: a page that does not exist, or that tries to
// climb out of the canvas, 404s exactly like the deep path itself would.
func TestHubShellRejectsBadPages(t *testing.T) {
	s := newDeepHub(t)
	for _, page := range []string{"missing.html", "../../../etc/passwd", "sub/../../x", ".hidden", "sub/.git/config"} {
		rec := getWithHeaders(t, s, "/c/deep/?"+url.Values{shellPageParam: {page}}.Encode(), nil, navigate)
		if rec.Code != http.StatusNotFound {
			t.Errorf("shell for page %q = %d, want 404", page, rec.Code)
		}
	}
}

// TestHubMultiPageCanvasWorksInsideTheFrame walks a multi-page canvas the way a
// viewer clicking links inside the frame would: every relative link resolves
// under the same frame prefix, so each page loads through the frame route --
// sandboxed, with the shell's reload listener -- and never through a deep path.
func TestHubMultiPageCanvasWorksInsideTheFrame(t *testing.T) {
	s := newDeepHub(t)

	shell := getWithHeaders(t, s, "/c/deep/", nil, navigate)
	if shell.Code != http.StatusOK {
		t.Fatalf("shell = %d", shell.Code)
	}
	cur, err := url.Parse(iframeSrc(t, shell.Body.String()))
	if err != nil {
		t.Fatal(err)
	}
	prefix := cur.Path

	hrefRe := regexp.MustCompile(`<a href="([^"]+)"`)
	for _, want := range []string{"root", "page two", "sub index", "page two"} {
		rec := getWithHeaders(t, s, cur.String(), nil, map[string]string{"Sec-Fetch-Dest": "iframe"})
		if rec.Code != http.StatusOK {
			t.Fatalf("framed GET %s = %d, want 200", cur, rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, want) {
			t.Fatalf("framed GET %s body = %q, want %q", cur, body, want)
		}
		if !strings.Contains(body, frameScript) {
			t.Errorf("framed page %s lacks the shell's reload listener", cur)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != "sandbox "+frameSandboxPolicy {
			t.Errorf("framed page %s CSP = %q, want the sandbox", cur, got)
		}
		m := hrefRe.FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("no link on %s", cur)
		}
		next, err := url.Parse(m[1])
		if err != nil {
			t.Fatal(err)
		}
		cur = cur.ResolveReference(next)
		if !strings.HasPrefix(cur.Path, prefix) {
			t.Fatalf("link %q resolved to %s, outside the frame prefix %s", m[1], cur.Path, prefix)
		}
	}
}

// TestHubDeepPathsServeSandboxed: every deep-path response a hub does NOT
// redirect -- a client with no Fetch Metadata (curl, an agent reading its own
// output), a non-document load, a non-HTML document -- still carries the CSP
// sandbox and nosniff, so nothing from a canvas is ever a document on the
// hub's origin. The bytes stay addressable.
func TestHubDeepPathsServeSandboxed(t *testing.T) {
	s := newDeepHub(t)

	tests := []struct {
		name, path string
		hdr        map[string]string
		wantBody   string // substring
	}{
		{"html, no fetch metadata (curl)", "/c/deep/page2.html", nil, "page two"},
		{"html, Accept text/html but no fetch metadata", "/c/deep/page2.html", map[string]string{"Accept": "text/html"}, "page two"},
		{"html loaded into a frame", "/c/deep/page2.html", map[string]string{"Sec-Fetch-Dest": "iframe"}, "page two"},
		{"html fetched", "/c/deep/page2.html", map[string]string{"Sec-Fetch-Dest": "empty"}, "page two"},
		{"svg navigated to", "/c/deep/pic.svg", navigate, "<script>alert(1)</script>"},
		{"xml navigated to", "/c/deep/feed.xml", navigate, "<x/>"},
		{"extensionless html navigated to", "/c/deep/noext", navigate, "<script>alert(1)</script>"},
		{"json", "/c/deep/data.json", nil, `{"a":1}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := getWithHeaders(t, s, tc.path, nil, tc.hdr)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", tc.path, rec.Code)
			}
			if got := rec.Header().Get("Content-Security-Policy"); got != "sandbox "+frameSandboxPolicy {
				t.Errorf("CSP = %q, want %q", got, "sandbox "+frameSandboxPolicy)
			}
			if strings.Contains(rec.Header().Get("Content-Security-Policy"), "allow-same-origin") {
				t.Error("the deep-path sandbox grants allow-same-origin")
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
			body := rec.Body.String()
			if !strings.Contains(body, tc.wantBody) {
				t.Errorf("body = %q, want it to contain %q", body, tc.wantBody)
			}
			// An opaque-origin page cannot hold an EventSource; it gets the
			// inert listener, not a doomed stream to the hub.
			if strings.Contains(body, "new EventSource(") {
				t.Error("a sandboxed deep page carries the EventSource reload script")
			}
		})
	}

	// The frame route carries nosniff on a hub too.
	rec := getWithHeaders(t, s, frameURL(t, s, "deep")+"data.json", nil, nil)
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("framed X-Content-Type-Options = %q, want nosniff", got)
	}
}

// TestHubShellRestrictsFrameSources: the hub shell limits what its frame may
// hold to this origin, so a canvas link cannot put a third-party page under
// the shell's postMessage relay -- without restricting the shell's own inline
// script and styles.
func TestHubShellRestrictsFrameSources(t *testing.T) {
	s := newDeepHub(t)
	for _, path := range []string{"/c/deep/", "/c/deep/?page=page2.html"} {
		rec := getWithHeaders(t, s, path, nil, navigate)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "frame-src 'self'") {
			t.Errorf("GET %s CSP = %q, want frame-src 'self'", path, csp)
		}
		for _, d := range []string{"default-src", "script-src", "style-src", "sandbox"} {
			if strings.Contains(csp, d) {
				t.Errorf("shell CSP %q carries %s, which would break the shell's own inline script/styles", csp, d)
			}
		}
	}
}

// TestOIDCHubGranteeDeepPathIsNeverOnTheHubOrigin reproduces the review probe:
// a viewer with a grant opening /c/notes/evil.html with their session. It must
// not be served unsandboxed on the hub's origin -- a navigation is redirected
// into the shell, anything else is sandboxed.
func TestOIDCHubGranteeDeepPathIsNeverOnTheHubOrigin(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "notes", "alice@example.com")
	writeCanvasFile(t, s, "notes", "evil.html", `<!doctype html><script>fetch("/api/tokens")</script>`)
	if err := canvas.AddGrant(s.metaDir, "notes", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)

	nav := getWithHeaders(t, s, "/c/notes/evil.html", bob, navigate)
	if nav.Code != http.StatusFound {
		t.Fatalf("grantee navigation = %d, want 302 into the shell", nav.Code)
	}
	if loc := nav.Header().Get("Location"); loc != "/c/notes/?page=evil.html" {
		t.Errorf("Location = %q, want /c/notes/?page=evil.html", loc)
	}
	shell := getWithHeaders(t, s, nav.Header().Get("Location"), bob, navigate)
	if shell.Code != http.StatusOK {
		t.Fatalf("shell = %d, want 200", shell.Code)
	}
	src := iframeSrc(t, shell.Body.String())
	if !strings.HasSuffix(src, "/evil.html") || !strings.HasPrefix(src, "/c/notes/__raw/") {
		t.Errorf("iframe src = %q, want the framed evil.html", src)
	}
	if shell.Header().Get("Content-Security-Policy") != shellCSP {
		t.Errorf("shell CSP = %q, want %q", shell.Header().Get("Content-Security-Policy"), shellCSP)
	}

	raw := getWithHeaders(t, s, "/c/notes/evil.html", bob, map[string]string{"Accept": "text/html"})
	if raw.Code != http.StatusOK {
		t.Fatalf("grantee non-navigation GET = %d, want 200", raw.Code)
	}
	if got := raw.Header().Get("Content-Security-Policy"); got != "sandbox "+frameSandboxPolicy {
		t.Errorf("grantee deep page CSP = %q, want the sandbox", got)
	}
}

// TestHubDeepNavigationCarriesTheLinkSecret: a share-link viewer's ?k= rides
// the redirect as the SHELL's own credential (not folded into the page), so the
// shell authenticates and frames the page.
func TestHubDeepNavigationCarriesTheLinkSecret(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "linked", "alice@example.com")
	writeCanvasFile(t, s, "linked", "page2.html", `<html><body>linked two</body></html>`)
	const secret = "abc+def/ghi=" //nolint:gosec // a test fixture, not a credential
	if err := canvas.AddGrant(s.metaDir, "linked", canvas.Grant{
		Kind:           canvas.GrantLink,
		LinkID:         "l1",
		LinkSecretHash: canvas.HashLinkSecret(secret),
	}); err != nil {
		t.Fatal(err)
	}

	nav := getWithHeaders(t, s, "/c/linked/page2.html?k="+url.QueryEscape(secret)+"&x=1", nil, navigate)
	if nav.Code != http.StatusFound {
		t.Fatalf("link-grant navigation = %d, want 302", nav.Code)
	}
	loc, err := url.Parse(nav.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if got := loc.Query().Get("k"); got != secret {
		t.Errorf("redirect k = %q, want the link secret", got)
	}
	if got := loc.Query().Get(shellPageParam); got != "page2.html" {
		t.Errorf("redirect page = %q, want page2.html", got)
	}
	if got := loc.Query().Get(shellPageQueryParam); got != "x=1" {
		t.Errorf("redirect pq = %q, want x=1 (secret kept out of the page's query)", got)
	}

	shell := getWithHeaders(t, s, loc.String(), nil, navigate)
	if shell.Code != http.StatusOK {
		t.Fatalf("link-grant shell = %d, want 200", shell.Code)
	}
	src := iframeSrc(t, shell.Body.String())
	if strings.Contains(src, "k=") {
		t.Errorf("frame src %q carries the link secret", src)
	}
	frame := getWithHeaders(t, s, src, nil, nil)
	if frame.Code != http.StatusOK || !strings.Contains(frame.Body.String(), "linked two") {
		t.Errorf("framed page = %d %q, want 200 with the page", frame.Code, frame.Body.String())
	}
}

// TestLocalDaemonDeepPathsAreSandboxed: a canvas is untrusted on the local
// daemon too, whose cookie allows everything there.
func TestLocalDaemonDeepPathsAreSandboxed(t *testing.T) {
	s, _ := newTestServer(t)
	writeCanvas(t, s, "deep", "<html><body>root</body></html>")
	writeCanvasFile(t, s, "deep", "page2.html", `<!doctype html><html><body>page two</body></html>`)
	for name, body := range map[string]string{
		"pic.svg": `<svg xmlns="http://www.w3.org/2000/svg"/>`, "notes.bin": "<html>", "a.pdf": "<html>", "favicon.ico": "<html>",
		"dir.pdf/index.html": "<html>",
	} {
		writeCanvasFile(t, s, "deep", name, body)
	}

	nav := getWithHeaders(t, s, "/c/deep/page2.html?x=1", nil, navigate)
	if loc := nav.Header().Get("Location"); nav.Code != http.StatusFound || loc != "/c/deep/?page=page2.html&pq=x%3D1" {
		t.Fatalf("navigating to a deep page = %d to %q, want the shell", nav.Code, loc)
	}
	shell := getWithHeaders(t, s, nav.Header().Get("Location"), nil, navigate)
	if src := iframeSrc(t, shell.Body.String()); !regexp.MustCompile(`^/c/deep/__raw/[A-Za-z0-9_-]{43}/page2\.html\?x=1$`).MatchString(src) {
		t.Errorf("shell frames %q, want the page asked for", src)
	}

	for path, wantCSP := range map[string]string{
		"page2.html": "sandbox " + frameSandboxPolicy, "pic.svg": "sandbox " + frameSandboxPolicy,
		"notes.bin": "sandbox " + frameSandboxPolicy, "favicon.ico": "sandbox " + frameSandboxPolicy,
		"dir.pdf/": "sandbox " + frameSandboxPolicy, "a.pdf?view": "sandbox " + frameSandboxPolicy,
		// Chrome's PDF viewer doesn't open in a sandbox.
		"a.pdf": "",
	} {
		rec := getWithHeaders(t, s, "/c/deep/"+path, nil, nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Security-Policy") != wantCSP || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s = %d, headers %v, want 200, CSP %q and nosniff", path, rec.Code, rec.Header(), wantCSP)
		}
		if ct := rec.Header().Get("Content-Type"); path == "a.pdf" && ct != "application/pdf" {
			t.Errorf("a.pdf is served as %q", ct)
		}
	}
}

// TestHubOtherCanvasByteRoutesAreSandboxed covers the two other routes that
// hand canvas-authored bytes to a browser session on the hub's origin: the
// machine-API file read (session-readable under OIDC) and an authored
// favicon.ico. Neither may be a document on the hub's origin.
func TestHubOtherCanvasByteRoutesAreSandboxed(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "notes", "alice@example.com")
	writeCanvasFile(t, s, "notes", "evil.html", `<!doctype html><script>fetch("/api/tokens")</script>`)
	writeCanvasFile(t, s, "notes", "favicon.ico", `<!doctype html><html><script>fetch("/api/tokens")</script></html>`)
	if err := canvas.AddGrant(s.metaDir, "notes", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)

	files := getWithHeaders(t, s, "/api/canvases/notes/files/evil.html", bob, navigate)
	if files.Code != http.StatusOK {
		t.Fatalf("session file read = %d, want 200", files.Code)
	}
	if got := files.Header().Get("Content-Security-Policy"); got != "sandbox" {
		t.Errorf("file read CSP = %q, want a bare sandbox", got)
	}

	fav := getWithHeaders(t, s, "/c/notes/favicon.ico", bob, navigate)
	if fav.Code != http.StatusOK {
		t.Fatalf("favicon = %d, want 200", fav.Code)
	}
	if got := fav.Header().Get("Content-Security-Policy"); got != "sandbox "+frameSandboxPolicy {
		t.Errorf("favicon CSP = %q, want the sandbox", got)
	}
	if got := fav.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("favicon X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := fav.Header().Get("Content-Type"); got != "image/x-icon" {
		t.Errorf("favicon Content-Type = %q, want image/x-icon (declared, never sniffed)", got)
	}
}

// TestLocalDeepNavigationWithoutFetchMetadata: browsers send no Sec-Fetch-* to
// a plain-HTTP address beyond loopback, and must still land on the shell.
func TestLocalDeepNavigationWithoutFetchMetadata(t *testing.T) {
	s, _ := newAuthTestServer(t)
	s.cfg.NoAuth = true
	writeCanvas(t, s, "deep", "root")
	writeCanvasFile(t, s, "deep", "page2.html", "page two")
	for _, tc := range []struct {
		name, host, accept string
		want               int
	}{
		{"browser on the LAN", "192.168.1.5:7777", navigate["Accept"], http.StatusFound},
		{"curl on the LAN", "192.168.1.5:7777", "*/*", http.StatusOK},
		{"loopback, where a browser sends them", "127.0.0.1:7777", "text/html", http.StatusOK},
		{"IPv6 loopback", "[::1]:7777", "text/html", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, "/c/deep/page2.html", nil)
		req.Host = tc.host
		req.Header.Set("Accept", tc.accept)
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, rec.Code, tc.want)
		}
	}
}
