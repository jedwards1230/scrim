package server

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
)

// operatorMigrationPath is the operator migration's route, shared by
// routes.go, the gate and the tests so they cannot drift.
const operatorMigrationPath = "/api/operator-migration"

// migrationOperator names the account the migration moves canvases to.
type migrationOperator struct {
	Subject string `json:"sub"`
	Email   string `json:"email"`
}

// migratedCanvas is one canvas the migration moved, or would move.
type migratedCanvas struct {
	ID            string `json:"id"`
	PreviousOwner string `json:"previous_owner"`
	// LinksDropped is how many share links the move dropped (on a dry run,
	// would drop).
	LinksDropped int `json:"links_dropped"`
}

// migrationFailure is one canvas the migration could not move.
type migrationFailure struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

// adminDevice is a live device whose owner is "admin": one the admin push
// token minted with no owner before #192. The migration lists them, id and
// name only, for the operator to revoke.
type adminDevice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// operatorMigrationResponse is POST /api/operator-migration's body.
type operatorMigrationResponse struct {
	DryRun   bool              `json:"dry_run"`
	Operator migrationOperator `json:"operator"`
	// Canvases are the admin-owned canvases moved to the operator, or, on a
	// dry run, the ones that would be.
	Canvases []migratedCanvas   `json:"canvases"`
	Failed   []migrationFailure `json:"failed"`
	// AdminDevices are the live devices owned by "admin", for the operator to
	// revoke (DELETE /api/tokens/{id}). The migration does not revoke them:
	// a CI job may still depend on one. Until revoked, each still writes the
	// canvases left admin-owned, and on an Accounts hub creates nothing.
	AdminDevices []adminDevice `json:"admin_devices"`
	// UnboundDevices are the live devices that act as no account: minted with
	// no subject for an address no account is bound to, and never pinned (see
	// deviceAccount). An Accounts hub refuses each one (#208) until its
	// address is bound -- it then acts as that account -- so the operator
	// revokes it or has its person re-mint it from their own session.
	UnboundDevices []adminDevice `json:"unbound_devices"`
}

// handleOperatorMigration serves POST /api/operator-migration (hub mode,
// Accounts hubs, bare admin push token only; ?dry_run=true lists without
// moving): it moves every admin-owned canvas to the configured operator
// account (HubOptions.OperatorEmail), the one-time cutover that lets the person
// who ran the hub with the admin token see and own what it created (#192).
//
//   - It refuses to run unless the operator address is bound to an enabled
//     account (a real, verified sign-in), so canvases never go to a typo.
//   - Each moved canvas records its previous owner (`admin`).
//   - Share links are dropped in the same write that changes the owner, as a
//     transfer drops them: a link is a bearer read credential that whoever
//     held the admin token (or an admin-owned device) handed out, and it
//     must not keep reading what is now a person's canvas. The response
//     counts them per canvas. User, group and everyone grants are kept.
//   - It is idempotent: a canvas it moved is no longer admin-owned, so a
//     re-run moves nothing.
//   - It lists the live devices owned by "admin", and the live unbound ones
//     (minted by the admin token for an address no account holds), for the
//     operator to revoke; it does not revoke them itself.
//   - It purges no canvas storage. A change of author purges (see transfer)
//     because a new author could rewrite the script to read what viewers gave
//     the old one; here the new author is the operator, who held the admin
//     token and so could already rewrite every one of these canvases.
//
// Each canvas moves under its own write lock, re-reading its owner there, so
// a concurrent write, delete or transfer is either wholly before or after it.
// One canvas failing (its metadata unreadable) does not stop the rest; the
// response lists it and answers 500, and re-running finishes the job.
func (s *Server) handleOperatorMigration(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwnershipAdmin(w, r) {
		return
	}
	dryRun := false
	if raw := r.URL.Query().Get("dry_run"); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "dry_run must be true or false")
			return
		}
		dryRun = v
	}
	if s.hubCfg.operatorEmail == "" {
		writeJSONError(w, http.StatusConflict, "no operator account is configured: start the hub with --operator-email (or SCRIM_OPERATOR_EMAIL)")
		return
	}
	rec, operator, err := s.accountOwner(s.hubCfg.operatorEmail)
	if err != nil {
		writeAccountOwnerError(w, err)
		return
	}

	admins, unbound, err := s.legacyDevices()
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "device store unavailable")
		return
	}

	infos, err := canvas.List(s.canvasesDir, s.metaDir)
	if err != nil {
		logging.Error(logging.CategoryHTTP, errors.New("operator migration: listing canvases failed"))
		writeJSONError(w, http.StatusInternalServerError, "listing canvases failed")
		return
	}
	resp := operatorMigrationResponse{
		DryRun:         dryRun,
		Operator:       migrationOperator{Subject: rec.Subject, Email: rec.Email},
		Canvases:       []migratedCanvas{},
		Failed:         []migrationFailure{},
		AdminDevices:   admins,
		UnboundDevices: unbound,
	}
	for _, info := range infos {
		var moved bool
		var links int
		var err error
		if dryRun {
			moved, links, err = s.adminOwned(info.ID)
		} else {
			moved, links, err = s.migrateToOperator(info.ID, operator)
		}
		switch {
		case errors.Is(err, canvas.ErrReservedID):
			resp.Failed = append(resp.Failed, migrationFailure{ID: info.ID, Error: reservedNameFailure})
		case err != nil:
			resp.Failed = append(resp.Failed, migrationFailure{ID: info.ID, Error: "the canvas's metadata could not be read or written"})
		case moved:
			resp.Canvases = append(resp.Canvases, migratedCanvas{ID: info.ID, PreviousOwner: "admin", LinksDropped: links})
		}
	}
	status := http.StatusOK
	if len(resp.Failed) > 0 {
		logging.Error(logging.CategoryHTTP, errors.New("operator migration: some canvases could not be moved"))
		status = http.StatusInternalServerError
	}
	writeJSON(w, status, resp)
}

// legacyDevices returns the live devices the recovery rule holds back on an
// Accounts hub that the operator should revoke: those whose owner is "admin"
// (any spelling, see isAdminOwner), and the ones that act as no account (see
// deviceAccount).
// An error is the device store's fail-closed state.
func (s *Server) legacyDevices() (admins, unbound []adminDevice, err error) {
	admins, unbound = []adminDevice{}, []adminDevice{}
	if s.devices == nil {
		return admins, unbound, nil
	}
	all, err := s.devices.All()
	if err != nil {
		return nil, nil, err
	}
	for _, d := range all {
		if d.Revoked || s.devices.Expired(d) {
			continue
		}
		switch {
		case isAdminOwner(d.OwnerEmail):
			admins = append(admins, adminDevice{ID: d.ID, Name: d.Name})
		case s.deviceAccount(d) == "":
			unbound = append(unbound, adminDevice{ID: d.ID, Name: d.Name})
		}
	}
	return admins, unbound, nil
}

// adminOwned reports whether canvas id is admin-owned, and how many share
// links moving it would drop, reading its metadata strictly: unreadable
// metadata is an error, never "admin". It is the dry run's question.
func (s *Server) adminOwned(id string) (bool, int, error) {
	if err := canvas.CheckReserved(s.metaDir, id); err != nil {
		return false, 0, err
	}
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		return false, 0, err
	}
	return ownerOrAdmin(owner).Address == adminLabel, countLinks(grants), nil
}

// migrateToOperator moves canvas id to operator (the operator account's email
// and subject) if it is still admin-owned,
// under the canvas's write lock, dropping its share links in the same write
// (canvas.TransferOwnerIf), and reports whether it moved and how many links
// it dropped. A canvas deleted since the listing moves nothing. Every grant
// change takes the same write lock, so the links counted here are the ones
// the write drops.
func (s *Server) migrateToOperator(id string, operator canvas.Ref) (bool, int, error) {
	unlock, err := s.lockAuthorized(identity.Claims{Admin: true}, identity.Manage, id)
	if err != nil {
		return false, 0, err
	}
	defer unlock()
	if !canvas.Exists(s.canvasesDir, id) {
		return false, 0, nil
	}
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		return false, 0, err
	}
	if ownerOrAdmin(owner).Address != adminLabel {
		return false, 0, nil
	}
	if err := s.stampLegacyOwner(id, owner); err != nil {
		return false, 0, err
	}
	kept, moved, err := canvas.TransferOwnerIf(s.metaDir, id, operator, func(cur canvas.Ref) bool {
		return ownerOrAdmin(cur).Address == adminLabel
	})
	if err != nil || !moved {
		return false, 0, err
	}
	s.retireFrames(id)
	s.endPageTools(ofCanvas(id))
	return true, countLinks(grants) - countLinks(kept), nil
}

// countLinks counts the share-link grants in grants.
func countLinks(grants []canvas.Grant) int {
	n := 0
	for _, g := range grants {
		if g.Kind == canvas.GrantLink {
			n++
		}
	}
	return n
}
