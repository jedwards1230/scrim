package canvasuploads

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvasdata"
)

func testUploadStore(t *testing.T) *Store {
	t.Helper()
	meta := t.TempDir()
	if _, ok := freeBytes(meta); !ok {
		t.Skip("filesystem headroom reporting is unavailable")
	}
	s := New(filepath.Join(meta, canvasdata.DirName), filepath.Join(meta, "trash"), func() func() { return func() {} })
	s.scanner = func(context.Context, string) error { return nil }
	s.maxBytes, s.minFree = defaultHubBytes, 1
	return s
}

func writeSizedUpload(t *testing.T, parent string, index int, size int64) {
	t.Helper()
	dir := filepath.Join(parent, fmt.Sprintf("%032x", index))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body, err := os.Create(filepath.Join(dir, bodyFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(body.Truncate(size), body.Close()); err != nil {
		t.Fatal(err)
	}
}

func TestUploadHubQuotaCountsRetainedAndPending(t *testing.T) {
	s := testUploadStore(t)
	s.maxBytes = 100
	live := filepath.Join(s.dataRoot, "one.app", "uploads")
	stashed := filepath.Join(s.trashRoot, "item", "meta", canvasdata.DirName, "one.app", "uploads")
	orphaned := filepath.Join(s.dataRoot, canvasdata.OrphanedDirName, "one.1.app", "uploads")
	writeSizedUpload(t, live, 1, 30)
	writeSizedUpload(t, stashed, 2, 30)
	writeSizedUpload(t, orphaned, 3, 30)
	a, err := s.Reserve("one", "alice", 10)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := s.Reserve("two", "bob", 1); !errors.Is(err, ErrHubQuota) {
		if b != nil {
			b.Close()
		}
		t.Fatalf("reservation at the hub cap: %v", err)
	}
	a.Close()
	b, err := s.Reserve("two", "bob", 10)
	if err != nil {
		t.Fatalf("closing the first reservation did not release its bytes: %v", err)
	}
	b.Close()
	if err := os.RemoveAll(stashed); err != nil {
		t.Fatal(err)
	}
	s.lastCount = time.Now().Add(-recountAfter)
	c, err := s.Reserve("two", "bob", 40)
	if err != nil {
		t.Fatalf("purging trash did not reclaim hub budget: %v", err)
	}
	c.Close()
	s.minFree = math.MaxInt64
	if d, err := s.Reserve("two", "bob", 1); !errors.Is(err, ErrDisk) {
		if d != nil {
			d.Close()
		}
		t.Fatalf("admitting through the free-space reserve: %v", err)
	}
}

func TestUploadCanvasQuotaAtCommit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
		size  int64
	}{
		{"bytes", MaxCanvasBytes / MaxFileBytes, MaxFileBytes},
		{"files", MaxCanvasFiles, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testUploadStore(t)
			dir := filepath.Join(s.dataRoot, "notes.app", "uploads")
			u, err := s.Reserve("notes", "alice", 10)
			if err != nil {
				t.Fatal(err)
			}
			defer u.Close()
			if err := u.Scan(t.Context(), strings.NewReader("key,value\n"), "notes.csv", "text/csv", "alice"); err != nil {
				t.Fatal(err)
			}
			// Fill the canvas after admission: quota is a property of the final
			// state, not of when the body or scanner started.
			for i := range tc.count {
				writeSizedUpload(t, dir, i, tc.size)
			}
			if _, err := u.Publish(t.Context(), dir); !errors.Is(err, ErrCanvasQuota) {
				t.Fatalf("publishing past canvas quota: %v", err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != tc.count {
				t.Fatalf("refused publish left data in the live folder: %d entries, %v", len(entries), err)
			}
		})
	}
}

func TestUploadStartupQuarantineCleanup(t *testing.T) {
	s := testUploadStore(t)
	staged := filepath.Join(s.staging, "pending-interrupted", bodyFile)
	if err := os.MkdirAll(filepath.Dir(staged), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte("incomplete"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCRIM_HUB_UPLOAD_SCANNER", "")
	New(s.dataRoot, s.trashRoot, s.lockMoves)
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("stale quarantine wasn't cleaned while uploads were disabled: %v", err)
	}
}
