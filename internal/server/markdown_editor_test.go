package server

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/gzipx"
	"github.com/jedwards1230/scrim/internal/snapshot"
)

// setFiles makes these the canvas's only files.
func setFiles(t *testing.T, s *Server, id string, files map[string]string) {
	t.Helper()
	dir := canvas.Dir(s.canvasesDir, id)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func fileETag(t *testing.T, s *Server, id string) string {
	t.Helper()
	return contentETag(t, do(t, s, adminReq(http.MethodGet, "/api/canvases/"+id+"/files", nil)))
}

func withMatch(c storageCaller, tag string) storageCaller {
	c.headers = map[string]string{"If-Match": tag}
	return c
}

func TestEditorPage(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	page, err := editor()
	if err != nil {
		t.Fatal(err)
	}
	get := func(path, encoding string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil) // a sandboxed frame has no cookie
		r.Header.Set("Accept-Encoding", encoding)
		return do(t, s, r)
	}
	plain, zipped := get(page.path, "identity"), get(page.path, "gzip")
	mustStatus(t, "plain", plain, http.StatusOK)
	mustStatus(t, "gzip", zipped, http.StatusOK)
	if zipped.Header().Get("Content-Encoding") != "gzip" || plain.Header().Get("Content-Encoding") != "" {
		t.Error("only a client that takes gzip may get it")
	}
	inflated, err := gzipx.Inflate(zipped.Body.Bytes(), maxEditorPageBytes)
	if err != nil || string(inflated) != plain.Body.String() {
		t.Errorf("the two answers differ (%v)", err)
	}
	if got := zipped.Body.Len(); got > 350<<10 {
		t.Errorf("the editor is %d KB to download; it was under 300", got>>10)
	}

	h := plain.Header()
	if cc := h.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Errorf("Cache-Control = %q, want it kept: its address changes with it", cc)
	}
	csp := h.Get("Content-Security-Policy")
	for _, want := range []string{"sandbox allow-scripts allow-popups;", "default-src 'none'", "base-uri 'none'", "form-action 'none'", "frame-ancestors 'self'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	for _, never := range []string{"allow-same-origin", "connect-src", "script-src 'unsafe-inline'"} {
		if strings.Contains(csp, never) {
			t.Errorf("CSP %q has %q", csp, never)
		}
	}
	scripts := regexp.MustCompile(`(?s)<script[^>]*>(.*?)</script>`).FindAllStringSubmatch(plain.Body.String(), -1)
	if len(scripts) != 1 {
		t.Fatalf("the page has %d scripts, want one", len(scripts))
	}
	sum := sha256.Sum256([]byte(scripts[0][1]))
	if !strings.Contains(csp, "script-src 'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") {
		t.Errorf("CSP %q doesn't allow the page's own script", csp)
	}

	mustStatus(t, "another hash", get(editorPathPrefix+"0123456789abcdef", ""), http.StatusUnauthorized)
}

func TestEditIsOfferedToEditorsOfOneMarkdownFile(t *testing.T) {
	f := newStorageFixture(t)
	if err := canvas.AddGrant(f.s.metaDir, "notes", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com", Role: canvas.RoleEditor}); err != nil {
		t.Fatal(err)
	}
	offered := func(c storageCaller, path string) bool {
		t.Helper()
		rec := c.do(t, f.s, http.MethodGet, path, "")
		mustStatus(t, path+" as "+c.name, rec, http.StatusOK)
		body := rec.Body.String()
		button := strings.Contains(body, `id="edit-toggle"`)
		if script := strings.Contains(body, editorPathPrefix[1:]); script != button {
			t.Errorf("%s as %s: button %v, script %v", path, c.name, button, script)
		}
		return button
	}

	setFiles(t, f.s, "notes", map[string]string{"plan.md": "# Plan\n"})
	for _, tc := range []struct {
		caller storageCaller
		want   bool
	}{{f.owner, true}, {f.grantee, true}, {f.groupMember, false}, {f.link, false}, {f.strangerWithLink, false}} {
		if got := offered(tc.caller, "/c/notes/"); got != tc.want {
			t.Errorf("Edit offered to %s = %v, want %v", tc.caller.name, got, tc.want)
		}
	}
	// A device token opens pages too, but saves by its own means.
	if offered(f.ownerToken, "/c/notes/") {
		t.Error("Edit offered to a device token")
	}

	for name, tc := range map[string]struct {
		files map[string]string
		want  bool
	}{
		"index.md":           {map[string]string{"index.md": "# Plan\n"}, true},
		"in a directory":     {map[string]string{"docs/plan.markdown": "# Plan\n"}, true},
		"empty":              {map[string]string{"plan.md": ""}, true},
		"html":               {map[string]string{"index.html": "<h1>Plan</h1>"}, false},
		"code":               {map[string]string{"plan.go": "package plan"}, false},
		"with another file":  {map[string]string{"index.md": "# Plan\n", "data.json": "{}"}, false},
		"too large to edit":  {map[string]string{"plan.md": strings.Repeat("a line\n", maxEditableBytes/7+1)}, false},
		"nothing at all yet": {map[string]string{}, false},
	} {
		setFiles(t, f.s, "notes", tc.files)
		if len(tc.files) == 0 {
			if err := os.MkdirAll(canvas.Dir(f.s.canvasesDir, "notes"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if got := offered(f.owner, "/c/notes/"); got != tc.want {
			t.Errorf("%s: Edit offered = %v, want %v", name, got, tc.want)
		}
	}

	// Saving would replace a link with a file.
	setFiles(t, f.s, "notes", map[string]string{"plan.md": "x"})
	dir := canvas.Dir(f.s.canvasesDir, "notes")
	if err := os.Rename(filepath.Join(dir, "plan.md"), filepath.Join(dir, ".plan")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".plan", filepath.Join(dir, "plan.md")); err != nil {
		t.Fatal(err)
	}
	if offered(f.owner, "/c/notes/") {
		t.Error("Edit offered for a symlink")
	}
}

func TestBrowserSavesOnlyAMarkdownFileItRead(t *testing.T) {
	f := newStorageFixture(t)
	setFiles(t, f.s, "notes", map[string]string{"plan.md": "before\n", "index.html": "<p>hi"})
	const api = "/api/canvases/notes/files/"
	tag := fileETag(t, f.s, "notes")
	put := func(what string, c storageCaller, path string, want int) *httptest.ResponseRecorder {
		t.Helper()
		rec := c.do(t, f.s, http.MethodPut, api+path, "after\n")
		mustStatus(t, what, rec, want)
		return rec
	}
	crossSite := withMatch(f.owner, tag)
	crossSite.site = "cross-site"
	sibling := withMatch(f.owner, tag)
	sibling.site = "same-site"
	put("without If-Match", f.owner, "plan.md", http.StatusPreconditionRequired)
	put("a wildcard", withMatch(f.owner, "*"), "plan.md", http.StatusConflict)
	put("a version that is gone", withMatch(f.owner, `"0123456789abcdef"`), "plan.md", http.StatusConflict)
	put("another site", crossSite, "plan.md", http.StatusForbidden)
	put("another subdomain", sibling, "plan.md", http.StatusForbidden)
	put("a file that isn't there", withMatch(f.owner, tag), "new.md", http.StatusNotFound)
	put("a page", withMatch(f.owner, tag), "index.html", http.StatusUnauthorized)
	put("a page behind an encoded slash", withMatch(f.owner, tag), "plan.md%2f..%2findex.html", http.StatusUnauthorized)
	put("out of the canvas", withMatch(f.owner, tag), "..%2f..%2fplan.md", http.StatusBadRequest)
	put("a viewer", withMatch(f.grantee, tag), "plan.md", http.StatusForbidden)
	put("nobody", withMatch(f.anon, tag), "plan.md", http.StatusUnauthorized)
	put("a share link", withMatch(f.link, tag), "plan.md", http.StatusUnauthorized)
	if got := readCanvasFile(t, f.s, "notes", "plan.md") + readCanvasFile(t, f.s, "notes", "index.html"); got != "before\n<p>hi" {
		t.Fatalf("a refused save wrote %q", got)
	}
	mustStatus(t, "PATCH", withMatch(f.owner, tag).do(t, f.s, http.MethodPatch, api+"plan.md", `{"old_string":"before","new_string":"x"}`), http.StatusUnauthorized)
	mustStatus(t, "DELETE", withMatch(f.owner, tag).do(t, f.s, http.MethodDelete, api+"plan.md", ""), http.StatusUnauthorized)

	rec := put("the owner", withMatch(f.owner, tag), "plan.md", http.StatusNoContent)
	if next := contentETag(t, rec); next == tag || next != fileETag(t, f.s, "notes") {
		t.Errorf("the save answered version %s, was %s", next, tag)
	}
	if got := readCanvasFile(t, f.s, "notes", "plan.md"); got != "after\n" {
		t.Errorf("the file holds %q", got)
	}
}

func TestBrowserSavesShareOneUndo(t *testing.T) {
	f := newStorageFixture(t)
	if err := canvas.AddGrant(f.s.metaDir, "notes", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com", Role: canvas.RoleEditor}); err != nil {
		t.Fatal(err)
	}
	setFiles(t, f.s, "notes", map[string]string{"index.html": "start", "a.md": "0", "b.md": "0"})
	save := func(c storageCaller, path, body string, want int) {
		t.Helper()
		mustStatus(t, "save "+path+" as "+c.name, withMatch(c, fileETag(t, f.s, "notes")).do(t, f.s, http.MethodPut, "/api/canvases/notes/files/"+path, body), want)
	}
	// history lists the operation, file and author of each version, newest first.
	history := func(want ...string) []snapshotResponse {
		t.Helper()
		entries := revisionHistory(t, f.s, f.owner, "notes")
		var got []string
		for _, e := range entries {
			got = append(got, e.Revision.Operation+" "+e.Revision.Path+" "+e.Revision.Actor.Author)
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		return entries
	}
	const alice, bob = "alice@example.com", "bob@example.com"

	for _, text := range []string{"1", "2", "3"} {
		save(f.owner, "a.md", text, http.StatusNoContent)
	}
	entries := history("file.save a.md " + alice)
	if `"`+entries[0].Revision.Result+`"` != fileETag(t, f.s, "notes") {
		t.Error("the version doesn't lead to what the saves reached")
	}
	before, err := snapshot.Resolve(f.s.cfg.VersionsDir(), "notes", entries[0].Name)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(before.Dir, "a.md")); err != nil || string(data) != "0" {
		t.Errorf("the version holds %q, %v; want the text from before the first save", data, err)
	}

	// Another file, another person, or another way of writing starts anew.
	save(f.owner, "b.md", "1", http.StatusNoContent)
	history("file.save b.md "+alice, "file.save a.md "+alice)
	save(f.grantee, "b.md", "2", http.StatusNoContent)
	save(f.grantee, "b.md", "3", http.StatusNoContent)
	history("file.save b.md "+bob, "file.save b.md "+alice, "file.save a.md "+alice)
	save(f.granteeToken, "b.md", "4", http.StatusNoContent)
	save(f.grantee, "b.md", "5", http.StatusNoContent)
	history("file.save b.md "+bob, "file.write b.md "+bob, "file.save b.md "+bob, "file.save b.md "+alice, "file.save a.md "+alice)
}

func TestBrowserSaveFailureKeepsTheSharedUndo(t *testing.T) {
	f := newStorageFixture(t)
	setFiles(t, f.s, "notes", map[string]string{"a.md": "0"})
	const file = "/api/canvases/notes/files/a.md"
	mustStatus(t, "first", withMatch(f.owner, fileETag(t, f.s, "notes")).do(t, f.s, http.MethodPut, file, "1"), http.StatusNoContent)
	tag := fileETag(t, f.s, "notes")
	dir := canvas.Dir(f.s.canvasesDir, "notes")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	rec := withMatch(f.owner, tag).do(t, f.s, http.MethodPut, file, "2")
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if rec.Code == http.StatusNoContent {
		t.Skip("this user can write to a read-only directory")
	}
	if got := fileETag(t, f.s, "notes"); got != tag {
		t.Errorf("a failed save changed the version to %s", got)
	}
	if got := len(revisionHistory(t, f.s, f.owner, "notes")); got != 1 {
		t.Errorf("%d versions after a failed save, want the one from before", got)
	}
	mustStatus(t, "again", withMatch(f.owner, tag).do(t, f.s, http.MethodPut, file, "3"), http.StatusNoContent)
	if got := len(revisionHistory(t, f.s, f.owner, "notes")); got != 1 {
		t.Errorf("%d versions after saving again, want one", got)
	}
}

func TestContinueEditEndsAfterAWhile(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "c", "admin")
	actor := snapshot.RevisionActor{Principal: "user:alice"}
	for name, tc := range map[string]struct {
		age  time.Duration
		want bool
	}{"soon": {time.Minute, true}, "later": {editSession + time.Minute, false}, "a clock set back": {-time.Hour, false}} {
		t.Run(name, func(t *testing.T) {
			entry, err := snapshot.CreateUndo(canvas.Dir(s.canvasesDir, "c"), s.cfg.VersionsDir(), "c", "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { dropUndo(entry) })
			if err := recordContinued(canvasChange{undo: entry, continues: &snapshot.Revision{Operation: editorSave, Path: "a.md", Base: "v1", Result: "v2", Actor: actor}}); err != nil {
				t.Fatal(err)
			}
			if _, ok := s.continueEdit(time.Now().Add(tc.age), "c", "v2", "v3", actor, "a.md"); ok != tc.want {
				t.Errorf("continued = %v, want %v", ok, tc.want)
			}
		})
	}
}

// An owner's write needs no version. It must still not be the end of what
// somebody typed, which exists nowhere else.
func TestUnguardedWriteKeepsWhatWasTyped(t *testing.T) {
	const file = "/api/canvases/notes/files/a.md"
	for _, tc := range []struct{ method, body string }{
		{http.MethodPut, "agent"},
		{http.MethodPatch, `{"old_string":"typed 2","new_string":"agent"}`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			f := newStorageFixture(t)
			setFiles(t, f.s, "notes", map[string]string{"a.md": "0"})
			for _, text := range []string{"typed 1", "typed 2"} {
				mustStatus(t, text, withMatch(f.owner, fileETag(t, f.s, "notes")).do(t, f.s, http.MethodPut, file, text), http.StatusNoContent)
			}
			for range 2 {
				if rec := f.ownerToken.do(t, f.s, tc.method, file, tc.body); rec.Code >= 300 && tc.method == http.MethodPut {
					t.Fatalf("the agent's write: %d", rec.Code)
				}
			}
			entries := revisionHistory(t, f.s, f.owner, "notes")
			if len(entries) != 2 {
				t.Fatalf("%d versions, want one from before the typing and one from before the agent", len(entries))
			}
			kept, err := snapshot.Resolve(f.s.cfg.VersionsDir(), "notes", entries[0].Name)
			if err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(kept.Dir, "a.md")); err != nil || string(data) != "typed 2" {
				t.Errorf("the version holds %q, %v; want what was typed", data, err)
			}
		})
	}
}

// A push of the same files moves the version on and takes no snapshot, so what
// was typed is still only in the canvas itself.
func TestIdenticalPushKeepsTypedTextProtected(t *testing.T) {
	const file = "/api/canvases/notes/files/a.md"
	f := newStorageFixture(t)
	setFiles(t, f.s, "notes", map[string]string{"a.md": "0"})
	mustStatus(t, "typing", withMatch(f.owner, fileETag(t, f.s, "notes")).do(t, f.s, http.MethodPut, file, "typed"), http.StatusNoContent)
	before := fileETag(t, f.s, "notes")
	mustStatus(t, "push", f.ownerToken.do(t, f.s, http.MethodPost, "/api/push/notes", site(t, "a.md", "typed")), http.StatusOK)
	if fileETag(t, f.s, "notes") == before {
		t.Fatal("the push left the version alone, so this tests nothing")
	}
	mustStatus(t, "the agent's write", f.ownerToken.do(t, f.s, http.MethodPut, file, "agent"), http.StatusNoContent)
	kept, ok, err := snapshot.Latest(f.s.cfg.VersionsDir(), "notes")
	if err != nil || !ok {
		t.Fatalf("no version: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(kept.Dir, "a.md")); err != nil || string(data) != "typed" {
		t.Errorf("the newest version holds %q, %v; want what was typed", data, err)
	}
}
