package identity

import (
	"slices"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// accessTable is the whole policy as a person would read it: every caller
// (matrixCallers) against every action. Both kinds of hub answer alike; they
// differ only in how they know who somebody is.
const accessTable = `
caller               view read comment moderate edit list share delete store contribute manage
anonymous            -    -    -       -        -    -    -     -      -     -          -
link                 yes  -    -       -        -    -    -     -      -     -          -
wrong-link           -    -    -       -        -    -    -     -      -     -          -
stranger             -    -    -       -        -    -    -     -      -     -          -
stranger+link        yes  -    -       -        -    -    -     -      -     -          -
unproven-address     -    -    -       -        -    -    -     -      -     -          -
former-owner         -    -    -       -        -    -    -     -      -     -          -
legacy-viewer        yes  yes  -       -        -    yes  -     -      -     -          -
unknown-role         yes  yes  -       -        -    yes  -     -      -     -          -
viewer               yes  yes  -       -        -    yes  -     -      -     -          -
viewer+link          yes  yes  -       -        -    yes  -     -      -     -          -
viewer-group         yes  yes  -       -        -    yes  -     -      -     -          -
commenter            yes  yes  yes     -        -    yes  -     -      -     -          -
commenter-group      yes  yes  yes     -        -    yes  -     -      -     -          -
contributor          yes  yes  yes     -        -    yes  -     -      -     yes        -
contributor-group    yes  yes  yes     -        -    yes  -     -      -     yes        -
editor               yes  yes  yes     yes      yes  yes  -     -      -     yes        -
editor-group         yes  yes  yes     yes      yes  yes  -     -      -     yes        -
everyone-viewer      yes  yes  -       -        -    -    -     -      -     -          -
everyone-commenter   yes  yes  yes     -        -    -    -     -      -     -          -
everyone-contributor yes  yes  -       -        -    -    -     -      -     -          -
everyone-editor      yes  yes  yes     yes      yes  -    -     -      -     -          -
everyone-unproven    yes  yes  yes     yes      yes  -    -     -      -     -          -
everyone-anonymous   -    -    -       -        -    -    -     -      -     -          -
everyone-link        -    -    -       -        -    -    -     -      -     -          -
owner                yes  yes  yes     yes      yes  yes  yes   yes    yes   yes        yes
owner-unshared       yes  yes  yes     yes      yes  yes  yes   yes    yes   yes        yes
admin                yes  yes  yes     yes      yes  yes  yes   yes    yes   yes        yes
admin-unshared       yes  yes  yes     yes      yes  yes  yes   yes    yes   yes        yes
`

// actionNames are the table's columns. An action missing here fails
// TestAccessTable: name it, then write its answer in every row.
var actionNames = map[Action]string{
	View:           "view",
	ReadComments:   "read",
	Comment:        "comment",
	ManageComments: "moderate",
	Edit:           "edit",
	ListGrants:     "list",
	Share:          "share",
	Delete:         "delete",
	WriteShared:    "store",
	Contribute:     "contribute",
	Manage:         "manage",
}

// matrixCaller is one row: who asks, and what the canvas is shared with.
type matrixCaller struct {
	claims Claims
	grants []canvas.Grant
}

// matrixCallers are the callers of the tables, on a canvas alice owns and frank
// used to. person builds the claims a hub resolves for somebody signed in.
func matrixCallers(person func(name string, groups ...string) Claims) map[string]matrixCaller {
	named := []canvas.Grant{
		{Kind: canvas.GrantUser, Target: "legacy@example.com"}, // from before roles
		{Kind: canvas.GrantUser, Target: "odd@example.com", Role: "superuser"},
		{Kind: canvas.GrantUser, Target: "viewer@example.com", Role: canvas.RoleViewer},
		{Kind: canvas.GrantUser, Target: "commenter@example.com", Role: canvas.RoleCommenter},
		{Kind: canvas.GrantUser, Target: "contributor@example.com", Role: canvas.RoleContributor},
		{Kind: canvas.GrantUser, Target: "editor@example.com", Role: canvas.RoleEditor},
		{Kind: canvas.GrantGroup, Target: "viewers", Role: canvas.RoleViewer},
		{Kind: canvas.GrantGroup, Target: "commenters", Role: canvas.RoleCommenter},
		{Kind: canvas.GrantGroup, Target: "contributors", Role: canvas.RoleContributor},
		{Kind: canvas.GrantGroup, Target: "editors", Role: canvas.RoleEditor},
		// Stored metadata cannot promote a link.
		{Kind: canvas.GrantLink, LinkID: "abc123", LinkSecretHash: canvas.HashLinkSecret(linkSecret), Role: canvas.RoleContributor},
	}
	everyone := func(role string) []canvas.Grant { return []canvas.Grant{{Kind: canvas.GrantEveryone, Role: role}} }
	// Signed in with an address the hub never verified.
	unproven := Claims{Subject: "sub-x", Email: "editor@example.com", Account: "sub-x"}
	return map[string]matrixCaller{
		"anonymous":            {Claims{}, named},
		"link":                 {Claims{}.WithLink(linkSecret), named},
		"wrong-link":           {Claims{}.WithLink(otherLinkSecret), named},
		"stranger":             {person("stranger"), named},
		"stranger+link":        {person("stranger").WithLink(linkSecret), named},
		"unproven-address":     {unproven, named},
		"former-owner":         {person("frank"), named},
		"legacy-viewer":        {person("legacy"), named},
		"unknown-role":         {person("odd"), named},
		"viewer":               {person("viewer"), named},
		"viewer+link":          {person("viewer").WithLink(linkSecret), named},
		"viewer-group":         {person("vic", "viewers"), named},
		"commenter":            {person("commenter"), named},
		"commenter-group":      {person("cody", "commenters"), named},
		"contributor":          {person("contributor"), named},
		"contributor-group":    {person("chris", "contributors"), named},
		"editor":               {person("editor"), named},
		"editor-group":         {person("ellen", "editors"), named},
		"everyone-viewer":      {person("stranger"), everyone(canvas.RoleViewer)},
		"everyone-commenter":   {person("stranger"), everyone(canvas.RoleCommenter)},
		"everyone-contributor": {person("stranger"), everyone(canvas.RoleContributor)},
		"everyone-editor":      {person("stranger"), everyone(canvas.RoleEditor)},
		"everyone-unproven":    {unproven, everyone(canvas.RoleEditor)},
		"everyone-anonymous":   {Claims{}, everyone(canvas.RoleEditor)},
		"everyone-link":        {Claims{}.WithLink(linkSecret), everyone(canvas.RoleEditor)},
		"owner":                {person("alice"), named},
		"owner-unshared":       {person("alice"), nil},
		"admin":                {Claims{Admin: true}, named},
		"admin-unshared":       {Claims{Admin: true}, nil},
	}
}

// TestAccessTable asks every caller for every action, on both kinds of hub.
func TestAccessTable(t *testing.T) {
	for _, hub := range []struct {
		name   string
		owner  canvas.Ref
		person func(name string, groups ...string) Claims
	}{
		{
			name:  "Accounts",
			owner: canvas.Ref{Subject: "sub-alice", Address: "alice@example.com"},
			person: func(name string, groups ...string) Claims {
				email := name + "@example.com"
				return Claims{Subject: "sub-" + name, Email: email, Account: "sub-" + name, Addresses: []string{email}, Groups: groups}
			},
		},
		{
			// No accounts here: the email string is the person.
			name:  "Open",
			owner: canvas.Ref{Address: "alice@example.com"},
			person: func(name string, groups ...string) Claims {
				return Claims{Subject: "sub-" + name, Email: name + "@example.com", EmailMatch: true, Groups: groups}
			},
		},
	} {
		t.Run(hub.name, func(t *testing.T) {
			var columns []string
			for a := Action(1); a < actionCount; a++ {
				if actionNames[a] == "" {
					t.Fatalf("action %d has no expected answers: add it to actionNames and to every row", a)
				}
				columns = append(columns, actionNames[a])
			}
			lines := strings.Split(strings.TrimSpace(accessTable), "\n")
			if header := strings.Fields(lines[0])[1:]; !slices.Equal(header, columns) {
				t.Fatalf("columns = %v, want every action in order: %v", header, columns)
			}
			callers := matrixCallers(hub.person)
			for _, line := range lines[1:] {
				cells := strings.Fields(line)
				caller, ok := callers[cells[0]]
				if !ok || len(cells) != len(columns)+1 {
					t.Fatalf("bad row %q: unknown, repeated, or not %d cells", cells[0], len(columns))
				}
				delete(callers, cells[0])
				for i, cell := range cells[1:] {
					if cell != "yes" && cell != "-" {
						t.Fatalf("%s: cell %q is neither yes nor -", cells[0], cell)
					}
					if got := caller.claims.Can(Action(i+1), hub.owner, caller.grants); got != (cell == "yes") {
						t.Errorf("%s may %s = %v, want %s", cells[0], columns[i], got, cell)
					}
				}
			}
			for name := range callers {
				t.Errorf("caller %q has no row", name)
			}
		})
	}
}

func TestContributeWithOverlappingGrants(t *testing.T) {
	owner := canvas.Ref{Address: "alice@example.com"}
	signedIn := Claims{Email: "bob@example.com", EmailMatch: true, Groups: []string{"team"}}
	group := canvas.Grant{Kind: canvas.GrantGroup, Target: "team", Role: canvas.RoleContributor}
	user := canvas.Grant{Kind: canvas.GrantUser, Target: signedIn.Email, Role: canvas.RoleCommenter}
	everyone := canvas.Grant{Kind: canvas.GrantEveryone, Role: canvas.RoleEditor}
	if !signedIn.Can(Contribute, owner, []canvas.Grant{everyone, user, group}) {
		t.Error("everyone Editor masks the matching named Contributor")
	}
	if signedIn.Can(Contribute, owner, []canvas.Grant{everyone, user}) {
		t.Error("a named Commenter combined with everyone Editor allowed contribution")
	}
	grants := []canvas.Grant{group, user}
	if got := signedIn.Role(owner, grants).Label(); got != canvas.RoleContributor {
		t.Errorf("highest role = %q, want contributor", got)
	}
	if signedIn.Can(Edit, owner, grants) {
		t.Error("retaining only named Contributor and Commenter allowed edits")
	}
	if (Claims{Groups: []string{"team"}}).Can(Contribute, owner, grants) {
		t.Error("group membership without a signed-in principal allowed contribution")
	}
}

// TestCanFailsClosed: an action nobody defined, or one with no rule, is refused
// to everyone, the admin token included.
func TestCanFailsClosed(t *testing.T) {
	admin := Claims{Admin: true}
	for _, a := range []Action{-1, 0, actionCount, actionCount + 1} {
		if admin.Can(a, canvas.Ref{}, nil) {
			t.Errorf("undefined action %d was allowed", a)
		}
	}
	saved := rules[View]
	defer func() { rules[View] = saved }()
	rules[View] = rule{}
	if admin.Can(View, canvas.Ref{}, nil) {
		t.Error("an action without a rule was allowed")
	}
}
