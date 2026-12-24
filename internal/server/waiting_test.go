package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

const waitingHeading = "<h1>Waiting for your agent</h1>"

// waitingServers returns the local daemon and a hub.
func waitingServers(t *testing.T) map[string]*Server {
	t.Helper()
	daemon, _ := newTestServer(t)
	hub, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "") // httptest's client address
	return map[string]*Server{"daemon": daemon, "hub": hub}
}

func createEmpty(t *testing.T, s *Server, id string, owner canvas.Ref) {
	t.Helper()
	if _, err := canvas.Create(s.canvasesDir, s.metaDir, id, "", "", "", owner); err != nil {
		t.Fatal(err)
	}
}

// TestEmptyCanvasWaitsForItsFirstFile follows a new canvas from the link `scrim
// add` prints to its first file: the shell frames the waiting page, which has
// the listener the shell's reload message needs, and the same frame URL then
// serves the content.
func TestEmptyCanvasWaitsForItsFirstFile(t *testing.T) {
	for name, s := range waitingServers(t) {
		t.Run(name, func(t *testing.T) {
			createEmpty(t, s, "new", canvas.Ref{})
			// Neither is a file a viewer could be shown.
			dir := canvas.Dir(s.canvasesDir, "new")
			if err := os.Mkdir(filepath.Join(dir, "assets"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeCanvasFile(t, s, "new", ".hidden", "x")

			shell := getWithHeaders(t, s, "/c/new/", nil, nil)
			if shell.Code != http.StatusOK {
				t.Fatalf("shell of an empty canvas = %d, want 200", shell.Code)
			}
			if !strings.Contains(shell.Body.String(), `data-events-url="/c/new/__events"`) {
				t.Error("the shell has no live-reload stream, so nothing would replace the waiting page")
			}
			frame := iframeSrc(t, shell.Body.String())

			rec := getWithHeaders(t, s, frame, nil, nil)
			body := rec.Body.String()
			if rec.Code != http.StatusOK || !strings.Contains(body, waitingHeading) {
				t.Fatalf("frame of an empty canvas = %d, want 200 and the waiting page:\n%s", rec.Code, body)
			}
			if !strings.Contains(body, `d.scrim === "reload"`) {
				t.Error("the waiting page has no reload listener")
			}
			if strings.Contains(body, "new EventSource") {
				t.Error("the waiting page opens a live-reload stream of its own; the shell holds the one")
			}
			for h, want := range map[string]string{
				"Content-Type":            "text/html; charset=utf-8",
				"Cache-Control":           "no-store",
				"Content-Security-Policy": "sandbox " + frameSandboxPolicy,
			} {
				if got := rec.Header().Get(h); got != want {
					t.Errorf("waiting page %s = %q, want %q", h, got, want)
				}
			}
			if s.isHub() && rec.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Error("a hub's waiting page is missing nosniff")
			}

			writeCanvasFile(t, s, "new", "index.html", "<html><body>real content</body></html>")
			rec = getWithHeaders(t, s, frame, nil, nil)
			if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, "real content") || strings.Contains(body, waitingHeading) {
				t.Errorf("frame after the first file = %d, want 200 and the content:\n%s", rec.Code, body)
			}
		})
	}
}

// TestOnlyAnEmptyCanvasRootWaits pins what stays a 404.
func TestOnlyAnEmptyCanvasRootWaits(t *testing.T) {
	for name, s := range waitingServers(t) {
		t.Run(name, func(t *testing.T) {
			createEmpty(t, s, "new", canvas.Ref{})
			if err := os.Mkdir(filepath.Join(canvas.Dir(s.canvasesDir, "new"), "assets"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeCanvasFile(t, s, "several", "a.txt", "a")
			writeCanvasFile(t, s, "several", "b.txt", "b")

			paths := []string{
				"/c/unknown/", frameURL(t, s, "unknown"),
				"/c/several/", frameURL(t, s, "several"),
				"/c/new/index.html", "/c/new/assets/", "/c/new/.hidden",
				frameURL(t, s, "new") + "index.html", frameURL(t, s, "new") + "assets/",
			}
			if s.isHub() {
				paths = append(paths, "/c/new/?page=index.html")
			}
			for _, p := range paths {
				if rec := getWithHeaders(t, s, p, nil, nil); rec.Code != http.StatusNotFound {
					t.Errorf("GET %s = %d, want 404", p, rec.Code)
				}
			}
		})
	}
}

// TestEmptyCanvasIsExistenceBlind: on a hub with sign-in, only someone who may
// see an empty canvas learns that it is there. Anyone else gets exactly what an
// id that names nothing gets.
func TestEmptyCanvasIsExistenceBlind(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	createEmpty(t, s, "new", canvas.Ref{Address: "alice@example.com"})
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)
	const browser = "text/html,application/xhtml+xml"

	if rec := getAs(t, s, "/c/new/", alice, browser); rec.Code != http.StatusOK {
		t.Errorf("owner's GET of an empty canvas = %d, want 200", rec.Code)
	}

	for _, accept := range []string{browser, ""} {
		for _, path := range []string{"/", "/__raw/", "/__raw/AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA/", "/index.html"} {
			got, want := getAs(t, s, "/c/new"+path, bob, accept), getAs(t, s, "/c/unknown"+path, bob, accept)
			if got.Code != http.StatusNotFound || got.Code != want.Code || got.Body.String() != want.Body.String() {
				t.Errorf("GET %s (Accept %q) without access = %d, for an unknown canvas %d; want the same 404", path, accept, got.Code, want.Code)
			}
		}
	}

	// Signed out, both go to the login page (or a 401 outside a browser).
	for _, accept := range []string{browser, ""} {
		got, want := getAs(t, s, "/c/new/", nil, accept), getAs(t, s, "/c/unknown/", nil, accept)
		if got.Code != want.Code || got.Code == http.StatusOK || strings.Contains(got.Body.String(), waitingHeading) {
			t.Errorf("signed out (Accept %q) = %d, for an unknown canvas %d; want the same refusal", accept, got.Code, want.Code)
		}
	}
}
