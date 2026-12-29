package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/device"
)

// testAttestorToken is the attestor credential the tests in this file
// configure on a hub. It is deliberately distinct from "test-push-token".
const testAttestorToken = "test-attestor-token" //nolint:gosec // G101: a test fixture, not a credential

// withAttestor configures s with the test attestor credential, exactly as
// NewHub does from HubOptions.AttestorToken.
func withAttestor(t *testing.T, s *Server) *Server {
	t.Helper()
	s.hubCfg.attestorToken = testAttestorToken
	return s
}

// attestorRequest performs method path as scrim-mcp holding the attestor: the
// attestor bearer plus whatever X-Scrim-Actor-* headers are given (none for a
// bare attestor).
func attestorRequest(t *testing.T, s *Server, method, path string, actor map[string]string, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer "+testAttestorToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range actor {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

// actorOf returns complete actor headers for the given person, as scrim-mcp's
// OAuth plane sends them.
func actorOf(sub, email string) map[string]string {
	return map[string]string{
		actorHeaderID:       sub,
		actorHeaderEmail:    email,
		actorHeaderClientID: "claude-desktop",
	}
}

// TestAttestorActsAsForwardedActor: the attestor with complete actor headers
// acts AS that person -- the canvas it creates is the person's, it can write
// that canvas, it cannot write another person's, and its reads are the
// person's reads -- on both hub modes.
func TestAttestorActsAsForwardedActor(t *testing.T) {
	hubs := []struct {
		name string
		new  func(t *testing.T) *Server
	}{
		{"open hub", func(t *testing.T) *Server {
			s, _ := newHubTestServer(t, []string{"0.0.0.0/0"}, "")
			return s
		}},
		{"accounts hub", func(t *testing.T) *Server {
			s, _, _ := newOIDCHub(t)
			// An Accounts hub takes an actor only for an account that has
			// signed in (#208).
			bindAccount(t, s, "sub-alice", "alice@example.com", true)
			bindAccount(t, s, "sub-bob", "bob@example.com", true)
			return s
		}},
	}
	for _, h := range hubs {
		t.Run(h.name, func(t *testing.T) {
			s := withAttestor(t, h.new(t))
			alice := actorOf("sub-alice", "alice@example.com")
			bob := actorOf("sub-bob", "bob@example.com")
			if s.HubMode() == HubModeAccounts {
				alice = attestedActor(s, "sub-alice", "alice@example.com")
				bob = attestedActor(s, "sub-bob", "bob@example.com")
			}

			rec := attestorRequest(t, s, http.MethodPost, "/api/canvases", alice, `{"id":"alices"}`)
			if rec.Code != http.StatusCreated {
				t.Fatalf("attestor+alice create = %d (%s), want 201", rec.Code, rec.Body.String())
			}
			var got apiclient.CanvasResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Owner != "alice@example.com" {
				t.Errorf("owner in response = %q, want alice@example.com", got.Owner)
			}
			if owner, _, err := canvas.GetOwnerGrants(s.metaDir, "alices"); err != nil || owner.Address != "alice@example.com" {
				t.Errorf("stored owner = %q (%v), want alice@example.com, never admin", owner, err)
			}

			cases := []struct {
				name   string
				method string
				path   string
				actor  map[string]string
				body   string
				want   int
			}{
				{"owner writes own canvas", http.MethodPut, "/api/canvases/alices/files/index.html", alice, "<p>hi</p>", http.StatusNoContent},
				{"another person writes it", http.MethodPut, "/api/canvases/alices/files/index.html", bob, "<p>no</p>", http.StatusForbidden},
				{"another person deletes it", http.MethodDelete, "/api/canvases/alices", bob, "", http.StatusForbidden},
				{"owner reads status", http.MethodGet, "/api/status", alice, "", http.StatusOK},
			}
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					if rec := attestorRequest(t, s, c.method, c.path, c.actor, c.body); rec.Code != c.want {
						t.Errorf("%s %s = %d (%s), want %d", c.method, c.path, rec.Code, rec.Body.String(), c.want)
					}
				})
			}
		})
	}
}

// TestAttestorReadsAreTheActorsReads: on an Accounts hub the attestor sees
// exactly what the named person may see -- never an admin-owned canvas, never
// another person's.
func TestAttestorReadsAreTheActorsReads(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	withAttestor(t, s)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	bindAccount(t, s, "sub-bob", "bob@example.com", true)

	// A legacy admin-owned canvas (no stored owner). The admin token cannot
	// create one on an Accounts hub any more, so it is seeded on disk.
	ownedCanvas(t, s, "admins", "")
	if rec := attestorRequest(t, s, http.MethodPost, "/api/canvases", attestedActor(s, "sub-bob", "bob@example.com"), `{"id":"bobs"}`); rec.Code != http.StatusCreated {
		t.Fatalf("bob create = %d", rec.Code)
	}
	if rec := attestorRequest(t, s, http.MethodPost, "/api/canvases", attestedActor(s, "sub-alice", "alice@example.com"), `{"id":"alices"}`); rec.Code != http.StatusCreated {
		t.Fatalf("alice create = %d", rec.Code)
	}

	rec := attestorRequest(t, s, http.MethodGet, "/api/canvases", attestedActor(s, "sub-alice", "alice@example.com"), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("alice list = %d", rec.Code)
	}
	var got []apiclient.CanvasResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "alices" {
		ids := make([]string, 0, len(got))
		for _, c := range got {
			ids = append(ids, c.ID)
		}
		t.Errorf("attestor+alice list = %v, want [alices] (no admin or bob canvas)", ids)
	}
	for _, id := range []string{"admins", "bobs"} {
		if rec := attestorRequest(t, s, http.MethodGet, "/api/canvases/"+id+"/files", attestedActor(s, "sub-alice", "alice@example.com"), ""); rec.Code != http.StatusNotFound {
			t.Errorf("attestor+alice read of %s = %d, want 404", id, rec.Code)
		}
	}
}

// TestAttestorWithoutCompleteActorIsRefused: the attestor's only power is to
// speak for a named person, so a request carrying it with no actor, or with an
// actor missing its subject or email, is refused -- reads and writes alike --
// and never falls back to admin or to anonymous.
func TestAttestorWithoutCompleteActorIsRefused(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	withAttestor(t, s)

	actors := []struct {
		name  string
		actor map[string]string
	}{
		{"bare attestor", nil},
		{"id only", map[string]string{actorHeaderID: "sub-alice"}},
		{"email only", map[string]string{actorHeaderEmail: "alice@example.com"}},
		{"blank email", map[string]string{actorHeaderID: "sub-alice", actorHeaderEmail: "  "}},
		{"blank id", map[string]string{actorHeaderID: " ", actorHeaderEmail: "alice@example.com"}},
		{"groups only", map[string]string{actorHeaderGroups: "eng"}},
		{"client id only", map[string]string{actorHeaderClientID: "claude-desktop"}},
		// "admin" is the owner string of a legacy canvas (ownerOrAdmin), so an
		// actor asserting it as its email would match those canvases.
		{"admin email", map[string]string{actorHeaderID: "x", actorHeaderEmail: "admin"}},
		{"padded mixed-case admin email", map[string]string{actorHeaderID: "x", actorHeaderEmail: " Admin "}},
	}
	requests := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/status", ""},
		{http.MethodGet, "/api/canvases", ""},
		{http.MethodPost, "/api/canvases", `{"id":"sneaky"}`},
		{http.MethodPost, "/api/push/sneaky", ""},
		{http.MethodGet, accountsPath, ""},
		{http.MethodPost, "/api/tokens", `{"name":"x","owner_email":"alice@example.com"}`},
		{http.MethodPost, "/api/stop", ""},
	}
	for _, a := range actors {
		t.Run(a.name, func(t *testing.T) {
			for _, r := range requests {
				rec := attestorRequest(t, s, r.method, r.path, a.actor, r.body)
				if rec.Code != http.StatusForbidden {
					t.Errorf("%s %s = %d (%s), want 403", r.method, r.path, rec.Code, rec.Body.String())
				}
			}
		})
	}
	if canvas.Exists(s.canvasesDir, "sneaky") {
		t.Error("a refused attestor request created a canvas")
	}
	if devs, err := s.devices.ListFunc(func(d device.Device) bool { return d.OwnerEmail == "alice@example.com" }); err != nil || len(devs) != 0 {
		t.Errorf("a refused attestor request minted %d device(s) (%v)", len(devs), err)
	}
}

// TestAttestorIsNeverAdmin: even with a complete actor, the attestor never
// passes an admin check. It cannot mint a token, use the accounts API, stop
// the hub, recover or fix an admin-owned canvas, or touch the session plane --
// none of which the named person could do either.
func TestAttestorIsNeverAdmin(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	withAttestor(t, s)
	hubLogin(t, s, idp, "sub-bob", "bob@example.com", true, nil)
	_, bobTok, err := s.devices.Mint("laptop", "bob@example.com", "sub-bob")
	if err != nil {
		t.Fatal(err)
	}
	// A legacy admin-owned canvas (no stored owner). The admin token cannot
	// create one on an Accounts hub any more, so it is seeded on disk.
	ownedCanvas(t, s, "admins", "")
	alice := actorOf("sub-alice", "alice@example.com")

	cases := []struct {
		name, method, path, body string
	}{
		{"mint a token", http.MethodPost, "/api/tokens", `{"name":"x","owner_email":"alice@example.com"}`},
		{"start a browser mint", http.MethodPost, tokenMintPath, ""},
		{"revoke another person's token", http.MethodDelete, "/api/tokens/" + bobTok.ID, ""},
		{"list accounts", http.MethodGet, accountsPath, ""},
		{"disable an account", http.MethodPatch, accountsPath + "/sub-bob", `{"disabled":true}`},
		{"stop the hub", http.MethodPost, "/api/stop", ""},
		{"fix an admin-owned canvas", http.MethodPut, "/api/canvases/admins/files/index.html", "fixed"},
		{"delete an admin-owned canvas", http.MethodDelete, "/api/canvases/admins", ""},
		{"revert an admin-owned canvas", http.MethodPost, "/api/canvases/admins/snapshots/x/revert", ""},
		{"read an admin-owned canvas", http.MethodGet, "/api/canvases/admins/files", ""},
		{"sign out a session", http.MethodDelete, "/api/sessions/whatever", ""},
		{"revoke an agent connection", http.MethodDelete, agentConnsPath + "/whatever", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := attestorRequest(t, s, c.method, c.path, alice, c.body)
			if rec.Code < 400 {
				t.Errorf("attestor+alice %s %s = %d (%s), want refused", c.method, c.path, rec.Code, rec.Body.String())
			}
		})
	}
	if disabled, _ := s.accounts.SubjectDisabled("sub-bob"); disabled {
		t.Error("the attestor disabled an account")
	}
	if d, ok, err := s.devices.Get(bobTok.ID); err != nil || !ok || d.Revoked {
		t.Error("the attestor revoked another person's device")
	}
	if devs, err := s.devices.ListFunc(func(d device.Device) bool { return d.OwnerEmail == "alice@example.com" }); err != nil || len(devs) != 0 {
		t.Errorf("the attestor minted %d device(s) (%v)", len(devs), err)
	}
	if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "admins"); ownerOrAdmin(owner).Address != "admin" {
		t.Errorf("admin-owned canvas changed hands to %q", owner)
	}
}

// TestAttestorDisabledAccountIsRefused: the account off switch reaches the
// attestor plane by the account the actor acts as. On an Accounts hub the
// asserted email decides nothing (#208): an enabled person's actor naming a
// disabled person's address is that enabled person -- it is not switched off
// with them, and it gains none of their canvases either.
func TestAttestorDisabledAccountIsRefused(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	withAttestor(t, s)
	hubLogin(t, s, idp, "sub-bob", "bob@example.com", true, nil)
	hubLogin(t, s, idp, "sub-alice", "alice@example.com", true, nil)
	ownedCanvasRef(t, s, "bobs", canvas.Ref{Subject: "sub-bob", Address: "bob@example.com"})

	bob := attestedActor(s, "sub-bob", "bob@example.com")
	aliceAsBob := attestedActor(s, "sub-alice", "bob@example.com")
	read := func(actor map[string]string) int {
		return attestorRequest(t, s, http.MethodGet, "/api/canvases", actor, "").Code
	}
	for name, actor := range map[string]map[string]string{"bob": bob, "alice naming bob's address": aliceAsBob} {
		if code := read(actor); code != http.StatusOK {
			t.Fatalf("%s before disable = %d, want 200", name, code)
		}
	}
	if code := attestorRequest(t, s, http.MethodGet, "/api/canvases/bobs/files", aliceAsBob, "").Code; code != http.StatusNotFound {
		t.Errorf("alice naming bob's address reading bob's canvas = %d, want 404", code)
	}
	setDisabled(t, s, "sub-bob", true)
	if code := read(bob); code != http.StatusForbidden {
		t.Errorf("bob while disabled = %d, want 403", code)
	}
	if code := read(aliceAsBob); code != http.StatusOK {
		t.Errorf("alice naming bob's address while bob is disabled = %d, want 200 (the address is display-only)", code)
	}
	if code := attestorRequest(t, s, http.MethodPost, "/api/canvases", bob, `{"id":"while-off"}`).Code; code != http.StatusForbidden {
		t.Errorf("attestor create while disabled = %d, want 403", code)
	}
	setDisabled(t, s, "sub-bob", false)
	if code := read(bob); code != http.StatusOK {
		t.Errorf("bob after re-enable = %d, want 200", code)
	}
}

// TestAttestorAgentConnectionsAreRecordedAndRevocable: agent-connection keying
// is unchanged by the credential -- an attestor-forwarded actor is recorded
// under (subject, client id) and a revocation cuts it off.
func TestAttestorAgentConnectionsAreRecordedAndRevocable(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	withAttestor(t, s)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	alice := attestedActor(s, "sub-alice", "alice@example.com")

	if rec := attestorRequest(t, s, http.MethodGet, "/api/status", alice, ""); rec.Code != http.StatusOK {
		t.Fatalf("attestor+alice status = %d", rec.Code)
	}
	recs, err := s.agents.List("sub-alice")
	if err != nil || len(recs) != 1 || recs[0].ClientID != "claude-desktop" {
		t.Fatalf("agent connections for alice = %+v (%v), want one claude-desktop record", recs, err)
	}
	if ok, err := s.agents.Revoke(recs[0].ID, "sub-alice"); err != nil || !ok {
		t.Fatalf("revoke = %v, %v", ok, err)
	}
	rec := attestorRequest(t, s, http.MethodGet, "/api/status", alice, "")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "revoked") {
		t.Errorf("attestor+alice after revoke = %d (%s), want 403 revoked", rec.Code, rec.Body.String())
	}
}

// TestForwardedActorNeedsTheAgentRegistry: with no registry to check a
// revocation against, a forwarded actor is refused (503), never let through.
func TestForwardedActorNeedsTheAgentRegistry(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	withAttestor(t, s)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	s.agents = nil
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		rec := attestorRequest(t, s, method, "/api/canvases", attestedActor(s, "sub-alice", "alice@example.com"), `{"name":"x"}`)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s with no agent registry = %d, want 503", method, rec.Code)
		}
	}
}

// TestAdminTokenUnchangedByAttestor: configuring an attestor changes nothing
// about the admin push token -- bare, it is still the superuser; with actor
// headers, complete or partial, it is refused (#215) -- and the two
// credentials never stand in for each other.
func TestAdminTokenUnchangedByAttestor(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	withAttestor(t, s)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)

	cases := []struct {
		name   string
		creds  apiCreds
		method string
		path   string
		body   string
		want   int
	}{
		{"bare admin lists accounts", apiCreds{bearer: "test-push-token"}, http.MethodGet, accountsPath, "", http.StatusOK},
		{"bare admin does not mint on an Accounts hub", apiCreds{bearer: "test-push-token"}, http.MethodPost, "/api/tokens", `{"name":"x","owner_email":"alice@example.com"}`, http.StatusForbidden},
		{"admin+actor refused", apiCreds{bearer: "test-push-token", actorSub: "sub-alice", actorEmail: "alice@example.com"}, http.MethodGet, accountsPath, "", http.StatusForbidden},
		{"admin+partial actor refused", apiCreds{bearer: "test-push-token", actorEmail: "alice@example.com"}, http.MethodGet, "/api/status", "", http.StatusForbidden},
		{"admin+actor does not create", apiCreds{bearer: "test-push-token", actorSub: "sub-alice", actorEmail: "alice@example.com"}, http.MethodPost, "/api/canvases", `{"id":"via-admin"}`, http.StatusForbidden},
		{"attestor+actor creates", apiCreds{bearer: testAttestorToken, actorSub: "sub-alice", actorEmail: "alice@example.com", actorClientID: "claude-desktop", actorIssuer: s.hubCfg.oidcIssuer}, http.MethodPost, "/api/canvases", `{"id":"via-attestor"}`, http.StatusCreated},
		{"attestor-plus-admin-suffix is nothing", apiCreds{bearer: testAttestorToken + "test-push-token"}, http.MethodGet, "/api/status", "", http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if rec := apiRequest(t, s, c.method, c.path, c.creds, c.body); rec.Code != c.want {
				t.Errorf("%s %s = %d (%s), want %d", c.method, c.path, rec.Code, rec.Body.String(), c.want)
			}
		})
	}
	if canvas.Exists(s.canvasesDir, "via-admin") {
		t.Error("admin+actor created a canvas on an Accounts hub")
	}
	if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "via-attestor"); owner.Address != "alice@example.com" {
		t.Errorf("attestor+actor canvas owner = %q, want alice@example.com", owner)
	}
}

// TestNoAttestorConfigured: a hub with no attestor recognizes none -- not even
// an empty bearer -- so an "Authorization: Bearer " header with actor headers
// is anonymous, not a forwarded actor.
func TestNoAttestorConfigured(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	req := httptest.NewRequest(http.MethodPost, "/api/canvases", bytes.NewReader([]byte(`{"id":"empty-bearer"}`)))
	req.Header.Set("Authorization", "Bearer ")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range actorOf("sub-alice", "alice@example.com") {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("empty bearer + actor on a hub with no attestor = %d, want 401", rec.Code)
	}
	if rec := attestorRequest(t, s, http.MethodGet, "/api/status", actorOf("sub-alice", "alice@example.com"), ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("unconfigured attestor value = %d, want 401", rec.Code)
	}
}

// TestNewHubValidatesAttestor: the attestor must be a credential of its own --
// NewHub refuses one equal to the admin push token or the read token, and
// carries a distinct one through.
func TestNewHubValidatesAttestor(t *testing.T) {
	cases := []struct {
		name    string
		opts    HubOptions
		wantErr bool
	}{
		{"distinct", HubOptions{PushToken: "p", AttestorToken: "a"}, false},
		{"unset", HubOptions{PushToken: "p"}, false},
		{"equals push token", HubOptions{PushToken: "p", AttestorToken: "p"}, true},
		{"equals read token", HubOptions{PushToken: "p", ReadToken: "r", AttestorToken: "r"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", NoAuth: true}
			s, err := NewHub(cfg, c.opts)
			if (err != nil) != c.wantErr {
				t.Fatalf("NewHub err = %v, wantErr %v", err, c.wantErr)
			}
			if err == nil && s.hubCfg.attestorToken != c.opts.AttestorToken {
				t.Errorf("attestorToken = %q, want %q", s.hubCfg.attestorToken, c.opts.AttestorToken)
			}
		})
	}
}

// TestAttestorCannotAssertTheAdminOwner: a legacy canvas is owned by the string
// "admin" (ownerOrAdmin), and an Open hub matches an owner against the
// caller's email -- so an attestor naming the email "admin" must be refused
// outright, not matched against those canvases.
func TestAttestorCannotAssertTheAdminOwner(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	withAttestor(t, s)
	// A legacy admin-owned canvas (no stored owner). The admin token cannot
	// create one on an Accounts hub any more, so it is seeded on disk.
	ownedCanvas(t, s, "legacy", "")
	owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "legacy")
	if ownerOrAdmin(owner).Address != "admin" {
		t.Fatalf("legacy canvas owner = %q, want it to resolve to admin", owner)
	}
	for _, email := range []string{"admin", "ADMIN", " admin "} {
		actor := map[string]string{actorHeaderID: "x", actorHeaderEmail: email}
		for _, r := range []struct{ method, path, body string }{
			{http.MethodGet, "/api/canvases/legacy/files", ""},
			{http.MethodGet, "/api/canvases/legacy/files/index.html", ""},
			{http.MethodPut, "/api/canvases/legacy/files/index.html", "pwned"},
			{http.MethodDelete, "/api/canvases/legacy", ""},
		} {
			if rec := attestorRequest(t, s, r.method, r.path, actor, r.body); rec.Code != http.StatusForbidden {
				t.Errorf("attestor+%q %s %s = %d (%s), want 403", email, r.method, r.path, rec.Code, rec.Body.String())
			}
		}
	}
	if !canvas.Exists(s.canvasesDir, "legacy") {
		t.Error("the legacy canvas was deleted through the attestor")
	}
}

// TestSessionPlaneReadsAreSessionOnly: listing browser sign-ins, agent
// connections and tokens is an account action on the browser-session plane,
// for reads exactly as for writes. The machine plane (the attestor with
// an actor) and a user token are refused; a session and the bare admin
// token keep their existing answers.
func TestSessionPlaneReadsAreSessionOnly(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	withAttestor(t, s)
	cookie := hubLogin(t, s, idp, "sub-alice", "alice@example.com", true, nil)
	aliceToken, _, err := s.devices.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	alice := actorOf("sub-alice", "alice@example.com")

	for _, path := range []string{"/api/sessions", agentConnsPath, "/api/tokens"} {
		t.Run(path, func(t *testing.T) {
			if rec := attestorRequest(t, s, http.MethodGet, path, alice, ""); rec.Code != http.StatusForbidden {
				t.Errorf("attestor+alice GET = %d (%s), want 403", rec.Code, rec.Body.String())
			}
			if rec := apiRequest(t, s, http.MethodGet, path, apiCreds{bearer: "test-push-token", actorSub: "sub-alice", actorEmail: "alice@example.com"}, ""); rec.Code != http.StatusForbidden {
				t.Errorf("admin+alice GET = %d (%s), want 403", rec.Code, rec.Body.String())
			}
			if rec := apiRequest(t, s, http.MethodGet, path, apiCreds{bearer: aliceToken}, ""); rec.Code != http.StatusForbidden {
				t.Errorf("user token GET = %d (%s), want 403", rec.Code, rec.Body.String())
			}
			if rec := apiRequest(t, s, http.MethodGet, path, apiCreds{cookie: cookie}, ""); rec.Code != http.StatusOK {
				t.Errorf("session GET = %d (%s), want 200", rec.Code, rec.Body.String())
			}
			if rec := apiRequest(t, s, http.MethodGet, path, apiCreds{bearer: "test-push-token"}, ""); rec.Code != http.StatusOK {
				t.Errorf("bare admin GET = %d (%s), want 200", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestAttestorDoesNotConsultTheDeviceStore: a device store in its fail-closed
// state answers every device bearer 503, but the attestor is not a device --
// it is checked by the account and agent registries -- so a complete actor
// on it keeps working, and a bare attestor is still refused, never 503'd onto
// a different answer.
func TestAttestorDoesNotConsultTheDeviceStore(t *testing.T) {
	s := newHubWithTokensFile(t, []byte(`[{"id":"x","hash":`))
	if s.devices.Err() == nil {
		t.Fatal("device store loaded a corrupt file")
	}
	withAttestor(t, s)
	alice := actorOf("sub-alice", "alice@example.com")

	cases := []struct {
		name string
		rec  *httptest.ResponseRecorder
		want int
	}{
		{"attestor + actor writes", attestorRequest(t, s, http.MethodPost, "/api/canvases", alice, `{"id":"still-works"}`), http.StatusCreated},
		{"bare attestor is still refused", attestorRequest(t, s, http.MethodGet, "/api/canvases", nil, ""), http.StatusForbidden},
		{"a device bearer still fails closed", apiRequest(t, s, http.MethodGet, "/api/canvases", apiCreds{bearer: device.TokenPrefix + "nope"}, ""), http.StatusServiceUnavailable},
	}
	for _, c := range cases {
		if c.rec.Code != c.want {
			t.Errorf("%s = %d (%s), want %d", c.name, c.rec.Code, c.rec.Body.String(), c.want)
		}
	}
}

// TestForwardedActorClaimsMatchTheCompletenessCheck: resolveClaims must build
// the same identity the gate approved, on its own and whatever order its
// callers run in -- trimmed, and never an actor the gate would refuse: an
// "admin" email, a missing subject, or any actor on the admin push token,
// which is neither that person nor the admin (#215).
func TestForwardedActorClaimsMatchTheCompletenessCheck(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	withAttestor(t, s)
	req := func(bearer string, actor map[string]string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		r.Header.Set("Authorization", "Bearer "+bearer)
		for k, v := range actor {
			r.Header.Set(k, v)
		}
		return r
	}
	padded := map[string]string{actorHeaderID: " sub-alice ", actorHeaderEmail: " alice@example.com "}
	c, _, _ := s.resolveClaims(req(testAttestorToken, padded))
	if c.Subject != "sub-alice" || c.Email != "alice@example.com" || c.Admin {
		t.Errorf("attestor + padded actor = %+v, want trimmed sub-alice / alice@example.com", c)
	}
	for _, r := range []struct {
		bearer string
		actor  map[string]string
	}{
		{testAttestorToken, map[string]string{actorHeaderID: "x", actorHeaderEmail: "admin"}},
		{testAttestorToken, map[string]string{actorHeaderEmail: "alice@example.com"}},
		{"test-push-token", padded},
		{"test-push-token", map[string]string{actorHeaderEmail: "alice@example.com"}},
		{"test-push-token", map[string]string{actorHeaderGroups: ""}},
	} {
		if c, _, _ := s.resolveClaims(req(r.bearer, r.actor)); c.Authenticated() || c.Admin {
			t.Errorf("%s + %v resolved to %+v, want anonymous", r.bearer, r.actor, c)
		}
	}
	if c, _, _ := s.resolveClaims(req("test-push-token", nil)); !c.Admin {
		t.Errorf("the bare admin token resolved to %+v, want admin", c)
	}
}

// TestAgentConnClientIDIsTrimmed: the client id is normalized like the subject
// and email, so a padded header records and checks as the same connection --
// a revocation of "claude-desktop" also refuses " claude-desktop ".
func TestAgentConnClientIDIsTrimmed(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	withAttestor(t, s)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	alice := attestedActor(s, "sub-alice", "alice@example.com")
	if rec := attestorRequest(t, s, http.MethodGet, "/api/status", alice, ""); rec.Code != http.StatusOK {
		t.Fatalf("attestor+alice = %d", rec.Code)
	}
	recs, err := s.agents.List("sub-alice")
	if err != nil || len(recs) != 1 {
		t.Fatalf("agent connections = %+v (%v), want one", recs, err)
	}
	if ok, err := s.agents.Revoke(recs[0].ID, "sub-alice"); err != nil || !ok {
		t.Fatalf("revoke = %v, %v", ok, err)
	}
	alice[actorHeaderClientID] = " " + alice[actorHeaderClientID] + " "
	if rec := attestorRequest(t, s, http.MethodGet, "/api/status", alice, ""); rec.Code != http.StatusForbidden {
		t.Errorf("padded client id after revoke = %d (%s), want 403", rec.Code, rec.Body.String())
	}
	if recs, _ := s.agents.List("sub-alice"); len(recs) != 1 {
		t.Errorf("padded client id recorded a second connection: %+v", recs)
	}
}

// TestAttestorRefusedOnFramePaths: the frame-token branch runs early, but the
// attestor's "refused outright without a complete actor" holds there too --
// no path serves a bare or partial attestor.
func TestAttestorRefusedOnFramePaths(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	withAttestor(t, s)
	path := "/c/any/__raw/" + strings.Repeat("A", 43) + "/"
	for name, actor := range map[string]map[string]string{
		"bare attestor":  nil,
		"partial actor":  {actorHeaderEmail: "alice@example.com"},
		"admin as email": {actorHeaderID: "x", actorHeaderEmail: "admin"},
	} {
		if rec := attestorRequest(t, s, http.MethodGet, path, actor, ""); rec.Code != http.StatusForbidden {
			t.Errorf("%s on a frame path = %d (%s), want 403", name, rec.Code, rec.Body.String())
		}
	}
	partialAdmin := apiRequest(t, s, http.MethodGet, path, apiCreds{bearer: "test-push-token", actorEmail: "alice@example.com"}, "")
	if partialAdmin.Code != http.StatusForbidden {
		t.Errorf("admin + partial actor on a frame path = %d, want 403", partialAdmin.Code)
	}
}

// TestAttestorIsNotADeviceOnTheBearerSelfRoutes: /api/whoami and /api/logout
// describe or revoke the presenting DEVICE. The attestor is no device: it is
// never described as admin there, and logout can revoke nothing with it -- not
// the named person's devices, not anyone's.
func TestAttestorIsNotADeviceOnTheBearerSelfRoutes(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	withAttestor(t, s)
	hubLogin(t, s, idp, "sub-alice", "alice@example.com", true, nil)
	_, dev, err := s.devices.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	alice := actorOf("sub-alice", "alice@example.com")
	for _, actor := range []map[string]string{alice, nil} {
		who := attestorRequest(t, s, http.MethodGet, "/api/whoami", actor, "")
		if who.Code < 400 || strings.Contains(who.Body.String(), `"admin"`) {
			t.Errorf("attestor (actor %v) whoami = %d (%s), want refused and never admin", actor, who.Code, who.Body.String())
		}
		if out := attestorRequest(t, s, http.MethodPost, "/api/logout", actor, ""); out.Code < 400 {
			t.Errorf("attestor (actor %v) logout = %d, want refused", actor, out.Code)
		}
	}
	if d, ok, err := s.devices.Get(dev.ID); err != nil || !ok || d.Revoked {
		t.Errorf("alice's device after attestor logout attempts = %+v ok=%v err=%v, want live", d, ok, err)
	}
}
