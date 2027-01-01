package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
)

const (
	ownerOnlySummary  = "Only you can see this until you share it."
	unreadableSummary = "Couldn't check who can see this, so it may be shared. Close this and try again."
)

// shareOp is one step in the dialog; see testdata/share_dialog.js. Delay (ms)
// and Lose (the hub handles the request, its answer never arrives) apply to
// the step's first request.
type shareOp struct {
	Open   string `json:"open,omitempty"`   // click this canvas's Share button
	Kind   string `json:"kind,omitempty"`   // pick a grant kind
	Role   string `json:"role,omitempty"`   // pick a role when adding or changing a grant
	Change string `json:"change,omitempty"` // change the row with this label
	Add    bool   `json:"add,omitempty"`    // click Add, with Target typed in
	Target string `json:"target,omitempty"`
	Revoke string `json:"revoke,omitempty"` // click Revoke on the row with this label
	Delay  int    `json:"delay,omitempty"`
	Lose   bool   `json:"lose,omitempty"`
	NoWait bool   `json:"nowait,omitempty"` // go on without waiting for answers
}

// shareState is what the dialog shows after a step.
type shareState struct {
	Summary          string   `json:"summary"`
	Busy             bool     `json:"busy"`
	Error            string   `json:"error"`
	Rows             []string `json:"rows"`
	Roles            []string `json:"roles"`
	RoleDisabled     bool     `json:"role_disabled"`
	OfferContributor bool     `json:"offer_contributor"`
	ContributorRows  []string `json:"contributor_rows"`
	Help             []string `json:"help"`
	TargetHidden     bool     `json:"target_hidden"`
	Link             string   `json:"link"`
}

// requireNode returns the node binary the page-script tests run on, skipping
// the test without one, except in CI.
func requireNode(t *testing.T) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		const why = "node is not installed, so the page's script can't be run"
		if os.Getenv("CI") != "" {
			t.Fatalf("%s -- CI must run it, or nothing checks what it does", why)
		}
		fmt.Fprintf(os.Stderr, "WARNING: skipping %s: %s\n", t.Name(), why)
		t.Skip(why)
	}
	return node
}

// runShareDialog runs page's own share script in Node against s, as the person
// (or admin) auth names, and returns the dialog's state after each op.
func runShareDialog(t *testing.T, s *Server, page string, auth http.Header, ops ...shareOp) []shareState {
	t.Helper()
	node := requireNode(t)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	headers := map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin"}
	for k := range auth {
		headers[k] = auth.Get(k)
	}
	in, err := json.Marshal(map[string]any{"base": ts.URL, "headers": headers, "page": page, "ops": ops})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "testdata/share_dialog.js") // #nosec G204 -- a fixed script; node comes from PATH
	cmd.Stdin = bytes.NewReader(in)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("share_dialog.js: %v\n%s", err, stderr.String())
	}
	var states []shareState
	if err := json.Unmarshal(out, &states); err != nil {
		t.Fatalf("share_dialog.js output: %v\n%s", err, out)
	}
	return states
}

func cookieHeader(c *http.Cookie) http.Header {
	return http.Header{"Cookie": {c.Name + "=" + c.Value}}
}

// adminPage fetches path as the bare admin push token, the one viewer that is
// offered Share on a canvas it does not own.
func adminPage(t *testing.T, s *Server, path string) (string, http.Header) {
	t.Helper()
	auth := http.Header{"Authorization": {"Bearer test-push-token"}}
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header = auth.Clone()
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s (admin) = %d, want 200", path, rec.Code)
	}
	return rec.Body.String(), auth
}

// TestShareDialogSummary pins the line that says who can see the canvas, for
// each set of grants, on both pages that carry the dialog.
func TestShareDialogSummary(t *testing.T) {
	user := func(a string) canvas.Grant { return canvas.Grant{Kind: canvas.GrantUser, Target: a} }
	group := func(g string) canvas.Grant { return canvas.Grant{Kind: canvas.GrantGroup, Target: g} }
	link := func(id string) canvas.Grant {
		return canvas.Grant{Kind: canvas.GrantLink, LinkID: id, LinkSecretHash: "x"}
	}
	everyone := canvas.Grant{Kind: canvas.GrantEveryone}

	for _, tc := range []struct {
		name   string
		grants []canvas.Grant
		want   string
		rows   []string
	}{
		{"no grants", nil, ownerOnlySummary, nil},
		{"one person", []canvas.Grant{user("bob@example.com")}, "Shared with 1 person.",
			[]string{"bob@example.com (no access until they sign in)"}},
		{"people and a link", []canvas.Grant{user("bob@example.com"), user("carol@example.com"), link("l1")},
			"Shared with 2 people and anyone with the link.", nil},
		{"person, groups, links", []canvas.Grant{user("bob@example.com"), group("eng"), group("ops"), link("l1"), link("l2")},
			"Shared with 1 person, 2 groups and anyone with one of 2 links.", nil},
		{"group", []canvas.Grant{group("eng")}, "Shared with 1 group.", []string{"Group: eng"}},
		{"everyone", []canvas.Grant{everyone}, "Shared with everyone who can sign in to this hub.", []string{"Everyone signed in"}},
		{"everyone, person and link", []canvas.Grant{everyone, user("bob@example.com"), link("l1")},
			"Shared with everyone who can sign in to this hub and anyone with the link.", nil},
		{"link", []canvas.Grant{link("l1")}, "Shared with anyone with the link.", []string{"Anyone with the link"}},
		{"unknown kind", []canvas.Grant{{Kind: "future", Target: "x"}}, "Shared with others listed below.", []string{"future: x"}},
		{"markup in a target", []canvas.Grant{group("<img src=x onerror=alert(1)>")}, "Shared with 1 group.",
			[]string{"Group: <img src=x onerror=alert(1)>"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, auth, idp := newOIDCHub(t)
			ownedCanvas(t, s, "alices", "alice@example.com")
			for _, g := range tc.grants {
				if err := canvas.AddGrant(s.metaDir, "alices", g); err != nil {
					t.Fatal(err)
				}
			}
			alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
			gallery, _ := getIndexHTML(t, s, alice)
			shell, _ := shellGET(t, s, "alices", alice)
			for name, page := range map[string]string{"gallery": gallery, "shell": shell} {
				got := runShareDialog(t, s, page, cookieHeader(alice), shareOp{Open: "alices"})[0]
				if got.Summary != tc.want || got.Busy || got.Error != "" {
					t.Errorf("%s: summary = %+v, want %q", name, got, tc.want)
				}
				if tc.rows != nil && !slices.Equal(got.Rows, tc.rows) {
					t.Errorf("%s: rows = %q, want %q", name, got.Rows, tc.rows)
				}
			}
		})
	}
}

// TestShareDialogSummaryFollowsChanges: adding and revoking rewrite the summary
// in place, and so does a change whose answer was lost after it landed.
func TestShareDialogSummaryFollowsChanges(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	page, _ := shellGET(t, s, "alices", alice)

	got := runShareDialog(t, s, page, cookieHeader(alice),
		shareOp{Open: "alices"},
		shareOp{Kind: "group", Add: true, Target: "eng"},
		shareOp{Kind: "link", Add: true},
		shareOp{Revoke: "Group: eng"},
		shareOp{Revoke: "Anyone with the link"},
		shareOp{Kind: "user", Add: true},
		shareOp{Kind: "everyone", Add: true, Lose: true},
		shareOp{Revoke: "Everyone signed in", Lose: true},
	)
	for i, want := range []string{
		ownerOnlySummary,
		"Shared with 1 group.",
		"Shared with 1 group and anyone with the link.",
		"Shared with anyone with the link.",
		ownerOnlySummary,
		ownerOnlySummary, // nothing typed: refused in the dialog
		"Shared with everyone who can sign in to this hub.",
		ownerOnlySummary,
	} {
		if got[i].Summary != want {
			t.Errorf("step %d: summary = %q, want %q", i, got[i].Summary, want)
		}
	}
	if !strings.HasPrefix(got[2].Link, "https://hub.test/c/alices/?k=") {
		t.Errorf("new link = %q", got[2].Link)
	}
	if got[3].Link == "" || got[4].Link != "" {
		t.Errorf("link on offer after revoking the group, then the link = %q, %q; want it gone only once revoked", got[3].Link, got[4].Link)
	}
	for i, want := range map[int]bool{4: false, 5: true, 6: true, 7: true} {
		if (got[i].Error != "") != want {
			t.Errorf("step %d: error = %q, want one: %v", i, got[i].Error, want)
		}
	}
}

// A group and the everyone grant can share the exact same reference. The
// dialog must change and revoke just the grant whose control was used.
func TestShareDialogRoles(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	page, _ := getIndexHTML(t, s, alice)
	got := runShareDialog(t, s, page, cookieHeader(alice),
		shareOp{Open: "alices"},
		shareOp{Kind: "group", Target: "everyone", Role: "editor", Add: true},
		shareOp{Kind: "everyone", Add: true},
		shareOp{Change: "Group: everyone", Role: "contributor"},
		shareOp{Revoke: "Group: everyone"},
		shareOp{Kind: "user", Role: "editor"},
		shareOp{Kind: "link", Add: true},
		shareOp{Change: "Everyone signed in", Role: "editor"},
	)
	for i, want := range map[int][]string{
		1: {"editor"},
		2: {"editor", "viewer"},
		3: {"contributor", "viewer"},
		4: {"viewer"},
		6: {"viewer", "Viewer"},
		7: {"editor", "Viewer"},
	} {
		if !slices.Equal(got[i].Roles, want) || got[i].Error != "" {
			t.Errorf("step %d: %+v, want roles %q", i, got[i], want)
		}
	}
	if !slices.Equal(got[3].ContributorRows, []string{"Group: everyone"}) || len(got[7].ContributorRows) != 0 {
		t.Errorf("Contributor offered on the wrong rows: before revoke %v, after revoke %v", got[3].ContributorRows, got[7].ContributorRows)
	}
	if !slices.Equal(got[4].Rows, []string{"Everyone signed in"}) || !got[6].RoleDisabled || got[6].Link == "" {
		t.Errorf("after group revocation and link creation: %+v, %+v", got[4], got[6])
	}
}

// TestShareDialogNeverClaimsOwnerOnlyWrongly covers the cases with no grants in
// hand where "Only you" would be false: the grants couldn't be read, the viewer
// lost the canvas, the viewer is an admin, or the answer is about another
// canvas.
func TestShareDialogNeverClaimsOwnerOnlyWrongly(t *testing.T) {
	hub := func(t *testing.T) (*Server, *oidc.Authenticator, *oidctest.IdP) {
		s, auth, idp := newOIDCHub(t)
		ownedCanvas(t, s, "alices", "alice@example.com")
		ownedCanvas(t, s, "legacy", "admin")
		ownedCanvas(t, s, "shared", "alice@example.com")
		if err := canvas.AddGrant(s.metaDir, "shared", canvas.Grant{Kind: canvas.GrantGroup, Target: "eng"}); err != nil {
			t.Fatal(err)
		}
		return s, auth, idp
	}
	setup := func(t *testing.T) (*Server, string, http.Header) {
		s, auth, idp := hub(t)
		alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
		page, _ := getIndexHTML(t, s, alice)
		return s, page, cookieHeader(alice)
	}

	t.Run("unreadable metadata", func(t *testing.T) {
		s, page, auth := setup(t)
		corruptMeta(t, s, "alices")
		// The gate denies a session on it, so nothing is said about the grants.
		if got := runShareDialog(t, s, page, auth, shareOp{Open: "alices"})[0]; got.Summary != unreadableSummary || got.Busy {
			t.Errorf("owner: %+v, want %q", got, unreadableSummary)
		}
	})
	t.Run("answer lost", func(t *testing.T) {
		s, page, auth := setup(t)
		if got := runShareDialog(t, s, page, auth, shareOp{Open: "alices", Lose: true})[0]; got.Summary != unreadableSummary || got.Busy {
			t.Errorf("%+v, want %q", got, unreadableSummary)
		}
	})
	t.Run("not allowed to list", func(t *testing.T) {
		s, page, auth := setup(t)
		// Handed to somebody else after the page rendered, with everyone let in:
		// alice may still view it, but not see who else can.
		if err := canvas.SetOwner(s.metaDir, "alices", canvas.Ref{Address: "bob@example.com"}); err != nil {
			t.Fatal(err)
		}
		if err := canvas.AddGrant(s.metaDir, "alices", canvas.Grant{Kind: canvas.GrantEveryone}); err != nil {
			t.Fatal(err)
		}
		const want = "You don't have permission to see who can see this."
		if got := runShareDialog(t, s, page, auth, shareOp{Open: "alices"})[0]; got.Summary != want {
			t.Errorf("%+v, want %q", got, want)
		}
	})
	t.Run("admin", func(t *testing.T) {
		s, _, _ := hub(t)
		for id, want := range map[string]string{
			"alices": "Not shared. Only its owner, alice@example.com, and the hub admin can see this.",
			"legacy": "Not shared. Only the hub admin can see this.",
			"shared": "Shared with 1 group.",
		} {
			for _, path := range []string{"/", "/c/" + id + "/"} {
				page, auth := adminPage(t, s, path)
				if got := runShareDialog(t, s, page, auth, shareOp{Open: id})[0]; got.Summary != want {
					t.Errorf("%s on %s: %q, want %q", id, path, got.Summary, want)
				}
			}
		}
	})
	t.Run("late answer about another canvas", func(t *testing.T) {
		s, page, auth := setup(t)
		got := runShareDialog(t, s, page, auth,
			shareOp{Open: "alices", Delay: 200, NoWait: true},
			shareOp{Open: "shared"})
		if !got[0].Busy {
			t.Errorf("while loading: %+v, want a busy summary", got[0])
		}
		if got[1].Summary != "Shared with 1 group." {
			t.Errorf("after both answers: %q, want the open canvas's", got[1].Summary)
		}
	})
}

// TestShareDialogHelpText: every grant kind on offer has its own helper line
// that names who it reaches, tied to the control. Links stay view-only. Read
// from the markup, so it runs without Node.
func TestShareDialogHelpText(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	gallery, _ := getIndexHTML(t, s, alice)
	shell, _ := shellGET(t, s, "alices", alice)

	dialogOf := func(page string) string {
		_, start, found := strings.Cut(page, `<dialog id="share-dialog"`)
		dialog, _, closed := strings.Cut(start, `</dialog>`)
		if !found || !closed {
			t.Fatal("no share dialog on the page")
		}
		return dialog
	}
	dialog := dialogOf(shell)
	if dialogOf(gallery) != dialog {
		t.Error("the gallery and the shell render different share dialogs")
	}

	help := map[string]string{}
	for _, m := range regexp.MustCompile(`<p data-help="(\w+)"[^>]*>([^<]*)</p>`).FindAllStringSubmatch(dialog, -1) {
		help[m[1]] = m[2]
	}
	reaches := map[string]string{
		"user":     "The person who signs in to this hub with this email.",
		"group":    "Everyone your sign-in provider puts in this group.",
		"everyone": "Everyone who can sign in to this hub.",
		"link":     "Anyone who has the link, without signing in.",
	}
	kindPicker, _, _ := strings.Cut(dialog, "</select>")
	kinds := regexp.MustCompile(`<option value="(\w+)"`).FindAllStringSubmatch(kindPicker, -1)
	if len(kinds) != len(reaches) {
		t.Errorf("%d grant kinds on offer, want %d", len(kinds), len(reaches))
	}
	for _, k := range kinds {
		if want := reaches[k[1]]; !strings.HasPrefix(help[k[1]], want) {
			t.Errorf("%s helper = %q, want it to start %q", k[1], help[k[1]], want)
		}
	}
	if !strings.Contains(help["group"], "Devices use the groups from the last sign-in.") {
		t.Errorf("group helper %q does not explain device access", help["group"])
	}
	for _, want := range []string{"view-only", "like a password", "until you revoke it", "transferred to a new owner"} {
		if !strings.Contains(help["link"], want) {
			t.Errorf("link helper %q does not say %q", help["link"], want)
		}
	}
	for _, want := range []string{
		`<select id="grant-kind" aria-label="Who to share with" aria-describedby="grant-help">`,
		`<select id="grant-role" aria-label="Access level" aria-describedby="role-help">`,
		`<option value="viewer">Viewer</option>`,
		`<option value="commenter">Commenter</option>`,
		`<option value="contributor">Contributor</option>`,
		`<option value="editor">Editor</option>`,
		`id="grant-help" class="grant-help muted" aria-live="polite"`,
		`id="share-summary" class="share-summary" role="status"`,
		`Your own agents and devices don&rsquo;t need sharing.`,
		`<a href="/tokens">Devices &amp; access</a>`,
	} {
		if !strings.Contains(dialog, want) {
			t.Errorf("share dialog missing %q", want)
		}
	}
}

// TestShareDialogFollowsPickedKind: picking a kind shows that kind's helper line
// alone, and the target box only for the kinds that name somebody.
func TestShareDialogFollowsPickedKind(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	shell, _ := shellGET(t, s, "alices", alice)

	kinds := []string{canvas.GrantGroup, canvas.GrantEveryone, canvas.GrantLink, canvas.GrantUser}
	ops := []shareOp{{Open: "alices"}}
	for _, k := range kinds {
		ops = append(ops, shareOp{Kind: k})
	}
	for i, got := range runShareDialog(t, s, shell, cookieHeader(alice), ops...)[1:] {
		if !slices.Equal(got.Help, []string{kinds[i]}) {
			t.Errorf("with %s picked the dialog shows the helpers for %q", kinds[i], got.Help)
		}
		named := kinds[i] == canvas.GrantUser || kinds[i] == canvas.GrantGroup
		if got.TargetHidden == named {
			t.Errorf("with %s picked the target box hidden = %v", kinds[i], got.TargetHidden)
		}
		if got.OfferContributor != named {
			t.Errorf("with %s picked Contributor available = %v, want %v", kinds[i], got.OfferContributor, named)
		}
	}
}
