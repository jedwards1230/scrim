package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/logging"
)

// On an Accounts hub the admin push token is a recovery credential (#192): it
// reads, fixes, transfers and migrates, and creates nothing. A canvas belongs
// to the person who creates it, and a device to the person it acts as, so
// both come from that person -- their browser session, `scrim login`, or the
// Devices & access page. Open hubs have no people, so the admin token stays
// their root write credential there, unchanged.

// adminCreateRefusal and adminMintRefusal are the 403s an Accounts hub gives
// the admin push token for a create or a device mint. writeNeedsLogin appends
// the `scrim login` / Devices & access hint.
const (
	adminCreateRefusal = "forbidden: on an Accounts hub the admin push token cannot create a canvas; " +
		"a canvas belongs to the person who creates it"
	adminMintRefusal = "forbidden: on an Accounts hub the admin push token does not mint devices; " +
		"a device is added by the person it acts as"
)

// adminRecoveryOnly reports whether an admin-token request is one the
// recovery-only rule refuses, with the refusal's message: on an Accounts hub,
// creating a canvas (a create, a push or a copy to an id that does not exist)
// or minting a device. The gate asks it so a refused push never uploads; the
// creating handlers decide again under the canvas lock (refuseAdminCreate),
// since the id can disappear in between. A body the gate cannot read counts as
// a create: it fails closed.
func (s *Server) adminRecoveryOnly(r *http.Request) (string, bool) {
	if s.HubMode() != HubModeAccounts || r.Method != http.MethodPost {
		return "", false
	}
	var target string
	switch {
	case r.URL.Path == "/api/tokens":
		return adminMintRefusal, true
	case r.URL.Path == "/api/canvases":
		id, ok := peekBodyString(r, "id")
		if !ok {
			return adminCreateRefusal, true
		}
		target = id
	case strings.HasPrefix(r.URL.Path, "/api/push/"):
		id, ok := writeTargetCanvasID(r.URL.Path)
		if !ok {
			return "", false
		}
		target = id
	case isCopyPath(r.Method, r.URL.Path):
		to, ok := peekBodyString(r, "to")
		if !ok {
			return adminCreateRefusal, true
		}
		target = to
	default:
		return "", false
	}
	// An invalid id is the handler's 400, not a create.
	if canvas.ValidateID(target) != nil || canvas.Exists(s.canvasesDir, target) {
		return "", false
	}
	return adminCreateRefusal, true
}

// refuseAdminCreate is the under-lock half of the recovery-only rule: a
// handler about to create a canvas -- it holds the id's write lock and has seen
// no canvas there -- calls it, and stops when it reports true (the 403 is
// written). A no-op on an Open hub and on the local daemon.
func (s *Server) refuseAdminCreate(w http.ResponseWriter, r *http.Request) bool {
	if s.HubMode() != HubModeAccounts || !claimsFrom(r.Context()).Admin {
		return false
	}
	writeNeedsLogin(w, http.StatusForbidden, adminCreateRefusal)
	return true
}

// requireOwnershipAdmin answers the refusal and reports false unless the
// caller is the bare admin push token on an Accounts hub. Moving ownership is
// the operator's recovery power; the gate already refuses every other
// credential on these paths (serveWrite), so the Admin check here is the
// second guard. An Open hub has no accounts to move a canvas between.
func (s *Server) requireOwnershipAdmin(w http.ResponseWriter, r *http.Request) bool {
	if !claimsFrom(r.Context()).Admin {
		writeJSONError(w, http.StatusForbidden, "moving canvas ownership requires the admin push token")
		return false
	}
	if s.HubMode() != HubModeAccounts {
		writeJSONError(w, http.StatusConflict, "canvas ownership moves between accounts, and this is an Open hub, which has none")
		return false
	}
	if s.accounts == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "account registry unavailable")
		return false
	}
	return true
}

// errAccountUnusable is accountOwner's refusal; its message says why.
type errAccountUnusable struct{ msg string }

func (e errAccountUnusable) Error() string { return e.msg }

// accountOwner resolves the address a canvas is being moved to into the
// account that will own it, and returns the owner string to record: the
// account's email exactly as its sign-ins carry it, since ownership is still
// matched on email (moving it onto the account `sub` is a later migration).
// The address must be BOUND to the account (a verified sign-in claimed it,
// see internal/account), the account must be enabled, and the address must
// still be the one it signs in with -- otherwise the canvas would go to a
// typo, an unverified claimant, or an address its owner's sessions no longer
// carry. A refusal is an errAccountUnusable; any other error is the account
// store's fail-closed state.
func (s *Server) accountOwner(email string) (account.Record, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return account.Record{}, errAccountUnusable{"an account email address is required"}
	}
	rec, ok, err := s.accounts.ResolveEmail(email)
	if err != nil {
		return account.Record{}, err
	}
	switch {
	case !ok:
		return account.Record{}, errAccountUnusable{"no account owns the address " + email +
			": its holder has to sign in to this hub once, with the identity provider reporting the address verified"}
	case rec.Disabled:
		return account.Record{}, errAccountUnusable{"the account that owns " + email + " is disabled"}
	case !strings.EqualFold(strings.TrimSpace(rec.Email), email):
		return account.Record{}, errAccountUnusable{"the account that owns " + email + " now signs in as " + rec.Email + "; name that address"}
	}
	return rec, nil
}

// stampLegacyOwner records "admin" as canvas id's owner when it has none on
// record (stored is the raw stored owner), so the change of owner that follows
// records "admin" as the previous owner rather than nothing. The hub's startup
// sweep stamps every such canvas, but a canvas can arrive on disk after it, or
// the sweep can fail. The caller holds the canvas's write lock.
func (s *Server) stampLegacyOwner(id, stored string) error {
	if stored != "" {
		return nil
	}
	return canvas.SetOwner(s.metaDir, id, "admin")
}

// writeAccountOwnerError answers accountOwner's error: a refusal is a 409
// carrying its reason, the store's fail-closed state a 503.
func writeAccountOwnerError(w http.ResponseWriter, err error) {
	var unusable errAccountUnusable
	if errors.As(err, &unusable) {
		writeJSONError(w, http.StatusConflict, unusable.msg)
		return
	}
	writeJSONError(w, http.StatusServiceUnavailable, "account registry unavailable")
}

// transferResponse is POST /api/canvases/{id}/transfer's body.
type transferResponse struct {
	ID    string `json:"id"`
	Owner string `json:"owner"`
	// PreviousOwner is the owner the canvas had before its most recent
	// change of owner, as recorded on the canvas.
	PreviousOwner string `json:"previous_owner,omitempty"`
	// Transferred is false when the canvas already belonged to the account:
	// nothing changed and nothing was purged.
	Transferred bool `json:"transferred"`
}

// handleTransferCanvas serves POST /api/canvases/{id}/transfer (hub mode,
// Accounts hubs, bare admin push token only) with a body of {"to": email,
// "from": optional owner}: the recovery path that moves one canvas to an
// account (#192).
//
// A new owner is a new author, who could change the canvas's script to read
// what viewers stored for the old one, so the canvas's stored data goes
// (#200). The transfer holds the canvas's write lock (as every change that can
// move a canvas away from a writer must) and, inside it, the canvas's data
// lock, and under both it decides, purges and then changes the owner:
//   - "from", when given, is a compare-and-set: a canvas no longer owned by
//     it is a 409 and nothing is purged;
//   - a canvas already owned by the target account changes nothing and purges
//     nothing;
//   - the purge comes before the owner change, so a purge that fails aborts
//     the transfer with owner and data as they were.
//
// Grants are kept: sharing is the canvas's, not its owner's.
func (s *Server) handleTransferCanvas(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwnershipAdmin(w, r) {
		return
	}
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var body struct {
		To   string  `json:"to"`
		From *string `json:"from"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	rec, err := s.accountOwner(body.To)
	if err != nil {
		writeAccountOwnerError(w, err)
		return
	}
	newOwner := rec.Email

	unlock, ok := s.lockForWrite(w, r, id)
	if !ok {
		return
	}
	defer unlock()
	if !canvas.Exists(s.canvasesDir, id) {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		return
	}

	var (
		current     string
		mismatch    bool
		transferred bool
	)
	err = s.withStorageHeld(id, func(d heldData) error {
		// Strict: an owner that cannot be read must not read as admin-owned.
		cur, _, err := canvas.LoadOwnerGrants(s.metaDir, id)
		if err != nil {
			return err
		}
		current = ownerOrAdmin(cur)
		if body.From != nil && current != *body.From {
			mismatch = true
			return nil
		}
		if current == newOwner {
			return nil
		}
		if err := d.Purge(); err != nil {
			return err
		}
		if err := s.stampLegacyOwner(id, cur); err != nil {
			return err
		}
		// Both locks are held, so nothing can have moved the owner since it was
		// read; the compare-and-set keeps that true by construction.
		_, transferred, err = canvas.SetOwnerIf(s.metaDir, id, newOwner, func(c string) bool {
			return ownerOrAdmin(c) == current
		})
		return err
	})
	switch {
	case canvasdata.IsPurgeFailed(err):
		writeJSONError(w, http.StatusInternalServerError, "the canvas's stored data could not be removed, so it was not transferred")
		return
	case err != nil:
		logging.Error(logging.CategoryHTTP, errors.New("transfer canvas: recording the new owner failed"))
		writeJSONError(w, http.StatusInternalServerError, "recording the new owner failed")
		return
	case mismatch:
		writeJSONError(w, http.StatusConflict, "the canvas is owned by "+current+", not "+*body.From)
		return
	}
	info, err := canvas.Get(s.canvasesDir, s.metaDir, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to read canvas")
		return
	}
	writeJSON(w, http.StatusOK, transferResponse{
		ID:            id,
		Owner:         ownerOrAdmin(info.Owner),
		PreviousOwner: info.PreviousOwner,
		Transferred:   transferred,
	})
}
