package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/identity"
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
// person can see; since #192 only a legacy one the admin token is fixing) is flagged, while the same push on a non-OIDC hub or with a
// user token is not.
func TestCreatePushCopyReportOwnership(t *testing.T) {
	const adminToken = "test-push-token"

	oidcHub, auth, idp := newOIDCHub(t)
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	aliceToken := mintTokenViaStepUp(t, oidcHub, idp, alice, "sub-alice", "alice@example.com", url.Values{"name": {"agent"}})
	// An admin-minted device creates on an Accounts hub only for an address an
	// account is bound to: otherwise it acts as no account (admitAccountless).
	bindAccount(t, oidcHub, "sub-alice", "alice@example.com", true)
	adminMinted := mintDevice(t, oidcHub, "agent", "alice@example.com")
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

	seeded := func(c call, seed func(s *Server)) call {
		c.seed = seed
		return c
	}
	// overwriteOnto turns a copy into an overwrite of an existing target owned
	// by targetOwner.
	overwriteOnto := func(c call, targetOwner string) call {
		var body struct {
			To string `json:"to"`
		}
		if err := json.Unmarshal(c.body, &body); err != nil {
			t.Fatal(err)
		}
		c.body = []byte(`{"to":"` + body.To + `","overwrite":true}`)
		prev := c.seed
		c.seed = func(s *Server) {
			prev(s)
			ownedCanvas(t, s, body.To, targetOwner)
		}
		return c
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
		// The admin token only fixes existing canvases on an OIDC hub (it is
		// recovery-only there), so these rows push and copy onto a legacy
		// admin-owned canvas -- which is exactly when the warning matters.
		{
			name: "admin push on OIDC hub is unreachable", hub: oidcHub, bearer: adminToken,
			call:      seeded(push("adm-push"), func(s *Server) { ownedCanvas(t, s, "adm-push", "admin") }),
			wantOwner: "admin", wantEnforced: true, wantAdminOwned: true, wantOwnerOnly: true, wantUnreachable: true,
			wantSummary: "no signed-in person (owned by the hub admin token and not shared)",
		},
		{
			name: "admin copy of admin canvas on OIDC hub is unreachable", hub: oidcHub, bearer: adminToken,
			call:      overwriteOnto(copyOf("admin", "adm-src", "adm-copy"), "admin"),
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
			name: "admin-minted device push is owner-only (nothing auto-shared)", hub: oidcHub, bearer: adminMinted, call: push("alice-shared"),
			wantOwner: "alice@example.com", wantEnforced: true, wantOwnerOnly: true,
			wantSummary: "only alice@example.com",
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
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0, IdleTimeout: time.Hour, NoAuth: true, AllowHost: "example.com"}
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

// accountClaims are the claims of an Accounts-hub person: account sub with
// email as both its asserted address and its one bound address.
func accountClaims(sub, email string) identity.Claims {
	return identity.Claims{Subject: sub, Email: email, Account: sub, Addresses: []string{email}}
}

// TestOwnershipOfWithheldFromNonWriter pins the read-back's disclosure bound:
// the gate authorizes a push/copy before the handler's per-id lock, so in a
// race the canvas can belong to someone else by the time it is read back. The
// owner and visibility are reported only to a caller that may write the canvas
// as it now stands.
func TestOwnershipOfWithheldFromNonWriter(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")
	if err := canvas.AddGrant(s.metaDir, "alices", canvas.Grant{Kind: canvas.GrantUser, Target: "carol@example.com"}); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		claims identity.Claims
		wantOK bool
	}{
		{name: "owner sees it", claims: accountClaims("sub-alice", "alice@example.com"), wantOK: true},
		{name: "admin sees it", claims: identity.Claims{Admin: true}, wantOK: true},
		{name: "another principal does not", claims: accountClaims("sub-bob", "bob@example.com"), wantOK: false},
		{name: "a view-only grantee does not", claims: accountClaims("sub-carol", "carol@example.com"), wantOK: false},
		{name: "anonymous does not", claims: identity.Claims{}, wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o, ok := s.ownershipOf("alices", tt.claims)
			if ok != tt.wantOK {
				t.Fatalf("ownershipOf ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok && (o.Owner != "" || o.Visibility.Summary != "") {
				t.Errorf("withheld result still carries data: %+v", o)
			}
			if ok && o.Owner != "alice@example.com" {
				t.Errorf("owner = %q, want alice@example.com", o.Owner)
			}
		})
	}
}
