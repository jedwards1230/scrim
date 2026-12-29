package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// TestFrameTokensEndWhenAWriterLosesTheCanvas: a canvas's script can send its
// viewers' frame tokens to whoever wrote it, so none may outlive that person's
// right to write the canvas, or carry over to another canvas under the id.
func TestFrameTokensEndWhenAWriterLosesTheCanvas(t *testing.T) {
	admin := func(t *testing.T, s *Server, method, path, body string) {
		t.Helper()
		if rec := apiRequest(t, s, method, path, adminCreds, body); rec.Code >= 300 {
			t.Fatalf("%s %s = %d (%s)", method, path, rec.Code, rec.Body)
		}
	}
	for _, tc := range []struct {
		name string
		ends bool
		do   func(t *testing.T, s *Server)
	}{
		{"editor removed", true, func(t *testing.T, s *Server) {
			admin(t, s, http.MethodDelete, "/api/canvases/c/grants/bob@example.com", "")
		}},
		{"editor lowered to viewer", true, func(t *testing.T, s *Server) {
			admin(t, s, http.MethodPost, "/api/canvases/c/grants", `{"kind":"user","target":"bob@example.com","role":"viewer"}`)
		}},
		{"editor's account disabled", true, func(t *testing.T, s *Server) {
			admin(t, s, http.MethodPatch, "/api/accounts/sub-bob", `{"disabled":true}`)
		}},
		{"account disabled where a group edits", true, func(t *testing.T, s *Server) {
			// The groups on record may be older than the ones eve edited with.
			if err := canvas.AddGrant(s.metaDir, "c", canvas.Grant{Kind: canvas.GrantGroup, Target: "/design", Role: canvas.RoleEditor}); err != nil {
				t.Fatal(err)
			}
			admin(t, s, http.MethodPatch, "/api/accounts/sub-eve", `{"disabled":true}`)
		}},
		{"transferred", true, func(t *testing.T, s *Server) {
			admin(t, s, http.MethodPost, "/api/canvases/c/transfer", `{"to":"dave@example.com"}`)
		}},
		{"deleted and created again", true, func(t *testing.T, s *Server) {
			admin(t, s, http.MethodDelete, "/api/canvases/c", "")
			ownedCanvas(t, s, "c", "carol@example.com")
		}},
		{"viewer removed", false, func(t *testing.T, s *Server) {
			admin(t, s, http.MethodDelete, "/api/canvases/c/grants/eve@example.com", "")
		}},
		{"editor kept as editor", false, func(t *testing.T, s *Server) {
			admin(t, s, http.MethodPost, "/api/canvases/c/grants", `{"kind":"user","target":"bob@example.com","role":"editor"}`)
		}},
		{"viewer's account disabled", false, func(t *testing.T, s *Server) {
			admin(t, s, http.MethodPatch, "/api/accounts/sub-eve", `{"disabled":true}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, auth, idp := newOIDCHub(t)
			ownedCanvas(t, s, "c", "alice@example.com")
			ownedCanvas(t, s, "other", "alice@example.com")
			for sub, email := range map[string]string{"sub-alice": "alice@example.com", "sub-bob": "bob@example.com", "sub-dave": "dave@example.com", "sub-eve": "eve@example.com"} {
				bindAccount(t, s, sub, email, true)
			}
			for _, g := range []canvas.Grant{
				{Kind: canvas.GrantUser, Target: "bob@example.com", Role: canvas.RoleEditor},
				{Kind: canvas.GrantUser, Target: "carol@example.com"},
				{Kind: canvas.GrantUser, Target: "eve@example.com"},
			} {
				if err := canvas.AddGrant(s.metaDir, "c", g); err != nil {
					t.Fatal(err)
				}
			}
			carol := sessionFor(t, auth, idp, "sub-carol", "carol@example.com", nil)
			src := iframeSrc(t, getAs(t, s, "/c/c/", carol, "text/html").Body.String())
			otherSrc := iframeSrc(t, getAs(t, s, "/c/other/", sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil), "text/html").Body.String())
			if rec := getAs(t, s, src, nil, ""); rec.Code != http.StatusOK {
				t.Fatalf("frame before = %d, want 200", rec.Code)
			}
			state := s.hub.state("c")
			tc.do(t, s)

			want := http.StatusOK
			if tc.ends {
				want = http.StatusNotFound
			}
			if rec := getAs(t, s, src, nil, ""); rec.Code != want {
				t.Errorf("frame after = %d, want %d", rec.Code, want)
			}
			if told := s.hub.state("c") != state; told != tc.ends {
				t.Errorf("open shells told to reload = %v, want %v", told, tc.ends)
			}
			if rec := getAs(t, s, otherSrc, nil, ""); rec.Code != http.StatusOK {
				t.Errorf("another canvas's frame = %d, want 200", rec.Code)
			}
		})
	}
}

// TestHubPagesRefuseFraming: the hub's own pages act with the viewer's session,
// so none may be framed; canvas content, which is made to be, still can.
func TestHubPagesRefuseFraming(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "c", "alice@example.com")
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	src := iframeSrc(t, getAs(t, s, "/c/c/", alice, "text/html").Body.String())
	page, err := editor()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/", "/c/c/", "/tokens", loggedOutPath, "/c/not-there/"} {
		h := getAs(t, s, path, alice, "text/html").Header()
		if h.Get("X-Frame-Options") != "DENY" || !strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Errorf("%s can be framed: %q, %q", path, h.Get("X-Frame-Options"), h.Get("Content-Security-Policy"))
		}
	}
	if got := getAs(t, s, "/tokens", alice, "text/html").Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("/tokens Cache-Control = %q, want no-store", got)
	}
	// A response with no policy of its own gets the default.
	if got := getAs(t, s, "/api/canvases", alice, "").Header().Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("/api/canvases X-Frame-Options = %q, want DENY", got)
	}
	for _, path := range []string{src, "/c/c/?" + previewQuery, src + "?" + previewQuery, "/c/c/index.html", page.path} {
		h := getAs(t, s, path, alice, "").Header()
		if h.Get("X-Frame-Options") != "" || strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Errorf("%s can't be framed: %q, %q", path, h.Get("X-Frame-Options"), h.Get("Content-Security-Policy"))
		}
	}
}

// TestScriptInjectionSurvivesAnyBytes: lowercasing a page can change its length
// (invalid UTF-8, some letters), which once put the injected scripts at the
// wrong offset, or past the end.
func TestScriptInjectionSurvivesAnyBytes(t *testing.T) {
	snippet := []byte("<script>x</script>")
	for name, odd := range map[string]string{
		"invalid UTF-8":      strings.Repeat("\xe9", 40),
		"grows lowercased":   strings.Repeat("Ⱥ", 40),
		"shrinks lowercased": "İ",
	} {
		t.Run(name, func(t *testing.T) {
			html := []byte("<!DOCTYPE html><!--" + odd + "--><HTML><HEAD><title>t</title></HEAD><BODY>" + odd + "</BODY></HTML>")
			want := strings.Replace(string(html), "</BODY>", string(snippet)+"</BODY>", 1)
			if got := injectBeforeBodyEnd(html, snippet); string(got) != want {
				t.Errorf("before </body>: got %q", got)
			}
			want = strings.Replace(string(html), "<HEAD>", "<HEAD>"+string(snippet), 1)
			if got := injectAtHeadStart(html, snippet); string(got) != want {
				t.Errorf("after <head>: got %q", got)
			}
			if !bytes.Contains(html, []byte("<HEAD>")) {
				t.Error("the page itself was changed")
			}

			s := newDeepHub(t)
			writeCanvasFile(t, s, "deep", "index.html", string(html))
			rec := httptest.NewRecorder()
			s.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, frameURL(t, s, "deep"), nil))
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<HEAD><script>") {
				t.Errorf("framed page = %d, scripts not at the start of <head>", rec.Code)
			}
		})
	}
}
