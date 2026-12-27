package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/snapshot"
)

// snapshotResponse is one snapshot entry as returned by the hub machine API.
type snapshotResponse struct {
	Name      string             `json:"name"`
	Timestamp time.Time          `json:"timestamp"`
	Label     string             `json:"label,omitempty"`
	Revision  *snapshot.Revision `json:"revision,omitempty"`
}

// handleListSnapshots serves GET /api/canvases/{id}/snapshots (hub mode only):
// snapshots visible to this caller, newest-first (matching `scrim snaps` and the
// snaps MCP tool). Bearer-gated via withHubGate. A canvas with no snapshots
// returns an empty list, not an error. An id with no canvas is a 404, as for
// revert: snapshots a delete could not remove are nobody's to list.
func (s *Server) handleListSnapshots(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	unlock, ok := s.lockContentRead(w, r, id)
	if !ok {
		return
	}
	defer unlock()
	if _, err := canvas.Gone(s.canvasesDir, id); err != nil {
		// A canvas that cannot be inspected is not known to be gone.
		logging.Error(logging.CategoryHTTP, fmt.Errorf("list snapshots: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "listing snapshots failed")
		return
	}
	if !canvas.Exists(s.canvasesDir, id) {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		return
	}
	entries, err := snapshot.List(s.cfg.VersionsDir(), id)
	if err != nil {
		// Generic on purpose: raw snapshot/os errors can embed server paths.
		writeJSONError(w, http.StatusInternalServerError, "listing snapshots failed")
		return
	}
	// History can identify other writers. Recheck edit rights under the
	// same lock, including on Open hubs where the read gate is network-only.
	w.Header().Set("Cache-Control", "no-store")
	canEdit, _ := s.canIfExists(id, identity.Edit, claimsFrom(r.Context()))
	// snapshot.List returns oldest-first; present newest-first.
	out := make([]snapshotResponse, 0, len(entries))
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		item := snapshotResponse{Name: e.Name, Timestamp: e.Timestamp, Label: e.Label}
		if e.Automatic() {
			if !canEdit {
				continue
			}
			item.Revision, err = readRevision(e)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, "reading canvas revision failed")
				return
			}
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleReadSnapshotFile serves GET
// /api/canvases/{id}/snapshots/{name}/files/{path...} (hub mode only): one file
// as it was in a snapshot, at most maxFileBytes. A snapshot can hold what was
// taken out before the canvas was shared, so it takes Edit, not View: anyone
// who may only view gets the same 404 as for a snapshot that isn't there.
func (s *Server) handleReadSnapshotFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	name, rel := r.PathValue("name"), r.PathValue("path")
	if name == "" || rel == "" { // Resolve reads an empty name as "the latest"
		writeJSONError(w, http.StatusBadRequest, "snapshot name and file path are required")
		return
	}
	f := s.openSnapshotFile(w, r, id, name, rel)
	if f == nil {
		return
	}
	defer f.Close() //nolint:errcheck // read-only handle, close error not actionable
	serveRawFile(w, r, f, maxFileBytes)
}

// openSnapshotFile releases the lock before the file is streamed: a snapshot
// never changes, and one pruned meanwhile stays readable through the handle.
func (s *Server) openSnapshotFile(w http.ResponseWriter, r *http.Request, id, name, rel string) *os.File {
	unlock, ok := s.lockContentRead(w, r, id)
	if !ok {
		return nil
	}
	defer unlock()
	if !canvas.Exists(s.canvasesDir, id) {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		return nil
	}
	may, err := s.canIfExists(id, identity.Edit, claimsFrom(r.Context()))
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("read snapshot file: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "reading the snapshot failed")
		return nil
	}
	var entry snapshot.Entry
	if may {
		entry, err = snapshot.Resolve(s.cfg.VersionsDir(), id, name)
	}
	if !may || err != nil {
		writeJSONError(w, http.StatusNotFound, "no such snapshot, or you may not edit this canvas")
		return nil
	}
	return openWithin(w, entry.Dir, rel)
}

// handleCreateSnapshot serves POST /api/canvases/{id}/snapshots (hub mode
// only): it snapshots the canvas's current contents, with an optional {label}
// in the JSON body. Bearer-gated via withHubGate.
func (s *Server) handleCreateSnapshot(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	var body struct {
		Label string `json:"label"`
	}
	// An empty body is valid (no label); only a malformed non-empty body is an
	// error. json.Decode returns io.EOF for an empty body, which we treat as
	// "no label".
	if r.Body != nil {
		// The only expected body is a tiny {"label": ...}; cap it so a client
		// can't stream an arbitrarily large body into the decoder.
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeJSONError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
	}

	// Serialize with handlePush's swap sequence (and the other mutating
	// machine-API handlers) on the same canvas id: snapshotting walks the
	// canvas directory, and a concurrent push renaming it aside mid-walk
	// would yield a torn or empty snapshot. lockForWrite re-checks the gate's
	// authorization under the lock.
	unlock, ok := s.lockForWrite(w, r, identity.Edit, id)
	if !ok {
		return
	}
	defer unlock()

	if !canvas.Exists(s.canvasesDir, id) {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		return
	}
	current, ok := s.checkCanvasVersion(w, r, id, true)
	if !ok {
		return
	}
	entry, err := snapshot.Create(canvas.Dir(s.canvasesDir, id), s.cfg.VersionsDir(), id, body.Label)
	if err != nil {
		// Client errors get client statuses; bodies stay generic (raw
		// snapshot/os errors can embed server paths).
		switch {
		case errors.Is(err, snapshot.ErrInvalidLabel):
			writeJSONError(w, http.StatusBadRequest, "invalid snapshot label")
		case errors.Is(err, snapshot.ErrNotFound):
			writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		default:
			writeJSONError(w, http.StatusInternalServerError, "creating snapshot failed")
		}
		return
	}
	// Snapshotting the files does not change the live content.
	setVersionHeader(w, current)
	writeJSON(w, http.StatusCreated, map[string]string{"name": entry.Name, "dir": entry.Dir, "version": current})
}

// handleRevertSnapshot serves POST /api/canvases/{id}/snapshots/{name}/revert
// (hub mode only). As in snapshot.RevertWithSafety, resolve before taking
// the safety snapshot. On guarded writes that same snapshot is the undo.
func (s *Server) handleRevertSnapshot(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := r.PathValue("name")
	if name == "" {
		writeJSONError(w, http.StatusBadRequest, "snapshot name is required")
		return
	}

	// Serialize with handlePush's swap sequence (and the other mutating
	// machine-API handlers) on the same canvas id: the revert's own
	// rename-aside/rename-in swap must not interleave with a push's.
	// lockForWrite re-checks the gate's authorization under the lock.
	unlock, ok := s.lockForWrite(w, r, identity.Edit, id)
	if !ok {
		return
	}
	defer unlock()

	// A revert restores content, not a canvas: reverting an id whose canvas is
	// gone would recreate it without metadata -- ownerless, which reads as
	// admin-owned, a canvas nobody signed in owns. The gate lets a write to a
	// missing id through on the promise that the handler 404s; keep it.
	if !canvas.Exists(s.canvasesDir, id) {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		return
	}

	current, ok := s.checkCanvasVersion(w, r, id, true)
	if !ok {
		return
	}
	versions := s.cfg.VersionsDir()
	if _, err := snapshot.Resolve(versions, id, name); err != nil {
		revertFailed(w, err)
		return
	}
	change, ok := s.startChange(w, r, id, current, "revert")
	if !ok {
		return
	}
	if _, err := snapshot.Revert(canvas.Dir(s.canvasesDir, id), versions, id, name); err != nil {
		if errors.Is(err, snapshot.ErrNotPutBack) {
			s.restoreCanvasVersion(id, current) // keep every recovery copy
		} else {
			s.rollbackChange(change)
		}
		revertFailed(w, err)
		return
	}
	if s.commitChange(w, change) {
		writeJSON(w, http.StatusOK, map[string]string{"reverted": id, "snapshot": name, "version": change.result})
	}
}

func revertFailed(w http.ResponseWriter, err error) {
	// A missing snapshot is the client's error (404); everything else --
	// invalid name shapes included -- stays a generic 500 with no server
	// paths in the body.
	if errors.Is(err, snapshot.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "no such snapshot")
		return
	}
	logging.Error(logging.CategoryHTTP, fmt.Errorf("revert canvas: %w", fsCause(err)))
	if errors.Is(err, snapshot.ErrNotPutBack) {
		// The previous contents are a tombstone, which keeps the id its
		// owner's and is put back by the owner's next push or create
		// (putBackSetAside).
		logging.Error(logging.CategoryHTTP, snapshot.ErrNotPutBack)
		writeJSONError(w, http.StatusInternalServerError, "revert failed, and the canvas's previous contents could not be put back; they are kept aside, and its owner's next push or create puts them back")
		return
	}
	writeJSONError(w, http.StatusInternalServerError, "revert failed (invalid name?)")
}
