package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/dircopy"
	"github.com/jedwards1230/scrim/internal/snapshot"
)

// handleCopyCanvas serves POST /api/canvases/{id}/copy (hub mode only, see
// routes.go): it duplicates canvas {id} into a new canvas named by the JSON
// body's "to" field. The copy is staged in a directory OUTSIDE canvasesDir
// (so the filesystem watcher never fires on individual staged writes) and
// atomically renamed into place -- the same staged-then-swapped discipline
// handlePush uses, so a client sees one clean SSE reload, never a half-copied
// canvas. A target that already exists is a 409 UNLESS "overwrite": true, in
// which case the existing target is snapshotted first (so the overwrite is
// itself undoable) and then replaced. Bearer-gated via withHubGate.
func (s *Server) handleCopyCanvas(w http.ResponseWriter, r *http.Request) {
	from := r.PathValue("id")
	if err := canvas.ValidateID(from); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// The only expected body is a small {"to": ..., "overwrite": ...}; cap it.
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var body struct {
		To        string `json:"to"`
		Overwrite bool   `json:"overwrite"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	to := body.To
	if err := canvas.ValidateID(to); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid target id: "+err.Error())
		return
	}
	if from == to {
		writeJSONError(w, http.StatusBadRequest, "source and target are the same canvas")
		return
	}

	sourceDir := canvas.Dir(s.canvasesDir, from)
	if fi, err := os.Stat(sourceDir); err != nil || !fi.IsDir() {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+from)
		return
	}

	// Lock BOTH canvas ids so the copy can't interleave with a concurrent push
	// to either the source (which would tear the read mid-walk) or the target
	// (which races the swap). lockForWrite acquires them in a fixed order, so
	// two copies touching the same pair can't deadlock, and re-authorizes both
	// under the locks: the gate checked the SOURCE (the path id) before the
	// lock, and the TARGET comes from the body and is checked nowhere else. A
	// copy over an existing canvas replaces its content and metadata, so it
	// needs the same CanWrite any other write to that canvas needs (#135),
	// decided before the 409 so a canvas the caller cannot write answers
	// exactly as any other forbidden write to it would.
	unlock, ok := s.lockForWrite(w, r, from, to)
	if !ok {
		return
	}
	defer unlock()

	targetDir := canvas.Dir(s.canvasesDir, to)
	targetExists := false
	if fi, err := os.Stat(targetDir); err == nil && fi.IsDir() {
		targetExists = true
	}
	// The overwrite keeps the target's owner (CopyMetaKeepOwner below), read
	// here under the same locks the authorization above was decided under.
	var targetOwner string
	if targetExists {
		owner, _, err := canvas.GetOwnerGrants(s.metaDir, to)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to read target canvas owner")
			return
		}
		targetOwner = ownerOrAdmin(owner)
	}
	if targetExists && !body.Overwrite {
		writeJSONError(w, http.StatusConflict, "target canvas already exists: "+to+" (set overwrite to replace it)")
		return
	}
	// A new target must not inherit stored data left under its id; an
	// overwritten one has its data purged once the copy lands (below).
	if !targetExists && !s.clearStorageForCreate(w, to) {
		return
	}

	stagingRoot := filepath.Join(s.cfg.Dir, "push-staging")
	if err := os.MkdirAll(stagingRoot, 0o755); err != nil { //nolint:gosec // staging dir lives under the hub's owner-only data dir
		writeJSONError(w, http.StatusInternalServerError, "preparing staging area: "+err.Error())
		return
	}
	staging, err := os.MkdirTemp(stagingRoot, to+"-copy-*")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "creating staging directory: "+err.Error())
		return
	}
	stagingOwned := true
	defer func() {
		if stagingOwned {
			_ = os.RemoveAll(staging)
		}
	}()

	if err := dircopy.Copy(sourceDir, staging, maxPushBytes, maxPushEntries); err != nil {
		if errors.Is(err, dircopy.ErrTooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "source canvas exceeds the copy size or file-count limit")
			return
		}
		// ErrUnsupported (a symlink/device in the source) and any I/O error
		// stay a generic 500: canvas.Files/push never create such entries, so
		// this is server-side tampering the client can't act on, and the body
		// must not leak paths.
		writeJSONError(w, http.StatusInternalServerError, "copying canvas failed")
		return
	}

	if err := os.MkdirAll(s.canvasesDir, 0o755); err != nil { //nolint:gosec // canvases dir is a user-owned working directory
		writeJSONError(w, http.StatusInternalServerError, "preparing canvases directory: "+err.Error())
		return
	}

	// Carry the source's metadata onto the copy. CopyMeta duplicates the whole
	// metadata file, so title/description/icon come across along with the
	// recorded owner and grants -- a derived default icon stays derived from
	// the target's own id -- and it clears stale target metadata on an
	// overwrite. The content swap is already committed here, so
	// a metadata failure returns 500 with the files already copied; metadata is
	// non-critical and the overwrite path already snapshotted the old target.
	// An overwrite replaces content, never ownership: the source's metadata
	// comes across with the TARGET's owner, in one atomic locked write, so the
	// target is never recorded with the source's owner even for a moment.
	copyMeta := func() error { return canvas.CopyMeta(s.metaDir, from, to) }
	if targetExists {
		copyMeta = func() error { return canvas.CopyMetaKeepOwner(s.metaDir, from, to, targetOwner) }
	}
	var metaErr error
	change := func() error {
		// Overwrite: snapshot the soon-to-be-replaced target first, so the copy
		// is undoable via revert. Taken under the locks, after staging and the
		// target's purge succeeded, so a failed copy never leaves a spurious
		// snapshot behind.
		if targetExists {
			if _, err := snapshot.Create(targetDir, s.cfg.VersionsDir(), to, "precopy"); err != nil {
				writeJSONError(w, http.StatusInternalServerError, "snapshotting target before overwrite failed")
				return errResponded
			}
		}

		// Swap-then-delete, mirroring handlePush: move any existing target aside,
		// rename the staged copy into place, then delete the aside copy. A failed
		// rename rolls the aside copy back, so the target is never left stranded.
		var aside string
		if targetExists {
			tmp, err := os.MkdirTemp(stagingRoot, to+"-copy-old-*")
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, "preparing canvas swap: "+err.Error())
				return errResponded
			}
			if err := os.RemoveAll(tmp); err != nil {
				writeJSONError(w, http.StatusInternalServerError, "preparing canvas swap: "+err.Error())
				return errResponded
			}
			if err := os.Rename(targetDir, tmp); err != nil {
				writeJSONError(w, http.StatusInternalServerError, "moving previous canvas aside: "+err.Error())
				return errResponded
			}
			aside = tmp
		}

		// Belt and braces: the target was absent when authorized above, and every
		// creator of a canvas dir (create, push, copy, revert) holds this same
		// lock, but a rename onto an empty directory succeeds on Linux -- so never
		// let a copy that was authorized as a NEW target land on one that exists.
		if !targetExists {
			if _, err := os.Stat(targetDir); err == nil {
				writeJSONError(w, http.StatusConflict, "target canvas already exists: "+to+" (set overwrite to replace it)")
				return errResponded
			}
		}
		if err := os.Rename(staging, targetDir); err != nil {
			if aside != "" {
				_ = os.Rename(aside, targetDir) // best-effort restore
			}
			writeJSONError(w, http.StatusInternalServerError, "swapping copied canvas into place: "+err.Error())
			return errResponded
		}
		stagingOwned = false
		if aside != "" {
			_ = os.RemoveAll(aside)
		}
		metaErr = copyMeta()
		return nil
	}
	if targetExists {
		// An overwrite replaces the target's content -- its script -- and its
		// grants, so the data its viewers stored goes too (#200): the new
		// script must not read what they gave the old one. Purged FIRST, with
		// the target's data lock held across the swap and the metadata: a
		// purge that fails aborts the copy before anything changes (were it
		// after, a failure would be forgotten at the next restart with the new
		// content already in place), and a storage write racing the copy waits
		// for it, then re-checks against the new grants. Never the source's
		// data: a copy does not carry stored data.
		switch err := s.withStoragePurged(to, change); {
		case errors.Is(err, errResponded):
			return
		case err != nil:
			writeJSONError(w, http.StatusInternalServerError, "the target's stored data could not be removed, so nothing was copied")
			return
		}
	} else if change() != nil {
		return
	}
	if metaErr != nil {
		writeJSONError(w, http.StatusInternalServerError, "copying canvas metadata failed")
		return
	}

	// The copy carries the source's owner and grants (CopyMeta), so report
	// them: a copy of an admin-owned canvas is just as invisible as the
	// original. Additive: from/to/url are unchanged.
	resp := copyResponse{From: from, To: to, URL: "/c/" + to + "/"}
	if o, ok := s.ownershipOf(to, claimsFrom(r.Context())); ok {
		resp.Owner = o.Owner
		resp.Visibility = &o.Visibility
	}
	writeJSON(w, http.StatusOK, resp)
}

// copyResponse is POST /api/canvases/{id}/copy's body. Owner and Visibility
// describe the COPY and are additive, omitted when ownershipOf withholds them
// (see there).
type copyResponse struct {
	From       string                `json:"from"`
	To         string                `json:"to"`
	URL        string                `json:"url"`
	Owner      string                `json:"owner,omitempty"`
	Visibility *apiclient.Visibility `json:"visibility,omitempty"`
}
