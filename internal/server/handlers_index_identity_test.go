package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// getIndexHTML fetches the gallery at "/" as a browser would (Accept: text/html),
// optionally carrying a session cookie, and returns the body + status.
func getIndexHTML(t *testing.T, s *Server, cookie *http.Cookie) (string, int) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept", "text/html")
	// Loopback RemoteAddr so a non-OIDC hub's CIDR gate (127.0.0.0/8) admits the
	// read; an OIDC hub ignores it and gates on the cookie instead.
	req.RemoteAddr = "127.0.0.1:12345"
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec.Body.String(), rec.Code
}

// TestIndexIdentityChromeUnderOIDC proves the gallery gains the identity chip,
// logout form, tokens link, per-card badges, and a Share control for the
// owner -- all rendered server-side from the session's claims.
func TestIndexIdentityChromeUnderOIDC(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")

	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", []string{"eng"})
	body, code := getIndexHTML(t, s, alice)
	if code != http.StatusOK {
		t.Fatalf("GET / (alice) = %d, want 200", code)
	}

	wants := []string{
		`class="chip"`,          // identity chip present
		`action="/auth/logout"`, // POST logout form
		`href="/tokens"`,        // link to the my-tokens page
		`data-share="alices"`,   // Share and Delete on her own canvas
		`data-delete="alices"`,
		`title="Your access">Owner<`,
		`data-shared="alices" hidden>`, // no grants yet
	}
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Errorf("OIDC index missing %q", w)
		}
	}
	if n := strings.Count(body, `class="pill"`); n != 1 {
		t.Errorf("the card shows %d labels, want only the viewer's role", n)
	}
}

// TestIndexSharedBadgeAndNoClaim proves a non-owner viewer sees their role and
// the owner (never the ACL), and that a legacy admin-owned canvas offers no
// way to take it: Claim is gone (#192), and only the admin moves ownership.
func TestIndexSharedBadgeAndNoClaim(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")
	if err := canvas.AddGrant(s.metaDir, "alices", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	// A legacy admin-owned canvas, shared to everyone so bob can see it (private
	// by default it would be invisible). It used to offer bob a Claim.
	ownedCanvas(t, s, "legacy", "admin")
	if err := canvas.AddGrant(s.metaDir, "legacy", canvas.Grant{Kind: canvas.GrantEveryone}); err != nil {
		t.Fatal(err)
	}

	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)
	body, code := getIndexHTML(t, s, bob)
	if code != http.StatusOK {
		t.Fatalf("GET / (bob) = %d, want 200", code)
	}
	for _, want := range []string{`title="Your access">Viewer<`, `title="owner">alice@example.com<`} {
		if !strings.Contains(body, want) {
			t.Errorf("shared-with recipient's gallery missing %q", want)
		}
	}
	// Bob is not the owner: no menu, and not told whether others have access.
	for _, unwanted := range []string{`data-share="alices"`, `data-delete="alices"`, `data-shared=`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("non-owner must not get %q", unwanted)
		}
	}
	if !strings.Contains(body, `data-id="legacy"`) {
		t.Fatal("bob should see the everyone-shared legacy canvas")
	}
	for _, unwanted := range []string{`data-claim`, `/claim`, `>Claim<`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("the gallery still carries %q; Claim was removed", unwanted)
		}
	}
}

// TestIndexSharedNoteCountsEveryGrantKind pins the owner's note to the
// share dialog's answer: any grant at all makes a canvas Shared (#251).
func TestIndexSharedNoteCountsEveryGrantKind(t *testing.T) {
	for _, g := range []canvas.Grant{
		{Kind: canvas.GrantUser, Target: "bob@example.com"},
		{Kind: canvas.GrantGroup, Target: "eng"},
		{Kind: canvas.GrantEveryone},
		{Kind: canvas.GrantLink, LinkID: "l1", LinkSecretHash: "h1"},
	} {
		t.Run(string(g.Kind), func(t *testing.T) {
			s, auth, idp := newOIDCHub(t)
			ownedCanvas(t, s, "notes", "alice@example.com")
			if err := canvas.AddGrant(s.metaDir, "notes", g); err != nil {
				t.Fatal(err)
			}
			body, _ := getIndexHTML(t, s, sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil))
			if !strings.Contains(body, `data-shared="notes">Shared<`) {
				t.Error("the owner's card does not say Shared")
			}
		})
	}
}

// The same session moves down the role ladder as the owner removes each
// overlapping grant. A content editor never sees the owner's controls.
func TestGalleryAndShellFollowGrantRevocation(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "notes", "alice@example.com")
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", []string{"eng"})
	const path = "/api/canvases/notes/grants"
	for _, body := range []string{
		`{"kind":"everyone"}`,
		`{"kind":"group","target":"eng","role":"commenter"}`,
		`{"kind":"user","target":"bob@example.com","role":"editor"}`,
	} {
		if rec := do(t, s, sessionReq(http.MethodPost, path, alice, []byte(body))); rec.Code != http.StatusCreated {
			t.Fatalf("grant %s = %d (%s)", body, rec.Code, rec.Body)
		}
	}
	for _, tc := range []struct{ role, revoke string }{
		{"Editor", "bob@example.com?kind=user"},
		{"Commenter", "eng?kind=group"},
		{"Viewer", "everyone?kind=everyone"},
	} {
		gallery, _ := getIndexHTML(t, s, bob)
		shell, _ := shellGET(t, s, "notes", bob)
		if !strings.Contains(shell, `id="comments-toggle"`) {
			t.Errorf("shell hides comments from %s", tc.role)
		}
		for name, page := range map[string]string{"gallery": gallery, "shell": shell} {
			if !strings.Contains(page, `title="Your access">`+tc.role+`<`) {
				t.Errorf("%s missing %s badge", name, tc.role)
			}
			for _, unwanted := range []string{`data-share=`, `id="share-dialog"`, `data-duplicate=`, `data-delete=`} {
				if strings.Contains(page, unwanted) {
					t.Errorf("%s shows %s to %s", name, unwanted, tc.role)
				}
			}
		}
		if rec := do(t, s, sessionReq(http.MethodDelete, path+"/"+tc.revoke, alice, nil)); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke %s = %d (%s)", tc.revoke, rec.Code, rec.Body)
		}
	}
	if gallery, _ := getIndexHTML(t, s, bob); strings.Contains(gallery, `data-id="notes"`) {
		t.Error("last grant revoked but canvas still listed")
	}
	if _, code := shellGET(t, s, "notes", bob); code != http.StatusNotFound {
		t.Errorf("shell after last revocation = %d, want 404", code)
	}
}

// TestIndexNoIdentityChromeWithoutOIDC proves a non-OIDC hub renders no new
// identity chrome -- no chip, no logout, no tokens link, no share control -- while keeping the theme toggle it always had.
func TestIndexNoIdentityChromeWithoutOIDC(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	if _, err := canvas.Create(s.canvasesDir, s.metaDir, "c1", "", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}

	body, code := getIndexHTML(t, s, nil)
	if code != http.StatusOK {
		t.Fatalf("GET / (non-OIDC hub) = %d, want 200", code)
	}
	if !strings.Contains(body, `id="theme-toggle"`) {
		t.Error("theme toggle must remain on a non-OIDC hub")
	}
	for _, unwanted := range []string{`class="chip"`, `action="/auth/logout"`, `href="/tokens"`, `data-share=`, `data-claim=`, `id="share-dialog"`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("non-OIDC index unexpectedly contains %q", unwanted)
		}
	}
}

// TestTokensPageHubOnlyAndRendered proves GET /tokens is hub-only and renders
// the management page for a session.
func TestTokensPageHubOnlyAndRendered(t *testing.T) {
	// Default daemon: no such route.
	def, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/tokens", nil)
	rec := httptest.NewRecorder()
	def.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /tokens on default daemon = %d, want 404 (hub-only)", rec.Code)
	}

	// OIDC hub with a session: the page renders.
	s, auth, idp := newOIDCHub(t)
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	pReq := httptest.NewRequest(http.MethodGet, "/tokens", nil)
	pReq.Header.Set("Accept", "text/html")
	pReq.AddCookie(alice)
	pRec := httptest.NewRecorder()
	s.routes().ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusOK {
		t.Fatalf("GET /tokens (alice) = %d, want 200", pRec.Code)
	}
	body := pRec.Body.String()
	for _, w := range []string{"<h1>Devices &amp; access</h1>", `id="mint-form"`, `id="token-list"`} {
		if !strings.Contains(body, w) {
			t.Errorf("tokens page missing %q", w)
		}
	}
}
