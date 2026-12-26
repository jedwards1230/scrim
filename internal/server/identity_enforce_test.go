package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
)

// The acceptance tests of #208: on an Accounts hub, ownership and user grants
// are decided by the account a credential acts as, never by the email it
// asserts.

// readStatus is the status of reading canvas id's index.html with creds.
func readStatus(t *testing.T, s *Server, id string, creds apiCreds) int {
	t.Helper()
	return apiRequest(t, s, http.MethodGet, "/api/canvases/"+id+"/files/index.html", creds, "").Code
}

// shareWith adds a user grant to target on canvas id, as the owner's session.
func shareWith(t *testing.T, s *Server, id string, owner *http.Cookie, target string) {
	t.Helper()
	rec := apiRequest(t, s, http.MethodPost, "/api/canvases/"+id+"/grants", apiCreds{cookie: owner}, `{"kind":"user","target":"`+target+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("sharing %s with %s = %d (%s), want 201", id, target, rec.Code, rec.Body.String())
	}
}

// listedGrants is GET /api/canvases/{id}/grants as the given caller.
func listedGrants(t *testing.T, s *Server, id string, creds apiCreds) grantsResponse {
	t.Helper()
	rec := apiRequest(t, s, http.MethodGet, "/api/canvases/"+id+"/grants", creds, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET grants of %s = %d (%s)", id, rec.Code, rec.Body.String())
	}
	var out grantsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// reloadAccounts reloads the hub's account store from disk, as a restart would.
func reloadAccounts(s *Server) { s.accounts = account.New(s.metaDir) }

// TestEmailChangeKeepsEverything: a person whose IdP email changes keeps their
// canvases -- those recording their account and those recorded under their
// old address alone -- the grants made to them, and their devices.
func TestEmailChangeKeepsEverything(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	hubLogin(t, s, idp, "sub-alice", "alice@example.com", true, nil)
	bob := hubLogin(t, s, idp, "sub-bob", "bob@example.com", true, nil)
	ownedCanvasRef(t, s, "pinned", canvas.Ref{Subject: "sub-alice", Address: "alice@example.com"})
	ownedCanvas(t, s, "unpinned", "alice@example.com")
	ownedCanvasRef(t, s, "bobs", canvas.Ref{Subject: "sub-bob", Address: "bob@example.com"})
	shareWith(t, s, "bobs", bob, "alice@example.com")
	device, _, err := s.devices.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	unpinnedDevice := mintDevice(t, s, "ci", "alice@example.com")

	// The IdP now asserts a new, verified address for the same subject.
	session := hubLogin(t, s, idp, "sub-alice", "alice@new.example", true, nil)
	actor := attestedCreds(t, s, "sub-alice", "alice@new.example")
	for name, creds := range map[string]apiCreds{
		"session":                         {cookie: session},
		"device":                          {bearer: device},
		"subject-less device for the old": {bearer: unpinnedDevice},
		"agent":                           actor,
	} {
		for _, id := range []string{"pinned", "unpinned", "bobs"} {
			if code := readStatus(t, s, id, creds); code != http.StatusOK {
				t.Errorf("%s reading %s after the email change = %d, want 200", name, id, code)
			}
		}
	}
	if rec := apiRequest(t, s, http.MethodPut, "/api/canvases/unpinned/files/index.html", actor, "<p>still mine</p>"); rec.Code != http.StatusNoContent {
		t.Errorf("agent writing the canvas under the old address = %d (%s), want 204", rec.Code, rec.Body.String())
	}

	// The devices page lists both devices, whatever address each was minted under.
	if names := deviceNames(t, s, session); !names["laptop"] || !names["ci"] {
		t.Errorf("devices listed after the email change = %v, want laptop and ci", names)
	}

	// A copy of the canvas recorded under the old address records the account.
	if rec := apiRequest(t, s, http.MethodPost, "/api/canvases/unpinned/copy", apiCreds{bearer: unpinnedDevice}, `{"to":"copied"}`); rec.Code != http.StatusOK {
		t.Fatalf("copy = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if owner, _, _ := canvas.LoadOwnerGrants(s.metaDir, "copied"); owner != (canvas.Ref{Subject: "sub-alice", Address: "alice@example.com"}) {
		t.Errorf("the copy's owner = %+v, want sub-alice on the old label", owner)
	}
}

// deviceNames is the set of device names GET /api/tokens lists to a session.
func deviceNames(t *testing.T, s *Server, session *http.Cookie) map[string]bool {
	t.Helper()
	rec := apiRequest(t, s, http.MethodGet, "/api/tokens", apiCreds{cookie: session}, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/tokens = %d (%s)", rec.Code, rec.Body.String())
	}
	var list []tokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, d := range list {
		out[d.Name] = true
	}
	return out
}

// TestUnverifiedClaimantMatchesNothing: a person who signs in with an address
// the IdP has not verified, and no account holds, matches neither a canvas
// recorded under that address nor a grant made to it -- by session, pinned
// device or agent. Once the holder signs in verified, the holder does, and
// the claimant still does not.
func TestUnverifiedClaimantMatchesNothing(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	bob := hubLogin(t, s, idp, "sub-bob", "bob@example.com", true, nil)
	ownedCanvas(t, s, "carols", "carol@example.com")
	ownedCanvasRef(t, s, "bobs", canvas.Ref{Subject: "sub-bob", Address: "bob@example.com"})
	shareWith(t, s, "bobs", bob, "carol@example.com")

	claimant := hubLogin(t, s, idp, "sub-mallory", "carol@example.com", false, nil)
	claimantDevice, _, err := s.devices.Mint("laptop", "carol@example.com", "sub-mallory")
	if err != nil {
		t.Fatal(err)
	}
	claimants := map[string]apiCreds{
		"session":       {cookie: claimant},
		"pinned device": {bearer: claimantDevice},
		"agent":         attestedCreds(t, s, "sub-mallory", "carol@example.com"),
	}
	check := func(when string) {
		t.Helper()
		for name, creds := range claimants {
			for _, id := range []string{"carols", "bobs"} {
				if code := readStatus(t, s, id, creds); code == http.StatusOK {
					t.Errorf("%s: the claimant's %s read %s", when, name, id)
				}
			}
		}
	}
	check("unbound")

	holder := hubLogin(t, s, idp, "sub-carol", "carol@example.com", true, nil)
	for _, id := range []string{"carols", "bobs"} {
		if code := readStatus(t, s, id, apiCreds{cookie: holder}); code != http.StatusOK {
			t.Errorf("the verified holder reading %s = %d, want 200", id, code)
		}
	}
	check("bound to the holder")

	// The holder's devices are the holder's: the claimant, asserting the same
	// address, neither sees nor revokes them.
	_, held, err := s.devices.Mint("holder-laptop", "carol@example.com", "sub-carol")
	if err != nil {
		t.Fatal(err)
	}
	if names := deviceNames(t, s, claimant); names["holder-laptop"] {
		t.Error("the claimant's devices page lists the holder's device")
	}
	if rec := apiRequest(t, s, http.MethodDelete, "/api/tokens/"+held.ID, apiCreds{cookie: claimant}, ""); rec.Code != http.StatusNotFound {
		t.Errorf("the claimant revoking the holder's device = %d, want 404", rec.Code)
	}
	if names := deviceNames(t, s, holder); !names["holder-laptop"] {
		t.Error("the holder's devices page does not list the holder's device")
	}
}

// TestPendingGrant: a grant to an address nobody holds is pending -- the list
// says so -- and matches only the account a verified sign-in binds it to,
// never an earlier unverified claimant. A grant to an address already bound
// records its account at write time and is not pending.
func TestPendingGrant(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	bob := hubLogin(t, s, idp, "sub-bob", "bob@example.com", true, nil)
	hubLogin(t, s, idp, "sub-erin", "erin@example.com", true, nil)
	ownedCanvasRef(t, s, "bobs", canvas.Ref{Subject: "sub-bob", Address: "bob@example.com"})
	shareWith(t, s, "bobs", bob, "Dave@Example.com")
	shareWith(t, s, "bobs", bob, "erin@example.com")

	pending := func() map[string]bool {
		out := map[string]bool{}
		for _, g := range listedGrants(t, s, "bobs", apiCreds{cookie: bob}).Grants {
			out[g.Target] = g.Pending
		}
		return out
	}
	if got := pending(); len(got) != 2 || !got["dave@example.com"] || got["erin@example.com"] {
		t.Errorf("pending flags = %v, want dave's pending and erin's not", got)
	}
	_, grants, err := canvas.LoadOwnerGrants(s.metaDir, "bobs")
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range grants {
		want := ""
		if g.Target == "erin@example.com" {
			want = "sub-erin"
		}
		if g.TargetSubject != want {
			t.Errorf("grant to %s records subject %q, want %q", g.Target, g.TargetSubject, want)
		}
	}

	claimant := hubLogin(t, s, idp, "sub-dave-first", "dave@example.com", false, nil)
	if code := readStatus(t, s, "bobs", apiCreds{cookie: claimant}); code == http.StatusOK {
		t.Error("an unverified claimant matched the pending grant")
	}
	if !pending()["dave@example.com"] {
		t.Error("an unverified sign-in resolved the pending grant")
	}

	dave := hubLogin(t, s, idp, "sub-dave", "dave@example.com", true, nil)
	if code := readStatus(t, s, "bobs", apiCreds{cookie: dave}); code != http.StatusOK {
		t.Errorf("the verified holder through the pending grant = %d, want 200", code)
	}
	if stillPending, listed := pending()["dave@example.com"]; !listed || stillPending {
		t.Error("the grant must be listed as active after a verified sign-in bound its address")
	}
	// The binding is sticky: a later verified claimant never matches it.
	late := hubLogin(t, s, idp, "sub-dave-late", "dave@example.com", true, nil)
	for name, creds := range map[string]apiCreds{"first claimant": {cookie: claimant}, "later claimant": {cookie: late}} {
		if code := readStatus(t, s, "bobs", creds); code == http.StatusOK {
			t.Errorf("the %s matched the grant once it was bound to another account", name)
		}
	}
}

// TestUnverifiedOwnerOwnsWhatItCreates: an account whose address is
// unverified is still an account. What it creates records its account, and it
// owns and sees that canvas -- and nobody who later binds the address takes it.
// An account that holds no verified address and asserts one bound to another
// account has no owner label to record, so it creates nothing.
func TestUnverifiedOwnerOwnsWhatItCreates(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	session := hubLogin(t, s, idp, "sub-uma", "uma@example.com", false, nil)
	uma := attestedCreds(t, s, "sub-uma", "uma@example.com")
	if rec := apiRequest(t, s, http.MethodPost, "/api/canvases", uma, `{"id":"umas"}`); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d (%s), want 201", rec.Code, rec.Body.String())
	}
	if owner, _, _ := canvas.LoadOwnerGrants(s.metaDir, "umas"); owner != (canvas.Ref{Subject: "sub-uma", Address: "uma@example.com"}) {
		t.Errorf("owner = %+v, want sub-uma labelled uma@example.com", owner)
	}
	if err := os.WriteFile(filepath.Join(canvas.Dir(s.canvasesDir, "umas"), "index.html"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, creds := range map[string]apiCreds{"session": {cookie: session}, "agent": uma} {
		if code := readStatus(t, s, "umas", creds); code != http.StatusOK {
			t.Errorf("the owner's %s reading its canvas = %d, want 200", name, code)
		}
	}
	holder := hubLogin(t, s, idp, "sub-holder", "uma@example.com", true, nil)
	if code := readStatus(t, s, "umas", apiCreds{cookie: holder}); code == http.StatusOK {
		t.Error("a later verified holder of the address took the unverified account's canvas")
	}

	// An account holding no verified address asserts the address the holder
	// bound: it has no owner label to record.
	hubLogin(t, s, idp, "sub-mallory", "uma@example.com", false, nil)
	mallory := attestedCreds(t, s, "sub-mallory", "uma@example.com")
	rec := apiRequest(t, s, http.MethodPost, "/api/canvases", mallory, `{"id":"as-uma"}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), ownerlessCreateRefusal) {
		t.Errorf("create asserting another account's address = %d (%s), want 403 %q", rec.Code, rec.Body.String(), ownerlessCreateRefusal)
	}
	if canvas.Exists(s.canvasesDir, "as-uma") {
		t.Error("the refused create made a canvas")
	}
}

// TestActorNeedsOneHubSignIn: an agent whose person has never signed in to
// the hub, whose token another issuer minted, that arrives with no client id,
// or that rides the admin push token is refused with a 403 saying why. One
// browser sign-in makes the same agent work; the other planes stay refused.
func TestActorNeedsOneHubSignIn(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	ownedCanvasRef(t, s, "news", canvas.Ref{Subject: "sub-new", Address: "new@example.com"})
	agent := attestedCreds(t, s, "sub-new", "new@example.com")
	others := []struct {
		name    string
		creds   apiCreds
		wantMsg string
	}{
		{"another issuer", apiCreds{bearer: testAttestorToken, actorSub: "sub-new", actorEmail: "new@example.com", actorClientID: "claude-desktop", actorIssuer: "https://other.example/"}, issuerActorRefusal},
		{"no client id", apiCreds{bearer: testAttestorToken, actorSub: "sub-new", actorEmail: "new@example.com", actorIssuer: s.hubCfg.oidcIssuer}, clientlessActorRefusal},
		{"admin push token", apiCreds{bearer: "test-push-token", actorSub: "sub-new", actorEmail: "new@example.com", actorClientID: "claude-desktop", actorIssuer: s.hubCfg.oidcIssuer}, adminActorRefusal},
	}
	refused := func(name string, creds apiCreds, wantMsg string) {
		t.Helper()
		rec := apiRequest(t, s, http.MethodGet, "/api/canvases/news/files/index.html", creds, "")
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), wantMsg) {
			t.Errorf("%s = %d (%q), want 403 %q", name, rec.Code, rec.Body.String(), wantMsg)
		}
	}
	refused("agent before any sign-in", agent, accountlessActorRefusal)
	if !strings.Contains(accountlessActorRefusal, "sign in to this hub once in a browser") {
		t.Errorf("the refusal %q does not say what to do", accountlessActorRefusal)
	}
	for _, o := range others {
		refused(o.name, o.creds, o.wantMsg)
	}

	hubLogin(t, s, idp, "sub-new", "new@example.com", true, nil)
	if code := readStatus(t, s, "news", agent); code != http.StatusOK {
		t.Errorf("agent after one hub sign-in = %d, want 200", code)
	}
	for _, o := range others {
		refused(o.name+" after a sign-in", o.creds, o.wantMsg)
	}
	if recs, err := s.agents.List("sub-new"); err != nil || len(recs) != 1 {
		t.Errorf("agent connections = %+v (%v), want only the admitted one recorded", recs, err)
	}
}

// TestSubjectLessDeviceFollowsItsBinding: a device minted with no subject
// acts as the account its address is bound to (#208 decision 3): refused with
// the login hint while the address is unbound, working once a verified
// sign-in binds it, and pinned to that account by the identity migration --
// after which it stays that account's even if the binding is lost.
func TestSubjectLessDeviceFollowsItsBinding(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "xs", "x@example.com")
	raw, d, err := s.devices.Mint("ci", "x@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	rec := apiRequest(t, s, http.MethodGet, "/api/canvases/xs/files/index.html", apiCreds{bearer: raw}, "")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), accountlessDeviceRefusal) || !strings.Contains(rec.Body.String(), "scrim login") {
		t.Fatalf("unbound device = %d (%q), want 403 with the login hint", rec.Code, rec.Body.String())
	}
	bindAccount(t, s, "sub-x", "x@example.com", true)
	if code := readStatus(t, s, "xs", apiCreds{bearer: raw}); code != http.StatusOK {
		t.Fatalf("device once its address is bound = %d, want 200", code)
	}
	runIdentityMigration(t, s, "?mode=apply")
	if pinned, _, _ := s.devices.Get(d.ID); pinned.PinnedSubject != "sub-x" {
		t.Fatalf("device after the migration = %+v, want pinned to sub-x", pinned)
	}

	// The binding is lost (the account file is rewritten by hand without it):
	// the pinned device is still sub-x's.
	path := filepath.Join(s.metaDir, "accounts.json")
	var recs []map[string]any
	b, err := os.ReadFile(path) // #nosec G304 -- a test's own temp dir
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &recs); err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		delete(r, "bound_emails")
	}
	if err := os.WriteFile(path, []byte(mustJSON(t, recs)), 0o600); err != nil {
		t.Fatal(err)
	}
	reloadAccounts(s)
	if code := readStatus(t, s, "xs", apiCreds{bearer: raw}); code != http.StatusOK {
		t.Errorf("pinned device after its binding is lost = %d, want 200", code)
	}
}

// TestAccountFileLossKeepsPinnedOwners: losing accounts.json does not change
// who owns a canvas that records its account. Whoever signs in first with the
// owner's address afterwards binds it, but owns nothing of the owner's; the
// owner signing in again owns it as before.
func TestAccountFileLossKeepsPinnedOwners(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	hubLogin(t, s, idp, "sub-alice", "alice@example.com", true, nil)
	ownedCanvasRef(t, s, "alices", canvas.Ref{Subject: "sub-alice", Address: "alice@example.com"})

	if err := os.Remove(filepath.Join(s.metaDir, "accounts.json")); err != nil {
		t.Fatal(err)
	}
	reloadAccounts(s)
	mallory := hubLogin(t, s, idp, "sub-mallory", "alice@example.com", true, nil)
	if code := readStatus(t, s, "alices", apiCreds{cookie: mallory}); code == http.StatusOK {
		t.Error("the first to bind the owner's address after the file loss took the owner's canvas")
	}
	alice := hubLogin(t, s, idp, "sub-alice", "alice@example.com", true, nil)
	if code := readStatus(t, s, "alices", apiCreds{cookie: alice}); code != http.StatusOK {
		t.Errorf("the owner after signing in again = %d, want 200", code)
	}
	if owner, _, _ := canvas.LoadOwnerGrants(s.metaDir, "alices"); owner.Subject != "sub-alice" {
		t.Errorf("owner = %+v, want it to still record sub-alice", owner)
	}
}

// TestSessionWithoutAnAccountIsAnonymous: a browser session whose subject has
// no account record -- the record was lost -- is anonymous until the person
// signs in again, which creates the record.
func TestSessionWithoutAnAccountIsAnonymous(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	session := hubLogin(t, s, idp, "sub-alice", "alice@example.com", true, nil)
	ownedCanvasRef(t, s, "alices", canvas.Ref{Subject: "sub-alice", Address: "alice@example.com"})
	if code := readStatus(t, s, "alices", apiCreds{cookie: session}); code != http.StatusOK {
		t.Fatalf("before = %d, want 200", code)
	}
	if err := os.Remove(filepath.Join(s.metaDir, "accounts.json")); err != nil {
		t.Fatal(err)
	}
	reloadAccounts(s)
	if code := readStatus(t, s, "alices", apiCreds{cookie: session}); code != http.StatusUnauthorized {
		t.Errorf("session with no account record = %d, want 401 (anonymous)", code)
	}
	if code := apiRequest(t, s, http.MethodGet, "/api/sessions", apiCreds{cookie: session}, "").Code; code == http.StatusOK {
		t.Error("a session with no account record listed sessions")
	}
	again := hubLogin(t, s, idp, "sub-alice", "alice@example.com", true, nil)
	if code := readStatus(t, s, "alices", apiCreds{cookie: again}); code != http.StatusOK {
		t.Errorf("after signing in again = %d, want 200", code)
	}
}

// TestAdminLabelNeverMatchesABoundAddress: an account file written before
// account.Upsert refused to bind "admin" may hold it as a bound address. It
// still matches no admin-owned canvas, by session, device or agent.
func TestAdminLabelNeverMatchesABoundAddress(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	session := hubLogin(t, s, idp, "sub-x", "x@example.com", true, nil)
	ownedCanvas(t, s, "legacy", "admin")
	ownedCanvas(t, s, "spelled", " Admin ")

	path := filepath.Join(s.metaDir, "accounts.json")
	var recs []map[string]any
	b, err := os.ReadFile(path) // #nosec G304 -- a test's own temp dir
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &recs); err != nil {
		t.Fatal(err)
	}
	recs[0]["bound_emails"] = []string{"x@example.com", "admin"}
	if err := os.WriteFile(path, []byte(mustJSON(t, recs)), 0o600); err != nil {
		t.Fatal(err)
	}
	reloadAccounts(s)
	if err := s.accounts.Err(); err != nil {
		t.Fatalf("account store refused the file: %v", err)
	}
	device, _, err := s.devices.Mint("laptop", "x@example.com", "sub-x")
	if err != nil {
		t.Fatal(err)
	}
	for name, creds := range map[string]apiCreds{
		"session": {cookie: session},
		"device":  {bearer: device},
		"agent":   attestedCreds(t, s, "sub-x", "admin@example.com"),
	} {
		for _, id := range []string{"legacy", "spelled"} {
			if code := readStatus(t, s, id, creds); code == http.StatusOK {
				t.Errorf("%s of an account bound to %q read admin-owned %s", name, "admin", id)
			}
		}
	}
}

// TestTransferRepairsASubjectWithoutPurging: a transfer to the account a
// subject-less canvas already belongs to (through an address bound to it)
// records the account and changes nothing else -- no purge, no link dropped,
// no previous owner. A transfer to another account is a real transfer.
func TestTransferRepairsASubjectWithoutPurging(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	bindAccount(t, s, "sub-alice", "alice@new.example", true)
	bindAccount(t, s, "sub-bob", "bob@example.com", true)
	ownedCanvas(t, s, "c", "alice@example.com")
	if err := canvas.AddGrant(s.metaDir, "c", canvas.Grant{Kind: canvas.GrantLink, LinkID: "l1", LinkSecretHash: canvas.HashLinkSecret("x")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.canvasData.Bind("c", canvasdata.Bucket{Scope: canvasdata.Shared}).Set("k", []byte(`1`), canvasdata.WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	rec := transferReq(t, s, "c", adminCreds, `{"to":"alice@new.example"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("repair = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var resp transferResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Transferred || !resp.SubjectRecorded || resp.PreviousOwner != "" {
		t.Errorf("repair response = %+v, want subject_recorded, not transferred, no previous owner", resp)
	}
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, "c")
	if err != nil {
		t.Fatal(err)
	}
	if owner != (canvas.Ref{Subject: "sub-alice", Address: "alice@example.com"}) || len(grants) != 1 {
		t.Errorf("after the repair: owner %+v, grants %+v; want sub-alice on the old label and the link kept", owner, grants)
	}
	if v, ok, err := s.canvasData.Bind("c", canvasdata.Bucket{Scope: canvasdata.Shared}).Get("k"); err != nil || !ok || string(v.RawMessage) != "1" {
		t.Errorf("canvas data after the repair = %s (%v), want it kept", v.RawMessage, err)
	}

	// Repeating it is a no-op; a transfer to bob is a transfer.
	if rec := transferReq(t, s, "c", adminCreds, `{"to":"alice@example.com"}`); !strings.Contains(rec.Body.String(), `"transferred":false`) || strings.Contains(rec.Body.String(), "subject_recorded") {
		t.Errorf("repeat = %d (%s), want a no-op", rec.Code, rec.Body.String())
	}
	if rec := transferReq(t, s, "c", adminCreds, `{"to":"bob@example.com"}`); !strings.Contains(rec.Body.String(), `"transferred":true`) {
		t.Errorf("transfer to bob = %d (%s), want transferred", rec.Code, rec.Body.String())
	}
}

// TestMigrationLedgerRefusesToRepinElsewhere: after a rollback drops the
// subjects the migration pinned, and the address has since come to resolve to
// another account, a re-run reports the record ambiguous instead of pinning it
// to the new account, and leaves it as it is.
func TestMigrationLedgerRefusesToRepinElsewhere(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	ownedCanvas(t, s, "c", "alice@example.com")
	runIdentityMigration(t, s, "?mode=apply")
	if owner, _, _ := canvas.LoadOwnerGrants(s.metaDir, "c"); owner.Subject != "sub-alice" {
		t.Fatalf("after apply: owner %+v, want sub-alice", owner)
	}
	if _, err := os.Stat(filepath.Join(s.metaDir, pinLedgerFile)); err != nil {
		t.Fatalf("the apply wrote no pin ledger: %v", err)
	}

	// An older scrim rewrites the file without its subject...
	if err := canvas.SetOwner(s.metaDir, "c", canvas.Ref{Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	// ...and the address now resolves to another account.
	if err := os.Remove(filepath.Join(s.metaDir, "accounts.json")); err != nil {
		t.Fatal(err)
	}
	reloadAccounts(s)
	bindAccount(t, s, "sub-other", "alice@example.com", true)

	before := metaFiles(t, s)
	resp := runIdentityMigration(t, s, "?mode=apply")
	found := false
	for _, a := range resp.Ambiguous {
		if a.ID == "c" && a.Reason == ambiguousPinnedElsewhere {
			found = true
		}
	}
	if !found {
		t.Errorf("ambiguous = %+v, want c reported %q", resp.Ambiguous, ambiguousPinnedElsewhere)
	}
	if len(resp.Changes) != 0 {
		t.Errorf("changes = %+v, want none", resp.Changes)
	}
	assertSameFiles(t, "re-run after a rollback", metaFiles(t, s), before)
}

// TestMigrationLedgerSurvivesAFailedSave: an apply whose ledger save failed
// has pinned records the ledger does not know (simulated by removing the file
// after the apply). The next apply adopts those pins into the ledger, so a
// rollback and a re-bind of the address still cannot re-pin them elsewhere --
// canvases and devices alike.
func TestMigrationLedgerSurvivesAFailedSave(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	ownedCanvas(t, s, "c", "alice@example.com")
	_, d, err := s.devices.Mint("ci", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	runIdentityMigration(t, s, "?mode=apply")
	ledger := filepath.Join(s.metaDir, pinLedgerFile)
	if err := os.Remove(ledger); err != nil {
		t.Fatal(err)
	}
	if resp := runIdentityMigration(t, s, "?mode=apply"); len(resp.Changes) != 0 {
		t.Fatalf("re-run changes = %+v, want none", resp.Changes)
	}
	if _, err := os.Stat(ledger); err != nil {
		t.Fatalf("the re-run adopted nothing into the ledger: %v", err)
	}

	// Roll back (an older scrim drops the subjects) and re-bind the address.
	if err := canvas.SetOwner(s.metaDir, "c", canvas.Ref{Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	rollBackDevices(t, s)
	if err := os.Remove(filepath.Join(s.metaDir, "accounts.json")); err != nil {
		t.Fatal(err)
	}
	reloadAccounts(s)
	bindAccount(t, s, "sub-other", "alice@example.com", true)

	resp := runIdentityMigration(t, s, "?mode=apply")
	got := map[string]bool{}
	for _, a := range resp.Ambiguous {
		if a.Reason == ambiguousPinnedElsewhere {
			got[a.Kind+":"+a.ID] = true
		}
	}
	if !got["canvas:c"] || !got["device:"+d.ID] {
		t.Errorf("ambiguous = %+v, want canvas c and device %s reported %q", resp.Ambiguous, d.ID, ambiguousPinnedElsewhere)
	}
	if len(resp.Changes) != 0 {
		t.Errorf("changes = %+v, want none", resp.Changes)
	}
}
