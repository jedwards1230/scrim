package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
)

// On an Accounts hub the admin push token is a recovery credential (#192): it
// reads, fixes, transfers and migrates, and creates nothing. A canvas belongs
// to the person who creates it, and a device to the person it acts as, so
// both come from that person -- their browser session, `scrim login`, or the
// Devices & access page. Open hubs have no people, so the admin token stays
// their root write credential there, unchanged.
//
// "The admin push token" means the bearer, whatever it carries: an actor in
// X-Scrim-Actor-* headers on it is asserted by whoever holds the token, so it
// creates nothing either (the attestor is the plane that speaks for a person).
// Three more credentials act as nobody who could own a canvas and are held to
// the same rule: a device whose owner is "admin" (the admin token's default
// mint before #192), an identity whose email was withheld -- because the
// address belongs to another account (see claimsWithoutForeignEmail) or
// because it is literally "admin" (see withoutAdminEmail) -- and a device the
// admin token minted for an address no account is bound to (see
// unboundDevice). The first two would record the canvas as admin-owned, the
// last as owned by an address nobody has proved they hold.

// The 403s an Accounts hub gives a recovery-only credential for a create or a
// device mint. writeNeedsLogin appends the `scrim login` / Devices & access
// hint.
const (
	adminCreateRefusal = "forbidden: on an Accounts hub the admin push token cannot create a canvas; " +
		"a canvas belongs to the person who creates it"
	adminMintRefusal = "forbidden: on an Accounts hub the admin push token does not mint devices; " +
		"a device is added by the person it acts as"
	ownerlessCreateRefusal = "forbidden: on an Accounts hub this credential cannot create a canvas: " +
		"it does not act as a signed-in person who could own it"
	ownerlessMintRefusal = "forbidden: on an Accounts hub this credential does not mint devices: " +
		"a device is added by the person it acts as"
)

// recoveryOnly reports whether r's credential is held to the recovery-only
// rule on this hub: an Accounts hub, and either the admin push token (bare or
// carrying an actor), a credential whose canvases would be recorded as
// admin-owned, or an unbound device (see unboundDevice). c is r's resolved
// claims and dev the device it presented, if any. Anonymous callers are not
// covered: the write rules answer them 401.
func (s *Server) recoveryOnly(r *http.Request, c identity.Claims, dev *device.Device) bool {
	if s.HubMode() != HubModeAccounts {
		return false
	}
	if s.hasValidPushToken(r) {
		return true
	}
	if c.Admin || (!c.Authenticated() && dev == nil) {
		return false
	}
	return isAdminOwner(ownerFromClaims(c)) || (dev != nil && s.unboundDevice(*dev))
}

// unboundDevice reports whether d is a device the admin push token minted for
// an address (it has no subject) whose address no account on this hub is bound
// to. Nobody has proved they hold that address, so a canvas it created would
// belong to whoever first signs in with it; on an Accounts hub it creates
// nothing. A device minted from a session is pinned to its account and is never
// unbound. An account store that cannot be read counts as unbound: it fails
// closed, as does a hub with no account store.
func (s *Server) unboundDevice(d device.Device) bool {
	if d.OwnerSubject != "" {
		return false
	}
	if s.accounts == nil {
		return true
	}
	_, bound, err := s.accounts.ResolveEmail(d.OwnerEmail)
	return err != nil || !bound
}

// recoveryRefusals returns the create and mint refusals for r's credential.
func (s *Server) recoveryRefusals(r *http.Request) (create, mint string) {
	if s.hasValidPushToken(r) {
		return adminCreateRefusal, adminMintRefusal
	}
	return ownerlessCreateRefusal, ownerlessMintRefusal
}

// recoveryOnlyRefusal reports whether a request from a recovery-only
// credential (see recoveryOnly) is one the rule refuses, with the refusal's
// message: creating a canvas (a create, a push or a copy to an id that does
// not exist) or minting a device. The gate asks it so a refused push never
// uploads; the creating handlers decide again under the canvas lock
// (refuseRecoveryCreate), since the id can disappear in between. A body the
// gate cannot read counts as a create: it fails closed.
func (s *Server) recoveryOnlyRefusal(r *http.Request) (string, bool) {
	if r.Method != http.MethodPost {
		return "", false
	}
	createMsg, mintMsg := s.recoveryRefusals(r)
	var target string
	push := false
	switch {
	case r.URL.Path == "/api/tokens":
		return mintMsg, true
	case r.URL.Path == "/api/canvases":
		id, ok := peekBodyString(r, "id")
		if !ok {
			return createMsg, true
		}
		target = id
	case strings.HasPrefix(r.URL.Path, "/api/push/"):
		id, ok := writeTargetCanvasID(r.URL.Path)
		if !ok {
			return "", false
		}
		target, push = id, true
	case isCopyPath(r.Method, r.URL.Path):
		to, ok := peekBodyString(r, "to")
		if !ok {
			return createMsg, true
		}
		target = to
	default:
		return "", false
	}
	// An invalid id is the handler's 400, not a create.
	if canvas.ValidateID(target) != nil || canvas.Exists(s.canvasesDir, target) {
		return "", false
	}
	// A push to a canvas an interrupted change moved aside puts it back and
	// lands on it (putBackSetAside) rather than creating one; the handler
	// decides again under the lock. An unreadable directory fails closed.
	if push {
		if aside, err := canvas.HasTombstone(s.canvasesDir, target); err == nil && aside {
			return "", false
		}
	}
	return createMsg, true
}

// refuseRecoveryCreate is the under-lock half of the recovery-only rule: a
// handler about to create a canvas -- it holds the id's write lock and has seen
// no canvas there -- calls it, and stops when it reports true (the 403 is
// written). A no-op on an Open hub and on the local daemon.
func (s *Server) refuseRecoveryCreate(w http.ResponseWriter, r *http.Request) bool {
	ctx := r.Context()
	if !s.recoveryOnly(r, claimsFrom(ctx), deviceFrom(ctx)) {
		return false
	}
	createMsg, _ := s.recoveryRefusals(r)
	writeNeedsLogin(w, http.StatusForbidden, createMsg)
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
// account that will own it. The owner recorded is the account's email exactly
// as its sign-ins carry it, since ownership is still matched on email, with the
// account's `sub` as its subject (enforcement moves onto it in #208). The address
// must be BOUND to the account (a verified sign-in claimed it, see
// internal/account), the account must be enabled, and the address must still
// be the one it signs in with -- otherwise the canvas would go to a typo or to
// an address its owner's sessions no longer carry.
//
// Binding picks the account the canvas is meant for; it is not, on its own,
// what stops someone else matching the recorded email. That is
// claimsWithoutForeignEmail's stopgap: a session, subject-pinned device or
// forwarded actor whose subject is not the bound account's is not matched by
// the address. A device minted for the address with no subject on record still
// is, until #208 moves enforcement onto the account. A refusal is an
// errAccountUnusable; any other error is the account store's fail-closed
// state.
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
func (s *Server) stampLegacyOwner(id string, stored canvas.Ref) error {
	if stored.Address != "" {
		return nil
	}
	return canvas.SetOwner(s.metaDir, id, canvas.Ref{Address: adminLabel})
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
	// Grants are the canvas's grants after the call. A transfer drops the
	// canvas's share links; user, group and everyone grants survive it, and
	// are listed here so the operator can see who can still read the canvas.
	Grants []apiclient.CanvasGrant `json:"grants"`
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
//   - the target account is resolved again under the locks, so an account
//     disabled (or an address rebound) since the request was checked does not
//     receive the canvas;
//   - "from", when given, is a compare-and-set: a canvas no longer owned by
//     it is a 409 and nothing is purged;
//   - a canvas already owned by the target account changes nothing and purges
//     nothing;
//   - a legacy canvas with no recorded owner is stamped "admin" before the
//     purge, so a failed stamp aborts with the data intact;
//   - the purge comes before the owner change, so a purge that fails aborts
//     the transfer with owner and data as they were.
//
// One window remains: the owner write (SetOwnerIf) failing AFTER the purge
// succeeded. The canvas then keeps its old owner and has lost its stored data
// -- data is lost, but the canvas has not moved and nothing reaches the new
// owner, so nothing leaks. The 500 says the owner was not recorded.
//
// Share links are dropped in the same write that changes the owner: a link is
// a bearer read credential its creator holds, and the previous owner must not
// keep reading the new owner's content through one. User, group and everyone
// grants say who may see the canvas, not who made it, and are kept; the
// response lists them.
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
	// Checked before taking any lock, for a prompt answer; decided again under
	// the locks below.
	if _, err := s.accountOwner(body.To); err != nil {
		writeAccountOwnerError(w, err)
		return
	}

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
		grants      []canvas.Grant
		ownerErr    error
	)
	err := s.withStorageHeld(id, func(d heldData) error {
		// Strict: an owner that cannot be read must not read as admin-owned.
		cur, curGrants, err := canvas.LoadOwnerGrants(s.metaDir, id)
		if err != nil {
			return err
		}
		grants = curGrants
		current = ownerOrAdmin(cur).Address
		if body.From != nil && current != *body.From {
			mismatch = true
			return nil
		}
		rec, err := s.accountOwner(body.To)
		if err != nil {
			ownerErr = err
			return nil
		}
		newOwner := canvas.Ref{Subject: rec.Subject, Address: rec.Email}
		if current == newOwner.Address {
			return nil
		}
		if err := s.stampLegacyOwner(id, cur); err != nil {
			return err
		}
		if err := d.Purge(); err != nil {
			return err
		}
		// Both locks are held, so nothing can have moved the owner since it was
		// read; the compare-and-set keeps that true by construction.
		grants, transferred, err = canvas.TransferOwnerIf(s.metaDir, id, newOwner, func(c canvas.Ref) bool {
			return ownerOrAdmin(c).Address == current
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
	case ownerErr != nil:
		writeAccountOwnerError(w, ownerErr)
		return
	}
	info, err := canvas.Get(s.canvasesDir, s.metaDir, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to read canvas")
		return
	}
	pub := publicGrants(grants)
	if pub == nil {
		pub = []apiclient.CanvasGrant{}
	}
	writeJSON(w, http.StatusOK, transferResponse{
		ID:            id,
		Owner:         ownerOrAdmin(info.Owner).Address,
		PreviousOwner: info.PreviousOwner.Address,
		Transferred:   transferred,
		Grants:        pub,
	})
}
