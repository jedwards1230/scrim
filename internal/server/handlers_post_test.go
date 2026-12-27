package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

func postArchive(t *testing.T, name, content string) []byte {
	t.Helper()
	return buildTar(t, []tarEntry{regFile(name, content)})
}

func postedContent(t *testing.T, s *Server, id, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(canvas.Dir(s.canvasesDir, id), name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestPostDecidesUnderTheLock: what a post finds is what the canvas holds when
// it is replaced, not what it held when the request arrived.
func TestPostDecidesUnderTheLock(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	const post = "/api/push/c"
	// atLock runs change once, just before the next request takes the lock.
	atLock := func(change func()) {
		s.hubCfg.beforeWriteLock = func([]string) { s.hubCfg.beforeWriteLock = nil; change() }
	}
	versionRequest(t, s, "PUT", post, "", postArchive(t, "notes.md", "one"), http.StatusCreated)
	if info, err := canvas.Get(s.canvasesDir, s.metaDir, "c"); err != nil || info.Title != "notes.md" {
		t.Fatalf("new canvas = %+v, %v; want the file name as its title", info, err)
	}

	// Metadata set while the post was on its way is kept.
	atLock(func() {
		versionRequest(t, s, "POST", "/api/canvases", "", []byte(`{"id":"c","title":"Renamed","description":"new","icon":"*"}`), http.StatusCreated)
	})
	versionRequest(t, s, "PUT", post, "", postArchive(t, "notes.md", "two"), http.StatusOK)
	if info, err := canvas.Get(s.canvasesDir, s.metaDir, "c"); err != nil || info.Title != "Renamed" || info.Description != "new" || info.Icon != "*" {
		t.Errorf("after a repost: %+v, %v", info, err)
	}
	versionRequest(t, s, "PUT", post+"?title=Mine", "", postArchive(t, "notes.md", "three"), http.StatusOK)
	if info, err := canvas.Get(s.canvasesDir, s.metaDir, "c"); err != nil || info.Title != "Mine" || info.Description != "new" {
		t.Errorf("after a repost with a title: %+v, %v", info, err)
	}

	// So is a file added meanwhile, with the version left as it was.
	atLock(func() {
		versionRequest(t, s, "PUT", "/api/canvases/c/files/index.html", "", []byte("page"), http.StatusNoContent)
	})
	rec := versionRequest(t, s, "PUT", post+"?title=Lost", "", postArchive(t, "notes.md", "four"), http.StatusConflict)
	if !strings.Contains(rec.Body.String(), "already exists") {
		t.Errorf("refusal = %s", rec.Body)
	}
	if readIndex(t, s, "c") != "page" || postedContent(t, s, "c", "notes.md") != "three" {
		t.Error("a refused post changed the canvas")
	}
	if info, _ := canvas.Get(s.canvasesDir, s.metaDir, "c"); info.Title != "Mine" {
		t.Errorf("a refused post set the title to %q", info.Title)
	}
	tag := contentETag(t, versionRequest(t, s, "GET", "/api/canvases/c/files", "", nil, http.StatusOK))
	if got := contentETag(t, rec); got != tag {
		t.Errorf("refusal's ETag = %s, the canvas's is %s", got, tag)
	}
	// Knowing the version is no way around it.
	versionRequest(t, s, "PUT", post, tag, postArchive(t, "notes.md", "five"), http.StatusConflict)
	if got := snapshotsOf(t, s.cfg.VersionsDir(), "c"); len(got) != 2 {
		t.Fatalf("want an entry for each of the two accepted reposts and none for a refused one: %+v", got)
	}

	// A push still replaces whatever is there.
	versionRequest(t, s, "POST", post, "", postArchive(t, "notes.md", "pushed"), http.StatusOK)
	if files, err := canvas.Files(s.canvasesDir, "c"); err != nil || len(files) != 1 {
		t.Errorf("after a push: %v, %v", files, err)
	}
	if info, _ := canvas.Get(s.canvasesDir, s.metaDir, "c"); info.Title != "" {
		t.Errorf("a push without a title left %q", info.Title)
	}
}

// TestPostChecksARestoredCanvas: a canvas that an interrupted change left moved
// aside is put back first, and then counts like any other.
func TestPostChecksARestoredCanvas(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "c", "admin")
	writeCanvasFile(t, s, "c", "notes.md", "theirs")
	if _, err := canvas.MoveAside(s.canvasesDir, "c"); err != nil {
		t.Fatal(err)
	}
	versionRequest(t, s, "PUT", "/api/push/c", "", postArchive(t, "notes.md", "mine"), http.StatusConflict)
	if readIndex(t, s, "c") != aliceIndex || postedContent(t, s, "c", "notes.md") != "theirs" {
		t.Error("a post replaced a canvas with two files")
	}
}

// TestPostCountsEverythingTheSwapWouldRemove includes what a listing leaves out.
func TestPostCountsEverythingTheSwapWouldRemove(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "c", "admin")
	dir := canvas.Dir(s.canvasesDir, "c")
	if err := os.Remove(filepath.Join(dir, "index.html")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	versionRequest(t, s, "PUT", "/api/push/c", "", postArchive(t, "notes.md", "mine"), http.StatusConflict)
	if _, err := os.Lstat(filepath.Join(dir, "link")); err != nil {
		t.Error("a refused post removed a symlink")
	}
}

func TestPostTakesOneFile(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	for name, entries := range map[string][]tarEntry{
		"nothing":     nil,
		"two files":   {regFile("a.md", "a"), regFile("b.md", "b")},
		"nested file": {regFile("sub/a.md", "a")},
		"index":       {regFile("index.html", "a")},
		"dotfile":     {regFile(".env", "a")},
	} {
		versionRequest(t, s, "PUT", "/api/push/c", "", buildTar(t, entries), http.StatusBadRequest)
		if canvas.Exists(s.canvasesDir, "c") {
			t.Fatalf("%s: a refused post made the canvas", name)
		}
	}
	assertNoStagingLeak(t, s)
}

// TestPostRoles: a post passes the same gate, version rule and re-check under
// the lock as a push.
func TestPostRoles(t *testing.T) {
	f := newStorageFixture(t)
	s := f.s
	const path = "/api/push/doc"
	body := func(c string) string { return string(postArchive(t, "notes.md", c)) }
	mustStatus(t, "create", f.ownerToken.do(t, s, "PUT", path, body("one")), 201)
	mustStatus(t, "repost", f.ownerToken.do(t, s, "PUT", path, body("two")), 200)
	grant := func(role string) {
		t.Helper()
		rec := f.owner.do(t, s, "POST", "/api/canvases/doc/grants", `{"kind":"user","target":"bob@example.com","role":"`+role+`"}`)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("grant = %d %s", rec.Code, rec.Body)
		}
	}
	grant("viewer")
	mustStatus(t, "viewer", f.granteeToken.do(t, s, "PUT", path, body("no")), 403)
	mustStatus(t, "browser session", f.owner.do(t, s, "PUT", path, body("no")), 401)
	mustStatus(t, "anonymous", f.anon.do(t, s, "PUT", path, body("no")), 401)

	grant("editor")
	mustStatus(t, "editor without a version", f.granteeToken.do(t, s, "PUT", path, body("no")), 428)
	mustStatus(t, "owner without a version", f.ownerToken.do(t, s, "PUT", path, body("no")), 428)
	editor := f.granteeToken
	tag := contentETag(t, f.ownerToken.do(t, s, "GET", "/api/canvases/doc/files", ""))
	editor.headers = map[string]string{"If-Match": tag}
	s.hubCfg.beforeWriteLock = func([]string) { s.hubCfg.beforeWriteLock = nil; grant("viewer") }
	mustStatus(t, "editor role lost while uploading", editor.do(t, s, "PUT", path, body("no")), 403)
	grant("editor")
	posted := editor.do(t, s, "PUT", path, body("three"))
	mustStatus(t, "editor", posted, 200)
	mustStatus(t, "stale editor", editor.do(t, s, "PUT", path, body("no")), 409)
	if got := postedContent(t, s, "doc", "notes.md"); got != "three" {
		t.Errorf("content = %q", got)
	}
	history := revisionHistory(t, s, f.ownerToken, "doc")
	if len(history) != 2 || history[0].Revision == nil || history[1].Revision == nil {
		t.Fatalf("want an undo point for the solo repost and the editor's, and none for a refused one: %+v", history)
	}
	rev := history[0].Revision
	if rev.Operation != "post" || rev.Base != strings.Trim(tag, `"`) || rev.Result != strings.Trim(contentETag(t, posted), `"`) {
		t.Fatalf("wrong posted revision: %+v", rev)
	}
	editor.headers = map[string]string{"If-Match": contentETag(t, posted)}
	revert := "/api/canvases/doc/snapshots/" + history[0].Name + "/revert"
	mustStatus(t, "undo post", editor.do(t, s, "POST", revert, ""), 200)
	if got := postedContent(t, s, "doc", "notes.md"); got != "two" {
		t.Errorf("undo restored %q, want the previous post", got)
	}

	// An Accounts hub's admin token creates nothing, by post either, and is
	// told so before the upload.
	locked := false
	s.hubCfg.beforeWriteLock = func([]string) { locked = true }
	mustStatus(t, "admin create", f.admin.do(t, s, "PUT", "/api/push/new", body("no")), 403)
	if locked || canvas.Exists(s.canvasesDir, "new") {
		t.Error("the admin token's post reached the handler")
	}
}
