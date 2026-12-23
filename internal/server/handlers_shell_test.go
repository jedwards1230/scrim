package server

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// writeCanvas creates a canvas directory with an index.html holding body.
func writeCanvas(t *testing.T, s *Server, id, body string) {
	t.Helper()
	dir := filepath.Join(s.canvasesDir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestCanvasShellRendersAtRoot pins the shell's contract on the default
// daemon: the canvas root serves scrim's own chrome (title, menu, the
// always-available items) around a sandboxed iframe pointing at the framed
// canvas path.
func TestCanvasShellRendersAtRoot(t *testing.T) {
	s, ts := newTestServer(t)
	if _, err := canvas.Create(s.canvasesDir, s.metaDir, "shell1", "My Shell", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	writeCanvas(t, s, "shell1", "<html><body>inner content</body></html>")

	resp, err := http.Get(ts.URL + "/c/shell1/")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /c/shell1/ status = %d, want 200", resp.StatusCode)
	}
	body := readBody(t, resp)

	for _, want := range []string{
		`<span class="name">My Shell</span>`, // the canvas title in the bar
		// The title itself is the menu's trigger -- a real button, not a div.
		`id="menu-btn" class="title-btn"`,
		`aria-controls="canvas-menu"`,
		`aria-expanded="false"`, // with announced state
		`>Version history<`,     // always-present menu items
		`>Refresh<`,
		`href="/">All artifacts<`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("shell missing %q", want)
		}
	}

	// The iframe points at the framed canvas path, with a frame token in it.
	if src := iframeSrc(t, body); !regexp.MustCompile(`^/c/shell1/__raw/[A-Za-z0-9_-]{43}/$`).MatchString(src) {
		t.Errorf("iframe src = %q, want /c/shell1/__raw/<frame token>/", src)
	}

	// The iframe is sandboxed onto an opaque origin (#138): exactly the
	// documented tokens, and never allow-same-origin or an escape hatch.
	if !strings.Contains(body, `sandbox="`+frameSandboxPolicy+`"`) {
		t.Errorf("shell iframe is not sandboxed with %q:\n%s", frameSandboxPolicy, body)
	}
	for _, forbidden := range []string{"allow-same-origin", "allow-top-navigation", "allow-popups-to-escape-sandbox"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("shell grants %q; the frame must stay on an opaque origin it cannot leave", forbidden)
		}
	}

	// The canvas's own content must NOT be inlined -- it lives in the iframe.
	if strings.Contains(body, "inner content") {
		t.Error("shell inlined the canvas content; it must be framed, not embedded")
	}
}

// iframeSrc pulls the canvas iframe's (unescaped) src out of a rendered shell.
func iframeSrc(t *testing.T, body string) string {
	t.Helper()
	const marker = `<iframe id="canvas-frame" class="frame" src="`
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("no canvas iframe in the shell:\n%s", body)
	}
	rest := body[i+len(marker):]
	return html.UnescapeString(rest[:strings.IndexByte(rest, '"')])
}

// TestCanvasShellOwnsTheOneEventSource pins the live-reload split (#138): the
// sandboxed frame cannot hold an EventSource (its origin is opaque), so the
// SHELL holds the canvas's one SSE connection and the framed canvas carries
// only the postMessage listener. Exactly one EventSource per viewer, as before
// the sandbox: two would double the gallery's viewer count and the hub's
// per-canvas caps.
func TestCanvasShellOwnsTheOneEventSource(t *testing.T) {
	s, ts := newTestServer(t)
	writeCanvas(t, s, "noreload", "<html><body>hi</body></html>")

	resp, err := http.Get(ts.URL + "/c/noreload/")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body := readBody(t, resp)

	if n := strings.Count(body, "new EventSource("); n != 1 {
		t.Errorf("shell opens %d EventSources, want exactly 1", n)
	}
	if !strings.Contains(body, `data-events-url="/c/noreload/__events"`) {
		t.Errorf("shell does not point its EventSource at the canvas's stream:\n%s", body)
	}

	rawResp, err := http.Get(ts.URL + iframeSrc(t, body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawResp.Body.Close() }()
	rawBody := readBody(t, rawResp)
	if strings.Contains(rawBody, "__events") || strings.Contains(rawBody, "new EventSource(") {
		t.Errorf("framed canvas opens its own EventSource; the shell owns SSE: %s", rawBody)
	}
	if !strings.Contains(rawBody, frameScript) {
		t.Errorf("framed canvas missing its postMessage reload listener: %s", rawBody)
	}
	if !strings.Contains(rawBody, "hi") {
		t.Errorf("framed canvas missing its content: %s", rawBody)
	}
}

// TestCanvasFrameServesTheCanvasSandboxed proves the framed path serves the
// canvas root unchanged apart from the injected listener, and shapes the
// response for an opaque-origin document: a CSP sandbox (so the URL opened in
// its own tab is still not on the hub's origin) and a credential-less CORS
// allowance (so the canvas can fetch its own files).
func TestCanvasFrameServesTheCanvasSandboxed(t *testing.T) {
	s, ts := newTestServer(t)
	doc := "<!doctype html>\n<html><head><title>t</title></head><body><h1>Doc</h1></body></html>"
	writeCanvas(t, s, "same", doc)
	if err := os.WriteFile(filepath.Join(s.canvasesDir, "same", "data.json"), []byte(`{"a":1}`), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		path, wantBody string
	}{
		{"", string(injectFrameScript([]byte(doc)))},
		{"data.json", `{"a":1}`},
	} {
		resp, err := http.Get(ts.URL + frameURL(t, s, "same") + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		body := readBody(t, resp)
		_ = resp.Body.Close()
		if body != tc.wantBody {
			t.Errorf("framed %q body = %q, want %q", tc.path, body, tc.wantBody)
		}
		if got, want := resp.Header.Get("Content-Security-Policy"), "sandbox "+frameSandboxPolicy; got != want {
			t.Errorf("framed %q CSP = %q, want %q", tc.path, got, want)
		}
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
			t.Errorf("framed %q Access-Control-Allow-Origin = %q, want *", tc.path, got)
		}
		if got := resp.Header.Get("Access-Control-Allow-Credentials"); got != "" {
			t.Errorf("framed %q Access-Control-Allow-Credentials = %q; the wildcard must never carry credentials", tc.path, got)
		}
	}
}

// TestCanvasRawRootRedirectsToShell: the pre-token frame URL, /c/{id}/__raw/,
// lands on the shell (which mints a token) rather than a 404.
func TestCanvasRawRootRedirectsToShell(t *testing.T) {
	s, ts := newTestServer(t)
	writeCanvas(t, s, "old", "<html><body>x</body></html>")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(ts.URL + "/c/old/__raw/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/c/old/" {
		t.Errorf("GET /c/old/__raw/ = %d Location %q, want 302 to /c/old/", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// TestCanvasDeepPathsBypassTheShell pins the local daemon's "only the exact
// root" rule: a deeper path is still served raw, with no chrome around it. A
// hub frames or sandboxes deep paths instead (handlers_deep_path_test.go).
func TestCanvasDeepPathsBypassTheShell(t *testing.T) {
	s, ts := newTestServer(t)
	writeCanvas(t, s, "deep", "<html><body>root</body></html>")
	if err := os.WriteFile(filepath.Join(s.canvasesDir, "deep", "page2.html"),
		[]byte("<!doctype html><html><body>page two</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(ts.URL + "/c/deep/page2.html")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body := readBody(t, resp)
	if !strings.Contains(body, "page two") {
		t.Errorf("deep path body = %q, want the raw file's content", body)
	}
	if strings.Contains(body, `id="menu-btn"`) {
		t.Error("a deep canvas path must not be wrapped in the shell")
	}
}

// TestCanvasShellDisabledItemsRenderDisabled pins the two menu entries with no
// backend behind them: they are visible (so the surface is discoverable) but
// inert and labelled as such.
func TestCanvasShellDisabledItemsRenderDisabled(t *testing.T) {
	s, ts := newTestServer(t)
	writeCanvas(t, s, "disabled", "<html><body>x</body></html>")

	resp, err := http.Get(ts.URL + "/c/disabled/")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body := readBody(t, resp)

	for _, item := range []string{"Rename", "Pin"} {
		want := `disabled aria-disabled="true" title="Not yet supported">` + item + `<`
		if !strings.Contains(body, want) {
			t.Errorf("%s menu item is not rendered disabled (looking for %q)", item, want)
		}
	}
}

// TestCanvasShellNoIdentityChromeWithoutOIDC mirrors the gallery's rule (see
// TestIndexNoIdentityChromeWithoutOIDC): with no OIDC the shell still renders,
// but nothing identity-flavored appears.
func TestCanvasShellNoIdentityChromeWithoutOIDC(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	writeCanvas(t, s, "plain", "<html><body>x</body></html>")

	req := httptest.NewRequest(http.MethodGet, "/c/plain/", nil)
	req.Header.Set("Accept", "text/html")
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /c/plain/ (non-OIDC hub) = %d, want 200", rec.Code)
	}
	body := rec.Body.String()

	// The non-identity chrome is still there.
	for _, want := range []string{`id="menu-btn"`, `>Refresh<`, `>Version history<`, `All artifacts`} {
		if !strings.Contains(body, want) {
			t.Errorf("non-OIDC shell missing %q", want)
		}
	}
	for _, unwanted := range []string{`class="chip"`, `data-share=`, `data-duplicate=`, `id="share-dialog"`, "Artifact by"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("non-OIDC shell unexpectedly contains %q", unwanted)
		}
	}
}

// shellGET fetches a canvas shell as a browser would, optionally carrying a
// session cookie.
func shellGET(t *testing.T, s *Server, id string, cookie *http.Cookie) (string, int) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/c/"+id+"/", nil)
	req.Header.Set("Accept", "text/html")
	req.RemoteAddr = "127.0.0.1:12345"
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec.Body.String(), rec.Code
}

// TestCanvasShellIdentityChromeUnderOIDC proves the ownership line, the
// principal chip, Share, and Duplicate appear for a canvas's owner -- and that
// a viewer who only has a VIEW grant gets the ownership line naming the owner
// but neither write affordance (the copy endpoint would refuse them anyway).
func TestCanvasShellIdentityChromeUnderOIDC(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")
	if err := canvas.AddGrant(s.metaDir, "alices", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}

	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	body, code := shellGET(t, s, "alices", alice)
	if code != http.StatusOK {
		t.Fatalf("GET /c/alices/ (alice) = %d, want 200", code)
	}
	for _, want := range []string{
		"Artifact by you",
		"Updated ",
		`title="Your access">Editor<`,
		`class="chip"`,
		`data-share="alices"`,
		`data-duplicate="alices"`,
		`id="share-dialog"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("owner's shell missing %q", want)
		}
	}

	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)
	bobBody, bobCode := shellGET(t, s, "alices", bob)
	if bobCode != http.StatusOK {
		t.Fatalf("GET /c/alices/ (bob, view grant) = %d, want 200", bobCode)
	}
	if !strings.Contains(bobBody, "Artifact by alice@example.com") {
		t.Error("a shared viewer's shell should name the owner")
	}
	for _, unwanted := range []string{`data-share="alices"`, `data-duplicate="alices"`} {
		if strings.Contains(bobBody, unwanted) {
			t.Errorf("a view-only viewer must not get %q", unwanted)
		}
	}
}

// TestCanvasShellRawPathIsPerCanvasGated proves the framed path is gated by
// its frame token and nothing else: bob's own session cookie cannot read a
// canvas he can't see through it, with or without a token-shaped segment, and
// alice's token -- which works with no cookie at all, as the opaque-origin
// frame needs -- authorizes only the canvas it was minted for.
func TestCanvasShellRawPathIsPerCanvasGated(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "secret", "alice@example.com")
	ownedCanvas(t, s, "other", "alice@example.com")

	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	shell := getAs(t, s, "/c/secret/", alice, "text/html")
	if shell.Code != http.StatusOK {
		t.Fatalf("alice GET /c/secret/ = %d, want 200", shell.Code)
	}
	src := iframeSrc(t, shell.Body.String())
	tok := strings.TrimSuffix(strings.TrimPrefix(src, "/c/secret/__raw/"), "/")

	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)
	for _, tc := range []struct {
		name   string
		path   string
		cookie *http.Cookie
		want   int
	}{
		{"alice's token, no cookie", src, nil, http.StatusOK},
		{"alice's token, deeper file", src + "index.html", nil, http.StatusOK},
		{"bob's cookie, no token", "/c/secret/__raw/x/", bob, http.StatusNotFound},
		{"bob's cookie, forged token", "/c/secret/__raw/" + strings.Repeat("A", frameTokenLen) + "/", bob, http.StatusNotFound},
		{"alice's own cookie never stands in for a token", "/c/secret/__raw/x/", alice, http.StatusNotFound},
		{"alice's token replayed on another canvas", "/c/other/__raw/" + tok + "/", nil, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rec := getAs(t, s, tc.path, tc.cookie, "text/html"); rec.Code != tc.want {
				t.Errorf("GET %s = %d, want %d", tc.path, rec.Code, tc.want)
			}
		})
	}
}

// TestCanvasShellEscapesTitle proves a hostile canvas title cannot break out of
// the three attribute/text contexts the shell puts it in. html/template's
// contextual escaper is what makes that true; this pins it, since canvas.Create
// accepts an arbitrary title string and a canvas is agent-authored.
func TestCanvasShellEscapesTitle(t *testing.T) {
	s, ts := newTestServer(t)
	const evil = `" onload="alert(1)`
	if _, err := canvas.Create(s.canvasesDir, s.metaDir, "evil", evil, "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	writeCanvas(t, s, "evil", "<html><body>x</body></html>")

	resp, err := http.Get(ts.URL + "/c/evil/")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body := readBody(t, resp)

	if strings.Contains(body, `onload="alert(1)`) {
		t.Errorf("a quote-bearing title escaped its attribute context:\n%s", body)
	}
	if !strings.Contains(body, "&#34; onload=&#34;alert(1)") {
		t.Errorf("the title is not rendered in its escaped form:\n%s", body)
	}
}

func TestShellLinkDoesNotReplaceIndependentRole(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "linked", "alice@example.com")
	if err := canvas.AddGrant(s.metaDir, "linked", canvas.Grant{Kind: canvas.GrantLink, LinkID: "l1", LinkSecretHash: canvas.HashLinkSecret("test")}); err != nil {
		t.Fatal(err)
	}
	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)
	check := func(cookie *http.Cookie, role string) {
		t.Helper()
		rec := getAs(t, s, "/c/linked/?k=test", cookie, "text/html")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `title="Your access">`+role+`<`) {
			t.Errorf("GET via link = %d, want 200 and %s badge", rec.Code, role)
		}
	}
	check(nil, "Viewer")
	check(bob, "Viewer")
	if err := canvas.AddGrant(s.metaDir, "linked", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com", Role: canvas.RoleCommenter}); err != nil {
		t.Fatal(err)
	}
	check(bob, "Commenter")
}

// TestCanvasShellForwardsLinkSecretToTheFrame proves a link-grant viewer's
// frame and live reload both resolve. The shell request authenticated with
// ?k=<secret>: the frame token carries that authority into the frame (so the
// secret itself stays out of the frame URL, where canvas script could read
// it), and the shell's EventSource URL carries the secret -- exactly once, not
// double-encoded -- since the SSE stream is gated per-canvas like the shell.
// Deleting the link grant cuts the open frame off on its next request.
func TestCanvasShellForwardsLinkSecretToTheFrame(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "linked", "alice@example.com")

	// A secret with characters that must be percent-encoded in a query string,
	// so a missing or doubled encoding both show up.
	const secret = "abc+def/ghi=" //nolint:gosec // a test fixture, not a credential
	if err := canvas.AddGrant(s.metaDir, "linked", canvas.Grant{
		Kind:           canvas.GrantLink,
		LinkID:         "l1",
		LinkSecretHash: canvas.HashLinkSecret(secret),
	}); err != nil {
		t.Fatal(err)
	}

	rec := getAs(t, s, "/c/linked/?k="+url.QueryEscape(secret), nil, "text/html")
	if rec.Code != http.StatusOK {
		t.Fatalf("link-grant GET /c/linked/ = %d, want 200", rec.Code)
	}
	body := rec.Body.String()

	src := iframeSrc(t, body)
	if strings.Contains(src, "k=") {
		t.Errorf("frame src %q carries the link secret; the frame token stands in for it", src)
	}
	if frameRec := getAs(t, s, src, nil, "text/html"); frameRec.Code != http.StatusOK {
		t.Fatalf("framed GET %s = %d, want 200 (the link grant must reach the frame)", src, frameRec.Code)
	}

	m := regexp.MustCompile(`data-events-url="([^"]*)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no events URL in the shell:\n%s", body)
	}
	eventsURL := html.UnescapeString(m[1])
	if want := "/c/linked/__events?k=" + url.QueryEscape(secret); eventsURL != want {
		t.Errorf("events URL = %q, want %q", eventsURL, want)
	}

	if _, err := canvas.RemoveGrant(s.metaDir, "linked", func(g canvas.Grant) bool { return g.LinkID == "l1" }); err != nil {
		t.Fatal(err)
	}
	if frameRec := getAs(t, s, src, nil, "text/html"); frameRec.Code != http.StatusNotFound {
		t.Errorf("framed GET after the link grant was deleted = %d, want 404", frameRec.Code)
	}
}

// TestCanvasRawServesNestedPaths pins the route-precedence claim: the framed
// __raw/{token}/ prefix beats the /c/{id}/{rest...} wildcard for nested paths
// too, and a traversal attempt out of it is still refused.
func TestCanvasRawServesNestedPaths(t *testing.T) {
	s, ts := newTestServer(t)
	writeCanvas(t, s, "nested", "<html><body>root</body></html>")
	if err := os.MkdirAll(filepath.Join(s.canvasesDir, "nested", "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.canvasesDir, "nested", "assets", "app.js"),
		[]byte("console.log('hi')"), 0o644); err != nil {
		t.Fatal(err)
	}

	frame := frameURL(t, s, "nested")
	resp, err := http.Get(ts.URL + frame + "assets/app.js")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body := readBody(t, resp); body != "console.log('hi')" {
		t.Errorf("nested __raw asset body = %q, want the file's content", body)
	}

	// Traversal out of the canvas root is refused on the __raw route exactly as
	// it is on the plain one (resolveServablePath is the same guard).
	esc, err := http.Get(ts.URL + frame + "..%2f..%2f..%2fetc%2fpasswd")
	if err != nil {
		t.Fatal(err)
	}
	_ = esc.Body.Close()
	if esc.StatusCode != http.StatusNotFound {
		t.Errorf("traversal through __raw status = %d, want 404", esc.StatusCode)
	}
}

// TestRelativeAge is a table check on the shell's coarse "updated" label.
func TestRelativeAge(t *testing.T) {
	tests := []struct {
		name string
		age  time.Duration
		want string
	}{
		{"future mtime clamps to zero", -5 * time.Hour, "just now"},
		{"seconds", 30 * time.Second, "just now"},
		{"minutes", 90 * time.Second, "1m ago"},
		{"hours", 3 * time.Hour, "3h ago"},
		{"days", 50 * time.Hour, "2d ago"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := relativeAge(tt.age); got != tt.want {
				t.Errorf("relativeAge(%v) = %q, want %q", tt.age, got, tt.want)
			}
		})
	}
}

// TestCanvasShellBarSplit pins the bar's division of labor: Share is promoted
// to its own named button in the right-hand action group, and the canvas's
// management verbs hang off the title menu at the left. The important half is
// that Share appears exactly ONCE -- promoting it while also leaving it in the
// menu would give one dialog two triggers, which is the drift this test
// exists to catch.
func TestCanvasShellBarSplit(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")

	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	body, code := shellGET(t, s, "alices", alice)
	if code != http.StatusOK {
		t.Fatalf("GET /c/alices/ (alice) = %d, want 200", code)
	}

	if !strings.Contains(body, `id="bar-share"`) {
		t.Error("the owner's bar is missing the dedicated Share button")
	}
	if n := strings.Count(body, `data-share="alices"`); n != 1 {
		t.Errorf("Share trigger count = %d, want exactly 1 (the bar button)", n)
	}

	// The menu runs from its own id to the start of the action group, so
	// anything share-shaped inside that span is a second trigger.
	menuStart := strings.Index(body, `id="canvas-menu"`)
	actions := strings.Index(body, `class="bar-actions"`)
	if menuStart < 0 || actions < menuStart {
		t.Fatal("could not locate the canvas menu and the action group in order")
	}
	if strings.Contains(body[menuStart:actions], "data-share") {
		t.Error("Share is still in the title menu; it belongs only in the bar")
	}

	// A rule separates the navigational item from the destructive one.
	// Matched with \\s* rather than the literal indentation: what matters is
	// that the rule is the last thing before Delete, not how the template
	// happens to be indented today.
	sepBeforeDelete := regexp.MustCompile(`<div class="menu-sep"></div>\s*<button id="menu-delete"`)
	if !sepBeforeDelete.MatchString(body) {
		t.Error("Delete is not separated from All artifacts by a rule")
	}
}
