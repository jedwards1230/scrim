// Package identity holds the hub's request-time authorization primitives: the
// Claims a request carries (resolved once by the hub gate from an OIDC session,
// an admin push token, a user token, or a forwarded actor) and Claims.Can, the
// one decision of what those claims may do to a canvas, given its stored owner
// and grants.
//
// Enforcement is deliberately claims-only: Can reads the request's claims and
// the canvas's stored metadata and nothing else -- it never calls out to the
// IdP or any registry, so access decisions are unchanged with the identity
// provider unreachable.
package identity

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"slices"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
)

// Claims is the authenticated identity resolved for a request. Its zero value
// is the anonymous principal (no subject, no email, not admin) -- a caller who
// presented no valid credential.
type Claims struct {
	// Subject is the IdP `sub` for a browser session, or the actor id a
	// forwarded request carries in X-Scrim-Actor-Id. May be empty.
	Subject string
	// Email is the address the credential asserts. On an Open hub it is the
	// principal id ownership and user grants match (EmailMatch); on an Accounts
	// hub it is a display label only, and Account decides.
	Email string
	// Name is a display name, best-effort, for UI only -- never consulted by
	// Can.
	Name string
	// Groups are the principal's group memberships, matched against group grants.
	Groups []string
	// Admin is true ONLY for the global push token (the machine/bootstrap
	// credential); it is a visibility superuser and may write any canvas.
	Admin bool

	// Account is the `sub` of the hub account the credential acts as: set on
	// an Accounts hub, from the account store, for a browser session, a device
	// (the account it was minted from or pinned to, else the one its address
	// is bound to) and an attestor-forwarded actor whose id is an account.
	// Empty otherwise. On an Accounts hub it is the whole identity Is matches.
	Account string
	// Addresses are Account's bound email addresses (normalized, see
	// account.NormalizeEmail): the addresses a verified sign-in proved it
	// holds. An owner or user-grant target that records no subject matches
	// Account through these, never through Email.
	Addresses []string
	// EmailMatch is true only on an Open hub, which has no accounts, for a
	// credential that names a person: there the email string is the identity,
	// compared exactly. Everywhere else (an Accounts hub, and the zero value)
	// Is decides on Account.
	EmailMatch bool

	// link is the raw secret of a presented share link (WithLink). It names
	// nobody: only a rule that counts link grants looks at it. Ask Can and drop
	// the value; stored claims never carry one.
	link string
}

// adminOwner is the label the admin push token's canvases are recorded with
// (and what an empty, legacy owner is treated as).
const adminOwner = "admin"

// Is reports whether the principal r names is c.
//
// The admin label names the admin push token. On an Open hub it also names the
// devices that token minted without an owner: they are recorded with the label
// as their email and act as the admin's own. Nothing else there can carry that
// email, since a forwarded actor naming it is refused.
//
// On an Open hub (EmailMatch) the decision is the email string, compared
// exactly: r's address equals c's email.
//
// Everywhere else it is the account (#208). A credential with no account is
// nobody. A Ref that records a subject is c exactly when that subject is c's
// account; one that records none is an address reference, c when the address
// is one of the account's verified, bound addresses (normalized). The email the
// credential asserts is never compared, and the admin label never matches
// through an address, whatever the account record holds.
func (c Claims) Is(r canvas.Ref) bool {
	if c.Admin && r.Address == adminOwner {
		return true
	}
	if c.EmailMatch {
		return r.Address != "" && r.Address == c.Email
	}
	if c.Account == "" || isAdminLabel(r.Address) {
		return false
	}
	if r.Subject != "" {
		return r.Subject == c.Account
	}
	addr := account.NormalizeEmail(r.Address)
	return addr != "" && slices.Contains(c.Addresses, addr)
}

// isAdminLabel reports whether address is the admin label in any spelling
// (trimmed, case-folded), so a near-miss spelling can't match through a bound
// address either.
func isAdminLabel(address string) bool {
	return account.NormalizeEmail(address) == adminOwner
}

// Authenticated reports whether the claims identify any principal at all --
// admin, a session/token subject, or an email. An anonymous caller (zero
// Claims) is not authenticated; it can still view a canvas only by presenting a
// valid share-link secret.
func (c Claims) Authenticated() bool {
	return c.Admin || c.Email != "" || c.Subject != ""
}

// WithLink returns c as the presenter of a share link: secret is the raw value
// from its URL (?k=...), or "" when none was presented. Leaving it out can only
// refuse more.
func (c Claims) WithLink(secret string) Claims {
	c.link = secret
	return c
}

// Role is what a principal is to one canvas. Higher roles include the lower.
type Role int

const (
	NoRole Role = iota
	Viewer
	Commenter
	Contributor
	Editor
	// Owner is the canvas's owner, and the admin push token on every canvas.
	// No grant gives it.
	Owner
)

// Label is the role's name in API responses and the UI, which know only the
// roles a grant can give: an owner reads as an Editor there, and "" is none.
func (r Role) Label() string {
	switch r {
	case Viewer:
		return canvas.RoleViewer
	case Commenter:
		return canvas.RoleCommenter
	case Contributor:
		return canvas.RoleContributor
	case Editor, Owner:
		return canvas.RoleEditor
	}
	return ""
}

// Action is something a caller may be allowed to do to a canvas. The zero
// value is no action, and is always refused.
type Action int

const (
	_ Action = iota
	// View opens the canvas: its page, files, version and history, its shared
	// storage, and the viewer's own.
	View
	// ReadComments reads the discussion. A share link is not enough.
	ReadComments
	// Comment posts, replies, and manages the caller's own comments.
	Comment
	// ManageComments resolves or deletes anyone's comments, assigns them to an
	// agent, and receives them as that agent.
	ManageComments
	// Edit changes the canvas's files and labels, takes and reverts to
	// snapshots, and sees the automatic ones, which name who wrote them.
	Edit
	// ListGrants reads who the canvas is shared with.
	ListGrants
	// Share adds and removes grants.
	Share
	// Delete deletes the canvas.
	Delete
	// WriteShared writes the canvas's shared key/value storage.
	WriteShared
	// Contribute writes shared canvas records and uploads, not canvas files.
	Contribute
	// Manage is every other write only an owner makes: duplicate the canvas,
	// copy over it, create its id again, clear its viewers' storage. A transfer
	// asks it too, behind the hub's own admin-only check.
	Manage

	actionCount
)

// rule is what an action needs: at least this role, from the owner or from one
// of these kinds of grant.
type rule struct {
	least Role
	via   []string
}

var (
	named    = []string{canvas.GrantUser, canvas.GrantGroup}
	signedIn = []string{canvas.GrantUser, canvas.GrantGroup, canvas.GrantEveryone}
	anyGrant = []string{canvas.GrantUser, canvas.GrantGroup, canvas.GrantEveryone, canvas.GrantLink}
)

// rules is the whole access policy. An action missing here is refused.
var rules = [actionCount]rule{
	View:           {Viewer, anyGrant},
	ReadComments:   {Viewer, signedIn},
	Comment:        {Commenter, signedIn},
	ManageComments: {Editor, signedIn},
	Edit:           {Editor, signedIn},
	// An everyone grant names nobody, so it doesn't show who else is named.
	ListGrants:  {Viewer, named},
	Share:       {Owner, nil},
	Delete:      {Owner, nil},
	WriteShared: {Owner, nil},
	Contribute:  {Contributor, named},
	Manage:      {Owner, nil},
}

// Can reports whether c may do a to a canvas with this owner and these grants.
// An empty owner is no owner; callers pass "admin" for a legacy one.
//
// The admin push token and the owner (Is) may do everything. Anyone else needs
// a grant that matches them and carries the role: a user grant when its target
// Is the caller (so a pending one, to an address bound to nobody, matches no
// one), a group grant by membership, an everyone grant for any authenticated
// caller, a link grant by its secret.
func (c Claims) Can(a Action, owner canvas.Ref, grants []canvas.Grant) bool {
	if a < 0 || a >= actionCount {
		return false
	}
	if a == Contribute && !c.Authenticated() {
		return false
	}
	need := rules[a]
	return need.least != NoRole && c.roleVia(need.via, owner, grants) >= need.least
}

// Role returns the caller's highest role on the canvas, not counting a share
// link. It is for display; Can makes the decisions.
func (c Claims) Role(owner canvas.Ref, grants []canvas.Grant) Role {
	return c.roleVia(signedIn, owner, grants)
}

func (c Claims) roleVia(kinds []string, owner canvas.Ref, grants []canvas.Grant) Role {
	if c.Admin || c.Is(owner) {
		return Owner
	}
	best := NoRole
	for _, g := range grants {
		if slices.Contains(kinds, g.Kind) && c.matches(g) {
			best = max(best, grantRole(g))
		}
	}
	return best
}

// matches reports whether g is a grant to c, whatever role it gives.
func (c Claims) matches(g canvas.Grant) bool {
	switch g.Kind {
	case canvas.GrantEveryone:
		return c.Authenticated()
	case canvas.GrantUser:
		return c.Is(canvas.Ref{Subject: g.TargetSubject, Address: g.Target})
	case canvas.GrantGroup:
		return g.Target != "" && slices.Contains(c.Groups, g.Target)
	case canvas.GrantLink:
		// A link needs a public id too: the frame binds to it and revocation
		// addresses it by id. Without one it opens nothing.
		return g.LinkID != "" && c.link != "" && linkSecretMatches(c.link, g.LinkSecretHash)
	}
	return false
}

// grantRole is the role g gives. A link gives Viewer whatever it stores, and
// so does a grant from before roles existed (canvas.Grant.EffectiveRole).
func grantRole(g canvas.Grant) Role {
	switch g.EffectiveRole() {
	case canvas.RoleEditor:
		return Editor
	case canvas.RoleContributor:
		return Contributor
	case canvas.RoleCommenter:
		return Commenter
	case canvas.RoleViewer:
		return Viewer
	}
	return NoRole
}

// linkSecretMatches reports whether sha256hex(presented) equals the stored hash,
// compared in constant time so a caller can't time-probe a valid link secret.
func linkSecretMatches(presented, storedHashHex string) bool {
	if storedHashHex == "" {
		return false
	}
	sum := sha256.Sum256([]byte(presented))
	presentedHex := hex.EncodeToString(sum[:])
	// Equal-length hex strings; ConstantTimeCompare is constant-time for equal
	// lengths and returns 0 immediately (still not secret-dependent) otherwise.
	return subtle.ConstantTimeCompare([]byte(presentedHex), []byte(storedHashHex)) == 1
}
