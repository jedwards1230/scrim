package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/snapshot"
)

var historyFrameRE = regexp.MustCompile(`<iframe[^>]* src="([^"]+)"[^>]* sandbox="([^"]*)"`)

// openHistory loads a saved version's page and returns it with its frame URL.
func openHistory(t *testing.T, s *Server, c storageCaller, id, name string) (page, frame string) {
	t.Helper()
	rec := c.do(t, s, "GET", "/c/"+id+"/__history/"+name, "")
	mustStatus(t, "history page as "+c.name, rec, 200)
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("history page CSP = %q", csp)
	}
	m := historyFrameRE.FindStringSubmatch(rec.Body.String())
	if m == nil || m[2] != "allow-scripts" {
		t.Fatalf("history frame = %q", m)
	}
	return rec.Body.String(), m[1]
}

// site is a push body holding files, given as name, content pairs.
func site(t *testing.T, files ...string) string {
	t.Helper()
	var entries []tarEntry
	for i := 0; i < len(files); i += 2 {
		entries = append(entries, regFile(files[i], files[i+1]))
	}
	return string(buildTar(t, entries))
}

// TestSoloPushIsUndoable is the whole feature on a canvas nobody else edits:
// an ordinary push keeps what it replaces, and its owner opens and restores it
// from the browser.
func TestSoloPushIsUndoable(t *testing.T) {
	f := newStorageFixture(t)
	s := f.s
	push := func(files ...string) {
		t.Helper()
		mustStatus(t, "push", f.ownerToken.do(t, s, "POST", "/api/push/site", site(t, files...)), 200)
	}
	history := func(want int) []snapshotResponse {
		t.Helper()
		h := revisionHistory(t, s, f.owner, "site")
		if len(h) != want {
			t.Fatalf("history has %d entries, want %d: %+v", len(h), want, h)
		}
		return h
	}
	push("index.html", "<h1>A</h1><script src=app.js></script>", "app.js", "A()", "notes.md", "# A notes")
	history(0)
	push("index.html", "<h1>A</h1><script src=app.js></script>", "app.js", "A()", "notes.md", "# A notes")
	history(0) // nothing was lost
	push("index.html", "<h1>B</h1>")
	saved := history(1)[0]
	if saved.Revision == nil || saved.Revision.Operation != "push" || saved.Revision.Actor.Author != "alice@example.com" {
		t.Fatalf("undo point = %+v", saved)
	}

	page, frame := openHistory(t, s, f.owner, "site", saved.Name)
	if !strings.Contains(page, "Version 1 — Before a push") || !strings.Contains(page, "alice@example.com") {
		t.Errorf("history page does not say what it shows:\n%s", page)
	}
	// The frame's requests carry no cookie: its token is all it has.
	get := func(path string, status int) string {
		t.Helper()
		rec := f.anon.do(t, s, "GET", path, "")
		mustStatus(t, path, rec, status)
		return rec.Body.String()
	}
	old := get(frame, 200)
	if !strings.Contains(old, "<h1>A</h1>") || get(frame+"app.js", 200) != "A()" || !strings.Contains(get(frame+"notes.md?view", 200), "A notes") {
		t.Error("the frame did not serve the saved version and its assets")
	}
	for _, live := range []string{"scrim-storage", "postMessage", "EventSource"} {
		if strings.Contains(old, live) {
			t.Errorf("a saved version was given %s", live)
		}
	}
	// The gallery's preview of the live canvas is not reachable with the token.
	if got := get(frame+"?"+previewQuery, 200); !strings.Contains(got, "<h1>A</h1>") {
		t.Errorf("preview query on a history token = %s", got)
	}
	mustStatus(t, "write through the frame", f.anon.do(t, s, "PUT", frame+"app.js", "x"), 405)
	if live := readIndex(t, s, "site"); live != "<h1>B</h1>" {
		t.Errorf("viewing a version changed the canvas to %q", live)
	}
	get("/c/site/__raw/"+strings.Repeat("A", frameTokenLen)+"/", 404)

	// Restore, then undo the restore. Each names the live version the page was
	// rendered against, so a push in between is not thrown away.
	restore := func(e snapshotResponse, tag string, status int) {
		t.Helper()
		c := f.owner
		c.headers = map[string]string{"If-Match": tag}
		mustStatus(t, "restore", c.do(t, s, "POST", "/api/canvases/site/snapshots/"+e.Name+"/revert", ""), status)
	}
	tag := func() string {
		return contentETag(t, f.owner.do(t, s, "GET", "/api/canvases/site/files", ""))
	}
	if !strings.Contains(page, strings.Trim(tag(), `"`)) {
		t.Error("the page does not carry the live version for its restore")
	}
	stale := tag()
	push("index.html", "<h1>C</h1>")
	restore(saved, stale, 409)
	if readIndex(t, s, "site") != "<h1>C</h1>" {
		t.Fatal("a stale restore changed the canvas")
	}
	history(2)
	restore(saved, tag(), 200)
	if got := readIndex(t, s, "site"); !strings.Contains(got, "<h1>A</h1>") {
		t.Fatalf("restored %q", got)
	}
	undo := history(3)[0]
	restore(undo, tag(), 200)
	if got := readIndex(t, s, "site"); got != "<h1>C</h1>" {
		t.Fatalf("undoing the restore gave %q", got)
	}

	cross := f.owner
	cross.headers = map[string]string{"If-Match": tag(), "Sec-Fetch-Site": "cross-site"}
	mustStatus(t, "cross-site restore", cross.do(t, s, "POST", "/api/canvases/site/snapshots/"+saved.Name+"/revert", ""), 403)
	mustStatus(t, "no such version", f.owner.do(t, s, "GET", "/c/site/__history/20200101-000000.000000000", ""), 404)
	mustStatus(t, "version directory", f.owner.do(t, s, "GET", "/c/site/__history/..%2Fnotes", ""), 404)
}

// TestHistoryNeedsEditAccess: an old version can hold what was removed before
// the canvas was shared, so neither its page nor a frame already open outlives
// the right to edit.
func TestHistoryNeedsEditAccess(t *testing.T) {
	f := newStorageFixture(t)
	s := f.s
	mustStatus(t, "push", f.ownerToken.do(t, s, "POST", "/api/push/notes", site(t, "index.html", "clean")), 200)
	saved := revisionHistory(t, s, f.owner, "notes")[0]
	path := "/c/notes/__history/" + saved.Name
	for _, c := range []storageCaller{f.grantee, f.granteeToken, f.groupMember, f.link, f.strangerWithLink} {
		mustStatus(t, "history as "+c.name, c.do(t, s, "GET", path, ""), 404)
	}
	for _, c := range []storageCaller{f.grantee, f.owner} {
		body, code := shellGET(t, s, "notes", c.cookie)
		if code != 200 || strings.Contains(body, `id="menu-versions"`) != (c.name == f.owner.name) {
			t.Errorf("shell as %s = %d, offers history = %v", c.name, code, strings.Contains(body, `id="menu-versions"`))
		}
	}

	grant := func(role string) {
		t.Helper()
		mustStatus(t, "grant", f.owner.do(t, s, "POST", "/api/canvases/notes/grants", `{"kind":"user","target":"bob@example.com","role":"`+role+`"}`), 200)
	}
	grant(canvas.RoleEditor)
	_, frame := openHistory(t, s, f.grantee, "notes", saved.Name)
	mustStatus(t, "editor's frame", f.anon.do(t, s, "GET", frame, ""), 200)
	grant(canvas.RoleViewer)
	mustStatus(t, "frame after a downgrade", f.anon.do(t, s, "GET", frame, ""), 404)
	mustStatus(t, "page after a downgrade", f.grantee.do(t, s, "GET", path, ""), 404)

	_, frame = openHistory(t, s, f.owner, "notes", saved.Name)
	if err := os.RemoveAll(filepath.Join(snapshot.Dir(s.cfg.VersionsDir(), "notes"), saved.Name)); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "frame of a version since dropped", f.anon.do(t, s, "GET", frame, ""), 404)
}

// TestUndoSurvivesRestart, on a hub with no sign-in: the admin token opens and
// restores an old version, a browser that is merely let in to read cannot.
func TestUndoSurvivesRestart(t *testing.T) {
	first, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	for _, content := range []string{"A", "B"} {
		versionRequest(t, first, "POST", "/api/push/c", "", []byte(site(t, "index.html", content)), 200)
	}
	s, err := NewHub(first.cfg, HubOptions{PushToken: "test-push-token", AllowCIDRs: []string{"127.0.0.0/8"}})
	if err != nil {
		t.Fatal(err)
	}
	saved := snapshotsOf(t, s.cfg.VersionsDir(), "c")
	if len(saved) != 1 {
		t.Fatalf("history after a restart = %+v", saved)
	}
	path := "/c/c/__history/" + saved[0].Name
	m := historyFrameRE.FindStringSubmatch(versionRequest(t, s, "GET", path, "", nil, 200).Body.String())
	if m == nil {
		t.Fatal("no frame on the history page")
	}
	browse := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "127.0.0.1:1234"
		return do(t, s, r)
	}
	if rec := browse(m[1]); rec.Code != 200 || !strings.Contains(rec.Body.String(), "A") {
		t.Errorf("saved version = %d %s", rec.Code, rec.Body)
	}
	mustStatus(t, "canvas as a browser", browse("/c/c/"), 200)
	mustStatus(t, "history as a browser", browse(path), 404)
	tag := contentETag(t, versionRequest(t, s, "GET", "/api/canvases/c/files", "", nil, 200))
	versionRequest(t, s, "POST", "/api/canvases/c/snapshots/"+saved[0].Name+"/revert", tag, nil, 200)
	if got := readIndex(t, s, "c"); got != "A" {
		t.Errorf("restored %q", got)
	}
}

// TestOverwriteCheckpointFailures: a push that cannot save what it replaces is
// refused, and one that fails afterwards leaves no entry.
func TestOverwriteCheckpointFailures(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "c", "admin")
	push := func(status int) {
		t.Helper()
		versionRequest(t, s, "POST", "/api/push/c", "", []byte(site(t, "index.html", "new")), status)
	}
	tag := contentETag(t, versionRequest(t, s, "GET", "/api/canvases/c/files", "", nil, 200))
	unchanged := func() {
		t.Helper()
		got := versionRequest(t, s, "GET", "/api/canvases/c/files", "", nil, 200)
		if contentETag(t, got) != tag || !strings.Contains(readIndex(t, s, "c"), "hi") {
			t.Fatal("a refused push changed the canvas")
		}
	}
	if err := os.WriteFile(s.cfg.VersionsDir(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	push(500)
	unchanged()
	if err := os.Remove(s.cfg.VersionsDir()); err != nil {
		t.Fatal(err)
	}
	orig := renameStagedSwap
	t.Cleanup(func() { renameStagedSwap = orig })
	renameStagedSwap = func(string, string) error { return os.ErrPermission }
	push(500)
	unchanged()
	if got := snapshotsOf(t, s.cfg.VersionsDir(), "c"); len(got) != 0 {
		t.Fatalf("a failed push left an entry: %+v", got)
	}
	renameStagedSwap = orig
	push(200)
	if got := snapshotsOf(t, s.cfg.VersionsDir(), "c"); len(got) != 1 {
		t.Fatalf("history after a push = %+v", got)
	}
}

// TestUndoByteLimit: automatic versions are bounded by size as well as count,
// the newest and every manual snapshot always stay, and files a version shares
// with the next one are not charged twice.
func TestUndoByteLimit(t *testing.T) {
	orig := undoBytes
	t.Cleanup(func() { undoBytes = orig })
	undoBytes = 250
	s, _ := newHubTestServer(t, nil, "")
	versions := s.cfg.VersionsDir()
	push := func(content string) {
		t.Helper()
		versionRequest(t, s, "POST", "/api/push/c", "", []byte(site(t, "index.html", content)), http.StatusOK)
	}
	kept := func() (out []string) {
		t.Helper()
		for _, e := range snapshotsOf(t, versions, "c") {
			b, err := os.ReadFile(filepath.Join(e.Dir, "index.html"))
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, string(b[:1]))
		}
		return out
	}
	hundred := func(c string) string { return strings.Repeat(c, 100) }
	push(hundred("a"))
	versionRequest(t, s, "POST", "/api/canvases/c/snapshots", "", []byte(`{"label":"mine"}`), 201)
	for _, c := range []string{"b", "c", "d", "e"} {
		push(hundred(c))
	}
	if got := strings.Join(kept(), ""); got != "acd" { // the manual a, then 200 bytes
		t.Errorf("kept %q, want the manual snapshot and the newest two", got)
	}
	push(strings.Repeat("f", 1000))
	push("g")
	if got := strings.Join(kept(), ""); got != "af" {
		t.Errorf("kept %q, want the manual snapshot and the newest, though it is over the limit", got)
	}

	// An edit of one small file shares the rest with the live canvas.
	versionRequest(t, s, "POST", "/api/push/c", "", []byte(site(t, "index.html", "0", "big.bin", strings.Repeat("x", 1000))), 200)
	tag := contentETag(t, versionRequest(t, s, "GET", "/api/canvases/c/files", "", nil, 200))
	for _, c := range []string{"1", "2", "3"} {
		tag = contentETag(t, versionRequest(t, s, "PUT", "/api/canvases/c/files/index.html", tag, []byte(c), 204))
	}
	if got := strings.Join(kept(), ""); got != "ag012" {
		t.Errorf("kept %q: a version was charged for files it shares", got)
	}
}

func TestReplacesFiles(t *testing.T) {
	big := strings.Repeat("x", 200<<10)
	for _, tc := range []struct {
		name         string
		live, staged []string
		want         bool
	}{
		{"nothing there yet", nil, []string{"index.html", "new"}, false},
		{"only an empty directory", []string{"dir/", ""}, []string{"index.html", "new"}, false},
		{"identical", []string{"a/b.js", big}, []string{"a/b.js", big}, false},
		{"changed late in a file", []string{"a", big + "1"}, []string{"a", big + "2"}, true},
		{"shorter", []string{"a", "12"}, []string{"a", "1"}, true},
		{"file added", []string{"a", "1"}, []string{"a", "1", "b", "2"}, true},
		{"file removed", []string{"a", "1", "b", "2"}, []string{"a", "1"}, true},
		{"file now a directory", []string{"a", "1"}, []string{"a/b", "1"}, true},
		{"directory now a file", []string{"a/b", "1"}, []string{"a", "1"}, true},
		{"empty directory added", []string{"a", "1"}, []string{"a", "1", "dir/", ""}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := func(files []string) string {
				root := t.TempDir()
				for i := 0; i < len(files); i += 2 {
					p := filepath.Join(root, files[i])
					if strings.HasSuffix(files[i], "/") {
						p = filepath.Join(p, "x")
					}
					if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
						t.Fatal(err)
					}
					if strings.HasSuffix(files[i], "/") {
						continue
					}
					if err := os.WriteFile(p, []byte(files[i+1]), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				return root
			}
			if got, err := replacesFiles(tree(tc.live), tree(tc.staged)); err != nil || got != tc.want {
				t.Errorf("replacesFiles = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}
