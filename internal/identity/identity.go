// Package identity holds the hub's request-time authorization primitives: the
// Claims a request carries (resolved once by the hub gate from an OIDC session,
// an admin push token, a user token, or a gateway-forwarded actor) and the pure
// CanView/CanWrite functions that decide, from those claims plus a canvas's
// stored owner+grants, whether the request may see or mutate the canvas.
//
// Enforcement is deliberately claims-only: CanView/CanWrite read the request's
// claims and the canvas's stored metadata and nothing else -- they never call
// out to the IdP or any registry, so access decisions are unchanged with the
// identity provider unreachable.
package identity

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// Claims is the authenticated identity resolved for a request. Its zero value
// is the anonymous principal (no subject, no email, not admin) -- a caller who
// presented no valid credential.
type Claims struct {
	// Subject is the IdP `sub` for a browser session, or the actor id a
	// forwarded-identity request re-emits as X-Scrim-Actor-Id. May be empty.
	Subject string
	// Email is the principal id used for ownership and user/everyone grants.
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
	// pinned to an account, and an attestor-forwarded actor whose id is an
	// account. Empty otherwise.
	Account string
	// Addresses are Account's bound email addresses (normalized, see
	// account.NormalizeEmail): the addresses a verified sign-in proved it holds.
	Addresses []string
	// EmailMatch is true only on an Open hub, which has no accounts, for a
	// credential that names a person: there the email string is the identity.
	EmailMatch bool
	// Account, Addresses and EmailMatch are recorded for the move of
	// enforcement onto the account (#208); no decision reads them yet.
}

// adminOwner is the label the admin push token's canvases are recorded with
// (and what an empty, legacy owner is treated as).
const adminOwner = "admin"

// Is reports whether the principal r names is c. Today it decides on the
// label alone, exactly as ownership and user grants always have: r's address
// equals c's email, and the "admin" label is also the admin push token. r's
// Subject and c's account fields are not consulted yet (#208 moves the match
// onto the account).
func (c Claims) Is(r canvas.Ref) bool {
	if c.Admin && r.Address == adminOwner {
		return true
	}
	return r.Address != "" && r.Address == c.Email
}

// Authenticated reports whether the claims identify any principal at all --
// admin, a session/token subject, or an email. An anonymous caller (zero
// Claims) is not authenticated; it can still view a canvas only by presenting a
// valid share-link secret.
func (c Claims) Authenticated() bool {
	return c.Admin || c.Email != "" || c.Subject != ""
}

// CanView reports whether claims may view a canvas with the given owner and
// grants (an empty owner is no owner; callers pass "admin" for a legacy one). presentedLinkSecret is the raw secret from a share-link URL (?k=…),
// or "" when none was presented.
//
// Rules, in order: admin sees everything; the owner sees their own canvas; then
// each grant is consulted -- everyone (any authenticated caller), user (email
// match), group (group membership), link (the presented secret hashes to the
// grant's stored hash, compared in constant time). An anonymous caller (empty
// email, no matching link) can view only via a valid link secret.
func CanView(owner canvas.Ref, grants []canvas.Grant, c Claims, presentedLinkSecret string) bool {
	if c.Admin {
		return true
	}
	if c.Is(owner) {
		return true
	}
	for _, g := range grants {
		switch g.Kind {
		case canvas.GrantEveryone:
			// Any authenticated principal. A link secret alone does not make a
			// caller "authenticated" for an everyone grant -- that would let one
			// canvas's link leak every everyone-shared canvas.
			if c.Email != "" || c.Subject != "" {
				return true
			}
		case canvas.GrantUser:
			if c.Is(canvas.Ref{Subject: g.TargetSubject, Address: g.Target}) {
				return true
			}
		case canvas.GrantGroup:
			if g.Target != "" && containsString(c.Groups, g.Target) {
				return true
			}
		case canvas.GrantLink:
			// A link grant is addressed by its id everywhere else -- the shell
			// binds a frame to it, storage records it, deletion names it -- so
			// one without an id opens nothing here either; otherwise the shell
			// would admit a viewer whose frame then refuses them.
			if g.LinkID != "" && presentedLinkSecret != "" && linkSecretMatches(presentedLinkSecret, g.LinkSecretHash) {
				return true
			}
		}
	}
	return false
}

// CanWrite reports whether claims may mutate a canvas with the given owner.
// Grants give view access only, so only admin and the owner may write. (A
// canvas changes owner only through the hub operator's transfer or migration,
// never through a grant.)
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

func containsString(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}
