package server

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/snapshot"
)

func revisionHistory(t *testing.T, s *Server, caller storageCaller, id string) []snapshotResponse {
	t.Helper()
	r := caller.do(t, s, "GET", "/api/canvases/"+id+"/snapshots", "")
	mustStatus(t, "history as "+caller.name, r, 200)
	var entries []snapshotResponse
	if err := json.Unmarshal(r.Body.Bytes(), &entries); err != nil {
		t.Fatal(err)
	}
	return entries
}

func undoIndex(t *testing.T, s *Server, id, name string) string {
	t.Helper()
	e, err := snapshot.Resolve(s.cfg.VersionsDir(), id, name)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(e.Dir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestRevisionAttributionAndUndo(t *testing.T) {
	f := newStorageFixture(t)
	const base = "/api/canvases/notes"
	const file = base + "/files/nested/app.js"
	grant := func(role string) {
		t.Helper()
		mustStatus(t, "grant", f.owner.do(t, f.s, "POST", base+"/grants", `{"kind":"user","target":"bob@example.com","role":"`+role+`"}`), 200)
	}
	grant("editor")
	write := func(c storageCaller, method, path, body string, status int) {
		t.Helper()
		headers := map[string]string{"If-Match": contentETag(t, c.do(t, f.s, "GET", base+"/files", ""))}
		maps.Copy(headers, c.headers)
		c.headers = headers
		mustStatus(t, method+" "+path, c.do(t, f.s, method, path, body), status)
	}
	write(f.granteeToken, "PUT", file, "before", 204)
	write(f.granteeActor, "PATCH", file, `{"old_string":"before","new_string":"after","actor":"Mallory","operation":"push"}`, 200)
	for _, caller := range []storageCaller{f.owner, f.grantee, f.granteeToken, f.admin} {
		entries := revisionHistory(t, f.s, caller, "notes")
		if len(entries) != 2 || entries[0].Revision == nil || entries[1].Revision == nil {
			t.Fatalf("history as %s: %+v", caller.name, entries)
		}
		edit, put := entries[0].Revision, entries[1].Revision
		if edit.Actor.Author != "bob@example.com" || edit.Actor.Agent != "OAuth: claude-desktop" || edit.Operation != "file.edit" || edit.Path != "nested/app.js" ||
			put.Actor.Author != "bob@example.com" || put.Actor.Agent != "Device: bob-cli" || put.Operation != "file.write" || put.Path != edit.Path ||
			edit.Actor.Principal == "" || put.Actor.Principal == "" || edit.Actor.Principal == put.Actor.Principal || edit.Base != put.Result {
			t.Fatalf("unexpected attribution: edit %+v, put %+v", edit, put)
		}
	}
	for _, caller := range []storageCaller{f.groupMember, f.link, f.strangerWithLink} {
		if got := revisionHistory(t, f.s, caller, "notes"); len(got) != 0 {
			t.Fatalf("viewer %s saw history: %+v", caller.name, got)
		}
	}
	// Downgrade after admission. Neither the new Viewer nor a request they
	// already sent as an Editor may see a writer's identity or undo name.
	f.s.hubCfg.beforeWriteLock = func([]string) { f.s.hubCfg.beforeWriteLock = nil; grant("viewer") }
	if got := revisionHistory(t, f.s, f.grantee, "notes"); len(got) != 0 {
		t.Fatalf("downgraded editor saw %+v", got)
	}
	grant("commenter")
	if got := revisionHistory(t, f.s, f.grantee, "notes"); len(got) != 0 {
		t.Fatalf("commenter saw %+v", got)
	}
	const data = base + "/data/shared/item"
	mustStatus(t, "save app state", f.owner.do(t, f.s, "PUT", data, `"current"`), 204)
	entries := revisionHistory(t, f.s, f.owner, "notes")
	revert := func(name string) {
		write(f.ownerToken, "POST", base+"/snapshots/"+name+"/revert", "", 200)
	}
	revert(entries[1].Name)
	mustStatus(t, "added file is gone", f.owner.do(t, f.s, "GET", file, ""), 404)
	if got := f.owner.do(t, f.s, "GET", data, ""); got.Code != 200 || !strings.Contains(got.Body.String(), `"current"`) {
		t.Fatalf("revert lost app state: %d %s", got.Code, got.Body)
	}
	if got := revisionHistory(t, f.s, f.grantee, "notes"); len(got) != 0 {
		t.Fatalf("revert restored the old Editor grant: %+v", got)
	}
	entries = revisionHistory(t, f.s, f.owner, "notes")
	if len(entries) != 3 || entries[0].Revision == nil || entries[0].Revision.Operation != "revert" {
		t.Fatalf("want one prerevert undo: %+v", entries)
	}
	revert(entries[0].Name)
	if got := f.owner.do(t, f.s, "GET", file, ""); got.Code != 200 || got.Body.String() != "after" {
		t.Fatalf("undoing the revert = %d %s", got.Code, got.Body)
	}
}

func TestRevisionFailedWrites(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "c", "admin")
	ownedCanvas(t, s, "src", "admin")
	const file = "/api/canvases/c/files/index.html"
	tag := contentETag(t, versionRequest(t, s, "GET", file, "", nil, 200))
	unchanged := func() {
		t.Helper()
		got := versionRequest(t, s, "GET", file, "", nil, 200)
		if contentETag(t, got) != tag || got.Body.String() != aliceIndex || len(snapshotsOf(t, s.cfg.VersionsDir(), "c")) != 0 {
			t.Fatal("failed change modified files, ETag or history")
		}
	}
	// If recovery cannot be staged, fail before touching the live canvas.
	if err := os.WriteFile(s.cfg.VersionsDir(), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	versionRequest(t, s, "PUT", file, tag, []byte("would lose the original"), 500)
	if err := os.Remove(s.cfg.VersionsDir()); err != nil {
		t.Fatal(err)
	}
	unchanged()
	// This fails after recording the preimage, not during validation.
	versionRequest(t, s, "PUT", file+"/bad", tag, []byte("cannot nest under file"), 500)
	unchanged()
	orig := renameStagedSwap
	t.Cleanup(func() { renameStagedSwap = orig })
	renameStagedSwap = func(string, string) error { return os.ErrPermission }
	versionRequest(t, s, "POST", "/api/push/c", tag, buildTar(t, []tarEntry{regFile("index.html", "replaced")}), 500)
	unchanged()
	versionRequest(t, s, "POST", "/api/canvases/src/copy", tag, []byte(`{"to":"c","overwrite":true}`), 500)
	unchanged()
}

func TestRevisionRetentionAndLifecycle(t *testing.T) {
	s, ts := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "c", "admin")
	const file = "/api/canvases/c/files/index.html"
	const snaps = "/api/canvases/c/snapshots"
	admin := storageCaller{bearer: hubToken}
	tag := contentETag(t, versionRequest(t, s, "PUT", file, "", []byte("solo"), 204))
	if got := revisionHistory(t, s, admin, "c"); len(got) != 0 {
		t.Fatalf("solo write created history: %+v", got)
	}
	manual := versionRequest(t, s, "POST", snaps, "", []byte(`{"label":"prewrite"}`), 201)
	manualName := extractJSONField(t, manual.Body.Bytes(), "name")
	versionRequest(t, s, "POST", snaps, "", []byte(`{"label":"prewrite.auto"}`), 400)
	var oldest string
	for i := range undoLimit + 1 {
		tag = contentETag(t, versionRequest(t, s, "PUT", file, tag, []byte(strconv.Itoa(i)), 204))
		if i == 0 {
			oldest = revisionHistory(t, s, admin, "c")[0].Name
		}
	}
	ts.Close()
	s, err := NewHub(s.cfg, HubOptions{PushToken: hubToken})
	if err != nil {
		t.Fatal(err)
	}
	entries := revisionHistory(t, s, admin, "c")
	if len(entries) != undoLimit+1 || entries[undoLimit].Name != manualName || entries[undoLimit].Revision != nil {
		t.Fatalf("retention dropped a manual save or retained expired undo: %+v", entries)
	}
	for i, e := range entries[:undoLimit] {
		if e.Revision == nil || e.Revision.Result != strings.Trim(tag, `"`) || undoIndex(t, s, "c", e.Name) != strconv.Itoa(undoLimit-i-1) {
			t.Fatalf("broken chain or incorrect preimage at %s: %+v", e.Name, e.Revision)
		}
		tag = `"` + e.Revision.Base + `"`
	}
	live := contentETag(t, versionRequest(t, s, "GET", file, "", nil, 200))
	versionRequest(t, s, "POST", snaps+"/"+oldest+"/revert", live, nil, 404)
	versionRequest(t, s, "POST", snaps+"/"+manualName+"/revert", live, nil, 200)
	if readIndex(t, s, "c") != "solo" {
		t.Fatal("manual save was not recoverable")
	}
	versionRequest(t, s, "DELETE", "/api/canvases/c", "", nil, 204)
	if _, err := os.Stat(snapshot.Dir(s.cfg.VersionsDir(), "c")); !os.IsNotExist(err) {
		t.Fatalf("delete kept revision metadata: %v", err)
	}
	created := contentETag(t, versionRequest(t, s, "POST", "/api/canvases", "", []byte(`{"id":"c"}`), 201))
	if got := revisionHistory(t, s, admin, "c"); len(got) != 0 {
		t.Fatalf("recreated canvas inherited history: %+v", got)
	}
	versionRequest(t, s, "POST", snaps+"/"+entries[0].Name+"/revert", created, nil, 404)
	if got := versionRequest(t, s, "GET", "/api/canvases/c/files", "", nil, 200); contentETag(t, got) != created {
		t.Fatal("failed revert changed the new incarnation")
	}
}
