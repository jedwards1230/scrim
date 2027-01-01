package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/snapshot"
)

// leaveSnapshot writes a snapshot for id straight into the versions directory,
// as one left behind by a canvas that no longer exists would be.
func leaveSnapshot(t *testing.T, versionsDir, id string) {
	t.Helper()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Create(src, versionsDir, id, "old"); err != nil {
		t.Fatal(err)
	}
}

func snapshotsOf(t *testing.T, versionsDir, id string) []snapshot.Entry {
	t.Helper()
	entries, err := snapshot.List(versionsDir, id)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// TestHubDeleteRemovesSnapshots proves a deleted canvas's snapshot history goes
// with it, so a different person who later creates a canvas under the same id
// can neither list nor revert to it.
func TestHubDeleteRemovesSnapshots(t *testing.T) {
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	rec := f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases/other/snapshots", `{"label":"mine"}`)
	mustStatus(t, "alice snapshots", rec, 201)
	var taken struct{ Name string }
	if err := json.Unmarshal(rec.Body.Bytes(), &taken); err != nil || taken.Name == "" {
		t.Fatalf("snapshot response %s: %v", rec.Body, err)
	}

	mustStatus(t, "alice deletes", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 204)
	if _, err := os.Stat(snapshot.Dir(versions, "other")); !os.IsNotExist(err) {
		t.Errorf("snapshots outlived their canvas: stat err = %v", err)
	}

	mustStatus(t, "bob creates the id", f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"other"}`), 201)
	rec = f.granteeToken.do(t, f.s, http.MethodGet, "/api/canvases/other/snapshots", "")
	mustStatus(t, "bob lists", rec, 200)
	var listed []snapshotResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 0 {
		t.Errorf("new canvas lists the deleted canvas's snapshots: %+v", listed)
	}
	mustStatus(t, "bob reverts to alice's snapshot by name",
		f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases/other/snapshots/"+taken.Name+"/revert", ""), 404)
}

// TestHubDeleteSnapshotFailure pins the order of a hub DELETE: the canvas
// files go first, so a snapshot removal that fails never leaves a live canvas
// stripped of its history, and the metadata record goes last, so until the
// snapshots are gone the id stays its owner's. The 500 says the canvas was
// deleted; nobody else can delete or create under the id meanwhile, the
// snapshots cannot be listed, and the owner's retried DELETE removes them.
func TestHubDeleteSnapshotFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	mustStatus(t, "alice snapshots", f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases/other/snapshots", ""), 201)
	if err := os.Chmod(versions, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(versions, 0o700) })

	rec := f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", "")
	mustStatus(t, "delete with unremovable snapshots", rec, 500)
	if !strings.Contains(rec.Body.String(), "canvas deleted and its shares removed, but its snapshots could not be removed") {
		t.Errorf("500 body = %q, want it to say the canvas was deleted", rec.Body.String())
	}
	if canvas.Exists(f.s.canvasesDir, "other") {
		t.Fatal("the canvas outlived its delete")
	}
	if len(snapshotsOf(t, versions, "other")) != 1 {
		t.Fatal("a failed removal touched the snapshots")
	}
	if owner, _, _ := canvas.LoadOwnerGrants(f.s.metaDir, "other"); owner.Address != "alice@example.com" {
		t.Fatalf("the record went before the snapshots: owner = %+v", owner)
	}
	if err := os.Chmod(versions, 0o700); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "list the leftover", f.admin.do(t, f.s, http.MethodGet, "/api/canvases/other/snapshots", ""), 404)
	mustStatus(t, "someone else's delete", f.granteeToken.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 403)
	mustStatus(t, "someone else's create", f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"other"}`), 403)
	if len(snapshotsOf(t, versions, "other")) != 1 {
		t.Fatal("someone else cleared the owner's leftovers")
	}
	mustStatus(t, "the owner's retried delete", f.ownerToken.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 204)
	if got := snapshotsOf(t, versions, "other"); len(got) != 0 {
		t.Errorf("a retried delete left the snapshots behind: %+v", got)
	}
	if owner, _, _ := canvas.LoadOwnerGrants(f.s.metaDir, "other"); owner.Address != "" {
		t.Errorf("a retried delete left the record: owner = %+v", owner)
	}
	mustStatus(t, "delete with nothing left", f.ownerToken.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 404)
}

// TestHubDeleteMetadataFailure covers a delete that removed the canvas
// directory but not its metadata record. The record was marked first, so it
// keeps no shares: only the owner may retry or create under the id, and the
// owner's create starts fresh, with none of the old grants. A retried DELETE
// by the owner removes the record.
func TestHubDeleteMetadataFailure(t *testing.T) {
	f := newStorageFixture(t)
	if err := canvas.AddGrant(f.s.metaDir, "other", canvas.Grant{Kind: canvas.GrantUser, Target: "dave@example.com"}); err != nil {
		t.Fatal(err)
	}
	orig := removeRecord
	removeRecord = func(_, metaDir, _ string) error {
		return &os.PathError{Op: "remove", Path: filepath.Join(metaDir, "other.json"), Err: os.ErrPermission}
	}
	t.Cleanup(func() { removeRecord = orig })
	rec := f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", "")
	mustStatus(t, "delete with unremovable metadata", rec, 500)
	if strings.Contains(rec.Body.String(), "other") || strings.Contains(rec.Body.String(), f.s.metaDir) {
		t.Errorf("500 body = %q, want no canvas id or path in it", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "its shares were removed") {
		t.Errorf("500 body = %q, want it to say the shares were removed", rec.Body.String())
	}
	removeRecord = orig
	if canvas.Exists(f.s.canvasesDir, "other") {
		t.Fatal("the canvas directory outlived its delete")
	}
	owner, grants, err := canvas.LoadOwnerGrants(f.s.metaDir, "other")
	if err != nil {
		t.Fatal(err)
	}
	if owner.Address != "alice@example.com" || len(grants) != 0 {
		t.Fatalf("after the failed delete: owner %+v, grants %+v; want alice's, with no grants", owner, grants)
	}

	mustStatus(t, "retry by someone else", f.granteeToken.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 403)
	mustStatus(t, "someone else's create", f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"other"}`), 403)
	mustStatus(t, "the owner's create", f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"other"}`), 201)
	info, err := canvas.Get(f.s.canvasesDir, f.s.metaDir, "other")
	if err != nil {
		t.Fatal(err)
	}
	if info.Owner.Address != "alice@example.com" || len(info.Grants) != 0 {
		t.Errorf("new canvas owner %+v, grants %+v; want alice's, with none of the old grants", info.Owner, info.Grants)
	}
	mustStatus(t, "the owner deletes it", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 204)
	if owner, _, _ := canvas.LoadOwnerGrants(f.s.metaDir, "other"); owner.Address != "" {
		t.Errorf("the delete left the record: owner = %+v", owner)
	}
}

// TestHubDeleteMarkFailureRemovesNothing covers a delete that cannot mark the
// record: it answers 500 and removes nothing, so the canvas, its shares, its
// snapshots and its stored data are all still there.
func TestHubDeleteMarkFailureRemovesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	if err := canvas.AddGrant(f.s.metaDir, "other", canvas.Grant{Kind: canvas.GrantUser, Target: "dave@example.com"}); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "snapshot", f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases/other/snapshots", ""), 201)
	mustStatus(t, "seed", f.owner.do(t, f.s, http.MethodPut, "/api/canvases/other/data/shared/k", `1`), 204)
	if err := os.Chmod(f.s.metaDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.s.metaDir, 0o700) })
	rec := f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", "")
	mustStatus(t, "delete with an unwritable record", rec, 500)
	if strings.Contains(rec.Body.String(), "other") || strings.Contains(rec.Body.String(), f.s.metaDir) || strings.Contains(rec.Body.String(), "shares") {
		t.Errorf("500 body = %q, want no canvas id or path in it, and no claim that the shares were removed", rec.Body.String())
	}
	if err := os.Chmod(f.s.metaDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if !canvas.Exists(f.s.canvasesDir, "other") {
		t.Error("a delete that could not mark the record removed the canvas")
	}
	if got := snapshotsOf(t, versions, "other"); len(got) != 1 {
		t.Errorf("a delete that could not mark the record removed snapshots: %+v", got)
	}
	if !f.s.canvasData.Holds("other") {
		t.Error("a delete that could not mark the record removed the stored data")
	}
	_, grants, err := canvas.LoadOwnerGrants(f.s.metaDir, "other")
	if err != nil {
		t.Fatal(err)
	}
	if deleting, _ := canvas.Deleting(f.s.metaDir, "other"); deleting || len(grants) != 1 {
		t.Errorf("record: deleting %v, grants %+v; want it untouched", deleting, grants)
	}
}

// TestHubStrandedCanvasKeepsItsHistory covers a canvas whose directory went
// missing while its metadata still names an owner (a crash mid-swap, not a
// delete). It is still that owner's: anyone else's create, push or copy over
// it is refused, while the owner's keeps the owner, its snapshots and its
// stored data. The owner's DELETE removes all of it.
func TestHubStrandedCanvasKeepsItsHistory(t *testing.T) {
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	tarBody := string(buildTar(t, []tarEntry{regFile("index.html", "x")}))
	mustStatus(t, "bob's own canvas", f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"bobs"}`), 201)
	strand := func(id string) {
		t.Helper()
		ownedCanvas(t, f.s, id, "alice@example.com")
		if _, err := snapshot.Create(canvas.Dir(f.s.canvasesDir, id), versions, id, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.canvasData.Bind(id, canvasdata.Bucket{Scope: canvasdata.Shared}).Set("s", []byte(`"alice's"`), canvasdata.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(canvas.Dir(f.s.canvasesDir, id)); err != nil {
			t.Fatal(err)
		}
	}
	kept := func(t *testing.T, id string) {
		t.Helper()
		if got := snapshotsOf(t, versions, id); len(got) != 1 {
			t.Errorf("stranded canvas lost its snapshots: %+v", got)
		}
		if _, ok, _ := f.s.canvasData.Bind(id, canvasdata.Bucket{Scope: canvasdata.Shared}).Get("s"); !ok {
			t.Error("stranded canvas lost its stored data")
		}
		if owner, _, _ := canvas.LoadOwnerGrants(f.s.metaDir, id); owner.Address != "alice@example.com" {
			t.Errorf("stranded canvas owner = %q, want alice's", owner)
		}
	}
	writers := map[string]func(c storageCaller, from, id string) int{
		"create": func(c storageCaller, _, id string) int {
			return c.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"`+id+`"}`).Code
		},
		"push": func(c storageCaller, _, id string) int {
			return c.do(t, f.s, http.MethodPost, "/api/push/"+id, tarBody).Code
		},
		"copy": func(c storageCaller, from, id string) int {
			return c.do(t, f.s, http.MethodPost, "/api/canvases/"+from+"/copy", `{"to":"`+id+`"}`).Code
		},
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			id := "stranded-" + name
			strand(id)
			if code := write(f.granteeToken, "bobs", id); code != http.StatusForbidden {
				t.Errorf("non-owner %s = %d, want 403", name, code)
			}
			if canvas.Exists(f.s.canvasesDir, id) {
				t.Fatalf("non-owner %s wrote the stranded canvas", name)
			}
			kept(t, id)
			if code := write(f.ownerToken, "notes", id); code >= 300 {
				t.Fatalf("owner %s = %d", name, code)
			}
			kept(t, id)
		})
	}
	t.Run("delete", func(t *testing.T) {
		strand("stranded-delete")
		mustStatus(t, "delete by a non-owner", f.granteeToken.do(t, f.s, http.MethodDelete, "/api/canvases/stranded-delete", ""), 403)
		kept(t, "stranded-delete")
		mustStatus(t, "delete by its owner", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/stranded-delete", ""), 204)
		if got := snapshotsOf(t, versions, "stranded-delete"); len(got) != 0 {
			t.Errorf("the owner's delete left the snapshots: %+v", got)
		}
		if _, ok, _ := f.s.canvasData.Bind("stranded-delete", canvasdata.Bucket{Scope: canvasdata.Shared}).Get("s"); ok {
			t.Error("the owner's delete left the stored data")
		}
		if owner, _, _ := canvas.LoadOwnerGrants(f.s.metaDir, "stranded-delete"); owner.Address != "" {
			t.Errorf("the owner's delete left the record: owner = %q", owner)
		}
	})
}

// TestHubAdminCopyKeepsStrandedOwner pins that a copy landing on a stranded
// canvas keeps the owner its metadata records, the way an overwrite does,
// rather than taking the source's: here the admin token copies bob's canvas
// over alice's stranded one.
func TestHubAdminCopyKeepsStrandedOwner(t *testing.T) {
	s, ts := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "bobs", "bob@example.com")
	ownedCanvas(t, s, "stranded", "alice@example.com")
	label := hubDo(t, http.MethodPatch, ts.URL+"/api/canvases/stranded/labels", hubToken, []byte(`{"add":["Production"]}`))
	_ = label.Body.Close()
	if label.StatusCode != http.StatusOK {
		t.Fatalf("label stranded target: HTTP %d", label.StatusCode)
	}
	versions := s.cfg.VersionsDir()
	if _, err := snapshot.Create(canvas.Dir(s.canvasesDir, "stranded"), versions, "stranded", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(canvas.Dir(s.canvasesDir, "stranded")); err != nil {
		t.Fatal(err)
	}
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases/bobs/copy", hubToken, []byte(`{"to":"stranded"}`))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin copy over a stranded canvas = %d, want 200", resp.StatusCode)
	}
	info, err := canvas.Get(s.canvasesDir, s.metaDir, "stranded")
	if err != nil {
		t.Fatal(err)
	}
	if info.Owner.Address != "alice@example.com" {
		t.Errorf("owner after the copy = %q, want alice's", info.Owner)
	}
	if len(info.Labels) != 1 || info.Labels[0] != "Production" {
		t.Errorf("recovered target labels = %q, want Production", info.Labels)
	}
	if got := snapshotsOf(t, versions, "stranded"); len(got) != 1 {
		t.Errorf("the copy dropped the stranded canvas's snapshots: %+v", got)
	}
}

// TestHubNewCanvasNeverInheritsSnapshots proves every way of creating a canvas
// on a hub removes snapshots left under its id (a delete whose removal failed,
// or history from before deletes removed it) before the new canvas exists, and
// refuses the create when it cannot. Modelled on
// TestStorageNewCanvasNeverInheritsData.
func TestHubNewCanvasNeverInheritsSnapshots(t *testing.T) {
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	tarBody := string(buildTar(t, []tarEntry{regFile("index.html", "x")}))
	creators := map[string]func(id string) int{
		"create": func(id string) int {
			return f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"`+id+`"}`).Code
		},
		"push": func(id string) int {
			return f.ownerToken.do(t, f.s, http.MethodPost, "/api/push/"+id, tarBody).Code
		},
		"copy": func(id string) int {
			return f.owner.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"`+id+`"}`).Code
		},
	}
	for name, create := range creators {
		t.Run(name, func(t *testing.T) {
			id := "fresh-" + name
			leaveSnapshot(t, versions, id)
			if code := create(id); code >= 300 {
				t.Fatalf("%s = %d", name, code)
			}
			if got := snapshotsOf(t, versions, id); len(got) != 0 {
				t.Errorf("new canvas inherited snapshots: %+v", got)
			}
		})
	}

	t.Run("refused when the snapshots cannot be removed", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permissions")
		}
		for name, create := range creators {
			leaveSnapshot(t, versions, "stuck")
			before := len(snapshotsOf(t, versions, "stuck"))
			if err := os.Chmod(versions, 0o500); err != nil {
				t.Fatal(err)
			}
			code := create("stuck")
			if err := os.Chmod(versions, 0o700); err != nil {
				t.Fatal(err)
			}
			if code != http.StatusInternalServerError {
				t.Errorf("%s over unremovable snapshots = %d, want 500", name, code)
			}
			if canvas.Exists(f.s.canvasesDir, "stuck") {
				t.Fatalf("%s created the canvas over snapshots it could not clear", name)
			}
			if got := snapshotsOf(t, versions, "stuck"); len(got) != before {
				t.Fatalf("%s's refused clear touched the snapshots: %+v", name, got)
			}
		}
	})
}

// TestDaemonKeepsSnapshots pins that the default daemon is untouched: it is
// single-user, and `scrim rm` then `scrim revert` recovers a canvas there, so
// neither a delete nor a later create under the id removes its snapshots.
func TestDaemonKeepsSnapshots(t *testing.T) {
	s, ts := newTestServer(t)
	versions := s.cfg.VersionsDir()
	dir := canvas.Dir(s.canvasesDir, "report")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Create(dir, versions, "report", ""); err != nil {
		t.Fatal(err)
	}
	call := func(method, body string, want int) {
		t.Helper()
		var rd *strings.Reader
		path := "/api/canvases/report"
		if method == http.MethodPost {
			path, rd = "/api/canvases", strings.NewReader(body)
		}
		var req *http.Request
		var err error
		if rd != nil {
			req, err = http.NewRequest(method, ts.URL+path, rd)
		} else {
			req, err = http.NewRequest(method, ts.URL+path, nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s %s = %d, want %d", method, path, resp.StatusCode, want)
		}
	}
	call(http.MethodDelete, "", http.StatusNoContent)
	if got := snapshotsOf(t, versions, "report"); len(got) != 1 {
		t.Errorf("the daemon's delete removed snapshots: %+v", got)
	}
	call(http.MethodPost, `{"id":"report"}`, http.StatusCreated)
	if got := snapshotsOf(t, versions, "report"); len(got) != 1 {
		t.Errorf("the daemon's create removed snapshots: %+v", got)
	}
}

// TestHubDeleteFinishesLeftovers covers a retried hub DELETE of an id whose
// directory is gone. Stored data a failed purge left behind counts as
// something left, so the retry purges it rather than answering 404, and
// snapshots it cannot read make the retry fail rather than pass for nothing.
func TestHubDeleteFinishesLeftovers(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	t.Run("stored data", func(t *testing.T) {
		f := newStorageFixture(t)
		mustStatus(t, "seed", f.owner.do(t, f.s, http.MethodPut, "/api/canvases/other/data/shared/k", `1`), 204)
		dataDir := filepath.Join(f.s.metaDir, canvasdata.DirName)
		dataFile := filepath.Join(dataDir, "other.json")
		if err := os.Chmod(dataFile, 0o400); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dataDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dataDir, 0o700) })
		mustStatus(t, "delete with unremovable data", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 500)
		if err := os.Chmod(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if !f.s.canvasData.Holds("other") {
			t.Fatal("the failed purge removed the data after all")
		}
		// The record stays until the data is gone, so only the owner may
		// finish the job.
		mustStatus(t, "retried delete by someone else", f.granteeToken.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 403)
		if !f.s.canvasData.Holds("other") {
			t.Fatal("someone else's retry removed the owner's leftover data")
		}
		mustStatus(t, "the owner's retried delete", f.ownerToken.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 204)
		if f.s.canvasData.Holds("other") {
			t.Error("a retried delete left the stored data behind")
		}
	})
	t.Run("unreadable snapshots", func(t *testing.T) {
		f := newStorageFixture(t)
		versions := f.s.cfg.VersionsDir()
		leaveSnapshot(t, versions, "gone")
		dir := snapshot.Dir(versions, "gone")
		if err := os.Chmod(dir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		rec := f.ownerToken.do(t, f.s, http.MethodDelete, "/api/canvases/gone", "")
		mustStatus(t, "delete over unreadable snapshots", rec, 500)
		if strings.Contains(rec.Body.String(), "gone") {
			t.Errorf("500 body = %q, want no canvas id in it", rec.Body.String())
		}
	})
}

// TestHubOwnerlessRemnantIsTheAdmins pins that a missing directory whose
// metadata record names no owner is the admin's, as an existing canvas with
// that record would be (ownerOrAdmin): no one else may create over it or
// delete it. The admin's delete clears it, and a create under the id after
// that inherits nothing of it.
func TestHubOwnerlessRemnantIsTheAdmins(t *testing.T) {
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	if _, err := canvas.Create(f.s.canvasesDir, f.s.metaDir, "remnant", "Old title", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Create(canvas.Dir(f.s.canvasesDir, "remnant"), versions, "remnant", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.canvasData.Bind("remnant", canvasdata.Bucket{Scope: canvasdata.Shared}).Set("s", []byte(`"old"`), canvasdata.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(canvas.Dir(f.s.canvasesDir, "remnant")); err != nil {
		t.Fatal(err)
	}
	// An ownerless record that still carries an old share and provenance.
	if err := os.WriteFile(filepath.Join(f.s.metaDir, "remnant.json"),
		[]byte(`{"title":"Old title","previous_owner":"carol@example.com","grants":[{"kind":"everyone"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "bob creates the id", f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"remnant"}`), 403)
	mustStatus(t, "bob deletes the id", f.granteeToken.do(t, f.s, http.MethodDelete, "/api/canvases/remnant", ""), 403)
	if got := snapshotsOf(t, versions, "remnant"); len(got) != 1 {
		t.Fatalf("a refused write touched the remnant's snapshots: %+v", got)
	}
	mustStatus(t, "the admin deletes the id", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/remnant", ""), 204)
	mustStatus(t, "bob creates the id", f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"remnant"}`), 201)
	if got := snapshotsOf(t, versions, "remnant"); len(got) != 0 {
		t.Errorf("the new canvas inherited the remnant's snapshots: %+v", got)
	}
	if _, ok, _ := f.s.canvasData.Bind("remnant", canvasdata.Bucket{Scope: canvasdata.Shared}).Get("s"); ok {
		t.Error("the new canvas inherited the remnant's stored data")
	}
	info, err := canvas.Get(f.s.canvasesDir, f.s.metaDir, "remnant")
	if err != nil {
		t.Fatal(err)
	}
	if info.Owner.Address != "bob@example.com" || len(info.Grants) != 0 || !info.PreviousOwner.IsZero() || info.Title == "Old title" {
		t.Errorf("new canvas = owner %+v, grants %+v, previous owner %+v, title %q; want bob's, with nothing of the remnant's record",
			info.Owner, info.Grants, info.PreviousOwner, info.Title)
	}
}

// TestHubFailedAdminDeleteStaysTheAdmins pins that a legacy admin-owned canvas
// (no owner recorded) whose delete failed after marking its record stays the
// admin's: no other writer may delete what is left or create over it, and the
// admin's retry finishes the delete.
func TestHubFailedAdminDeleteStaysTheAdmins(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	if _, err := canvas.Create(f.s.canvasesDir, f.s.metaDir, "adm", "", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	if err := canvas.AddGrant(f.s.metaDir, "adm", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Create(canvas.Dir(f.s.canvasesDir, "adm"), versions, "adm", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.canvasData.Bind("adm", canvasdata.Bucket{Scope: canvasdata.Shared}).Set("s", []byte(`1`), canvasdata.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(f.s.metaDir, canvasdata.DirName)
	if err := os.Chmod(filepath.Join(dataDir, "adm.json"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dataDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dataDir, 0o700) })
	mustStatus(t, "the admin's delete with unremovable data", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 500)
	if err := os.Chmod(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if deleting, _ := canvas.Deleting(f.s.metaDir, "adm"); !deleting || canvas.Exists(f.s.canvasesDir, "adm") {
		t.Fatalf("after the failed delete: deleting %v, directory present %v; want a marked record and no directory", deleting, canvas.Exists(f.s.canvasesDir, "adm"))
	}

	mustStatus(t, "bob's delete", f.granteeToken.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 403)
	mustStatus(t, "bob's create", f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"adm"}`), 403)
	if !f.s.canvasData.Holds("adm") {
		t.Fatal("a refused write cleared the stored data")
	}
	mustStatus(t, "the admin's retry", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 204)
	if rec, _ := canvas.HasRecord(f.s.metaDir, "adm"); rec || f.s.canvasData.Holds("adm") {
		t.Errorf("after the admin's retry: record %v, stored data %v; want neither", rec, f.s.canvasData.Holds("adm"))
	}
}

// TestHubUnreadableCanvasKeepsItsHistory pins that only a canvas directory
// stat reports absent counts as gone: one that cannot be inspected may be a
// live canvas, so neither a delete nor a create clears its history or data.
func TestHubUnreadableCanvasKeepsItsHistory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	if _, err := canvas.Create(f.s.canvasesDir, f.s.metaDir, "adm", "", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"other", "adm"} {
		if _, err := snapshot.Create(canvas.Dir(f.s.canvasesDir, id), versions, id, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.canvasData.Bind(id, canvasdata.Bucket{Scope: canvasdata.Shared}).Set("s", []byte(`1`), canvasdata.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(f.s.canvasesDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.s.canvasesDir, 0o755) })
	list := f.owner.do(t, f.s, http.MethodGet, "/api/canvases/other/snapshots", "")
	del := f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", "")
	create := f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"adm"}`)
	if err := os.Chmod(f.s.canvasesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "snapshot list of an uninspectable canvas", list, 500)
	mustStatus(t, "delete of an uninspectable canvas", del, 500)
	mustStatus(t, "create over an uninspectable canvas", create, 403)
	for _, id := range []string{"other", "adm"} {
		if !canvas.Exists(f.s.canvasesDir, id) {
			t.Errorf("%s: the canvas is gone", id)
		}
		if got := snapshotsOf(t, versions, id); len(got) != 1 {
			t.Errorf("%s: snapshots = %+v, want the one it had", id, got)
		}
		if _, ok, _ := f.s.canvasData.Bind(id, canvasdata.Bucket{Scope: canvasdata.Shared}).Get("s"); !ok {
			t.Errorf("%s: the stored data is gone", id)
		}
	}
}

// TestHubDeleteLeavesNonCanvasEntries pins that a hub DELETE of an id under
// which something other than a directory sits is a 404 that deletes nothing:
// it is not a canvas.
func TestHubDeleteLeavesNonCanvasEntries(t *testing.T) {
	f := newStorageFixture(t)
	p := canvas.Dir(f.s.canvasesDir, "stray")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "delete a non-directory", f.granteeToken.do(t, f.s, http.MethodDelete, "/api/canvases/stray", ""), 404)
	if _, err := os.Stat(p); err != nil {
		t.Errorf("the non-directory entry was removed: %v", err)
	}
}

// TestHubCreateAfterFailedDeleteStartsFresh covers an owner who creates under
// the id of their canvas whose delete failed partway. The failed delete drops
// the canvas's shares at once; the create then finishes the wipe, so the new
// canvas carries none of the old grants, data, snapshots or title. Anyone else
// is still refused.
func TestHubCreateAfterFailedDeleteStartsFresh(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	if err := canvas.AddGrant(f.s.metaDir, "other", canvas.Grant{Kind: canvas.GrantUser, Target: "dave@example.com"}); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "snapshot", f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases/other/snapshots", ""), 201)
	mustStatus(t, "seed", f.owner.do(t, f.s, http.MethodPut, "/api/canvases/other/data/shared/k", `1`), 204)
	dataDir := filepath.Join(f.s.metaDir, canvasdata.DirName)
	if err := os.Chmod(filepath.Join(dataDir, "other.json"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dataDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dataDir, 0o700) })
	mustStatus(t, "delete with unremovable data", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 500)
	if err := os.Chmod(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	owner, grants, err := canvas.LoadOwnerGrants(f.s.metaDir, "other")
	if err != nil {
		t.Fatal(err)
	}
	if owner.Address != "alice@example.com" || len(grants) != 0 {
		t.Fatalf("after the failed delete: owner %+v, grants %+v; want alice's, with no grants", owner, grants)
	}
	mustStatus(t, "someone else's create", f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"other"}`), 403)

	mustStatus(t, "the owner's create", f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"other"}`), 201)
	info, err := canvas.Get(f.s.canvasesDir, f.s.metaDir, "other")
	if err != nil {
		t.Fatal(err)
	}
	if info.Owner.Address != "alice@example.com" || len(info.Grants) != 0 || !info.PreviousOwner.IsZero() {
		t.Errorf("new canvas: owner %+v, grants %+v, previous owner %+v; want alice's and nothing else", info.Owner, info.Grants, info.PreviousOwner)
	}
	if f.s.canvasData.Holds("other") {
		t.Error("the new canvas inherited the old stored data")
	}
	if got := snapshotsOf(t, versions, "other"); len(got) != 0 {
		t.Errorf("the new canvas inherited the old snapshots: %+v", got)
	}
	if deleting, _ := canvas.Deleting(f.s.metaDir, "other"); deleting {
		t.Error("the new canvas is still marked as deleting")
	}
}

// TestHubPartialDeleteLeavesNoLiveCanvas pins that a delete whose file
// removal fails partway never leaves the canvas live and half removed: its
// directory is moved aside before the record is marked, so the canvas is gone
// with its shares, the 500 says the files are left, and the owner's retry
// removes them.
func TestHubPartialDeleteLeavesNoLiveCanvas(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	if err := canvas.AddGrant(f.s.metaDir, "other", canvas.Grant{Kind: canvas.GrantUser, Target: "dave@example.com"}); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(canvas.Dir(f.s.canvasesDir, "other"), "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	unlock := func() {
		dirs, _ := filepath.Glob(filepath.Join(f.s.canvasesDir, ".deleted-other.*", "locked"))
		for _, d := range append(dirs, locked) {
			_ = os.Chmod(d, 0o700)
		}
	}
	t.Cleanup(unlock)
	rec := f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", "")
	mustStatus(t, "delete with an unremovable file", rec, 500)
	if !strings.Contains(rec.Body.String(), "files could not be removed") {
		t.Errorf("500 body = %q, want it to say the files are left", rec.Body.String())
	}
	if canvas.Exists(f.s.canvasesDir, "other") {
		t.Error("a delete that failed partway left the canvas live")
	}
	if deleting, err := canvas.Deleting(f.s.metaDir, "other"); err != nil || !deleting {
		t.Errorf("Deleting = %v, %v; want the record marked", deleting, err)
	}
	if _, grants, _ := canvas.LoadOwnerGrants(f.s.metaDir, "other"); len(grants) != 0 {
		t.Errorf("grants = %+v, want them dropped", grants)
	}
	if has, _ := canvas.HasTombstone(f.s.canvasesDir, "other"); !has {
		t.Fatal("no moved-aside files left; the test needs them")
	}
	unlock()
	mustStatus(t, "the owner's retry", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 204)
	if has, _ := canvas.HasTombstone(f.s.canvasesDir, "other"); has {
		t.Error("the retry left the moved-aside files")
	}
	if rec, _ := canvas.HasRecord(f.s.metaDir, "other"); rec {
		t.Error("the retry left the record")
	}
}

// lockedFile puts a file in canvas id that cannot be removed until the
// returned function is called, so removing the canvas's files fails partway.
func lockedFile(t *testing.T, canvasesDir, id string) (unlock func()) {
	t.Helper()
	locked := filepath.Join(canvas.Dir(canvasesDir, id), "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	unlock = func() {
		dirs, _ := filepath.Glob(filepath.Join(canvasesDir, ".deleted-"+id+".*", "locked"))
		for _, d := range append(dirs, locked) {
			_ = os.Chmod(d, 0o700)
		}
	}
	t.Cleanup(unlock)
	return unlock
}

// TestHubFailedDeleteOfARecordlessCanvasStaysTheAdmins pins that an admin's
// canvas with no metadata record keeps the admin-only write check when its
// delete fails after the files were moved aside: the mark writes a record
// holding only the mark, so no other writer may create over the id (and wipe
// what is left) or delete it, and the admin's retry finishes the delete and
// leaves no record.
func TestHubFailedDeleteOfARecordlessCanvasStaysTheAdmins(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	if _, err := canvas.Create(f.s.canvasesDir, f.s.metaDir, "adm", "", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	if rec, _ := canvas.HasRecord(f.s.metaDir, "adm"); rec {
		t.Fatal("the test needs a canvas with no record")
	}
	if _, err := snapshot.Create(canvas.Dir(f.s.canvasesDir, "adm"), versions, "adm", ""); err != nil {
		t.Fatal(err)
	}
	unlock := lockedFile(t, f.s.canvasesDir, "adm")
	mustStatus(t, "delete with an unremovable file", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 500)
	if deleting, err := canvas.Deleting(f.s.metaDir, "adm"); err != nil || !deleting {
		t.Fatalf("Deleting = %v, %v; want a record holding the mark", deleting, err)
	}
	if owner, _, _ := canvas.LoadOwnerGrants(f.s.metaDir, "adm"); owner.Address != "" {
		t.Fatalf("owner = %+v, want none recorded (the admin's)", owner)
	}
	mustStatus(t, "bob's create", f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"adm"}`), 403)
	mustStatus(t, "bob's delete", f.granteeToken.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 403)
	if got := snapshotsOf(t, versions, "adm"); len(got) != 0 {
		t.Errorf("snapshots = %+v; the failed delete should have removed them", got)
	}
	unlock()
	mustStatus(t, "the admin's retry", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 204)
	if has, _ := canvas.HasTombstone(f.s.canvasesDir, "adm"); has {
		t.Error("the retry left the moved-aside files")
	}
	if rec, _ := canvas.HasRecord(f.s.metaDir, "adm"); rec {
		t.Error("the retry left a record")
	}
	mustStatus(t, "delete with nothing left", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 404)
}

// TestHubUnmarkedRecordlessCanvasStaysTheAdmins pins the same for a delete
// that could neither mark the record nor move the files back: with no record
// at all, the files moved aside still keep the id the admin's until the
// admin's retry finishes the delete.
func TestHubUnmarkedRecordlessCanvasStaysTheAdmins(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	if _, err := canvas.Create(f.s.canvasesDir, f.s.metaDir, "adm", "", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.canvasData.Bind("adm", canvasdata.Bucket{Scope: canvasdata.Shared}).Set("s", []byte(`1`), canvasdata.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	orig := moveCanvasBack
	moveCanvasBack = func(string, string) error { return os.ErrPermission }
	t.Cleanup(func() { moveCanvasBack = orig })
	if err := os.Chmod(f.s.metaDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.s.metaDir, 0o700) })
	mustStatus(t, "delete that can neither mark nor move back", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 500)
	if err := os.Chmod(f.s.metaDir, 0o700); err != nil {
		t.Fatal(err)
	}
	moveCanvasBack = orig
	if rec, _ := canvas.HasRecord(f.s.metaDir, "adm"); rec {
		t.Fatal("the test needs the id left with no record")
	}
	if has, _ := canvas.HasTombstone(f.s.canvasesDir, "adm"); !has {
		t.Fatal("the test needs the files left moved aside")
	}
	mustStatus(t, "bob's create", f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"adm"}`), 403)
	mustStatus(t, "bob's delete", f.granteeToken.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 403)
	if !f.s.canvasData.Holds("adm") {
		t.Fatal("a refused write cleared the admin's stored data")
	}
	mustStatus(t, "the admin's retry", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 204)
	if has, _ := canvas.HasTombstone(f.s.canvasesDir, "adm"); has {
		t.Error("the retry left the moved-aside files")
	}
	if rec, _ := canvas.HasRecord(f.s.metaDir, "adm"); rec || f.s.canvasData.Holds("adm") {
		t.Errorf("after the retry: record %v, stored data %v; want neither", rec, f.s.canvasData.Holds("adm"))
	}
}

// TestHubCreateClearsMovedAsideFiles pins that the owner's create after a
// delete that could not remove the moved-aside files removes them with the
// rest of what the delete left.
func TestHubCreateClearsMovedAsideFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	unlock := lockedFile(t, f.s.canvasesDir, "other")
	mustStatus(t, "delete with an unremovable file", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 500)
	unlock()
	mustStatus(t, "the owner's create", f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"other"}`), 201)
	if has, _ := canvas.HasTombstone(f.s.canvasesDir, "other"); has {
		t.Error("the create left the moved-aside files of the deleted canvas")
	}
}

// TestHubDeleteFinishesItsDeletedHistory pins that a deleted history the
// delete could not finish removing fails the delete, and that a retry with
// nothing else left -- no record, no snapshots, no stored data -- still
// finishes removing it rather than answering 404.
func TestHubDeleteFinishesItsDeletedHistory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	if _, err := canvas.Create(f.s.canvasesDir, f.s.metaDir, "adm", "", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	if rec, _ := canvas.HasRecord(f.s.metaDir, "adm"); rec {
		t.Fatal("the test needs a canvas with no record")
	}
	if _, err := snapshot.Create(canvas.Dir(f.s.canvasesDir, "adm"), versions, "adm", ""); err != nil {
		t.Fatal(err)
	}
	// The history can be moved aside, but nothing inside it removed.
	history := snapshot.Dir(versions, "adm")
	if err := os.Chmod(history, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tombs, _ := filepath.Glob(filepath.Join(versions, ".deleted-*"))
		for _, d := range append(tombs, history) {
			_ = os.Chmod(d, 0o700)
		}
	})
	rec := f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/adm", "")
	mustStatus(t, "delete with an unremovable history", rec, 500)
	if !strings.Contains(rec.Body.String(), "snapshots could not be removed") {
		t.Errorf("500 body = %q, want it to say the snapshots are left", rec.Body.String())
	}
	if has, _ := snapshot.HasTombstone(versions, "adm"); !has {
		t.Fatal("no deleted history left behind; the test needs one")
	}
	mustStatus(t, "retry with the history still unremovable", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 500)
	tombs, _ := filepath.Glob(filepath.Join(versions, ".deleted-adm.*"))
	for _, d := range tombs {
		if err := os.Chmod(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mustStatus(t, "retry", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 204)
	if has, _ := snapshot.HasTombstone(versions, "adm"); has {
		t.Error("the retry left the deleted history on disk")
	}
	mustStatus(t, "delete with nothing left", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 404)
}

// TestHubCopyOntoStrandedCanvasDropsItsData pins that a copy from another
// owner's canvas onto a stranded canvas drops the stored data its viewers gave
// the old content, as an overwrite from another owner's canvas does, and keeps
// the stranded canvas's owner.
func TestHubCopyOntoStrandedCanvasDropsItsData(t *testing.T) {
	s, ts := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "bobs", "bob@example.com")
	ownedCanvas(t, s, "stranded", "alice@example.com")
	if _, err := s.canvasData.Bind("stranded", canvasdata.Bucket{Scope: canvasdata.Shared}).Set("s", []byte(`"alice's"`), canvasdata.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(canvas.Dir(s.canvasesDir, "stranded")); err != nil {
		t.Fatal(err)
	}
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases/bobs/copy", hubToken, []byte(`{"to":"stranded"}`))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin copy over a stranded canvas = %d, want 200", resp.StatusCode)
	}
	if s.canvasData.Holds("stranded") {
		t.Error("bob's content landed on the stranded canvas with its old stored data")
	}
	if owner, _, _ := canvas.LoadOwnerGrants(s.metaDir, "stranded"); owner.Address != "alice@example.com" {
		t.Errorf("owner after the copy = %q, want alice's", owner)
	}
}

// TestHubFailedCopyKeepsLeftovers pins that a copy onto an id with leftovers
// under it clears them only once the copy is ready to land: one that fails
// before that (here, a source over the entry limit) leaves them as they were.
func TestHubFailedCopyKeepsLeftovers(t *testing.T) {
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	for i := range maxPushEntries + 1 {
		if err := os.Mkdir(filepath.Join(canvas.Dir(f.s.canvasesDir, "notes"), fmt.Sprintf("d%d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	leaveSnapshot(t, versions, "fresh")
	if _, err := f.s.canvasData.Bind("fresh", canvasdata.Bucket{Scope: canvasdata.Shared}).Set("s", []byte(`1`), canvasdata.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "oversized copy", f.owner.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"fresh"}`), 413)
	if got := snapshotsOf(t, versions, "fresh"); len(got) != 1 {
		t.Errorf("a failed copy removed the snapshots left under the id: %+v", got)
	}
	if !f.s.canvasData.Holds("fresh") {
		t.Error("a failed copy removed the stored data left under the id")
	}
}

// TestHubAdminRetryRemovesALoneRecord pins that when all a failed delete of a
// legacy admin-owned canvas left is its marked record, no other writer may
// touch it and the admin's retry removes it, rather than answering 404 and
// leaving it for good.
func TestHubAdminRetryRemovesALoneRecord(t *testing.T) {
	f := newStorageFixture(t)
	if _, err := canvas.Create(f.s.canvasesDir, f.s.metaDir, "adm", "", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	if err := canvas.AddGrant(f.s.metaDir, "adm", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	orig := removeRecord
	removeRecord = func(string, string, string) error { return os.ErrPermission }
	t.Cleanup(func() { removeRecord = orig })
	mustStatus(t, "the admin's delete with an unremovable record", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 500)
	removeRecord = orig
	mustStatus(t, "bob's delete", f.granteeToken.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 403)
	mustStatus(t, "the admin's retry", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/adm", ""), 204)
	if rec, _ := canvas.HasRecord(f.s.metaDir, "adm"); rec {
		t.Error("the admin's retry left the record")
	}
}

// TestHubFailedCopyOntoStrandedCanvasKeepsItsData pins that a copy onto a
// stranded canvas whose rename into place fails leaves the canvas's stored
// data as it was: the data goes only once the copy has landed.
func TestHubFailedCopyOntoStrandedCanvasKeepsItsData(t *testing.T) {
	s, ts := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "bobs", "bob@example.com")
	ownedCanvas(t, s, "stranded", "alice@example.com")
	if _, err := s.canvasData.Bind("stranded", canvasdata.Bucket{Scope: canvasdata.Shared}).Set("s", []byte(`"alice's"`), canvasdata.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(canvas.Dir(s.canvasesDir, "stranded")); err != nil {
		t.Fatal(err)
	}
	orig := renameStagedSwap
	renameStagedSwap = func(_, _ string) error {
		return &os.LinkError{Op: "rename", Old: "/srv/hub/staging", New: "/srv/hub/canvases/stranded", Err: os.ErrPermission}
	}
	t.Cleanup(func() { renameStagedSwap = orig })
	resp := hubDo(t, http.MethodPost, ts.URL+"/api/canvases/bobs/copy", hubToken, []byte(`{"to":"stranded"}`))
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("copy with a failing rename = %d, want 500", resp.StatusCode)
	}
	if strings.Contains(string(body), "/srv/hub") {
		t.Errorf("500 body = %q, want no server path in it", body)
	}
	if !s.canvasData.Holds("stranded") {
		t.Error("a copy that never landed removed the stranded canvas's stored data")
	}
	if canvas.Exists(s.canvasesDir, "stranded") {
		t.Error("a copy that never landed left a canvas directory")
	}
	if owner, _, _ := canvas.LoadOwnerGrants(s.metaDir, "stranded"); owner.Address != "alice@example.com" {
		t.Errorf("owner after the failed copy = %q, want alice's", owner)
	}
}

// TestWriteCheckFailsOnAnUninspectableCanvas pins that the write check takes
// only a canvas directory stat reports absent for missing: one that cannot be
// inspected fails the check rather than reading as an id anyone may write.
func TestWriteCheckFailsOnAnUninspectableCanvas(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	if _, err := canvas.Create(f.s.canvasesDir, f.s.metaDir, "adm", "", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.s.canvasesDir, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.s.canvasesDir, 0o700) })
	ok, err := f.s.canIfExists("adm", identity.Manage, identity.Claims{Subject: "sub-bob", Email: "bob@example.com"})
	if ok || err == nil {
		t.Errorf("canIfExists on an uninspectable canvas = %v, %v; want false and an error", ok, err)
	}
}

// TestOverwriteCopyKeepsEveryCopyOnADoubleFault pins that an overwrite copy
// whose swap fails and whose old canvas then cannot be moved back deletes
// nothing that survives: the old canvas's precopy snapshot and the staged copy
// are both kept, and the 500 carries no server path.
func TestOverwriteCopyKeepsEveryCopyOnADoubleFault(t *testing.T) {
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	orig := renameStagedSwap
	renameStagedSwap = func(_, dst string) error {
		// Something now sits where the old canvas would be moved back.
		if err := os.MkdirAll(filepath.Join(dst, "blocker"), 0o755); err != nil {
			t.Error(err)
		}
		return &os.LinkError{Op: "rename", Old: "/srv/hub/staging", New: "/srv/hub/canvases/other", Err: os.ErrPermission}
	}
	t.Cleanup(func() { renameStagedSwap = orig })
	rec := f.owner.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"other","overwrite":true}`)
	mustStatus(t, "overwrite copy with a failed swap and rollback", rec, 500)
	if strings.Contains(rec.Body.String(), "/srv/hub") {
		t.Errorf("500 body = %q, want no server path in it", rec.Body.String())
	}
	if got := snapshotsOf(t, versions, "other"); len(got) != 1 {
		t.Errorf("snapshots of the overwritten canvas = %+v, want its precopy snapshot kept", got)
	}
	staged, _ := filepath.Glob(filepath.Join(f.s.cfg.Dir, "push-staging", "other-copy-*"))
	var copies int
	for _, d := range staged {
		if !strings.Contains(filepath.Base(d), "-copy-old-") {
			copies++
		}
	}
	if copies != 1 {
		t.Errorf("staged copies left = %d (%v), want the copy kept", copies, staged)
	}
	if has, _ := canvas.HasTombstone(f.s.canvasesDir, "other"); !has {
		t.Error("the old canvas was not kept moved aside")
	}
}

// TestHubDeleteMoveBackFailure covers a delete that cannot mark the record
// after moving the canvas aside. The move back is tried twice: one failure is
// recovered from and changes nothing. When both fail, the 500 says the files
// were moved aside, the record keeps its owner and shares unmarked, and the
// owner's retry finishes the delete.
func TestHubDeleteMoveBackFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	orig := moveCanvasBack
	t.Cleanup(func() { moveCanvasBack = orig })
	failing := func(times int) func(string, string) error {
		return func(from, to string) error {
			if times > 0 {
				times--
				return &os.LinkError{Op: "rename", Old: from, New: to, Err: os.ErrPermission}
			}
			return orig(from, to)
		}
	}
	setup := func(t *testing.T) storageFixture {
		t.Helper()
		f := newStorageFixture(t)
		if err := canvas.AddGrant(f.s.metaDir, "other", canvas.Grant{Kind: canvas.GrantUser, Target: "dave@example.com"}); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(f.s.metaDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(f.s.metaDir, 0o700) })
		return f
	}

	t.Run("one failure", func(t *testing.T) {
		f := setup(t)
		moveCanvasBack = failing(1)
		mustStatus(t, "delete", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 500)
		if !canvas.Exists(f.s.canvasesDir, "other") {
			t.Error("the second try did not move the canvas back")
		}
		if has, _ := canvas.HasTombstone(f.s.canvasesDir, "other"); has {
			t.Error("a tombstone is left after the canvas was moved back")
		}
	})

	t.Run("two failures", func(t *testing.T) {
		f := setup(t)
		moveCanvasBack = failing(2)
		rec := f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", "")
		mustStatus(t, "delete", rec, 500)
		body := rec.Body.String()
		if !strings.Contains(body, "moved aside") || strings.Contains(body, "other") || strings.Contains(body, f.s.canvasesDir) {
			t.Errorf("500 body = %q, want it to say the files were moved aside, with no id or path", body)
		}
		if err := os.Chmod(f.s.metaDir, 0o700); err != nil {
			t.Fatal(err)
		}
		moveCanvasBack = orig
		if canvas.Exists(f.s.canvasesDir, "other") {
			t.Fatal("the canvas is in place; the test needs it moved aside")
		}
		if has, _ := canvas.HasTombstone(f.s.canvasesDir, "other"); !has {
			t.Fatal("no tombstone; the test needs the files moved aside")
		}
		owner, grants, err := canvas.LoadOwnerGrants(f.s.metaDir, "other")
		if err != nil {
			t.Fatal(err)
		}
		if deleting, _ := canvas.Deleting(f.s.metaDir, "other"); deleting || owner.Address != "alice@example.com" || len(grants) != 1 {
			t.Fatalf("record: deleting %v, owner %+v, grants %+v; want alice's, unmarked, with its share", deleting, owner, grants)
		}
		mustStatus(t, "someone else's retry", f.granteeToken.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 403)
		mustStatus(t, "the owner's retry", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 204)
		if has, _ := canvas.HasTombstone(f.s.canvasesDir, "other"); has {
			t.Error("the retry left the moved-aside files")
		}
		if rec, _ := canvas.HasRecord(f.s.metaDir, "other"); rec {
			t.Error("the retry left the record")
		}
	})
}

// TestStoredDataFailuresLogNoPath pins that a failed purge (an overwrite
// copy) and a failed clear of data left under a new id (a create) are logged
// by their cause only: no server path and no canvas id.
func TestStoredDataFailuresLogNoPath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	mustStatus(t, "seed", f.owner.do(t, f.s, http.MethodPut, "/api/canvases/other/data/shared/k", `1`), 204)
	if _, err := f.s.canvasData.Bind("fresh", canvasdata.Bucket{Scope: canvasdata.Shared}).Set("s", []byte(`1`), canvasdata.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(f.s.metaDir, canvasdata.DirName)
	if err := os.Chmod(filepath.Join(dataDir, "other.json"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dataDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dataDir, 0o700) })
	var out bytes.Buffer
	logging.SetOutput(&out)
	t.Cleanup(func() { logging.SetOutput(nil) })
	mustStatus(t, "overwrite copy with unremovable data", f.owner.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"other","overwrite":true}`), 500)
	mustStatus(t, "create over unclearable data", f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"fresh"}`), 500)
	logged := out.String()
	if !strings.Contains(logged, "purging stored data") || !strings.Contains(logged, "clearing stored data") {
		t.Fatalf("log = %q, want both failures logged", logged)
	}
	for _, leak := range []string{f.s.metaDir, "other.json", "fresh"} {
		if strings.Contains(logged, leak) {
			t.Errorf("log carries %q: %q", leak, logged)
		}
	}
}

// failRenames makes the staged swap and every move back of a canvas set aside
// fail until the returned function is called.
func failRenames(t *testing.T) (restore func()) {
	t.Helper()
	origSwap, origBack := renameStagedSwap, moveCanvasBack
	fail := func(from, to string) error {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: os.ErrPermission}
	}
	renameStagedSwap, moveCanvasBack = fail, fail
	restore = func() { renameStagedSwap, moveCanvasBack = origSwap, origBack }
	t.Cleanup(restore)
	return restore
}

// recordlessCanvas makes canvas id with no metadata record (an admin's
// legacy canvas) holding index.html = content, a snapshot and stored data.
func recordlessCanvas(t *testing.T, f storageFixture, id, content string) {
	t.Helper()
	if _, err := canvas.Create(f.s.canvasesDir, f.s.metaDir, id, "", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canvas.Dir(f.s.canvasesDir, id), "index.html"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec, _ := canvas.HasRecord(f.s.metaDir, id); rec {
		t.Fatal("the test needs a canvas with no record")
	}
	if _, err := snapshot.Create(canvas.Dir(f.s.canvasesDir, id), f.s.cfg.VersionsDir(), id, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.canvasData.Bind(id, canvasdata.Bucket{Scope: canvasdata.Shared}).Set("s", []byte(`1`), canvasdata.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
}

// TestHubFailedSwapKeepsARecordlessCanvasTheAdmins pins that a push or an
// overwrite copy that can neither land nor move the old canvas back leaves it
// moved aside beside the live canvases, where it keeps a canvas with no
// record the admin's: nobody else may create over the id (and wipe its
// history and data). The admin's next push puts it back and lands, and no
// moved-aside copy is left once it has.
func TestHubFailedSwapKeepsARecordlessCanvasTheAdmins(t *testing.T) {
	tarBody := func(content string) string {
		return string(buildTar(t, []tarEntry{regFile("index.html", content)}))
	}
	swaps := map[string]func(f storageFixture) *httptest.ResponseRecorder{
		"push": func(f storageFixture) *httptest.ResponseRecorder {
			return f.admin.do(t, f.s, http.MethodPost, "/api/push/adm", tarBody("new"))
		},
		"overwrite copy": func(f storageFixture) *httptest.ResponseRecorder {
			return f.admin.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"adm","overwrite":true}`)
		},
	}
	for name, swap := range swaps {
		t.Run(name, func(t *testing.T) {
			f := newStorageFixture(t)
			versions := f.s.cfg.VersionsDir()
			recordlessCanvas(t, f, "adm", "v1")
			restore := failRenames(t)
			rec := swap(f)
			restore()
			mustStatus(t, name+" whose swap and rollback fail", rec, 500)
			if body := rec.Body.String(); strings.Contains(body, f.s.cfg.Dir) || (name == "push" && !strings.Contains(body, "kept aside")) {
				t.Errorf("500 body = %q, want no server path, and a push to say the old canvas is kept aside", body)
			}
			if canvas.Exists(f.s.canvasesDir, "adm") {
				t.Fatal("the canvas is in place; the test needs it left moved aside")
			}
			if has, _ := canvas.HasTombstone(f.s.canvasesDir, "adm"); !has {
				t.Fatal("the old canvas was not kept beside the live canvases")
			}
			mustStatus(t, "bob's create", f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"adm"}`), 403)
			mustStatus(t, "bob's push", f.granteeToken.do(t, f.s, http.MethodPost, "/api/push/adm", tarBody("bob's")), 403)
			if len(snapshotsOf(t, versions, "adm")) == 0 || !f.s.canvasData.Holds("adm") {
				t.Fatal("a refused write cleared the admin's history or stored data")
			}
			mustStatus(t, "the admin's next push", f.admin.do(t, f.s, http.MethodPost, "/api/push/adm", tarBody("v2")), 200)
			if got, ok := canvasFileContent(t, f.s, "adm"); !ok || got != "v2" {
				t.Errorf("canvas = %q, %v; want the admin's push in place", got, ok)
			}
			if has, _ := canvas.HasTombstone(f.s.canvasesDir, "adm"); has {
				t.Error("the push left a moved-aside copy")
			}
			if len(snapshotsOf(t, versions, "adm")) == 0 {
				t.Error("putting the canvas back lost its history")
			}
		})
	}
}

// TestHubSwapRemovesItsMovedAsideCopy pins that a push that lands removes the
// copy of the old canvas it moved aside.
func TestHubSwapRemovesItsMovedAsideCopy(t *testing.T) {
	s, ts := newHubTestServer(t, []string{"127.0.0.0/8", "::1/128"}, "")
	for _, v := range []string{"v1", "v2", "v3"} {
		if code, body := pushTar(t, ts, "report", v, ""); code != http.StatusOK {
			t.Fatalf("push %s = %d: %s", v, code, body)
		}
	}
	if has, _ := canvas.HasTombstone(s.canvasesDir, "report"); has {
		t.Error("a push that landed left the old canvas moved aside")
	}
}

// TestHubCreatePutsBackAnInterruptedChange pins how a create treats a canvas
// a swap moved aside and never put back (here, as a hub stopped between the
// renames leaves it): the record is not marked as deleting, so no delete took
// effect, and the owner's create puts the canvas back and answers 409 rather
// than creating an empty canvas over it. Nobody else gets that far, and a put
// back that fails leaves the copy where it was.
func TestHubCreatePutsBackAnInterruptedChange(t *testing.T) {
	f := newStorageFixture(t)
	if err := os.WriteFile(filepath.Join(canvas.Dir(f.s.canvasesDir, "other"), "index.html"), []byte("alice's"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := canvas.MoveAside(f.s.canvasesDir, "other"); err != nil {
		t.Fatal(err)
	}
	create := `{"id":"other"}`
	mustStatus(t, "bob's create", f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", create), 403)

	orig := moveCanvasBack
	moveCanvasBack = func(from, to string) error {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: os.ErrPermission}
	}
	rec := f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases", create)
	moveCanvasBack = orig
	mustStatus(t, "the owner's create when the canvas cannot be put back", rec, 500)
	if has, _ := canvas.HasTombstone(f.s.canvasesDir, "other"); !has || canvas.Exists(f.s.canvasesDir, "other") {
		t.Fatal("a failed put back did not leave the canvas moved aside")
	}

	mustStatus(t, "the owner's create", f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases", create), 409)
	if got, ok := canvasFileContent(t, f.s, "other"); !ok || got != "alice's" {
		t.Errorf("canvas = %q, %v; want alice's put back", got, ok)
	}
	if has, _ := canvas.HasTombstone(f.s.canvasesDir, "other"); has {
		t.Error("the put back left a copy moved aside")
	}
	if owner, grants, _ := canvas.LoadOwnerGrants(f.s.metaDir, "other"); owner.Address != "alice@example.com" || len(grants) != 0 {
		t.Errorf("record = %+v, %+v; want alice's, unchanged", owner, grants)
	}
	mustStatus(t, "the owner's retry", f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases", create), 201)
	if got, _ := canvasFileContent(t, f.s, "other"); got != "alice's" {
		t.Errorf("after the retry the canvas = %q, want alice's kept", got)
	}
}

// TestHubLeftoversRetryIsNotTheAdmins pins that a delete of an id with
// neither a canvas nor a record -- only a history left behind -- writes no
// record when it fails partway: the id stays anyone's, so the caller's own
// retry finishes it rather than being refused as if it were the admin's.
func TestHubLeftoversRetryIsNotTheAdmins(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	leaveSnapshot(t, versions, "fresh")
	history := snapshot.Dir(versions, "fresh")
	if err := os.Chmod(history, 0o500); err != nil {
		t.Fatal(err)
	}
	unlock := func() {
		tombs, _ := filepath.Glob(filepath.Join(versions, ".deleted-*"))
		for _, d := range append(tombs, history) {
			_ = os.Chmod(d, 0o700)
		}
	}
	t.Cleanup(unlock)
	mustStatus(t, "bob's delete of the leftovers", f.granteeToken.do(t, f.s, http.MethodDelete, "/api/canvases/fresh", ""), 500)
	if rec, _ := canvas.HasRecord(f.s.metaDir, "fresh"); rec {
		t.Fatal("the failed delete wrote a record for an id that had none")
	}
	unlock()
	mustStatus(t, "bob's retry", f.granteeToken.do(t, f.s, http.MethodDelete, "/api/canvases/fresh", ""), 204)
	if has, _ := snapshot.HasTombstone(versions, "fresh"); has {
		t.Error("the retry left the deleted history")
	}
}

// TestHubDeleteRetryMarksTheRecord pins that a delete whose directory is
// already gone still marks the record it finds, dropping its shares, when it
// then fails partway: the canvas's files sit moved aside by an earlier
// attempt that could neither mark the record nor move them back.
func TestHubDeleteRetryMarksTheRecord(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	versions := f.s.cfg.VersionsDir()
	if err := canvas.AddGrant(f.s.metaDir, "other", canvas.Grant{Kind: canvas.GrantUser, Target: "dave@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Create(canvas.Dir(f.s.canvasesDir, "other"), versions, "other", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := canvas.MoveAside(f.s.canvasesDir, "other"); err != nil {
		t.Fatal(err)
	}
	history := snapshot.Dir(versions, "other")
	if err := os.Chmod(history, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tombs, _ := filepath.Glob(filepath.Join(versions, ".deleted-*"))
		for _, d := range append(tombs, history) {
			_ = os.Chmod(d, 0o700)
		}
	})
	mustStatus(t, "the owner's retry with an unremovable history", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 500)
	if deleting, err := canvas.Deleting(f.s.metaDir, "other"); err != nil || !deleting {
		t.Errorf("Deleting = %v, %v; want the record marked", deleting, err)
	}
	if _, grants, _ := canvas.LoadOwnerGrants(f.s.metaDir, "other"); len(grants) != 0 {
		t.Errorf("grants = %+v, want them dropped", grants)
	}
}
