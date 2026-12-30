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

// lockForWrite locks the canvases and repeats the gate's decision, that the
// caller may do a to each of them, after staging the request and while holding
// the same locks as changes to ownership and grants. It also checks that the
// credential itself still works, since an upload can take minutes. It answers a
// refusal itself.
func (s *Server) lockForWrite(w http.ResponseWriter, r *http.Request, a identity.Action, ids ...string) (func(), bool) {
	c := claimsFrom(r.Context())
	unlock, err := s.lockAuthorized(c, a, ids...)
	if err == nil && !s.credentialStillLive(w, r) {
		unlock()
		return nil, false
	}
	switch {
	case errors.Is(err, canvas.ErrReservedID):
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return nil, false
	case errors.Is(err, errWriteDenied):
		s.denyWrite(w, r, c, deviceFrom(r.Context()))
		return nil, false
	case errors.Is(err, errTrashPending):
		writeJSONError(w, http.StatusInternalServerError, err.Error()+"; try again")
		return nil, false
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "failed to read canvas owner")
		return nil, false
	}
	return unlock, true
}

// credentialStillLive checks the caller's credential again, once the request has
// waited for its locks. It answers a refusal itself.
func (s *Server) credentialStillLive(w http.ResponseWriter, r *http.Request) bool {
	if _, live := s.credentialLive(s.requestGrant(r, "", "")); !live {
		writeJSONError(w, http.StatusUnauthorized, "this credential was revoked while the request was in progress; nothing was changed")
		return false
	}
	return true
}

// errWriteDenied is lockAuthorized's refusal: c may not do that to one of the ids.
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
		unlocks = append(unlocks, s.hubCfg.pushLocks.Lock(k))
	}

	return release
}

// lockAuthorized locks the canvases and checks that c may do a to each. Every
// write to a canvas on a hub, new or not, goes through it, so it is also where
// a reserved name is refused, to the admin too (canvas.CheckReserved), and where
// an interrupted delete or restore of the canvas is finished first (settle).
func (s *Server) lockAuthorized(c identity.Claims, a identity.Action, ids ...string) (func(), error) {
	for _, id := range ids {
		if err := canvas.CheckReserved(s.metaDir, id); err != nil {
			return nil, err
		}
	}
	release := s.lockCanvas(ids...)
	for _, id := range ids {
		if err := s.settle(id); err != nil {
			release()
			return nil, err
		}
		allowed, err := s.canIfExists(id, a, c)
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

// canIfExists is the write decision shared by the gate (userTokenMayWrite)
// and the under-lock re-check (lockForWrite): true for an id that does not exist
// yet or is invalid (the handler creates it, 404s, or 400s -- either way nobody
// else's canvas is touched), otherwise Claims.Can, for a, against its stored owner
// and grants. An id whose directory is missing but which still has a metadata
// record is its owner's alone, or the admin's when it names none
// (ownerOrAdmin), whatever a: the record is a canvas stranded mid-swap, or one
// whose delete failed partway, and the leftovers under the id are its owner's
// to keep or finish deleting. Only an id with no record at all is anyone's.
// err is non-nil only when an existing canvas's owner cannot be read: the owner
// is read strictly, so unreadable metadata never reads as "no owner" and so as
// admin's -- which would hand the canvas to any credential that acts as admin.
// The bare admin token may write anything and needs no owner.
func (s *Server) canIfExists(id string, a identity.Action, c identity.Claims) (bool, error) {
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
		a = identity.Manage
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
	return c.Can(a, ownerOrAdmin(owner), grants), nil
}
