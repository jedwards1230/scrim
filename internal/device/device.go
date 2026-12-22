// Package device is the hub's device store: the credentials a person hands to
// a CLI, an agent, or an MCP client so it can act AS that person on the
// machine plane. A device is a device OF A PERSON -- a canvas it creates is
// its owner's canvas, and it may do anything its owner may do. There is no
// per-device allowance: the control is revocation, from the Devices page.
//
// A device credential is ONE opaque token, stored only as its SHA-256 hash.
// New tokens carry TokenPrefix so secret scanners can recognise a leaked one.
// The raw value is returned once, at mint, and never again. A device records
// its owner (email, plus the account `sub` when the mint knew it), its name,
// when it was created and last used, and whether it was revoked. It expires
// after IdleTTL without use, and in any case MaxLifetime after it was
// created; neither expiry is stored, both are derived from the timestamps
// (see Store.ExpiresAt).
//
// # Storage and upgrade
//
// The store is the file the old user-token store (internal/usertoken) wrote,
// <metaDir>/tokens.json, in the same shape: a JSON array of records with the
// same field names. That is how existing user tokens become devices unchanged
// -- their id, name, owner, hash and timestamps are read as they are, so a
// token already deployed keeps authenticating with no re-mint. The two fields
// the device model dropped, `auto_share` and `allowed_grant_targets`, are not
// part of Device: the JSON decoder ignores them on load, nothing reads them,
// and the next write-through rewrites the file without them.
//
// The expiries apply to those upgraded records too, from their recorded
// timestamps: nothing is grandfathered. A token in use keeps working, but one
// whose last use (or, if never used, creation) is more than IdleTTL old stops
// authenticating the moment the new store loads it -- that is the idle expiry
// doing its job on a credential nobody has used in three months.
//
// The store follows internal/session and internal/agentconn: records are held
// IN MEMORY and written through on mutation, atomically (temp file + rename)
// under a mutex, so authenticating a device never reads the disk. A last-used
// bump is persisted only when the recorded value is more than TouchInterval
// stale, so a busy device does not write the file per request.
//
// It FAILS CLOSED. A file that exists but cannot be read or parsed leaves the
// store in an error state and every operation -- including Mint -- returns
// that error, so the gate refuses device-authenticated requests and nothing
// can overwrite (and so wipe) the devices it could not read. A MISSING file is
// an empty store: a hub's first boot. The admin push token never consults this
// store and stays the recovery path.
//
// Errors are deliberately path-free, like internal/session's.
package device

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// fileName is the device document under the meta directory. It keeps the old
// user-token store's name on purpose: that file IS the device store's first
// version (see the package doc).
const fileName = "tokens.json"

// TokenPrefix starts every device token minted by this package, so a leaked
// one is recognisable to a secret scanner (and to a person reading a config
// file). Tokens minted before the prefix existed have none and still
// authenticate: the stored hash covers whatever the raw value was.
const TokenPrefix = "scrim_dev_" //nolint:gosec // G101: a public prefix, not a credential

// Default lifetimes. IdleTTL is the decided 90 days without use; MaxLifetime
// is the absolute cap from creation, after which the device must be
// re-minted however busy it is.
const (
	DefaultIdleTTL     = 90 * 24 * time.Hour
	DefaultMaxLifetime = 365 * 24 * time.Hour
)

// TouchInterval is how stale a device's LastUsed must be before
// Authenticate persists a fresh one. Every authenticated machine request
// marks its device used; a five-minute floor keeps "last used" honest for the
// Devices page without a disk write per request, and moves a 90-day idle
// expiry by at most five minutes.
const TouchInterval = 5 * time.Minute

// rawTokenBytes / idBytes size the crypto/rand values: a 32-byte secret is
// 256 bits of entropy, a 16-byte id is a stable public handle.
const (
	rawTokenBytes = 32
	idBytes       = 16
)

// errUnreadable / errCorrupt are the two fail-closed states. They carry no
// path and no file content.
var (
	errUnreadable = errors.New("device store: file exists but cannot be read")
	errCorrupt    = errors.New("device store: file is not valid JSON")
)

// Device is one device credential. Hash is the SHA-256 hex of the raw token;
// the raw value is never stored.
type Device struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	OwnerEmail string `json:"owner_email"`
	// OwnerSubject is the IdP `sub` of the account that minted the device from
	// a browser session, pinning it to that account (internal/account) whatever
	// its email later does: the hub's disable switch keys on it. Empty for a
	// device the admin push token minted for a named owner, and for every one
	// minted before the field existed; those match OwnerEmail.
	OwnerSubject string `json:"owner_subject,omitempty"`
	// PinnedSubject is the account the identity migration resolved OwnerEmail
	// to (Pin, #208), for a device with no OwnerSubject. It is kept apart from
	// OwnerSubject on purpose: no access decision reads it yet, and a binary
	// that predates it drops it (with PinnedAt) on its next write, returning
	// the device to exactly its pre-migration state rather than leaving a pin
	// that looks minted.
	PinnedSubject string `json:"pinned_subject,omitempty"`
	// PinnedAt is when Pin recorded PinnedSubject; nil when it is empty.
	PinnedAt  *time.Time `json:"pinned_at,omitempty"`
	Hash      string     `json:"hash"`
	CreatedAt time.Time  `json:"created_at"`
	LastUsed  *time.Time `json:"last_used,omitempty"`
	Revoked   bool       `json:"revoked,omitempty"`
}

// Store is the hub's device store, backed by <metaDir>/tokens.json and held
// in memory. Construct it with New. It is safe for concurrent use.
type Store struct {
	mu   sync.Mutex
	path string
	now  func() time.Time

	// idleTTL expires a device that goes unused this long; maxLifetime expires
	// every device this long after it was created. Non-positive disables that
	// expiry.
	idleTTL     time.Duration
	maxLifetime time.Duration

	// devices is the authoritative view, keyed by id; byHash indexes it by
	// token hash. Both are valid only while loadErr is nil.
	devices map[string]Device
	byHash  map[string]string
	// loadErr is non-nil when the file exists but could not be read or parsed.
	loadErr error
}

// New returns a Store backed by <metaDir>/tokens.json, loading it now: a
// missing file is an empty store, an unreadable or corrupt one puts the store
// in its fail-closed state (see Err). idleTTL and maxLifetime are the expiry
// policy (DefaultIdleTTL and DefaultMaxLifetime in the hub).
func New(metaDir string, idleTTL, maxLifetime time.Duration) *Store {
	s := &Store{
		path:        filepath.Join(metaDir, fileName),
		now:         time.Now,
		idleTTL:     idleTTL,
		maxLifetime: maxLifetime,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	return s
}

// Err reports the store's fail-closed state: nil when the file loaded (or was
// absent), otherwise the reason every operation is failing.
func (s *Store) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureLoaded()
}

// ensureLoaded re-reads the file while the store is in its fail-closed state,
// so an operator who repairs or restores tokens.json recovers the hub on the
// next request, with no restart. Nothing is ever written in that state, so a
// retry cannot clobber the file it failed to read. Callers hold s.mu.
func (s *Store) ensureLoaded() error {
	if s.loadErr != nil {
		s.load()
	}
	return s.loadErr
}

// Mint creates a device owned by ownerEmail, returning its raw token ONCE
// alongside the stored record. ownerSubject is the minting account's IdP
// `sub` when a signed-in person minted it, and empty when the admin push
// token minted it for a named owner. It fails in the fail-closed state, so a
// store that could not read its file never overwrites it.
func (s *Store) Mint(name, ownerEmail, ownerSubject string) (raw string, d Device, err error) {
	if ownerEmail == "" {
		return "", Device{}, errors.New("device store: owner email is required")
	}
	secret, err := randString(rawTokenBytes)
	if err != nil {
		return "", Device{}, err
	}
	raw = TokenPrefix + secret
	id, err := randString(idBytes)
	if err != nil {
		return "", Device{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoaded(); err != nil {
		return "", Device{}, err
	}

	d = Device{
		ID:           id,
		Name:         name,
		OwnerEmail:   ownerEmail,
		OwnerSubject: ownerSubject,
		Hash:         hashToken(raw),
		CreatedAt:    s.now(),
	}
	s.devices[d.ID] = d
	s.byHash[d.Hash] = d.ID
	if err := s.save(); err != nil {
		delete(s.devices, d.ID)
		delete(s.byHash, d.Hash)
		return "", Device{}, err
	}
	return raw, d, nil
}

// Authenticate returns the live device whose token is raw, and marks it used.
// It reads memory only. A revoked or expired device, or an unknown token, is
// a miss (Device{}, false, nil); the fail-closed state returns the load
// error, which callers must treat as a refusal, never as "unknown token".
//
// The last-used bump is throttled by TouchInterval and its write is
// best-effort: the device is valid whether or not the timestamp reached the
// disk, and the in-memory view is already correct.
func (s *Store) Authenticate(raw string) (Device, bool, error) {
	if raw == "" {
		return Device{}, false, nil
	}
	hash := hashToken(raw)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoaded(); err != nil {
		return Device{}, false, err
	}

	id, ok := s.byHash[hash]
	if !ok {
		return Device{}, false, nil
	}
	d := s.devices[id]
	now := s.now()
	if !s.live(d, now) {
		return Device{}, false, nil
	}
	if d.LastUsed == nil || now.Sub(*d.LastUsed) >= TouchInterval {
		used := now
		d.LastUsed = &used
		s.devices[id] = d
		_ = s.save()
	}
	return d, true, nil
}

// Active returns the device with the given id when it is live (neither
// revoked nor expired). It is a pure read, for callers that re-check a device
// they authenticated earlier -- the canvas frame does, per request.
func (s *Store) Active(id string) (Device, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoaded(); err != nil {
		return Device{}, false, err
	}
	d, ok := s.devices[id]
	if !ok || !s.live(d, s.now()) {
		return Device{}, false, nil
	}
	return d, true, nil
}

// Get returns the device with the given id whatever its state, for the
// admin's revoke-by-id path. A miss is (Device{}, false, nil).
func (s *Store) Get(id string) (Device, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoaded(); err != nil {
		return Device{}, false, err
	}
	d, ok := s.devices[id]
	return d, ok, nil
}

// List returns ownerEmail's devices, revoked and expired ones included so the
// Devices page can show them as history, newest first. Each still carries its
// Hash; callers serializing to an API response must strip it. An empty
// ownerEmail matches nothing.
func (s *Store) List(ownerEmail string) ([]Device, error) {
	if ownerEmail == "" {
		return nil, s.loadedErr()
	}
	return s.ListFunc(func(d Device) bool { return d.OwnerEmail == ownerEmail })
}

// ListFunc is List for the devices match selects -- on an Accounts hub, the
// ones that act as one account (#208).
func (s *Store) ListFunc(match func(Device) bool) ([]Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoaded(); err != nil {
		return nil, err
	}
	var out []Device
	for _, d := range s.devices {
		if match(d) {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// loadedErr reports the store's fail-closed state, loading it if needed.
func (s *Store) loadedErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureLoaded()
}

// All returns every device, revoked and expired ones included, newest first.
// Each still carries its Hash (see List).
func (s *Store) All() ([]Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoaded(); err != nil {
		return nil, err
	}
	out := make([]Device, 0, len(s.devices))
	for _, d := range s.devices {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// Revoke marks the device with the given id revoked, but only when ownerEmail
// owns it -- so a person can revoke only their own devices; the admin path
// resolves the owner via Get first. It reports whether ownerEmail owns a
// device with that id; revoking one already revoked is an idempotent success
// that writes nothing. Revocation takes effect on the
// device's next request: Authenticate reads the same in-memory record.
func (s *Store) Revoke(id, ownerEmail string) (bool, error) {
	return s.RevokeIf(id, func(d Device) bool { return d.OwnerEmail == ownerEmail })
}

// RevokeIf is Revoke for a device owns accepts -- on an Accounts hub, one
// that acts as the caller's account (#208). owns is called under the store's
// lock with the device as stored.
func (s *Store) RevokeIf(id string, owns func(Device) bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoaded(); err != nil {
		return false, err
	}
	d, ok := s.devices[id]
	if !ok || !owns(d) {
		return false, nil
	}
	if d.Revoked {
		return true, nil
	}
	d.Revoked = true
	s.devices[id] = d
	if err := s.save(); err != nil {
		d.Revoked = false
		s.devices[id] = d
		return false, err
	}
	return true, nil
}

// ErrPinConflict is Pin's refusal to pin a device already pinned to a
// different account, or minted with an account of its own.
var ErrPinConflict = errors.New("device store: device is pinned to a different account")

// AccountSubject is the account d acts as: the one it was minted from, else
// the one the identity migration pinned it to, else none.
func (d Device) AccountSubject() string {
	if d.OwnerSubject != "" {
		return d.OwnerSubject
	}
	return d.PinnedSubject
}

// errNoDevice is Pin's and Unpin's answer for an unknown id.
var errNoDevice = errors.New("device store: no such device")

// Pin records subject as PinnedSubject on the device with the given id: the
// identity migration's write for a device minted without an OwnerSubject
// (#208). It never touches OwnerSubject. It is idempotent -- a device already
// pinned to subject changes nothing and reports false -- and refuses
// (ErrPinConflict) a device pinned to a different subject or minted with an
// OwnerSubject of its own: a device is pinned once and never moved. It fails
// closed: an empty subject or an unknown id is
// an error, as is the store's fail-closed state, and a failed write leaves the
// in-memory record unchanged. It reports whether it wrote.
func (s *Store) Pin(id, subject string) (bool, error) {
	if subject == "" {
		return false, errors.New("device store: an account subject is required to pin a device")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoaded(); err != nil {
		return false, err
	}
	d, ok := s.devices[id]
	switch {
	case !ok:
		return false, errNoDevice
	case d.OwnerSubject != "":
		return false, ErrPinConflict
	case d.PinnedSubject == subject:
		return false, nil
	case d.PinnedSubject != "":
		return false, ErrPinConflict
	}
	prev := d
	now := s.now()
	d.PinnedSubject = subject
	d.PinnedAt = &now
	s.devices[id] = d
	if err := s.save(); err != nil {
		s.devices[id] = prev
		return false, err
	}
	return true, nil
}

// Unpin undoes Pin: it clears PinnedSubject and PinnedAt on the device with
// the given id when it is pinned to subject. A device never pinned, or pinned
// to another subject, is left as it is and reports false; OwnerSubject is
// never touched. Like Pin it fails closed, and a failed
// write leaves the in-memory record unchanged.
func (s *Store) Unpin(id, subject string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoaded(); err != nil {
		return false, err
	}
	d, ok := s.devices[id]
	if !ok {
		return false, errNoDevice
	}
	if subject == "" || d.PinnedSubject != subject {
		return false, nil
	}
	prev := d
	d.PinnedSubject = ""
	d.PinnedAt = nil
	s.devices[id] = d
	if err := s.save(); err != nil {
		s.devices[id] = prev
		return false, err
	}
	return true, nil
}

// ExpiresAt is when d stops authenticating if nothing else happens: its last
// use (or creation, if never used) plus the idle window, capped at its
// creation plus the absolute lifetime. The zero time means it never expires
// (both expiries disabled).
func (s *Store) ExpiresAt(d Device) time.Time {
	var out time.Time
	if s.idleTTL > 0 {
		basis := d.CreatedAt
		if d.LastUsed != nil && d.LastUsed.After(basis) {
			basis = *d.LastUsed
		}
		out = basis.Add(s.idleTTL)
	}
	if s.maxLifetime > 0 {
		hard := d.CreatedAt.Add(s.maxLifetime)
		if out.IsZero() || hard.Before(out) {
			out = hard
		}
	}
	return out
}

// Expired reports whether d has passed its expiry (see ExpiresAt).
func (s *Store) Expired(d Device) bool {
	exp := s.ExpiresAt(d)
	return !exp.IsZero() && !s.now().Before(exp)
}

// live reports whether d may authenticate at now. Callers hold s.mu.
func (s *Store) live(d Device, now time.Time) bool {
	if d.Revoked {
		return false
	}
	exp := s.ExpiresAt(d)
	return exp.IsZero() || now.Before(exp)
}

// load reads the file into memory. A missing file is an empty store; anything
// else that goes wrong sets loadErr and fails every later operation closed.
// Callers hold s.mu.
func (s *Store) load() {
	s.devices = make(map[string]Device)
	s.byHash = make(map[string]string)
	s.loadErr = nil

	data, err := os.ReadFile(s.path) //nolint:gosec // path is a fixed file under the hub's owner-only meta dir
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		s.loadErr = errUnreadable
		return
	}
	var recs []Device
	if err := json.Unmarshal(data, &recs); err != nil {
		s.loadErr = errCorrupt
		return
	}
	for _, d := range recs {
		// A record with no id or no hash can neither be addressed nor
		// authenticate; skip it rather than refuse the whole file. It is
		// dropped at the next write.
		if d.ID == "" || d.Hash == "" {
			continue
		}
		// A repeated id or hash means the file was hand-edited or mis-merged.
		// Picking one record would leave a hash pointing at another record's
		// id -- a token acting as someone else -- so refuse the whole file.
		hash := strings.ToLower(d.Hash)
		_, dupID := s.devices[d.ID]
		_, dupHash := s.byHash[hash]
		if dupID || dupHash {
			s.devices = make(map[string]Device)
			s.byHash = make(map[string]string)
			s.loadErr = errCorrupt
			return
		}
		s.devices[d.ID] = d
		s.byHash[hash] = d.ID
	}
}

// save writes the in-memory devices atomically (temp file + rename), oldest
// first. The rename is what makes the fail-closed read safe: a reader sees
// the whole old file or the whole new one, never a torn write. Callers hold
// s.mu.
func (s *Store) save() error {
	recs := make([]Device, 0, len(s.devices))
	for _, d := range s.devices {
		recs = append(recs, d)
	}
	sort.Slice(recs, func(i, j int) bool {
		if recs[i].CreatedAt.Equal(recs[j].CreatedAt) {
			return recs[i].ID < recs[j].ID
		}
		return recs[i].CreatedAt.Before(recs[j].CreatedAt)
	})

	data, err := json.Marshal(recs)
	if err != nil {
		return fmt.Errorf("device store: encoding: %w", err)
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // meta dir is user-owned working state
		return errors.New("device store: creating meta dir failed")
	}
	tmp, err := os.CreateTemp(dir, ".tokens-*.json.tmp")
	if err != nil {
		return errors.New("device store: creating temp file failed")
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }() // no-op once renamed; cleans up on any early return

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return errors.New("device store: writing temp file failed")
	}
	// Flush before the rename: otherwise a power loss just after it can leave
	// a zero-length or torn file, which the next boot reads as corrupt.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return errors.New("device store: syncing temp file failed")
	}
	if err := tmp.Close(); err != nil {
		return errors.New("device store: closing temp file failed")
	}
	// The file holds credential hashes: owner-only.
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return errors.New("device store: setting file permissions failed")
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return errors.New("device store: renaming file into place failed")
	}
	return nil
}

// hashToken returns the lowercase-hex SHA-256 of a raw token.
func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// randString returns n cryptographically random bytes, base64url (unpadded).
func randString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("device store: reading randomness: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
