package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
)

// openHubWithAttestor is an Open hub (no OIDC, no accounts) with the test
// attestor configured.
func openHubWithAttestor(t *testing.T) *Server {
	t.Helper()
	s, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "") // httptest's RemoteAddr is 192.0.2.1
	return withAttestor(t, s)
}

// TestForwardedActorOwnsCreatedCanvas proves #51 attribution on an Open hub: a
// canvas created through the attestor for an actor is owned by that actor.
func TestForwardedActorOwnsCreatedCanvas(t *testing.T) {
	s := openHubWithAttestor(t)

	rec := attestorRequest(t, s, http.MethodPost, "/api/canvases", actorOf("sub-alice", "alice@example.com"), `{"id":"actor-canvas"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("forwarded-actor create = %d, want 201 (body: %q)", rec.Code, rec.Body.String())
	}
	var got apiclient.CanvasResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Owner != "alice@example.com" {
		t.Errorf("owner in response = %q, want alice@example.com", got.Owner)
	}
	owner, _, err := canvas.GetOwnerGrants(s.metaDir, "actor-canvas")
	if err != nil {
		t.Fatal(err)
	}
	if owner.Address != "alice@example.com" {
		t.Errorf("stored owner = %q, want alice@example.com (not admin)", owner)
	}
}

// TestForwardedActorCannotWriteOthersCanvas proves a forwarded actor acts AS
// itself: on an Open hub it cannot write a canvas another person owns.
func TestForwardedActorCannotWriteOthersCanvas(t *testing.T) {
	s := openHubWithAttestor(t)

	if rec := attestorRequest(t, s, http.MethodPost, "/api/canvases", actorOf("sub-alice", "alice@example.com"), `{"id":"alices"}`); rec.Code != http.StatusCreated {
		t.Fatalf("alice create = %d, want 201", rec.Code)
	}
	if rec := attestorRequest(t, s, http.MethodPut, "/api/canvases/alices/files/x.html", actorOf("sub-bob", "bob@example.com"), "nope"); rec.Code != http.StatusForbidden {
		t.Errorf("bob's write to alice's canvas = %d, want 403", rec.Code)
	}
}

// TestForwardedActorWithoutAClientOnAnOpenHub: a token that names no OAuth
// client still speaks for its person on an Open hub, as that person's
// client-less agent connection. (An Accounts hub refuses it, see
// TestActorNeedsOneHubSignIn.)
func TestForwardedActorWithoutAClientOnAnOpenHub(t *testing.T) {
	s := openHubWithAttestor(t)
	alice := actorOf("sub-alice", "alice@example.com")
	delete(alice, actorHeaderClientID)

	if rec := attestorRequest(t, s, http.MethodPost, "/api/canvases", alice, `{"id":"alices"}`); rec.Code != http.StatusCreated {
		t.Fatalf("client-less actor create = %d (%s), want 201", rec.Code, rec.Body)
	}
	recs, err := s.agents.List("sub-alice")
	if err != nil || len(recs) != 1 || recs[0].ClientID != "" {
		t.Errorf("agent connections = %+v (%v), want one with no client id", recs, err)
	}
}

// TestForwardedActorReadVisibility proves a forwarded actor's reads are private-by-default on
// an OIDC hub: an actor sees its own canvas in the gallery but not another
// actor's.
func TestForwardedActorReadVisibility(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	withAttestor(t, s)
	// On an Accounts hub an actor arrives through the attestor and acts as an
	// account that has signed in (#208); alice's canvas is seeded.
	ownedCanvas(t, s, "alices", "alice@example.com")
	bindAccount(t, s, "sub-alice@example.com", "alice@example.com", true)
	bindAccount(t, s, "sub-bob@example.com", "bob@example.com", true)

	listAs := func(actorEmail string) []string {
		req := httptest.NewRequest(http.MethodGet, "/api/canvases", nil)
		req.Header.Set("Authorization", "Bearer "+testAttestorToken)
		for k, v := range attestedActor(s, "sub-"+actorEmail, actorEmail) {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("list as %s = %d, want 200", actorEmail, rec.Code)
		}
		var got []apiclient.CanvasResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(got))
		for _, c := range got {
			ids = append(ids, c.ID)
		}
		return ids
	}

	if ids := listAs("alice@example.com"); len(ids) != 1 || ids[0] != "alices" {
		t.Errorf("alice actor gallery = %v, want [alices]", ids)
	}
	if ids := listAs("bob@example.com"); len(ids) != 0 {
		t.Errorf("bob actor gallery = %v, want empty (private by default)", ids)
	}
}

// TestAdminBearerWithActorHeadersIsRefused proves the admin push token never
// speaks for a person (#215): with any X-Scrim-Actor-* header -- a complete
// actor, a partial one, an empty value, or a header this hub does not know --
// every read, write, grant and delete is 403 with a message naming the
// attestor, on both hub modes, and nothing changes. The bare bearer keeps
// doing the same things.
func TestAdminBearerWithActorHeadersIsRefused(t *testing.T) {
	hubs := []struct {
		name string
		new  func(t *testing.T) *Server
	}{
		{"open hub", openHubWithAttestor},
		{"accounts hub", func(t *testing.T) *Server {
			s, _, _ := newOIDCHub(t)
			bindAccount(t, s, "sub-alice", "alice@example.com", true)
			return withAttestor(t, s)
		}},
	}
	requests := []struct {
		name, method, path, body string
		bare                     int // the bare admin bearer's answer
	}{
		{"list canvases", http.MethodGet, "/api/canvases", "", http.StatusOK},
		{"read status", http.MethodGet, "/api/status", "", http.StatusOK},
		{"read a file", http.MethodGet, "/api/canvases/notes/files/index.html", "", http.StatusOK},
		{"read the grants", http.MethodGet, "/api/canvases/notes/grants", "", http.StatusOK},
		{"view the canvas", http.MethodGet, "/c/notes/", "", http.StatusOK},
		{"write a file", http.MethodPut, "/api/canvases/notes/files/index.html", "changed", http.StatusNoContent},
		{"add a grant", http.MethodPost, "/api/canvases/notes/grants", `{"kind":"user","target":"bob@example.com"}`, http.StatusCreated},
		{"remove a grant", http.MethodDelete, "/api/canvases/notes/grants/carol@example.com", "", http.StatusNoContent},
		{"snapshot", http.MethodPost, "/api/canvases/notes/snapshots", `{"label":"x"}`, http.StatusCreated},
		{"write stored data", http.MethodPut, "/api/canvases/notes/data/shared/k", `1`, http.StatusNoContent},
		{"delete the canvas", http.MethodDelete, "/api/canvases/notes", "", http.StatusNoContent},
	}
	actors := []struct {
		name    string
		headers map[string]string
	}{
		{"complete actor", map[string]string{actorHeaderID: "sub-alice", actorHeaderEmail: "alice@example.com", actorHeaderClientID: "claude-desktop"}},
		{"id only", map[string]string{actorHeaderID: "sub-alice"}},
		{"email only", map[string]string{actorHeaderEmail: "alice@example.com"}},
		{"empty email", map[string]string{actorHeaderEmail: ""}},
		{"groups only", map[string]string{actorHeaderGroups: "eng"}},
		{"client id only", map[string]string{actorHeaderClientID: "claude-desktop"}},
		{"issuer only", map[string]string{actorHeaderIssuer: "https://idp.example"}},
		{"unknown actor header", map[string]string{"X-Scrim-Actor-Anything": "x"}},
	}
	seed := func(t *testing.T, s *Server) {
		t.Helper()
		ownedCanvas(t, s, "notes", "alice@example.com")
		if err := canvas.AddGrant(s.metaDir, "notes", canvas.Grant{Kind: canvas.GrantUser, Target: "carol@example.com"}); err != nil {
			t.Fatal(err)
		}
	}
	send := func(s *Server, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-push-token")
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		return rec
	}
	for _, h := range hubs {
		t.Run(h.name, func(t *testing.T) {
			s := h.new(t)
			seed(t, s)
			before := readCanvasFile(t, s, "notes", "index.html")
			for _, a := range actors {
				for _, r := range requests {
					rec := send(s, r.method, r.path, r.body, a.headers)
					if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "attestor") {
						t.Errorf("%s, %s: %d (%s), want 403 naming the attestor", a.name, r.name, rec.Code, rec.Body)
					}
				}
				rec := send(s, http.MethodPost, "/api/canvases", `{"id":"made"}`, a.headers)
				if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "attestor") {
					t.Errorf("%s, create: %d (%s), want 403 naming the attestor", a.name, rec.Code, rec.Body)
				}
			}
			if canvas.Exists(s.canvasesDir, "made") {
				t.Error("a refused request created a canvas")
			}
			if got := readCanvasFile(t, s, "notes", "index.html"); got != before {
				t.Errorf("a refused write changed the file to %q", got)
			}
			if _, grants, err := canvas.GetOwnerGrants(s.metaDir, "notes"); err != nil || len(grants) != 1 || grants[0].Target != "carol@example.com" {
				t.Errorf("grants after refused writes = %+v (%v), want carol's alone", grants, err)
			}

			// The same requests on the bare bearer: still the recovery credential.
			for _, r := range requests {
				if rec := send(s, r.method, r.path, r.body, nil); rec.Code != r.bare {
					t.Errorf("bare admin, %s: %d (%s), want %d", r.name, rec.Code, rec.Body, r.bare)
				}
			}
		})
	}
}

// readCanvasFile reads one file of a canvas from disk.
func readCanvasFile(t *testing.T, s *Server, id, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.canvasesDir, id, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestExemptRoutesReadNoActor: the routes the gate exempts answer everyone, so
// they are served before the admin-with-actor refusal. They must take nothing
// from the credential either: the answer is the anonymous one.
func TestExemptRoutesReadNoActor(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	ed, err := editor()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{openAPISpecPath, healthzPath, readyzPath, loggedOutPath, ed.path} {
		t.Run(p, func(t *testing.T) {
			anon := apiRequest(t, s, http.MethodGet, p, apiCreds{}, "")
			actor := apiRequest(t, s, http.MethodGet, p, apiCreds{bearer: "test-push-token", actorSub: "sub-alice", actorEmail: "alice@example.com"}, "")
			if anon.Code != http.StatusOK || actor.Code != anon.Code || actor.Body.String() != anon.Body.String() {
				t.Errorf("admin bearer with an actor = %d, anonymous = %d; want the same 200 and body", actor.Code, anon.Code)
			}
		})
	}
}
