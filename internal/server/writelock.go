package server

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"slices"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
)

// lockForWrite takes the per-canvas write lock on every id and re-authorizes the
// request against those canvases while holding them. It is the ONLY way a
// handler takes hubConfig.pushLocks (through lockAuthorized;
// TestPushLocksOnlyThroughLockForWrite pins that), so no mutating handler can
// serialize a write without also re-checking who may make it.
//
// The hub gate authorizes a write before the handler runs, and the handler
// takes the lock some time later -- after reading and staging the body. In that
// window the canvas can change hands: another principal can create the id the
// gate saw as free, or an ownership change can move the canvas away from the
// caller. Re-deciding under the lock closes that time-of-check/time-of-use gap:
// whatever the caller writes next, it writes to a canvas it may write right now,
// and every other writer and ownership change that takes the same lock waits.
//
// The decision is the gate's own (canWriteIfExists): a missing id is allowed
// (the handler creates it, or answers 404), an existing one needs
// identity.CanWrite against its stored owner. With unchanged state it therefore
// admits exactly what the gate admitted -- it only ever narrows on a change.
// Ids are locked in sorted order, so two handlers locking the same pair (a copy
// in each direction) cannot deadlock; duplicates are collapsed.
//
// On refusal it has already written the response -- the same 403 the gate gives
// that credential for a forbidden write (denyWrite), or a 500 when the owner
// cannot be read -- released every lock, and returns ok=false. On success the
// caller must call unlock, typically deferred.
func (s *Server) lockForWrite(w http.ResponseWriter, r *http.Request, ids ...string) (unlock func(), ok bool) {
	c := claimsFrom(r.Context())
	unlock, err := s.lockAuthorized(c, ids...)
	switch {
	case errors.Is(err, errWriteDenied):
		s.denyWrite(w, r, c, deviceFrom(r.Context()))
		return nil, false
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "failed to read canvas owner")
		return nil, false
	}
	return unlock, true
}

// errWriteDenied is lockAuthorized's refusal: c may not write one of the ids.
var errWriteDenied = errors.New("write denied")

// lockAuthorized is lockForWrite without the response, for a caller that is
// not answering one request per canvas (the operator migration walks every
// canvas in one request). It takes the locks, re-decides canWriteIfExists for
// c under them, and returns the unlock -- or, having released every lock,
// errWriteDenied or the error reading an owner. It is the only function
// allowed to take pushLocks (TestPushLocksOnlyThroughLockForWrite).
func (s *Server) lockAuthorized(c identity.Claims, ids ...string) (unlock func(), err error) {
	keys := slices.Clone(ids)
	slices.Sort(keys)
	keys = slices.Compact(keys)

	if hook := s.hubCfg.beforeWriteLock; hook != nil {
		hook(keys)
	}

	unlocks := make([]func(), 0, len(keys))
	release := func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
	for _, k := range keys {
		unlocks = append(unlocks, s.hubCfg.pushLocks.lock(k))
	}

	for _, id := range keys {
		allowed, err := s.canWriteIfExists(id, c)
		if err != nil {
			release()
			return nil, err
		}
		if !allowed {
			release()
			return nil, errWriteDenied
		}
	}
	return release, nil
}

// canWriteIfExists is the write decision shared by the gate (mayWriteIfExists)
// and the under-lock re-check (lockForWrite): true for an id that does not exist
// yet or is invalid (the handler creates it, 404s, or 400s -- either way nobody
// else's canvas is touched), otherwise identity.CanWrite against its stored
// owner. An id whose directory is missing but which still has a metadata record
// is decided by that record, exactly as an existing canvas is: its owner, or
// the admin when it names none (ownerOrAdmin). The record is a canvas stranded
// mid-swap, or one whose delete failed partway, and the leftovers under the id
// are its owner's to keep or finish deleting. Only an id with no record at all
// is anyone's. err is non-nil only when an existing canvas's owner cannot be read:
// the owner is read strictly, so unreadable metadata never reads as "no owner"
// and so as admin's -- which would hand the canvas to any credential that acts
// as admin. The bare admin token may write anything and needs no owner.
func (s *Server) canWriteIfExists(id string, c identity.Claims) (bool, error) {
	if c.Admin {
		return true, nil
	}
	if canvas.ValidateID(id) != nil {
		return true, nil
	}
	// Only what a stat reports absent, or reports is not a directory (not a
	// canvas), counts as missing, as with canvas.Gone: a directory that
	// cannot be inspected may be a live canvas, so it fails the check.
	fi, err := os.Stat(canvas.Dir(s.canvasesDir, id))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err != nil || !fi.IsDir() {
		rec, err := canvas.HasRecord(s.metaDir, id)
		if err != nil {
			return false, err
		}
		if !rec {
			// No record, but files a delete moved aside and could not mark
			// (canvas.MoveAside): an admin's canvas mid-delete, since every
			// other owner has a record. Anyone else may not touch the id
			// until that delete is finished.
			aside, err := canvas.HasTombstone(s.canvasesDir, id)
			if err != nil {
				return false, err
			}
			if !aside {
				return true, nil
			}
		}
	}
	owner, _, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		return false, err
	}
	return identity.CanWrite(ownerOrAdmin(owner), c), nil
}
