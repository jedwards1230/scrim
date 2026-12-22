package server

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/device"
)

// identityFixture is an Accounts hub with something for every branch of the
// identity migration: owners, a previous owner and user-grant targets bound to
// an account, ones bound to nobody, the admin label, a subject already
// recorded under another account, and devices of each kind.
type identityFixture struct {
	s *Server
	// Device ids, by what the migration should do with them.
	pinnable, unbound, sessionMinted, adminDevice string
}

func newIdentityFixture(t *testing.T) identityFixture {
	t.Helper()
	s, _, _ := newOIDCHub(t)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	bindAccount(t, s, "sub-bob", "bob@example.com", true)
	// carol signed in unverified: her address is bound to nobody.
	bindAccount(t, s, "sub-carol", "carol@example.com", false)

	// "shared": bob owned it, alice owns it now; shared with bob, carol, a
	// group and a link.
	ownedCanvas(t, s, "shared", "bob@example.com")
	if _, _, err := canvas.SetOwnerIf(s.metaDir, "shared", canvas.Ref{Address: "alice@example.com"}, func(canvas.Ref) bool { return true }); err != nil {
		t.Fatal(err)
	}
	for _, g := range []canvas.Grant{
		{Kind: canvas.GrantUser, Target: "bob@example.com"},
		{Kind: canvas.GrantUser, Target: "carol@example.com"},
		{Kind: canvas.GrantGroup, Target: "staff"},
		{Kind: canvas.GrantLink, LinkID: "l1", LinkSecretHash: canvas.HashLinkSecret("one")},
	} {
		if err := canvas.AddGrant(s.metaDir, "shared", g); err != nil {
			t.Fatal(err)
		}
	}
	ownedCanvas(t, s, "orphan", "nobody@example.com")
	ownedCanvas(t, s, "legacy", "admin")
	// "pinned" already records a subject the label no longer resolves to:
	// the migration must never change it, and a revert must keep it.
	if _, err := canvas.Create(s.canvasesDir, s.metaDir, "pinned", "", "", "", canvas.Ref{Subject: "sub-elsewhere", Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}

	f := identityFixture{s: s}
	mint := func(name, owner, sub string) string {
		_, d, err := s.devices.Mint(name, owner, sub)
		if err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	f.pinnable = mint("laptop", "alice@example.com", "")
	f.unbound = mint("ci", "nobody@example.com", "")
	f.sessionMinted = mint("phone", "bob@example.com", "sub-bob")
	f.adminDevice = mint("ops", "admin", "")
	return f
}

// metaFiles snapshots every file under the hub's meta dir.
func metaFiles(t *testing.T, s *Server) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(s.metaDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path) // #nosec G304 -- a test's own temp dir
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(s.metaDir, path)
		files[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func assertSameFiles(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if got[name] != want[name] {
			t.Errorf("%s: %s changed:\n got %s\nwant %s", what, name, got[name], want[name])
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("%s: %s appeared", what, name)
		}
	}
}

func runIdentityMigration(t *testing.T, s *Server, query string) identityMigrationResponse {
	t.Helper()
	rec := apiRequest(t, s, http.MethodPost, identityMigrationPath+query, adminCreds, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST %s%s = %d (%s), want 200", identityMigrationPath, query, rec.Code, rec.Body.String())
	}
	var resp identityMigrationResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding %q: %v", rec.Body.String(), err)
	}
	return resp
}

// The counts, changes and lists the fixture yields on a first apply.
var fixturePinned = subjectCounts{
	Owners:         1, // shared -> sub-alice ("pinned" has one; orphan and legacy resolve to nobody)
	PreviousOwners: 1, // shared's bob
	GrantTargets:   1, // shared's bob (carol is unbound)
	Devices:        1, // alice's laptop
}

func fixtureChanges(f identityFixture) []subjectChange {
	return []subjectChange{
		{Kind: "canvas", ID: "shared", Field: fieldOwner, Address: "alice@example.com", Subject: "sub-alice"},
		{Kind: "canvas", ID: "shared", Field: fieldPreviousOwner, Address: "bob@example.com", Subject: "sub-bob"},
		{Kind: "canvas", ID: "shared", Field: fieldGrantTarget, Address: "bob@example.com", Subject: "sub-bob"},
		{Kind: "device", ID: f.pinnable, Field: fieldDevice, Address: "alice@example.com", Subject: "sub-alice"},
	}
}

func checkUnresolved(t *testing.T, f identityFixture, got unresolvedRecords) {
	t.Helper()
	want := unresolvedRecords{
		Owners:       []unresolvedAddress{{Canvas: "orphan", Address: "nobody@example.com"}},
		GrantTargets: []unresolvedAddress{{Canvas: "shared", Address: "carol@example.com"}},
		Devices:      []unresolvedDevice{{ID: f.unbound, Name: "ci", Address: "nobody@example.com"}},
	}
	if !slices.Equal(got.Owners, want.Owners) || !slices.Equal(got.GrantTargets, want.GrantTargets) || !slices.Equal(got.Devices, want.Devices) {
		t.Errorf("unresolved = %+v, want %+v", got, want)
	}
}

func sortedChanges(c []subjectChange) []subjectChange {
	out := slices.Clone(c)
	slices.SortFunc(out, func(a, b subjectChange) int {
		return strings.Compare(a.Kind+a.ID+a.Field+a.Address, b.Kind+b.ID+b.Field+b.Address)
	})
	return out
}

func checkChanges(t *testing.T, what string, got, want []subjectChange) {
	t.Helper()
	if g, w := sortedChanges(got), sortedChanges(want); !slices.Equal(g, w) {
		t.Errorf("%s changes = %+v, want %+v", what, g, w)
	}
}

// TestIdentityMigrationDryRunChangesNothing: a dry run lists exactly the
// changes an apply makes, and what it could not make, and writes nothing --
// before an apply and after one.
func TestIdentityMigrationDryRunChangesNothing(t *testing.T) {
	f := newIdentityFixture(t)
	before := metaFiles(t, f.s)

	resp := runIdentityMigration(t, f.s, "?mode=dry_run")
	if resp.Mode != migrationDryRun {
		t.Errorf("mode = %q, want dry_run", resp.Mode)
	}
	if resp.Pinned != fixturePinned {
		t.Errorf("dry-run pinned = %+v, want %+v", resp.Pinned, fixturePinned)
	}
	checkChanges(t, "dry run", resp.Changes, fixtureChanges(f))
	checkUnresolved(t, f, resp.Unresolved)
	assertSameFiles(t, "after a dry run", metaFiles(t, f.s), before)

	applied := runIdentityMigration(t, f.s, "?mode=apply")
	checkChanges(t, "apply", applied.Changes, resp.Changes)
	after := metaFiles(t, f.s)
	again := runIdentityMigration(t, f.s, "?mode=dry_run")
	if again.Pinned != (subjectCounts{}) || len(again.Changes) != 0 {
		t.Errorf("dry run after an apply = %+v / %+v, want nothing", again.Pinned, again.Changes)
	}
	assertSameFiles(t, "after a dry run following an apply", metaFiles(t, f.s), after)
}

// TestIdentityMigrationApply: an apply pins the bound owner, previous owner,
// grant target and device, leaves everything it could not resolve (and every
// subject already recorded) exactly as it was, and a second apply changes
// nothing at all.
func TestIdentityMigrationApply(t *testing.T) {
	f := newIdentityFixture(t)
	before := metaFiles(t, f.s)

	resp := runIdentityMigration(t, f.s, "?mode=apply")
	if resp.Pinned != fixturePinned {
		t.Errorf("pinned = %+v, want %+v", resp.Pinned, fixturePinned)
	}
	checkChanges(t, "apply", resp.Changes, fixtureChanges(f))
	checkUnresolved(t, f, resp.Unresolved)
	if len(resp.Failed) != 0 || len(resp.Ambiguous) != 0 {
		t.Errorf("failed, ambiguous = %+v, %+v; want none", resp.Failed, resp.Ambiguous)
	}

	owner, grants, err := canvas.LoadOwnerGrants(f.s.metaDir, "shared")
	if err != nil {
		t.Fatal(err)
	}
	if want := (canvas.Ref{Subject: "sub-alice", Address: "alice@example.com"}); owner != want {
		t.Errorf("shared owner = %+v, want %+v", owner, want)
	}
	targets := map[string]string{}
	for _, g := range grants {
		targets[g.Kind+":"+g.Target] = g.TargetSubject
	}
	if want := map[string]string{"user:bob@example.com": "sub-bob", "user:carol@example.com": "", "group:staff": "", "link:": ""}; !maps.Equal(targets, want) {
		t.Errorf("shared grant target subjects = %v, want %v", targets, want)
	}
	info, err := canvas.Get(f.s.canvasesDir, f.s.metaDir, "shared")
	if err != nil {
		t.Fatal(err)
	}
	if want := (canvas.Ref{Subject: "sub-bob", Address: "bob@example.com"}); info.PreviousOwner != want {
		t.Errorf("shared previous owner = %+v, want %+v", info.PreviousOwner, want)
	}

	after := metaFiles(t, f.s)
	for _, id := range []string{"orphan", "legacy", "pinned"} {
		if after[id+".json"] != before[id+".json"] {
			t.Errorf("%s.json changed:\n got %s\nwant %s", id, after[id+".json"], before[id+".json"])
		}
	}

	for id, want := range map[string][2]string{
		f.pinnable:      {"", "sub-alice"},
		f.unbound:       {"", ""},
		f.sessionMinted: {"sub-bob", ""},
		f.adminDevice:   {"", ""},
	} {
		d, ok, err := f.s.devices.Get(id)
		if err != nil || !ok {
			t.Fatalf("Get(%s) = %v, %v", id, ok, err)
		}
		if got := [2]string{d.OwnerSubject, d.PinnedSubject}; got != want {
			t.Errorf("device %s owner/pinned subject = %v, want %v", d.Name, got, want)
		}
		if pinned := d.PinnedAt != nil; pinned != (id == f.pinnable) {
			t.Errorf("device %s pinned_at set = %v, want %v", d.Name, pinned, id == f.pinnable)
		}
	}

	again := runIdentityMigration(t, f.s, "?mode=apply")
	if again.Pinned != (subjectCounts{}) || len(again.Changes) != 0 {
		t.Errorf("second apply = %+v / %+v, want nothing", again.Pinned, again.Changes)
	}
	checkUnresolved(t, f, again.Unresolved)
	assertSameFiles(t, "after a second apply", metaFiles(t, f.s), after)
}

// TestIdentityMigrationRevert: a revert strips what the apply recorded and
// restores every file byte for byte; a subject whose label no longer resolves
// to the account it names is kept, and the revert is itself idempotent.
func TestIdentityMigrationRevert(t *testing.T) {
	f := newIdentityFixture(t)
	before := metaFiles(t, f.s)

	runIdentityMigration(t, f.s, "?mode=apply")
	resp := runIdentityMigration(t, f.s, "?mode=revert")
	if resp.Unpinned != fixturePinned {
		t.Errorf("unpinned = %+v, want %+v", resp.Unpinned, fixturePinned)
	}
	checkChanges(t, "revert", resp.Changes, fixtureChanges(f))
	if want := (subjectCounts{Owners: 1}); resp.Kept != want {
		t.Errorf("kept = %+v, want %+v (the pre-existing subject on \"pinned\")", resp.Kept, want)
	}
	if resp.Pinned != (subjectCounts{}) {
		t.Errorf("a revert pinned %+v", resp.Pinned)
	}
	assertSameFiles(t, "after apply then revert", metaFiles(t, f.s), before)

	again := runIdentityMigration(t, f.s, "?mode=revert")
	if again.Unpinned != (subjectCounts{}) {
		t.Errorf("second revert unpinned = %+v, want nothing", again.Unpinned)
	}
	assertSameFiles(t, "after a second revert", metaFiles(t, f.s), before)
}

// TestIdentityMigrationRevertKeepsAmbiguousSubjects: a subject whose address
// became ambiguous after the apply -- another account asserted it, or its
// account was disabled -- is kept by a revert, because an apply could not
// record it again; a revert then an apply leaves every subject in place.
func TestIdentityMigrationRevertKeepsAmbiguousSubjects(t *testing.T) {
	for name, makeAmbiguous := range map[string]func(*Server){
		"claimed": func(s *Server) {
			bindAccount(t, s, "sub-impostor", "alice@example.com", false)
			bindAccount(t, s, "sub-impostor", "bob@example.com", false)
		},
		"disabled": func(s *Server) {
			setDisabled(t, s, "sub-alice", true)
			setDisabled(t, s, "sub-bob", true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIdentityFixture(t)
			runIdentityMigration(t, f.s, "?mode=apply")
			applied := metaFiles(t, f.s)
			makeAmbiguous(f.s)
			// Only the account store changed since the apply.
			applied["accounts.json"] = metaFiles(t, f.s)["accounts.json"]

			resp := runIdentityMigration(t, f.s, "?mode=revert")
			if resp.Unpinned != (subjectCounts{}) || len(resp.Changes) != 0 {
				t.Errorf("revert unpinned %+v / %+v, want nothing", resp.Unpinned, resp.Changes)
			}
			// Every applied subject, plus the pre-existing one on "pinned".
			want := fixturePinned
			want.Owners++
			if resp.Kept != want {
				t.Errorf("kept = %+v, want %+v", resp.Kept, want)
			}
			runIdentityMigration(t, f.s, "?mode=apply")
			assertSameFiles(t, "after apply, revert, apply", metaFiles(t, f.s), applied)
		})
	}
}

// TestIdentityMigrationRevertKeepsAMovedLabel: a revert strips a subject only
// while its label still resolves to the account it names, so it never drops a
// subject the label could not find again.
func TestIdentityMigrationRevertKeepsAMovedLabel(t *testing.T) {
	f := newIdentityFixture(t)
	runIdentityMigration(t, f.s, "?mode=apply")
	// The owner and bob's grant now name an account their labels do not
	// resolve to.
	if _, err := canvas.UpdateSubjects(f.s.metaDir, "shared", func(sub *canvas.Subjects) bool {
		sub.Owner.Subject = "sub-moved"
		for i := range sub.Grants {
			if sub.Grants[i].TargetSubject != "" {
				sub.Grants[i].TargetSubject = "sub-moved"
			}
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	resp := runIdentityMigration(t, f.s, "?mode=revert")
	if want := (subjectCounts{PreviousOwners: 1, Devices: 1}); resp.Unpinned != want {
		t.Errorf("unpinned = %+v, want %+v", resp.Unpinned, want)
	}
	if want := (subjectCounts{Owners: 2, GrantTargets: 1}); resp.Kept != want {
		t.Errorf("kept = %+v, want %+v", resp.Kept, want)
	}
	owner, grants, err := canvas.LoadOwnerGrants(f.s.metaDir, "shared")
	if err != nil {
		t.Fatal(err)
	}
	if owner.Subject != "sub-moved" {
		t.Errorf("owner subject after the revert = %q, want sub-moved kept", owner.Subject)
	}
	for _, g := range grants {
		if g.Target == "bob@example.com" && g.TargetSubject != "sub-moved" {
			t.Errorf("bob's grant subject after the revert = %q, want sub-moved kept", g.TargetSubject)
		}
	}
}

// TestIdentityMigrationLeavesAmbiguousAddressesUnpinned: an address bound to
// an account that another account has also asserted, or whose account is
// disabled, is listed under ambiguous (an address the other account has
// since moved off included) -- owner, previous owner, grant target
// and device alike -- and left unpinned, by a dry run and an apply.
func TestIdentityMigrationLeavesAmbiguousAddressesUnpinned(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	bindAccount(t, s, "sub-dave", "dave@example.com", true)
	bindAccount(t, s, "sub-impostor", "dave@example.com", false)
	bindAccount(t, s, "sub-erin", "erin@example.com", true)
	setDisabled(t, s, "sub-erin", true)
	// sub-former asserted frank's address once and has since moved off it.
	bindAccount(t, s, "sub-frank", "frank@example.com", true)
	bindAccount(t, s, "sub-former", "frank@example.com", false)
	bindAccount(t, s, "sub-former", "former@example.com", true)
	ownedCanvas(t, s, "franks", "frank@example.com")

	ownedCanvas(t, s, "daves", "erin@example.com")
	if _, _, err := canvas.SetOwnerIf(s.metaDir, "daves", canvas.Ref{Address: "dave@example.com"}, func(canvas.Ref) bool { return true }); err != nil {
		t.Fatal(err)
	}
	ownedCanvas(t, s, "erins", "erin@example.com")
	for id, target := range map[string]string{"daves": "erin@example.com", "erins": "dave@example.com"} {
		if err := canvas.AddGrant(s.metaDir, id, canvas.Grant{Kind: canvas.GrantUser, Target: target}); err != nil {
			t.Fatal(err)
		}
	}
	mint := func(owner string) string {
		_, d, err := s.devices.Mint("ci", owner, "")
		if err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	daveDevice, erinDevice := mint("dave@example.com"), mint("erin@example.com")

	want := []ambiguousRecord{
		{Kind: "canvas", ID: "daves", Field: fieldOwner, Address: "dave@example.com", Reason: ambiguousClaimed},
		{Kind: "canvas", ID: "daves", Field: fieldPreviousOwner, Address: "erin@example.com", Reason: ambiguousDisabled},
		{Kind: "canvas", ID: "daves", Field: fieldGrantTarget, Address: "erin@example.com", Reason: ambiguousDisabled},
		{Kind: "canvas", ID: "erins", Field: fieldOwner, Address: "erin@example.com", Reason: ambiguousDisabled},
		{Kind: "canvas", ID: "erins", Field: fieldGrantTarget, Address: "dave@example.com", Reason: ambiguousClaimed},
		{Kind: "canvas", ID: "franks", Field: fieldOwner, Address: "frank@example.com", Reason: ambiguousClaimed},
		{Kind: "device", ID: daveDevice, Field: fieldDevice, Address: "dave@example.com", Reason: ambiguousClaimed},
		{Kind: "device", ID: erinDevice, Field: fieldDevice, Address: "erin@example.com", Reason: ambiguousDisabled},
	}
	sortAmbiguous := func(a []ambiguousRecord) []ambiguousRecord {
		out := slices.Clone(a)
		slices.SortFunc(out, func(x, y ambiguousRecord) int {
			return strings.Compare(x.Kind+x.ID+x.Field, y.Kind+y.ID+y.Field)
		})
		return out
	}
	before := metaFiles(t, s)
	for _, mode := range []string{migrationDryRun, migrationApply} {
		resp := runIdentityMigration(t, s, "?mode="+mode)
		if got := sortAmbiguous(resp.Ambiguous); !slices.Equal(got, sortAmbiguous(want)) {
			t.Errorf("%s ambiguous = %+v, want %+v", mode, got, sortAmbiguous(want))
		}
		if resp.Pinned != (subjectCounts{}) || len(resp.Changes) != 0 {
			t.Errorf("%s pinned = %+v / %+v, want nothing", mode, resp.Pinned, resp.Changes)
		}
		assertSameFiles(t, "after "+mode, metaFiles(t, s), before)
	}
}

// TestIdentityMigrationIsBareAdminOnly: every credential other than the bare
// admin token is refused and nothing is written.
func TestIdentityMigrationIsBareAdminOnly(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	ownedCanvas(t, s, "c", "alice@example.com")
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	for name, call := range ownershipCallers(t, s, alice) {
		t.Run(name, func(t *testing.T) {
			rec := call(http.MethodPost, identityMigrationPath+"?mode=apply", "")
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
				t.Errorf("identity migration = %d (%q), want 401 or 403", rec.Code, rec.Body.String())
			}
			owner, _, err := canvas.LoadOwnerGrants(s.metaDir, "c")
			if err != nil || owner.Subject != "" {
				t.Errorf("owner after a refused migration = %+v, %v; want no subject", owner, err)
			}
		})
	}
}

// TestIdentityMigrationOnOpenHubIsRefused: an Open hub has no accounts and
// never records a subject.
func TestIdentityMigrationOnOpenHubIsRefused(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	ownedCanvas(t, s, "c", "alice@example.com")
	before := metaFiles(t, s)
	rec := bearerDo(t, s, http.MethodPost, identityMigrationPath+"?mode=apply", "test-push-token", "", nil)
	if rec.Code != http.StatusConflict {
		t.Errorf("identity migration on an Open hub = %d (%q), want 409", rec.Code, rec.Body.String())
	}
	assertSameFiles(t, "after a refused migration", metaFiles(t, s), before)
}

// TestIdentityMigrationRejectsAMalformedQuery: the mode is required and named
// exactly; any other parameter, or a missing, empty, repeated or unknown mode,
// is a 400 that writes nothing -- never read as an apply.
func TestIdentityMigrationRejectsAMalformedQuery(t *testing.T) {
	f := newIdentityFixture(t)
	before := metaFiles(t, f.s)
	for _, q := range []string{"", "?dry_run=true", "?dryrun=true", "?dry_run=", "?mode=", "?mode=Apply", "?mode=preview", "?mode=apply&mode=apply", "?mode=dry_run&revert=true",
		// Pairs URL.Query would drop, leaving mode=apply behind.
		"?mode=apply&mode=dry_run;", "?mode=apply&mode=%zz", "?mode=apply&dry_run=%zz", "?mode=apply&x;y"} {
		rec := apiRequest(t, f.s, http.MethodPost, identityMigrationPath+q, adminCreds, "")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %q = %d (%q), want 400", q, rec.Code, rec.Body.String())
		}
	}
	assertSameFiles(t, "after malformed queries", metaFiles(t, f.s), before)
}

// TestIdentityMigrationRunsOneAtATime: a call while another run holds the
// migration is refused, whatever its mode, and writes nothing.
func TestIdentityMigrationRunsOneAtATime(t *testing.T) {
	f := newIdentityFixture(t)
	before := metaFiles(t, f.s)
	f.s.hubCfg.identityMigrationMu.Lock()
	for _, mode := range []string{migrationDryRun, migrationApply, migrationRevert} {
		rec := apiRequest(t, f.s, http.MethodPost, identityMigrationPath+"?mode="+mode, adminCreds, "")
		if rec.Code != http.StatusConflict {
			t.Errorf("%s during another run = %d (%q), want 409", mode, rec.Code, rec.Body.String())
		}
	}
	f.s.hubCfg.identityMigrationMu.Unlock()
	assertSameFiles(t, "after refused concurrent runs", metaFiles(t, f.s), before)
	runIdentityMigration(t, f.s, "?mode=apply")
}

// rollBackDevices rewrites the device store as a binary from before the
// identity migration would on its next write -- dropping the fields it does
// not know -- and reloads it.
func rollBackDevices(t *testing.T, s *Server) {
	t.Helper()
	path := filepath.Join(s.metaDir, "tokens.json")
	raw, err := os.ReadFile(path) // #nosec G304 -- a test's own temp dir
	if err != nil {
		t.Fatal(err)
	}
	var records []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &records); err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		delete(r, "pinned_subject")
		delete(r, "pinned_at")
	}
	out, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
	s.devices = device.New(s.metaDir, device.DefaultIdleTTL, device.DefaultMaxLifetime)
}

// TestPinningKeepsTheDisableOutcome: a device the migration pins acts as the
// account it was pinned to, which is the account its address was bound to --
// the one an unpinned device of that address acts as (#208) -- so in every
// disable state it gets what the unpinned device gets, and a rollback to a
// binary that predates the pin leaves the device and those outcomes unchanged.
func TestPinningKeepsTheDisableOutcome(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	bindAccount(t, s, "sub-bob", "bob@example.com", true)
	ownedCanvas(t, s, "c", "bob@example.com")
	bobDevice, d, err := s.devices.Mint("ci", "bob@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	status := func(token string) int {
		return apiRequest(t, s, http.MethodGet, "/api/canvases/c/files", apiCreds{bearer: token}, "").Code
	}
	if got := status(bobDevice); got != http.StatusOK {
		t.Fatalf("before the migration = %d, want 200", got)
	}
	runIdentityMigration(t, s, "?mode=apply")
	if pinned, _, _ := s.devices.Get(d.ID); pinned.PinnedSubject != "sub-bob" || pinned.OwnerSubject != "" {
		t.Fatalf("device after the migration = %+v, want pinned to sub-bob, owner subject untouched", pinned)
	}
	// control is minted after the migration, so it is the same device unpinned.
	control, _, err := s.devices.Mint("ci-control", "bob@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	bindAccount(t, s, "sub-claimant", "bob@example.com", false)
	// Each state, and what an unpinned device gets in it (a bound address is
	// decided by its own account alone).
	check := func(when string) {
		t.Helper()
		for _, st := range []struct {
			name              string
			claimant, account bool
			want              int
		}{
			{"every account enabled", false, false, http.StatusOK},
			{"a disabled claimant of the address", true, false, http.StatusOK},
			{"the bound account disabled", false, true, http.StatusForbidden},
		} {
			setDisabled(t, s, "sub-claimant", st.claimant)
			setDisabled(t, s, "sub-bob", st.account)
			if got, ctl := status(bobDevice), status(control); got != ctl || got != st.want {
				t.Errorf("%s, %s = %d, unpinned control %d; want both %d", when, st.name, got, ctl, st.want)
			}
		}
		setDisabled(t, s, "sub-claimant", false)
		setDisabled(t, s, "sub-bob", false)
	}
	check("pinned")

	// With the bound account's record gone, the pinned device's account has no
	// record and the control's address is bound to nobody: both act as no
	// account and are refused.
	accountsPath := filepath.Join(s.metaDir, "accounts.json")
	saved, err := os.ReadFile(accountsPath)
	if err != nil {
		t.Fatal(err)
	}
	var recs []map[string]any
	if err := json.Unmarshal(saved, &recs); err != nil {
		t.Fatal(err)
	}
	recs = slices.DeleteFunc(recs, func(r map[string]any) bool { return r["sub"] == "sub-bob" })
	if err := os.WriteFile(accountsPath, []byte(mustJSON(t, recs)), 0o600); err != nil {
		t.Fatal(err)
	}
	s.accounts = account.New(s.metaDir)
	setDisabled(t, s, "sub-claimant", true)
	if got, ctl := status(bobDevice), status(control); got != ctl || got != http.StatusForbidden {
		t.Errorf("pinned, bound account gone, a disabled claimant = %d, unpinned control %d; want both 403", got, ctl)
	}
	if err := os.WriteFile(accountsPath, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	s.accounts = account.New(s.metaDir)

	rollBackDevices(t, s)
	after, _, _ := s.devices.Get(d.ID)
	d.LastUsed = after.LastUsed // used above
	if a, b := mustJSON(t, after), mustJSON(t, d); a != b {
		t.Errorf("device after a rollback = %+v, want the pre-migration %+v", after, d)
	}
	check("rolled back")
}

// TestPinningChangesNoRecoveryOrWhoami: a pinned device answers whoami
// exactly as before the pin (it already acted as that account through the
// binding), and once the account registry is lost it acts as no account and
// creates nothing.
func TestPinningChangesNoRecoveryOrWhoami(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	bindAccount(t, s, "sub-bob", "bob@example.com", true)
	bobDevice, _, err := s.devices.Mint("ci", "bob@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	whoami := func() string {
		rec := apiRequest(t, s, http.MethodGet, "/api/whoami", apiCreds{bearer: bobDevice}, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("whoami = %d (%s)", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	before := whoami()
	runIdentityMigration(t, s, "?mode=apply")
	if got := whoami(); got != before {
		t.Errorf("whoami after the pin = %s, want unchanged %s", got, before)
	}

	// The registry is lost: the address is bound to nobody again.
	if err := os.Remove(filepath.Join(s.metaDir, "accounts.json")); err != nil {
		t.Fatal(err)
	}
	s.accounts = account.New(s.metaDir)
	rec := apiRequest(t, s, http.MethodPost, "/api/canvases", apiCreds{bearer: bobDevice}, `{"id":"new-one"}`)
	if rec.Code != http.StatusForbidden {
		t.Errorf("create by a pinned device whose address is unbound = %d (%s), want 403", rec.Code, rec.Body.String())
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestIdentityMigrationLeavesUnknownMetadataFieldsAlone: a canvas whose
// metadata carries a field this version does not model is listed as failed
// in every mode and its file is never rewritten, so no run drops the field;
// the other canvases are still migrated.
func TestIdentityMigrationLeavesUnknownMetadataFieldsAlone(t *testing.T) {
	f := newIdentityFixture(t)
	s := f.s
	ownedCanvas(t, s, "newer", "alice@example.com")
	path := filepath.Join(s.metaDir, "newer.json")
	body := []byte(`{"owner":"alice@example.com","from_a_newer_scrim":true}`)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{migrationDryRun, migrationApply, migrationRevert} {
		rec := apiRequest(t, s, http.MethodPost, identityMigrationPath+"?mode="+mode, adminCreds, "")
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s = %d (%s), want 500", mode, rec.Code, rec.Body.String())
		}
		var resp identityMigrationResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Failed) != 1 || resp.Failed[0].ID != "newer" || !strings.Contains(resp.Failed[0].Error, "does not know") {
			t.Errorf("%s: failed = %+v, want only newer, for its unknown fields", mode, resp.Failed)
		}
		if got, _ := os.ReadFile(path); !bytes.Equal(got, body) {
			t.Errorf("%s rewrote newer's metadata: %s", mode, got)
		}
		if mode == migrationApply && resp.Pinned != fixturePinned {
			t.Errorf("apply pinned %+v, want the rest of the fixture %+v", resp.Pinned, fixturePinned)
		}
	}
}
