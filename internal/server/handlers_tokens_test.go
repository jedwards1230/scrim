package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
)

// createCanvasWithToken creates a canvas via POST /api/canvases using a user
// bearer token, returning the response status.
func createCanvasWithToken(t *testing.T, s *Server, rawToken, id string) int {
	t.Helper()
	body := `{"id":"` + id + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/canvases", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+rawToken)
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec.Code
}

// TestUserTokenActsAsOwner proves a canvas created with a user token is owned
// by the token's owner, and that a second principal's token can neither see nor
// write it.
func TestUserTokenActsAsOwner(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)

	aliceToken := mintTokenViaStepUp(t, s, idp, alice, "sub-alice", "alice@example.com", url.Values{"name": {"alice-laptop"}})
	bobToken := mintTokenViaStepUp(t, s, idp, bob, "sub-bob", "bob@example.com", url.Values{"name": {"bob-laptop"}})

	// Alice's token creates a canvas -> owned by alice.
	if code := createCanvasWithToken(t, s, aliceToken, "acanvas"); code != http.StatusCreated {
		t.Fatalf("create with alice's token = %d, want 201", code)
	}
	owner, _, err := canvas.GetOwnerGrants(s.metaDir, "acanvas")
	if err != nil {
		t.Fatal(err)
	}
	if owner != "alice@example.com" {
		t.Errorf("canvas owner = %q, want alice@example.com", owner)
	}

	// Bob's token cannot see it in the list.
	req := httptest.NewRequest(http.MethodGet, "/api/canvases", nil)
	req.Header.Set("Authorization", "Bearer "+bobToken)
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob token list = %d, want 200", rec.Code)
	}
	var list []apiclient.CanvasResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Errorf("bob's token sees %d canvases, want 0 (alice's is private)", len(list))
	}

	// Bob's token cannot WRITE alice's canvas (PUT a file) -> 403.
	putReq := httptest.NewRequest(http.MethodPut, "/api/canvases/acanvas/files/x.html", bytes.NewReader([]byte("hi")))
	putReq.Header.Set("Authorization", "Bearer "+bobToken)
	putRec := httptest.NewRecorder()
	s.routes().ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusForbidden {
		t.Errorf("bob token PUT to alice's canvas = %d, want 403", putRec.Code)
	}

	// Alice's token CAN write her own canvas.
	putReq2 := httptest.NewRequest(http.MethodPut, "/api/canvases/acanvas/files/x.html", bytes.NewReader([]byte("hi")))
	putReq2.Header.Set("Authorization", "Bearer "+aliceToken)
	putRec2 := httptest.NewRecorder()
	s.routes().ServeHTTP(putRec2, putReq2)
	if putRec2.Code != http.StatusNoContent {
		t.Errorf("alice token PUT to her canvas = %d, want 204", putRec2.Code)
	}
}

// TestUserTokenAutoShareAppliedOnCreate proves a token minted with an
// auto_share policy applies its grants when the token creates a canvas -- so a
// grantee immediately sees it.
func TestUserTokenAutoShareAppliedOnCreate(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	// A token that auto-shares everything it creates with bob. Per-user
	// auto_share is the admin's JSON surface (the browser form offers only
	// "everyone"), so the admin mints it for alice.
	aliceToken := mintTokenAsAdmin(t, s,
		`{"name":"agent","owner_email":"alice@example.com","auto_share":[{"kind":"user","target":"bob@example.com"}]}`)

	if code := createCanvasWithToken(t, s, aliceToken, "shared"); code != http.StatusCreated {
		t.Fatalf("create = %d, want 201", code)
	}

	_, grants, err := canvas.GetOwnerGrants(s.metaDir, "shared")
	if err != nil {
		t.Fatal(err)
	}
	if len(grants) != 1 || grants[0].Kind != canvas.GrantUser || grants[0].Target != "bob@example.com" {
		t.Fatalf("auto-share grants = %+v, want a single bob user grant", grants)
	}
	if grants[0].CreatedBy != "alice@example.com" {
		t.Errorf("grant CreatedBy = %q, want alice@example.com", grants[0].CreatedBy)
	}

	// Bob (session) now sees the auto-shared canvas.
	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)
	if ids := listCanvasIDs(t, s, bob, ""); !contains(ids, "shared") {
		t.Errorf("bob's gallery = %v, want it to include the auto-shared canvas", ids)
	}
}

// TestTokenMintingRestrictedToSessions proves POST /api/tokens -- now the
// admin's minting endpoint -- refuses every other caller: a user-token
// principal (no privilege escalation), a browser session (which must step up
// through /tokens/mint instead), and an anonymous caller.
func TestTokenMintingRestrictedToSessions(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	aliceToken := mintTokenViaStepUp(t, s, idp, alice, "sub-alice", "alice@example.com", url.Values{"name": {"laptop"}})

	tests := []struct {
		name     string
		cookie   *http.Cookie
		bearer   string
		wantCode int
	}{
		{"user token (no escalation)", nil, aliceToken, http.StatusForbidden},
		{"browser session (must step up)", alice, "", http.StatusForbidden},
		{"anonymous", nil, "", http.StatusUnauthorized},
		{"admin push token", nil, "test-push-token", http.StatusCreated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/tokens", bytes.NewReader([]byte(`{"name":"x","owner_email":"alice@example.com"}`)))
			req.Header.Set("Content-Type", "application/json")
			if tt.cookie != nil {
				req.AddCookie(tt.cookie)
			}
			if tt.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tt.bearer)
			}
			rec := httptest.NewRecorder()
			s.routes().ServeHTTP(rec, req)
			if rec.Code != tt.wantCode {
				t.Errorf("POST /api/tokens = %d, want %d (body %q)", rec.Code, tt.wantCode, rec.Body.String())
			}
		})
	}
}

// TestTokenListAndRevoke proves a session lists and revokes its own tokens, and
// that a revoked token stops authorizing.
func TestTokenListAndRevoke(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	raw := mintTokenViaStepUp(t, s, idp, alice, "sub-alice", "alice@example.com", url.Values{"name": {"laptop"}})

	// List returns the token, with no hash/secret.
	listReq := httptest.NewRequest(http.MethodGet, "/api/tokens", nil)
	listReq.AddCookie(alice)
	listRec := httptest.NewRecorder()
	s.routes().ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/tokens = %d, want 200", listRec.Code)
	}
	if bytes.Contains(listRec.Body.Bytes(), []byte("hash")) || bytes.Contains(listRec.Body.Bytes(), []byte(raw)) {
		t.Error("token list leaked a hash or raw secret")
	}
	var listed []tokenResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("listed %d tokens, want 1", len(listed))
	}
	id := listed[0].ID

	// The token authorizes a create before revocation.
	if code := createCanvasWithToken(t, s, raw, "before"); code != http.StatusCreated {
		t.Fatalf("create before revoke = %d, want 201", code)
	}

	// Revoke it.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/tokens/"+id, nil)
	delReq.AddCookie(alice)
	delRec := httptest.NewRecorder()
	s.routes().ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/tokens/%s = %d, want 204", id, delRec.Code)
	}

	// After revocation the token no longer authorizes a write -> 401 (not a
	// valid credential anymore, and no session on the request).
	if code := createCanvasWithToken(t, s, raw, "after"); code != http.StatusUnauthorized {
		t.Errorf("create after revoke = %d, want 401 (token revoked)", code)
	}
}

// TestAdminPushTokenStillWrites is the no-regression guard: the global push
// token remains a full machine credential (writes any canvas), now as the
// admin/bootstrap credential.
func TestAdminPushTokenStillWrites(t *testing.T) {
	s, _, _ := newOIDCHub(t)

	// Admin creates a canvas -> owned by "admin".
	req := httptest.NewRequest(http.MethodPost, "/api/canvases", bytes.NewReader([]byte(`{"id":"legacy"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-push-token")
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin create = %d, want 201", rec.Code)
	}
	owner, _, err := canvas.GetOwnerGrants(s.metaDir, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if owner != "admin" {
		t.Errorf("admin-created canvas owner = %q, want admin", owner)
	}

	// Admin can write any canvas (superuser) -- including one it doesn't "own".
	if err := canvas.SetOwner(s.metaDir, "legacy", "someone@else.com"); err != nil {
		t.Fatal(err)
	}
	putReq := httptest.NewRequest(http.MethodPut, "/api/canvases/legacy/files/x.html", bytes.NewReader([]byte("hi")))
	putReq.Header.Set("Authorization", "Bearer test-push-token")
	putRec := httptest.NewRecorder()
	s.routes().ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusNoContent {
		t.Errorf("admin PUT to another's canvas = %d, want 204 (superuser)", putRec.Code)
	}
}
