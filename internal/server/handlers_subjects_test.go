package server

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// ownerSubjectOf reads the subject recorded for id's owner.
func ownerSubjectOf(t *testing.T, s *Server, id string) string {
	t.Helper()
	owner, _, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		t.Fatalf("LoadOwnerGrants(%s): %v", id, err)
	}
	return owner.Subject
}

// TestWritersRecordTheOwnerSubject (#208, PR A): on an Accounts hub, a canvas
// created by a credential that has an account -- a create, a push or a copy to
// a new id -- records that account as the owner's subject; a transfer and the
// operator migration record the target account's.
func TestWritersRecordTheOwnerSubject(t *testing.T) {
	s, auth, idp := operatorHub(t)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	bindAccount(t, s, "sub-bob", "bob@example.com", true)
	aliceDevice, _, err := s.devices.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	tarBody := buildTar(t, []tarEntry{regFile("index.html", "x")})

	if rec := apiRequest(t, s, http.MethodPost, "/api/canvases", apiCreds{bearer: aliceDevice}, `{"id":"created"}`); rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("create = %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := bearerDo(t, s, http.MethodPost, "/api/push/pushed", aliceDevice, "application/x-tar", tarBody); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("push = %d (%s)", rec.Code, rec.Body.String())
	}
	// A canvas with no subject yet, copied by its owner: the copy records the
	// copier's account.
	ownedCanvas(t, s, "unpinned", "alice@example.com")
	if rec := apiRequest(t, s, http.MethodPost, "/api/canvases/unpinned/copy", apiCreds{cookie: alice}, `{"to":"copied"}`); rec.Code != http.StatusOK {
		t.Fatalf("copy = %d (%s)", rec.Code, rec.Body.String())
	}
	for _, id := range []string{"created", "pushed", "copied"} {
		if got := ownerSubjectOf(t, s, id); got != "sub-alice" {
			t.Errorf("%s owner subject = %q, want sub-alice", id, got)
		}
	}
	// Creating nothing new never fills in a subject: the copy's source is
	// unchanged.
	if got := ownerSubjectOf(t, s, "unpinned"); got != "" {
		t.Errorf("copy source's owner subject = %q, want none", got)
	}

	ownedCanvas(t, s, "moving", "alice@example.com")
	if rec := transferReq(t, s, "moving", adminCreds, `{"to":"bob@example.com"}`); rec.Code != http.StatusOK {
		t.Fatalf("transfer = %d (%s)", rec.Code, rec.Body.String())
	}
	if got := ownerSubjectOf(t, s, "moving"); got != "sub-bob" {
		t.Errorf("transferred owner subject = %q, want sub-bob", got)
	}

	ownedCanvas(t, s, "legacy", "admin")
	if code, resp := runMigration(t, s, ""); code != http.StatusOK {
		t.Fatalf("operator migration = %d (%+v)", code, resp)
	}
	if got := ownerSubjectOf(t, s, "legacy"); got != "sub-op" {
		t.Errorf("migrated owner subject = %q, want sub-op", got)
	}
}

// TestCopyCarriesTheSourceSubjectOnlyToItsOwner: a copy to a new id keeps the
// source owner's subject; an admin overwrite onto another owner's canvas
// keeps that owner and their subject, never the source's.
func TestCopyCarriesTheSourceSubjectOnlyToItsOwner(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	bindAccount(t, s, "sub-bob", "bob@example.com", true)
	if _, err := canvas.Create(s.canvasesDir, s.metaDir, "src", "", "", "", canvas.Ref{Subject: "sub-alice", Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := canvas.Create(s.canvasesDir, s.metaDir, "bobs", "", "", "", canvas.Ref{Address: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	aliceDevice, _, err := s.devices.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	if rec := apiRequest(t, s, http.MethodPost, "/api/canvases/src/copy", apiCreds{bearer: aliceDevice}, `{"to":"src-copy"}`); rec.Code != http.StatusOK {
		t.Fatalf("copy = %d (%s)", rec.Code, rec.Body.String())
	}
	if got := ownerSubjectOf(t, s, "src-copy"); got != "sub-alice" {
		t.Errorf("new copy's owner subject = %q, want sub-alice", got)
	}
	if rec := apiRequest(t, s, http.MethodPost, "/api/canvases/src/copy", adminCreds, `{"to":"bobs","overwrite":true}`); rec.Code != http.StatusOK {
		t.Fatalf("overwrite copy = %d (%s)", rec.Code, rec.Body.String())
	}
	owner, _, err := canvas.LoadOwnerGrants(s.metaDir, "bobs")
	if err != nil {
		t.Fatal(err)
	}
	if owner != (canvas.Ref{Address: "bob@example.com"}) {
		t.Errorf("overwritten target's owner = %+v, want bob with no subject", owner)
	}
}

// TestNewGrantsRecordABoundTarget: a user grant to an address bound to an
// account records that account; an unbound address, a group and the admin
// label record none.
func TestNewGrantsRecordABoundTarget(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	bindAccount(t, s, "sub-bob", "bob@example.com", true)
	bindAccount(t, s, "sub-carol", "carol@example.com", false)
	ownedCanvas(t, s, "c", "alice@example.com")
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	for _, body := range []string{
		`{"kind":"user","target":"bob@example.com"}`,
		`{"kind":"user","target":"carol@example.com"}`,
		`{"kind":"group","target":"staff"}`,
	} {
		if rec := apiRequest(t, s, http.MethodPost, "/api/canvases/c/grants", apiCreds{cookie: alice}, body); rec.Code != http.StatusCreated {
			t.Fatalf("grant %s = %d (%s)", body, rec.Code, rec.Body.String())
		}
	}
	if rec := apiRequest(t, s, http.MethodPost, "/api/canvases/c/grants", adminCreds, `{"kind":"user","target":"admin"}`); rec.Code != http.StatusCreated {
		t.Fatalf("admin grant = %d (%s)", rec.Code, rec.Body.String())
	}
	_, grants, err := canvas.LoadOwnerGrants(s.metaDir, "c")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, g := range grants {
		got[g.Target] = g.TargetSubject
	}
	want := map[string]string{"bob@example.com": "sub-bob", "carol@example.com": "", "staff": "", "admin": ""}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("grant %s target subject = %q, want %q", k, got[k], v)
		}
	}
}

// TestOpenHubWritesNoSubjects: an Open hub has accounts to consult only for
// the off switch; it never records a subject, whoever writes.
func TestOpenHubWritesNoSubjects(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	if s.accounts != nil {
		bindAccount(t, s, "sub-alice", "alice@example.com", true)
		bindAccount(t, s, "sub-bob", "bob@example.com", true)
	}
	aliceDevice, _, err := s.devices.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	creds := apiCreds{bearer: aliceDevice}
	tarBody := buildTar(t, []tarEntry{regFile("index.html", "x")})
	for _, step := range []struct {
		name         string
		method, path string
		body         string
	}{
		{"create", http.MethodPost, "/api/canvases", `{"id":"created"}`},
		{"copy", http.MethodPost, "/api/canvases/created/copy", `{"to":"copied"}`},
		{"grant", http.MethodPost, "/api/canvases/created/grants", `{"kind":"user","target":"bob@example.com"}`},
	} {
		if rec := apiRequest(t, s, step.method, step.path, creds, step.body); rec.Code >= 300 {
			t.Fatalf("%s = %d (%s)", step.name, rec.Code, rec.Body.String())
		}
	}
	if rec := bearerDo(t, s, http.MethodPost, "/api/push/pushed", aliceDevice, "application/x-tar", tarBody); rec.Code >= 300 {
		t.Fatalf("push = %d (%s)", rec.Code, rec.Body.String())
	}
	for _, id := range []string{"created", "copied", "pushed"} {
		b, err := os.ReadFile(filepath.Join(s.metaDir, id+".json")) // #nosec G304 -- a test's own temp dir
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "_subject") {
			t.Errorf("%s.json on an Open hub records a subject: %s", id, b)
		}
	}
}

// TestClaimsCarryTheAccount: on an Accounts hub a session, a subject-pinned
// device, an attestor-forwarded actor from the hub's issuer, and a
// subject-less device minted for a bound address (#208 decision 3) resolve to
// claims carrying their account and its bound addresses; the refused
// admin-token actor, an actor from another issuer or with no client id, and a
// subject-less device for an unbound address carry none; EmailMatch is never
// set there. On an Open hub every person's claims set EmailMatch and carry no
// account.
func TestClaimsCarryTheAccount(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	withAttestor(t, s)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	pinned, _, err := s.devices.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	adminMinted, _, err := s.devices.Mint("ci", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	unbound, _, err := s.devices.Mint("ci", "nobody@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	migrated, migratedDev, err := s.devices.Mint("ci", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.devices.Pin(migratedDev.ID, "sub-alice"); err != nil {
		t.Fatal(err)
	}
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)

	req := func(bearer string, cookie *http.Cookie, actor map[string]string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		for k, v := range actor {
			r.Header.Set(k, v)
		}
		return r
	}
	for _, c := range []struct {
		name        string
		r           *http.Request
		wantAccount string
	}{
		{"session", req("", alice, nil), "sub-alice"},
		{"pinned device", req(pinned, nil, nil), "sub-alice"},
		{"migration-pinned device", req(migrated, nil, nil), "sub-alice"},
		{"attestor actor from the hub's issuer", req(testAttestorToken, nil, attestedActor(s, "sub-alice", "alice@example.com")), "sub-alice"},
		{"attestor actor from another issuer", req(testAttestorToken, nil, withIssuer(actorOf("sub-alice", "alice@example.com"), "https://other.example/")), ""},
		{"attestor actor with no issuer", req(testAttestorToken, nil, actorOf("sub-alice", "alice@example.com")), ""},
		{"attestor actor with no client id", req(testAttestorToken, nil, clientlessActor(s, "sub-alice", "alice@example.com")), ""},
		{"subject-less device for a bound address", req(adminMinted, nil, nil), "sub-alice"},
		{"subject-less device for an unbound address", req(unbound, nil, nil), ""},
		{"refused admin-token actor", req("test-push-token", nil, attestedActor(s, "sub-alice", "alice@example.com")), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			claims, _, _ := s.resolveClaims(c.r)
			if claims.Account != c.wantAccount || claims.EmailMatch {
				t.Errorf("claims = %+v, want Account %q and no EmailMatch", claims, c.wantAccount)
			}
			wantAddrs := []string(nil)
			if c.wantAccount != "" {
				wantAddrs = []string{"alice@example.com"}
			}
			if !slices.Equal(claims.Addresses, wantAddrs) {
				t.Errorf("addresses = %v, want %v", claims.Addresses, wantAddrs)
			}
		})
	}

	// On an Open hub, even a device carrying the subject of a known account
	// resolves to no account.
	open, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	if open.accounts != nil {
		bindAccount(t, open, "sub-alice", "alice@example.com", true)
	}
	for _, sub := range []string{"", "sub-alice"} {
		dev, _, err := open.devices.Mint("laptop", "alice@example.com", sub)
		if err != nil {
			t.Fatal(err)
		}
		claims, _, _ := open.resolveClaims(req(dev, nil, nil))
		if !claims.EmailMatch || claims.Account != "" || claims.Addresses != nil {
			t.Errorf("Open hub device (subject %q) claims = %+v, want EmailMatch and no account", sub, claims)
		}
	}
}

// withIssuer returns actor with the token issuer header set to iss.
func withIssuer(actor map[string]string, iss string) map[string]string {
	out := maps.Clone(actor)
	out[actorHeaderIssuer] = iss
	return out
}

// attestedActor is an OAuth-plane actor whose token the hub's own issuer
// minted: the only forwarded actor taken for an account.
func attestedActor(s *Server, sub, email string) map[string]string {
	return withIssuer(actorOf(sub, email), s.hubCfg.oidcIssuer)
}

// clientlessActor is an actor with no client id, even with the hub's issuer
// named: its token identified no OAuth client.
func clientlessActor(s *Server, sub, email string) map[string]string {
	a := attestedActor(s, sub, email)
	delete(a, actorHeaderClientID)
	return a
}

// TestAttestorWritesNeedTheHubsIssuer: on an Accounts hub the attestor writes
// for a forwarded actor only when the actor's token came from the hub's own
// issuer and names its client, and the canvas records the actor's account. From
// another issuer, with none, or with no client id the actor is refused (#208)
// with a 403 that says why, and nothing is created.
func TestAttestorWritesNeedTheHubsIssuer(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	withAttestor(t, s)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	for _, c := range []struct {
		id      string
		actor   map[string]string
		wantMsg string
	}{
		{"attested", attestedActor(s, "sub-alice", "alice@example.com"), ""},
		{"foreign-issuer", withIssuer(actorOf("sub-alice", "alice@example.com"), "https://other.example/"), issuerActorRefusal},
		{"trailing-slash-issuer", withIssuer(actorOf("sub-alice", "alice@example.com"), s.hubCfg.oidcIssuer+"/"), issuerActorRefusal},
		{"no-issuer", actorOf("sub-alice", "alice@example.com"), issuerActorRefusal},
		{"no-client-id", clientlessActor(s, "sub-alice", "alice@example.com"), clientlessActorRefusal},
	} {
		t.Run(c.id, func(t *testing.T) {
			rec := attestorRequest(t, s, http.MethodPost, "/api/canvases", c.actor, `{"id":"`+c.id+`"}`)
			if c.wantMsg != "" {
				if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), c.wantMsg) {
					t.Errorf("create = %d (%s), want 403 %q", rec.Code, rec.Body.String(), c.wantMsg)
				}
				if canvas.Exists(s.canvasesDir, c.id) {
					t.Error("a refused actor created a canvas")
				}
				return
			}
			if rec.Code != http.StatusCreated {
				t.Fatalf("create = %d (%s), want 201", rec.Code, rec.Body.String())
			}
			owner, _, err := canvas.LoadOwnerGrants(s.metaDir, c.id)
			if err != nil {
				t.Fatal(err)
			}
			if owner != (canvas.Ref{Subject: "sub-alice", Address: "alice@example.com"}) {
				t.Errorf("owner = %+v, want alice@example.com with subject sub-alice", owner)
			}
		})
	}
}

// TestAttestedAccountWantsExactlyOneIssuer: an actor naming the hub's issuer
// alongside another, or the hub's issuer twice, is no account: which issuer
// minted its token is not known.
func TestAttestedAccountWantsExactlyOneIssuer(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	for name, issuers := range map[string][]string{
		"one":              {s.hubCfg.oidcIssuer},
		"hub's then other": {s.hubCfg.oidcIssuer, "https://other.example"},
		"other then hub's": {"https://other.example", s.hubCfg.oidcIssuer},
		"hub's twice":      {s.hubCfg.oidcIssuer, s.hubCfg.oidcIssuer},
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/canvases", nil)
		for k, v := range attestedActor(s, "sub-alice", "alice@example.com") {
			if k != actorHeaderIssuer {
				r.Header.Set(k, v)
			}
		}
		for _, iss := range issuers {
			r.Header.Add(actorHeaderIssuer, iss)
		}
		want := ""
		if len(issuers) == 1 {
			want = "sub-alice"
		}
		if got := s.attestedAccount(r, "sub-alice"); got != want {
			t.Errorf("%s: attestedAccount = %q, want %q", name, got, want)
		}
	}
}

// TestActorEmailIsDisplayOnly: on an Accounts hub an actor's asserted email
// matches nothing (#208). An attested actor asserting an address bound to
// another account is its own account and owns none of theirs; any other
// actor acts as no account at all (and the gate refuses it).
func TestActorEmailIsDisplayOnly(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	withAttestor(t, s)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	bindAccount(t, s, "sub-mallory", "mallory@example.com", true)
	alices := canvas.Ref{Address: "alice@example.com"}
	for name, c := range map[string]struct {
		actor       map[string]string
		wantAccount string
	}{
		"hub's issuer":     {attestedActor(s, "sub-mallory", "alice@example.com"), "sub-mallory"},
		"no issuer header": {actorOf("sub-mallory", "alice@example.com"), ""},
		"foreign issuer":   {withIssuer(actorOf("sub-mallory", "alice@example.com"), "https://other.example"), ""},
		"no client id":     {clientlessActor(s, "sub-mallory", "alice@example.com"), ""},
	} {
		r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		r.Header.Set("Authorization", "Bearer "+testAttestorToken)
		for k, v := range c.actor {
			r.Header.Set(k, v)
		}
		claims, _, _ := s.resolveClaims(r)
		if claims.Account != c.wantAccount {
			t.Errorf("%s: account = %q, want %q", name, claims.Account, c.wantAccount)
		}
		if claims.Is(alices) || claims.Is(canvas.Ref{Subject: "sub-alice", Address: "alice@example.com"}) {
			t.Errorf("%s: the actor matched alice@example.com's canvases", name)
		}
	}
}
