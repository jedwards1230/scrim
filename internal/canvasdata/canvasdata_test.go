package canvasdata

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var (
	shared = Bucket{Scope: Shared}
	alice  = Bucket{Scope: Viewer, Viewer: "alice@example.com"}
	bob    = Bucket{Scope: Viewer, Viewer: "bob@example.com"}
)

func mustSet(t *testing.T, s *Store, id string, b Bucket, key, value string) {
	t.Helper()
	if err := s.Set(id, b, key, []byte(value), nil); err != nil {
		t.Fatalf("Set(%s, %v, %s): %v", id, b, key, err)
	}
}

func get(t *testing.T, s *Store, id string, b Bucket, key string) (string, bool) {
	t.Helper()
	v, ok, err := s.Get(id, b, key)
	if err != nil {
		t.Fatalf("Get(%s, %v, %s): %v", id, b, key, err)
	}
	return string(v), ok
}

func TestMissingFileIsEmpty(t *testing.T) {
	s := New(t.TempDir())
	if _, ok := get(t, s, "demo", shared, "k"); ok {
		t.Fatal("Get on a canvas with no data file found a value")
	}
	keys, err := s.List("demo", alice)
	if err != nil || len(keys) != 0 {
		t.Fatalf("List = %v, %v; want empty, nil", keys, err)
	}
}

func TestRoundTripPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	mustSet(t, s, "demo", shared, "title", `{ "a" : [1, 2] }`)
	mustSet(t, s, "demo", alice, "theme", `"dark"`)

	s2 := New(dir) // a hub restart: nothing in memory
	if v, ok := get(t, s2, "demo", shared, "title"); !ok || v != `{"a":[1,2]}` {
		t.Fatalf("shared title after restart = %q, %v; want the compacted value", v, ok)
	}
	if v, ok := get(t, s2, "demo", alice, "theme"); !ok || v != `"dark"` {
		t.Fatalf("alice theme after restart = %q, %v", v, ok)
	}
}

func TestScopesAndCanvasesAreIsolated(t *testing.T) {
	s := New(t.TempDir())
	mustSet(t, s, "a", shared, "k", `"a-shared"`)
	mustSet(t, s, "a", alice, "k", `"a-alice"`)
	mustSet(t, s, "b", shared, "k", `"b-shared"`)

	cases := []struct {
		id     string
		b      Bucket
		want   string
		wantOK bool
	}{
		{"a", shared, `"a-shared"`, true},
		{"a", alice, `"a-alice"`, true},
		{"a", bob, "", false},
		{"b", shared, `"b-shared"`, true},
		{"b", alice, "", false},
		{"c", shared, "", false},
	}
	for _, c := range cases {
		if v, ok := get(t, s, c.id, c.b, "k"); v != c.want || ok != c.wantOK {
			t.Errorf("Get(%s, %v) = %q, %v; want %q, %v", c.id, c.b, v, ok, c.want, c.wantOK)
		}
	}
}

func TestCorruptFileFailsClosedForThatCanvasOnly(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "good", shared, "k", `1`)
	if err := os.WriteFile(filepath.Join(meta, DirName, "bad.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	s = New(meta)
	if _, _, err := s.Get("bad", shared, "k"); !IsUnavailable(err) {
		t.Fatalf("Get on a corrupt file err = %v, want the fail-closed error", err)
	}
	if err := s.Set("bad", shared, "k", []byte(`2`), nil); !IsUnavailable(err) {
		t.Fatalf("Set on a corrupt file err = %v, want the fail-closed error", err)
	}
	// The corrupt file was not overwritten by the refused write.
	if data, _ := os.ReadFile(filepath.Join(meta, DirName, "bad.json")); string(data) != "{not json" {
		t.Fatalf("corrupt file was rewritten to %q", data)
	}
	if v, ok := get(t, s, "good", shared, "k"); !ok || v != "1" {
		t.Fatalf("an unrelated canvas was affected: %q, %v", v, ok)
	}

	// Deleting the canvas is the recovery: the error clears with the file.
	if err := s.DeleteCanvas("bad"); err != nil {
		t.Fatalf("DeleteCanvas: %v", err)
	}
	if _, ok := get(t, s, "bad", shared, "k"); ok {
		t.Fatal("data survived DeleteCanvas")
	}
}

func TestUnreadableFileFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	meta := t.TempDir()
	if err := os.MkdirAll(filepath.Join(meta, DirName), 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(meta, DirName, "locked.json")
	if err := os.WriteFile(p, []byte(`{}`), 0o000); err != nil {
		t.Fatal(err)
	}
	if _, _, err := New(meta).Get("locked", shared, "k"); !IsUnavailable(err) {
		t.Fatalf("Get on an unreadable file err = %v, want the fail-closed error", err)
	}
}

func TestValidation(t *testing.T) {
	s := New(t.TempDir())
	cases := []struct {
		name    string
		id      string
		b       Bucket
		key     string
		value   string
		wantErr error
	}{
		{"ok", "demo", shared, "a.b:c-d_e", `1`, nil},
		{"empty key", "demo", shared, "", `1`, ErrInvalidKey},
		{"dot key", "demo", shared, ".", `1`, ErrInvalidKey},
		{"dotdot key", "demo", shared, "..", `1`, ErrInvalidKey},
		{"slash key", "demo", shared, "a/b", `1`, ErrInvalidKey},
		{"space key", "demo", shared, "a b", `1`, ErrInvalidKey},
		{"long key", "demo", shared, strings.Repeat("k", MaxKeyLen+1), `1`, ErrInvalidKey},
		{"max key", "demo", shared, strings.Repeat("k", MaxKeyLen), `1`, nil},
		{"bad scope", "demo", Bucket{Scope: "global"}, "k", `1`, ErrInvalidScope},
		{"viewer without viewer", "demo", Bucket{Scope: Viewer}, "k", `1`, ErrInvalidScope},
		{"not json", "demo", shared, "k", `{`, ErrInvalidValue},
		{"empty value", "demo", shared, "k", ``, ErrInvalidValue},
		{"too large", "demo", shared, "k", `"` + strings.Repeat("x", MaxValueBytes) + `"`, ErrValueTooLarge},
		{"max depth", "demo", shared, "k", strings.Repeat("[", MaxValueDepth) + strings.Repeat("]", MaxValueDepth), nil},
		{"too deep", "demo", shared, "k", strings.Repeat("[", MaxValueDepth+1) + strings.Repeat("]", MaxValueDepth+1), ErrInvalidValue},
		{"too deep objects", "demo", shared, "k", strings.Repeat(`{"a":`, MaxValueDepth+1) + `1` + strings.Repeat("}", MaxValueDepth+1), ErrInvalidValue},
		{"brackets in strings are not depth", "demo", shared, "k", `"\"` + strings.Repeat("[{", 100) + `"`, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := s.Set(c.id, c.b, c.key, []byte(c.value), nil)
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("Set err = %v, want %v", err, c.wantErr)
			}
		})
	}
	if err := s.Set("../x", shared, "k", []byte(`1`), nil); err == nil {
		t.Fatal("Set accepted an invalid canvas id")
	}
}

func TestQuotas(t *testing.T) {
	t.Run("keys per bucket", func(t *testing.T) {
		s := New(t.TempDir())
		for i := range MaxKeysPerBucket {
			mustSet(t, s, "demo", shared, "k"+itoa(i), `1`)
		}
		if err := s.Set("demo", shared, "one-more", []byte(`1`), nil); !errors.Is(err, ErrQuota) {
			t.Fatalf("key %d err = %v, want ErrQuota", MaxKeysPerBucket+1, err)
		}
		// Overwriting an existing key is not a new key.
		mustSet(t, s, "demo", shared, "k0", `2`)
		// The cap is per bucket: another viewer is unaffected.
		mustSet(t, s, "demo", alice, "one-more", `1`)
	})

	t.Run("bytes per bucket", func(t *testing.T) {
		s := New(t.TempDir())
		big := `"` + strings.Repeat("x", MaxValueBytes-2) + `"`
		n := MaxBucketBytes / (MaxValueBytes + 2)
		for i := range n {
			mustSet(t, s, "demo", shared, "b"+itoa(i), big)
		}
		if err := s.Set("demo", shared, "overflow", []byte(big), nil); !errors.Is(err, ErrQuota) {
			t.Fatalf("bucket overflow err = %v, want ErrQuota", err)
		}
		// Shrinking a value always fits.
		mustSet(t, s, "demo", shared, "b0", `1`)
	})

	t.Run("bytes per canvas", func(t *testing.T) {
		s := New(t.TempDir())
		big := `"` + strings.Repeat("x", MaxValueBytes-2) + `"`
		perBucket := MaxBucketBytes / (MaxValueBytes + 2)
		var err error
		total := 0
		for v := 0; err == nil && v < 100; v++ {
			b := Bucket{Scope: Viewer, Viewer: "v" + itoa(v) + "@example.com"}
			for i := 0; i < perBucket; i++ {
				if err = s.Set("demo", b, "k"+itoa(i), []byte(big), nil); err != nil {
					break
				}
				total += MaxValueBytes + len("k"+itoa(i))
			}
		}
		if !errors.Is(err, ErrQuota) || !strings.Contains(err.Error(), "canvas") {
			t.Fatalf("canvas overflow err = %v, want the per-canvas ErrQuota", err)
		}
		if total > MaxCanvasBytes {
			t.Fatalf("stored %d bytes, over the %d canvas cap", total, MaxCanvasBytes)
		}
	})
}

func TestAuthorizeRefusalWritesNothing(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	deny := errors.New("denied")
	if err := s.Set("demo", shared, "k", []byte(`2`), func() error { return deny }); !errors.Is(err, deny) {
		t.Fatalf("Set err = %v, want the authorize error", err)
	}
	if _, err := s.Delete("demo", shared, "k", func() error { return deny }); !errors.Is(err, deny) {
		t.Fatalf("Delete err = %v, want the authorize error", err)
	}
	// A refused delete of a MISSING key is refused too, not a silent no-op.
	if _, err := s.Delete("demo", shared, "missing", func() error { return deny }); !errors.Is(err, deny) {
		t.Fatalf("Delete(missing) err = %v, want the authorize error", err)
	}
	if v, _ := get(t, New(meta), "demo", shared, "k"); v != "1" {
		t.Fatalf("value after refused writes = %q, want 1", v)
	}
}

func TestDeleteKeyAndCanvas(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	mustSet(t, s, "demo", alice, "k", `1`)

	removed, err := s.Delete("demo", shared, "k", nil)
	if err != nil || !removed {
		t.Fatalf("Delete = %v, %v; want true, nil", removed, err)
	}
	if removed, _ := s.Delete("demo", shared, "k", nil); removed {
		t.Fatal("second Delete reported a removal")
	}

	if err := s.DeleteCanvas("demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(meta, DirName, "demo.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("data file still present after DeleteCanvas: %v", err)
	}
	if _, ok := get(t, New(meta), "demo", alice, "k"); ok {
		t.Fatal("viewer data survived DeleteCanvas")
	}
}

func TestLastKeyRemovesFile(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", alice, "k", `1`)
	if _, err := s.Delete("demo", alice, "k", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(meta, DirName, "demo.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty canvas data left a file behind: %v", err)
	}
}

func TestFileIsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits")
	}
	meta := t.TempDir()
	mustSet(t, New(meta), "demo", alice, "k", `1`)
	fi, err := os.Stat(filepath.Join(meta, DirName, "demo.json"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("data file mode = %o, want 600", perm)
	}
}

func TestPruneOrphans(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "kept", shared, "k", `1`)
	mustSet(t, s, "gone", shared, "k", `1`)
	stray := filepath.Join(meta, DirName, ".gone-123.json.tmp")
	if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	s = New(meta)
	if err := s.PruneOrphans(func(id string) bool { return id == "kept" }); err != nil {
		t.Fatal(err)
	}
	if _, ok := get(t, s, "kept", shared, "k"); !ok {
		t.Fatal("PruneOrphans removed a live canvas's data")
	}
	if _, ok := get(t, s, "gone", shared, "k"); ok {
		t.Fatal("PruneOrphans kept an orphan's data")
	}
	// Moved aside, not destroyed: the orphan's bytes are still on disk.
	moved, err := filepath.Glob(filepath.Join(meta, DirName, orphanedDir, "gone.*.json"))
	if err != nil || len(moved) != 1 {
		t.Fatalf("orphaned data not quarantined: %v %v", moved, err)
	}
	if data, err := os.ReadFile(moved[0]); err != nil || !strings.Contains(string(data), `"k":1`) {
		t.Fatalf("quarantined data = %q, %v", data, err)
	}
	// A second sweep leaves the quarantine alone.
	if err := s.PruneOrphans(func(id string) bool { return id == "kept" }); err != nil {
		t.Fatal(err)
	}
	if again, _ := filepath.Glob(filepath.Join(meta, DirName, orphanedDir, "*")); len(again) != 1 {
		t.Fatalf("quarantine changed on a second sweep: %v", again)
	}
	if _, err := os.Stat(stray); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("PruneOrphans left a temp file behind")
	}
}

func TestListSortedWithSizes(t *testing.T) {
	s := New(t.TempDir())
	mustSet(t, s, "demo", shared, "b", `"xy"`)
	mustSet(t, s, "demo", shared, "a", `1`)
	keys, err := s.List("demo", shared)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(keys)
	if want := `[{"key":"a","size":2},{"key":"b","size":5}]`; string(got) != want {
		t.Fatalf("List = %s, want %s", got, want)
	}
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

// TestDeleteCanvasFailureFailsClosed proves a data file that cannot be removed
// does not leave the cached document readable: the canvas fails closed.
func TestDeleteCanvasFailureFailsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	dir := filepath.Join(meta, DirName)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := s.DeleteCanvas("demo"); err == nil {
		t.Fatal("DeleteCanvas reported success for a file it could not remove")
	}
	if _, _, err := s.Get("demo", shared, "k"); !IsUnavailable(err) {
		t.Fatalf("Get after a failed delete = %v, want unavailable", err)
	}
}
