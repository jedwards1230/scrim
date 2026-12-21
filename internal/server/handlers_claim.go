package server

import (
	"errors"
	"net/http"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
)

// handleClaimCanvas serves POST /api/canvases/{id}/claim (hub only, #55): a
// logged-in session or user-token principal takes ownership of a legacy
// (admin-owned) canvas it can SEE (PRD §7.6). Only admin-owned canvases are
// claimable; a visible canvas already owned by a different non-admin principal
// is 409. Claiming a canvas the caller already owns is a no-op (200).
// Authorization to reach here (any authenticated caller) is enforced at the
// gate (serveWrite's claim branch); visibility is enforced here, because the
// handler is the one place that reads the canvas's owner and grants anyway.
//
// A canvas the caller cannot view is answered EXACTLY as a missing one -- same
// status, same body -- so claim is not an existence oracle for private
// canvases. That is why the email check runs before any existence check: an
// emailless caller is refused the same way whether or not the id exists.
func (s *Server) handleClaimCanvas(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	c := claimsFrom(r.Context())
	// The claimant must be a real principal with an email to own the canvas. The
	// admin push token has no email of its own -- it is already the owner of
	// legacy canvases, so there is nothing for it to claim.
	if c.Email == "" {
		writeJSONError(w, http.StatusForbidden, "only a logged-in principal can claim a canvas")
		return
	}

	notFound := func() { writeJSONError(w, http.StatusNotFound, "canvas not found: "+id) }
	if !canvas.Exists(s.canvasesDir, id) {
		notFound()
		return
	}

	// Strict: an unreadable owner must not read as "admin" and so claimable --
	// the claim purges the canvas's data before it changes the owner.
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		logging.Error(logging.CategoryHTTP, errors.New("claim canvas: reading canvas owner failed"))
		writeJSONError(w, http.StatusInternalServerError, "failed to read canvas owner")
		return
	}
	// No link secret: a share link grants viewing to whoever holds it, which is
	// not a basis for taking ownership.
	if !identity.CanView(ownerOrAdmin(owner), grants, c, "") {
		notFound()
		return
	}
	alreadyOwned := func(prev string) {
		if prev == c.Email {
			// Idempotent: already the caller's. Nothing changes, nothing is wiped.
			writeJSON(w, http.StatusOK, map[string]string{"id": id, "owner": prev})
			return
		}
		// Owned by a different real principal -- not claimable.
		writeJSONError(w, http.StatusConflict, "canvas is already owned")
	}
	if cur := ownerOrAdmin(owner); cur != "admin" {
		alreadyOwned(cur)
		return
	}
	// A new owner is a new author: whatever viewers stored for the old one's
	// script goes, before the new owner can change the script to read it
	// (#200). Decided, purged and transferred in ONE step under the canvas's
	// data lock, which every change of an existing canvas's owner (a claim, an
	// overwrite copy) holds:
	//   - the owner is re-read under it, so of two racing claims only the one
	//     that finds the canvas still admin-owned purges; the other is told it
	//     is already owned, with nothing wiped;
	//   - the purge comes before the owner change, so a purge that fails
	//     aborts the claim with nothing changed (were it after, a failure
	//     would be forgotten at the next restart with ownership already moved);
	//   - a storage write racing the claim waits, then re-checks against the
	//     new owner.
	// The owner write is still a compare-and-set, so nothing outside the lock
	// (none exists at runtime) could make two claims both win.
	var (
		prev    string
		swapped bool
	)
	err = s.withStorageHeld(id, func(d heldData) error {
		cur, _, err := canvas.LoadOwnerGrants(s.metaDir, id)
		if err != nil {
			return err
		}
		if prev = ownerOrAdmin(cur); prev != "admin" {
			return nil
		}
		if err := d.Purge(); err != nil {
			return err
		}
		prev, swapped, err = canvas.SetOwnerIf(s.metaDir, id, c.Email, func(cur string) bool {
			return ownerOrAdmin(cur) == "admin"
		})
		return err
	})
	switch {
	case canvasdata.IsPurgeFailed(err):
		writeJSONError(w, http.StatusInternalServerError, "the canvas's stored data could not be removed, so it was not claimed")
		return
	case err != nil:
		logging.Error(logging.CategoryHTTP, errors.New("claim canvas: recording new owner failed"))
		writeJSONError(w, http.StatusInternalServerError, "recording new owner failed")
		return
	case !swapped:
		alreadyOwned(prev)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "owner": c.Email})
}
