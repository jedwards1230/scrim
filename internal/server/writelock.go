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

// Governance is the default. Only content and snapshot handlers may use
// lockForEdit. Both repeat the gate decision after staging the request, while
// holding the same locks as changes to ownership and grants.
func (s *Server) lockForWrite(w http.ResponseWriter, r *http.Request, ids ...string) (func(), bool) {
	return s.lockMutation(w, r, s.canWriteIfExists, ids...)
}

func (s *Server) lockForEdit(w http.ResponseWriter, r *http.Request, id string) (func(), bool) {
	return s.lockMutation(w, r, s.canEditIfExists, id)
}

type canvasPermission func(string, identity.Claims) (bool, error)

func (s *Server) lockMutation(w http.ResponseWriter, r *http.Request, check canvasPermission, ids ...string) (func(), bool) {
	c := claimsFrom(r.Context())
	unlock, err := s.lockAuthorized(c, check, ids...)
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

// lockCanvas serializes reads and writes in sorted order so concurrent copies
// in opposite directions cannot deadlock. A lock is NOT authorization: callers
// must check the current metadata while holding it.
func (s *Server) lockCanvas(ids ...string) func() {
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

	return release
}

func (s *Server) lockAuthorized(c identity.Claims, check canvasPermission, ids ...string) (func(), error) {
	release := s.lockCanvas(ids...)
	for _, id := range ids {
		allowed, err := check(id, c)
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

func (s *Server) canEditIfExists(id string, c identity.Claims) (bool, error) {
	return s.authorizeExisting(id, c, true)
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
	return s.authorizeExisting(id, c, false)
}

func (s *Server) authorizeExisting(id string, c identity.Claims, edit bool) (bool, error) {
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
		// Only an owner can recover a stranded canvas or finish a delete.
		edit = false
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
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		return false, err
	}
	if edit {
		return identity.Role(ownerOrAdmin(owner), grants, c) == canvas.RoleEditor, nil
	}
	return identity.CanWrite(ownerOrAdmin(owner), c), nil
}
