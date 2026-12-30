package device

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Raw tokens for the devices in testdata/usertoken-v0.json. That fixture was
// written by the internal/usertoken store this package replaces (its last
// version, with owner_subject, auto_share and allowed_grant_targets), so these
// are exactly what a client deployed before the upgrade holds.
const (
	legacyDesktopRaw = "6U3RqTc3mJBvpQr5exYuLD-gyiDMmF_xCmpvP1u-RUc" // omp-desktop-1, owner_subject set
	legacyPaseoRaw   = "fxupW1N2teDGwUUyhtFLIIm6gH6fgrhXbALjk4I232I" // omp-paseo-daemon, admin-minted
	legacyRevokedRaw = "fhXCp8XeykU0lfg4HgIsa117hSbOWBUX_cX-Not3s9w" // old-laptop, revoked
)

// fakeClock is a settable clock for the store's now.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// newTestStore builds a store over dir on a fake clock, with the hub's
// default lifetimes.
func newTestStore(t *testing.T, dir string, clock *fakeClock) *Store {
	t.Helper()
	s := New(dir, DefaultIdleTTL, DefaultMaxLifetime)
	s.now = clock.now
	return s
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // test-owned temp path
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestMissingFileIsEmptyStore(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)}
	s := newTestStore(t, dir, clock)
	if err := s.Err(); err != nil {
		t.Fatalf("Err on a missing file = %v, want nil (first boot)", err)
	}
	if list, err := s.ListFunc(ownedBy("alice@example.com")); err != nil || len(list) != 0 {
		t.Fatalf("List = %v, %v; want empty, nil", list, err)
	}

	raw, d, err := s.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if !strings.HasPrefix(raw, TokenPrefix) {
		t.Errorf("raw token %q lacks the %q prefix secret scanners match", raw, TokenPrefix)
	}
	if d.Hash == "" || strings.Contains(string(readFile(t, filepath.Join(dir, FileName))), raw) {
		t.Error("the raw token must never be stored, only its hash")
	}
	info, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("file mode = %o, want 600", perm)
	}

	got, ok, err := s.Authenticate(raw)
	if err != nil || !ok || got.ID != d.ID || got.OwnerSubject != "sub-alice" {
		t.Fatalf("Authenticate = %+v, %v, %v; want the minted device", got, ok, err)
	}
}

// TestFailsClosed proves an unreadable or corrupt file errors every operation
// and that no Mint can overwrite -- and so wipe -- the devices it could not
// read. The old usertoken store read a corrupt file as empty, so its next mint
// replaced the file with that one new token.
func TestFailsClosed(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, path string)
	}{
		{
			name: "corrupt JSON",
			setup: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte(`[{"id":"a","hash":"`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "wrong JSON shape",
			setup: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte(`{"devices":"nope"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			// A repeated id would leave the first record's hash pointing at
			// the second record, so its token would act as another owner.
			name: "duplicate id",
			setup: func(t *testing.T, path string) {
				recs := `[{"id":"a","name":"x","owner_email":"alice@example.com","hash":"h1","created_at":"2026-12-01T00:00:00Z"},` +
					`{"id":"a","name":"y","owner_email":"bob@example.com","hash":"h2","created_at":"2026-12-01T00:00:00Z"}]`
				if err := os.WriteFile(path, []byte(recs), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "duplicate hash",
			setup: func(t *testing.T, path string) {
				recs := `[{"id":"a","name":"x","owner_email":"alice@example.com","hash":"h1","created_at":"2026-12-01T00:00:00Z"},` +
					`{"id":"b","name":"y","owner_email":"bob@example.com","hash":"H1","created_at":"2026-12-01T00:00:00Z"}]`
				if err := os.WriteFile(path, []byte(recs), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unreadable (a directory in the file's place)",
			setup: func(t *testing.T, path string) {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, FileName)
			tt.setup(t, path)
			var before []byte
			if info, err := os.Stat(path); err == nil && !info.IsDir() {
				before = readFile(t, path)
			}

			s := newTestStore(t, dir, &fakeClock{t: time.Now()})
			if s.Err() == nil {
				t.Fatal("Err = nil, want the fail-closed state")
			}
			if _, _, err := s.Mint("x", "alice@example.com", ""); err == nil {
				t.Error("Mint succeeded on a store that could not read its file")
			}
			if _, _, err := s.Authenticate(legacyDesktopRaw); err == nil {
				t.Error("Authenticate returned no error in the fail-closed state")
			}
			if _, _, err := s.Active("a"); err == nil {
				t.Error("Active returned no error in the fail-closed state")
			}
			if _, _, err := s.Get("a"); err == nil {
				t.Error("Get returned no error in the fail-closed state")
			}
			if _, err := s.ListFunc(ownedBy("alice@example.com")); err == nil {
				t.Error("List returned no error in the fail-closed state")
			}
			if _, err := s.Revoke("a", "alice@example.com"); err == nil {
				t.Error("Revoke returned no error in the fail-closed state")
			}
			if before != nil && !bytes.Equal(readFile(t, path), before) {
				t.Error("the unreadable file was overwritten")
			}
			if strings.Contains(s.Err().Error(), dir) {
				t.Errorf("error %q leaks the file path", s.Err())
			}
		})
	}
}

// TestFailClosedRecoversWhenRepaired proves the fail-closed state is not
// sticky: once an operator restores a good file, the next operation loads it,
// with no restart.
func TestFailClosedRecoversWhenRepaired(t *testing.T) {
	tests := []struct {
		name    string
		breakIt func(t *testing.T, path string)
		repair  func(t *testing.T, path string)
	}{
		{
			name: "corrupt file replaced from backup",
			breakIt: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte(`{`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			repair: func(t *testing.T, path string) {},
		},
		{
			name: "directory in the file's place removed",
			breakIt: func(t *testing.T, path string) {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			},
			repair: func(t *testing.T, path string) {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, FileName)
			tt.breakIt(t, path)
			clock := &fakeClock{t: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)}
			s := newTestStore(t, dir, clock)
			if s.Err() == nil {
				t.Fatal("Err = nil, want the fail-closed state")
			}
			if _, _, err := s.Authenticate(legacyDesktopRaw); err == nil {
				t.Fatal("Authenticate succeeded while the file is broken")
			}

			tt.repair(t, path)
			if err := os.WriteFile(path, readFile(t, filepath.Join("testdata", "usertoken-v0.json")), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := s.Err(); err != nil {
				t.Fatalf("Err after repair = %v, want nil", err)
			}
			if d, ok, err := s.Authenticate(legacyDesktopRaw); err != nil || !ok || d.Name != "omp-desktop-1" {
				t.Fatalf("Authenticate after repair = %+v, %v, %v; want omp-desktop-1", d, ok, err)
			}
		})
	}
}

// TestLegacyUserTokensBecomeDevices loads a file written by the old usertoken
// store and proves its tokens authenticate unchanged, as their owners, and
// that the dropped auto_share / allowed_grant_targets fields are ignored on
// load and gone after the next write.
func TestLegacyUserTokensBecomeDevices(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	if err := os.WriteFile(path, readFile(t, filepath.Join("testdata", "usertoken-v0.json")), 0o600); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{t: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	s := newTestStore(t, dir, clock)
	if err := s.Err(); err != nil {
		t.Fatalf("loading the pre-upgrade file: %v", err)
	}

	tests := []struct {
		name        string
		raw         string
		wantOK      bool
		wantName    string
		wantSubject string
	}{
		{"session-minted token", legacyDesktopRaw, true, "omp-desktop-1", "sub-justin"},
		{"admin-minted token", legacyPaseoRaw, true, "omp-paseo-daemon", ""},
		{"revoked token stays revoked", legacyRevokedRaw, false, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, ok, err := s.Authenticate(tt.raw)
			if err != nil {
				t.Fatal(err)
			}
			if ok != tt.wantOK {
				t.Fatalf("Authenticate ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if d.Name != tt.wantName || d.OwnerEmail != "justin@example.com" || d.OwnerSubject != tt.wantSubject {
				t.Errorf("device = %+v, want %s owned by justin@example.com (sub %q)", d, tt.wantName, tt.wantSubject)
			}
		})
	}

	// The next write-through drops the removed fields; a reload still
	// authenticates the same tokens.
	if _, _, err := s.Mint("new", "justin@example.com", "sub-justin"); err != nil {
		t.Fatal(err)
	}
	after := string(readFile(t, path))
	for _, gone := range []string{"auto_share", "allowed_grant_targets"} {
		if strings.Contains(after, gone) {
			t.Errorf("rewritten file still carries %q", gone)
		}
	}
	reloaded := newTestStore(t, dir, clock)
	for _, raw := range []string{legacyDesktopRaw, legacyPaseoRaw} {
		if _, ok, err := reloaded.Authenticate(raw); err != nil || !ok {
			t.Errorf("legacy token after rewrite+reload: ok=%v err=%v, want authenticated", ok, err)
		}
	}
	if list, _ := reloaded.ListFunc(ownedBy("justin@example.com")); len(list) != 4 {
		t.Errorf("reloaded store lists %d devices, want 4 (3 legacy + 1 new)", len(list))
	}
}

// TestLegacyIdleTokensExpireOnUpgrade pins that upgraded records are not
// grandfathered: the idle window runs from the last use the old store
// recorded, so a legacy token idle for more than 90 days stops working when
// the device store loads it, and one used inside the window keeps working.
func TestLegacyIdleTokensExpireOnUpgrade(t *testing.T) {
	// Both legacy tokens were last used 2026-12-19T12:00Z.
	lastUsed := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		now    time.Time
		wantOK bool
	}{
		{"used within the idle window", lastUsed.Add(DefaultIdleTTL - time.Minute), true},
		{"idle for the whole window", lastUsed.Add(DefaultIdleTTL), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, FileName), readFile(t, filepath.Join("testdata", "usertoken-v0.json")), 0o600); err != nil {
				t.Fatal(err)
			}
			s := newTestStore(t, dir, &fakeClock{t: tt.now})
			for _, raw := range []string{legacyDesktopRaw, legacyPaseoRaw} {
				if _, ok, err := s.Authenticate(raw); err != nil || ok != tt.wantOK {
					t.Errorf("Authenticate = %v, %v; want %v", ok, err, tt.wantOK)
				}
			}
		})
	}
}

// TestExpiry pins the two expiries on a fake clock: 90 days idle, sliding with
// use, and the absolute cap from creation that use cannot extend.
func TestExpiry(t *testing.T) {
	const day = 24 * time.Hour
	tests := []struct {
		name string
		// steps: advance the clock by each, authenticating after every one;
		// want is the result of each authentication.
		steps []time.Duration
		want  []bool
	}{
		{"unused just inside the idle window", []time.Duration{90*day - time.Second}, []bool{true}},
		{"unused for exactly the idle window", []time.Duration{90 * day}, []bool{false}},
		{"use slides the idle window", []time.Duration{80 * day, 80 * day, 80 * day}, []bool{true, true, true}},
		{"idle after use", []time.Duration{80 * day, 90 * day}, []bool{true, false}},
		{
			"the absolute cap binds however busy the device is",
			[]time.Duration{80 * day, 80 * day, 80 * day, 80 * day, 44*day + 23*time.Hour, time.Hour},
			[]bool{true, true, true, true, true, false},
		},
		{"an expired device does not come back", []time.Duration{90 * day, time.Second}, []bool{false, false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := &fakeClock{t: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
			s := newTestStore(t, t.TempDir(), clock)
			raw, d, err := s.Mint("laptop", "alice@example.com", "")
			if err != nil {
				t.Fatal(err)
			}
			for i, step := range tt.steps {
				clock.advance(step)
				_, ok, err := s.Authenticate(raw)
				if err != nil {
					t.Fatal(err)
				}
				if ok != tt.want[i] {
					t.Fatalf("step %d (+%v): Authenticate ok = %v, want %v", i, step, ok, tt.want[i])
				}
				if _, active, _ := s.Active(d.ID); active != tt.want[i] {
					t.Fatalf("step %d: Active = %v, want %v", i, active, tt.want[i])
				}
			}
		})
	}
}

func TestExpiresAt(t *testing.T) {
	created := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	used := created.Add(300 * 24 * time.Hour)
	tests := []struct {
		name      string
		idle, max time.Duration
		lastUsed  *time.Time
		want      time.Time
	}{
		{"never used: idle from creation", DefaultIdleTTL, DefaultMaxLifetime, nil, created.Add(DefaultIdleTTL)},
		{"used: idle from last use, capped", DefaultIdleTTL, DefaultMaxLifetime, &used, created.Add(DefaultMaxLifetime)},
		{"no cap", DefaultIdleTTL, 0, &used, used.Add(DefaultIdleTTL)},
		{"no expiry at all", 0, 0, &used, time.Time{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := New(t.TempDir(), tt.idle, tt.max)
			got := s.ExpiresAt(Device{CreatedAt: created, LastUsed: tt.lastUsed})
			if !got.Equal(tt.want) {
				t.Errorf("ExpiresAt = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestAuthenticateDoesNotTouchDisk proves authentication is served from
// memory -- it works with the file gone -- and that the last-used bump is
// written at most once per TouchInterval.
func TestAuthenticateDoesNotTouchDisk(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	clock := &fakeClock{t: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
	s := newTestStore(t, dir, clock)
	raw, _, err := s.Mint("laptop", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}

	// The first use records last-used.
	clock.advance(time.Minute)
	if _, ok, _ := s.Authenticate(raw); !ok {
		t.Fatal("first Authenticate failed")
	}
	first := readFile(t, path)

	// Inside the throttle window nothing is written.
	for i := 0; i < 10; i++ {
		clock.advance(TouchInterval / 20)
		if _, ok, _ := s.Authenticate(raw); !ok {
			t.Fatal("Authenticate failed inside the window")
		}
	}
	if !bytes.Equal(readFile(t, path), first) {
		t.Error("the file was rewritten inside the TouchInterval throttle")
	}

	// Past the window the bump is persisted.
	clock.advance(TouchInterval)
	if _, ok, _ := s.Authenticate(raw); !ok {
		t.Fatal("Authenticate failed past the window")
	}
	if bytes.Equal(readFile(t, path), first) {
		t.Error("last-used was not persisted once the throttle window passed")
	}

	// With the file removed, authentication still works: it never reads disk.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, ok, err := s.Authenticate(raw); err != nil || !ok {
			t.Fatalf("Authenticate with the file gone: ok=%v err=%v, want served from memory", ok, err)
		}
	}
}

func TestRevoke(t *testing.T) {
	clock := &fakeClock{t: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
	dir := t.TempDir()
	s := newTestStore(t, dir, clock)
	raw, d, err := s.Mint("laptop", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name, id, owner string
		want            bool
	}{
		{"another owner cannot revoke it", d.ID, "bob@example.com", false},
		{"an unknown id is a miss", "nope", "alice@example.com", false},
		{"its owner revokes it", d.ID, "alice@example.com", true},
		{"a second revoke is idempotent", d.ID, "alice@example.com", true},
		{"another owner still cannot see it once revoked", d.ID, "bob@example.com", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := s.Revoke(tt.id, tt.owner)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("Revoke = %v, want %v", got, tt.want)
			}
		})
	}

	// Immediate: the very next authentication fails, here and after reload.
	if _, ok, _ := s.Authenticate(raw); ok {
		t.Error("a revoked device still authenticates")
	}
	if _, ok, _ := newTestStore(t, dir, clock).Authenticate(raw); ok {
		t.Error("a revoked device authenticates after reload")
	}
	if got, ok, _ := s.Get(d.ID); !ok || !got.Revoked {
		t.Errorf("Get = %+v, %v; want the revoked record kept for the audit view", got, ok)
	}
}

func TestListScopesToOwner(t *testing.T) {
	clock := &fakeClock{t: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
	s := newTestStore(t, t.TempDir(), clock)
	for _, owner := range []string{"alice@example.com", "bob@example.com", "alice@example.com"} {
		clock.advance(time.Minute)
		if _, _, err := s.Mint("d", owner, ""); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		owner string
		want  int
	}{
		{"alice@example.com", 2},
		{"bob@example.com", 1},
		{"", 0},
	}
	for _, tt := range tests {
		t.Run(tt.owner, func(t *testing.T) {
			list, err := s.ListFunc(ownedBy(tt.owner))
			if err != nil {
				t.Fatal(err)
			}
			if len(list) != tt.want {
				t.Fatalf("List(%q) = %d devices, want %d", tt.owner, len(list), tt.want)
			}
			for i := 1; i < len(list); i++ {
				if list[i].CreatedAt.After(list[i-1].CreatedAt) {
					t.Error("List is not newest-first")
				}
			}
		})
	}
}

func TestMintRequiresOwner(t *testing.T) {
	s := New(t.TempDir(), DefaultIdleTTL, DefaultMaxLifetime)
	if _, _, err := s.Mint("x", "", ""); err == nil {
		t.Error("Mint with no owner email succeeded")
	}
}

func TestPin(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)}
	s := newTestStore(t, dir, clock)
	raw, unpinned, err := s.Mint("ci", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	_, minted, err := s.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, FileName)
	before := readFile(t, path)

	if _, err := s.Pin(unpinned.ID, ""); err == nil {
		t.Fatal("Pin with an empty subject succeeded, want an error")
	}
	if _, err := s.Pin("no-such-id", "sub-alice"); err == nil {
		t.Fatal("Pin of an unknown id succeeded, want an error")
	}
	if !bytes.Equal(before, readFile(t, path)) {
		t.Fatal("a refused Pin wrote the file")
	}

	changed, err := s.Pin(unpinned.ID, "sub-alice")
	if err != nil || !changed {
		t.Fatalf("Pin = %v, %v; want true, nil", changed, err)
	}
	d, ok, err := s.Authenticate(raw)
	if err != nil || !ok || d.PinnedSubject != "sub-alice" || d.OwnerSubject != "" || d.PinnedAt == nil || !d.PinnedAt.Equal(clock.t) {
		t.Fatalf("pinned device = %+v (%v, %v), want pinned subject sub-alice, pinned now, owner subject untouched", d, ok, err)
	}
	if got := d.AccountSubject(); got != "sub-alice" {
		t.Fatalf("AccountSubject of a pinned device = %q, want sub-alice", got)
	}
	// The pin is on disk: a fresh store reads it.
	if d, _, _ := newTestStore(t, dir, clock).Get(unpinned.ID); d.PinnedSubject != "sub-alice" || d.PinnedAt == nil {
		t.Fatalf("reloaded device = %+v, want the pin persisted", d)
	}

	// Idempotent: the same subject again writes nothing.
	after := readFile(t, path)
	clock.advance(time.Hour)
	if changed, err := s.Pin(unpinned.ID, "sub-alice"); err != nil || changed {
		t.Fatalf("re-Pin = %v, %v; want false, nil", changed, err)
	}
	if !bytes.Equal(after, readFile(t, path)) {
		t.Fatal("an idempotent Pin rewrote the file")
	}

	// Never re-pinned to someone else, and a device minted with an account
	// is never pinned at all, even to that account.
	for _, c := range []struct{ id, sub string }{{unpinned.ID, "sub-mallory"}, {minted.ID, "sub-mallory"}, {minted.ID, "sub-alice"}} {
		if _, err := s.Pin(c.id, c.sub); !errors.Is(err, ErrPinConflict) {
			t.Fatalf("Pin(%s, %s) = %v, want ErrPinConflict", c.id, c.sub, err)
		}
	}
	if d, _, _ := s.Get(minted.ID); d.OwnerSubject != "sub-alice" || d.PinnedSubject != "" || d.PinnedAt != nil {
		t.Fatalf("device minted pinned = %+v, want untouched", d)
	}
}

func TestPinFailsClosed(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)}
	s := newTestStore(t, dir, clock)
	_, d, err := s.Mint("ci", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, FileName)
	if err := os.WriteFile(path, []byte(`[{`), 0o600); err != nil {
		t.Fatal(err)
	}
	s = newTestStore(t, dir, clock)
	if _, err := s.Pin(d.ID, "sub-alice"); err == nil {
		t.Fatal("Pin on a corrupt store succeeded, want its load error")
	}
	if got := readFile(t, path); string(got) != `[{` {
		t.Fatalf("Pin wrote over a corrupt store: %q", got)
	}
}

func TestUnpin(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)}
	s := newTestStore(t, dir, clock)
	_, pinLater, err := s.Mint("ci", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	_, minted, err := s.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, FileName)
	before := readFile(t, path)
	if _, err := s.Pin(pinLater.ID, "sub-alice"); err != nil {
		t.Fatal(err)
	}

	// A device minted pinned is never unpinned, nor one under another subject.
	if changed, err := s.Unpin(minted.ID, "sub-alice"); err != nil || changed {
		t.Fatalf("Unpin(minted pinned) = %v, %v; want false, nil", changed, err)
	}
	if changed, err := s.Unpin(pinLater.ID, "sub-other"); err != nil || changed {
		t.Fatalf("Unpin(other subject) = %v, %v; want false, nil", changed, err)
	}
	if changed, err := s.Unpin(pinLater.ID, "sub-alice"); err != nil || !changed {
		t.Fatalf("Unpin = %v, %v; want true, nil", changed, err)
	}
	// Pin then Unpin restores the file byte for byte.
	if got := readFile(t, path); !bytes.Equal(got, before) {
		t.Fatalf("file after Pin+Unpin:\n%s\nwant:\n%s", got, before)
	}
	if _, err := s.Unpin("no-such-id", "sub-alice"); err == nil {
		t.Fatal("Unpin of an unknown id succeeded, want an error")
	}
}

// preMigrationDevice is Device as a binary from before the identity migration
// (#208) knows it: no pinned_subject, no pinned_at.
type preMigrationDevice struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	OwnerEmail   string     `json:"owner_email"`
	OwnerSubject string     `json:"owner_subject,omitempty"`
	Hash         string     `json:"hash"`
	CreatedAt    time.Time  `json:"created_at"`
	LastUsed     *time.Time `json:"last_used,omitempty"`
	Revoked      bool       `json:"revoked,omitempty"`
}

// TestPinDoesNotSurviveARollback: an older binary that loads and rewrites the
// store drops the whole pin, so the device is exactly what it was before the
// migration -- no subject left that would read as one it was minted with.
func TestPinDoesNotSurviveARollback(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)}
	s := newTestStore(t, dir, clock)
	_, before, err := s.Mint("ci", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pin(before.ID, "sub-alice"); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, FileName)
	var old []preMigrationDevice
	if err := json.Unmarshal(readFile(t, path), &old); err != nil {
		t.Fatal(err)
	}
	rewritten, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, rewritten, 0o600); err != nil {
		t.Fatal(err)
	}

	after, ok, err := newTestStore(t, dir, clock).Get(before.ID)
	if err != nil || !ok {
		t.Fatalf("Get after the rollback = %v, %v", ok, err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("device after the rollback = %+v, want the pre-migration %+v", after, before)
	}
}

func ownedBy(email string) func(Device) bool {
	return func(d Device) bool { return d.OwnerEmail == email }
}
