package canvasdata

import (
	"os"
	"path/filepath"
	"testing"
)

// TestStash: a canvas's data goes away whole and comes back whole, under another
// ID too, and what is saved under the old ID meanwhile is neither's.
func TestStash(t *testing.T) {
	for _, to := range []string{"c", "d"} {
		t.Run(to, func(t *testing.T) {
			meta, away := t.TempDir(), filepath.Join(t.TempDir(), "meta")
			s := New(meta)
			shared, viewer := Bucket{Scope: Shared}, Bucket{Scope: Viewer, Viewer: viewerA}
			mustSet(t, s, "c", shared, "k", "1")
			mustSet(t, s, "c", viewer, "mine", "2")
			applyLocal(t, s, viewerA, `["a","1"]`+"\n")

			if err := s.Stash("c", away, "c"); err != nil {
				t.Fatal(err)
			}
			for _, s := range []*Store{s, New(meta)} {
				if entries, err := s.Bind("c", shared).List(); err != nil || len(entries) != 0 || s.Holds("c") || localLog(t, s, viewerA) != "" {
					t.Fatalf("still there: %v, %v, %v", entries, err, s.Holds("c"))
				}
			}
			if to == "d" {
				mustSet(t, s, "c", shared, "k", `"new"`)
			}
			if err := s.Stash("nothing", away, "nothing"); err != nil {
				t.Errorf("a canvas without data: %v", err)
			}

			if err := s.Unstash(away, "c", to); err != nil {
				t.Fatal(err)
			}
			if err := s.Unstash(away, "c", to); err != nil { // as after a crash
				t.Errorf("again: %v", err)
			}
			for _, s := range []*Store{s, New(meta)} {
				if got := value(t, s, to, shared, "k") + value(t, s, to, viewer, "mine"); got != "12" {
					t.Errorf("back = %q", got)
				}
				if _, err := os.Stat(s.localPath(to, viewerA, ".log")); err != nil {
					t.Errorf("localStorage: %v", err)
				}
			}
			if to == "d" {
				if got := value(t, s, "c", shared, "k"); got != `"new"` {
					t.Errorf("the ID's new data = %s", got)
				}
			}
		})
	}
}

func TestUnstashRestoresViewerDataOverPurgeTombstone(t *testing.T) {
	for _, clearFirst := range []bool{true, false} {
		name := "resume"
		if clearFirst {
			name = "fresh"
		}
		t.Run(name, func(t *testing.T) {
			s := New(t.TempDir())
			away := t.TempDir()
			viewer := Bucket{Scope: Viewer, Viewer: viewerA}
			mustSet(t, s, "c", viewer, "mine", "2")
			if err := s.Stash("c", away, "c"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(s.path("c"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if clearFirst {
				if err := s.ClearForCreate("c"); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(s.path("c")); !os.IsNotExist(err) {
					t.Fatalf("cleared ID still has a tombstone: %v", err)
				}
			}
			if err := s.Unstash(away, "c", "c"); err != nil {
				t.Fatal(err)
			}
			if got := value(t, s, "c", viewer, "mine"); got != "2" {
				t.Errorf("restored viewer value = %q", got)
			}
		})
	}
}

// TestStashNeverKeepsWhatWasPurged: data somebody lost the right to, that the
// disk wouldn't let go of, doesn't come back with the canvas.
func TestStashNeverKeepsWhatWasPurged(t *testing.T) {
	meta, away := t.TempDir(), filepath.Join(t.TempDir(), "meta")
	s := New(meta)
	mustSet(t, s, "c", Bucket{Scope: Shared}, "k", "1")
	if err := s.Hold("c", func(h Held) error { h.FailClosed(); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.Stash("c", away, "c"); err != nil {
		t.Fatal(err)
	}
	if New(away).Holds("c") || New(meta).Holds("c") {
		t.Error("the purged data is still there")
	}
}

func value(t *testing.T, s *Store, id string, b Bucket, key string) string {
	t.Helper()
	got, _, err := s.Bind(id, b).Get(key)
	if err != nil {
		t.Fatalf("get %s of %s: %v", key, id, err)
	}
	return string(got.RawMessage)
}
