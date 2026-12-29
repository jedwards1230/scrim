package apiclient

import (
	"sort"
	"strings"
)

// AdminOwner is the owner id a hub stamps on a canvas created with its admin
// push token (and on legacy canvases predating ownership). It is a
// pseudo-principal: no person can sign in as it.
const AdminOwner = "admin"

// Visibility summarizes who can see a hub canvas, so the client that just
// created or pushed one can tell its human where it landed. It is descriptive
// only -- the hub's authorization decisions never read it -- and additive on
// every response that carries it.
type Visibility struct {
	// Enforced is true when the hub has OIDC sign-in configured, which is what
	// makes canvases private to their owner and grantees. With it false, every
	// canvas is visible to anyone who passes the hub's network/read-token gate.
	Enforced bool `json:"enforced"`
	// OwnerOnly is true when the canvas carries no sharing grants at all.
	OwnerOnly bool `json:"owner_only"`
	// GrantKinds lists the distinct grant kinds present (user, group,
	// everyone, link), sorted; omitted when there are none.
	GrantKinds []string `json:"grant_kinds,omitempty"`
	// AdminOwned is true when the owner is the hub admin token's
	// pseudo-principal, which no person can sign in as.
	AdminOwned bool `json:"admin_owned"`
	// Summary is a one-line, human-readable "who can see this".
	Summary string `json:"summary"`
}

// NewVisibility builds the Visibility for a canvas with the given owner and
// grants on a hub whose visibility is (enforced) or is not enforced. An empty
// owner is a legacy canvas and reads as admin-owned, matching the hub's own
// enforcement normalization.
func NewVisibility(enforced bool, owner string, grants []CanvasGrant) Visibility {
	if owner == "" {
		owner = AdminOwner
	}
	v := Visibility{
		Enforced:   enforced,
		OwnerOnly:  len(grants) == 0,
		AdminOwned: owner == AdminOwner,
	}
	seen := map[string]bool{}
	for _, g := range grants {
		if g.Kind != "" && !seen[g.Kind] {
			seen[g.Kind] = true
			v.GrantKinds = append(v.GrantKinds, g.Kind)
		}
	}
	sort.Strings(v.GrantKinds)
	v.Summary = describeVisibility(enforced, owner, grants)
	return v
}

// HiddenVisibility is the Visibility given to a caller who may see the canvas
// but not who else can. It says only whether the hub enforces visibility.
func HiddenVisibility(enforced bool) Visibility {
	v := Visibility{Enforced: enforced, Summary: "you; this account may not see who else"}
	if !enforced {
		v.Summary = describeVisibility(false, "", nil)
	}
	return v
}

// Unreachable reports whether no signed-in person can see the canvas: an
// admin-owned canvas, on a hub that enforces visibility, shared with nobody.
// That is the case worth warning about -- every step "succeeded", and the
// human it was made for gets a 404.
func (v Visibility) Unreachable() bool {
	return v.Enforced && v.AdminOwned && v.OwnerOnly
}

// AdminOwnedWarning is the plain-words warning for an Unreachable canvas.
// hubBase is the hub's browser-facing base URL, used to point at its
// Devices & access page; an empty base yields a relative "/tokens".
func AdminOwnedWarning(hubBase string) string {
	tokens := strings.TrimRight(hubBase, "/") + "/tokens"
	return "owned by the hub admin token: no signed-in person can see this canvas, " +
		"including whoever it was made for. The hub operator can move it to that person " +
		"(a transfer, or the operator migration), or share it (share_canvas). New canvases " +
		"need a device token: run `scrim login`, or use one from " + tokens + "."
}

// describeVisibility renders Visibility.Summary.
func describeVisibility(enforced bool, owner string, grants []CanvasGrant) string {
	if !enforced {
		return "anyone allowed to browse this hub (it has no sign-in, so canvases are not private)"
	}
	var who []string
	if owner != AdminOwner {
		who = append(who, owner)
	}
	var everyone, link bool
	for _, g := range grants {
		switch g.Kind {
		case "user":
			if g.Target != "" && g.Target != owner {
				who = append(who, g.Target)
			}
		case "group":
			if g.Target != "" {
				who = append(who, "group "+g.Target)
			}
		case "everyone":
			everyone = true
		case "link":
			link = true
		}
	}
	if everyone {
		who = append(who, "any signed-in user")
	}
	if link {
		who = append(who, "anyone with a share link")
	}
	switch len(who) {
	case 0:
		return "no signed-in person (owned by the hub admin token and not shared)"
	case 1:
		if owner != AdminOwner && len(grants) == 0 {
			return "only " + who[0]
		}
		return who[0]
	default:
		return strings.Join(who[:len(who)-1], ", ") + " and " + who[len(who)-1]
	}
}
