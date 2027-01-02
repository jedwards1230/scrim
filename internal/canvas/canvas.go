// Package canvas manages canvas directories on disk: validating IDs,
// creating/listing/deleting canvases, and reading/writing per-canvas
// metadata (title, description, and icon). Metadata is deliberately stored
// external to the canvas directory itself -- see Create's doc comment for why
// -- keyed by canvas ID under a separate metadata directory the caller
// provides (config.Config.MetaDir).
package canvas

import (
	"bytes"
	"cmp"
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
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/keylock"
)

// metaLocks serializes the read-modify-write of a single canvas's metadata
// file (<id>.json). Create/SetOwner/AddGrant/RemoveGrant each do
// read -> mutate -> writeMeta, and without a per-id lock two concurrent
// writers race on the same file: a last-writer-wins over a stale read loses an
// update -- most dangerously, a grant revoke (RemoveGrant) racing a concurrent
// AddGrant can RESURRECT a revoked share. Keyed by canvas id so
// different canvases never contend; the same id is mutually exclusive across
// every caller of those four. Package-level so the serialization holds
// regardless of which handler/goroutine drives the write, mirroring the
// whole-file mutex the device.Store and principal.Registry hold over their
// own RMW. SetOwnerIf/TransferOwnerIf, CopyMetaKeepOwner (on the target) and
// UpdateSubjects take it too. The other two mutators of the file take no lock
// at all: CopyMeta writes (and removes) it directly, and
// Delete removes it directly, so neither is serialized against them.
var metaLocks keylock.Map

// Grant kinds. A canvas is private by default (visible only to its owner);
// each grant on a canvas widens that visibility for one class of principal.
// These are the exact JSON values stored in a Grant.Kind and interpreted by
// the identity package (Claims.Can).
const (
	// GrantUser grants access to one principal, matched on Grant.Target
	// (their email/principal id).
	GrantUser = "user"
	// GrantGroup grants access to every principal carrying Grant.Target as
	// one of their groups claim values.
	GrantGroup = "group"
	// GrantEveryone grants access to any authenticated principal (Target
	// is empty).
	GrantEveryone = "everyone"
	// GrantLink grants view access to any caller presenting the matching share
	// link secret; only the secret's SHA-256 hash is stored (Grant.LinkSecretHash),
	// never the secret itself.
	GrantLink = "link"
)

// Grant roles are cumulative. None confers ownership or permission to share.
const (
	RoleViewer      = "viewer"
	RoleCommenter   = "commenter"
	RoleContributor = "contributor"
	RoleEditor      = "editor"
)

// Grant is one entry on a canvas's sharing list. Kind names who has access;
// Role says what they can do. Links and grants predating roles are view-only.
type Grant struct {
	Kind   string `json:"kind"` // "user" | "group" | "everyone" | "link"
	Role   string `json:"role,omitempty"`
	Target string `json:"target,omitempty"` // email (user) or group name (group); empty for everyone/link
	// TargetSubject is, for a user grant, the hub account `sub` the target
	// address was bound to when the grant was written (or when the identity
	// migration pinned it); empty while the address is bound to nobody. Target
	// stays the display label. On an Accounts hub it decides who the grant
	// matches (#208).
	TargetSubject  string    `json:"target_subject,omitempty"`
	LinkID         string    `json:"link_id,omitempty"`          // link kind only: public id in the share URL
	LinkSecretHash string    `json:"link_secret_hash,omitempty"` // link kind only: SHA-256 hex of the link secret
	CreatedBy      string    `json:"created_by,omitempty"`
	CreatedAt      time.Time `json:"created_at,omitempty"`
}

// EffectiveRole interprets legacy grants and falls back to Viewer when a
// stored role is not permitted for the grant's kind.
func (g Grant) EffectiveRole() string {
	if ValidGrantRole(g.Kind, g.Role) && g.Role != "" {
		return g.Role
	}
	return RoleViewer
}

// ValidGrantRole reports whether role can be written for kind. An empty role
// means use the default on creation or leave the existing role unchanged.
func ValidGrantRole(kind, role string) bool {
	switch role {
	case "", RoleViewer:
		return true
	case RoleCommenter, RoleEditor:
		return kind != GrantLink
	case RoleContributor:
		return kind == GrantUser || kind == GrantGroup
	default:
		return false
	}
}

func grantRoleRank(role string) int {
	switch role {
	case RoleEditor:
		return 4
	case RoleContributor:
		return 3
	case RoleCommenter:
		return 2
	case RoleViewer:
		return 1
	default:
		return 0
	}
}

// Accounts hubs compare user labels as bound addresses, even on grants
// written before roles. Open hubs and local tools use exact labels (nil).
func (g Grant) matchesTarget(target string, userKey func(string) string) bool {
	if g.Kind == GrantUser && userKey != nil {
		return userKey(g.Target) == userKey(target)
	}
	return g.Target == target
}

// MatchesRef reports whether ref addresses g: a link grant by its public link
// id, a user or group grant by its target, and the everyone grant by the
// literal "everyone". It is how a caller names a grant to remove. A bare ref can
// name grants of more than one kind (a group may be called "everyone"); a
// non-empty kind limits the match to that kind.
func (g Grant) MatchesRef(kind, ref string, userKey func(string) string) bool {
	if kind != "" && g.Kind != kind {
		return false
	}
	switch g.Kind {
	case GrantLink:
		return g.LinkID != "" && g.LinkID == ref
	case GrantEveryone:
		return ref == GrantEveryone
	default:
		return g.matchesTarget(ref, userKey)
	}
}

// ValidGrantKind reports whether kind is one a grant can have.
func ValidGrantKind(kind string) bool {
	switch kind {
	case GrantUser, GrantGroup, GrantEveryone, GrantLink:
		return true
	}
	return false
}

// NewLink mints a fresh share-link identity: a short public link id (safe to
// embed in a share URL) and a high-entropy raw secret (256 bits, base64url).
// Only the secret's hash (see HashLinkSecret) is ever stored on a grant; the
// raw secret is returned here ONCE for the caller to hand back to the sharer.
func NewLink() (linkID, secret string, err error) {
	linkID, err = randB64(9) // 12 base64url chars, ample to avoid collisions
	if err != nil {
		return "", "", err
	}
	secret, err = randB64(32) // 256 bits of entropy
	if err != nil {
		return "", "", err
	}
	return linkID, secret, nil
}

// randB64 returns n cryptographically-random bytes as unpadded base64url.
func randB64(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("canvas: reading randomness: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// HashLinkSecret returns the lowercase-hex SHA-256 of a share-link secret, the
// form stored in Grant.LinkSecretHash. The raw secret is never persisted; a
// caller presenting a ?k=<secret> is checked by hashing it and comparing
// (constant-time) against this value -- see internal/identity.Claims.Can.
func HashLinkSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// idPattern restricts canvas IDs to a safe, portable charset: no path
// separators, no "..", no leading dot. This is what keeps IDs safe to use
// directly as a single path component.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// ErrInvalidID is returned by ValidateID for malformed canvas IDs.
var ErrInvalidID = errors.New("canvas: invalid id")

// ValidateID reports whether id is safe to use as a single path component
// under the canvases directory. It rejects empty strings, path separators,
// leading dots/dashes, and anything outside [A-Za-z0-9_-].
func ValidateID(id string) error {
	if !idPattern.MatchString(id) {
		return fmt.Errorf("%w: %q (must match %s)", ErrInvalidID, id, idPattern.String())
	}
	return nil
}

// Ref names a principal recorded on a canvas -- its owner, its previous
// owner, or a user grant's target. Address is the display label stored as
// `owner` / `previous_owner` / `target`: an email address, or "admin" for
// what the admin push token made. Subject is the hub account `sub` the label
// was resolved to when it was written, stored as `owner_subject` /
// `previous_owner_subject` / `target_subject`; empty when none was recorded
// (the local daemon, an Open hub, a credential with no account, or a record
// written before #208). On an Accounts hub a recorded Subject decides who the
// Ref names (identity.Claims.Is); without one, the account Address is bound to
// does. An Open hub matches Address.
type Ref struct {
	Subject string
	Address string
}

// IsZero reports whether r names nobody.
func (r Ref) IsZero() bool { return r.Subject == "" && r.Address == "" }

// Info describes one canvas.
type Info struct {
	ID          string
	Title       string
	Description string
	Labels      []string
	// Icon is the canvas's emoji glyph: either an explicit value given at
	// creation time, or a deterministic default derived from ID (see
	// DefaultIcon) when none was given.
	Icon string
	// Color is a deterministic accent color derived from ID (see
	// DefaultColor), used as the icon's swatch background. It is always
	// derived -- there is no way to override it -- so the same ID keeps the
	// same color across restarts regardless of any custom Icon.
	Color   string
	Dir     string
	ModTime time.Time
	// Owner is the canvas's owning principal: its label (email; "admin" for
	// bootstrap/legacy canvases) and, when recorded, the account subject.
	// Zero when the canvas has no meta file yet -- callers treat an empty owner
	// as "admin" for enforcement (see internal/identity).
	Owner Ref
	// PreviousOwner is the owner the canvas had before its most recent change
	// of owner (an admin transfer or the operator migration), zero when its
	// owner has never changed.
	PreviousOwner Ref
	// Grants is the canvas's sharing list. Nil/empty means owner-only.
	Grants []Grant
	// MetaErr is non-nil, wrapping ErrMetaUnreadable, when the canvas's
	// metadata file exists but cannot be read or parsed. Every field above
	// that comes from it is then its default, so Owner and Grants say nothing
	// about whose canvas this is or who may see it. A canvas with no metadata
	// file has a nil MetaErr: it is genuinely ownerless.
	MetaErr error
}

// Dir returns the on-disk directory for the given canvas ID under
// canvasesDir. Callers must validate id first.
func Dir(canvasesDir, id string) string {
	return filepath.Join(canvasesDir, id)
}

// Create makes a new canvas directory (idempotent -- an existing directory
// is fine) and records its title/description/icon/owner, if any are given, in
// an external metadata file under metaDir (keyed by id, not a sidecar file
// inside the canvas directory). This is a deliberate v0.2 behavior change
// from the v0.1 ".scrim.json" sidecar: anything under canvasesDir is
// servable and filesystem-watched, and metadata must be neither. It returns
// the canvas's directory.
//
// owner is the canvas's owning principal: its label (email, or "admin" for
// bootstrap/legacy) and, on an Accounts hub, the creating credential's account
// subject. It is recorded only when the canvas has no owner yet:
// Create never replaces or clears a recorded owner, so neither a repeat create
// nor a re-push can transfer a canvas (ownership moves only through SetOwnerIf,
// i.e. an admin transfer or the operator migration). The check runs under the same per-id metadata lock as the
// write, so two racing creates of a new id cannot both take it. Existing grants
// are always preserved -- Create never drops a canvas's sharing state -- and
// so is the recorded previous owner. Every subject field is preserved with the
// label it belongs to: an existing owner keeps its own subject, whatever owner
// is passed.
func Create(canvasesDir, metaDir, id, title, description, icon string, owner Ref) (string, error) {
	return create(canvasesDir, metaDir, id, title, description, icon, owner, false)
}

// CreateStrict is Create for a hub, where the recorded owner decides who may
// see and write the canvas: an existing metadata file that cannot be read or
// parsed is an error wrapping ErrMetaUnreadable rather than a fresh start, so
// a corrupt record never reads as "no owner yet" and is never written over
// with the creator as owner. The local daemon keeps Create's lenient read.
func CreateStrict(canvasesDir, metaDir, id, title, description, icon string, owner Ref) (string, error) {
	return create(canvasesDir, metaDir, id, title, description, icon, owner, true)
}

func create(canvasesDir, metaDir, id, title, description, icon string, owner Ref, strict bool) (string, error) {
	if err := ValidateID(id); err != nil {
		return "", err
	}
	if err := CheckReserved(metaDir, id); err != nil {
		return "", err
	}
	// Serialize the metadata read->mutate->write against every other writer of
	// this id, so a concurrent grant op (or another Create) can't clobber it.
	defer metaLocks.Lock(id)()
	var existing meta
	if strict {
		m, err := readMetaStrict(metaDir, id)
		if err != nil {
			return "", err
		}
		existing = m
	} else {
		existing = readMeta(metaDir, id)
	}
	dir := Dir(canvasesDir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // canvas dirs are user-owned working files, not sensitive
		return "", fmt.Errorf("creating canvas dir %s: %w", id, err)
	}
	m := meta{
		Title:                title,
		Description:          description,
		Icon:                 icon,
		PreviousOwner:        existing.PreviousOwner,
		PreviousOwnerSubject: existing.PreviousOwnerSubject,
		Grants:               existing.Grants,
		Labels:               existing.Labels,
	}
	m.setOwner(owner)
	if existing.Owner != "" {
		m.Owner, m.OwnerSubject = existing.Owner, existing.OwnerSubject
	}
	// Nothing worth persisting (a bare canvas with no metadata, no owner, no
	// grants) leaves no metadata file at all -- matching the pre-owner
	// behavior, so a delete of such a canvas has nothing to remove.
	if m.Title == "" && m.Description == "" && m.Icon == "" && m.Owner == "" && m.OwnerSubject == "" &&
		m.PreviousOwner == "" && m.PreviousOwnerSubject == "" && len(m.Grants) == 0 && len(m.Labels) == 0 {
		return dir, nil
	}
	if err := writeMeta(metaDir, id, m); err != nil {
		return "", err
	}
	return dir, nil
}

// GetOwnerGrants returns canvas id's owner and grants straight from its
// metadata, tolerating a missing, unreadable or corrupt metadata file as
// owner-only ("" owner, no grants). It validates id itself, so callers need
// not. It is for the single-user local tools, where nobody is refused anything
// by owner; a hub reads with LoadOwnerGrants, since an empty owner there means
// the admin's.
func GetOwnerGrants(metaDir, id string) (owner Ref, grants []Grant, err error) {
	if err := ValidateID(id); err != nil {
		return Ref{}, nil, err
	}
	m := readMeta(metaDir, id)
	return m.owner(), m.grants(), nil
}

// ErrMetaUnreadable marks a canvas metadata file that exists but cannot be
// read or parsed, as distinct from a missing one (genuinely no owner, no
// grants).
var ErrMetaUnreadable = errors.New("canvas metadata exists but cannot be read")

// ErrMetaUnknownFields marks canvas metadata that parses but carries a field
// this version does not model; UpdateSubjects leaves such a file unwritten.
var ErrMetaUnknownFields = errors.New("canvas metadata has fields this version does not know")

// LoadOwnerGrants is GetOwnerGrants for a caller that must not mistake a
// failure for an answer. GetOwnerGrants reads an unreadable or corrupt
// metadata file as "no owner, no grants"; that is safe where it only narrows
// access, but not where the answer drives deleting something (the canvas
// storage purge on revoke). Here a missing file is still no owner and no
// grants, but one that exists and cannot be read or parsed is an error
// wrapping ErrMetaUnreadable.
func LoadOwnerGrants(metaDir, id string) (owner Ref, grants []Grant, err error) {
	owner, grants, _, err = LoadOwnerGrantsAndLabels(metaDir, id)
	return owner, grants, err
}

// LoadOwnerGrantsAndLabels reads access and labels from the same metadata record.
func LoadOwnerGrantsAndLabels(metaDir, id string) (Ref, []Grant, []string, error) {
	if err := ValidateID(id); err != nil {
		return Ref{}, nil, nil, err
	}
	m, err := readMetaStrict(metaDir, id)
	if err != nil {
		return Ref{}, nil, nil, err
	}
	return m.owner(), m.grants(), m.Labels, nil
}

// SetOwner writes canvas id's owner -- label and subject together, so a
// subject never outlives the label it was recorded for -- preserving every
// other metadata field (title/description/icon/grants/previous owner). The
// write is atomic (temp+rename via writeMeta). Metadata that exists but cannot be read or parsed is an error
// wrapping ErrMetaUnreadable, and is left as it is: rewriting it from a zero
// value would erase what it records.
func SetOwner(metaDir, id string, owner Ref) error {
	if err := ValidateID(id); err != nil {
		return err
	}
	defer metaLocks.Lock(id)()
	m, err := readMetaStrict(metaDir, id)
	if err != nil {
		return err
	}
	m.setOwner(owner)
	return writeMeta(metaDir, id, m)
}

// MarkDeleting records that canvas id is being deleted: its files are gone
// but a hub delete could not yet remove everything else. It drops the
// canvas's grants, so no share outlives the delete, and keeps the owner, whose
// claim on the id holds until the delete is finished. A canvas with no
// metadata file -- the admin's -- gets one holding only the mark, so the id
// stays the admin's (no owner recorded) until the delete removes the record.
func MarkDeleting(metaDir, id string) error {
	if err := ValidateID(id); err != nil {
		return err
	}
	defer metaLocks.Lock(id)()
	m, err := readMetaStrict(metaDir, id)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	m.DeletingAt, m.Grants = &now, nil
	return writeMeta(metaDir, id, m)
}

// HasRecord reports whether canvas id has a metadata file. Any error other
// than its absence is returned.
func HasRecord(metaDir, id string) (bool, error) {
	if err := ValidateID(id); err != nil {
		return false, err
	}
	if _, err := os.Stat(metaPath(metaDir, id)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Deleting reports whether canvas id's metadata is marked by MarkDeleting.
func Deleting(metaDir, id string) (bool, error) {
	if err := ValidateID(id); err != nil {
		return false, err
	}
	m, err := readMetaStrict(metaDir, id)
	if err != nil {
		return false, err
	}
	return m.DeletingAt != nil, nil
}

// SetOwnerIf is a compare-and-set on canvas id's owner: under id's metadata
// lock it reads the recorded owner, and writes newOwner only when allow
// reports true for it. It returns the owner recorded BEFORE the call and
// whether the write happened, so a caller can tell "already theirs" from
// "taken by someone else" without a second, racing read. A write that changes
// the owner's label records the owner it replaced (label and subject) as the
// canvas's previous owner. Every other metadata field is preserved, and the
// write is atomic.
func SetOwnerIf(metaDir, id string, newOwner Ref, allow func(current Ref) bool) (previous Ref, swapped bool, err error) {
	previous, swapped, _, err = setOwnerIf(metaDir, id, newOwner, allow, nil)
	return previous, swapped, err
}

// TransferOwnerIf is SetOwnerIf for a change of author (an admin transfer):
// in the same locked, atomic write that changes the owner it drops the
// canvas's link grants, and it returns the grants that remain. A share link
// is a bearer read credential its creator holds, so a link the previous owner
// made must not keep reading the new owner's content. User, group and
// everyone grants name who may see the canvas, not who made it, and stay. When
// allow refuses, nothing is written and the current grants are returned.
func TransferOwnerIf(metaDir, id string, newOwner Ref, allow func(current Ref) bool) (grants []Grant, swapped bool, err error) {
	_, swapped, grants, err = setOwnerIf(metaDir, id, newOwner, allow, func(m *meta) {
		kept := m.Grants[:0:0]
		for _, g := range m.Grants {
			if g.Kind != GrantLink {
				kept = append(kept, g)
			}
		}
		m.Grants = kept
	})
	return grants, swapped, err
}

// setOwnerIf is SetOwnerIf with an optional further change (also) applied to
// the metadata in the same write; it also returns the grants as written (or,
// when allow refuses, as read).
func setOwnerIf(metaDir, id string, newOwner Ref, allow func(current Ref) bool, also func(*meta)) (previous Ref, swapped bool, grants []Grant, err error) {
	if err := ValidateID(id); err != nil {
		return Ref{}, false, nil, err
	}
	defer metaLocks.Lock(id)()
	// Read strictly: readMeta's zero value on ANY failure would present an
	// unreadable or corrupt file as "no owner", and an ownership decision must
	// not be made on that. Only a missing file is genuinely ownerless.
	m, err := readMetaStrict(metaDir, id)
	if err != nil {
		return Ref{}, false, nil, err
	}
	prev := m.owner()
	if !allow(prev) {
		return prev, false, m.grants(), nil
	}
	if prev.Address != newOwner.Address {
		m.PreviousOwner, m.PreviousOwnerSubject = prev.Address, prev.Subject
	}
	m.setOwner(newOwner)
	if also != nil {
		also(&m)
	}
	if err := writeMeta(metaDir, id, m); err != nil {
		return prev, false, nil, err
	}
	return prev, true, m.grants(), nil
}

// MaxLinkGrants bounds one canvas's share links. Each link a viewer opens can
// hold its own frame token on the hub, so the count is bounded where links
// are made rather than left to whoever holds the canvas.
const MaxLinkGrants = 32

// ErrTooManyLinks is AddGrant's refusal of a link grant past MaxLinkGrants.
var ErrTooManyLinks = fmt.Errorf("canvas already has %d share links; delete one first", MaxLinkGrants)

// ErrInvalidGrantRole rejects a role not permitted for the grant's kind.
var ErrInvalidGrantRole = errors.New("role must be viewer, commenter, contributor or editor; contributor is for users and groups only, and links are viewer only")

// MaxGrants bounds all of one canvas's grants. Every gate decision reads them. A
// canvas that has more already keeps them.
const MaxGrants = 200

// ErrTooManyGrants is SetGrant's refusal of a new grant past MaxGrants.
var ErrTooManyGrants = fmt.Errorf("canvas already has %d grants; delete one first, or share with a group", MaxGrants)

// AddGrant records g when the caller does not need SetGrant's result.
func AddGrant(metaDir, id string, g Grant) error {
	_, _, err := SetGrant(metaDir, id, g, nil)
	return err
}

// SetGrant atomically creates a grant or changes the role on the existing
// kind and target. It returns the resulting role and whether it added a grant.
// Omitting the role preserves an existing grant (old clients) and defaults to
// Viewer on creation. Changing roles never rebinds a user to another account.
// Every link is a new grant, subject to MaxLinkGrants. New grants of any kind are
// subject to MaxGrants.
func SetGrant(metaDir, id string, g Grant, userKey func(string) string) (role string, created bool, err error) {
	if err := ValidateID(id); err != nil {
		return "", false, err
	}
	if !ValidGrantRole(g.Kind, g.Role) {
		return "", false, ErrInvalidGrantRole
	}
	defer metaLocks.Lock(id)()
	m, err := readMetaStrict(metaDir, id)
	if err != nil {
		return "", false, err
	}
	if g.Kind == GrantLink {
		links := 0
		for _, existing := range m.Grants {
			if existing.Kind == GrantLink && existing.LinkID != "" {
				links++
			}
		}
		if links >= MaxLinkGrants {
			return "", false, ErrTooManyLinks
		}
	} else {
		// Legacy rows can spell one address several ways. Update every
		// match in one write, preserving the original subject pins.
		changed := false
		for i := range m.Grants {
			existing := &m.Grants[i]
			if existing.Kind != g.Kind || !existing.matchesTarget(g.Target, userKey) {
				continue
			}
			if g.Role != "" && existing.EffectiveRole() != g.Role {
				existing.Role = g.Role
				changed = true
			}
			// With no requested role, report the strongest retained role.
			if r := existing.EffectiveRole(); grantRoleRank(r) > grantRoleRank(role) {
				role = r
			}
		}
		if changed {
			return role, false, writeMeta(metaDir, id, m)
		}
		if role != "" {
			return role, false, nil
		}
	}
	if len(m.Grants) >= MaxGrants {
		return "", false, ErrTooManyGrants
	}
	g.Role = g.EffectiveRole()
	m.Grants = append(m.Grants, g)
	if err := writeMeta(metaDir, id, m); err != nil {
		return "", false, err
	}
	return g.Role, true, nil
}

// RemoveGrant drops every grant on canvas id for which match reports true,
// preserving every other metadata field, and returns how many were removed. A
// zero return means no grant matched (the caller can surface a 404). The write
// is atomic and is skipped entirely when nothing matched. Unreadable metadata
// is an error and is left as it is (see SetOwner).
func RemoveGrant(metaDir, id string, match func(Grant) bool) (removed int, err error) {
	if err := ValidateID(id); err != nil {
		return 0, err
	}
	defer metaLocks.Lock(id)()
	m, err := readMetaStrict(metaDir, id)
	if err != nil {
		return 0, err
	}
	kept := m.Grants[:0]
	for _, g := range m.Grants {
		if match(g) {
			removed++
			continue
		}
		kept = append(kept, g)
	}
	if removed == 0 {
		return 0, nil
	}
	m.Grants = kept
	if err := writeMeta(metaDir, id, m); err != nil {
		return 0, err
	}
	return removed, nil
}

// Delete removes a canvas directory and everything under it, along with its
// external metadata file, if any.
func Delete(canvasesDir, metaDir, id string) error {
	if err := ValidateID(id); err != nil {
		return err
	}
	if err := CheckReserved(metaDir, id); err != nil {
		return err
	}
	dir := Dir(canvasesDir, id)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("removing canvas %s: %w", id, err)
	}
	if err := os.Remove(metaPath(metaDir, id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing canvas metadata %s: %w", id, err)
	}
	return nil
}

// tombstonePrefix starts the name a canvas's directory is moved to beside the
// live ones (MoveAside): by a hub delete, and by a swap that replaces the
// directory (a push, an overwrite copy, a revert) until the new one is in
// place. A canvas id cannot start with a dot, so a tombstone is never listed,
// watched or served as a canvas.
const tombstonePrefix = ".deleted-"

// MoveAside renames canvas id's directory to a fresh tombstone beside it and
// returns the tombstone's path, so the canvas stops being live in one step
// and nothing of it is removed yet. A missing directory is an error wrapping
// fs.ErrNotExist. The name records when it was made, so the tombstones of an
// id list oldest first (NewestTombstone).
func MoveAside(canvasesDir, id string) (string, error) {
	if err := ValidateID(id); err != nil {
		return "", err
	}
	suffix, err := randB64(8)
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s%s.%020d-%s", tombstonePrefix, id, time.Now().UnixNano(), suffix)
	tomb := filepath.Join(canvasesDir, name)
	if err := os.Rename(Dir(canvasesDir, id), tomb); err != nil {
		return "", err
	}
	return tomb, nil
}

// NewestTombstone returns the path of the tombstone MoveAside made last for
// canvas id, or "" when there is none.
func NewestTombstone(canvasesDir, id string) (string, error) {
	tombs, err := tombstones(canvasesDir, id)
	if err != nil || len(tombs) == 0 {
		return "", err
	}
	return tombs[len(tombs)-1], nil
}

// RemoveTombstones removes every tombstone MoveAside left for canvas id,
// returning the first failure; whatever fails is still there for a retry.
func RemoveTombstones(canvasesDir, id string) error {
	tombs, err := tombstones(canvasesDir, id)
	var first error
	for _, t := range tombs {
		if rmErr := os.RemoveAll(t); rmErr != nil && first == nil {
			first = rmErr
		}
	}
	return errors.Join(err, first)
}

// HasTombstone reports whether a tombstone MoveAside left for canvas id is
// still there.
func HasTombstone(canvasesDir, id string) (bool, error) {
	tombs, err := tombstones(canvasesDir, id)
	return len(tombs) > 0, err
}

// tombstones lists canvas id's tombstones, oldest first (os.ReadDir sorts by
// name, and MoveAside's names sort by when they were made). An id holds no
// dot, so the dot after it ends the id.
func tombstones(canvasesDir, id string) ([]string, error) {
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(canvasesDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var tombs []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tombstonePrefix+id+".") {
			tombs = append(tombs, filepath.Join(canvasesDir, e.Name()))
		}
	}
	return tombs, nil
}

// Exists reports whether a canvas directory exists for id.
func Exists(canvasesDir, id string) bool {
	if err := ValidateID(id); err != nil {
		return false
	}
	fi, err := os.Stat(Dir(canvasesDir, id))
	return err == nil && fi.IsDir()
}

// Gone reports whether canvas id's directory is known to be absent: true only
// when stat says nothing exists there. Any other stat error is returned, so a
// caller never takes a canvas it cannot inspect for a deleted one.
func Gone(canvasesDir, id string) (bool, error) {
	if err := ValidateID(id); err != nil {
		return false, err
	}
	_, err := os.Stat(Dir(canvasesDir, id))
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, fs.ErrNotExist):
		return true, nil
	default:
		return false, err
	}
}

// Get returns Info for a single canvas.
func Get(canvasesDir, metaDir, id string) (Info, error) {
	if err := ValidateID(id); err != nil {
		return Info{}, err
	}
	dir := Dir(canvasesDir, id)
	fi, err := os.Stat(dir)
	if err != nil {
		return Info{}, fmt.Errorf("stat canvas %s: %w", id, err)
	}
	if !fi.IsDir() {
		return Info{}, fmt.Errorf("canvas %s: not a directory", id)
	}
	return readInfo(canvasesDir, metaDir, id), nil
}

// GetStrict is Get for a caller that reports or decides on the canvas's owner
// or grants: metadata that exists but cannot be read or parsed is an error
// wrapping ErrMetaUnreadable, where Get returns defaults and sets
// Info.MetaErr.
func GetStrict(canvasesDir, metaDir, id string) (Info, error) {
	info, err := Get(canvasesDir, metaDir, id)
	if err != nil {
		return Info{}, err
	}
	if info.MetaErr != nil {
		return Info{}, info.MetaErr
	}
	return info, nil
}

// List returns Info for every canvas under canvasesDir, sorted by ID. A
// missing canvasesDir is treated as "no canvases" rather than an error. A
// canvas whose metadata cannot be read is still listed, with Info.MetaErr set.
func List(canvasesDir, metaDir string) ([]Info, error) {
	entries, err := os.ReadDir(canvasesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("listing canvases dir: %w", err)
	}

	infos := make([]Info, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() || ValidateID(e.Name()) != nil {
			continue
		}
		infos = append(infos, readInfo(canvasesDir, metaDir, e.Name()))
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].ID < infos[j].ID })
	return infos, nil
}

// FileMeta describes one file inside a canvas: its canvas-relative,
// slash-separated path plus size and modification time. It deliberately
// carries NO content -- Files enumerates a canvas cheaply and privately, and
// callers read individual files (read_file / the files GET route) when they
// need bytes.
type FileMeta struct {
	Path       string    `json:"path"`
	Size       int64     `json:"size"`
	ModifiedAt time.Time `json:"modified_at"`
}

// Files walks canvas id's directory and returns every regular file within it
// as a FileMeta, sorted by path. Paths are canvas-relative and always
// slash-separated. Only regular files are reported: directories, symlinks,
// and other irregular entries are skipped -- the same "regular files only"
// stance push extraction and the file GET/PUT routes take, so a listing never
// exposes a symlink as if it were content. A missing canvas directory is an
// error (the caller distinguishes it from an empty canvas); an empty canvas
// is an empty slice.
func Files(canvasesDir, id string) ([]FileMeta, error) {
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	root := Dir(canvasesDir, id)
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("canvas %s: no such directory", id)
	}

	// The canvas directory itself may be a symlink, which WalkDir won't enter.
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("listing files for canvas %s: %w", id, err)
	}
	var out []FileMeta
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// Only regular files carry content worth listing; skip the root and
		// nested directories, and skip symlinks/devices/etc. outright.
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, FileMeta{
			Path:       filepath.ToSlash(rel),
			Size:       info.Size(),
			ModifiedAt: info.ModTime(),
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing files for canvas %s: %w", id, err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// CopyMeta duplicates canvas from's external metadata onto canvas to. It
// copies the raw metadata FILE verbatim, so every field recorded in it is
// carried onto to: authored title/description/icon, and `owner` and `grants`
// along with them (subjects included: the copy's owner is from's owner) --
// except `previous_owner` and `previous_owner_subject`, which are from's own
// history (an ownership move that happened to from, not to to) and are cleared
// on the copy. A derived default icon stays derived from to's own id
// rather than being baked in from the source (Get would otherwise return the
// source's derived icon, the wrong default for a differently-named canvas). If
// from has no metadata file, any existing metadata for to is removed, so an
// overwrite-copy never leaves the previous canvas's metadata behind.
func CopyMeta(metaDir, from, to string) error {
	if err := ValidateID(from); err != nil {
		return err
	}
	if err := ValidateID(to); err != nil {
		return err
	}
	if err := errors.Join(CheckReserved(metaDir, from), CheckReserved(metaDir, to)); err != nil {
		return err
	}
	data, err := os.ReadFile(metaPath(metaDir, from))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Source carries no explicit metadata: clear the target's for
			// parity (matters on an overwrite copy).
			if rmErr := os.Remove(metaPath(metaDir, to)); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return fmt.Errorf("clearing canvas metadata %s: %w", to, rmErr)
			}
			return nil
		}
		return fmt.Errorf("reading canvas metadata %s: %w", from, err)
	}
	// Only a source that records a previous owner or a deleting mark (the
	// source's own state, never carried) is rewritten; every other source (an
	// unparseable one included) is still copied byte for byte.
	var m meta
	if json.Unmarshal(data, &m) == nil && (m.PreviousOwner != "" || m.PreviousOwnerSubject != "" || m.DeletingAt != nil) {
		m.PreviousOwner, m.PreviousOwnerSubject, m.DeletingAt = "", "", nil
		if data, err = json.Marshal(m); err != nil {
			return fmt.Errorf("encoding canvas metadata %s: %w", to, err)
		}
	}
	return writeMetaFile(metaDir, to, data)
}

// CopyMetaKeepOwner is CopyMeta for an overwrite that must not transfer the
// target: canvas from's metadata is carried onto to exactly as CopyMeta
// carries it, except that to's owner is set to owner -- label and subject, so
// a copy across owners never carries from's owner subject -- and to keeps its
// own previous owner and labels, including when its directory is stranded.
// It is one atomic write under to's metadata lock, so to is never recorded
// with from's owner, and a failure leaves to's previous metadata in place. A
// source metadata file that exists but cannot be parsed is an error rather
// than a silent reset to defaults, and so is target metadata that exists but
// cannot be read (it is left as it is).
//
// When keepTargetGrants is non-nil and reports true for from's recorded owner
// (the hub passes "the source's owner is not the target's": an admin copying
// one person's canvas over another's), to keeps its OWN grants instead of
// from's. A grant
// is a sharing decision its canvas's owner made: from's share links are bearer
// read credentials from's owner handed out, and from's user, group and
// everyone grants name who from's owner chose to show their canvas to. None of
// them may start reading a canvas someone else owns. The target owner's own
// grants, links included, are theirs to keep.
func CopyMetaKeepOwner(metaDir, from, to string, owner Ref, keepTargetGrants func(sourceOwner Ref) bool) error {
	if err := ValidateID(from); err != nil {
		return err
	}
	if err := ValidateID(to); err != nil {
		return err
	}
	if err := errors.Join(CheckReserved(metaDir, from), CheckReserved(metaDir, to)); err != nil {
		return err
	}
	var m meta
	data, err := os.ReadFile(metaPath(metaDir, from))
	switch {
	case err == nil:
		if m, err = decodeMeta(data); err != nil {
			return fmt.Errorf("parsing canvas metadata %s: %w", from, err)
		}
	case errors.Is(err, os.ErrNotExist):
		// Source carries no metadata; keep the target's own fields below.
	default:
		return fmt.Errorf("reading canvas metadata %s: %w", from, err)
	}
	defer metaLocks.Lock(to)()
	cur, err := readMetaStrict(metaDir, to)
	if err != nil {
		return err
	}
	if keepTargetGrants != nil && keepTargetGrants(m.owner()) {
		m.Grants = cur.Grants
	}
	m.setOwner(owner)
	m.PreviousOwner, m.PreviousOwnerSubject = cur.PreviousOwner, cur.PreviousOwnerSubject
	m.Labels = cur.Labels
	m.DeletingAt = nil
	return writeMeta(metaDir, to, m)
}

// Subjects is the subject-bearing part of a canvas's metadata, as
// UpdateSubjects hands it to its edit function: the owner, the previous owner
// and the grants (only a user grant's TargetSubject is a subject field).
type Subjects struct {
	Owner         Ref
	PreviousOwner Ref
	Grants        []Grant
}

// UpdateSubjects changes only the subject fields of canvas id's metadata: the
// identity migration's write. Under id's metadata lock it reads the metadata
// strictly (unreadable metadata is an error wrapping ErrMetaUnreadable and is
// left as it is), hands edit a copy, and -- when edit reports a change --
// writes back owner_subject, previous_owner_subject and each grant's
// target_subject from that copy and nothing else: labels, grants added or
// removed, and every other field are kept exactly as read, whatever edit did
// to them. A canvas with no metadata file records nobody, so edit is not
// called. Metadata carrying a field this version does not model (written by a
// newer scrim, or by hand) is an error wrapping ErrMetaUnknownFields and is
// left as it is, edit not called: writing it back through meta would drop
// that field. It reports whether it wrote.
func UpdateSubjects(metaDir, id string, edit func(*Subjects) bool) (bool, error) {
	if err := ValidateID(id); err != nil {
		return false, err
	}
	defer metaLocks.Lock(id)()
	data, err := os.ReadFile(metaPath(metaDir, id)) //nolint:gosec // id is validated above
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("%w: reading %s: %w", ErrMetaUnreadable, id, err)
	}
	m, err := decodeMeta(data)
	if err != nil {
		return false, fmt.Errorf("%w: parsing %s: %w", ErrMetaUnreadable, id, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&meta{}); err != nil {
		return false, fmt.Errorf("%w: %s: %w", ErrMetaUnknownFields, id, err)
	}
	sub := Subjects{
		Owner:         m.owner(),
		PreviousOwner: Ref{Subject: m.PreviousOwnerSubject, Address: m.PreviousOwner},
		Grants:        append([]Grant(nil), m.Grants...),
	}
	if !edit(&sub) {
		return false, nil
	}
	m.OwnerSubject = sub.Owner.Subject
	m.PreviousOwnerSubject = sub.PreviousOwner.Subject
	if len(sub.Grants) == len(m.Grants) {
		for i := range m.Grants {
			m.Grants[i].TargetSubject = sub.Grants[i].TargetSubject
		}
	}
	return true, writeMeta(metaDir, id, m)
}

type meta struct {
	Title       string   `json:"title,omitempty"`
	Description string   `json:"description,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	// Icon is only populated here when explicitly given (e.g. `scrim add
	// --icon`); an empty Icon means Info.Icon falls back to DefaultIcon(id).
	Icon string `json:"icon,omitempty"`
	// Owner is the owning principal's label (email; "admin" for
	// bootstrap/legacy).
	Owner string `json:"owner,omitempty"`
	// OwnerSubject is the hub account `sub` Owner was resolved to when it was
	// recorded; empty when none was (see Ref).
	OwnerSubject string `json:"owner_subject,omitempty"`
	// PreviousOwner is the owner SetOwnerIf last replaced: provenance for an
	// admin transfer or the operator migration. Nothing enforces on it.
	PreviousOwner string `json:"previous_owner,omitempty"`
	// PreviousOwnerSubject is PreviousOwner's account subject, when recorded.
	PreviousOwnerSubject string `json:"previous_owner_subject,omitempty"`
	// Grants is the canvas's sharing list; empty means owner-only.
	Grants []Grant `json:"grants,omitempty"`
	// DeletingAt marks a canvas whose hub delete removed its files but not
	// yet everything else (MarkDeleting); absent on every other record.
	DeletingAt *time.Time `json:"deleting_at,omitempty"`
}

// grants applies defaults only as the grants leave the metadata layer. In
// particular, UpdateSubjects must round-trip a legacy file without adding fields.
func (m meta) grants() []Grant {
	for i := range m.Grants {
		m.Grants[i].Role = m.Grants[i].EffectiveRole()
	}
	return m.Grants
}

// owner returns m's owner as a Ref.
func (m meta) owner() Ref { return Ref{Subject: m.OwnerSubject, Address: m.Owner} }

// setOwner records r as m's owner, label and subject together. A subject with
// no label is not recorded: a subject only ever qualifies the label it was
// resolved from.
func (m *meta) setOwner(r Ref) {
	m.Owner, m.OwnerSubject = r.Address, r.Subject
	if r.Address == "" {
		m.OwnerSubject = ""
	}
}

// metaPath returns the external metadata file path for id under metaDir.
// Callers must validate id first -- this does no validation of its own.
func metaPath(metaDir, id string) string {
	return filepath.Join(metaDir, id+".json")
}

// writeMeta writes metadata atomically: it writes to a temp file in metaDir
// and renames it into place, mirroring state.Save's pattern, so a concurrent
// reader (readInfo, called from the dashboard/favicon/status handlers) can
// only ever observe the file fully written or not yet renamed -- never a
// partial write that fails to unmarshal and silently degrades to defaults.
func writeMeta(metaDir, id string, m meta) error {
	data, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("encoding canvas metadata: %w", err)
	}
	return writeMetaFile(metaDir, id, data)
}

// writeMetaFile replaces id's metadata file with data, atomically. Writing a new
// file each time also makes one an older build left readable by others private.
// Every metadata write ends here, so this is where a reserved id is refused
// (CheckReserved) for the callers that did not check sooner.
func writeMetaFile(metaDir, id string, data []byte) error {
	if err := CheckReserved(metaDir, id); err != nil {
		return err
	}
	if err := os.MkdirAll(metaDir, 0o755); err != nil { //nolint:gosec // metadata dir is user-owned working state, not sensitive
		return fmt.Errorf("creating metadata dir: %w", err)
	}
	// CreateTemp makes the file 0600, and it stays so: it names the owner and
	// everybody the canvas is shared with.
	tmp, err := os.CreateTemp(metaDir, "."+id+"-*.json.tmp")
	if err != nil {
		return fmt.Errorf("creating temp metadata file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }() // no-op once renamed; cleans up on any early return

	if _, err := tmp.Write(data); err != nil {
		tmp.Close() //nolint:errcheck // best-effort close on error path
		return fmt.Errorf("writing temp metadata file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp metadata file: %w", err)
	}
	if err := os.Rename(tmpPath, metaPath(metaDir, id)); err != nil {
		return fmt.Errorf("renaming metadata file into place: %w", err)
	}
	return nil
}

// readMetaStrict is readMeta for a decision that must not run on a failed
// read: a missing file is the zero meta, but one that exists and cannot be
// read or parsed is an error wrapping ErrMetaUnreadable.
func readMetaStrict(metaDir, id string) (meta, error) {
	data, err := os.ReadFile(metaPath(metaDir, id)) //nolint:gosec // id is validated by every exported entry point before it reaches here
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return meta{}, nil
		}
		return meta{}, fmt.Errorf("%w: reading %s: %w", ErrMetaUnreadable, id, err)
	}
	m, err := decodeMeta(data)
	if err != nil {
		return meta{}, fmt.Errorf("%w: parsing %s: %w", ErrMetaUnreadable, id, err)
	}
	return m, nil
}

// errMetaNull is decodeMeta's refusal of a JSON null.
var errMetaNull = errors.New("the document is null, not an object")

// decodeMeta parses a metadata file's bytes. A JSON null is an error:
// encoding/json takes it for "leave the value as it is", which would turn a
// damaged file into a record that names no owner. Scrim only writes objects.
func decodeMeta(data []byte) (meta, error) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return meta{}, errMetaNull
	}
	var m meta
	if err := json.Unmarshal(data, &m); err != nil {
		return meta{}, err
	}
	return m, nil
}

// readMeta reads canvas id's metadata, taking a missing, unreadable or corrupt
// file for the zero meta. Only Create (the local daemon's) and GetOwnerGrants
// use it.
func readMeta(metaDir, id string) meta {
	data, err := os.ReadFile(metaPath(metaDir, id)) //nolint:gosec // id is validated by every exported entry point before it reaches here
	if err != nil {
		return meta{}
	}
	var m meta
	if err := json.Unmarshal(data, &m); err != nil {
		return meta{}
	}
	return m
}

func readInfo(canvasesDir, metaDir, id string) Info {
	m, metaErr := readMetaStrict(metaDir, id) // the zero meta on error
	info := infoFrom(id, m)
	info.Dir = Dir(canvasesDir, id)
	info.ModTime = LastModified(info.Dir)
	info.MetaErr = metaErr
	return info
}

// infoFrom is the part of canvas id's Info that its record holds.
func infoFrom(id string, m meta) Info {
	return Info{
		ID:            id,
		Title:         m.Title,
		Description:   m.Description,
		Labels:        m.Labels,
		Icon:          cmp.Or(m.Icon, DefaultIcon(id)),
		Color:         DefaultColor(id),
		Owner:         m.owner(),
		PreviousOwner: Ref{Subject: m.PreviousOwnerSubject, Address: m.PreviousOwner},
		Grants:        m.grants(),
	}
}

// LastModified walks dir and returns the most recent modification time among
// its files, falling back to the directory's own mtime if the walk fails or
// the canvas is empty. It is the zero time for a directory that does not exist.
func LastModified(dir string) time.Time {
	latest := time.Time{}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // best-effort walk; skip unreadable entries
		}
		info, err := d.Info()
		if err != nil {
			return nil //nolint:nilerr // best-effort walk; skip unreadable entries
		}
		if info.ModTime().After(latest) {
			latest = info.ModTime()
		}
		return nil
	})
	if latest.IsZero() {
		if fi, err := os.Stat(dir); err == nil {
			latest = fi.ModTime()
		}
	}
	return latest
}
