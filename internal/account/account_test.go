package account

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

// fixedClock returns a Store clock that the test advances by hand.
func fixedClock(start time.Time) (func() time.Time, func(time.Duration)) {
	now := start
	return func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) }
}

func newStore(t *testing.T, dir string) *Store {
	t.Helper()
	s := New(dir)
	if err := s.Err(); err != nil {
		t.Fatalf("New(%s).Err() = %v, want nil", dir, err)
	}
	return s
}

func mustUpsert(t *testing.T, s *Store, p Profile) Record {
	t.Helper()
	rec, _, err := s.Upsert(p)
	if err != nil {
		t.Fatalf("Upsert(%+v) error = %v", p, err)
	}
	return rec
}

// TestMissingFileIsEmptyStore: a hub's first boot has no accounts.json, and
// that must be an empty, working store -- not the fail-closed state, which
// would lock every person out of a fresh hub.
func TestMissingFileIsEmptyStore(t *testing.T) {
	dir := t.TempDir()
	s := newStore(t, dir)

	recs, err := s.List()
	if err != nil || len(recs) != 0 {
		t.Fatalf("List() = %v, %v; want empty, nil", recs, err)
	}
	if _, err := os.Stat(filepath.Join(dir, fileName)); !os.IsNotExist(err) {
		t.Fatalf("accounts.json exists before any account was recorded (stat err %v)", err)
	}
	if _, created, err := s.Upsert(Profile{Subject: "sub-a", Email: "a@example.com"}); err != nil || !created {
		t.Fatalf("Upsert on a fresh store = created %v, err %v; want true, nil", created, err)
	}
	info, err := os.Stat(filepath.Join(dir, fileName))
	if err != nil {
		t.Fatalf("accounts.json not written: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("accounts.json mode = %v, want 0600", info.Mode().Perm())
	}
}

// TestCorruptFileFailsClosed: every way the file can be wrong puts the store in
// its error state, every operation then errors, and nothing ever writes over
// the file -- it is never silently reset to empty.
func TestCorruptFileFailsClosed(t *testing.T) {
	cases := []struct {
		name    string
		content string
		asDir   bool
	}{
		{name: "not json", content: "{ not the registry"},
		{name: "wrong shape", content: `{"sub":"x"}`},
		{name: "record without subject", content: `[{"email":"a@example.com"}]`},
		{name: "duplicate subject", content: `[{"sub":"a"},{"sub":"a"}]`},
		{name: "one email bound to two accounts", content: `[{"sub":"a","bound_emails":["x@example.com"]},{"sub":"b","bound_emails":["X@example.com"]}]`},
		{name: "unreadable", asDir: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, fileName)
			if tc.asDir {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}

			s := New(dir)
			if s.Err() == nil {
				t.Fatal("Err() = nil for a corrupt registry, want the fail-closed error")
			}

			ops := map[string]func() error{
				"Upsert": func() error {
					_, _, err := s.Upsert(Profile{Subject: "sub-new", Email: "new@example.com", EmailVerified: true})
					return err
				},
				"Lookup":          func() error { _, _, err := s.Lookup("a"); return err },
				"List":            func() error { _, err := s.List(); return err },
				"SetDisabled":     func() error { _, _, err := s.SetDisabled("a", true); return err },
				"SubjectDisabled": func() error { _, err := s.SubjectDisabled("a"); return err },
				"EmailDisabled":   func() error { _, err := s.EmailDisabled("x@example.com"); return err },
				"ResolveEmail":    func() error { _, _, err := s.ResolveEmail("x@example.com"); return err },
			}
			for name, op := range ops {
				if err := op(); err == nil {
					t.Errorf("%s on a corrupt store returned nil error, want it to fail closed", name)
				}
			}

			if tc.asDir {
				return
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, []byte(tc.content)) {
				t.Errorf("corrupt registry was rewritten to %q, want it left untouched", got)
			}
		})
	}
}

// TestUpsertCreatesThenRefreshes covers the record's lifecycle across logins:
// created on the first, refreshed on later ones (email, groups and name are
// REPLACED), with the creation time and the disabled flag preserved, and the
// whole thing surviving a reload from disk.
func TestUpsertCreatesThenRefreshes(t *testing.T) {
	dir := t.TempDir()
	s := newStore(t, dir)
	clock, advance := fixedClock(time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC))
	s.now = clock

	first, created, err := s.Upsert(Profile{
		Subject: "sub-bob", Email: "bob@example.com", EmailVerified: true,
		Name: "Bob", Groups: []string{"eng", "", "eng", "ops"},
	})
	if err != nil || !created {
		t.Fatalf("first Upsert = created %v, err %v; want true, nil", created, err)
	}
	if !slices.Equal(first.Groups, []string{"eng", "ops"}) {
		t.Errorf("groups = %v, want [eng ops] (empties and duplicates dropped)", first.Groups)
	}
	advance(time.Hour)
	steps := []struct {
		name string
		p    Profile
	}{
		{"new email", Profile{Subject: "sub-bob", Email: "robert@example.com", EmailVerified: true, Name: "Bob", Groups: []string{"eng", "ops"}}},
		{"new groups", Profile{Subject: "sub-bob", Email: "robert@example.com", EmailVerified: true, Name: "Bob", Groups: []string{"admins"}}},
		{"groups removed, name changed, email unverified", Profile{Subject: "sub-bob", Email: "robert@example.com", Name: "Robert"}},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			rec, created, err := s.Upsert(step.p)
			if err != nil || created {
				t.Fatalf("refresh Upsert = created %v, err %v; want false, nil", created, err)
			}
			if rec.Email != step.p.Email || rec.EmailVerified != step.p.EmailVerified || rec.Name != step.p.Name {
				t.Errorf("record = %+v, want the profile's email/verified/name", rec)
			}
			if !slices.Equal(rec.Groups, cleanGroups(step.p.Groups)) {
				t.Errorf("groups = %v, want %v (replaced, not merged)", rec.Groups, step.p.Groups)
			}
			if !rec.CreatedAt.Equal(first.CreatedAt) {
				t.Errorf("CreatedAt moved from %v to %v on refresh", first.CreatedAt, rec.CreatedAt)
			}
			if key := NormalizeEmail(step.p.Email); !slices.Contains(rec.SeenEmails, key) {
				t.Errorf("SeenEmails = %v, want it to include %q", rec.SeenEmails, key)
			}
			if !rec.LastLoginAt.Equal(clock()) {
				t.Errorf("LastLoginAt = %v, want %v", rec.LastLoginAt, clock())
			}

			reloaded, ok, err := newStore(t, dir).Lookup("sub-bob")
			if err != nil || !ok {
				t.Fatalf("Lookup after reload = %v, %v", ok, err)
			}
			if reloaded.Email != rec.Email || !slices.Equal(reloaded.Groups, rec.Groups) || !slices.Equal(reloaded.SeenEmails, rec.SeenEmails) {
				t.Errorf("reloaded record = %+v, want %+v", reloaded, rec)
			}
		})
	}
}

func TestUpsertRejectsEmptySubject(t *testing.T) {
	s := newStore(t, t.TempDir())
	if _, _, err := s.Upsert(Profile{Email: "a@example.com", EmailVerified: true}); err == nil {
		t.Fatal("Upsert with no subject succeeded, want ErrNoSubject")
	}
	if recs, _ := s.List(); len(recs) != 0 {
		t.Errorf("an empty-subject profile left records %v", recs)
	}
}

// TestEmailBinding is the pending-grant rule: an email-targeted grant resolves
// to the account that first logged in with that address VERIFIED, and never to
// one that asserted it unverified.
func TestEmailBinding(t *testing.T) {
	cases := []struct {
		name   string
		logins []Profile
		// disable, when set, disables this subject before the logins run.
		disable string
		lookup  string
		wantSub string // "" = the email resolves to nobody
	}{
		{
			name:    "verified email inherits the pending grant",
			logins:  []Profile{{Subject: "sub-bob", Email: "bob@example.com", EmailVerified: true}},
			lookup:  "bob@example.com",
			wantSub: "sub-bob",
		},
		{
			name:   "unverified email does not",
			logins: []Profile{{Subject: "sub-mallory", Email: "bob@example.com"}},
			lookup: "bob@example.com",
		},
		{
			name: "an unverified claimant cannot block the verified owner",
			logins: []Profile{
				{Subject: "sub-mallory", Email: "bob@example.com"},
				{Subject: "sub-bob", Email: "bob@example.com", EmailVerified: true},
			},
			lookup:  "bob@example.com",
			wantSub: "sub-bob",
		},
		{
			name: "first verified login wins; a later one cannot take the address over",
			logins: []Profile{
				{Subject: "sub-bob", Email: "bob@example.com", EmailVerified: true},
				{Subject: "sub-other", Email: "bob@example.com", EmailVerified: true},
			},
			lookup:  "bob@example.com",
			wantSub: "sub-bob",
		},
		{
			name: "the binding survives an email change",
			logins: []Profile{
				{Subject: "sub-bob", Email: "bob@example.com", EmailVerified: true},
				{Subject: "sub-bob", Email: "robert@example.com", EmailVerified: true},
			},
			lookup:  "bob@example.com",
			wantSub: "sub-bob",
		},
		{
			name: "an address verified later binds then",
			logins: []Profile{
				{Subject: "sub-bob", Email: "bob@example.com"},
				{Subject: "sub-bob", Email: "bob@example.com", EmailVerified: true},
			},
			lookup:  "bob@example.com",
			wantSub: "sub-bob",
		},
		{
			name:    "matching ignores case and surrounding space",
			logins:  []Profile{{Subject: "sub-bob", Email: "Bob@Example.com", EmailVerified: true}},
			lookup:  " bob@example.COM ",
			wantSub: "sub-bob",
		},
		{
			name: "a disabled account binds nothing",
			logins: []Profile{
				{Subject: "sub-bob", Email: "old@example.com"},
				{Subject: "sub-bob", Email: "bob@example.com", EmailVerified: true},
			},
			disable: "sub-bob",
			lookup:  "bob@example.com",
		},
		{
			name:   "an empty email binds nothing",
			logins: []Profile{{Subject: "sub-bob", EmailVerified: true}},
			lookup: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := newStore(t, dir)
			for i, p := range tc.logins {
				mustUpsert(t, s, p)
				if i == 0 && tc.disable != "" {
					if _, _, err := s.SetDisabled(tc.disable, true); err != nil {
						t.Fatal(err)
					}
				}
			}
			// Check both the live store and a reload: a binding is only real if it
			// survives a restart.
			for _, store := range []*Store{s, newStore(t, dir)} {
				rec, ok, err := store.ResolveEmail(tc.lookup)
				if err != nil {
					t.Fatalf("ResolveEmail error = %v", err)
				}
				if tc.wantSub == "" {
					if ok {
						t.Errorf("ResolveEmail(%q) = %s, want no account", tc.lookup, rec.Subject)
					}
					continue
				}
				if !ok || rec.Subject != tc.wantSub {
					t.Errorf("ResolveEmail(%q) = %q (ok=%v), want %q", tc.lookup, rec.Subject, ok, tc.wantSub)
				}
			}
		})
	}
}

// TestDisableAndReenable covers the hub-side off switch and both lookups the
// gate uses, plus persistence across a reload.
func TestDisableAndReenable(t *testing.T) {
	dir := t.TempDir()
	s := newStore(t, dir)
	mustUpsert(t, s, Profile{Subject: "sub-bob", Email: "bob@example.com", EmailVerified: true})
	mustUpsert(t, s, Profile{Subject: "sub-alice", Email: "alice@example.com", EmailVerified: true})

	if _, found, err := s.SetDisabled("sub-nobody", true); err != nil || found {
		t.Fatalf("SetDisabled(unknown) = found %v, err %v; want false, nil (no account is created)", found, err)
	}
	if recs, _ := s.List(); len(recs) != 2 {
		t.Fatalf("SetDisabled on an unknown subject created a record: %v", recs)
	}

	steps := []struct {
		name     string
		disabled bool
	}{
		{"disable", true},
		{"disable again is a no-op", true},
		{"re-enable", false},
		{"disable once more", true},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			rec, found, err := s.SetDisabled("sub-bob", step.disabled)
			if err != nil || !found {
				t.Fatalf("SetDisabled = found %v, err %v", found, err)
			}
			if rec.Disabled != step.disabled || (rec.DisabledAt != nil) != step.disabled {
				t.Errorf("record Disabled=%v DisabledAt=%v, want disabled=%v", rec.Disabled, rec.DisabledAt, step.disabled)
			}
			for _, store := range []*Store{s, newStore(t, dir)} {
				if got, err := store.SubjectDisabled("sub-bob"); err != nil || got != step.disabled {
					t.Errorf("SubjectDisabled(bob) = %v, %v; want %v", got, err, step.disabled)
				}
				if got, err := store.EmailDisabled("BOB@example.com"); err != nil || got != step.disabled {
					t.Errorf("EmailDisabled(bob) = %v, %v; want %v", got, err, step.disabled)
				}
				if got, _ := store.SubjectDisabled("sub-alice"); got {
					t.Error("disabling bob disabled alice")
				}
				if got, _ := store.EmailDisabled("alice@example.com"); got {
					t.Error("disabling bob disabled alice's email")
				}
			}
		})
	}

	// An email bound to a disabled account stays disabled after the account
	// moves to another address -- it is still that person's address.
	mustUpsert(t, s, Profile{Subject: "sub-bob", Email: "robert@example.com", EmailVerified: true})
	if got, _ := s.EmailDisabled("bob@example.com"); !got {
		t.Error("EmailDisabled(old bound address of a disabled account) = false, want true")
	}
	for _, unknown := range []string{"", "nobody@example.com"} {
		if got, _ := s.EmailDisabled(unknown); got {
			t.Errorf("EmailDisabled(%q) = true, want false", unknown)
		}
	}
	if got, _ := s.SubjectDisabled(""); got {
		t.Error("SubjectDisabled(\"\") = true, want false")
	}
}

// TestFailedWriteLeavesMemoryUnchanged: Upsert and SetDisabled are
// all-or-nothing, so a login or admin action that could not persist leaves no
// in-memory change the next restart would silently undo.
func TestFailedWriteLeavesMemoryUnchanged(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("relies on POSIX directory permissions denying a non-root writer")
	}
	dir := t.TempDir()
	s := newStore(t, dir)
	mustUpsert(t, s, Profile{Subject: "sub-bob", Email: "bob@example.com"})

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if _, _, err := s.Upsert(Profile{Subject: "sub-new", Email: "new@example.com", EmailVerified: true}); err == nil {
		t.Fatal("Upsert into a read-only meta dir succeeded, want an error")
	}
	if _, ok, _ := s.Lookup("sub-new"); ok {
		t.Error("a failed Upsert left a new account in memory")
	}
	if _, ok, _ := s.ResolveEmail("new@example.com"); ok {
		t.Error("a failed Upsert left an email binding in memory")
	}
	if _, _, err := s.Upsert(Profile{Subject: "sub-bob", Email: "changed@example.com"}); err == nil {
		t.Fatal("refresh into a read-only meta dir succeeded, want an error")
	}
	if rec, _, _ := s.Lookup("sub-bob"); rec.Email != "bob@example.com" {
		t.Errorf("a failed refresh changed the email to %q", rec.Email)
	}
	if _, _, err := s.SetDisabled("sub-bob", true); err == nil {
		t.Fatal("SetDisabled into a read-only meta dir succeeded, want an error")
	}
	if got, _ := s.SubjectDisabled("sub-bob"); got {
		t.Error("a failed SetDisabled left the account disabled in memory")
	}
}

// TestReturnedRecordsAreCopies: a caller mutating a returned record must not
// reach into the store.
func TestReturnedRecordsAreCopies(t *testing.T) {
	s := newStore(t, t.TempDir())
	rec := mustUpsert(t, s, Profile{Subject: "sub-bob", Email: "bob@example.com", EmailVerified: true, Groups: []string{"eng"}})
	rec.Groups[0] = "tampered"
	rec.BoundEmails[0] = "tampered"
	got, _, _ := s.Lookup("sub-bob")
	if got.Groups[0] != "eng" || got.BoundEmails[0] != "bob@example.com" {
		t.Errorf("store record changed through a returned copy: %+v", got)
	}
}

// TestDisabledAccountIsNotRefreshed: a disabled account's login is refused,
// and the refused login must not rewrite the identity the admin disabled --
// least of all move it off the email its outstanding credentials carry.
func TestDisabledAccountIsNotRefreshed(t *testing.T) {
	dir := t.TempDir()
	s := newStore(t, dir)
	before := mustUpsert(t, s, Profile{Subject: "sub-bob", Email: "bob@example.com", Groups: []string{"eng"}})
	disabled, _, err := s.SetDisabled("sub-bob", true)
	if err != nil {
		t.Fatal(err)
	}

	got, created, err := s.Upsert(Profile{Subject: "sub-bob", Email: "new@example.com", EmailVerified: true, Groups: []string{"admins"}})
	if err != nil || created {
		t.Fatalf("Upsert of a disabled account = created %v, err %v; want false, nil", created, err)
	}
	if !got.Disabled {
		t.Fatal("Upsert of a disabled account returned an enabled record; the caller could not refuse the login")
	}
	for _, store := range []*Store{s, newStore(t, dir)} {
		rec, _, _ := store.Lookup("sub-bob")
		if rec.Email != before.Email || !slices.Equal(rec.Groups, before.Groups) || !rec.UpdatedAt.Equal(disabled.UpdatedAt) {
			t.Errorf("a refused login rewrote the disabled account: %+v", rec)
		}
		if _, ok, _ := store.ResolveEmail("new@example.com"); ok {
			t.Error("a refused login bound a new address")
		}
	}
}

// TestEmailDisabledRule pins how an email-only credential (a user token, or a
// forwarded actor whose subject has no account) finds the person it stands for.
func TestEmailDisabledRule(t *testing.T) {
	cases := []struct {
		name    string
		logins  []Profile
		disable []string
		query   string
		want    bool
	}{
		{
			name:    "a token minted under an address the account has since left",
			logins:  []Profile{{Subject: "sub-alice", Email: "alice@example.com"}, {Subject: "sub-alice", Email: "alice2@example.com"}},
			disable: []string{"sub-alice"},
			query:   "alice@example.com",
			want:    true,
		},
		{
			name:    "a bound address left behind by its disabled holder",
			logins:  []Profile{{Subject: "sub-alice", Email: "alice@example.com", EmailVerified: true}, {Subject: "sub-alice", Email: "alice2@example.com", EmailVerified: true}},
			disable: []string{"sub-alice"},
			query:   "alice@example.com",
			want:    true,
		},
		{
			// The address is bound to victim, so victim's state alone decides
			// it: disabling some other account that once asserted it unverified
			// does not refuse victim's email-only credentials or forwarded agents.
			name: "a disabled unverified claimant of a bound address does not refuse it",
			logins: []Profile{
				{Subject: "sub-victim", Email: "victim@example.com", EmailVerified: true},
				{Subject: "sub-mallory", Email: "victim@example.com"},
			},
			disable: []string{"sub-mallory"},
			query:   "victim@example.com",
			want:    false,
		},
		{
			name: "a disabled claimant whose current email is a bound address does not refuse it",
			logins: []Profile{
				{Subject: "sub-victim", Email: "victim@example.com", EmailVerified: true},
				{Subject: "sub-mallory", Email: "mallory@example.com", EmailVerified: true},
				{Subject: "sub-mallory", Email: "victim@example.com"},
			},
			disable: []string{"sub-mallory"},
			query:   "victim@example.com",
			want:    false,
		},
		{
			// Bound to nobody: no binding decides, so any disabled claimant
			// refuses it (an email cannot say which account minted the token).
			name: "a disabled unverified claimant of an unbound address refuses it",
			logins: []Profile{
				{Subject: "sub-mallory", Email: "victim@example.com"},
			},
			disable: []string{"sub-mallory"},
			query:   "VICTIM@example.com",
			want:    true,
		},
		{
			name: "an enabled claimant does not shield a disabled holder, nor the reverse",
			logins: []Profile{
				{Subject: "sub-victim", Email: "victim@example.com", EmailVerified: true},
				{Subject: "sub-mallory", Email: "victim@example.com"},
			},
			query: "victim@example.com",
			want:  false,
		},
		{
			name: "the bound holder disabled is refused even if a squatter is not",
			logins: []Profile{
				{Subject: "sub-victim", Email: "victim@example.com", EmailVerified: true},
				{Subject: "sub-mallory", Email: "victim@example.com"},
			},
			disable: []string{"sub-victim"},
			query:   "victim@example.com",
			want:    true,
		},
		{
			name: "an unbound address shared by two unverified accounts errs toward refusing",
			logins: []Profile{
				{Subject: "sub-a", Email: "shared@example.com"},
				{Subject: "sub-b", Email: "shared@example.com"},
			},
			disable: []string{"sub-b"},
			query:   "shared@example.com",
			want:    true,
		},
		{
			name:   "an enabled account is not refused",
			logins: []Profile{{Subject: "sub-alice", Email: "alice@example.com"}},
			query:  "alice@example.com",
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := newStore(t, dir)
			for _, p := range tc.logins {
				mustUpsert(t, s, p)
			}
			for _, sub := range tc.disable {
				if _, _, err := s.SetDisabled(sub, true); err != nil {
					t.Fatal(err)
				}
			}
			for _, store := range []*Store{s, newStore(t, dir)} {
				if got, err := store.EmailDisabled(tc.query); err != nil || got != tc.want {
					t.Errorf("EmailDisabled(%q) = %v, %v; want %v", tc.query, got, err, tc.want)
				}
			}
		})
	}
}

// TestUpsertNeverBindsAdmin: "admin" is the label the hub records for what the
// admin push token made. A verified sign-in asserting it, in any case or with
// surrounding space, gets an account but binds nothing, so the address
// resolves to nobody. The record still shows the asserted email.
func TestUpsertNeverBindsAdmin(t *testing.T) {
	for _, email := range []string{"admin", "Admin", " ADMIN "} {
		t.Run(email, func(t *testing.T) {
			s := newStore(t, t.TempDir())
			rec := mustUpsert(t, s, Profile{Subject: "sub-x", Email: email, EmailVerified: true})
			if len(rec.BoundEmails) != 0 {
				t.Fatalf("BoundEmails = %v, want none", rec.BoundEmails)
			}
			if rec.Email != email {
				t.Fatalf("Email = %q, want %q", rec.Email, email)
			}
			if _, ok, err := s.ResolveEmail("admin"); err != nil || ok {
				t.Fatalf("ResolveEmail(admin) = ok %v, err %v; want unbound", ok, err)
			}
			// A later, ordinary verified address still binds.
			rec = mustUpsert(t, s, Profile{Subject: "sub-x", Email: "x@example.com", EmailVerified: true})
			if !slices.Equal(rec.BoundEmails, []string{"x@example.com"}) {
				t.Fatalf("BoundEmails = %v, want [x@example.com]", rec.BoundEmails)
			}
		})
	}
}

func TestNormalizeEmail(t *testing.T) {
	for in, want := range map[string]string{
		"Bob@Example.COM": "bob@example.com",
		"  bob@x  ":       "bob@x",
		"":                "",
	} {
		if got := NormalizeEmail(in); got != want {
			t.Errorf("NormalizeEmail(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestResolveEmailContested: the bound account, and whether any other account
// has asserted the address, current or past, verified or not.
func TestResolveEmailContested(t *testing.T) {
	s := New(t.TempDir())
	up := func(sub, email string, verified bool) {
		t.Helper()
		if _, _, err := s.Upsert(Profile{Subject: sub, Email: email, EmailVerified: verified}); err != nil {
			t.Fatal(err)
		}
	}
	up("sub-a", "a@example.com", true)
	up("sub-b", "b@example.com", true)
	up("sub-x", "B@example.com", false)
	up("sub-c", "c@example.com", true)
	up("sub-y", "c@example.com", false)
	up("sub-y", "y@example.com", true) // moved off c@, still asserted it once
	for _, c := range []struct {
		email            string
		sub              string
		bound, contested bool
	}{
		{"a@example.com", "sub-a", true, false},
		{" A@Example.com ", "sub-a", true, false},
		{"b@example.com", "sub-b", true, true},
		{"c@example.com", "sub-c", true, true},
		{"nobody@example.com", "", false, false},
		{"", "", false, false},
	} {
		rec, bound, contested, err := s.ResolveEmailContested(c.email)
		if err != nil || rec.Subject != c.sub || bound != c.bound || contested != c.contested {
			t.Errorf("ResolveEmailContested(%q) = %q, %v, %v, %v; want %q, %v, %v", c.email, rec.Subject, bound, contested, err, c.sub, c.bound, c.contested)
		}
	}
}
