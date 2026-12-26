// Package identity holds the hub's request-time authorization primitives: the
// Claims a request carries (resolved once by the hub gate from an OIDC session,
// an admin push token, a user token, or a forwarded actor) and the pure
// CanView, Role and CanWrite functions that decide, from those claims plus a
// canvas's stored owner+grants, what the request may do.
//
// Enforcement is deliberately claims-only: these functions read the request's
// claims and the canvas's stored metadata and nothing else -- they never call
// out to the IdP or any registry, so access decisions are unchanged with the
// identity provider unreachable.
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
	// CanView/CanWrite.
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

// MatchesGrant reports whether the principal independently matches g. A link
// secret does not identify a principal or count as authentication.
func (c Claims) MatchesGrant(g canvas.Grant) bool {
	switch g.Kind {
	case canvas.GrantEveryone:
		return c.Authenticated()
	case canvas.GrantUser:
		return c.Is(canvas.Ref{Subject: g.TargetSubject, Address: g.Target})
	case canvas.GrantGroup:
		return g.Target != "" && slices.Contains(c.Groups, g.Target)
	}
	return false
}

// Role returns the highest role the principal has without a share link, or
// "" for none. The owner and admin have Editor privileges in addition to the
// separate governance rights checked by CanWrite.
func Role(owner canvas.Ref, grants []canvas.Grant, c Claims) string {
	if CanWrite(owner, c) {
		return canvas.RoleEditor
	}
	best := ""
	for _, g := range grants {
		if !c.MatchesGrant(g) {
			continue
		}
		switch g.EffectiveRole() {
		case canvas.RoleEditor:
			return canvas.RoleEditor
		case canvas.RoleCommenter:
			best = canvas.RoleCommenter
		case canvas.RoleViewer:
			if best == "" {
				best = canvas.RoleViewer
			}
		}
	}
	return best
}

// CanView reports whether claims may view a canvas with the given owner and
// grants (an empty owner is no owner; callers pass "admin" for a legacy one).
// presentedLinkSecret is the raw secret from a share-link URL (?k=…), or ""
// when none was presented.
//
// Rules, in order: admin sees everything; the owner (Is) sees their own canvas;
// then each grant is consulted -- everyone (any authenticated caller), user (its
// target Is the caller: the email on an Open hub, the account on an Accounts
// hub, so a pending grant to an address bound to nobody matches no one), group
// (group membership), link (the presented secret hashes to the
// grant's stored hash, compared in constant time). An anonymous caller (empty
// email, no matching link) can view only via a valid link secret.
func CanView(owner canvas.Ref, grants []canvas.Grant, c Claims, presentedLinkSecret string) bool {
	if CanWrite(owner, c) {
		return true
	}
	for _, g := range grants {
		if c.MatchesGrant(g) {
			return true
		}
		// A link needs a public id too: the frame binds to it and revocation
		// addresses it by id. Without one it opens nothing.
		if g.Kind == canvas.GrantLink && g.LinkID != "" && presentedLinkSecret != "" && linkSecretMatches(presentedLinkSecret, g.LinkSecretHash) {
			return true
		}
	}
	return false
}

// CanWrite checks owner/admin authority, including sharing and deleting the
// canvas. For content edits use Role instead: Editors need not be owners.
func CanWrite(owner canvas.Ref, c Claims) bool {
	return c.Admin || c.Is(owner)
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
