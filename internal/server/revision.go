package server

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/snapshot"
	"github.com/jedwards1230/scrim/internal/telemetry"
)

const undoLimit = 20

// undoBytes caps what one canvas's automatic snapshots add to the disk. The
// newest is kept whatever its size: it is the undo of the write that made it.
// A variable so a test can lower it.
var undoBytes int64 = 250 << 20

// The snapshot and sibling record are removed together on delete or id reuse.
type canvasChange struct {
	id, base, result string
	undo             snapshot.Entry
	// keeps is whose page tool approval lasts through this change, "" for nobody.
	keeps string
	// writer is the account that makes the change, "" if it is no person's, and
	// writers who wrote the canvas once it is made (pageauthors.go).
	writer  string
	writers writers
	// continues is the record of an earlier save whose snapshot this one
	// shares (continueEdit); nil when undo is this change's own.
	continues *snapshot.Revision
}

// startChange runs under the destination lock after checkCanvasVersion. Every
// accepted If-Match names that exact base, including mandatory Editor writes.
// Push and post decide separately whether bytes are being overwritten. What a
// person typed in the browser is saved from any other write too: nobody but the
// hub has a copy of it.
func (s *Server) startChange(w http.ResponseWriter, r *http.Request, id, base, operation string) (canvasChange, bool) {
	return s.startChangeWithUndo(w, r, id, base, operation, r.Header.Get("If-Match") != "" || s.editedInBrowser(id))
}

// startChangeWithUndo is startChange for a caller that decides itself whether
// the live files need an automatic snapshot. A write whose snapshot cannot be
// saved is refused with the live files untouched.
func (s *Server) startChangeWithUndo(w http.ResponseWriter, r *http.Request, id, base, operation string, automatic bool) (canvasChange, bool) {
	var before writers
	if base != "" {
		before = readWriters(s.writersPath(id), base)
	}
	change := canvasChange{id: id, base: base, result: rand.Text(), keeps: s.keepsApproval(r, id, operation), writer: claimsFrom(r.Context()).Account}
	change.writers = writersAfter(operation, before, change.writer)
	if automatic || (base != "" && (operation == "copy" || operation == "revert")) {
		label := "pre" + strings.TrimPrefix(operation, "file.")
		create := snapshot.Create
		var record snapshot.Revision
		if automatic {
			// Same credential-bound, opaque principal and safe display labels
			// as comments. No actor or operation comes from the payload.
			actor, ok := s.reviewer(r)
			if !ok {
				writeJSONError(w, http.StatusForbidden, "could not verify the writer")
				return canvasChange{}, false
			}
			record = snapshot.Revision{Base: base, Result: change.result, Operation: operation,
				Actor: snapshot.RevisionActor{Principal: actor.principal, Author: actor.author, Agent: actor.agent}}
			if path := r.PathValue("path"); path != "" {
				record.Path = filepath.ToSlash(filepath.Clean(path))
			}
			if operation == editorSave {
				if continued, ok := s.continueEdit(time.Now(), id, base, change.result, record.Actor, record.Path); ok {
					if err := s.storeCanvasVersion(id, change.result); err != nil {
						versionFailed(w, err)
						return canvasChange{}, false
					}
					continued.keeps, continued.writer, continued.writers = change.keeps, change.writer, change.writers
					return continued, true
				}
			}
			create = snapshot.CreateUndo
		}
		saved := telemetry.Step(r.Context(), "save the previous canvas")
		entry, err := create(canvas.Dir(s.canvasesDir, id), s.cfg.VersionsDir(), id, label)
		saved()
		if err == nil && automatic {
			var data []byte
			if data, err = json.Marshal(record); err == nil {
				err = writePrivateMetadata(entry.Dir+".pending", data)
			}
		}
		if err != nil {
			dropUndo(entry)
			logging.Error(logging.CategoryHTTP, fmt.Errorf("preparing canvas recovery: %w", fsCause(err)))
			writeJSONError(w, http.StatusInternalServerError, "saving the previous canvas failed")
			return canvasChange{}, false
		}
		change.undo = entry
		saveWriters(snapshotWritersPath(entry), "", before)
	}
	// Durably invalidate the old validator BEFORE publishing new bytes. A
	// crash may leave unchanged files under a fresh token, never the reverse.
	if err := s.storeCanvasVersion(id, change.result); err != nil {
		dropUndo(change.undo)
		versionFailed(w, err)
		return canvasChange{}, false
	}
	return change, true
}

// Roll back only after the old files are back. If a swap itself cannot be
// undone, keep the safety copy but never promote its pending attribution.
func (s *Server) rollbackChange(change canvasChange) {
	s.restoreCanvasVersion(change.id, change.base)
	if change.continues == nil {
		dropUndo(change.undo)
	}
}

func dropUndo(entry snapshot.Entry) {
	if entry.Dir == "" {
		return
	}
	if err := os.RemoveAll(entry.Dir); err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("removing recovery snapshot: %w", fsCause(err)))
		return
	}
	for _, path := range []string{entry.Dir + ".pending", entry.Dir + ".json", snapshotWritersPath(entry)} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			logging.Error(logging.CategoryHTTP, fmt.Errorf("removing revision: %w", fsCause(err)))
		}
	}
}

// The commit point is the source swap, not subsequent title/grant bookkeeping.
// A stopped or failed swap may leave a usable safety snapshot, never a record
// claiming the change landed. Even a failure publishing the record after the
// swap must not put the old validator back onto the new bytes.
func (s *Server) commitChange(w http.ResponseWriter, change canvasChange) bool {
	saveWriters(s.writersPath(change.id), change.result, change.writers)
	if change.keeps != "" {
		s.carryApproval(change.id, change.keeps)
	}
	// Resolve a loss of trust first; it ends access rather than merely
	// asking the frame to reload. Dispatch rechecks hold this canvas lock.
	s.reconcilePageTools(change.id)
	s.pageToolsChanged(change.id)
	if change.continues != nil {
		if err := recordContinued(change); err != nil {
			logging.Error(logging.CategoryHTTP, fmt.Errorf("extending revision: %w", fsCause(err)))
		}
	} else if change.undo.Automatic() {
		dir := change.undo.Dir
		if err := os.Rename(dir+".pending", dir+".json"); err != nil {
			logging.Error(logging.CategoryHTTP, fmt.Errorf("publishing revision: %w", fsCause(err)))
			writeJSONError(w, http.StatusInternalServerError, "canvas changed but recording the revision failed; review the files before retrying")
			return false
		}
		syncMetadataDir(filepath.Dir(dir))
		s.trimUndo(change)
	}
	setVersionHeader(w, change.result)
	return true
}

// Only automatic safety copies expire. Protect this write's undo even if the
// wall clock stepped backwards. Failed removals are retried on the next save.
func (s *Server) trimUndo(change canvasChange) {
	entries, err := snapshot.List(s.cfg.VersionsDir(), change.id)
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("listing recovery snapshots: %w", fsCause(err)))
		return
	}
	newer := canvas.Dir(s.canvasesDir, change.id)
	size := snapshotBytes(change.undo.Dir, newer)
	newer = change.undo.Dir
	kept := 1
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if !e.Automatic() || e.Name == change.undo.Name {
			continue
		}
		if kept < undoLimit && size <= undoBytes {
			if size += snapshotBytes(e.Dir, newer); size <= undoBytes {
				kept++
				newer = e.Dir
				continue
			}
		}
		// Once one is over a limit, so is everything older.
		dropUndo(e)
	}
}

// snapshotBytes is what dir holds beyond the files it shares with newer, the
// next later version (automatic snapshots hard-link what a write left alone).
// A file it cannot inspect counts as nothing: the count limit still applies.
func snapshotBytes(dir, newer string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if rel, err := filepath.Rel(dir, p); err == nil {
			if other, err := os.Lstat(filepath.Join(newer, rel)); err == nil && os.SameFile(fi, other) {
				return nil
			}
		}
		total += fi.Size()
		return nil
	})
	return total
}

// replacesFiles reports whether swapping staged in for live would lose
// anything: live holds a file, and the two trees differ in a path, a file type
// or a file's bytes. Times and modes don't count, since a push sets its own.
func replacesFiles(live, staged string) (bool, error) {
	files := false
	seen := map[string]bool{}
	differ := false
	err := filepath.WalkDir(live, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(live, p)
		if err != nil {
			return err
		}
		seen[rel] = true
		files = files || !d.IsDir()
		if differ {
			if files {
				return filepath.SkipAll
			}
			return nil
		}
		other, err := os.Lstat(filepath.Join(staged, rel))
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			differ = true
			return nil
		case err != nil:
			return err
		case d.IsDir() && other.IsDir():
			return nil
		case !d.Type().IsRegular() || !other.Mode().IsRegular():
			differ = true // a push stages no links, so one is never the same
			return nil
		}
		same, err := sameBytes(p, filepath.Join(staged, rel))
		differ = !same
		return err
	})
	if err != nil || !files || differ {
		return files && differ, err
	}
	err = filepath.WalkDir(staged, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(staged, p)
		if err == nil && !seen[rel] {
			differ = true
			return filepath.SkipAll
		}
		return err
	})
	return differ, err
}

func sameBytes(a, b string) (bool, error) {
	fa, err := os.Open(a) //nolint:gosec // a file of a canvas the caller holds the lock of
	if err != nil {
		return false, err
	}
	defer fa.Close()      //nolint:errcheck // read-only handle, close error not actionable
	fb, err := os.Open(b) //nolint:gosec // a file of this request's own staging directory
	if err != nil {
		return false, err
	}
	defer fb.Close() //nolint:errcheck // read-only handle, close error not actionable
	ia, err := fa.Stat()
	if err != nil {
		return false, err
	}
	ib, err := fb.Stat()
	if err != nil || ia.Size() != ib.Size() {
		return false, err
	}
	ba, bb := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		na, ea := io.ReadFull(fa, ba)
		nb, eb := io.ReadFull(fb, bb)
		if !bytes.Equal(ba[:na], bb[:nb]) {
			return false, nil
		}
		for _, err := range []error{ea, eb} {
			if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				return false, err
			}
		}
		if ea != nil || eb != nil {
			return true, nil
		}
	}
}

func readRevision(e snapshot.Entry) (*snapshot.Revision, error) {
	data, err := os.ReadFile(e.Dir + ".json") //nolint:gosec // entry from snapshot.List, under this canvas's versions directory
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // interrupted swap: the snapshot alone is still usable
	}
	if err != nil {
		return nil, err
	}
	var record snapshot.Revision
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, err
	}
	return &record, nil
}
