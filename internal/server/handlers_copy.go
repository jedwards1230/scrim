package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/dircopy"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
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
	// needs the same permission any other owner-only write to it needs (#135),
	// decided before the 409 so a canvas the caller cannot write answers
	// exactly as any other forbidden write to it would.
	unlock, ok := s.lockForWrite(w, r, identity.Manage, from, to)
	if !ok {
		return
	}
	defer unlock()

	targetDir := canvas.Dir(s.canvasesDir, to)
	targetExists := false
	if fi, err := os.Stat(targetDir); err == nil && fi.IsDir() {
		targetExists = true
	}
	if targetExists && !body.Overwrite {
		writeJSONError(w, http.StatusConflict, "target canvas already exists: "+to+" (set overwrite to replace it)")
		return
	}
	current, ok := s.checkCanvasVersion(w, r, to, targetExists)
	if !ok {
		return
	}
	// A new target is a create, which the admin token may not make on an
	// Accounts hub.
	if !targetExists && s.refuseRecoveryCreate(w, r) {
		return
	}

	stagingRoot := filepath.Join(s.cfg.Dir, "push-staging")
	if err := os.MkdirAll(stagingRoot, 0o755); err != nil { //nolint:gosec // staging dir lives under the hub's owner-only data dir
		copyFailed(w, "preparing the staging area", err)
		return
	}
	staging, err := os.MkdirTemp(stagingRoot, to+"-copy-*")
	if err != nil {
		copyFailed(w, "creating the staging directory", err)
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
		copyFailed(w, "preparing the canvases directory", err)
		return
	}

	// Carry the source's metadata onto the copy. CopyMeta duplicates the whole
	// metadata file, so title/description/icon come across along with the
	// recorded owner and grants -- a derived default icon stays derived from
	// the target's own id -- and it clears stale target metadata on an
	// overwrite. The content swap is already committed by then, so a metadata
	// failure returns 500 with the files already copied; metadata is
	// non-critical and the overwrite path already snapshotted the old target.
	if !targetExists && !s.clearForCreate(w, to) {
		return
	}
	change, ok := s.startChange(w, r, to, current, "copy")
	if !ok {
		return
	}
	change.brings(s.writersOf(from))
	var metaErr error
	if targetExists {
		ok = s.overwriteCopy(w, from, to, staging, stagingRoot, &stagingOwned, &metaErr)
	} else {
		ok = s.copyToNew(w, r, from, to, staging, &stagingOwned, &metaErr)
	}
	if !ok {
		// A failed rollback may have left the new bytes in place. Only
		// restore the old token when the copy is still in staging.
		if stagingOwned {
			s.rollbackChange(change)
		}
		return
	}
	if !s.commitChange(w, change) {
		return
	}
	if metaErr != nil {
		writeJSONError(w, http.StatusInternalServerError, "copying canvas metadata failed")
		return
	}

	// The copy carries the source's owner and grants (CopyMeta), so report
	// them: a copy of an admin-owned canvas is just as invisible as the
	// original. Additive: from/to/url are unchanged.
	resp := copyResponse{From: from, To: to, URL: "/c/" + to + "/", Version: change.result}
	if o, ok := s.ownershipOf(to, claimsFrom(r.Context())); ok {
		resp.Owner = o.Owner
		resp.Visibility = &o.Visibility
	}
	writeJSON(w, http.StatusOK, resp)
}

// copyToNew lands the staged copy of canvas from as canvas to, which has no
// directory, and reports whether it did; on failure it has written the
// response. It runs once the copy is staged, so a copy that fails before
// this point leaves whatever is under the id as it was.
//
// A new target must not inherit stored data or snapshots a deleted canvas
// left under its id (clearForCreate). One whose metadata still names an owner
// is that owner's stranded canvas (see clearForCreate). A stranded target
// with Editors cannot get here: checkCanvasVersion refuses both a missing
// condition and a condition with no live files to match. Otherwise the copy lands on it
// the way an overwrite does, keeping the recorded owner, and -- as an
// overwrite from another owner's canvas does (overwriteCopy) -- dropping the
// stored data its viewers gave the old content, under its data lock and before
// the new content lands.
func (s *Server) copyToNew(w http.ResponseWriter, r *http.Request, from, to, staging string, stagingOwned *bool, metaErr *error) bool {
	var strandedOwner, sourceOwner canvas.Ref
	if s.isHub() {
		var err error
		if strandedOwner, _, err = canvas.LoadOwnerGrants(s.metaDir, to); err == nil {
			sourceOwner, _, err = canvas.LoadOwnerGrants(s.metaDir, from)
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to read canvas owner")
			return false
		}
	}
	otherOwner := func(src canvas.Ref) bool { return !sameOwner(src, strandedOwner) }
	land := func(d canvasdata.Held) error {
		// Belt and braces: the target was absent when authorized, and every
		// creator of a canvas dir (create, push, copy, revert) holds this
		// same lock, but a rename onto an empty directory succeeds on Linux --
		// so never let a copy that was authorized as a NEW target land on one
		// that exists.
		targetDir := canvas.Dir(s.canvasesDir, to)
		if _, err := os.Stat(targetDir); err == nil {
			writeJSONError(w, http.StatusConflict, "target canvas already exists: "+to+" (set overwrite to replace it)")
			return errResponded
		}
		// The copy lands first and the data goes after it, as in
		// overwriteCopy, so a failed rename leaves the data as it was, and a
		// failed purge moves the copy back out.
		if err := renameStagedSwap(staging, targetDir); err != nil {
			copyFailed(w, "swapping the copied canvas into place", err)
			return errResponded
		}
		if err := d.Purge(); err != nil {
			if os.Rename(targetDir, staging) != nil {
				*stagingOwned = false // the new content (and version) are still live
				d.FailClosed()
				logging.Error(logging.CategoryConfig, errors.New("copy canvas: the target's stored data could not be removed and the copy could not be undone; its data is closed until the hub restarts"))
				writeJSONError(w, http.StatusInternalServerError, "the target's stored data could not be removed and the copy could not be undone")
				return errResponded
			}
			return err
		}
		*stagingOwned = false
		if strandedOwner.Address != "" {
			*metaErr = canvas.CopyMetaKeepOwner(s.metaDir, from, to, strandedOwner, otherOwner)
		} else {
			*metaErr = canvas.CopyMeta(s.metaDir, from, to)
			if *metaErr == nil {
				*metaErr = s.recordCopyOwnerSubject(to, claimsFrom(r.Context()))
			}
		}
		return nil
	}
	var err error
	if strandedOwner.Address != "" && otherOwner(sourceOwner) {
		err = s.withStorageHeld(to, land)
	} else {
		err = land(noData{})
	}
	switch {
	case err == nil:
		return true
	case errors.Is(err, errResponded):
	default:
		writeJSONError(w, http.StatusInternalServerError, "the target's stored data could not be removed, so nothing was copied")
	}
	return false
}

// sameOwner reports whether two recorded owners are one: by account when both
// name one, since an address can pass to another person, else by address.
func sameOwner(a, b canvas.Ref) bool {
	if a.Subject != "" && b.Subject != "" {
		return a.Subject == b.Subject
	}
	return ownerOrAdmin(a).Address == ownerOrAdmin(b).Address
}

// recordCopyOwnerSubject gives a new copy an owner subject when CopyMeta
// carried none across (#208): the copy's owner is the source's, and when the
// copying credential is that owner by today's rule (identity.Claims.Is) and
// acts as an account, that account is the copy's owner subject. A source that
// records a subject already passed it on; an admin-token copy acts as no
// account and records none. Accounts hubs only. The caller holds to's write
// lock.
func (s *Server) recordCopyOwnerSubject(to string, c identity.Claims) error {
	if s.HubMode() != HubModeAccounts || c.Account == "" {
		return nil
	}
	_, err := canvas.UpdateSubjects(s.metaDir, to, func(sub *canvas.Subjects) bool {
		if sub.Owner.Subject != "" || isAdminOwner(sub.Owner.Address) || !c.Is(sub.Owner) {
			return false
		}
		sub.Owner.Subject = c.Account
		return true
	})
	return err
}

// overwriteCopy swaps the staged copy of canvas from over the existing canvas
// to, all under to's data lock (withStorageHeld), and reports whether it
// succeeded; on failure it has written the response. An overwrite replaces the
// target's content -- its script -- and, from a canvas with the same owner,
// its grants (from another owner's, the target keeps its own; see
// CopyMetaKeepOwner), so the data its viewers
// stored goes too (#200): the new script must not read what they gave the old
// one. Never the source's data: a copy does not carry stored data.
//
// The order makes every failure leave the target as it was, data included:
//  1. startChange snapshots the old target under the canvas lock;
//  2. the owner is read under the lock, so an ownership change racing the
//     copy (a transfer takes the same locks) is either wholly before it --
//     and its owner kept -- or waits for it;
//  3. the target is moved aside and the copy renamed into place;
//  4. only then is the data purged. A purge that fails swaps the old target
//     back, so nothing was copied and the data is still its viewers'. If even
//     that fails, the data is closed (every access errors) until the hub
//     restarts rather than left for the new script to read.
//
// A storage request racing the copy waits for the lock, then re-checks against
// the new grants. The metadata is written last, keeping the target's owner:
// an overwrite replaces content, never ownership, in one atomic locked write,
// so the target is never recorded with the source's owner even for a moment.
func (s *Server) overwriteCopy(w http.ResponseWriter, from, to, staging, stagingRoot string, stagingOwned *bool, metaErr *error) bool {
	targetDir := canvas.Dir(s.canvasesDir, to)
	err := s.withStorageHeld(to, func(d canvasdata.Held) error {
		// Strict: a target owner that cannot be read must fail the copy, not
		// read as "" and be recorded as admin.
		owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, to)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to read target canvas owner")
			return errResponded
		}

		// Swap-then-delete, mirroring handlePush: move the target aside, rename
		// the staged copy into place, then delete the aside copy. A failed
		// rename rolls the aside copy back, so the target is never stranded.
		aside, err := s.moveTargetAside(to, stagingRoot)
		if err != nil {
			copyFailed(w, "moving the previous canvas aside", err)
			return errResponded
		}
		if err := renameStagedSwap(staging, targetDir); err != nil {
			if rbErr := putCanvasBack(aside, targetDir); rbErr != nil {
				// Neither the old canvas nor the copy is in place. Keep
				// every surviving copy -- the old canvas set aside, its
				// precopy snapshot and the staged copy -- for recovery
				// rather than delete one of them. On a hub the old canvas
				// is a tombstone, which keeps the id its owner's and is put
				// back by the owner's next push or create (putBackSetAside).
				*stagingOwned = false
				logging.Error(logging.CategoryHTTP, fmt.Errorf("copy canvas: moving the previous canvas back: %w", fsCause(rbErr)))
			}
			copyFailed(w, "swapping the copied canvas into place", err)
			return errResponded
		}

		if err := d.Purge(); err != nil {
			// Put the old target back; the staged copy returns to staging,
			// which the caller removes.
			if os.Rename(targetDir, staging) != nil || putCanvasBack(aside, targetDir) != nil {
				*stagingOwned = false // the copy may be all that is in place
				d.FailClosed()
				logging.Error(logging.CategoryConfig, errors.New("copy canvas: the target's stored data could not be removed and the overwrite could not be undone; its data is closed until the hub restarts"))
				writeJSONError(w, http.StatusInternalServerError, "the target's stored data could not be removed and the overwrite could not be undone")
				return errResponded
			}
			return err
		}
		*stagingOwned = false
		s.dropAside(to, aside)
		// On a hub, copying over someone else's canvas keeps the target's own
		// grants: the source owner's links and shares are not carried onto a
		// canvas they do not own (see CopyMetaKeepOwner).
		var keepTargetGrants func(canvas.Ref) bool
		if s.isHub() {
			keepTargetGrants = func(sourceOwner canvas.Ref) bool {
				// A content replacement must not silently turn off the target's
				// collaboration guard or evict its Editors, even for one owner.
				return hasEditorGrant(grants) || !sameOwner(sourceOwner, owner)
			}
		}
		*metaErr = canvas.CopyMetaKeepOwner(s.metaDir, from, to, ownerOrAdmin(owner), keepTargetGrants)
		return nil
	})
	switch {
	case err == nil:
		return true
	case errors.Is(err, errResponded):
	default:
		writeJSONError(w, http.StatusInternalServerError, "the target's stored data could not be removed, so nothing was copied")
	}
	return false
}

// moveTargetAside moves canvas id's directory out of place for an overwrite
// and returns where it went. On a hub that is a tombstone beside the live
// canvases (canvas.MoveAside), which keeps the id its owner's while no
// directory is in place (canIfExists). The default daemon has no write
// check to keep, and moves it under stagingRoot as it always has.
func (s *Server) moveTargetAside(id, stagingRoot string) (string, error) {
	if s.isHub() {
		return canvas.MoveAside(s.canvasesDir, id)
	}
	aside, err := os.MkdirTemp(stagingRoot, id+"-copy-old-*")
	if err == nil {
		// os.Rename needs the destination not to exist; MkdirTemp made it
		// only to reserve a unique name.
		err = os.RemoveAll(aside)
	}
	if err == nil {
		err = os.Rename(canvas.Dir(s.canvasesDir, id), aside)
	}
	return aside, err
}

// dropAside removes the old canvas an overwrite moved aside
// (moveTargetAside) once the copy is in place. On a hub that is every
// tombstone of the id, which are all older than the canvas now in place. Best
// effort: what is left is never served, and the next swap or delete of the id
// removes it.
func (s *Server) dropAside(id, aside string) {
	if !s.isHub() {
		_ = os.RemoveAll(aside)
		return
	}
	if err := canvas.RemoveTombstones(s.canvasesDir, id); err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("copy canvas: removing the previous canvas: %w", fsCause(err)))
	}
}

// copyFailed answers a copy whose file operation failed with a generic 500
// naming the step, logging only the error's cause: neither the response nor
// the log carries a server path.
func copyFailed(w http.ResponseWriter, step string, err error) {
	logging.Error(logging.CategoryHTTP, fmt.Errorf("copy canvas: %s: %w", step, fsCause(err)))
	writeJSONError(w, http.StatusInternalServerError, step+" failed")
}

// copyResponse is POST /api/canvases/{id}/copy's body. Owner and Visibility
// describe the COPY and are additive, omitted when ownershipOf withholds them
// (see there).
type copyResponse struct {
	From       string                `json:"from"`
	To         string                `json:"to"`
	URL        string                `json:"url"`
	Version    string                `json:"version"`
	Owner      string                `json:"owner,omitempty"`
	Visibility *apiclient.Visibility `json:"visibility,omitempty"`
}
