package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/usertoken"
)

// TestClaimTransfersOwnership proves #55 core: a user-token principal claims a
// legacy (admin-owned) canvas and becomes its owner; a second principal then
// gets 409, and a missing canvas is 404.
func TestClaimTransfersOwnership(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")

	// Admin creates a legacy canvas (owner=admin).
	if rec := do(t, s, adminReq(http.MethodPost, "/api/canvases", []byte(`{"id":"legacy"}`))); rec.Code != http.StatusCreated {
		t.Fatalf("admin create = %d", rec.Code)
	}
	// Shared with everyone, so both principals can see it: claim requires
	// visibility (TestClaimRequiresView covers the private case).
	if err := canvas.AddGrant(s.metaDir, "legacy", canvas.Grant{Kind: canvas.GrantEveryone}); err != nil {
		t.Fatal(err)
	}

	aliceTok, _, err := s.tokens.Mint("alice", "alice@example.com", nil, usertoken.Allowance{})
	if err != nil {
		t.Fatal(err)
	}
	bobTok, _, err := s.tokens.Mint("bob", "bob@example.com", nil, usertoken.Allowance{})
	if err != nil {
		t.Fatal(err)
	}

	claim := func(id, raw string) int {
		r := httptest.NewRequest(http.MethodPost, "/api/canvases/"+id+"/claim", nil)
		r.Header.Set("Authorization", "Bearer "+raw)
		return do(t, s, r).Code
	}

	// Alice claims the admin-owned canvas → 200, now hers.
	if code := claim("legacy", aliceTok); code != http.StatusOK {
		t.Fatalf("alice claim = %d, want 200", code)
	}
	owner, _, err := canvas.GetOwnerGrants(s.metaDir, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if owner != "alice@example.com" {
		t.Errorf("owner after claim = %q, want alice@example.com", owner)
	}

	// Alice re-claims → still 200 (idempotent).
	if code := claim("legacy", aliceTok); code != http.StatusOK {
		t.Errorf("alice re-claim = %d, want 200 (idempotent)", code)
	}

	// Bob claims a canvas already owned by alice → 409.
	if code := claim("legacy", bobTok); code != http.StatusConflict {
		t.Errorf("bob claim of alice's canvas = %d, want 409", code)
	}

	// Claim of a non-existent canvas → 404.
	if code := claim("ghost", aliceTok); code != http.StatusNotFound {
		t.Errorf("claim missing canvas = %d, want 404", code)
	}

	// An anonymous claim (no credential) → 401.
	anon := httptest.NewRequest(http.MethodPost, "/api/canvases/legacy/claim", nil)
	if rec := do(t, s, anon); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous claim = %d, want 401", rec.Code)
	}
}

// TestStartupMigratesLegacyOwners proves the NewHub sweep stamps owner="admin"
// on a canvas whose on-disk meta predates ownership.
func TestStartupMigratesLegacyOwners(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{Dir: dir, Host: "127.0.0.1", Port: 0, IdleTimeout: time.Hour, NoAuth: true}

	// Plant a legacy canvas directory with content but NO meta file (no owner).
	canvasDir := filepath.Join(cfg.CanvasesDir(), "legacy")
	if err := os.MkdirAll(canvasDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canvasDir, "index.html"), []byte("<h1>legacy</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Constructing the hub runs the one-time ownership sweep.
	s, err := NewHub(cfg, HubOptions{PushToken: "test-push-token"})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	owner, _, err := canvas.GetOwnerGrants(s.metaDir, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if owner != "admin" {
		t.Errorf("legacy owner after migration = %q, want admin", owner)
	}
}

// TestClaimRequiresView proves a principal may claim only an admin-owned canvas
// it can SEE (PRD §7.6), and that a canvas it cannot see answers a claim exactly
// as a missing one does -- same status, same body -- so the claim endpoint is
// not an existence oracle for private canvases.
func TestClaimRequiresView(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")

	ownedCanvas(t, s, "private", "admin") // admin-owned, no grants: invisible to alice
	ownedCanvas(t, s, "shared", "admin")  // admin-owned, shared with everyone
	if err := canvas.AddGrant(s.metaDir, "shared", canvas.Grant{Kind: canvas.GrantEveryone}); err != nil {
		t.Fatal(err)
	}
	ownedCanvas(t, s, "carols", "carol@example.com") // someone else's, private

	aliceTok, _, err := s.tokens.Mint("alice", "alice@example.com", nil, usertoken.Allowance{})
	if err != nil {
		t.Fatal(err)
	}

	byToken := func(id string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/canvases/"+id+"/claim", nil)
		r.Header.Set("Authorization", "Bearer "+aliceTok)
		return r
	}
	// The same principal arriving as a forwarded actor on the machine plane.
	byActor := func(id string) *http.Request {
		r := adminReq(http.MethodPost, "/api/canvases/"+id+"/claim", nil)
		r.Header.Set(actorHeaderID, "sub-alice")
		r.Header.Set(actorHeaderEmail, "alice@example.com")
		return r
	}

	for _, tc := range []struct {
		name string
		req  func(id string) *http.Request
	}{
		{"user token", byToken},
		{"forwarded actor", byActor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ghost := do(t, s, tc.req("ghost"))
			if ghost.Code != http.StatusNotFound {
				t.Fatalf("claim missing canvas = %d, want 404", ghost.Code)
			}
			wantBody := func(id string) string {
				// The missing-canvas body for this id, recorded rather than
				// hard-coded so the test pins "identical", not a wording.
				return strings.Replace(ghost.Body.String(), "ghost", id, 1)
			}

			for _, id := range []string{"private", "carols"} {
				rec := do(t, s, tc.req(id))
				if rec.Code != ghost.Code || rec.Body.String() != wantBody(id) {
					t.Errorf("claim of invisible %q = %d %q, want the missing-canvas response %d %q",
						id, rec.Code, rec.Body.String(), ghost.Code, wantBody(id))
				}
			}
			if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "private"); owner != "admin" {
				t.Errorf("private canvas owner after refused claim = %q, want admin", owner)
			}
			if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "carols"); owner != "carol@example.com" {
				t.Errorf("carol's canvas owner after refused claim = %q, want carol", owner)
			}
		})
	}

	// A visible admin-owned canvas is still claimable, and re-claiming is the
	// idempotent 200.
	for i := 0; i < 2; i++ {
		if rec := do(t, s, byToken("shared")); rec.Code != http.StatusOK {
			t.Fatalf("claim of visible admin-owned canvas (attempt %d) = %d, want 200", i+1, rec.Code)
		}
	}
	if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "shared"); owner != "alice@example.com" {
		t.Errorf("shared canvas owner after claim = %q, want alice", owner)
	}

	// A canvas the caller can see but someone else owns keeps its 409.
	bobTok, _, err := s.tokens.Mint("bob", "bob@example.com", nil, usertoken.Allowance{})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/canvases/shared/claim", nil)
	r.Header.Set("Authorization", "Bearer "+bobTok)
	if rec := do(t, s, r); rec.Code != http.StatusConflict {
		t.Errorf("claim of visible canvas owned by another = %d, want 409", rec.Code)
	}
}

// TestClaimLinkAndGroupGrants pins the two grant kinds TestClaimRequiresView
// does not cover. A share link is never a basis for claiming: a canvas whose
// only grant is a link stays unclaimable even with ?k=<secret> on the claim, and
// it answers exactly as a missing canvas. A group grant, like any view grant,
// does make an admin-owned canvas claimable by a member of that group.
func TestClaimLinkAndGroupGrants(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")

	linkID, secret, err := canvas.NewLink()
	if err != nil {
		t.Fatal(err)
	}
	ownedCanvas(t, s, "linked", "admin")
	if err := canvas.AddGrant(s.metaDir, "linked", canvas.Grant{
		Kind: canvas.GrantLink, LinkID: linkID, LinkSecretHash: canvas.HashLinkSecret(secret),
	}); err != nil {
		t.Fatal(err)
	}
	ownedCanvas(t, s, "team", "admin")
	if err := canvas.AddGrant(s.metaDir, "team", canvas.Grant{Kind: canvas.GrantGroup, Target: "eng"}); err != nil {
		t.Fatal(err)
	}

	aliceTok, _, err := s.tokens.Mint("alice", "alice@example.com", nil, usertoken.Allowance{})
	if err != nil {
		t.Fatal(err)
	}
	claim := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, nil)
		r.Header.Set("Authorization", "Bearer "+aliceTok)
		return do(t, s, r)
	}

	ghost := claim("/api/canvases/ghost/claim?k=" + secret)
	rec := claim("/api/canvases/linked/claim?k=" + secret)
	if want := strings.Replace(ghost.Body.String(), "ghost", "linked", 1); rec.Code != ghost.Code || rec.Code != http.StatusNotFound || rec.Body.String() != want {
		t.Errorf("link-only claim with ?k= = %d %q, want the missing-canvas response 404 %q", rec.Code, rec.Body.String(), want)
	}
	if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "linked"); owner != "admin" {
		t.Errorf("link-only canvas owner after refused claim = %q, want admin", owner)
	}

	// A group member (here a forwarded actor carrying groups) may claim; a
	// principal outside the group gets the missing-canvas response.
	byActor := func(email, groups string) *httptest.ResponseRecorder {
		r := adminReq(http.MethodPost, "/api/canvases/team/claim", nil)
		r.Header.Set(actorHeaderID, "sub-"+email)
		r.Header.Set(actorHeaderEmail, email)
		r.Header.Set(actorHeaderGroups, groups)
		return do(t, s, r)
	}
	if rec := byActor("dave@example.com", "ops"); rec.Code != http.StatusNotFound {
		t.Errorf("non-member claim of group-shared canvas = %d, want 404", rec.Code)
	}
	if rec := byActor("erin@example.com", "eng,ops"); rec.Code != http.StatusOK {
		t.Fatalf("group-member claim = %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "team"); owner != "erin@example.com" {
		t.Errorf("group-shared canvas owner after claim = %q, want erin@example.com", owner)
	}
}

// TestConcurrentClaimsHaveOneWinner proves the claim's owner check and write
// are one atomic step: two principals claiming the same admin-owned canvas at
// once get exactly one 200 and one 409, and the stored owner is the winner.
// With an unlocked read-then-write both could read "admin" and both get 200.
func TestConcurrentClaimsHaveOneWinner(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	h := s.routes()
	toks := map[string]string{}
	for _, who := range []string{"alice", "bob"} {
		raw, _, err := s.tokens.Mint(who, who+"@example.com", nil, usertoken.Allowance{})
		if err != nil {
			t.Fatal(err)
		}
		toks[who+"@example.com"] = raw
	}

	for i := 0; i < 50; i++ {
		id := "race-" + strconv.Itoa(i)
		ownedCanvas(t, s, id, "admin")
		if err := canvas.AddGrant(s.metaDir, id, canvas.Grant{Kind: canvas.GrantEveryone}); err != nil {
			t.Fatal(err)
		}
		codes := map[string]int{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		start := make(chan struct{})
		for email, raw := range toks {
			wg.Add(1)
			go func(email, raw string) {
				defer wg.Done()
				r := httptest.NewRequest(http.MethodPost, "/api/canvases/"+id+"/claim", nil)
				r.Header.Set("Authorization", "Bearer "+raw)
				rec := httptest.NewRecorder()
				<-start
				h.ServeHTTP(rec, r)
				mu.Lock()
				codes[email] = rec.Code
				mu.Unlock()
			}(email, raw)
		}
		close(start)
		wg.Wait()

		var winners []string
		for email, code := range codes {
			switch code {
			case http.StatusOK:
				winners = append(winners, email)
			case http.StatusConflict:
			default:
				t.Fatalf("%s: claim by %s = %d, want 200 or 409", id, email, code)
			}
		}
		if len(winners) != 1 {
			t.Fatalf("%s: %d claims got 200 (%v), want exactly one winner", id, len(winners), winners)
		}
		if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, id); owner != winners[0] {
			t.Fatalf("%s: owner = %q, want the winner %q", id, owner, winners[0])
		}
	}
}
