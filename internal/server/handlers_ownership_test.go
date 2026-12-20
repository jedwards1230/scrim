package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
)

// bearerDo sends method+path with a bearer token and an optional body through
// the full hub handler.
func bearerDo(t *testing.T, s *Server, method, path, bearer, contentType string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

// ownershipFields is the additive owner + visibility pair every create/push/
// copy response carries on a hub.
type ownershipFields struct {
	Owner      string                `json:"owner"`
	Visibility *apiclient.Visibility `json:"visibility"`
}

// TestCreatePushCopyReportOwnership proves the hub's create, push, and copy
// responses all report who owns the new canvas and who can see it -- and that
// the admin-token case on an OIDC hub (the motivating bug: a canvas no signed-in
// person can see) is flagged, while the same push on a non-OIDC hub or with a
// user token is not.
func TestCreatePushCopyReportOwnership(t *testing.T) {
	const adminToken = "test-push-token"

	oidcHub, auth, idp := newOIDCHub(t)
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	aliceToken := mintTokenViaSession(t, oidcHub, alice, `{"name":"agent"}`)
	sharingToken := mintTokenViaSession(t, oidcHub, alice,
		`{"name":"sharing","auto_share":[{"kind":"user","target":"bob@example.com"}]}`)
	plainHub, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")

	tarBody := buildTar(t, []tarEntry{regFile("index.html", "<p>hi</p>")})

	type call struct {
		method, path, contentType string
		body                      []byte
		seed                      func(s *Server) // creates a copy source, if any
	}
	push := func(id string) call {
		return call{method: http.MethodPost, path: "/api/push/" + id, contentType: "application/x-tar", body: tarBody}
	}
	create := func(id string) call {
		return call{method: http.MethodPost, path: "/api/canvases", contentType: "application/json", body: []byte(`{"id":"` + id + `"}`)}
	}
	copyOf := func(srcOwner, from, to string) call {
		return call{
			method: http.MethodPost, path: "/api/canvases/" + from + "/copy", contentType: "application/json",
			body: []byte(`{"to":"` + to + `"}`),
			seed: func(s *Server) { ownedCanvas(t, s, from, srcOwner) },
		}
	}

	tests := []struct {
		name            string
		hub             *Server
		bearer          string
		call            call
		wantOwner       string
		wantEnforced    bool
		wantAdminOwned  bool
		wantOwnerOnly   bool
		wantKinds       []string
		wantUnreachable bool
		wantSummary     string
	}{
		{
			name: "admin push on OIDC hub is unreachable", hub: oidcHub, bearer: adminToken, call: push("adm-push"),
			wantOwner: "admin", wantEnforced: true, wantAdminOwned: true, wantOwnerOnly: true, wantUnreachable: true,
			wantSummary: "no signed-in person (owned by the hub admin token and not shared)",
		},
		{
			name: "admin create on OIDC hub is unreachable", hub: oidcHub, bearer: adminToken, call: create("adm-create"),
			wantOwner: "admin", wantEnforced: true, wantAdminOwned: true, wantOwnerOnly: true, wantUnreachable: true,
			wantSummary: "no signed-in person (owned by the hub admin token and not shared)",
		},
		{
			name: "admin copy of admin canvas on OIDC hub is unreachable", hub: oidcHub, bearer: adminToken,
			call:      copyOf("admin", "adm-src", "adm-copy"),
			wantOwner: "admin", wantEnforced: true, wantAdminOwned: true, wantOwnerOnly: true, wantUnreachable: true,
			wantSummary: "no signed-in person (owned by the hub admin token and not shared)",
		},
		{
			name: "user-token push on OIDC hub is owner-only", hub: oidcHub, bearer: aliceToken, call: push("alice-push"),
			wantOwner: "alice@example.com", wantEnforced: true, wantOwnerOnly: true,
			wantSummary: "only alice@example.com",
		},
		{
			name: "user-token create on OIDC hub is owner-only", hub: oidcHub, bearer: aliceToken, call: create("alice-create"),
			wantOwner: "alice@example.com", wantEnforced: true, wantOwnerOnly: true,
			wantSummary: "only alice@example.com",
		},
		{
			name: "auto-share token push reports the grant", hub: oidcHub, bearer: sharingToken, call: push("alice-shared"),
			wantOwner: "alice@example.com", wantEnforced: true, wantKinds: []string{"user"},
			wantSummary: "alice@example.com and bob@example.com",
		},
		{
			name: "user-token copy reports the copy's owner", hub: oidcHub, bearer: aliceToken,
			call:      copyOf("alice@example.com", "alice-src", "alice-copy"),
			wantOwner: "alice@example.com", wantEnforced: true, wantOwnerOnly: true,
			wantSummary: "only alice@example.com",
		},
		{
			name: "admin push on non-OIDC hub is not enforced", hub: plainHub, bearer: adminToken, call: push("plain-push"),
			wantOwner: "admin", wantAdminOwned: true, wantOwnerOnly: true,
			wantSummary: "anyone allowed to browse this hub (it has no sign-in, so canvases are not private)",
		},
		{
			name: "admin create on non-OIDC hub is not enforced", hub: plainHub, bearer: adminToken, call: create("plain-create"),
			wantOwner: "admin", wantAdminOwned: true, wantOwnerOnly: true,
			wantSummary: "anyone allowed to browse this hub (it has no sign-in, so canvases are not private)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.call.seed != nil {
				tt.call.seed(tt.hub)
			}
			rec := bearerDo(t, tt.hub, tt.call.method, tt.call.path, tt.bearer, tt.call.contentType, tt.call.body)
			if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
				t.Fatalf("%s %s = %d, want 2xx (body: %q)", tt.call.method, tt.call.path, rec.Code, rec.Body.String())
			}
			var got ownershipFields
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decoding response: %v", err)
			}
			if got.Owner != tt.wantOwner {
				t.Errorf("owner = %q, want %q", got.Owner, tt.wantOwner)
			}
			v := got.Visibility
			if v == nil {
				t.Fatalf("response has no visibility: %s", rec.Body.String())
			}
			if v.Enforced != tt.wantEnforced || v.AdminOwned != tt.wantAdminOwned || v.OwnerOnly != tt.wantOwnerOnly {
				t.Errorf("visibility = %+v, want enforced=%v admin_owned=%v owner_only=%v",
					*v, tt.wantEnforced, tt.wantAdminOwned, tt.wantOwnerOnly)
			}
			if !reflect.DeepEqual(v.GrantKinds, tt.wantKinds) {
				t.Errorf("grant_kinds = %v, want %v", v.GrantKinds, tt.wantKinds)
			}
			if v.Unreachable() != tt.wantUnreachable {
				t.Errorf("Unreachable() = %v, want %v", v.Unreachable(), tt.wantUnreachable)
			}
			if v.Summary != tt.wantSummary {
				t.Errorf("summary = %q, want %q", v.Summary, tt.wantSummary)
			}
		})
	}
}

// TestPushResponseKeepsExistingFields guards the additive contract: the push
// response's id/url are exactly what they were.
func TestPushResponseKeepsExistingFields(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	rec := bearerDo(t, s, http.MethodPost, "/api/push/keep", "test-push-token", "application/x-tar",
		buildTar(t, []tarEntry{regFile("index.html", "x")}))
	if rec.Code != http.StatusOK {
		t.Fatalf("push = %d (body %q)", rec.Code, rec.Body.String())
	}
	var got struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != "keep" || got.URL != "/c/keep/" {
		t.Errorf("push response id/url = %q/%q, want keep and /c/keep/", got.ID, got.URL)
	}
}

// TestDefaultDaemonCreateHasNoVisibility upholds the hard invariant: the
// default daemon's create response gains no visibility field.
func TestDefaultDaemonCreateHasNoVisibility(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0, IdleTimeout: time.Hour, NoAuth: true}
	s := New(cfg)
	req := httptest.NewRequest(http.MethodPost, "/api/canvases", bytes.NewReader([]byte(`{"id":"local"}`)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d (body %q)", rec.Code, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"visibility", "owner"} {
		if _, ok := raw[k]; ok {
			t.Errorf("default daemon create response carries %q: %s", k, rec.Body.String())
		}
	}
	if !canvas.Exists(s.canvasesDir, "local") {
		t.Error("canvas was not created")
	}
}
