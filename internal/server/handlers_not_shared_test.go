package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/oidc"
)

// getAs performs a GET through the full hub handler with the given cookie and
// Accept header, returning the recorder.
func getAs(t *testing.T, s *Server, path string, cookie *http.Cookie, accept string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

// TestDenyReadNotSharedPageIsExistenceBlind pins the load-bearing property of
// the signed-in 404 page: it must not reveal whether a canvas exists. A canvas
// owned by someone else, an admin-owned canvas (the admin-token push that
// motivated the page), and an id that names nothing at all must all produce
// the SAME status, headers, and body bytes for the same viewer -- at the canvas
// root and at a deeper path alike.
func TestDenyReadNotSharedPageIsExistenceBlind(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")
	ownedCanvas(t, s, "agents", "admin")
	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)

	const browser = "text/html,application/xhtml+xml"
	cases := []struct {
		name  string
		paths []string
	}{
		{name: "canvas root", paths: []string{"/c/alices/", "/c/agents/", "/c/no-such-canvas/"}},
		{name: "raw content", paths: []string{"/c/alices/__raw/", "/c/agents/__raw/", "/c/no-such-canvas/__raw/"}},
		{name: "deep file", paths: []string{"/c/alices/__raw/index.html", "/c/agents/__raw/index.html", "/c/no-such-canvas/__raw/index.html"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var first *httptest.ResponseRecorder
			for _, p := range tc.paths {
				rec := getAs(t, s, p, bob, browser)
				if rec.Code != http.StatusNotFound {
					t.Fatalf("GET %s status = %d, want 404", p, rec.Code)
				}
				if first == nil {
					first = rec
					continue
				}
				if !bytes.Equal(rec.Body.Bytes(), first.Body.Bytes()) {
					t.Errorf("GET %s body differs from GET %s: the page reveals whether a canvas exists", p, tc.paths[0])
				}
				for _, h := range []string{"Content-Type", "Cache-Control", "Content-Length"} {
					if got, want := rec.Header().Get(h), first.Header().Get(h); got != want {
						t.Errorf("GET %s header %s = %q, want %q (as for %s)", p, h, got, want, tc.paths[0])
					}
				}
			}
		})
	}
}

// TestDenyReadNotSharedPageContent checks what a signed-in browser viewer is
// told, and that every non-browser caller keeps the bare text 404.
func TestDenyReadNotSharedPageContent(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")
	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)

	tests := []struct {
		name       string
		path       string
		accept     string
		wantHTML   bool
		wantInBody []string
	}{
		{
			name:     "browser navigation gets the page",
			path:     "/c/alices/",
			accept:   "text/html,application/xhtml+xml",
			wantHTML: true,
			wantInBody: []string{
				"signed in as <strong>bob@example.com</strong>",
				"doesn&rsquo;t exist, or it hasn&rsquo;t been shared",
				`action="` + oidc.LogoutPath + `"`,
				"Switch account",
				`href="/"`,
				`id="account-btn"`,
			},
		},
		{name: "no Accept header keeps the text 404", path: "/c/alices/", accept: "", wantInBody: []string{"404 page not found"}},
		{name: "JSON client keeps the text 404", path: "/api/canvases/alices/files", accept: "application/json", wantInBody: []string{"404 page not found"}},
		{name: "SSE keeps the text 404", path: "/c/alices/__events", accept: "text/event-stream", wantInBody: []string{"404 page not found"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := getAs(t, s, tt.path, bob, tt.accept)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", rec.Code)
			}
			ct := rec.Header().Get("Content-Type")
			if isHTML := strings.HasPrefix(ct, "text/html"); isHTML != tt.wantHTML {
				t.Errorf("Content-Type = %q, wantHTML %v", ct, tt.wantHTML)
			}
			body := rec.Body.String()
			for _, want := range tt.wantInBody {
				if !strings.Contains(body, want) {
					t.Errorf("body missing %q:\n%s", want, body)
				}
			}
			if tt.wantHTML {
				if got := rec.Header().Get("Cache-Control"); got != "no-store" {
					t.Errorf("Cache-Control = %q, want no-store (the page names the viewer)", got)
				}
				// The page must never name the canvas it was asked about.
				if strings.Contains(body, "alices") || strings.Contains(body, "alice@example.com") {
					t.Errorf("page leaks the requested canvas or its owner:\n%s", body)
				}
			}
		})
	}
}

// TestDenyReadNotSharedPageEscapesIdentity proves the viewer's identity is
// HTML-escaped: it comes from the IdP, and html/template must not let a hostile
// claim inject markup.
func TestDenyReadNotSharedPageEscapesIdentity(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	mallory := sessionFor(t, auth, idp, "sub-m", `<script>alert(1)</script>@example.com`, nil)

	rec := getAs(t, s, "/c/anything/", mallory, "text/html")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Errorf("identity rendered unescaped:\n%s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;@example.com") {
		t.Errorf("escaped identity missing from page:\n%s", body)
	}
}

// TestDenyReadPermittedViewerUnaffected guards against the page swallowing a
// read the viewer IS allowed: the owner still gets the canvas.
func TestDenyReadPermittedViewerUnaffected(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)

	rec := getAs(t, s, "/c/alices/index.html", alice, "text/html")
	if rec.Code != http.StatusOK {
		t.Fatalf("owner GET status = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "isn&rsquo;t available to you") {
		t.Error("owner was served the not-shared page")
	}
}

// TestNotSharedPageWho pins which identity the page names: the email, else the
// display name, else the IdP subject -- never an empty "signed in as".
func TestNotSharedPageWho(t *testing.T) {
	tests := []struct {
		name string
		c    identity.Claims
		want string
	}{
		{name: "email wins", c: identity.Claims{Subject: "s1", Email: "a@example.com", Name: "Alice"}, want: "a@example.com"},
		{name: "name when no email", c: identity.Claims{Subject: "s1", Name: "Alice"}, want: "Alice"},
		{name: "subject when neither", c: identity.Claims{Subject: "sub-123"}, want: "sub-123"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeNotSharedPage(rec, tt.c)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", rec.Code)
			}
			if want := "signed in as <strong>" + tt.want + "</strong>"; !strings.Contains(rec.Body.String(), want) {
				t.Errorf("page does not contain %q", want)
			}
		})
	}
}
