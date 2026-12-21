package agentconn

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// newStore returns a store over a fresh temp meta dir with a controllable
// clock, plus the clock's setter -- the touch/revocation rules are all about
// time, so a real clock would make them untestable or flaky.
func newStore(t *testing.T) (*Store, func(time.Time)) {
	t.Helper()
	dir := t.TempDir()
	s := New(dir)
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	return s, func(v time.Time) { now = v }
}

// admit is a shorthand for the common Admit call: it fails the test on a store
// error (the fail-closed cases assert on the error explicitly instead).
func admit(t *testing.T, s *Store, subject, clientID string) bool {
	t.Helper()
	ok, err := s.Admit(subject, clientID, subject+"@example.com")
	if err != nil {
		t.Fatalf("Admit(%q, %q): %v", subject, clientID, err)
	}
	return ok
}

// TestAdmitRecordsAndLists covers the happy path: a first call creates a row,
// a second reuses it, and the row is visible only to its own principal.
func TestAdmitRecordsAndLists(t *testing.T) {
	s, _ := newStore(t)

	if !admit(t, s, "sub-alice", "claude") {
		t.Fatal("first Admit refused, want it admitted")
	}
	if !admit(t, s, "sub-alice", "claude") {
		t.Fatal("second Admit refused, want it admitted")
	}

	got, err := s.List("sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("alice has %d connections, want exactly one row per (subject, client)", len(got))
	}
	if got[0].ClientID != "claude" || got[0].Subject != "sub-alice" {
		t.Errorf("record = %+v, want it keyed on alice+claude", got[0])
	}
	if got[0].FirstSeen.IsZero() || got[0].LastSeen.IsZero() {
		t.Errorf("record timestamps = %+v, want both populated", got[0])
	}
	if got[0].Revoked() {
		t.Error("a fresh connection reports as revoked, want it live")
	}

	// A second client for the same principal is its own connection.
	admit(t, s, "sub-alice", "other-agent")
	if got, _ := s.List("sub-alice"); len(got) != 2 {
		t.Errorf("alice has %d connections after a second client, want 2", len(got))
	}

	// Another principal's connections are not hers, and an empty subject lists
	// nothing at all.
	admit(t, s, "sub-bob", "claude")
	if got, _ := s.List("sub-alice"); len(got) != 2 {
		t.Errorf("alice sees %d connections, want only her own 2", len(got))
	}
	if got, _ := s.List(""); got != nil {
		t.Errorf("List(\"\") = %v, want nothing -- a caller with no subject has no agents", got)
	}
}

// TestRevokedConnectionIsBlocked is the property the feature exists for:
// revoking a connection blocks that client on its very next request, and
// touches no other client or principal.
func TestRevokedConnectionIsBlocked(t *testing.T) {
	s, setNow := newStore(t)
	base := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)

	admit(t, s, "sub-alice", "claude")
	admit(t, s, "sub-alice", "other-agent")
	admit(t, s, "sub-bob", "claude")

	recs, _ := s.List("sub-alice")
	var claudeID string
	for _, rec := range recs {
		if rec.ClientID == "claude" {
			claudeID = rec.ID
		}
	}
	if claudeID == "" {
		t.Fatal("no claude connection to revoke")
	}
	setNow(base.Add(time.Minute))
	ok, err := s.Revoke(claudeID, "sub-alice")
	if err != nil || !ok {
		t.Fatalf("Revoke = (%v, %v), want (true, nil)", ok, err)
	}

	setNow(base.Add(2 * time.Minute))
	if admit(t, s, "sub-alice", "claude") {
		t.Error("a revoked connection was admitted, want it blocked on its next request")
	}
	if !admit(t, s, "sub-alice", "other-agent") {
		t.Error("alice's other agent was blocked, want the revocation scoped to one client")
	}
	if !admit(t, s, "sub-bob", "claude") {
		t.Error("bob's connection was blocked, want the revocation scoped to one principal")
	}

	// The revoked row stays listed, marked, so the page can show it as history.
	recs, _ = s.List("sub-alice")
	for _, rec := range recs {
		if rec.ID == claudeID && !rec.Revoked() {
			t.Error("the revoked connection no longer reports as revoked")
		}
	}
}

// TestRevocationIsSticky: once revoked, a connection stays blocked whatever
// the client does on its own -- a refreshed token or a fresh authorization at
// the IdP reaches the hub as the same (subject, client) pair and is refused --
// across a reload from disk, until the principal restores it.
func TestRevocationIsSticky(t *testing.T) {
	s, setNow := newStore(t)
	base := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)

	admit(t, s, "sub-alice", "claude")
	recs, _ := s.List("sub-alice")
	setNow(base)
	if ok, _ := s.Revoke(recs[0].ID, "sub-alice"); !ok {
		t.Fatal("Revoke did not take")
	}

	for _, after := range []time.Duration{time.Second, time.Hour, 30 * 24 * time.Hour} {
		setNow(base.Add(after))
		if admit(t, s, "sub-alice", "claude") {
			t.Fatalf("a revoked connection was admitted %v later, want it blocked until restored", after)
		}
	}
	recs, _ = s.List("sub-alice")
	if !recs[0].Revoked() {
		t.Error("the connection stopped reporting revoked without a restore")
	}
	reloaded := New(filepath.Dir(s.path))
	if ok, err := reloaded.Admit("sub-alice", "claude", ""); ok || err != nil {
		t.Errorf("after a reload, Admit = (%v, %v), want (false, nil)", ok, err)
	}
}

// TestRevocationHoldsWithoutClientID: the HMAC forwarded-identity plane carries
// no client id, so it keys on the subject's empty-client row, and revoking that
// row blocks the plane for the principal.
func TestRevocationHoldsWithoutClientID(t *testing.T) {
	s, _ := newStore(t)
	admit(t, s, "sub-alice", "")
	recs, _ := s.List("sub-alice")
	if recs[0].ClientID != "" {
		t.Fatalf("recorded client id = %q, want empty", recs[0].ClientID)
	}
	if ok, _ := s.Revoke(recs[0].ID, "sub-alice"); !ok {
		t.Fatal("Revoke did not take")
	}
	if admit(t, s, "sub-alice", "") {
		t.Error("a client-id-less caller was admitted past a revocation, want it blocked")
	}
	if !admit(t, s, "sub-alice", "claude") {
		t.Error("alice's OAuth client was blocked by the client-less row's revocation, want it scoped to that row")
	}
}

// TestRestore: only the principal who owns a revoked connection can restore
// it; a restore admits the client again (FirstSeen kept), persists, and a miss
// -- unknown id, another principal's, or a live one -- changes nothing.
func TestRestore(t *testing.T) {
	s, setNow := newStore(t)
	base := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	setNow(base)
	admit(t, s, "sub-alice", "claude")
	admit(t, s, "sub-alice", "live")
	recs, _ := s.List("sub-alice")
	ids := map[string]string{}
	for _, r := range recs {
		ids[r.ClientID] = r.ID
	}
	firstSeen := recs[0].FirstSeen
	setNow(base.Add(time.Hour))
	if ok, _ := s.Revoke(ids["claude"], "sub-alice"); !ok {
		t.Fatal("Revoke did not take")
	}

	for _, tc := range []struct{ name, id, subject string }{
		{"another principal's connection", ids["claude"], "sub-bob"},
		{"an unknown id", "nope", "sub-alice"},
		{"a live connection", ids["live"], "sub-alice"},
		{"no subject", ids["claude"], ""},
	} {
		if ok, err := s.Restore(tc.id, tc.subject); ok || err != nil {
			t.Errorf("Restore of %s = (%v, %v), want a miss", tc.name, ok, err)
		}
	}
	if admit(t, s, "sub-alice", "claude") {
		t.Fatal("a missed restore admitted the revoked connection")
	}

	setNow(base.Add(2 * time.Hour))
	if ok, err := s.Restore(ids["claude"], "sub-alice"); !ok || err != nil {
		t.Fatalf("Restore = (%v, %v), want (true, nil)", ok, err)
	}
	if !admit(t, s, "sub-alice", "claude") {
		t.Error("a restored connection was blocked")
	}
	recs, _ = s.List("sub-alice")
	for _, r := range recs {
		if r.ID == ids["claude"] && (r.Revoked() || !r.FirstSeen.Equal(firstSeen)) {
			t.Errorf("restored record = %+v, want live with FirstSeen %v kept", r, firstSeen)
		}
	}
	if ok, _ := New(filepath.Dir(s.path)).Admit("sub-alice", "claude", ""); !ok {
		t.Error("the restore did not survive a reload")
	}
	if ok, _ := s.Restore(ids["claude"], "sub-alice"); ok {
		t.Error("restoring an already-live connection reported a hit, want a miss")
	}
}

// TestRestoreThatCannotBeSavedAdmitsNothing: a restore the caller is told
// failed must not admit the client from memory anyway.
func TestRestoreThatCannotBeSavedAdmitsNothing(t *testing.T) {
	s, _ := newStore(t)
	admit(t, s, "sub-alice", "claude")
	recs, _ := s.List("sub-alice")
	if ok, _ := s.Revoke(recs[0].ID, "sub-alice"); !ok {
		t.Fatal("Revoke did not take")
	}
	dir := filepath.Dir(s.path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if ok, err := s.Restore(recs[0].ID, "sub-alice"); ok || err == nil {
		t.Fatalf("Restore into an unwritable dir = (%v, %v), want an error", ok, err)
	}
	if admit(t, s, "sub-alice", "claude") {
		t.Error("a failed restore admitted the connection")
	}
}

// TestRevokeThatCannotBeSavedCanBeRetried: a revocation the store could not
// save is reported as failed and left undone, so the owner's retry finds the
// connection live and persists it, rather than getting a miss for a block that
// would not survive a restart.
func TestRevokeThatCannotBeSavedCanBeRetried(t *testing.T) {
	s, _ := newStore(t)
	admit(t, s, "sub-alice", "claude")
	recs, _ := s.List("sub-alice")
	dir := filepath.Dir(s.path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if ok, err := s.Revoke(recs[0].ID, "sub-alice"); ok || err == nil {
		t.Fatalf("Revoke into an unwritable dir = (%v, %v), want an error", ok, err)
	}
	if got, _ := s.List("sub-alice"); got[0].Revoked() {
		t.Error("a revocation that was not saved is still in effect in memory")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Revoke(recs[0].ID, "sub-alice"); !ok || err != nil {
		t.Fatalf("retried Revoke = (%v, %v), want (true, nil)", ok, err)
	}
	reloaded := New(dir)
	if ok, err := reloaded.Admit("sub-alice", "claude", "sub-alice@example.com"); ok || err != nil {
		t.Errorf("after a restart the retried revocation admits = (%v, %v), want (false, nil)", ok, err)
	}
}

// TestRevocationIsPerClientID pins the documented boundary of a revocation: it
// blocks one exact client id. The same person under any other client id -- a
// client that re-registered, or another spelling of the id -- is a separate
// connection, admitted and listed, which the owner can revoke in turn. The
// Devices page says so; cutting a person off entirely is the account disable.
func TestRevocationIsPerClientID(t *testing.T) {
	s, _ := newStore(t)
	admit(t, s, "sub-alice", "claude-desktop")
	if ok, err := s.Revoke(RecordID("sub-alice", "claude-desktop"), "sub-alice"); !ok || err != nil {
		t.Fatalf("Revoke = (%v, %v)", ok, err)
	}
	if admit(t, s, "sub-alice", "claude-desktop") {
		t.Fatal("the revoked client id was admitted")
	}
	for _, sibling := range []string{"claude-desktop-2", "Claude-Desktop"} {
		if !admit(t, s, "sub-alice", sibling) {
			t.Errorf("client id %q was refused, want it admitted as its own connection", sibling)
		}
	}
	recs, err := s.List("sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	live := map[string]bool{}
	for _, r := range recs {
		live[r.ClientID] = !r.Revoked()
	}
	want := map[string]bool{"claude-desktop": false, "claude-desktop-2": true, "Claude-Desktop": true}
	for id, l := range want {
		if got, ok := live[id]; !ok || got != l {
			t.Errorf("connection %q listed=%v live=%v, want listed and live=%v", id, ok, got, l)
		}
	}
	// And the new one is revocable on its own.
	if ok, err := s.Revoke(RecordID("sub-alice", "claude-desktop-2"), "sub-alice"); !ok || err != nil {
		t.Fatalf("Revoke of the re-registered client = (%v, %v)", ok, err)
	}
	if admit(t, s, "sub-alice", "claude-desktop-2") {
		t.Error("the re-registered client is still admitted after its own revocation")
	}
}

// TestRevocationFromAnEarlierReleaseStaysRevoked loads a registry written
// before revocations became sticky -- when a token issued after revoked_at
// lifted it -- and checks the record is refused and stays revoked across the
// next write.
func TestRevocationFromAnEarlierReleaseStaysRevoked(t *testing.T) {
	dir := t.TempDir()
	id := RecordID("sub-alice", "claude-desktop")
	old := `[{"id":"` + id + `","sub":"sub-alice","client_id":"claude-desktop","email":"alice@example.com",` +
		`"first_seen":"2026-08-01T10:00:00Z","last_seen":"2026-08-01T10:00:00Z","revoked_at":"2026-08-02T10:00:00Z"}]`
	if err := os.WriteFile(filepath.Join(dir, fileName), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(dir)
	s.now = func() time.Time { return time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC) }
	if admit(t, s, "sub-alice", "claude-desktop") {
		t.Fatal("a connection revoked by an earlier release was admitted")
	}
	// Force a write (a new connection), then read the file back fresh.
	admit(t, s, "sub-alice", "other-client")
	reloaded := New(dir)
	recs, err := reloaded.List("sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range recs {
		if r.ID == id {
			found = true
			if !r.Revoked() {
				t.Error("the earlier release's revocation was lost on rewrite")
			}
		}
	}
	if !found {
		t.Error("the earlier release's revoked record was dropped")
	}
	if ok, err := reloaded.Admit("sub-alice", "claude-desktop", "alice@example.com"); ok || err != nil {
		t.Errorf("after a reload the revoked connection admits = (%v, %v), want (false, nil)", ok, err)
	}
}

// TestConcurrentAdmitRevokeRestore runs the three mutating calls and List on
// one store from many goroutines. Under -race it proves the store's locking;
// every call must succeed, and the store must end in a consistent state.
func TestConcurrentAdmitRevokeRestore(t *testing.T) {
	s, _ := newStore(t)
	clients := []string{"a", "b", "c", "d"}
	for _, c := range clients {
		admit(t, s, "sub-alice", c)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 1024)
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 25 {
				c := clients[(g+i)%len(clients)]
				id := RecordID("sub-alice", c)
				var err error
				switch i % 4 {
				case 0:
					_, err = s.Admit("sub-alice", c, "alice@example.com")
				case 1:
					_, err = s.Revoke(id, "sub-alice")
				case 2:
					_, err = s.Restore(id, "sub-alice")
				default:
					_, err = s.List("sub-alice")
				}
				if err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent call: %v", err)
	}
	for _, c := range clients {
		id := RecordID("sub-alice", c)
		_, _ = s.Restore(id, "sub-alice")
		if !admit(t, s, "sub-alice", c) {
			t.Errorf("client %q refused after Restore", c)
		}
		if ok, err := s.Revoke(id, "sub-alice"); !ok || err != nil {
			t.Errorf("Revoke(%q) = (%v, %v)", c, ok, err)
		}
		if admit(t, s, "sub-alice", c) {
			t.Errorf("client %q admitted after Revoke", c)
		}
	}
}

// TestAdmitWithoutSubjectRecordsNothing: with no principal there is no row to
// key, so the call is admitted and nothing is stored. (The hub only reaches
// Admit for an authenticated actor, so this is the degenerate case where the
// forwarding plane supplied no id.)
func TestAdmitWithoutSubjectRecordsNothing(t *testing.T) {
	s, _ := newStore(t)
	ok, err := s.Admit("", "claude", "")
	if err != nil || !ok {
		t.Fatalf("Admit with no subject = (%v, %v), want (true, nil)", ok, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(s.path), fileName)); !os.IsNotExist(err) {
		t.Errorf("a subject-less Admit wrote the registry (stat err = %v), want nothing recorded", err)
	}
}

// TestRevokeOnlyOwnConnections mirrors the session/token stores: another
// principal's id is a miss (the handler turns that into a 404, never a 403),
// and so is an unknown id or one already revoked.
func TestRevokeOnlyOwnConnections(t *testing.T) {
	s, _ := newStore(t)
	admit(t, s, "sub-alice", "claude")
	admit(t, s, "sub-bob", "claude")

	bobs, _ := s.List("sub-bob")
	if len(bobs) != 1 {
		t.Fatalf("bob has %d connections, want 1", len(bobs))
	}

	if ok, err := s.Revoke(bobs[0].ID, "sub-alice"); ok || err != nil {
		t.Errorf("alice revoking bob's connection = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, _ := s.Revoke("no-such-id", "sub-alice"); ok {
		t.Error("revoking an unknown id reported success")
	}
	if ok, _ := s.Revoke("", "sub-alice"); ok {
		t.Error("revoking an empty id reported success")
	}
	// Bob's connection is untouched.
	if !admit(t, s, "sub-bob", "claude") {
		t.Error("bob's connection was blocked by alice's revoke attempt")
	}

	// Revoking twice: the second is a miss, so the API answers 404 rather than
	// pretending it just did something.
	alices, _ := s.List("sub-alice")
	if ok, _ := s.Revoke(alices[0].ID, "sub-alice"); !ok {
		t.Fatal("first revoke failed")
	}
	if ok, _ := s.Revoke(alices[0].ID, "sub-alice"); ok {
		t.Error("revoking an already-revoked connection reported success, want a miss")
	}
}

// TestMissingFileIsEmptyStore is one half of the load contract: a hub that has
// never seen an agent must work normally, not lock every agent out.
func TestMissingFileIsEmptyStore(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	if err := s.Err(); err != nil {
		t.Fatalf("Err() on a missing registry = %v, want nil (missing means empty)", err)
	}
	got, err := s.List("sub-alice")
	if err != nil || len(got) != 0 {
		t.Errorf("List on a missing registry = (%v, %v), want (empty, nil)", got, err)
	}
	if ok, err := s.Admit("sub-alice", "claude", ""); !ok || err != nil {
		t.Errorf("Admit against a missing registry = (%v, %v), want (true, nil)", ok, err)
	}
}

// TestCorruptFileFailsClosed is the other half: a registry that EXISTS and
// cannot be parsed must refuse everything rather than silently forget which
// agents were revoked.
func TestCorruptFileFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "not json", data: []byte("{ this is not the registry")},
		{name: "wrong shape", data: []byte(`{"records":[]}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, fileName), tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			s := New(dir)
			if s.Err() == nil {
				t.Fatal("Err() on a corrupt registry = nil, want the fail-closed error")
			}
			if ok, err := s.Admit("sub-alice", "claude", ""); ok || err == nil {
				t.Errorf("Admit against a corrupt registry = (%v, %v), want (false, error)", ok, err)
			}
			if _, err := s.List("sub-alice"); err == nil {
				t.Error("List against a corrupt registry returned no error, want it to fail closed")
			}
			if _, err := s.Revoke("some-id", "sub-alice"); err == nil {
				t.Error("Revoke against a corrupt registry returned no error, want it to fail closed")
			}
		})
	}
}

// TestUnreadableFileFailsClosed: a registry present but unreadable (bad
// permissions) is a failure, not an empty store.
func TestUnreadableFileFailsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: permission bits do not deny reads")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, fileName), []byte("[]"), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := New(dir).Err(); err == nil {
		t.Error("Err() on an unreadable registry = nil, want the fail-closed error")
	}
}

// TestLastSeenWriteIsThrottled pins the hot-path property: a repeat call inside
// TouchInterval neither bumps LastSeen nor rewrites the file; one after it does.
func TestLastSeenWriteIsThrottled(t *testing.T) {
	s, setNow := newStore(t)
	base := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	admit(t, s, "sub-alice", "claude")

	modTime := func() time.Time {
		t.Helper()
		fi, err := os.Stat(s.path)
		if err != nil {
			t.Fatal(err)
		}
		return fi.ModTime()
	}
	before := modTime()

	setNow(base.Add(TouchInterval - time.Second))
	admit(t, s, "sub-alice", "claude")
	recs, _ := s.List("sub-alice")
	if !recs[0].LastSeen.Equal(base) {
		t.Errorf("LastSeen = %v after a call inside TouchInterval, want it unchanged (%v)", recs[0].LastSeen, base)
	}
	if got := modTime(); !got.Equal(before) {
		t.Error("the registry was rewritten inside TouchInterval, want the hot path write-free")
	}

	setNow(base.Add(TouchInterval))
	admit(t, s, "sub-alice", "claude")
	recs, _ = s.List("sub-alice")
	if !recs[0].LastSeen.Equal(base.Add(TouchInterval)) {
		t.Errorf("LastSeen = %v after TouchInterval elapsed, want it bumped", recs[0].LastSeen)
	}
}

// TestPruneKeepsRevocations: a stale LIVE connection is pruned on load, a
// stale REVOKED one is not -- dropping it would un-revoke the client.
func TestPruneKeepsRevocations(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * Retention)
	recs := []Record{
		{ID: RecordID("sub-alice", "stale"), Subject: "sub-alice", ClientID: "stale", FirstSeen: old, LastSeen: old},
		{ID: RecordID("sub-alice", "cut"), Subject: "sub-alice", ClientID: "cut", FirstSeen: old, LastSeen: old, RevokedAt: old},
	}
	data, err := json.Marshal(recs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, fileName), data, 0o600); err != nil {
		t.Fatal(err)
	}

	s := New(dir)
	got, err := s.List("sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ClientID != "cut" {
		t.Fatalf("after prune, connections = %+v, want only the revoked one kept", got)
	}
	// And it still blocks.
	if ok, _ := s.Admit("sub-alice", "cut", ""); ok {
		t.Error("a surviving revocation admitted an old token, want it still enforced")
	}
}

// TestRecordIDIsDeterministicAndDoesNotLeakTheSubject: the same pair always
// hashes to the same id (the hot path derives the key rather than searching),
// different pairs don't collide, and the id in a URL doesn't spell out who it
// belongs to.
func TestRecordIDIsDeterministicAndDoesNotLeakTheSubject(t *testing.T) {
	a := RecordID("sub-alice", "claude")
	if a != RecordID("sub-alice", "claude") {
		t.Error("RecordID is not deterministic")
	}
	for _, other := range []string{
		RecordID("sub-alice", "other"),
		RecordID("sub-bob", "claude"),
		RecordID("sub-alice", ""),
	} {
		if a == other {
			t.Errorf("RecordID collision between distinct pairs (%q)", other)
		}
	}
	// Domain separation: the two fields are not simply concatenated, so
	// ("sub-al", "iceclaude") is a different connection than ("sub-alice", "claude").
	if RecordID("sub-al", "iceclaude") == a {
		t.Error("RecordID does not separate its two fields")
	}
	if len(a) != 32 {
		t.Errorf("RecordID length = %d, want 32 hex chars", len(a))
	}
}
