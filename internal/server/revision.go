package server

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/snapshot"
)

const undoLimit = 20

// The snapshot and sibling record are removed together on delete or id reuse.
type canvasChange struct {
	id, base, result string
	undo             snapshot.Entry
}

// startChange runs under the destination lock after checkCanvasVersion. Every
// accepted If-Match names that exact base, including mandatory Editor writes.
// Unconditional writes keep only the existing copy/revert safety snapshots.
func (s *Server) startChange(w http.ResponseWriter, r *http.Request, id, base, operation string) (canvasChange, bool) {
	change := canvasChange{id: id, base: base, result: rand.Text()}
	guarded := r.Header.Get("If-Match") != ""
	if guarded || (base != "" && (operation == "copy" || operation == "revert")) {
		label := "pre" + strings.TrimPrefix(operation, "file.")
		create := snapshot.Create
		var record snapshot.Revision
		if guarded {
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
			create = snapshot.CreateUndo
		}
		entry, err := create(canvas.Dir(s.canvasesDir, id), s.cfg.VersionsDir(), id, label)
		if err == nil && guarded {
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
	dropUndo(change.undo)
}

func dropUndo(entry snapshot.Entry) {
	if entry.Dir == "" {
		return
	}
	if err := os.RemoveAll(entry.Dir); err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("removing recovery snapshot: %w", fsCause(err)))
		return
	}
	if entry.Automatic() {
		for _, suffix := range []string{".pending", ".json"} {
			if err := os.Remove(entry.Dir + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				logging.Error(logging.CategoryHTTP, fmt.Errorf("removing revision: %w", fsCause(err)))
			}
		}
	}
}

// The commit point is the source swap, not subsequent title/grant bookkeeping.
// A stopped or failed swap may leave a usable safety snapshot, never a record
// claiming the change landed. Even a failure publishing the record after the
// swap must not put the old validator back onto the new bytes.
func (s *Server) commitChange(w http.ResponseWriter, change canvasChange) bool {
	if change.undo.Automatic() {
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
	kept := 1
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if !e.Automatic() || e.Name == change.undo.Name {
			continue
		}
		if kept < undoLimit {
			kept++
		} else {
			dropUndo(e)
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
