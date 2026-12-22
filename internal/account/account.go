// Package account is the hub's AUTHORITATIVE per-person account record: one
// row per identity-provider subject (`sub`), created at a person's first OIDC
// login and refreshed from the ID token's claims at every later one. It is
// what devices (#188) and canvas owners (#192) will reference, and it carries
// the hub's own off switch: an account can be DISABLED here, independently of
// the IdP, and a disabled account's sessions and machine-plane requests are
// refused at the hub gate.
//
// # The owner key is `sub`
//
// A record is keyed on the IdP's `sub` claim, never on the email. `sub` is the
// one claim OIDC guarantees is stable and unique per issuer (Core 1.0 §2); an
// email can change, be reassigned, or be asserted unverified. The email is kept
// as a display and lookup attribute, refreshed on every login.
//
// # email_verified
//
// The `email_verified` claim is recorded as the IdP asserts it. It does NOT
// gate signing in (any subject the IdP authenticates may log in and gets a
// record), and it is not what keys anything. What it gates is EMAIL BINDING:
// the one place an email is allowed to stand for a person.
//
// A grant written to an email address before its holder has ever signed in is
// a PENDING grant. The first time an account logs in with that address AND
// email_verified=true, the address is bound to that account's `sub`
// (BoundEmails), and a pending grant to it resolves to that account
// (ResolveEmail). Binding is first-come and sticky: a later account asserting
// the same verified address cannot take it over, and the account keeps the
// binding if it later changes its email. An UNVERIFIED email is recorded on the
// account for display but binds nothing, so ResolveEmail never hands a pending
// grant to it. A disabled account binds nothing either: it is not refreshed at
// all while disabled.
//
// Today's request-time enforcement (internal/identity's CanView/CanWrite) still
// matches owners and user grants on the request's email string; moving it onto
// `sub` and onto these bindings is #208. Until then the hub gate applies one
// stopgap on an Accounts hub: a credential whose subject is not the account an
// address is bound to is not matched by that address (see the server
// package's claimsWithoutForeignEmail). An unverified claimant of an address
// bound to nobody still matches grants to it. This package records the
// decision; it does not re-key enforcement.
//
// # Storage
//
// It follows internal/session and internal/agentconn exactly, NOT
// internal/principal: a whole-file JSON document (accounts.json) under the
// meta directory, held in memory and written through on every change,
// atomically (temp file + rename) under a mutex, owner-only on disk.
//
// It FAILS CLOSED: a file that exists but cannot be read or parsed -- or that
// parses into an impossible state, such as one email bound to two accounts --
// leaves the store in an error state, every operation returns that error, and
// nothing is ever written over the file. A corrupt record is never silently
// reset to empty, because "empty" here would mean "nobody is disabled". A
// MISSING file is not a failure: it is an empty store, which is what a hub
// boots into before anyone has signed in.
//
// internal/principal stays what it is -- the display/autocomplete feeder behind
// GET /api/principals, tolerant of a corrupt file by design -- and is not folded
// in here: the two have opposite failure contracts, and autocomplete also lists
// grant targets and directory entries that are not accounts.
//
// Errors are deliberately path-free, like the session store's.
package account

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// fileName is the account document under the meta directory.
const fileName = "accounts.json"

// errUnreadable / errCorrupt / errConflict are the fail-closed load states.
// They are deliberately path-free and carry no file content.
var (
	errUnreadable = errors.New("account store: registry file exists but cannot be read")
	errCorrupt    = errors.New("account store: registry file is not valid JSON")
	errConflict   = errors.New("account store: registry file binds one email to more than one account")
)

// adminAddress is the label the hub records for what the admin push token
// made (and for a legacy canvas with no owner). It names no person, so no
// sign-in may bind it, whatever the identity provider asserts: a binding is
// what will let an address stand for an account (#208), and this one would
// hand that account every admin-owned canvas.
const adminAddress = "admin"

// ErrNoSubject is returned by Upsert for a profile with no subject: there is
// nothing to key an account on.
var ErrNoSubject = errors.New("account store: profile has no subject")

// Profile is the identity a completed OIDC login asserts, taken from the
// verified ID token. Upsert refreshes an account from it.
type Profile struct {
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
	Groups        []string
}

// Record is one person's account.
type Record struct {
	// Subject is the IdP `sub` -- the account's key and the decided owner key.
	Subject string `json:"sub"`
	// Email is the address the IdP asserted at the most recent login. It is a
	// display and lookup attribute only; it is replaced on every login.
	Email string `json:"email,omitempty"`
	// EmailVerified is the IdP's email_verified claim for Email at the most
	// recent login.
	EmailVerified bool `json:"email_verified"`
	// Name is a display name, best-effort.
	Name string `json:"name,omitempty"`
	// Groups are the IdP group memberships from the most recent login. They are
	// REPLACED on every login, not merged: the IdP is authoritative, and a group
	// someone was removed from must not linger here.
	Groups []string `json:"groups,omitempty"`
	// BoundEmails are the addresses bound to this account: each one it has
	// logged in with while verified, first-come. Stored normalized (see
	// NormalizeEmail). See the package doc.
	BoundEmails []string `json:"bound_emails,omitempty"`
	// SeenEmails is every address any login of this account has asserted,
	// verified or not, normalized. It grants nothing; it exists so the disable
	// switch still reaches a credential minted under an address the account
	// has since moved off (a user token names its owner's email as it was at
	// mint time). See EmailDisabled.
	SeenEmails []string `json:"seen_emails,omitempty"`

	// Disabled is the hub-side off switch, set only by an admin. It survives
	// every login refresh.
	Disabled bool `json:"disabled,omitempty"`
	// DisabledAt is when the account was last disabled; nil while enabled.
	DisabledAt *time.Time `json:"disabled_at,omitempty"`

	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	LastLoginAt time.Time `json:"last_login_at"`
}

// clone returns a deep copy, so a caller can never mutate the store's slices.
func (r Record) clone() Record {
	r.Groups = slices.Clone(r.Groups)
	r.BoundEmails = slices.Clone(r.BoundEmails)
	r.SeenEmails = slices.Clone(r.SeenEmails)
	if r.DisabledAt != nil {
		t := *r.DisabledAt
		r.DisabledAt = &t
	}
	return r
}

// Store is the hub's account registry, backed by <metaDir>/accounts.json and
// cached in memory. Construct it with New. It is safe for concurrent use.
type Store struct {
	mu   sync.Mutex
	path string
	now  func() time.Time

	// records is the authoritative in-memory view keyed by subject, and bound
	// indexes normalized email -> subject. Both are valid only while loadErr is
	// nil.
	records map[string]Record
	bound   map[string]string
	// loadErr is non-nil when the file exists but could not be read, parsed, or
	// reconciled. Every operation then fails -- fail closed -- and nothing is
	// written, so the corrupt file is left for an operator to inspect.
	loadErr error
}

// New returns a Store backed by <metaDir>/accounts.json, loading it
// immediately: a missing file yields an empty store, an unreadable or corrupt
// one puts the store in its fail-closed error state (see Err). The file is not
// created until the first account is recorded.
func New(metaDir string) *Store {
	s := &Store{
		path: filepath.Join(metaDir, fileName),
		now:  time.Now,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	return s
}

// Err reports the store's fail-closed state: nil when the registry loaded (or
// was absent), otherwise the reason every operation is failing. The hub logs it
// once at startup rather than per request.
func (s *Store) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadErr
}

// Upsert creates the account for p.Subject on its first login, or refreshes it
// from p on a later one, and returns the stored record plus whether it was just
// created. Email, EmailVerified, Name and Groups are REPLACED from the profile;
// Disabled, CreatedAt and the existing BoundEmails are preserved, and the
// email is added to SeenEmails. When the profile's email is verified, it is
// bound to this account unless another account already holds it, or it is the
// admin label ("admin", in any case and with any surrounding space), which is
// never bound.
//
// A DISABLED account is not refreshed at all: Upsert returns its record
// unchanged and writes nothing, and the caller refuses the login on
// rec.Disabled. A refused login must not be able to rewrite the identity an
// admin disabled -- or move it off the email its credentials still carry.
//
// It is write-through and all-or-nothing: if the record cannot be persisted,
// the in-memory view is left exactly as it was and the error is returned, so
// the login that called it fails rather than proceeding on a record the hub
// would forget at its next restart.
func (s *Store) Upsert(p Profile) (Record, bool, error) {
	if p.Subject == "" {
		return Record{}, false, ErrNoSubject
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return Record{}, false, s.loadErr
	}

	now := s.now()
	prev, existed := s.records[p.Subject]
	if existed && prev.Disabled {
		return prev.clone(), false, nil
	}
	rec := prev.clone()
	if !existed {
		rec = Record{Subject: p.Subject, CreatedAt: now}
	}
	rec.Email = p.Email
	rec.EmailVerified = p.EmailVerified
	rec.Name = p.Name
	rec.Groups = cleanGroups(p.Groups)
	rec.LastLoginAt = now
	rec.UpdatedAt = now

	key := NormalizeEmail(p.Email)
	if key != "" && !slices.Contains(rec.SeenEmails, key) {
		rec.SeenEmails = append(rec.SeenEmails, key)
	}
	var newBinding string
	if key != "" && key != adminAddress && p.EmailVerified {
		if _, taken := s.bound[key]; !taken {
			rec.BoundEmails = append(rec.BoundEmails, key)
			newBinding = key
		}
	}

	s.records[p.Subject] = rec
	if newBinding != "" {
		s.bound[newBinding] = p.Subject
	}
	if err := s.save(); err != nil {
		// Roll back so memory never disagrees with disk.
		if existed {
			s.records[p.Subject] = prev
		} else {
			delete(s.records, p.Subject)
		}
		if newBinding != "" {
			delete(s.bound, newBinding)
		}
		return Record{}, false, err
	}
	return rec.clone(), !existed, nil
}

// Lookup returns the account for subject. An empty subject is a miss.
func (s *Store) Lookup(subject string) (Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return Record{}, false, s.loadErr
	}
	if subject == "" {
		return Record{}, false, nil
	}
	rec, ok := s.records[subject]
	if !ok {
		return Record{}, false, nil
	}
	return rec.clone(), true, nil
}

// List returns every account, sorted by email then subject.
func (s *Store) List() ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	out := make([]Record, 0, len(s.records))
	for _, rec := range s.records {
		out = append(out, rec.clone())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Email != out[j].Email {
			return out[i].Email < out[j].Email
		}
		return out[i].Subject < out[j].Subject
	})
	return out, nil
}

// SetDisabled turns the hub-side off switch for subject on or off and returns
// the updated record. It reports found=false for an unknown subject (nothing is
// created: an account comes into being only at a login). Setting the state an
// account already has is a successful no-op. Like Upsert it is all-or-nothing:
// a failed write leaves the in-memory state unchanged.
func (s *Store) SetDisabled(subject string, disabled bool) (Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return Record{}, false, s.loadErr
	}
	prev, ok := s.records[subject]
	if !ok || subject == "" {
		return Record{}, false, nil
	}
	if prev.Disabled == disabled {
		return prev.clone(), true, nil
	}

	now := s.now()
	rec := prev.clone()
	rec.Disabled = disabled
	rec.UpdatedAt = now
	rec.DisabledAt = nil
	if disabled {
		rec.DisabledAt = &now
	}
	s.records[subject] = rec
	if err := s.save(); err != nil {
		s.records[subject] = prev
		return Record{}, false, err
	}
	return rec.clone(), true, nil
}

// SubjectDisabled reports whether subject names a DISABLED account. An unknown
// subject is not disabled: the off switch applies to accounts, and an identity
// that has never logged in has none. A store in its fail-closed state returns
// its load error, which the gate turns into a refusal.
func (s *Store) SubjectDisabled(subject string) (bool, error) {
	rec, ok, err := s.Lookup(subject)
	if err != nil {
		return false, err
	}
	return ok && rec.Disabled, nil
}

// EmailDisabled reports whether an email-only credential must be refused
// because of a DISABLED account. It exists for credentials that carry an email
// and no subject -- a user token minted before tokens were pinned to a `sub`,
// or by the admin for a named owner -- and as the fallback for a forwarded
// actor whose subject has no account. An empty email is never disabled.
//
// A BOUND address is decided by the account it is bound to, and by nothing
// else: it is refused exactly when that account is disabled. The address
// stands for that person, so disabling some other account that once asserted
// it unverified (SeenEmails) never refuses the holder's credentials. The
// accepted residual: a credential with no recorded subject that such a
// claimant obtained for the holder's address is not refused by disabling the
// claimant; it is revoked instead.
//
// An UNBOUND address errs toward refusing: it is refused when any disabled
// account has ever asserted it (SeenEmails, verified or not) or has it as its
// current email. That is what reaches a token minted under an address its
// account logged in with but never bound. An email cannot say which account
// minted the credential, so with no binding to decide it, any disabled
// claimant refuses it.
func (s *Store) EmailDisabled(email string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return false, s.loadErr
	}
	key := NormalizeEmail(email)
	if key == "" {
		return false, nil
	}
	if sub, ok := s.bound[key]; ok {
		return s.records[sub].Disabled, nil
	}
	for _, rec := range s.records {
		if rec.Disabled && (slices.Contains(rec.SeenEmails, key) || NormalizeEmail(rec.Email) == key) {
			return true, nil
		}
	}
	return false, nil
}

// ResolveEmail returns the account an email-targeted grant resolves to: the
// account the address is BOUND to (see the package doc). An address only an
// unverified login has asserted is bound to nobody, so it resolves to nothing
// and a pending grant to it stays pending. Matching is on the normalized
// address (trimmed, lower-cased).
func (s *Store) ResolveEmail(email string) (Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return Record{}, false, s.loadErr
	}
	sub, ok := s.bound[NormalizeEmail(email)]
	if !ok {
		return Record{}, false, nil
	}
	return s.records[sub].clone(), true, nil
}

// ResolveEmailContested is ResolveEmail plus, read under the same lock,
// whether any OTHER account has asserted email: as its current Email or among
// its SeenEmails, verified or not. The identity migration uses it to leave an
// address another account has claimed unpinned.
func (s *Store) ResolveEmailContested(email string) (rec Record, bound, contested bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return Record{}, false, false, s.loadErr
	}
	key := NormalizeEmail(email)
	sub, ok := s.bound[key]
	if !ok {
		return Record{}, false, false, nil
	}
	for other, r := range s.records {
		if other != sub && (NormalizeEmail(r.Email) == key || slices.Contains(r.SeenEmails, key)) {
			contested = true
			break
		}
	}
	return s.records[sub].clone(), true, contested, nil
}

// load reads the registry into memory. A missing file is an EMPTY store; any
// other failure sets loadErr. Callers hold s.mu.
func (s *Store) load() {
	s.records = make(map[string]Record)
	s.bound = make(map[string]string)
	s.loadErr = nil

	data, err := os.ReadFile(s.path) //nolint:gosec // path is a fixed file under the hub's owner-only meta dir
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		s.loadErr = errUnreadable
		return
	}
	var recs []Record
	if err := json.Unmarshal(data, &recs); err != nil {
		s.loadErr = errCorrupt
		return
	}
	for _, rec := range recs {
		if rec.Subject == "" {
			s.loadErr = errCorrupt
			return
		}
		if _, dup := s.records[rec.Subject]; dup {
			s.loadErr = errCorrupt
			return
		}
		for _, e := range rec.BoundEmails {
			key := NormalizeEmail(e)
			if key == "" {
				continue
			}
			if other, taken := s.bound[key]; taken && other != rec.Subject {
				// Two accounts claiming one address is not a state the store can
				// produce; picking either would hand one person's grants to the
				// other, so refuse to guess.
				s.loadErr = errConflict
				return
			}
			s.bound[key] = rec.Subject
		}
		s.records[rec.Subject] = rec
	}
}

// save writes the in-memory records atomically (temp file + rename). A reader
// sees the whole previous file or the whole new one, never a torn write that
// would wedge the store. Callers hold s.mu, and never call it while loadErr is
// set -- a corrupt file is never overwritten.
func (s *Store) save() error {
	recs := make([]Record, 0, len(s.records))
	for _, rec := range s.records {
		recs = append(recs, rec)
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].Subject < recs[j].Subject })

	data, err := json.Marshal(recs)
	if err != nil {
		return fmt.Errorf("account store: encoding registry: %w", err)
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // meta dir is user-owned working state
		return errors.New("account store: creating meta dir failed")
	}
	tmp, err := os.CreateTemp(dir, ".accounts-*.json.tmp")
	if err != nil {
		return errors.New("account store: creating temp registry file failed")
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }() // no-op once renamed; cleans up on any early return

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return errors.New("account store: writing temp registry file failed")
	}
	if err := tmp.Close(); err != nil {
		return errors.New("account store: closing temp registry file failed")
	}
	// The registry names every person who has signed in, with their groups --
	// keep it owner-only like the session and token stores.
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return errors.New("account store: setting registry file permissions failed")
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return errors.New("account store: renaming registry file into place failed")
	}
	return nil
}

// NormalizeEmail is the form an address is bound and resolved in: trimmed and
// lower-cased. Mailbox local parts are case-sensitive in theory and never in
// practice, and a grant typed as "Bob@Example.com" must find bob@example.com.
// Exported so the hub resolves and records addresses in exactly this form.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// cleanGroups drops empty and duplicate group names, preserving order, and
// returns nil for none.
func cleanGroups(groups []string) []string {
	var out []string
	for _, g := range groups {
		if g == "" || slices.Contains(out, g) {
			continue
		}
		out = append(out, g)
	}
	return out
}
