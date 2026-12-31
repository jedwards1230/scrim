package server

import (
	"cmp"
	"errors"
	"net/http"
	"net/url"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
)

// identityMigrationPath is the identity migration's route, shared by
// routes.go, the gate and the tests so they cannot drift.
const identityMigrationPath = "/api/identity-migration"

// The identity migration's modes, passed as ?mode= (required).
const (
	migrationDryRun = "dry_run"
	migrationApply  = "apply"
	migrationRevert = "revert"
)

// The kinds of record a subject is on, as the response and the pin ledger name
// them. A deleted canvas goes by its item's ID, not by the canvas ID, which
// another canvas may have by now.
const (
	kindCanvas  = "canvas"
	kindDeleted = "deleted_canvas"
	kindDevice  = "device"
)

// The fields a subject is recorded on, as the response names them.
const (
	fieldOwner         = "owner"
	fieldPreviousOwner = "previous_owner"
	fieldGrantTarget   = "grant_target"
	fieldDevice        = "device"
)

// Why an address is ambiguous (see identityMigration.resolve).
const (
	ambiguousClaimed  = "claimed_by_another_account"
	ambiguousDisabled = "account_disabled"
	// ambiguousPinnedElsewhere: an earlier run pinned the record to another
	// account (pinLedger), and an older scrim has since dropped the pin.
	ambiguousPinnedElsewhere = "pinned_to_another_account_before"
)

// subjectCounts counts subject fields by the kind of record they qualify.
type subjectCounts struct {
	Owners         int `json:"owners"`
	PreviousOwners int `json:"previous_owners"`
	GrantTargets   int `json:"grant_targets"`
	Devices        int `json:"devices"`
}

// add counts one subject on field.
func (c *subjectCounts) add(field string) {
	switch field {
	case fieldOwner:
		c.Owners++
	case fieldPreviousOwner:
		c.PreviousOwners++
	case fieldGrantTarget:
		c.GrantTargets++
	case fieldDevice:
		c.Devices++
	}
}

// subjectChange is one subject the migration records (apply, dry run) or
// removes (revert): on canvas, deleted canvas or device id, which field, the
// address it qualifies and the subject.
type subjectChange struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Field   string `json:"field"`
	Address string `json:"address"`
	Subject string `json:"subject"`
}

// ambiguousRecord is a record with no subject whose address is bound to an
// account but is not safe to pin to it: another account has asserted the
// address, or the bound account is disabled. It is left as it is.
type ambiguousRecord struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Field   string `json:"field"`
	Address string `json:"address"`
	Reason  string `json:"reason"`
}

// unresolvedAddress is one canvas owner or user-grant target whose address is
// bound to no account.
type unresolvedAddress struct {
	Canvas string `json:"canvas"`
	// DeletedID is the item it is in Recently deleted.
	DeletedID string `json:"deleted_id,omitempty"`
	Address   string `json:"address"`
}

// unresolvedDevice is one live device with no subject whose owner address is
// bound to no account.
type unresolvedDevice struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
}

// unresolvedRecords lists what the migration could not pin, left untouched.
type unresolvedRecords struct {
	Owners       []unresolvedAddress `json:"owners"`
	GrantTargets []unresolvedAddress `json:"grant_targets"`
	Devices      []unresolvedDevice  `json:"devices"`
}

// identityMigrationFailure is one record the migration could not read or
// write.
type identityMigrationFailure struct {
	Kind  string `json:"kind"` // or "ledger" (the pin ledger could not be saved; no ID)
	ID    string `json:"id"`
	Error string `json:"error"`
}

// identityMigrationResponse is POST /api/identity-migration's body.
type identityMigrationResponse struct {
	Mode string `json:"mode"`
	// Pinned counts the subjects recorded (on a dry run, that would be). Zero
	// on a revert.
	Pinned subjectCounts `json:"pinned"`
	// Unpinned counts the subjects a revert removed. Zero otherwise.
	Unpinned subjectCounts `json:"unpinned"`
	// Kept counts the subjects a revert left because their address no longer
	// resolves to the account they name, or is ambiguous. Zero otherwise.
	Kept subjectCounts `json:"kept"`
	// Changes lists every subject counted under Pinned or Unpinned.
	Changes []subjectChange `json:"changes"`
	// Unresolved lists the owners, user-grant targets and devices with no
	// subject whose address is bound to no account. Empty on a revert.
	Unresolved unresolvedRecords `json:"unresolved"`
	// Ambiguous lists the records with no subject whose address is bound but
	// not safe to pin (ambiguousRecord). Empty on a revert.
	Ambiguous []ambiguousRecord          `json:"ambiguous"`
	Failed    []identityMigrationFailure `json:"failed"`
}

// handleIdentityMigration serves POST /api/identity-migration (hub mode,
// Accounts hubs, bare admin push token only): it records the account subject
// behind every address already on disk (#208), the account that decides access
// on an Accounts hub, so a later change of binding cannot move them. ?mode= is
// required:
//
//   - apply records, under each canvas's write lock, the subject of the
//     account an address is bound to (account.Store.ResolveEmailContested) on the
//     owner, the previous owner and every user-grant target that has none yet,
//     and pins every live device with no subject whose owner address is bound
//     (device.Store.Pin, which records it apart from the device's own
//     OwnerSubject). The admin label names no account and is skipped.
//   - It is additive and idempotent: it only fills a subject that is empty,
//     never changes one, so a second run records nothing new.
//   - An address bound to nobody is listed under unresolved, and one that is
//     bound but that another account has asserted, whose account is disabled,
//     or that an earlier apply pinned to a different account (the pin ledger,
//     identity_pins.go: an older scrim dropped that pin since) under
//     ambiguous; all are left as they are. (A previous owner
//     is provenance only, so an unbound one is just left.)
//   - dry_run reports exactly what apply would do, every change listed, and
//     writes nothing.
//   - revert strips the canvas subjects again, but only where the label still
//     resolves, unambiguously, to the account the subject names: one whose
//     label is now bound elsewhere or to nobody, ambiguous or held by a
//     disabled account is kept (counted under kept), because an apply could
//     not record it again. A canvas records no marker of who wrote a subject,
//     so this also strips one a later write recorded (a transfer, a new
//     grant) when its label resolves that way -- one an apply would record
//     again. Devices are unpinned only where the migration pinned them, under
//     the same rule. Applying and then reverting, with no other change in
//     between, restores the files byte for byte.
//   - A canvas whose metadata carries a field this version does not model
//     (written by a newer scrim, or by hand) is listed under failed and left
//     unwritten in every mode, so no run drops that field; a scrim that knows
//     the field has to migrate it.
//
// A query that does not parse, any other parameter, or a missing, repeated or
// unknown mode is a 400, so a mistyped preview never applies. One run at a time: a second concurrent call
// is a 409. An apply only records what access is already decided by: an
// address with no subject is decided through its binding, which is what it
// records. A ledger that cannot be read is a 503 before anything runs.
// Canvases in Recently deleted are migrated like live ones: their owners can have
// them back, so they too must not follow an address to somebody else.
// There is no startup sweep: the operator runs it. One record failing does not
// stop the rest; the response lists it and answers 500, and re-running
// finishes the job (except for the unknown-field case above).
func (s *Server) handleIdentityMigration(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwnershipAdmin(w, r) {
		return
	}
	mode, msg := identityMigrationMode(r)
	if msg != "" {
		writeJSONError(w, http.StatusBadRequest, msg)
		return
	}
	if !s.hubCfg.identityMigrationMu.TryLock() {
		writeJSONError(w, http.StatusConflict, "an identity migration is already running")
		return
	}
	defer s.hubCfg.identityMigrationMu.Unlock()
	// Fail closed: an unreadable account store would report every address as
	// bound to nobody.
	if err := s.accounts.Err(); err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "account registry unavailable")
		return
	}
	if s.devices != nil && s.devices.Err() != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "device store unavailable")
		return
	}
	// Fail closed again: a run that cannot see what earlier runs pinned must
	// not pin anything.
	ledger, err := loadPinLedger(s.metaDir)
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "the identity migration's pin ledger cannot be read")
		return
	}
	m := &identityMigration{
		s:      s,
		dryRun: mode == migrationDryRun,
		revert: mode == migrationRevert,
		ledger: ledger,
		seen:   map[string]bool{},
	}
	m.resp = identityMigrationResponse{
		Mode:    mode,
		Changes: []subjectChange{},
		Unresolved: unresolvedRecords{
			Owners:       []unresolvedAddress{},
			GrantTargets: []unresolvedAddress{},
			Devices:      []unresolvedDevice{},
		},
		Ambiguous: []ambiguousRecord{},
		Failed:    []identityMigrationFailure{},
	}
	// Before the live ones are listed, for what is restored meanwhile.
	m.deleted()
	infos, err := canvas.List(s.canvasesDir, s.metaDir)
	if err != nil {
		logging.Error(logging.CategoryHTTP, errors.New("identity migration: listing canvases failed"))
		writeJSONError(w, http.StatusInternalServerError, "listing canvases failed")
		return
	}
	for _, info := range infos {
		if err := m.canvas(info.ID); err != nil {
			m.failed(kindCanvas, info.ID, err)
		}
	}
	// Once more, for what was deleted meanwhile.
	m.deleted()
	m.devices()
	if !m.dryRun {
		if err := m.ledger.save(); err != nil {
			logging.Error(logging.CategoryHTTP, err)
			m.resp.Failed = append(m.resp.Failed, identityMigrationFailure{Kind: "ledger", Error: "the pin ledger could not be written; re-run the migration"})
		}
	}

	status := http.StatusOK
	if len(m.resp.Failed) > 0 {
		logging.Error(logging.CategoryHTTP, errors.New("identity migration: some records could not be migrated"))
		status = http.StatusInternalServerError
	}
	writeJSON(w, status, m.resp)
}

// identityMigrationMode reads the required ?mode=, refusing (with the 400
// message) a missing, empty, repeated or unknown one and any other parameter.
func identityMigrationMode(r *http.Request) (string, string) {
	// URL.Query drops a pair it cannot parse and keeps the rest, so a
	// malformed query could still apply.
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", "malformed query"
	}
	for k := range q {
		if k != "mode" {
			return "", "unknown query parameter: the only parameter is mode"
		}
	}
	if v := q["mode"]; len(v) == 1 {
		switch v[0] {
		case migrationDryRun, migrationApply, migrationRevert:
			return v[0], ""
		}
	}
	return "", "mode is required, once: dry_run, apply or revert"
}

// identityMigration is one run of the identity migration.
type identityMigration struct {
	s              *Server
	dryRun, revert bool
	ledger         *pinLedger
	seen           map[string]bool // the deleted canvases it has dealt with
	resp           identityMigrationResponse
}

// failed reports a canvas, live or deleted, that err kept from being migrated.
func (m *identityMigration) failed(kind, id string, err error) {
	msg := "the canvas's metadata could not be read or written"
	switch {
	case errors.Is(err, canvas.ErrMetaUnknownFields):
		msg = "the canvas's metadata has fields this version of scrim does not know; left unchanged"
	case errors.Is(err, canvas.ErrReservedID):
		msg = reservedNameFailure
	case errors.Is(err, errTrashPending):
		msg = err.Error() + "; re-run the migration"
	}
	m.resp.Failed = append(m.resp.Failed, identityMigrationFailure{Kind: kind, ID: id, Error: msg})
}

// resolve returns the subject of the account address is bound to, and, when
// it is bound, why it is ambiguous (empty when it is not): the bound account
// is disabled, or another account has asserted the address (its current email
// or any address it has signed in with, verified or not). Both are read from
// the account store as it is now, for each record, so an account that signs
// in during a run counts from the next record on. The admin label names no
// account.
func (m *identityMigration) resolve(address string) (sub string, bound bool, ambiguous string, err error) {
	if address == "" || isAdminOwner(address) {
		return "", false, "", nil
	}
	rec, ok, contested, err := m.s.accounts.ResolveEmailContested(address)
	if err != nil || !ok {
		return "", false, "", err
	}
	switch {
	case rec.Disabled:
		ambiguous = ambiguousDisabled
	case contested:
		ambiguous = ambiguousClaimed
	}
	return rec.Subject, true, ambiguous, nil
}

// canvasField is one subject-bearing field of a canvas, as canvas() walks
// them.
type canvasField struct {
	field string
	ref   *canvas.Ref
	// listUnresolved reports whether an unbound address is listed under
	// unresolved (owners and grant targets; not a previous owner).
	listUnresolved bool
}

// canvasRecord is a canvas's metadata as the migration has it: canvas id's under
// metaDir, live, or in Recently deleted as item deletedID.
type canvasRecord struct{ metaDir, id, deletedID string }

func (r canvasRecord) kind() string {
	if r.deletedID != "" {
		return kindDeleted
	}
	return kindCanvas
}

// deleted migrates the canvases in Recently deleted that it hasn't yet, each
// under the store's lock.
func (m *identityMigration) deleted() {
	m.s.settleAll()
	for _, it := range m.s.trash.all() {
		if m.seen[it.id] {
			continue
		}
		m.seen[it.id] = true
		if err := m.deletedItem(it.id); err != nil {
			m.failed(kindDeleted, it.id, err)
		}
	}
}

func (m *identityMigration) deletedItem(id string) error {
	t := m.s.trash
	t.mu.Lock()
	defer t.mu.Unlock()
	it := t.items[id]
	if it == nil {
		return nil // restored or gone meanwhile
	}
	if it.State != trashKept {
		return errTrashPending
	}
	return m.update(canvasRecord{metaDir: it.metaDir(), id: it.Canvas, deletedID: id})
}

// canvas migrates canvas id under its write lock.
func (m *identityMigration) canvas(id string) error {
	unlock, err := m.s.lockAuthorized(identity.Claims{Admin: true}, identity.Manage, id)
	if err != nil {
		return err
	}
	defer unlock()
	if !canvas.Exists(m.s.canvasesDir, id) {
		return nil
	}
	return m.update(canvasRecord{metaDir: m.s.metaDir, id: id})
}

// update migrates one canvas's metadata. Everything it reports is added only once
// its write (if any) has succeeded.
func (m *identityMigration) update(rec canvasRecord) error {
	kind, id := rec.kind(), cmp.Or(rec.deletedID, rec.id)
	var (
		counts, kept subjectCounts
		changes      []subjectChange
		ambiguous    []ambiguousRecord
		owners       []unresolvedAddress
		targets      []unresolvedAddress
		adopted      []subjectChange
		resolveErr   error
	)
	edit := func(sub *canvas.Subjects) bool {
		// The grants' refs are copies, written back below.
		grantRefs := make([]canvas.Ref, len(sub.Grants))
		fields := []canvasField{
			{fieldOwner, &sub.Owner, true},
			{fieldPreviousOwner, &sub.PreviousOwner, false},
		}
		for i, g := range sub.Grants {
			if g.Kind != canvas.GrantUser || g.Target == "" {
				continue
			}
			grantRefs[i] = canvas.Ref{Subject: g.TargetSubject, Address: g.Target}
			fields = append(fields, canvasField{fieldGrantTarget, &grantRefs[i], true})
		}
		changed := false
		for _, f := range fields {
			want, bound, why, err := m.resolve(f.ref.Address)
			if err != nil {
				resolveErr = err
				return false
			}
			switch {
			case m.revert:
				if f.ref.Subject == "" {
					continue
				}
				if !bound || want != f.ref.Subject || why != "" {
					kept.add(f.field)
					continue
				}
				changes = append(changes, subjectChange{Kind: kind, ID: id, Field: f.field, Address: f.ref.Address, Subject: f.ref.Subject})
				counts.add(f.field)
				f.ref.Subject = ""
				changed = true
			case f.ref.Subject != "":
				// Already recorded: never changed. One that is what an apply
				// would record is adopted into the ledger (adopt), so a run whose
				// ledger save failed does not leave its pins unguarded.
				if bound && why == "" && f.ref.Subject == want {
					adopted = append(adopted, subjectChange{Kind: kind, ID: id, Field: f.field, Address: f.ref.Address, Subject: want})
				}
			case !bound:
				if f.listUnresolved && f.ref.Address != "" && !isAdminOwner(f.ref.Address) {
					u := unresolvedAddress{Canvas: rec.id, DeletedID: rec.deletedID, Address: f.ref.Address}
					if f.field == fieldOwner {
						owners = append(owners, u)
					} else {
						targets = append(targets, u)
					}
				}
			case why != "":
				ambiguous = append(ambiguous, ambiguousRecord{Kind: kind, ID: id, Field: f.field, Address: f.ref.Address, Reason: why})
			case m.pinnedElsewhere(kind, id, f.field, f.ref.Address, want):
				ambiguous = append(ambiguous, ambiguousRecord{Kind: kind, ID: id, Field: f.field, Address: f.ref.Address, Reason: ambiguousPinnedElsewhere})
			default:
				changes = append(changes, subjectChange{Kind: kind, ID: id, Field: f.field, Address: f.ref.Address, Subject: want})
				counts.add(f.field)
				f.ref.Subject = want
				changed = true
			}
		}
		for i := range sub.Grants {
			if grantRefs[i].Address != "" {
				sub.Grants[i].TargetSubject = grantRefs[i].Subject
			}
		}
		return changed && !m.dryRun
	}
	if _, err := canvas.UpdateSubjects(rec.metaDir, rec.id, edit); err != nil {
		return err
	}
	if resolveErr != nil {
		return resolveErr
	}
	m.record(counts, kept, changes)
	m.note(changes)
	m.adopt(adopted)
	m.resp.Ambiguous = append(m.resp.Ambiguous, ambiguous...)
	m.resp.Unresolved.Owners = append(m.resp.Unresolved.Owners, owners...)
	m.resp.Unresolved.GrantTargets = append(m.resp.Unresolved.GrantTargets, targets...)
	return nil
}

// record adds one record's counts and changes to the response.
func (m *identityMigration) record(counts, kept subjectCounts, changes []subjectChange) {
	total := &m.resp.Pinned
	if m.revert {
		total = &m.resp.Unpinned
	}
	total.Owners += counts.Owners
	total.PreviousOwners += counts.PreviousOwners
	total.GrantTargets += counts.GrantTargets
	total.Devices += counts.Devices
	m.resp.Kept.Owners += kept.Owners
	m.resp.Kept.PreviousOwners += kept.PreviousOwners
	m.resp.Kept.GrantTargets += kept.GrantTargets
	m.resp.Kept.Devices += kept.Devices
	m.resp.Changes = append(m.resp.Changes, changes...)
}

// pinnedElsewhere reports whether an earlier run pinned the record to an
// account other than want (pinLedger): an older scrim has dropped that pin
// since, and the address now resolves elsewhere. It is left for the operator
// (a transfer settles it), never re-pinned to the new account.
func (m *identityMigration) pinnedElsewhere(kind, id, field, address, want string) bool {
	prev, ok := m.ledger.earlier(kind, id, field, address)
	return ok && prev != want
}

// note keeps the ledger in step with changes a run made: an apply records each
// pin, a revert forgets each one it removed. A dry run changes nothing.
func (m *identityMigration) note(changes []subjectChange) {
	if m.dryRun {
		return
	}
	for _, c := range changes {
		if m.revert {
			m.ledger.forget(c.Kind, c.ID, c.Field, c.Address)
		} else {
			m.ledger.record(c.Kind, c.ID, c.Field, c.Address, c.Subject)
		}
	}
}

// adopt records in the ledger, on an apply, the subjects a record already
// carries that are exactly what an apply would pin -- unless the ledger
// already has an entry for them. A run whose ledger save failed has pinned
// records the ledger does not know; the next apply finds them already pinned
// and records nothing new, so without this the guard against re-pinning them
// elsewhere after a rollback would never hold. A revert strips exactly such
// subjects and forgets them again, so apply-then-revert still leaves no file.
func (m *identityMigration) adopt(changes []subjectChange) {
	if m.dryRun || m.revert {
		return
	}
	for _, c := range changes {
		m.ledger.adopt(c.Kind, c.ID, c.Field, c.Address, c.Subject)
	}
}

// devices migrates the device store. Apply pins every live device with no
// subject whose owner address is bound and unambiguous; revert unpins every
// device the migration pinned whose address still resolves, unambiguously, to
// the same account. Devices owned by the admin label are the operator migration's to
// report.
func (m *identityMigration) devices() {
	if m.s.devices == nil {
		return
	}
	all, err := m.s.devices.All()
	if err != nil {
		m.resp.Failed = append(m.resp.Failed, identityMigrationFailure{Kind: kindDevice, Error: "the device store could not be read"})
		return
	}
	fail := func(id string) {
		m.resp.Failed = append(m.resp.Failed, identityMigrationFailure{Kind: kindDevice, ID: id, Error: "the device could not be read or written"})
	}
	one := subjectCounts{Devices: 1}
	for _, d := range all {
		if m.revert {
			if d.PinnedSubject == "" {
				continue
			}
			want, bound, why, err := m.resolve(d.OwnerEmail)
			switch {
			case err != nil:
				fail(d.ID)
			case !bound || want != d.PinnedSubject || why != "":
				m.record(subjectCounts{}, one, nil)
			default:
				if changed, err := m.s.devices.Unpin(d.ID, d.PinnedSubject); err != nil {
					fail(d.ID)
				} else if changed {
					change := []subjectChange{{Kind: kindDevice, ID: d.ID, Field: fieldDevice, Address: d.OwnerEmail, Subject: d.PinnedSubject}}
					m.record(one, subjectCounts{}, change)
					m.note(change)
				}
			}
			continue
		}
		if d.OwnerSubject == "" && d.PinnedSubject != "" {
			// Pinned already, perhaps by a run whose ledger save failed (see adopt).
			if want, bound, why, err := m.resolve(d.OwnerEmail); err == nil && bound && why == "" && want == d.PinnedSubject {
				m.adopt([]subjectChange{{Kind: kindDevice, ID: d.ID, Field: fieldDevice, Address: d.OwnerEmail, Subject: want}})
			}
			continue
		}
		if d.AccountSubject() != "" || d.Revoked || m.s.devices.Expired(d) || isAdminOwner(d.OwnerEmail) {
			continue
		}
		want, bound, why, err := m.resolve(d.OwnerEmail)
		change := []subjectChange{{Kind: kindDevice, ID: d.ID, Field: fieldDevice, Address: d.OwnerEmail, Subject: want}}
		switch {
		case err != nil:
			fail(d.ID)
		case !bound:
			m.resp.Unresolved.Devices = append(m.resp.Unresolved.Devices, unresolvedDevice{ID: d.ID, Name: d.Name, Address: d.OwnerEmail})
		case why != "":
			m.resp.Ambiguous = append(m.resp.Ambiguous, ambiguousRecord{Kind: kindDevice, ID: d.ID, Field: fieldDevice, Address: d.OwnerEmail, Reason: why})
		case m.pinnedElsewhere(kindDevice, d.ID, fieldDevice, d.OwnerEmail, want):
			m.resp.Ambiguous = append(m.resp.Ambiguous, ambiguousRecord{Kind: kindDevice, ID: d.ID, Field: fieldDevice, Address: d.OwnerEmail, Reason: ambiguousPinnedElsewhere})
		case m.dryRun:
			m.record(one, subjectCounts{}, change)
		default:
			if changed, err := m.s.devices.Pin(d.ID, want); err != nil {
				fail(d.ID)
			} else if changed {
				m.record(one, subjectCounts{}, change)
				m.note(change)
			}
		}
	}
}
