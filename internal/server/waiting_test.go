package server

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

const (
	waitingHeading = "<h1>Waiting for your agent</h1>"
	noIndexHeading = "<h1>No index page</h1>"
)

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

// TestCanvasWithoutAnIndexListsItsFiles: several files and no index yet is what
// an agent that writes index.html last leaves behind for a while. The page has
// what it takes to be replaced by that index, and lists only what can be opened.
func TestCanvasWithoutAnIndexListsItsFiles(t *testing.T) {
	const odd = `a "b" <i>&#?%41.txt`
	for name, s := range waitingServers(t) {
		t.Run(name, func(t *testing.T) {
			for _, f := range []string{"style.css", "page.html", "sub/app.js", odd, ".env", ".git/config"} {
				writeCanvasFile(t, s, "several", f, "content of "+f)
			}
			dir := canvas.Dir(s.canvasesDir, "several")
			outside := filepath.Join(t.TempDir(), "outside.txt")
			if err := os.WriteFile(outside, []byte("top secret"), 0o600); err != nil {
				t.Fatal(err)
			}
			for link, target := range map[string]string{"escape.txt": outside, "dangling.txt": "gone", "dirlink": "sub"} {
				if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
					t.Fatal(err)
				}
			}

			shell := getWithHeaders(t, s, "/c/several/", nil, navigate)
			if shell.Code != http.StatusOK || !strings.Contains(shell.Body.String(), `data-events-url="/c/several/__events"`) {
				t.Fatalf("shell = %d, want 200 with a live-reload stream", shell.Code)
			}
			frame := iframeSrc(t, shell.Body.String())
			rec := getWithHeaders(t, s, frame, nil, nil)
			body := rec.Body.String()
			if rec.Code != http.StatusOK || !strings.Contains(body, noIndexHeading) || strings.Contains(body, waitingHeading) {
				t.Fatalf("frame = %d, want 200 and the list of files:\n%s", rec.Code, body)
			}
			if !strings.Contains(body, `d.scrim === "reload"`) {
				t.Error("the page has no reload listener, so an index would not replace it")
			}
			for h, want := range map[string]string{
				"Content-Type":            "text/html; charset=utf-8",
				"Cache-Control":           "no-store",
				"Content-Security-Policy": "sandbox " + frameSandboxPolicy,
			} {
				if got := rec.Header().Get(h); got != want {
					t.Errorf("%s = %q, want %q", h, got, want)
				}
			}
			if s.isHub() && rec.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Error("a hub's page is missing nosniff")
			}
			if strings.Contains(body, "<i>") {
				t.Error("a file name is not escaped")
			}

			// Exactly the files that can be opened, each by a link that opens it
			// from inside the frame.
			var got []string
			for _, m := range regexp.MustCompile(`<li><a href="([^"]*)">([^<]*)</a></li>`).FindAllStringSubmatch(body, -1) {
				href, file := html.UnescapeString(m[1]), html.UnescapeString(m[2])
				got = append(got, file)
				if view := strings.HasSuffix(href, "?view"); view == (file == "page.html") {
					t.Errorf("link to %s is %q; every file but HTML opens as a view", file, href)
				}
				base, err := url.Parse(frame)
				if err != nil {
					t.Fatal(err)
				}
				ref, err := url.Parse(href)
				if err != nil {
					t.Fatal(err)
				}
				rec := getWithHeaders(t, s, base.ResolveReference(ref).String(), nil, nil)
				if text := html.UnescapeString(rec.Body.String()); rec.Code != http.StatusOK || !strings.Contains(text, "content") {
					t.Errorf("following the link to %s (%s) = %d", file, href, rec.Code)
				}
			}
			if want := []string{odd, "page.html", "style.css", "sub/app.js"}; !slices.Equal(got, want) {
				t.Errorf("listed %q, want %q", got, want)
			}

			writeCanvasFile(t, s, "several", "index.md", "# Real content")
			rec = getWithHeaders(t, s, frame, nil, nil)
			if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, "Real content</h1>") {
				t.Errorf("same frame once there is an index = %d, want 200 and the content:\n%s", rec.Code, body)
			}
		})
	}
}

func TestListOfFilesIsBounded(t *testing.T) {
	s, _ := newTestServer(t)
	for i := range maxListedFiles {
		writeCanvasFile(t, s, "many", fmt.Sprintf("%04d.txt", i), "x")
	}
	page := func() string { return getWithHeaders(t, s, frameURL(t, s, "many"), nil, nil).Body.String() }
	if body := page(); strings.Count(body, "<li><a") != maxListedFiles || strings.Contains(body, "and more") {
		t.Errorf("listed %d of %d files, want all and no more", strings.Count(body, "<li><a"), maxListedFiles)
	}
	writeCanvasFile(t, s, "many", "zzz.txt", "x")
	if body := page(); strings.Count(body, "<li><a") != maxListedFiles || !strings.Contains(body, "and more") {
		t.Errorf("listed %d files, want %d and a note that there are more", strings.Count(body, "<li><a"), maxListedFiles)
	}
}

// TestOnlyACanvasRootWaits pins what stays a 404.
func TestOnlyACanvasRootWaits(t *testing.T) {
	for name, s := range waitingServers(t) {
		t.Run(name, func(t *testing.T) {
			createEmpty(t, s, "new", canvas.Ref{})
			if err := os.Mkdir(filepath.Join(canvas.Dir(s.canvasesDir, "new"), "assets"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeCanvasFile(t, s, "several", "sub/a.txt", "a")
			writeCanvasFile(t, s, "several", "sub/b.txt", "b")

			paths := []string{
				"/c/unknown/", frameURL(t, s, "unknown"),
				"/c/several/sub/", frameURL(t, s, "several") + "sub/",
				"/c/several/index.html", frameURL(t, s, "several") + "index.html",
				"/c/new/index.html", "/c/new/assets/", "/c/new/.hidden",
				frameURL(t, s, "new") + "index.html", frameURL(t, s, "new") + "assets/",
			}
			if s.isHub() {
				paths = append(paths, "/c/new/?page=index.html", "/c/several/?page=sub/")
			}
			for _, p := range paths {
				if rec := getWithHeaders(t, s, p, nil, nil); rec.Code != http.StatusNotFound {
					t.Errorf("GET %s = %d, want 404", p, rec.Code)
				}
			}
		})
	}
}

// TestCanvasWithoutAPageIsExistenceBlind: on a hub with sign-in, only someone
// who may see a canvas learns that it is there, empty or without an index.
// Anyone else gets exactly what an id that names nothing gets.
func TestCanvasWithoutAPageIsExistenceBlind(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	createEmpty(t, s, "new", canvas.Ref{Address: "alice@example.com"})
	createEmpty(t, s, "several", canvas.Ref{Address: "alice@example.com"})
	writeCanvasFile(t, s, "several", "a.txt", "a")
	writeCanvasFile(t, s, "several", "b.txt", "b")
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)
	const browser = "text/html,application/xhtml+xml"

	for _, id := range []string{"new", "several"} {
		if rec := getAs(t, s, "/c/"+id+"/", alice, browser); rec.Code != http.StatusOK {
			t.Errorf("owner's GET of %s = %d, want 200", id, rec.Code)
		}

		for _, accept := range []string{browser, ""} {
			for _, path := range []string{"/", "/__raw/", "/__raw/AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA/", "/index.html"} {
				got, want := getAs(t, s, "/c/"+id+path, bob, accept), getAs(t, s, "/c/unknown"+path, bob, accept)
				if got.Code != http.StatusNotFound || got.Code != want.Code || got.Body.String() != want.Body.String() {
					t.Errorf("GET %s%s (Accept %q) without access = %d, for an unknown canvas %d; want the same 404", id, path, accept, got.Code, want.Code)
				}
			}
		}

		// Signed out, both go to the login page (or a 401 outside a browser).
		for _, accept := range []string{browser, ""} {
			got, want := getAs(t, s, "/c/"+id+"/", nil, accept), getAs(t, s, "/c/unknown/", nil, accept)
			if got.Code != want.Code || got.Code == http.StatusOK || strings.Contains(got.Body.String(), "<h1>") {
				t.Errorf("%s signed out (Accept %q) = %d, for an unknown canvas %d; want the same refusal", id, accept, got.Code, want.Code)
			}
		}
	}
}
