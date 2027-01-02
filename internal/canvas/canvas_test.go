package canvas

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateID(t *testing.T) {
	tests := []struct {
		name    string
		id      string
		wantErr bool
	}{
		{"simple alnum", "report", false},
		{"with dash", "my-report", false},
		{"with underscore", "my_report", false},
		{"digits", "123abc", false},
		{"empty", "", true},
		{"path separator", "foo/bar", true},
		{"dot dot", "..", true},
		{"leading dot traversal", "../etc", true},
		{"absolute path", "/etc/passwd", true},
		{"leading underscore reserved-looking", "__events", true},
		{"leading dash", "-foo", true},
		{"dot file", ".hidden", true},
		{"spaces", "my report", true},
		{"too long", string(make([]byte, 200)), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateID(tt.id)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateID(%q) error = %v, wantErr %v", tt.id, err, tt.wantErr)
			}
		})
	}
}

func TestCreateGetListDelete(t *testing.T) {
	dir := t.TempDir()
	metaDir := filepath.Join(t.TempDir(), "meta")

	canvasDir, err := Create(dir, metaDir, "report", "My Report", "A description", "", Ref{})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if canvasDir != Dir(dir, "report") {
		t.Errorf("Create() dir = %q, want %q", canvasDir, Dir(dir, "report"))
	}
	if !Exists(dir, "report") {
		t.Error("Exists() = false after Create()")
	}

	info, err := Get(dir, metaDir, "report")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if info.Title != "My Report" {
		t.Errorf("Get().Title = %q, want %q", info.Title, "My Report")
	}
	if info.Description != "A description" {
		t.Errorf("Get().Description = %q, want %q", info.Description, "A description")
	}
	if info.Icon != DefaultIcon("report") {
		t.Errorf("Get().Icon = %q, want deterministic default %q", info.Icon, DefaultIcon("report"))
	}

	if _, err := Create(dir, metaDir, "untitled", "", "", "", Ref{}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	list, err := List(dir, metaDir)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("List() len = %d, want 2", len(list))
	}
	if list[0].ID != "report" || list[1].ID != "untitled" {
		t.Errorf("List() not sorted by ID: %+v", list)
	}

	if err := Delete(dir, metaDir, "report"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if Exists(dir, "report") {
		t.Error("Exists() = true after Delete()")
	}

	list, err = List(dir, metaDir)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("List() after delete len = %d, want 1", len(list))
	}
}

func TestListMissingDir(t *testing.T) {
	list, err := List(filepath.Join(t.TempDir(), "does-not-exist"), t.TempDir())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if list != nil {
		t.Errorf("List() = %+v, want nil", list)
	}
}

func TestListSkipsInvalidEntries(t *testing.T) {
	dir := t.TempDir()
	metaDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "valid"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, ".hidden"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "not-a-dir"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	list, err := List(dir, metaDir)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(list) != 1 || list[0].ID != "valid" {
		t.Errorf("List() = %+v, want only [valid]", list)
	}
}

func TestDeleteInvalidID(t *testing.T) {
	dir := t.TempDir()
	if err := Delete(dir, t.TempDir(), "../escape"); err == nil {
		t.Error("Delete() with traversal id should error")
	}
}

func TestLastModifiedReflectsNestedWrites(t *testing.T) {
	dir := t.TempDir()
	metaDir := t.TempDir()
	canvasDir, err := Create(dir, metaDir, "report", "", "", "", Ref{})
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(canvasDir, "assets")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(canvasDir, old, old); err != nil {
		t.Fatal(err)
	}

	nested := filepath.Join(sub, "style.css")
	if err := os.WriteFile(nested, []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	info, err := Get(dir, metaDir, "report")
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime.Before(old.Add(time.Minute)) {
		t.Errorf("Get().ModTime = %v, want it to reflect the nested file's recent write", info.ModTime)
	}
}

// TestMetadataStoredExternally is a regression test for the v0.2 metadata
// relocation: metadata must live under metaDir, keyed by id, and must NOT
// be written anywhere inside the canvas directory itself (anything under
// the canvas directory is servable/watchable by the daemon).
func TestMetadataStoredExternally(t *testing.T) {
	canvasesDir := t.TempDir()
	metaDir := t.TempDir()

	canvasDir, err := Create(canvasesDir, metaDir, "report", "My Report", "desc", "", Ref{})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	entries, err := os.ReadDir(canvasDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("canvas dir has entries after Create() with only metadata given: %+v (metadata must not be written inside the canvas dir)", entries)
	}

	metaEntries, err := os.ReadDir(metaDir)
	if err != nil {
		t.Fatalf("reading metaDir: %v", err)
	}
	if len(metaEntries) != 1 || metaEntries[0].Name() != "report.json" {
		t.Errorf("metaDir entries = %+v, want exactly [report.json]", metaEntries)
	}

	// A second daemon instance pointed at the same directories (simulating
	// a restart) must read back the same metadata.
	info, err := Get(canvasesDir, metaDir, "report")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if info.Title != "My Report" || info.Description != "desc" {
		t.Errorf("Get() after simulated restart = %+v, want title/description preserved", info)
	}
}

// TestMetadataDeletedWithCanvas confirms Delete removes the external
// metadata file too, not just the canvas directory.
func TestMetadataDeletedWithCanvas(t *testing.T) {
	canvasesDir := t.TempDir()
	metaDir := t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "report", "My Report", "", "", Ref{}); err != nil {
		t.Fatal(err)
	}
	if err := Delete(canvasesDir, metaDir, "report"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if _, err := os.Stat(metaPath(metaDir, "report")); !os.IsNotExist(err) {
		t.Errorf("metadata file still exists after Delete(): err = %v", err)
	}
}

// TestDeleteMissingMetadataIsNotAnError confirms deleting a canvas that was
// created with no metadata at all (so no metadata file was ever written)
// doesn't error just because there's nothing to remove.
func TestDeleteMissingMetadataIsNotAnError(t *testing.T) {
	canvasesDir := t.TempDir()
	metaDir := t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "report", "", "", "", Ref{}); err != nil {
		t.Fatal(err)
	}
	if err := Delete(canvasesDir, metaDir, "report"); err != nil {
		t.Errorf("Delete() of a canvas with no metadata file error = %v, want nil", err)
	}
}

// TestWriteMetaLeavesExistingFileUntouchedOnFailure guards writeMeta's
// atomicity fix: if the final rename fails, whatever already existed at the
// destination path must be left completely untouched -- not corrupted, not
// partially overwritten -- and no stray temp file left behind in metaDir.
func TestWriteMetaLeavesExistingFileUntouchedOnFailure(t *testing.T) {
	metaDir := t.TempDir()
	const id = "report"

	// Force the final os.Rename to fail: a directory can never be replaced
	// by renaming a regular file over it (POSIX refuses this), so this
	// deterministically exercises the rename-failure path without needing
	// permission tricks.
	if err := os.Mkdir(metaPath(metaDir, id), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := writeMeta(metaDir, id, meta{Title: "should not be written"}); err == nil {
		t.Fatal("writeMeta() with a directory occupying the destination path should error")
	}

	fi, err := os.Stat(metaPath(metaDir, id))
	if err != nil {
		t.Fatalf("stat metadata path after failed writeMeta(): %v", err)
	}
	if !fi.IsDir() {
		t.Error("writeMeta() failure left the destination path replaced instead of untouched")
	}

	entries, err := os.ReadDir(metaDir)
	if err != nil {
		t.Fatal(err)
	}
	wantName := filepath.Base(metaPath(metaDir, id))
	for _, e := range entries {
		if e.Name() != wantName {
			t.Errorf("writeMeta() left a stray temp file behind after failure: %q", e.Name())
		}
	}
}

// TestWriteMetaAtomicUnderConcurrentReads guards the actual failure mode
// the review comment described: a reader (readMeta, via the dashboard or
// favicon handlers) hitting a torn, partially-written metadata file mid
// write. It runs writes and reads concurrently against the same id --
// under `go test -race` this also proves the write path itself introduces
// no data race -- and asserts a reader never observes content that fails
// to unmarshal, which is what a non-atomic write would eventually produce
// under enough concurrent iterations. This holds deterministically here
// because writeMeta always builds the new content in a separate temp file
// and only exposes it at metaPath via a single os.Rename: a concurrent
// os.ReadFile of metaPath can only ever observe the complete previous
// file, the complete new file, or "not found" (before the first write) --
// never a partial one.
func TestWriteMetaAtomicUnderConcurrentReads(t *testing.T) {
	metaDir := t.TempDir()
	const id = "concurrent"
	const iterations = 200

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			m := meta{Title: fmt.Sprintf("title-%d", i)}
			if err := writeMeta(metaDir, id, m); err != nil {
				t.Errorf("writeMeta() error = %v", err)
				return
			}
		}
	}()

	var corrupted int32
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			data, err := os.ReadFile(metaPath(metaDir, id)) //nolint:gosec // metaDir/id are test-controlled constants
			if err != nil {
				continue // not written yet -- fine, not what this test guards against
			}
			var m meta
			if jsonErr := json.Unmarshal(data, &m); jsonErr != nil {
				atomic.AddInt32(&corrupted, 1)
			}
		}
	}()

	wg.Wait()
	if corrupted != 0 {
		t.Errorf("readMeta observed %d corrupted (partially-written) metadata file(s) during concurrent writes", corrupted)
	}
}

func TestDefaultIconAndColorAreDeterministic(t *testing.T) {
	ids := []string{"report", "my-canvas", "another_one", "z", "123abc"}
	for _, id := range ids {
		icon1, icon2 := DefaultIcon(id), DefaultIcon(id)
		if icon1 != icon2 {
			t.Errorf("DefaultIcon(%q) not stable across calls: %q vs %q", id, icon1, icon2)
		}
		color1, color2 := DefaultColor(id), DefaultColor(id)
		if color1 != color2 {
			t.Errorf("DefaultColor(%q) not stable across calls: %q vs %q", id, color1, color2)
		}
	}
}

func TestDefaultIconAndColorDistinguishDifferentIDs(t *testing.T) {
	ids := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel"}
	icons := make(map[string]bool)
	colorsSeen := make(map[string]bool)
	for _, id := range ids {
		icons[DefaultIcon(id)] = true
		colorsSeen[DefaultColor(id)] = true
	}
	if len(icons) < 2 {
		t.Errorf("DefaultIcon produced only %d distinct glyph(s) across %d ids, want more variety", len(icons), len(ids))
	}
	if len(colorsSeen) < 2 {
		t.Errorf("DefaultColor produced only %d distinct color(s) across %d ids, want more variety", len(colorsSeen), len(ids))
	}
}

func TestExplicitIconOverridesDefault(t *testing.T) {
	canvasesDir := t.TempDir()
	metaDir := t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "report", "", "", "🐸", Ref{}); err != nil {
		t.Fatal(err)
	}
	info, err := Get(canvasesDir, metaDir, "report")
	if err != nil {
		t.Fatal(err)
	}
	if info.Icon != "🐸" {
		t.Errorf("Get().Icon = %q, want explicit override %q", info.Icon, "🐸")
	}
	// Color is always derived, even when Icon is overridden.
	if info.Color != DefaultColor("report") {
		t.Errorf("Get().Color = %q, want deterministic default %q even with a custom icon", info.Color, DefaultColor("report"))
	}
}

func TestFiles(t *testing.T) {
	canvasesDir := t.TempDir()
	metaDir := t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "c1", "", "", "", Ref{}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	dir := Dir(canvasesDir, "c1")
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>hi</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "assets", "js"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "js", "app.js"), []byte("x=1"), 0o644); err != nil {
		t.Fatal(err)
	}

	files, err := Files(canvasesDir, "c1")
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	// Two regular files, sorted by path, directories omitted, slash-separated.
	if len(files) != 2 {
		t.Fatalf("got %d files, want 2: %+v", len(files), files)
	}
	if files[0].Path != "assets/js/app.js" || files[1].Path != "index.html" {
		t.Errorf("paths = %q, %q; want assets/js/app.js, index.html", files[0].Path, files[1].Path)
	}
	if files[1].Size != int64(len("<h1>hi</h1>")) {
		t.Errorf("index.html size = %d, want %d", files[1].Size, len("<h1>hi</h1>"))
	}
	if files[0].ModifiedAt.IsZero() {
		t.Error("modified_at is zero")
	}
}

func TestFilesEmptyCanvas(t *testing.T) {
	canvasesDir := t.TempDir()
	if _, err := Create(canvasesDir, t.TempDir(), "c1", "", "", "", Ref{}); err != nil {
		t.Fatal(err)
	}
	files, err := Files(canvasesDir, "c1")
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	if len(files) != 0 {
		t.Errorf("got %d files, want 0", len(files))
	}
}

func TestFilesMissingCanvas(t *testing.T) {
	if _, err := Files(t.TempDir(), "nope"); err == nil {
		t.Error("Files on a missing canvas: err = nil, want an error")
	}
}

func TestCopyMeta(t *testing.T) {
	metaDir := t.TempDir()
	canvasesDir := t.TempDir()
	// Source has explicit title + icon.
	if _, err := Create(canvasesDir, metaDir, "from", "My Title", "desc", "🎯", Ref{}); err != nil {
		t.Fatal(err)
	}
	if err := CopyMeta(metaDir, "from", "to"); err != nil {
		t.Fatalf("CopyMeta: %v", err)
	}
	// The target must exist to read Info; create its dir.
	if _, err := Create(canvasesDir, metaDir, "to", "", "", "", Ref{}); err != nil {
		t.Fatal(err)
	}
	info, err := Get(canvasesDir, metaDir, "to")
	if err != nil {
		t.Fatal(err)
	}
	if info.Title != "My Title" || info.Icon != "🎯" || info.Description != "desc" {
		t.Errorf("copied meta = %+v, want title/desc/icon carried", info)
	}
}

func TestCopyMetaNoSourceMetaClearsTarget(t *testing.T) {
	metaDir := t.TempDir()
	canvasesDir := t.TempDir()
	// Source has NO explicit meta; target has stale meta.
	if _, err := Create(canvasesDir, metaDir, "from", "", "", "", Ref{}); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(canvasesDir, metaDir, "to", "Stale", "", "📌", Ref{}); err != nil {
		t.Fatal(err)
	}
	if err := CopyMeta(metaDir, "from", "to"); err != nil {
		t.Fatalf("CopyMeta: %v", err)
	}
	// The stale metadata file must be gone.
	if _, err := os.Stat(metaPath(metaDir, "to")); !os.IsNotExist(err) {
		t.Errorf("target meta file still exists (err=%v), want it cleared", err)
	}
}

func TestCreatePersistsAndPreservesOwnerAndGrants(t *testing.T) {
	canvasesDir := t.TempDir()
	metaDir := t.TempDir()

	// Create with an owner records it.
	if _, err := Create(canvasesDir, metaDir, "c", "T", "", "", Ref{Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	owner, grants, err := GetOwnerGrants(metaDir, "c")
	if err != nil {
		t.Fatal(err)
	}
	if owner.Address != "alice@example.com" || len(grants) != 0 {
		t.Fatalf("owner=%q grants=%v, want alice, no grants", owner, grants)
	}

	// Add a grant, then re-Create with a title change and an EMPTY owner: the
	// owner must be preserved and the grant must survive (Create never drops
	// sharing state).
	if err := AddGrant(metaDir, "c", Grant{Kind: GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(canvasesDir, metaDir, "c", "New Title", "", "", Ref{}); err != nil {
		t.Fatal(err)
	}
	info, err := Get(canvasesDir, metaDir, "c")
	if err != nil {
		t.Fatal(err)
	}
	if info.Title != "New Title" {
		t.Errorf("title = %q, want New Title", info.Title)
	}
	if info.Owner.Address != "alice@example.com" {
		t.Errorf("owner = %q, want preserved alice@example.com", info.Owner.Address)
	}
	if len(info.Grants) != 1 || info.Grants[0].Target != "bob@example.com" {
		t.Errorf("grants = %+v, want the single bob grant preserved", info.Grants)
	}

	// Re-Create naming a DIFFERENT owner: a recorded owner is never replaced,
	// so a repeat create cannot transfer the canvas.
	for _, other := range []string{"bob@example.com", "admin"} {
		if _, err := Create(canvasesDir, metaDir, "c", "New Title", "", "", Ref{Address: other}); err != nil {
			t.Fatal(err)
		}
		if owner, _, _ := GetOwnerGrants(metaDir, "c"); owner.Address != "alice@example.com" {
			t.Errorf("owner after Create(owner=%q) = %q, want alice@example.com kept", other, owner)
		}
	}

	// An existing canvas with no recorded owner (pre-ownership meta) does take
	// the owner a Create names.
	if _, err := Create(canvasesDir, metaDir, "legacy", "", "", "", Ref{}); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(canvasesDir, metaDir, "legacy", "", "", "", Ref{Address: "admin"}); err != nil {
		t.Fatal(err)
	}
	if owner, _, _ := GetOwnerGrants(metaDir, "legacy"); owner.Address != "admin" {
		t.Errorf("ownerless canvas owner after Create = %q, want admin", owner)
	}
}

func TestSetOwnerPreservesOtherFields(t *testing.T) {
	canvasesDir := t.TempDir()
	metaDir := t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "c", "T", "D", "🎯", Ref{}); err != nil {
		t.Fatal(err)
	}
	if err := SetOwner(metaDir, "c", Ref{Address: "carol@example.com"}); err != nil {
		t.Fatal(err)
	}
	info, err := Get(canvasesDir, metaDir, "c")
	if err != nil {
		t.Fatal(err)
	}
	if info.Owner.Address != "carol@example.com" || info.Title != "T" || info.Description != "D" || info.Icon != "🎯" {
		t.Errorf("SetOwner clobbered fields: %+v", info)
	}
}

func TestAddAndRemoveGrant(t *testing.T) {
	canvasesDir := t.TempDir()
	metaDir := t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "c", "", "", "", Ref{Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := AddGrant(metaDir, "c", Grant{Kind: GrantGroup, Target: "team"}); err != nil {
		t.Fatal(err)
	}
	if err := AddGrant(metaDir, "c", Grant{Kind: GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	removed, err := RemoveGrant(metaDir, "c", func(g Grant) bool {
		return g.Kind == GrantUser && g.Target == "bob@example.com"
	})
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	_, grants, err := GetOwnerGrants(metaDir, "c")
	if err != nil {
		t.Fatal(err)
	}
	if len(grants) != 1 || grants[0].Kind != GrantGroup {
		t.Errorf("grants after remove = %+v, want only the group grant", grants)
	}

	// Removing something that doesn't match is a no-op (0 removed, no error).
	removed, err = RemoveGrant(metaDir, "c", func(g Grant) bool { return g.Kind == GrantEveryone })
	if err != nil || removed != 0 {
		t.Errorf("RemoveGrant no-match = (%d, %v), want (0, nil)", removed, err)
	}
}

func TestLegacyGrantRoleAndSubjectPin(t *testing.T) {
	canvasesDir, metaDir := t.TempDir(), t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "c", "", "", "", Ref{}); err != nil {
		t.Fatal(err)
	}
	// A record from before roles. Reads must surface Viewer without adding a
	// field during an identity migration's apply/revert cycle.
	g := Grant{Kind: GrantUser, Target: "bob@example.com", CreatedBy: "alice@example.com"}
	if err := writeMeta(metaDir, "c", meta{Grants: []Grant{g}}); err != nil {
		t.Fatal(err)
	}
	info, err := Get(canvasesDir, metaDir, "c")
	if err != nil || len(info.Grants) != 1 || info.Grants[0].Role != RoleViewer {
		t.Fatalf("legacy info grants = %+v, %v", info.Grants, err)
	}
	for _, load := range []func(string, string) (Ref, []Grant, error){LoadOwnerGrants, GetOwnerGrants} {
		_, grants, err := load(metaDir, "c")
		if err != nil || len(grants) != 1 || grants[0].Role != RoleViewer {
			t.Fatalf("legacy grants = %+v, %v", grants, err)
		}
	}
	if _, err := UpdateSubjects(metaDir, "c", func(s *Subjects) bool {
		s.Grants[0].TargetSubject = "original"
		return true
	}); err != nil {
		t.Fatal(err)
	}
	m, err := readMetaStrict(metaDir, "c")
	if err != nil || m.Grants[0].Role != "" {
		t.Fatalf("subject migration rewrote a legacy role: %+v, %v", m.Grants, err)
	}
	// Another grant writer resolving that email differently must not move the
	// grant (or change who made it) when changing its role.
	change := Grant{Kind: GrantUser, Target: g.Target, Role: RoleEditor, TargetSubject: "another", CreatedBy: "admin"}
	if _, created, err := SetGrant(metaDir, "c", change, nil); err != nil || created {
		t.Fatalf("change role: created = %t, err = %v", created, err)
	}
	g.Role, g.TargetSubject = RoleEditor, "original"
	_, grants, err := LoadOwnerGrants(metaDir, "c")
	if err != nil || len(grants) != 1 || grants[0] != g {
		t.Errorf("updated grants = %+v, %v, want only %+v", grants, err, g)
	}
}

func TestSetGrantRejectsUnnamedContributor(t *testing.T) {
	metaDir := t.TempDir()
	for _, kind := range []string{GrantEveryone, GrantLink} {
		g := Grant{Kind: kind, Role: RoleContributor, LinkID: "new-link"}
		if err := AddGrant(metaDir, "c", g); !errors.Is(err, ErrInvalidGrantRole) {
			t.Errorf("adding %s contributor: %v, want ErrInvalidGrantRole", kind, err)
		}
	}
	_, grants, err := LoadOwnerGrants(metaDir, "c")
	if err != nil || len(grants) != 0 {
		t.Errorf("rejected roles changed the canvas grants: %+v, %v", grants, err)
	}
}

func TestRetainedGrantRoleRanksContributor(t *testing.T) {
	for _, tc := range []struct{ first, second, want string }{
		{RoleCommenter, RoleContributor, RoleContributor},
		{RoleContributor, RoleCommenter, RoleContributor},
		{RoleContributor, RoleEditor, RoleEditor},
		{RoleEditor, RoleContributor, RoleEditor},
	} {
		metaDir := t.TempDir()
		grants := []Grant{
			{Kind: GrantUser, Target: "bob@example.com", Role: tc.first},
			{Kind: GrantUser, Target: "Bob@Example.com", Role: tc.second},
		}
		if err := writeMeta(metaDir, "c", meta{Grants: grants}); err != nil {
			t.Fatal(err)
		}
		got, created, err := SetGrant(metaDir, "c", Grant{Kind: GrantUser, Target: "bob@example.com"}, strings.ToLower)
		if err != nil || created || got != tc.want {
			t.Errorf("retaining %s and %s: got (%q, %t, %v), want %q without creating a grant", tc.first, tc.second, got, created, err, tc.want)
		}
	}
}

func TestGetOwnerGrantsMissingMeta(t *testing.T) {
	canvasesDir := t.TempDir()
	metaDir := t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "bare", "", "", "", Ref{}); err != nil {
		t.Fatal(err)
	}
	owner, grants, err := GetOwnerGrants(metaDir, "bare")
	if err != nil {
		t.Fatal(err)
	}
	if owner.Address != "" || grants != nil {
		t.Errorf("bare canvas owner/grants = (%q, %v), want empty", owner, grants)
	}
}

func TestHashLinkSecretIsStableHex(t *testing.T) {
	h1 := HashLinkSecret("s3cr3t")
	h2 := HashLinkSecret("s3cr3t")
	if h1 != h2 {
		t.Errorf("HashLinkSecret not stable: %q vs %q", h1, h2)
	}
	if len(h1) != 64 {
		t.Errorf("HashLinkSecret len = %d, want 64 hex chars", len(h1))
	}
	if HashLinkSecret("other") == h1 {
		t.Error("HashLinkSecret collided on different inputs")
	}
}

// TestGrantRMWSerializedUnderConcurrency proves the per-id metadata lock
// serializes concurrent read-modify-write on the same canvas: many AddGrant
// calls interleaved with a RemoveGrant never lose an update, and a removed
// grant stays removed (a revoke racing an add must not resurrect it). Without
// the lock, a last-writer-wins over a stale read drops adds and/or re-adds the
// revoked grant. Run under -race to also catch any unsynchronized map access.
func TestGrantRMWSerializedUnderConcurrency(t *testing.T) {
	tests := []struct {
		name     string
		adders   int
		removers int
	}{
		{"many adds, one revoke", 64, 1},
		{"many adds, several revokes", 64, 8},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			canvasesDir := t.TempDir()
			metaDir := t.TempDir()
			if _, err := Create(canvasesDir, metaDir, "c", "", "", "", Ref{Address: "alice@example.com"}); err != nil {
				t.Fatal(err)
			}
			// Seed the grant that the concurrent revokes target. It must not
			// survive: not one adder's stale read may write it back.
			if err := AddGrant(metaDir, "c", Grant{Kind: GrantUser, Target: "victim@example.com"}); err != nil {
				t.Fatal(err)
			}

			isVictim := func(g Grant) bool {
				return g.Kind == GrantUser && g.Target == "victim@example.com"
			}

			var wg sync.WaitGroup
			for i := 0; i < tt.adders; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					g := Grant{Kind: GrantUser, Target: fmt.Sprintf("u%d@example.com", i)}
					if err := AddGrant(metaDir, "c", g); err != nil {
						t.Errorf("AddGrant(u%d): %v", i, err)
					}
				}(i)
			}
			for i := 0; i < tt.removers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if _, err := RemoveGrant(metaDir, "c", isVictim); err != nil {
						t.Errorf("RemoveGrant(victim): %v", err)
					}
				}()
			}
			wg.Wait()

			_, grants, err := GetOwnerGrants(metaDir, "c")
			if err != nil {
				t.Fatal(err)
			}

			seen := make(map[string]int, len(grants))
			for _, g := range grants {
				if isVictim(g) {
					t.Errorf("revoked grant resurrected: %+v", g)
				}
				seen[g.Target]++
			}
			// Every adder's grant must be present exactly once (no lost update,
			// no duplicate), and nothing else should remain.
			if len(grants) != tt.adders {
				t.Fatalf("final grant count = %d, want %d (adds lost or duplicated): %+v", len(grants), tt.adders, grants)
			}
			for i := 0; i < tt.adders; i++ {
				target := fmt.Sprintf("u%d@example.com", i)
				if seen[target] != 1 {
					t.Errorf("grant %s present %d times, want 1", target, seen[target])
				}
			}
		})
	}
}

// TestCopyMetaKeepOwner pins the overwrite-copy metadata write: the source's
// fields come across but the target keeps the owner it is given, a source with
// no metadata leaves only that owner, and a corrupt source fails rather than
// resetting the target to defaults.
func TestCopyMetaKeepOwner(t *testing.T) {
	canvasesDir, metaDir := t.TempDir(), t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "from", "Src", "d", "", Ref{Address: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := AddGrant(metaDir, "from", Grant{Kind: GrantEveryone}); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(canvasesDir, metaDir, "to", "Dst", "", "", Ref{Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}

	if err := CopyMetaKeepOwner(metaDir, "from", "to", Ref{Address: "alice@example.com"}, nil); err != nil {
		t.Fatal(err)
	}
	info, err := Get(canvasesDir, metaDir, "to")
	if err != nil {
		t.Fatal(err)
	}
	if info.Owner.Address != "alice@example.com" || info.Title != "Src" || len(info.Grants) != 1 {
		t.Errorf("to = owner %q title %q grants %v, want alice / Src / the source's grant", info.Owner.Address, info.Title, info.Grants)
	}

	if _, err := Create(canvasesDir, metaDir, "bare", "", "", "", Ref{}); err != nil {
		t.Fatal(err)
	}
	if err := CopyMetaKeepOwner(metaDir, "bare", "to", Ref{Address: "alice@example.com"}, nil); err != nil {
		t.Fatal(err)
	}
	if info, _ := Get(canvasesDir, metaDir, "to"); info.Owner.Address != "alice@example.com" || info.Title != "" {
		t.Errorf("to after bare copy = owner %q title %q, want alice and no title", info.Owner.Address, info.Title)
	}

	if err := os.WriteFile(filepath.Join(metaDir, "from.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CopyMetaKeepOwner(metaDir, "from", "to", Ref{Address: "alice@example.com"}, nil); err == nil {
		t.Error("CopyMetaKeepOwner with a corrupt source = nil error, want an error")
	}
	if owner, _, _ := GetOwnerGrants(metaDir, "to"); owner.Address != "alice@example.com" {
		t.Errorf("to owner after failed copy = %q, want alice kept", owner)
	}
}

// TestSetOwnerIfFailsClosedOnUnreadableMeta proves the compare-and-set never
// decides on a metadata file it could not parse: a corrupt file is an error
// and nothing is written, rather than reading as "no owner" and letting the
// write replace a real owner's metadata.
// TestLoadOwnerGrantsFailsClosedOnUnreadableMeta proves the strict reader
// tells a corrupt metadata file from a missing one, where GetOwnerGrants reads
// both as "no owner, no grants".
func TestLoadOwnerGrantsFailsClosedOnUnreadableMeta(t *testing.T) {
	metaDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(metaDir, "c.json"), []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadOwnerGrants(metaDir, "c"); !errors.Is(err, ErrMetaUnreadable) {
		t.Fatalf("LoadOwnerGrants on corrupt meta err = %v, want ErrMetaUnreadable", err)
	}
	owner, grants, err := LoadOwnerGrants(metaDir, "missing")
	if err != nil || owner.Address != "" || grants != nil {
		t.Fatalf("LoadOwnerGrants on missing meta = (%q, %v, %v), want empty and nil", owner, grants, err)
	}
	if err := SetOwner(metaDir, "owned", Ref{Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := AddGrant(metaDir, "owned", Grant{Kind: GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	owner, grants, err = LoadOwnerGrants(metaDir, "owned")
	if err != nil || owner.Address != "alice@example.com" || len(grants) != 1 || grants[0].Target != "bob@example.com" {
		t.Fatalf("LoadOwnerGrants = (%q, %v, %v), want alice with bob's grant", owner, grants, err)
	}
}

func TestSetOwnerIfFailsClosedOnUnreadableMeta(t *testing.T) {
	metaDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(metaDir, "c.json"), []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	called := false
	_, swapped, err := SetOwnerIf(metaDir, "c", Ref{Address: "bob@example.com"}, func(Ref) bool { called = true; return true })
	if err == nil || swapped || called {
		t.Fatalf("SetOwnerIf on corrupt meta = swapped %v err %v allow-called %v, want an error and no decision", swapped, err, called)
	}
	if b, _ := os.ReadFile(filepath.Join(metaDir, "c.json")); string(b) != "{corrupt" {
		t.Errorf("meta file rewritten to %q, want it untouched", b)
	}

	// A missing file is genuinely ownerless and may be given an owner.
	prev, swapped, err := SetOwnerIf(metaDir, "fresh", Ref{Address: "bob@example.com"}, func(cur Ref) bool { return cur.Address == "" })
	if err != nil || !swapped || prev.Address != "" {
		t.Fatalf("SetOwnerIf on missing meta = prev %q swapped %v err %v, want \"\", true, nil", prev, swapped, err)
	}
}

// TestSetOwnerIfRecordsPreviousOwner proves an owner change records the owner
// it replaced, keeps the grants, and that a no-op write (same owner) leaves the
// recorded previous owner alone. An overwrite copy keeps the TARGET's previous
// owner rather than carrying the source's.
func TestSetOwnerIfRecordsPreviousOwner(t *testing.T) {
	canvasesDir, metaDir := t.TempDir(), t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "c", "T", "", "", Ref{Address: "admin"}); err != nil {
		t.Fatal(err)
	}
	if err := AddGrant(metaDir, "c", Grant{Kind: GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	prev, swapped, err := SetOwnerIf(metaDir, "c", Ref{Address: "alice@example.com"}, func(cur Ref) bool { return cur.Address == "admin" })
	if err != nil || !swapped || prev.Address != "admin" {
		t.Fatalf("SetOwnerIf = %q, %v, %v; want admin, true, nil", prev, swapped, err)
	}
	info, err := Get(canvasesDir, metaDir, "c")
	if err != nil {
		t.Fatal(err)
	}
	if info.Owner.Address != "alice@example.com" || info.PreviousOwner.Address != "admin" || info.Title != "T" {
		t.Errorf("after change: owner %q previous %q title %q; want alice, admin, T", info.Owner.Address, info.PreviousOwner.Address, info.Title)
	}
	if len(info.Grants) != 1 || info.Grants[0].Target != "bob@example.com" {
		t.Errorf("grants after change = %+v, want bob's kept", info.Grants)
	}
	if _, swapped, err := SetOwnerIf(metaDir, "c", Ref{Address: "alice@example.com"}, func(Ref) bool { return true }); err != nil || !swapped {
		t.Fatalf("same-owner SetOwnerIf = %v, %v", swapped, err)
	}
	if info, _ := Get(canvasesDir, metaDir, "c"); info.PreviousOwner.Address != "admin" {
		t.Errorf("previous owner after a same-owner write = %q, want admin kept", info.PreviousOwner.Address)
	}

	if _, err := Create(canvasesDir, metaDir, "src", "", "", "", Ref{Address: "carol@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SetOwnerIf(metaDir, "src", Ref{Address: "dave@example.com"}, func(Ref) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if err := CopyMetaKeepOwner(metaDir, "src", "c", Ref{Address: "alice@example.com"}, nil); err != nil {
		t.Fatal(err)
	}
	if info, _ := Get(canvasesDir, metaDir, "c"); info.Owner.Address != "alice@example.com" || info.PreviousOwner.Address != "admin" {
		t.Errorf("after an overwrite copy: owner %q previous %q; want alice and the target's own admin", info.Owner.Address, info.PreviousOwner.Address)
	}
}

// TestPreviousOwnerIsTheCanvasesOwnHistory: a re-create (a re-push, or a create
// on an existing id) keeps the recorded previous owner, and a copy onto another
// canvas does not carry the source's -- that move happened to the source.
func TestPreviousOwnerIsTheCanvasesOwnHistory(t *testing.T) {
	for name, create := range map[string]func(canvasesDir, metaDir, id, title, description, icon string, owner Ref) (string, error){
		"Create": Create, "CreateStrict": CreateStrict,
	} {
		t.Run(name, func(t *testing.T) {
			canvasesDir, metaDir := t.TempDir(), t.TempDir()
			if _, err := create(canvasesDir, metaDir, "c", "", "", "", Ref{Address: "admin"}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := SetOwnerIf(metaDir, "c", Ref{Address: "alice@example.com"}, func(Ref) bool { return true }); err != nil {
				t.Fatal(err)
			}
			if _, err := create(canvasesDir, metaDir, "c", "New title", "", "", Ref{Address: "bob@example.com"}); err != nil {
				t.Fatal(err)
			}
			info, err := Get(canvasesDir, metaDir, "c")
			if err != nil {
				t.Fatal(err)
			}
			if info.Owner.Address != "alice@example.com" || info.PreviousOwner.Address != "admin" || info.Title != "New title" {
				t.Errorf("after a re-create: owner %q previous %q title %q; want alice, admin, New title", info.Owner.Address, info.PreviousOwner.Address, info.Title)
			}
		})
	}

	canvasesDir, metaDir := t.TempDir(), t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "src", "Src", "", "", Ref{Address: "admin"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SetOwnerIf(metaDir, "src", Ref{Address: "alice@example.com"}, func(Ref) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if err := CopyMeta(metaDir, "src", "dst"); err != nil {
		t.Fatal(err)
	}
	m, err := readMetaStrict(metaDir, "dst")
	if err != nil {
		t.Fatal(err)
	}
	if m.Owner != "alice@example.com" || m.Title != "Src" || m.PreviousOwner != "" {
		t.Errorf("copy: owner %q title %q previous %q; want alice, Src and no previous owner", m.Owner, m.Title, m.PreviousOwner)
	}
}

// TestCreateStrictRefusesUnreadableMeta: CreateStrict never reads a corrupt
// metadata file as "no owner yet" -- it errors and leaves the file as it was.
// Create keeps its lenient read (the local daemon's behavior).
func TestCreateStrictRefusesUnreadableMeta(t *testing.T) {
	canvasesDir, metaDir := t.TempDir(), t.TempDir()
	path := filepath.Join(metaDir, "c.json")
	if err := os.WriteFile(path, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateStrict(canvasesDir, metaDir, "c", "", "", "", Ref{Address: "alice@example.com"}); !errors.Is(err, ErrMetaUnreadable) {
		t.Errorf("CreateStrict over corrupt metadata = %v, want ErrMetaUnreadable", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "{corrupt" {
		t.Errorf("metadata after a refused CreateStrict = %q, want it untouched", got)
	}
	if _, err := Create(canvasesDir, metaDir, "c", "", "", "", Ref{Address: "alice@example.com"}); err != nil {
		t.Errorf("Create over corrupt metadata = %v, want the lenient read to proceed", err)
	}
}

// TestTransferOwnerIfDropsLinks: a change of author drops the canvas's share
// links in the same write and keeps every other grant; a refused swap writes
// nothing.
func TestTransferOwnerIfDropsLinks(t *testing.T) {
	canvasesDir, metaDir := t.TempDir(), t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "c", "", "", "", Ref{Address: "admin"}); err != nil {
		t.Fatal(err)
	}
	for _, g := range []Grant{{Kind: GrantUser, Target: "bob@example.com"}, {Kind: GrantLink, LinkID: "l"}, {Kind: GrantGroup, Target: "team"}, {Kind: GrantEveryone}} {
		if err := AddGrant(metaDir, "c", g); err != nil {
			t.Fatal(err)
		}
	}
	grants, swapped, err := TransferOwnerIf(metaDir, "c", Ref{Address: "alice@example.com"}, func(cur Ref) bool { return cur.Address == "nobody" })
	if err != nil || swapped || len(grants) != 4 {
		t.Fatalf("refused TransferOwnerIf = %d grants, %v, %v; want all 4, false, nil", len(grants), swapped, err)
	}
	grants, swapped, err = TransferOwnerIf(metaDir, "c", Ref{Address: "alice@example.com"}, func(cur Ref) bool { return cur.Address == "admin" })
	if err != nil || !swapped {
		t.Fatalf("TransferOwnerIf = %v, %v", swapped, err)
	}
	_, stored, _ := GetOwnerGrants(metaDir, "c")
	for _, gs := range [][]Grant{grants, stored} {
		if len(gs) != 3 {
			t.Errorf("grants = %+v, want user, group and everyone", gs)
		}
		for _, g := range gs {
			if g.Kind == GrantLink {
				t.Errorf("link grant survived the transfer: %+v", g)
			}
		}
	}
}

// TestMetaWritesRefuseUnreadableMeta: a grant or owner write over metadata
// that cannot be parsed fails and leaves the file as it is. Read leniently,
// the file would come back empty and the write would erase the owner it
// records.
func TestMetaWritesRefuseUnreadableMeta(t *testing.T) {
	writes := map[string]func(metaDir string) error{
		"AddGrant": func(metaDir string) error { return AddGrant(metaDir, "c", Grant{Kind: GrantEveryone}) },
		"RemoveGrant": func(metaDir string) error {
			_, err := RemoveGrant(metaDir, "c", func(Grant) bool { return true })
			return err
		},
		"SetOwner": func(metaDir string) error { return SetOwner(metaDir, "c", Ref{Address: "admin"}) },
		"CopyMetaKeepOwner onto it": func(metaDir string) error {
			return CopyMetaKeepOwner(metaDir, "src", "c", Ref{Address: "alice@example.com"}, nil)
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			canvasesDir, metaDir := t.TempDir(), t.TempDir()
			if _, err := Create(canvasesDir, metaDir, "src", "", "", "", Ref{Address: "alice@example.com"}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(metaDir, "c.json")
			if err := os.WriteFile(path, []byte("{corrupt"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := write(metaDir); !errors.Is(err, ErrMetaUnreadable) {
				t.Errorf("%s over corrupt metadata = %v, want ErrMetaUnreadable", name, err)
			}
			if got, _ := os.ReadFile(path); string(got) != "{corrupt" {
				t.Errorf("metadata after a refused %s = %q, want it untouched", name, got)
			}
		})
	}
}

// TestCopyMetaKeepOwnerKeepsTargetGrants: with keepTargetGrants reporting
// true for the source's owner, the target keeps its own grants (links
// included) and none of the source's; reporting false, or nil, carries the
// source's as before. The callback is asked about the source's recorded owner.
func TestCopyMetaKeepOwnerKeepsTargetGrants(t *testing.T) {
	canvasesDir, metaDir := t.TempDir(), t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "from", "Src", "", "", Ref{Address: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	for _, g := range []Grant{{Kind: GrantLink, LinkID: "bob-link"}, {Kind: GrantEveryone}} {
		if err := AddGrant(metaDir, "from", g); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Create(canvasesDir, metaDir, "to", "", "", "", Ref{Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := AddGrant(metaDir, "to", Grant{Kind: GrantLink, LinkID: "alice-link"}); err != nil {
		t.Fatal(err)
	}
	var asked string
	if err := CopyMetaKeepOwner(metaDir, "from", "to", Ref{Address: "alice@example.com"}, func(src Ref) bool {
		asked = src.Address
		return true
	}); err != nil {
		t.Fatal(err)
	}
	info, err := Get(canvasesDir, metaDir, "to")
	if err != nil {
		t.Fatal(err)
	}
	if asked != "bob@example.com" {
		t.Errorf("keepTargetGrants asked about %q, want the source's owner bob@example.com", asked)
	}
	if info.Owner.Address != "alice@example.com" || info.Title != "Src" || len(info.Grants) != 1 || info.Grants[0].LinkID != "alice-link" {
		t.Errorf("to = owner %q title %q grants %+v, want alice / Src / only alice's own link", info.Owner.Address, info.Title, info.Grants)
	}
	if err := CopyMetaKeepOwner(metaDir, "from", "to", Ref{Address: "alice@example.com"}, func(Ref) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if info, _ := Get(canvasesDir, metaDir, "to"); len(info.Grants) != 2 {
		t.Errorf("to grants when told not to keep its own = %+v, want the source's two", info.Grants)
	}
}

// TestCopiesNeverCarryTheDeletingMark pins that neither copy carries a
// source's deleting mark onto its target: the mark is the source's own state.
func TestCopiesNeverCarryTheDeletingMark(t *testing.T) {
	copies := map[string]func(metaDir string) error{
		"CopyMeta": func(metaDir string) error { return CopyMeta(metaDir, "src", "dst") },
		"CopyMetaKeepOwner": func(metaDir string) error {
			return CopyMetaKeepOwner(metaDir, "src", "dst", Ref{Address: "alice@example.com"}, nil)
		},
	}
	for name, copyMeta := range copies {
		t.Run(name, func(t *testing.T) {
			metaDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(metaDir, "src.json"),
				[]byte(`{"owner":"alice@example.com","title":"T","deleting_at":"2026-01-02T03:04:05Z"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := copyMeta(metaDir); err != nil {
				t.Fatal(err)
			}
			if deleting, err := Deleting(metaDir, "dst"); err != nil || deleting {
				t.Errorf("Deleting(dst) = %v, %v; want the mark left behind", deleting, err)
			}
		})
	}
}

// TestNewestTombstoneIsTheLastMovedAside pins that NewestTombstone picks the
// directory MoveAside moved last, whatever the random part of the names, so
// putting a canvas back restores its latest contents.
func TestNewestTombstoneIsTheLastMovedAside(t *testing.T) {
	dir := t.TempDir()
	if got, err := NewestTombstone(dir, "c"); err != nil || got != "" {
		t.Fatalf("NewestTombstone with none = %q, %v; want none", got, err)
	}
	var last string
	for i := range 20 {
		if err := os.MkdirAll(Dir(dir, "c"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(Dir(dir, "c"), "n"), []byte{byte('a' + i)}, 0o600); err != nil {
			t.Fatal(err)
		}
		tomb, err := MoveAside(dir, "c")
		if err != nil {
			t.Fatal(err)
		}
		last = tomb
	}
	got, err := NewestTombstone(dir, "c")
	if err != nil || got != last {
		t.Errorf("NewestTombstone = %q, %v; want the last one moved aside, %q", got, err, last)
	}
}

// TestInfoMetaErr: Get and List tell a canvas whose metadata cannot be read
// (MetaErr set, defaults everywhere else) from one with no metadata record at
// all (genuinely ownerless, nil MetaErr), and GetStrict refuses the first.
func TestInfoMetaErr(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(path string) error // nil leaves the canvas with no record
	}{
		{"no record", nil},
		{"corrupt", func(p string) error { return os.WriteFile(p, []byte("{corrupt"), 0o644) }},
		{"null", func(p string) error { return os.WriteFile(p, []byte("null\n"), 0o644) }},
		{"empty file", func(p string) error { return os.WriteFile(p, nil, 0o644) }},
		{"unreadable", func(p string) error { return os.Mkdir(p, 0o755) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canvasesDir, metaDir := t.TempDir(), t.TempDir()
			if _, err := Create(canvasesDir, metaDir, "c", "", "", "", Ref{}); err != nil {
				t.Fatal(err)
			}
			if tc.damage != nil {
				if err := tc.damage(metaPath(metaDir, "c")); err != nil {
					t.Fatal(err)
				}
			}
			got, err := Get(canvasesDir, metaDir, "c")
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			list, err := List(canvasesDir, metaDir)
			if err != nil || len(list) != 1 {
				t.Fatalf("List = %+v, %v; want the one canvas", list, err)
			}
			for from, info := range map[string]Info{"Get": got, "List": list[0]} {
				if unreadable := errors.Is(info.MetaErr, ErrMetaUnreadable); unreadable != (tc.damage != nil) {
					t.Errorf("%s: MetaErr = %v, want unreadable = %v", from, info.MetaErr, tc.damage != nil)
				}
				if !info.Owner.IsZero() || info.Icon != DefaultIcon("c") {
					t.Errorf("%s: owner %+v icon %q, want defaults", from, info.Owner, info.Icon)
				}
			}
			info, err := GetStrict(canvasesDir, metaDir, "c")
			switch {
			case tc.damage == nil && (err != nil || info.ID != "c"):
				t.Errorf("GetStrict = %+v, %v; want the canvas", info, err)
			case tc.damage != nil && !errors.Is(err, ErrMetaUnreadable):
				t.Errorf("GetStrict error = %v, want ErrMetaUnreadable", err)
			}
			if _, err := GetStrict(canvasesDir, metaDir, "missing"); err == nil || errors.Is(err, ErrMetaUnreadable) {
				t.Errorf("GetStrict of a missing canvas = %v, want a plain not-found error", err)
			}
		})
	}
}

// TestNullMetadataIsUnreadable: a JSON null is a damaged record, not one that
// names no owner, for every strict reader and writer of the file.
func TestNullMetadataIsUnreadable(t *testing.T) {
	metaDir := t.TempDir()
	path := metaPath(metaDir, "c")
	if err := os.WriteFile(path, []byte("null"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func() error{
		"LoadOwnerGrants": func() error { _, _, err := LoadOwnerGrants(metaDir, "c"); return err },
		"SetOwner":        func() error { return SetOwner(metaDir, "c", Ref{Address: "admin"}) },
		"UpdateSubjects": func() error {
			_, err := UpdateSubjects(metaDir, "c", func(*Subjects) bool { return true })
			return err
		},
		"SetOwnerIf": func() error {
			_, _, err := SetOwnerIf(metaDir, "c", Ref{Address: "admin"}, func(Ref) bool { return true })
			return err
		},
		"TransferOwnerIf": func() error {
			_, _, err := TransferOwnerIf(metaDir, "c", Ref{Address: "admin"}, func(Ref) bool { return true })
			return err
		},
		"AddGrant":     func() error { return AddGrant(metaDir, "c", Grant{Kind: GrantEveryone}) },
		"RemoveGrant":  func() error { _, err := RemoveGrant(metaDir, "c", func(Grant) bool { return true }); return err },
		"MarkDeleting": func() error { return MarkDeleting(metaDir, "c") },
		"CreateStrict": func() error {
			_, err := CreateStrict(t.TempDir(), metaDir, "c", "", "", "", Ref{Address: "admin"})
			return err
		},
		"CopyMetaKeepOwner onto it": func() error { return CopyMetaKeepOwner(metaDir, "missing", "c", Ref{Address: "admin"}, nil) },
		"CopyMetaKeepOwner from it": func() error { return CopyMetaKeepOwner(metaDir, "c", "to", Ref{Address: "admin"}, nil) },
	} {
		if err := run(); err == nil {
			t.Errorf("%s took a null record for an ownerless one", name)
		}
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "null" {
		t.Errorf("record = %q (err %v), want it untouched", got, err)
	}
}
