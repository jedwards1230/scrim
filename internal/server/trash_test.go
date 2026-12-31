package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/snapshot"
)

const testRetention = 30 * 24 * time.Hour

// newTrashFixture is a storage fixture whose hub keeps deleted canvases, with
// "notes" holding something of everything a canvas can have.
func newTrashFixture(t *testing.T) storageFixture {
	t.Helper()
	f := newStorageFixture(t)
	f.s.trash.retention = testRetention
	fillNotes(t, f)
	return f
}

func fillNotes(t *testing.T, f storageFixture) {
	t.Helper()
	mustStatus(t, "label a version", f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases/notes/snapshots", `{"label":"mine"}`), 201)
	if rec := f.ownerToken.do(t, f.s, http.MethodPut, "/api/canvases/notes/files/deep/page.html", "one"); rec.Code/100 != 2 {
		t.Fatalf("write a file = %d %s", rec.Code, rec.Body)
	}
	mustStatus(t, "shared data", f.ownerToken.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/shared/k", `"ours"`), 204)
	mustStatus(t, "viewer data", f.grantee.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/viewer/k", `"bobs"`), 204)
	mustStatus(t, "localStorage", f.grantee.do(t, f.s, http.MethodPost, saveLocalPath, `["k","v"]`+"\n"), 204)
	startReview(t, f.s, f.owner, "/api/canvases/notes/comments", "a comment")

	auto, err := snapshot.CreateUndo(canvas.Dir(f.s.canvasesDir, "notes"), f.s.cfg.VersionsDir(), "notes", "")
	if err != nil {
		t.Fatal(err)
	}
	version, err := f.s.canvasVersion("notes")
	if err != nil {
		t.Fatal(err)
	}
	saveWriters(f.s.writersPath("notes"), version, writers{"sub-alice"})
	saveWriters(snapshotWritersPath(auto), "v", writers{"sub-alice"})
	record := filepath.Join(f.s.metaDir, "notes.json")
	data, err := os.ReadFile(record) //nolint:gosec // a test's own directory
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	fields["title"], fields["description"], fields["icon"] = "My notes", "What I wrote", "🍋"
	if data, err = json.Marshal(fields); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// wholeOf is everything the hub's directory has of canvas id, by path, besides
// what must not name it any more or changes by design: the record, which is
// compared as a person sees it.
func wholeOf(t *testing.T, s *Server, id string) map[string]string {
	t.Helper()
	whole := map[string]string{}
	for path, data := range hubFilesNaming(t, s, id) {
		whole[strings.ReplaceAll(path, id, "<id>")] = data
	}
	delete(whole, filepath.Join("meta", "<id>.json"))
	info, err := canvas.GetStrict(s.canvasesDir, s.metaDir, id)
	if err != nil {
		t.Fatal(err)
	}
	info.ID, info.Dir, info.ModTime = "", "", time.Time{}
	info.Color = "" // follows the ID
	info.Grants = slices.DeleteFunc(info.Grants, func(g canvas.Grant) bool { return g.Kind == canvas.GrantLink })
	whole["record"] = fmt.Sprintf("%+v", info)
	return whole
}

// hubFilesNaming lists what lies under a path with id in it, outside the trash.
func hubFilesNaming(t *testing.T, s *Server, id string) map[string]string {
	t.Helper()
	found := map[string]string{}
	err := filepath.WalkDir(s.cfg.Dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(s.cfg.Dir, path)
		if rel == trashDirName {
			return filepath.SkipDir
		}
		if !strings.Contains(rel, id) {
			return nil
		}
		if d.IsDir() {
			found[rel+"/"] = ""
			return nil
		}
		data, err := os.ReadFile(path) //nolint:gosec // a test's own directory
		found[rel] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func sameWhole(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	for k := range want {
		if g, ok := got[k]; !ok || g != want[k] {
			t.Errorf("%s: %s = %q (there: %v), want %q", what, k, g, ok, want[k])
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s: %s is new", what, k)
		}
	}
}

func deletedList(t *testing.T, s *Server, c storageCaller) []apiclient.DeletedCanvas {
	t.Helper()
	rec := c.do(t, s, http.MethodGet, deletedPath, "")
	mustStatus(t, c.name+" lists", rec, 200)
	var out []apiclient.DeletedCanvas
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out == nil {
		t.Fatalf("list = %s: %v", rec.Body, err)
	}
	return out
}

func deleteNotes(t *testing.T, s *Server, c storageCaller) apiclient.DeleteResponse {
	t.Helper()
	rec := c.do(t, s, http.MethodDelete, "/api/canvases/notes", "")
	mustStatus(t, c.name+" deletes", rec, 200)
	var out apiclient.DeleteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.DeletedID == "" {
		t.Fatalf("delete = %s: %v", rec.Body, err)
	}
	return out
}

func restoreItem(t *testing.T, s *Server, c storageCaller, item, body string, want int) {
	t.Helper()
	mustStatus(t, c.name+" restores", c.do(t, s, http.MethodPost, deletedPath+"/"+item+"/restore", body), want)
}

// restart stands in for the hub starting again over the same directory.
func restart(s *Server) {
	s.trash = openTrash(s.trash.dir, s.trash.retention)
	s.pageTools = openPageTools(s.metaDir)
	s.settleAll()
}

// TestTrashRestoresEverything: what comes back is byte for byte what was
// deleted, at the same address and, on request, at another. A new kind of
// per-canvas file that sideParts doesn't know shows up here as left behind.
func TestTrashRestoresEverything(t *testing.T) {
	for _, target := range []string{"notes", "again"} {
		t.Run(target, func(t *testing.T) {
			f := newTrashFixture(t)
			want := wholeOf(t, f.s, "notes")
			for _, part := range []string{
				"canvases/<id>/deep/page.html", "meta/comments/<id>.json", "meta/content-versions/<id>",
				"meta/content-writers/<id>", "meta/canvas-data/<id>.json", "meta/canvas-data/local/<id>/", "versions/<id>/",
			} {
				if _, ok := want[part]; !ok {
					t.Fatalf("the fixture has no %s, only %v", part, slices.Sorted(maps.Keys(want)))
				}
			}
			before := f.s.writersOf("notes")

			gone := deleteNotes(t, f.s, f.owner)
			if left := hubFilesNaming(t, f.s, "notes"); len(left) != 0 {
				t.Errorf("the delete left %v", slices.Collect(maps.Keys(left)))
			}
			if until := time.Until(gone.RestorableUntil); until < testRetention-time.Minute || until > testRetention {
				t.Errorf("restorable for %v", until)
			}
			restart(f.s)
			restoreItem(t, f.s, f.owner, gone.DeletedID, fmt.Sprintf(`{"id":%q}`, target), 200)
			sameWhole(t, "restored", wholeOf(t, f.s, target), want)
			if entries, _ := os.ReadDir(f.s.trash.dir); len(entries) != 0 || len(deletedList(t, f.s, f.owner)) != 0 {
				t.Errorf("the item is still there: %v", entries)
			}
			if got := f.s.writersOf(target); len(got) == 0 || !slices.Equal(got, before) {
				t.Errorf("written by %v, want %v", got, before)
			}

			// The people it was shared with are, the link isn't.
			mustStatus(t, "bob reads", f.grantee.do(t, f.s, http.MethodGet, "/api/canvases/"+target+"/files", ""), 200)
			mustStatus(t, "the old link", f.link.do(t, f.s, http.MethodGet, "/api/canvases/"+target+"/files", ""), 401)
			info, err := canvas.GetStrict(f.s.canvasesDir, f.s.metaDir, target)
			if err != nil || slices.ContainsFunc(info.Grants, func(g canvas.Grant) bool { return g.Kind == canvas.GrantLink }) || len(info.Grants) != 2 {
				t.Errorf("grants = %+v, %v", info.Grants, err)
			}
			rec := f.grantee.do(t, f.s, http.MethodGet, "/api/canvases/"+target+"/data/viewer/k", "")
			if !strings.Contains(rec.Body.String(), "bobs") {
				t.Errorf("bob's own data = %d %s", rec.Code, rec.Body)
			}
		})
	}
}

// TestTrashDeleteRoutes: every credential that may delete a canvas moves it to
// Recently deleted, and then nobody, its owner and the admin included, is told
// anything but what they are told of an ID that never was.
func TestTrashDeleteRoutes(t *testing.T) {
	probes := []struct{ method, path, body string }{
		{"GET", "/c/%s/", ""}, {"GET", "/c/%s/index.html", ""}, {"GET", "/c/%s/__events", ""},
		{"GET", "/api/canvases/%s/files", ""}, {"GET", "/api/canvases/%s/files/index.html", ""},
		{"PUT", "/api/canvases/%s/data/shared/k", "1"}, {"GET", "/api/canvases/%s/data/shared/k", ""},
		{"GET", "/api/canvases/%s/data/viewer/k", ""}, {"GET", "/api/canvases/%s/snapshots", ""},
		{"GET", "/api/canvases/%s/comments", ""}, {"POST", "/api/canvases/%s/comments", `{"body":"hi"}`},
		{"GET", "/api/canvases/%s/grants", ""}, {"GET", "/api/canvases/%s/capabilities", ""},
		{"DELETE", "/api/canvases/%s", ""}, {"POST", "/api/canvases/%s/copy", `{"to":"copy"}`},
	}
	f := newStorageFixture(t)
	for i, name := range []string{"owner", "token", "actor", "admin"} {
		t.Run(name, func(t *testing.T) {
			f := newTrashFixture(t)
			caller := []storageCaller{f.owner, f.ownerToken, f.ownerActor, f.admin}[i]
			deleteNotes(t, f.s, caller)
			for _, who := range []storageCaller{f.owner, f.ownerToken, f.ownerActor, f.grantee, f.granteeToken, f.groupMember, f.stranger, f.link, f.strangerWithLink, f.anon, f.admin} {
				for _, p := range probes {
					got := who.do(t, f.s, p.method, fmt.Sprintf(p.path, "notes"), p.body)
					want := who.do(t, f.s, p.method, fmt.Sprintf(p.path, "never"), p.body)
					if got.Code != want.Code || strings.ReplaceAll(got.Body.String(), "notes", "never") != want.Body.String() {
						t.Errorf("%s: %s %s = %d %.80s, and for an unknown ID %d %.80s", who.name, p.method, p.path, got.Code, got.Body, want.Code, want.Body)
					}
				}
				for _, list := range []string{"/", "/api/canvases", inboxPath} {
					if rec := who.do(t, f.s, http.MethodGet, list, ""); strings.Contains(rec.Body.String(), "notes") {
						t.Errorf("%s: %s names the deleted canvas", who.name, list)
					}
				}
			}
		})
	}
	// Somebody who may not delete it still can't, and nothing is moved.
	f.s.trash.retention = testRetention
	for _, who := range []storageCaller{f.grantee, f.granteeToken, f.granteeActor, f.stranger, f.link, f.anon, f.forged} {
		if rec := who.do(t, f.s, http.MethodDelete, "/api/canvases/notes", ""); rec.Code != 401 && rec.Code != 403 {
			t.Errorf("%s deletes = %d %s", who.name, rec.Code, rec.Body)
		}
	}
	if !canvas.Exists(f.s.canvasesDir, "notes") || len(f.s.trash.all()) != 0 {
		t.Error("a refused delete moved the canvas")
	}
}

// TestTrashIsItsOwners: nobody else can tell an item from one that never was,
// and an agent can restore one but not remove it for good.
func TestTrashIsItsOwners(t *testing.T) {
	f := newTrashFixture(t)
	// An Editor may change the canvas, but it isn't theirs.
	if err := canvas.AddGrant(f.s.metaDir, "notes", canvas.Grant{Kind: canvas.GrantUser, Target: "carol@example.com", Role: canvas.RoleEditor}); err != nil {
		t.Fatal(err)
	}
	item := deleteNotes(t, f.s, f.owner).DeletedID
	for _, who := range []storageCaller{f.grantee, f.granteeToken, f.granteeActor, f.groupMember, f.stranger, f.strangerWithLink, f.link, f.anon, f.forged} {
		if rec := who.do(t, f.s, http.MethodGet, deletedPath, ""); strings.Contains(rec.Body.String(), "notes") || strings.Contains(rec.Body.String(), item) {
			t.Errorf("%s is told of it: %s", who.name, rec.Body)
		}
		for _, p := range [][2]string{{http.MethodPost, "/restore"}, {http.MethodDelete, ""}} {
			got, want := who.do(t, f.s, p[0], deletedPath+"/"+item+p[1], ""), who.do(t, f.s, p[0], deletedPath+"/ABC"+p[1], "")
			if got.Code/100 != 4 || got.Code != want.Code || got.Body.String() != want.Body.String() {
				t.Errorf("%s: %s = %d %s, and for one that never was %d %s", who.name, p[0], got.Code, got.Body, want.Code, want.Body)
			}
		}
	}

	for _, who := range []storageCaller{f.owner, f.ownerToken, f.ownerActor, f.admin} {
		list := deletedList(t, f.s, who)
		if len(list) != 1 || list[0].DeletedID != item || list[0].ID != "notes" || list[0].SizeBytes <= 0 {
			t.Errorf("%s lists %+v", who.name, list)
		} else if told := list[0].Owner != ""; told != (who.name == f.admin.name) {
			t.Errorf("%s is told owner %q", who.name, list[0].Owner)
		}
	}
	for _, who := range []storageCaller{f.ownerToken, f.ownerActor} {
		mustStatus(t, who.name+" removes for good", who.do(t, f.s, http.MethodDelete, deletedPath+"/"+item, ""), 403)
	}
	crossSite := f.owner
	crossSite.site = "same-site"
	mustStatus(t, "another page restores", crossSite.do(t, f.s, http.MethodPost, deletedPath+"/"+item+"/restore", ""), 403)
	mustStatus(t, "another page removes", crossSite.do(t, f.s, http.MethodDelete, deletedPath+"/"+item, ""), 403)
	if len(deletedList(t, f.s, f.owner)) != 1 {
		t.Fatal("a refused request changed it")
	}

	restoreItem(t, f.s, f.ownerActor, item, "", 200)
	item = deleteNotes(t, f.s, f.ownerActor).DeletedID
	mustStatus(t, "the owner removes it for good", f.owner.do(t, f.s, http.MethodDelete, deletedPath+"/"+item, ""), 204)
	restoreItem(t, f.s, f.owner, item, "", 404)
	mustStatus(t, "again", f.owner.do(t, f.s, http.MethodDelete, deletedPath+"/"+item, ""), 404)
	if entries, err := os.ReadDir(f.s.trash.dir); err != nil || len(entries) != 0 {
		t.Errorf("left on disk: %v, %v", entries, err)
	}
}

// TestTrashFreesTheID: the ID is anybody's at once, with nothing of the deleted
// canvas, which can then come back only under another. Several items may have had
// the same ID.
func TestTrashFreesTheID(t *testing.T) {
	f := newTrashFixture(t)
	want := wholeOf(t, f.s, "notes")
	first := deleteNotes(t, f.s, f.owner).DeletedID
	mustStatus(t, "bob takes the ID", f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"notes"}`), 201)
	for _, path := range []string{"/snapshots", "/data/shared", "/comments", "/files"} {
		rec := f.granteeToken.do(t, f.s, http.MethodGet, "/api/canvases/notes"+path, "")
		for _, old := range []string{"mine", "ours", "a comment", "deep"} {
			if rec.Code != 200 || strings.Contains(rec.Body.String(), old) {
				t.Errorf("%s of the new canvas = %d %s", path, rec.Code, rec.Body)
			}
		}
	}
	mustStatus(t, "alice reads bob's canvas", f.owner.do(t, f.s, http.MethodGet, "/api/canvases/notes/files", ""), 404)
	bobs := wholeOf(t, f.s, "notes")

	// Taken by somebody else, and by a canvas of her own.
	for _, id := range []string{"notes", "other"} {
		rec := f.owner.do(t, f.s, http.MethodPost, deletedPath+"/"+first+"/restore", fmt.Sprintf(`{"id":%q}`, id))
		mustStatus(t, "restore over "+id, rec, 409)
	}
	for _, id := range []string{"../x", "accounts", ".hidden"} {
		restoreItem(t, f.s, f.owner, first, fmt.Sprintf(`{"id":%q}`, id), 400)
	}
	sameWhole(t, "bob's canvas", wholeOf(t, f.s, "notes"), bobs)
	if n := len(deletedList(t, f.s, f.owner)); n != 1 {
		t.Fatalf("a refused restore left %d items", n)
	}

	second := deleteNotes(t, f.s, f.granteeToken).DeletedID
	if l := deletedList(t, f.s, f.admin); len(l) != 2 || l[0].DeletedID != second || l[1].DeletedID != first {
		t.Errorf("the admin lists %+v", l)
	}
	if l := deletedList(t, f.s, f.owner); len(l) != 1 || l[0].DeletedID != first {
		t.Errorf("alice lists %+v", l)
	}
	restoreItem(t, f.s, f.owner, first, "", 200)
	sameWhole(t, "restored after all", wholeOf(t, f.s, "notes"), want)
	restoreItem(t, f.s, f.granteeToken, second, "", 409)
	restoreItem(t, f.s, f.granteeToken, second, `{"id":"bobs"}`, 200)
	sameWhole(t, "alice's canvas", wholeOf(t, f.s, "notes"), want)
}

// TestTrashInterrupted has the hub fail, and then crash, before every step of a
// delete and of a restore. The canvas is then live as it was or can be restored
// as it was, never both and never in part, and no other person gets the ID while
// something of it is there.
func TestTrashInterrupted(t *testing.T) {
	type crash struct{}
	for _, how := range []string{"fails", "crashes"} {
		for _, op := range []string{"delete", "restore"} {
			for n := 1; ; n++ {
				hit := ""
				t.Run(fmt.Sprintf("%s %s at step %d", op, how, n), func(t *testing.T) {
					var log bytes.Buffer
					logging.SetOutput(&log)
					t.Cleanup(func() { logging.SetOutput(nil) })
					f := newTrashFixture(t)
					want := wholeOf(t, f.s, "notes")
					target := "notes"
					var item string
					if op == "restore" {
						item, target = deleteNotes(t, f.s, f.owner).DeletedID, "again"
					}
					steps := 0
					f.s.trash.beforeStep = func(step string) error {
						if steps++; steps != n {
							return nil
						}
						hit = step
						if how == "crashes" {
							panic(crash{})
						}
						return errors.New("no")
					}
					var code int
					func() {
						defer func() {
							if r := recover(); r != nil && r != any(crash{}) {
								panic(r)
							}
						}()
						if op == "delete" {
							code = f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/notes", "").Code
						} else {
							code = f.owner.do(t, f.s, http.MethodPost, deletedPath+"/"+item+"/restore", `{"id":"again"}`).Code
						}
					}()
					f.s.trash.beforeStep = nil
					if hit == "" {
						return
					}
					if how == "fails" && code != 500 && hit != "take" {
						t.Errorf("a failure before %q answers %d", hit, code)
					}
					if how == "crashes" {
						restart(f.s)
					} else if rec := f.granteeToken.do(t, f.s, http.MethodPost, "/api/canvases", fmt.Sprintf(`{"id":%q}`, target)); rec.Code == 201 {
						if left := hubFilesNaming(t, f.s, target); len(left) > 4 {
							t.Errorf("bob's new canvas starts with %v", slices.Collect(maps.Keys(left)))
						}
						if err := canvas.Delete(f.s.canvasesDir, f.s.metaDir, target); err != nil {
							t.Fatal(err)
						}
						if err := f.s.removeCanvasVersion(target); err != nil {
							t.Fatal(err)
						}
					}
					f.s.sweepTrash()

					items := deletedList(t, f.s, f.owner)
					live := canvas.Exists(f.s.canvasesDir, target)
					if live == (len(items) == 1) {
						t.Fatalf("before %q: live %v with %d items", hit, live, len(items))
					}
					if !live {
						if left := hubFilesNaming(t, f.s, target); len(left) != 0 {
							t.Errorf("before %q: left %v", hit, slices.Collect(maps.Keys(left)))
						}
						restoreItem(t, f.s, f.owner, items[0].DeletedID, fmt.Sprintf(`{"id":%q}`, target), 200)
					}
					if op == "delete" && live {
						// Nothing happened, the links included.
						mustStatus(t, "the link", f.link.do(t, f.s, http.MethodGet, "/api/canvases/notes/files", ""), 200)
					}
					sameWhole(t, "before "+hit, wholeOf(t, f.s, target), want)
					if entries, _ := os.ReadDir(f.s.trash.dir); len(entries) != 0 {
						t.Errorf("before %q: the trash has %v", hit, entries)
					}
					for _, secret := range []string{"notes", "again", "alice", f.s.cfg.Dir} {
						if strings.Contains(log.String(), secret) {
							t.Errorf("the log names %q: %s", secret, log.String())
						}
					}
				})
				if hit == "" {
					if n < 8 {
						t.Errorf("%s has only %d steps", op, n-1)
					}
					break
				}
			}
		}
	}
}

// TestTrashPurge: an item goes when its time is up and not before, whatever the
// clock did meanwhile, and what is removed is gone from the disk.
func TestTrashPurge(t *testing.T) {
	setup := func(t *testing.T) (f storageFixture, pass func(clock, passed time.Duration), kept func() bool) {
		f = newTrashFixture(t)
		now, up := time.Now(), time.Duration(0)
		f.s.trash.now, f.s.trash.uptime = func() time.Time { return now }, func() time.Duration { return up }
		deleteNotes(t, f.s, f.owner)
		pass = func(clock, passed time.Duration) {
			now, up = now.Add(clock), up+passed
			f.s.sweepTrash()
		}
		return f, pass, func() bool {
			entries, _ := os.ReadDir(f.s.trash.dir)
			if (len(entries) == 1) != (len(f.s.trash.all()) == 1) || len(entries) > 1 {
				t.Fatalf("on disk %v, listed %v", entries, f.s.trash.all())
			}
			return len(entries) == 1
		}
	}
	// reboot restarts the hub at clock, with an uptime that starts again.
	reboot := func(f storageFixture, clock time.Time) func(time.Duration) {
		now, up := clock, time.Duration(0)
		at := func() time.Time { return now }
		uptime := func() time.Duration { return up }
		s := f.s
		s.trash = openTrashAt(s.trash.dir, testRetention, at, uptime)
		s.sweepTrash()
		return func(d time.Duration) { now, up = now.Add(d), up+d; s.sweepTrash() }
	}

	t.Run("on time", func(t *testing.T) {
		_, pass, kept := setup(t)
		if pass(testRetention-time.Second, testRetention-time.Second); !kept() {
			t.Fatal("gone early")
		}
		if pass(time.Second, time.Second); kept() {
			t.Fatal("still there")
		}
	})
	t.Run("the clock jumps ahead", func(t *testing.T) {
		f, pass, kept := setup(t)
		pass(365*24*time.Hour, time.Hour)
		if !kept() {
			t.Fatal("gone after an hour")
		}
		// It now says when it will go by the new clock, and that holds over a restart.
		due := f.s.trash.all()[0].PurgeAt
		if left := due.Sub(f.s.trash.now()); left != testRetention-time.Hour {
			t.Errorf("due in %v", left)
		}
		wait := reboot(f, f.s.trash.now())
		if wait(testRetention - 2*time.Hour); !kept() {
			t.Fatal("gone early after a restart")
		}
		if wait(time.Hour); kept() {
			t.Fatal("still there")
		}
	})
	t.Run("the clock is ahead for a while", func(t *testing.T) {
		f, pass, kept := setup(t)
		due := f.s.trash.all()[0].PurgeAt
		pass(365*24*time.Hour, time.Hour)
		pass(time.Hour-365*24*time.Hour, time.Hour)
		if got := f.s.trash.all()[0].PurgeAt; !got.Equal(due) {
			t.Errorf("due %v, want %v", got, due)
		}
		if got := openTrashAt(f.s.trash.dir, testRetention, time.Now, f.s.trash.uptime).all()[0].PurgeAt; !got.Equal(due) {
			t.Errorf("after a restart due %v, want %v", got, due)
		}
		if pass(testRetention, testRetention); kept() {
			t.Fatal("still there")
		}
	})
	t.Run("the clock goes back", func(t *testing.T) {
		_, pass, kept := setup(t)
		if pass(-24*time.Hour, testRetention); !kept() {
			t.Fatal("gone before the time it said")
		}
		if pass(25*time.Hour+testRetention, time.Hour); kept() {
			t.Fatal("still there")
		}
	})
	t.Run("a start with the clock ahead", func(t *testing.T) {
		f, _, kept := setup(t)
		wait := reboot(f, time.Now().Add(365*24*time.Hour))
		if wait(trashGrace - time.Second); !kept() {
			t.Fatal("removed right after the start")
		}
		if wait(time.Second); kept() {
			t.Fatal("still there")
		}
	})
	t.Run("a start with the clock far behind", func(t *testing.T) {
		f, _, kept := setup(t)
		wait := reboot(f, time.Now().Add(-10*365*24*time.Hour))
		if wait(testRetention); !kept() {
			t.Fatal("removed before the time it said")
		}
	})
	t.Run("a removal that was cut short", func(t *testing.T) {
		f, pass, kept := setup(t)
		left := filepath.Join(f.s.trash.dir, trashOldPrefix+"x")
		if err := os.MkdirAll(filepath.Join(left, "canvases"), 0o700); err != nil {
			t.Fatal(err)
		}
		if pass(0, 0); !kept() {
			t.Fatal("the other item went too")
		}
		if _, err := os.Stat(left); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("still there: %v", err)
		}
	})
	t.Run("an item it can't read", func(t *testing.T) {
		f, _, _ := setup(t)
		path := filepath.Join(f.s.trash.dir, f.s.trash.all()[0].id, trashItemFile)
		if err := os.WriteFile(path, []byte(`{"version":2}`), 0o600); err != nil {
			t.Fatal(err)
		}
		reboot(f, time.Now().Add(365*24*time.Hour))(48 * time.Hour)
		if _, err := os.Stat(path); err != nil || len(f.s.trash.all()) != 0 {
			t.Errorf("listed %v, on disk: %v", f.s.trash.all(), err)
		}
	})
}

// TestTrashPurgeAgainstRestore races a restore with the sweep and with "Delete
// forever". Exactly one wins: the canvas is back whole, or gone.
func TestTrashPurgeAgainstRestore(t *testing.T) {
	f := newTrashFixture(t)
	want := wholeOf(t, f.s, "notes")
	back := 0
	for i := range 30 {
		item := deleteNotes(t, f.s, f.ownerToken).DeletedID
		var restored, purged int
		var wg sync.WaitGroup
		wg.Go(func() {
			restored = f.owner.do(t, f.s, http.MethodPost, deletedPath+"/"+item+"/restore", "").Code
		})
		wg.Go(func() {
			if i%2 == 0 {
				f.s.trash.mu.Lock()
				if it := f.s.trash.items[item]; it != nil {
					it.PurgeAt, it.notBefore = time.Now().Add(-time.Hour), 0
				}
				f.s.trash.mu.Unlock()
				f.s.sweepTrash()
			} else {
				purged = f.owner.do(t, f.s, http.MethodDelete, deletedPath+"/"+item, "").Code
			}
		})
		wg.Wait()
		if live := canvas.Exists(f.s.canvasesDir, "notes"); live != (restored == 200) || live && purged == 204 {
			t.Fatalf("live %v after restore %d, purge %d", live, restored, purged)
		}
		if restored == 200 {
			back++
			sameWhole(t, "restored", wholeOf(t, f.s, "notes"), want)
		} else {
			if left := hubFilesNaming(t, f.s, "notes"); len(left) != 0 {
				t.Fatalf("left %v", left)
			}
			mustStatus(t, "make it again", f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"notes"}`), 201)
			for _, g := range []canvas.Grant{{Kind: canvas.GrantUser, Target: "bob@example.com"}} {
				if err := canvas.AddGrant(f.s.metaDir, "notes", g); err != nil {
					t.Fatal(err)
				}
			}
			fillNotes(t, f)
			want = wholeOf(t, f.s, "notes")
		}
	}
	t.Logf("%d of 30 came back", back)
}

// TestTrashRetentionZero: a hub told not to keep deleted canvases doesn't, but
// what it already has can still be restored, and goes when it was due.
func TestTrashRetentionZero(t *testing.T) {
	f := newTrashFixture(t)
	item := deleteNotes(t, f.s, f.owner).DeletedID
	f.s.trash.retention = 0
	restart(f.s)
	rec := f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", "")
	mustStatus(t, "delete at once", rec, 204)
	if left := hubFilesNaming(t, f.s, "other"); len(left) != 0 || len(deletedList(t, f.s, f.owner)) != 1 {
		t.Errorf("left %v, listed %v", left, f.s.trash.all())
	}
	restoreItem(t, f.s, f.owner, item, "", 200)
	if _, err := NewHub(f.s.cfg, HubOptions{PushToken: "p", DeletedRetention: -time.Second}); !errors.Is(err, errNegativeRetention) {
		t.Errorf("a negative time = %v", err)
	}
}

// TestTrashStranded: a canvas whose directory is missing although nothing
// deleted it can be deleted, and restored, with what is left of it.
func TestTrashStranded(t *testing.T) {
	f := newTrashFixture(t)
	if _, err := canvas.MoveAside(f.s.canvasesDir, "notes"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(canvas.Dir(f.s.canvasesDir, "other")); err != nil {
		t.Fatal(err)
	}
	leaveSnapshot(t, f.s.cfg.VersionsDir(), "other")
	item := deleteNotes(t, f.s, f.owner).DeletedID
	restoreItem(t, f.s, f.owner, item, "", 200)
	mustStatus(t, "its files", f.owner.do(t, f.s, http.MethodGet, "/api/canvases/notes/files/deep/page.html", ""), 200)

	// The ID of a canvas with missing files isn't free, for its owner either.
	item = deleteNotes(t, f.s, f.owner).DeletedID
	restoreItem(t, f.s, f.owner, item, `{"id":"other"}`, 409)
	mustStatus(t, "delete other", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 200)
	restoreItem(t, f.s, f.owner, deletedList(t, f.s, f.owner)[0].DeletedID, "", 200)
	if n := len(snapshotsOf(t, f.s.cfg.VersionsDir(), "other")); n != 1 {
		t.Errorf("%d versions came back", n)
	}

	// What an older version's delete couldn't remove is removed, not kept.
	if err := canvas.MarkDeleting(f.s.metaDir, "other"); err != nil {
		t.Fatal(err)
	}
	if _, err := canvas.MoveAside(f.s.canvasesDir, "other"); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "finish it", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/other", ""), 204)
	if left := hubFilesNaming(t, f.s, "other"); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// TestTrashTools: nobody's Allow survives a delete, and a canvas that ever read
// tools stays cut off from the network, under another ID too.
func TestTrashTools(t *testing.T) {
	f := newTrashFixture(t)
	a := pageApproval{Subject: "sub-alice", Canvas: "notes", Content: "c", Owner: "o", At: time.Now()}
	if err := f.s.pageTools.approve(a); err != nil {
		t.Fatal(err)
	}
	item := deleteNotes(t, f.s, f.owner).DeletedID
	if _, ok := f.s.pageTools.approval("sub-alice", "notes"); ok {
		t.Error("the approval outlived the canvas")
	}
	restoreItem(t, f.s, f.owner, item, `{"id":"again"}`, 200)
	restart(f.s)
	if _, ok := f.s.pageTools.approval("sub-alice", "again"); ok || !f.s.pageTools.isBlocked("again") {
		t.Errorf("approved %v, blocked %v", ok, f.s.pageTools.isBlocked("again"))
	}

	// Authorship is never made up: without a record of who wrote the page, it
	// stays unknown.
	if err := os.Remove(f.s.writersPath("again")); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "delete", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/again", ""), 200)
	restoreItem(t, f.s, f.owner, f.s.trash.all()[0].id, "", 200)
	if w := f.s.writersOf("again"); w != nil {
		t.Errorf("written by %v", w)
	}
	alice := claimsFromSession(t, f.s, f.owner.cookie)
	owner, grants, err := canvas.LoadOwnerGrants(f.s.metaDir, "again")
	if err != nil || f.s.mayReadTools("again", alice, owner, grants) {
		t.Errorf("a page nobody is known to have written reads tools (%v)", err)
	}
}

// TestTrashSize counts files that versions share once.
func TestTrashSize(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, n int) {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a", 1000)
	write("b", 10)
	if err := os.Link(filepath.Join(dir, "a"), filepath.Join(dir, "c")); err != nil {
		t.Skip("no hard links here")
	}
	if got := diskSize(dir); got != 1010 {
		t.Errorf("size = %d", got)
	}
}

// TestTrashLiveReload: the watcher follows a canvas that was moved away and back.
func TestTrashLiveReload(t *testing.T) {
	f := newTrashFixture(t)
	fired := make(chan string, 100)
	w, err := newCanvasWatcher(f.s.canvasesDir, 5*time.Millisecond, func(id string) { fired <- id })
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close() //nolint:errcheck // a test's own
	quiet := func() (ids []string) {
		for {
			select {
			case id := <-fired:
				ids = append(ids, id)
			case <-time.After(300 * time.Millisecond):
				return ids
			}
		}
	}
	item := deleteNotes(t, f.s, f.owner).DeletedID
	quiet()
	restoreItem(t, f.s, f.owner, item, `{"id":"again"}`, 200)
	quiet()
	for _, name := range []string{"index.html", "deep/page.html"} {
		if err := os.WriteFile(filepath.Join(canvas.Dir(f.s.canvasesDir, "again"), name), []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if ids := quiet(); !slices.Contains(ids, "again") || slices.Contains(ids, "notes") {
			t.Errorf("a change to %s reloads %v", name, ids)
		}
	}
}

// TestTrashStuck: while a move can't be finished, its canvas is nobody's to use, to
// learn of or to purge, and the next write to the ID that can finish it does so
// before anything else, so that nothing of the old canvas is lost to the new one.
func TestTrashStuck(t *testing.T) {
	fail := func(at string) func(string) error {
		return func(step string) error {
			if step == at {
				return errors.New("no")
			}
			return nil
		}
	}
	t.Run("delete", func(t *testing.T) {
		f := newTrashFixture(t)
		want := wholeOf(t, f.s, "notes")
		f.s.trash.beforeStep = fail("part")
		mustStatus(t, "delete", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/notes", ""), 500)
		if marked, err := canvas.Deleting(f.s.metaDir, "notes"); err != nil || !marked {
			t.Errorf("the record isn't marked: %v, %v", marked, err)
		}
		if info, err := canvas.ReadRecord(f.s.metaDir, "notes"); err != nil || len(info.Grants) != 0 {
			t.Errorf("the record still shares it: %+v, %v", info.Grants, err)
		}
		for _, who := range []storageCaller{f.grantee, f.granteeToken, f.groupMember, f.stranger} {
			for _, path := range []string{"/files", "/comments", "/snapshots", "/data/shared", "/capabilities"} {
				got := who.do(t, f.s, http.MethodGet, "/api/canvases/notes"+path, "")
				never := who.do(t, f.s, http.MethodGet, "/api/canvases/never"+path, "")
				if got.Code != never.Code || got.Body.String() != never.Body.String() {
					t.Errorf("%s: %s = %d %s, and for an ID that never was %d %s", who.name, path, got.Code, got.Body, never.Code, never.Body)
				}
			}
		}
		if rec := f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"notes"}`); rec.Code != 500 {
			t.Errorf("a create over what is left = %d %s", rec.Code, rec.Body)
		}

		f.s.trash.beforeStep = nil
		mustStatus(t, "create", f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"notes"}`), 201)
		restoreItem(t, f.s, f.owner, deletedList(t, f.s, f.owner)[0].DeletedID, `{"id":"again"}`, 200)
		sameWhole(t, "restored", wholeOf(t, f.s, "again"), want)
	})
	t.Run("restore", func(t *testing.T) {
		f := newTrashFixture(t)
		want := wholeOf(t, f.s, "notes")
		item := deleteNotes(t, f.s, f.owner).DeletedID
		f.s.trash.beforeStep = fail("files")
		restoreItem(t, f.s, f.owner, item, "", 500)
		f.s.trash.now = func() time.Time { return time.Now().Add(10 * testRetention) }
		f.s.trash.uptime = func() time.Duration { return 10 * testRetention }
		f.s.sweepTrash()
		if len(f.s.trash.all()) != 1 {
			t.Fatal("purged in the middle of a restore")
		}
		f.s.trash.beforeStep = nil
		f.s.sweepTrash()
		sameWhole(t, "restored", wholeOf(t, f.s, "notes"), want)
	})
}

func TestForHumans(t *testing.T) {
	for d, want := range map[time.Duration]string{
		testRetention: "30 days", 24 * time.Hour: "1 day", 36 * time.Hour: "36 hours", time.Hour: "1 hour",
		90 * time.Minute: "1 hour", 5 * time.Minute: "5 minutes", time.Second: "1 minute",
	} {
		if got := forHumans(d); got != want {
			t.Errorf("forHumans(%v) = %q, want %q", d, got, want)
		}
	}
}

// TestTrashForeverAfterFailedRestore: a restore that broke off is taken back by
// deleting for good, wherever it broke off, and never goes on instead. A crash in
// between leaves the item to be had again.
func TestTrashForeverAfterFailedRestore(t *testing.T) {
	for _, crash := range []bool{false, true} {
		for n := 1; ; n++ {
			f := newTrashFixture(t)
			want := wholeOf(t, f.s, "notes")
			item := deleteNotes(t, f.s, f.owner).DeletedID
			steps := 0
			f.s.trash.beforeStep = func(step string) error {
				if step == "take" {
					return nil
				}
				if steps++; steps >= n {
					return errors.New("no")
				}
				return nil
			}
			rec := f.owner.do(t, f.s, http.MethodPost, deletedPath+"/"+item+"/restore", `{"id":"again"}`)
			if rec.Code == 200 {
				if n < 5 {
					t.Errorf("a restore has only %d steps", n-1)
				}
				break
			}
			mustStatus(t, "restore", rec, 500)
			forever := func() *httptest.ResponseRecorder {
				return f.owner.do(t, f.s, http.MethodDelete, deletedPath+"/"+item, "")
			}
			if crash {
				mustStatus(t, "while it can't", forever(), 500)
				restart(f.s)
				if canvas.Exists(f.s.canvasesDir, "again") {
					t.Fatalf("step %d: deleting for good went on with the restore", n)
				}
				restoreItem(t, f.s, f.owner, item, "", 200)
				sameWhole(t, "restored after all", wholeOf(t, f.s, "notes"), want)
				continue
			}
			f.s.trash.beforeStep = nil
			mustStatus(t, "delete for good", forever(), 204)
			for _, id := range []string{"notes", "again"} {
				if left := hubFilesNaming(t, f.s, id); len(left) != 0 || canvas.Exists(f.s.canvasesDir, id) {
					t.Errorf("step %d: left of %s: %v", n, id, slices.Collect(maps.Keys(left)))
				}
			}
			if entries, _ := os.ReadDir(f.s.trash.dir); len(entries) != 0 {
				t.Errorf("step %d: the trash has %v", n, entries)
			}
		}
	}
}

// TestIdentityMigrationCoversDeleted: a canvas in Recently deleted is pinned to
// the account behind its owner's address, so that it doesn't go to whoever has
// that address next, and a live canvas under the same ID is told apart from it.
func TestIdentityMigrationCoversDeleted(t *testing.T) {
	fx := newIdentityFixture(t)
	s := fx.s
	s.trash.retention = testRetention
	remove := func(id string) string {
		it, deleted, err := s.moveToTrash(id)
		if err != nil || !deleted {
			t.Fatalf("deleting %s: %v", id, err)
		}
		return it.id
	}
	item, orphan := remove("shared"), remove("orphan")
	ownedCanvas(t, s, "shared", "bob@example.com")
	record := func() string {
		b, err := os.ReadFile(filepath.Join(s.trash.dir, item, "meta", "shared.json"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	before := record()
	deleted := func(changes []subjectChange) []subjectChange {
		return slices.DeleteFunc(slices.Clone(changes), func(c subjectChange) bool { return c.Kind != kindDeleted })
	}
	want := []subjectChange{
		{Kind: kindDeleted, ID: item, Field: fieldOwner, Address: "alice@example.com", Subject: "sub-alice"},
		{Kind: kindDeleted, ID: item, Field: fieldPreviousOwner, Address: "bob@example.com", Subject: "sub-bob"},
		{Kind: kindDeleted, ID: item, Field: fieldGrantTarget, Address: "bob@example.com", Subject: "sub-bob"},
	}

	resp := runIdentityMigration(t, s, "?mode=dry_run")
	if got := deleted(resp.Changes); !slices.Equal(got, want) {
		t.Errorf("a dry run would change %v, want %v", got, want)
	}
	if !slices.Contains(resp.Unresolved.Owners, unresolvedAddress{Canvas: "orphan", DeletedID: orphan, Address: "nobody@example.com"}) {
		t.Errorf("unresolved: %v", resp.Unresolved.Owners)
	}
	if record() != before {
		t.Error("a dry run wrote")
	}

	resp = runIdentityMigration(t, s, "?mode=apply")
	if got := deleted(resp.Changes); !slices.Equal(got, want) {
		t.Errorf("an apply changed %v, want %v", got, want)
	}
	if !slices.Contains(resp.Changes, subjectChange{Kind: kindCanvas, ID: "shared", Field: fieldOwner, Address: "bob@example.com", Subject: "sub-bob"}) {
		t.Errorf("the live canvas isn't among %v", resp.Changes)
	}
	info, err := canvas.ReadRecord(filepath.Join(s.trash.dir, item, "meta"), "shared")
	if err != nil || info.Owner.Subject != "sub-alice" {
		t.Errorf("the record says %+v, %v", info.Owner, err)
	}
	if got := runIdentityMigration(t, s, "?mode=apply").Changes; len(got) != 0 {
		t.Errorf("a second apply changed %v", got)
	}

	if got := deleted(runIdentityMigration(t, s, "?mode=revert").Changes); !slices.Equal(got, want) {
		t.Errorf("a revert changed %v, want %v", got, want)
	}
	if record() != before {
		t.Error("a revert didn't bring the record back")
	}

	// One that is neither here nor there is reported, not skipped.
	s.trash.beforeStep = func(step string) error {
		if step == "part" {
			return errors.New("no")
		}
		return nil
	}
	stuck, _, err := s.moveToTrash("legacy")
	if err == nil {
		t.Fatal("the delete finished")
	}
	rec := apiRequest(t, s, http.MethodPost, identityMigrationPath+"?mode=apply", adminCreds, "")
	mustStatus(t, "with a delete under way", rec, 500)
	if body := rec.Body.String(); !strings.Contains(body, stuck.id) || !strings.Contains(body, "re-run") {
		t.Errorf("it says %s", body)
	}
}

// TestTrashDamage: what can't work is refused before anything moves.
func TestTrashDamage(t *testing.T) {
	t.Run("an unreadable record", func(t *testing.T) {
		f := newTrashFixture(t)
		item := deleteNotes(t, f.s, f.owner).DeletedID
		if err := os.WriteFile(filepath.Join(f.s.trash.dir, item, "meta", "notes.json"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if len(deletedList(t, f.s, f.owner)) != 0 || len(deletedList(t, f.s, f.admin)) != 1 {
			t.Error("without a record it is the admin's")
		}
		restoreItem(t, f.s, f.admin, item, "", 500)
		mustStatus(t, "the ID", f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"notes"}`), 201)
		mustStatus(t, "delete for good", f.admin.do(t, f.s, http.MethodDelete, deletedPath+"/"+item, ""), 204)
	})
	for _, dir := range []string{"versions", "meta"} {
		t.Run("nothing moves out of "+dir, func(t *testing.T) {
			f := newTrashFixture(t)
			want := wholeOf(t, f.s, "notes")
			// In the way of the trial, as another filesystem would be.
			if err := os.Mkdir(filepath.Join(f.s.cfg.Dir, dir, ".trash-probe"), 0o700); err != nil {
				t.Fatal(err)
			}
			mustStatus(t, "delete", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/notes", ""), 500)
			mustStatus(t, "the link", f.link.do(t, f.s, http.MethodGet, "/api/canvases/notes/files", ""), 200)
			sameWhole(t, "untouched", wholeOf(t, f.s, "notes"), want)
			if entries, _ := os.ReadDir(f.s.trash.dir); len(entries) != 0 {
				t.Errorf("the trash has %v", entries)
			}
		})
	}
	t.Run("the ID can't be cleared", func(t *testing.T) {
		f := newTrashFixture(t)
		item := deleteNotes(t, f.s, f.owner).DeletedID
		if err := os.MkdirAll(filepath.Join(f.s.canvasVersionPath("secret-id"), "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		var log bytes.Buffer
		logging.SetOutput(&log)
		t.Cleanup(func() { logging.SetOutput(nil) })
		restoreItem(t, f.s, f.owner, item, `{"id":"secret-id"}`, 500)
		if out := log.String(); out == "" || strings.Contains(out, "secret-id") || strings.Contains(out, f.s.cfg.Dir) {
			t.Errorf("the log says %q", out)
		}
		if len(deletedList(t, f.s, f.owner)) != 1 {
			t.Error("the item is gone")
		}
	})
}

// TestTrashPages: the gallery links to the page, for people who can have
// something there, and the question before a delete says what will happen.
func TestTrashPages(t *testing.T) {
	const attr, link = `<html lang="en" data-deleted-kept="30 days">`, `href="/deleted"`
	f := newTrashFixture(t)
	page := func(who storageCaller, path string, code int) string {
		t.Helper()
		rec := who.do(t, f.s, http.MethodGet, path, "")
		if rec.Code != code {
			t.Fatalf("%s: %s = %d", who.name, path, rec.Code)
		}
		return rec.Body.String()
	}
	if gallery := page(f.owner, "/", 200); !strings.Contains(gallery, attr) || !strings.Contains(gallery, link) {
		t.Error("the gallery doesn't say how long, or doesn't link to it")
	}
	if !strings.Contains(page(f.owner, "/c/notes/", 200), attr) {
		t.Error("the canvas page doesn't say how long")
	}
	if !strings.Contains(page(f.owner, "/deleted", 200), "You can restore a canvas for 30 days") {
		t.Error("the page doesn't say how long")
	}

	// Turned off, with something still there.
	deleteNotes(t, f.s, f.owner)
	f.s.trash.retention = 0
	if gallery := page(f.owner, "/", 200); strings.Contains(gallery, "data-deleted-kept") || !strings.Contains(gallery, link) {
		t.Error("the gallery promises a restore, or hides what is there")
	}
	if strings.Contains(page(f.grantee, "/", 200), link) {
		t.Error("somebody with nothing there is sent to it")
	}
	if !strings.Contains(page(f.owner, "/deleted", 200), "no longer keeps deleted canvases") {
		t.Error("the page doesn't say that it is off")
	}
}
