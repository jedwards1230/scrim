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
)

// createWithActor POSTs a canvas as a CF-forwarded actor: the admin push token
// bearer plus X-Scrim-Actor-* headers. Returns the response recorder.
func createWithActor(t *testing.T, s *Server, id, actorEmail string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/canvases", bytes.NewReader([]byte(`{"id":"`+id+`"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-push-token")
	req.Header.Set("X-Scrim-Actor-Email", actorEmail)
	req.Header.Set("X-Scrim-Actor-Id", "sub-"+actorEmail)
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

// TestCFActorOwnsCreatedCanvas proves #51 attribution: a canvas created with the
// admin push token AND verified X-Scrim-Actor-* headers is owned by the actor,
// not by admin.
func TestCFActorOwnsCreatedCanvas(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")

	rec := createWithActor(t, s, "actor-canvas", "alice@example.com")
	if rec.Code != http.StatusCreated {
		t.Fatalf("CF-actor create = %d, want 201 (body: %q)", rec.Code, rec.Body.String())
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

// TestCFActorCannotWriteOthersCanvas proves the CF actor acts AS itself, not as
// the admin superuser: it cannot write a canvas owned by another principal.
func TestCFActorCannotWriteOthersCanvas(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")

	// Alice (via CF actor) creates and owns a canvas.
	if rec := createWithActor(t, s, "alices", "alice@example.com"); rec.Code != http.StatusCreated {
		t.Fatalf("alice create = %d, want 201", rec.Code)
	}

	// Bob (via CF actor) tries to write it → 403 (not his).
	req := httptest.NewRequest(http.MethodPut, "/api/canvases/alices/files/x.html", bytes.NewReader([]byte("nope")))
	req.Header.Set("Authorization", "Bearer test-push-token")
	req.Header.Set("X-Scrim-Actor-Email", "bob@example.com")
	req.Header.Set("X-Scrim-Actor-Id", "sub-bob")
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("bob CF-actor write to alice's canvas = %d, want 403", rec.Code)
	}
}

// TestCFActorReadVisibility proves a CF actor's reads are private-by-default on
// an OIDC hub: an actor sees its own canvas in the gallery but not another
// actor's.
func TestCFActorReadVisibility(t *testing.T) {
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

// TestPartialForwardedActorIsRefused proves an admin bearer carrying ANY
// X-Scrim-Actor-* header but no actor email (or no actor id) is refused (403)
// rather than falling through to the admin superuser or slipping past
// agent-connection revocation, for reads and writes alike, and that
// the bare admin bearer (no actor headers) keeps working as the machine and
// recovery credential.
func TestPartialForwardedActorIsRefused(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")

	partials := []struct {
		name    string
		headers map[string]string
	}{
		{"id only", map[string]string{actorHeaderID: "sub-alice"}},
		{"empty email header", map[string]string{actorHeaderID: "sub-alice", actorHeaderEmail: ""}},
		{"whitespace email", map[string]string{actorHeaderID: "sub-alice", actorHeaderEmail: "  "}},
		{"groups only", map[string]string{actorHeaderGroups: "eng"}},
		{"client id only", map[string]string{actorHeaderClientID: "claude-desktop"}},
		{"email but no id", map[string]string{actorHeaderEmail: "alice@example.com"}},
		{"email and blank id", map[string]string{actorHeaderEmail: "alice@example.com", actorHeaderID: "  "}},
	}
	for _, p := range partials {
		t.Run(p.name, func(t *testing.T) {
			for _, method := range []string{http.MethodPost, http.MethodGet} {
				id := "partial-" + strings.ReplaceAll(p.name, " ", "-")
				var body *bytes.Reader
				if method == http.MethodPost {
					body = bytes.NewReader([]byte(`{"id":"` + id + `"}`))
				} else {
					body = bytes.NewReader(nil)
				}
				req := httptest.NewRequest(method, "/api/canvases", body)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer test-push-token")
				for k, v := range p.headers {
					req.Header[http.CanonicalHeaderKey(k)] = []string{v}
				}
				rec := httptest.NewRecorder()
				s.routes().ServeHTTP(rec, req)
				if rec.Code != http.StatusForbidden {
					t.Errorf("%s with partial actor = %d, want 403 (body: %q)", method, rec.Code, rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), "/api/") {
					t.Errorf("refusal body %q must not echo a path", rec.Body.String())
				}
				if canvas.Exists(s.canvasesDir, id) {
					t.Errorf("a partial actor created canvas %q", id)
				}
			}
		})
	}

	// The bare admin bearer, no actor headers at all: still the superuser.
	if rec := do(t, s, adminReq(http.MethodPost, "/api/canvases", []byte(`{"id":"bare-admin"}`))); rec.Code != http.StatusCreated {
		t.Fatalf("bare admin create = %d, want 201", rec.Code)
	}
	if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "bare-admin"); owner.Address != "admin" {
		t.Errorf("bare admin canvas owner = %q, want admin", owner)
	}
}
