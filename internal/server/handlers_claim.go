package server

import (
	"errors"
	"net/http"

	"github.com/jedwards1230/scrim/internal/canvas"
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

	owner, grants, err := canvas.GetOwnerGrants(s.metaDir, id)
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
	// Check-and-write in ONE locked step: only a canvas still admin-owned at
	// the moment of the write is transferred, so two concurrent claims cannot
	// both read "admin" and both be told they won.
	prev, swapped, err := canvas.SetOwnerIf(s.metaDir, id, c.Email, func(cur string) bool {
		return ownerOrAdmin(cur) == "admin"
	})
	if err != nil {
		logging.Error(logging.CategoryHTTP, errors.New("claim canvas: recording new owner failed"))
		writeJSONError(w, http.StatusInternalServerError, "recording new owner failed")
		return
	}
	if !swapped {
		if prev == c.Email {
			// Idempotent: already the caller's.
			writeJSON(w, http.StatusOK, map[string]string{"id": id, "owner": prev})
			return
		}
		// Owned by a different real principal -- not claimable.
		writeJSONError(w, http.StatusConflict, "canvas is already owned")
		return
	}
	// A new owner is a new author: whatever viewers stored for the old one's
	// script goes, before the new owner can change the script to read it
	// (#200). After the owner change, so a storage write racing the claim is
	// purged with the rest or re-checked against the new owner.
	if s.purgeStorageForNewAuthor(id) != nil {
		writeJSONError(w, http.StatusInternalServerError, "canvas claimed, but its stored data could not be removed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "owner": c.Email})
}
