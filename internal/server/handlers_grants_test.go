package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// adminReq builds a machine-API request carrying the admin push token.
func adminReq(method, path string, body []byte) *http.Request {
	var r *http.Request
	if body != nil {
		r = httptest.NewRequest(method, path, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Header.Set("Authorization", "Bearer test-push-token")
	return r
}

func do(t *testing.T, s *Server, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, r)
	return rec
}

// TestGrantRoutesRoundTrip exercises the #52 hub grant routes directly: create a
// canvas, add user + link grants, list them (secret-free), then delete one.
func TestGrantRoutesRoundTrip(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")

	if rec := do(t, s, adminReq(http.MethodPost, "/api/canvases", []byte(`{"id":"c1"}`))); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d", rec.Code)
	}

	// User grant.
	if rec := do(t, s, adminReq(http.MethodPost, "/api/canvases/c1/grants", []byte(`{"kind":"user","target":"bob@example.com"}`))); rec.Code != http.StatusCreated {
		t.Fatalf("add user grant = %d (body %q)", rec.Code, rec.Body.String())
	}

	// Link grant returns a secret ONCE.
	rec := do(t, s, adminReq(http.MethodPost, "/api/canvases/c1/grants", []byte(`{"kind":"link"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("add link grant = %d", rec.Code)
	}
	var linkResp struct {
		Role       string `json:"role"`
		LinkID     string `json:"link_id"`
		LinkSecret string `json:"link_secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &linkResp); err != nil {
		t.Fatal(err)
	}
	if linkResp.LinkSecret == "" || linkResp.LinkID == "" || linkResp.Role != "viewer" {
		t.Fatal("link grant response must include id, secret and viewer role")
	}

	// List grants: owner=admin, two grants, and NO secret/hash in the payload.
	listRec := do(t, s, adminReq(http.MethodGet, "/api/canvases/c1/grants", nil))
	if listRec.Code != http.StatusOK {
		t.Fatalf("list grants = %d", listRec.Code)
	}
	body := listRec.Body.String()
	if bytes.Contains(listRec.Body.Bytes(), []byte(linkResp.LinkSecret)) {
		t.Error("list grants leaked the raw link secret")
	}
	if bytes.Contains(listRec.Body.Bytes(), []byte("link_secret_hash")) || bytes.Contains(listRec.Body.Bytes(), []byte(canvas.HashLinkSecret(linkResp.LinkSecret))) {
		t.Error("list grants leaked the link secret hash")
	}
	var listResp struct {
		Owner  string `json:"owner"`
		Grants []struct {
			Kind   string `json:"kind"`
			Role   string `json:"role"`
			LinkID string `json:"link_id"`
		} `json:"grants"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.Owner != "admin" {
		t.Errorf("owner = %q, want admin", listResp.Owner)
	}
	if len(listResp.Grants) != 2 {
		t.Fatalf("listed %d grants, want 2 (body %q)", len(listResp.Grants), body)
	}

	for _, grant := range listResp.Grants {
		if grant.Role != "viewer" {
			t.Errorf("%s role = %q, want viewer", grant.Kind, grant.Role)
		}
	}

	// Delete the link grant by its public id.
	if rec := do(t, s, adminReq(http.MethodDelete, "/api/canvases/c1/grants/"+linkResp.LinkID, nil)); rec.Code != http.StatusNoContent {
		t.Fatalf("delete link grant = %d", rec.Code)
	}
	// A second delete of the same ref is 404.
	if rec := do(t, s, adminReq(http.MethodDelete, "/api/canvases/c1/grants/"+linkResp.LinkID, nil)); rec.Code != http.StatusNotFound {
		t.Errorf("delete missing grant = %d, want 404", rec.Code)
	}
}

func TestGrantRoleUpdates(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "notes", "alice@example.com")
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	const path = "/api/canvases/notes/grants"
	for _, tc := range []struct {
		body   string
		status int
		role   string
	}{
		{`{"kind":"group","target":"eng","role":"commenter"}`, 201, "commenter"},
		{`{"kind":"group","target":"eng","role":"contributor"}`, 200, "contributor"},
		{`{"kind":"group","target":"eng"}`, 200, "contributor"},
		{`{"kind":"everyone","role":"contributor"}`, 400, "contributor"},
		{`{"kind":"link","role":"contributor"}`, 400, "contributor"},
		{`{"kind":"group","target":"eng","role":"editor"}`, 200, "editor"},
		{`{"kind":"group","target":"eng"}`, 200, "editor"}, // legacy client
		{`{"kind":"group","target":"eng","role":"owner"}`, 400, "editor"},
		{`{"kind":"link","role":"editor"}`, 400, "editor"},
		{`{"kind":"link","role":"commenter"}`, 400, "editor"},
		{`{"kind":"group","target":"eng","role":"viewer"}`, 200, "viewer"},
	} {
		rec := do(t, s, sessionReq(http.MethodPost, path, alice, []byte(tc.body)))
		if rec.Code != tc.status {
			t.Fatalf("POST %s = %d, want %d", tc.body, rec.Code, tc.status)
		}
		if rec.Code < 300 {
			var response struct{ Role string }
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || response.Role != tc.role {
				t.Errorf("POST %s returned role %q, %v; want %q", tc.body, response.Role, err, tc.role)
			}
		}
		list := do(t, s, sessionReq(http.MethodGet, path, alice, nil))
		var result struct {
			Grants []struct{ Kind, Target, Role string }
		}
		if err := json.Unmarshal(list.Body.Bytes(), &result); err != nil || len(result.Grants) != 1 {
			t.Fatalf("GET after %s: expected exactly one grant, got %s, %v", tc.body, list.Body, err)
		}
		if g := result.Grants[0]; g.Kind != "group" || g.Target != "eng" || g.Role != tc.role {
			t.Errorf("after %s: got %+v, want group eng %s", tc.body, g, tc.role)
		}
	}
}

func TestGrantCannotOutliveConcurrentDelete(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "notes", "alice@example.com")
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	s.hubCfg.beforeWriteLock = func([]string) {
		s.hubCfg.beforeWriteLock = nil
		if err := canvas.Delete(s.canvasesDir, s.metaDir, "notes"); err != nil {
			t.Fatal(err)
		}
	}
	rec := do(t, s, sessionReq(http.MethodPost, "/api/canvases/notes/grants", alice, []byte(`{"kind":"everyone","role":"editor"}`)))
	if rec.Code != http.StatusNotFound {
		t.Errorf("grant after delete = %d, want 404", rec.Code)
	}
	if found, err := canvas.HasRecord(s.metaDir, "notes"); err != nil || found {
		t.Fatalf("a grant recreated the deleted metadata: %v, %v", found, err)
	}
}

// TestListGrantsRedactedFromLinkOnlyViewer proves a share-link secret conveys a
// view of the CANVAS but not of its ACL (M1): an anonymous caller presenting a
// valid ?k=<secret> can see the canvas, yet a GET of its grants is refused
// (403) and discloses neither the owner nor any grantee -- while the owner
// (admin here) still enumerates the full list.
func TestListGrantsRedactedFromLinkOnlyViewer(t *testing.T) {
	s, _, _ := newOIDCHub(t)

	// A legacy admin-owned canvas: the admin token no longer creates on an
	// Accounts hub, but it still manages an existing canvas's grants.
	ownedCanvas(t, s, "c1", "admin")
	// A user grantee plus a share link: the ACL now names a real grantee we can
	// assert never leaks to the link-only viewer.
	if rec := do(t, s, adminReq(http.MethodPost, "/api/canvases/c1/grants", []byte(`{"kind":"user","target":"bob@example.com"}`))); rec.Code != http.StatusCreated {
		t.Fatalf("add user grant = %d", rec.Code)
	}
	rec := do(t, s, adminReq(http.MethodPost, "/api/canvases/c1/grants", []byte(`{"kind":"link"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("add link grant = %d", rec.Code)
	}
	var link struct {
		LinkSecret string `json:"link_secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &link); err != nil || link.LinkSecret == "" {
		t.Fatalf("link secret missing: %v (%s)", err, rec.Body.String())
	}

	// Write servable content so the link genuinely resolves to a canvas view.
	if err := os.WriteFile(filepath.Join(s.canvasesDir, "c1", "index.html"), []byte("<h1>hi</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The link secret DOES convey a view of the canvas itself.
	viewReq := httptest.NewRequest(http.MethodGet, "/c/c1/?k="+link.LinkSecret, nil)
	viewReq.Header.Set("Accept", "text/html")
	if rec := do(t, s, viewReq); rec.Code != http.StatusOK {
		t.Fatalf("link-only canvas view = %d, want 200 (link conveys canvas view)", rec.Code)
	}

	// ...but NOT the ACL: enumerating grants is refused, leaking neither the
	// owner nor the grantee.
	grantsRec := do(t, s, httptest.NewRequest(http.MethodGet, "/api/canvases/c1/grants?k="+link.LinkSecret, nil))
	if grantsRec.Code != http.StatusForbidden {
		t.Fatalf("link-only grants list = %d, want 403", grantsRec.Code)
	}
	if body := grantsRec.Body.String(); strings.Contains(body, "bob@example.com") || strings.Contains(body, "admin") {
		t.Errorf("link-only grants 403 leaked ACL content: %s", body)
	}

	// The owner-equivalent admin still enumerates the full ACL.
	if rec := do(t, s, adminReq(http.MethodGet, "/api/canvases/c1/grants", nil)); rec.Code != http.StatusOK {
		t.Errorf("admin grants list = %d, want 200", rec.Code)
	}
}

// TestDeviceSharesAsItsOwner proves a device may share its owner's canvas to
// any target its owner could: devices act fully as the person (#184), and the
// per-token allowance that used to bound this is gone. Another person's device
// still cannot share a canvas it does not own.
func TestDeviceSharesAsItsOwner(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")

	raw, _, err := s.devices.Mint("alice-laptop", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	bobRaw, _, err := s.devices.Mint("bob-laptop", "bob@example.com", "")
	if err != nil {
		t.Fatal(err)
	}

	// Alice's device creates her own canvas.
	createReq := httptest.NewRequest(http.MethodPost, "/api/canvases", bytes.NewReader([]byte(`{"id":"alices"}`)))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("Authorization", "Bearer "+raw)
	if rec := do(t, s, createReq); rec.Code != http.StatusCreated {
		t.Fatalf("alice device create = %d", rec.Code)
	}

	tests := []struct {
		name    string
		bearer  string
		payload string
		want    int
	}{
		{"user target", raw, `{"kind":"user","target":"bob@example.com"}`, http.StatusCreated},
		{"any other user target", raw, `{"kind":"user","target":"eve@example.com"}`, http.StatusCreated},
		{"group target", raw, `{"kind":"group","target":"eng"}`, http.StatusCreated},
		{"everyone", raw, `{"kind":"everyone"}`, http.StatusCreated},
		{"share link", raw, `{"kind":"link"}`, http.StatusCreated},
		{"another person's device", bobRaw, `{"kind":"everyone"}`, http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/canvases/alices/grants", bytes.NewReader([]byte(tt.payload)))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer "+tt.bearer)
			if code := do(t, s, r).Code; code != tt.want {
				t.Errorf("grant = %d, want %d", code, tt.want)
			}
		})
	}
}

func TestGrantUserRoleAndRemovalFollowEmailBinding(t *testing.T) {
	f := newStorageFixture(t)
	const grants = "/api/canvases/other/grants"
	const file = "/api/canvases/other/files/index.html"
	post := func(body string, status int) {
		t.Helper()
		mustStatus(t, "grant", f.owner.do(t, f.s, "POST", grants, body), status)
	}
	post(`{"kind":"user","target":"   ","role":"editor"}`, 400)
	post(`{"kind":"user","target":" Bob@Example.COM ","role":"editor"}`, 201)
	_, rows, err := canvas.LoadOwnerGrants(f.s.metaDir, "other")
	if err != nil || len(rows) != 1 || rows[0].Target != "bob@example.com" || rows[0].TargetSubject != "sub-bob" {
		t.Fatalf("unexpected grant: %+v (%v)", rows, err)
	}
	bob := f.granteeToken
	bob.headers = map[string]string{"If-Match": contentETag(t, bob.do(t, f.s, "GET", file, ""))}
	mustStatus(t, "editor saves", bob.do(t, f.s, "PUT", file, "saved"), 204)
	post(`{"kind":"user","target":"bOB@example.com","role":"contributor"}`, 200)
	mustStatus(t, "contributor can read files", f.granteeToken.do(t, f.s, "GET", file, ""), 200)
	mustStatus(t, "contributor cannot edit files", f.granteeToken.do(t, f.s, "PUT", file, "late"), 403)
	// A second legacy row once could keep Editor access after a downgrade.
	if err := canvas.AddGrant(f.s.metaDir, "other", canvas.Grant{Kind: canvas.GrantUser, Target: "  BOB@example.com", Role: canvas.RoleEditor}); err != nil {
		t.Fatal(err)
	}
	post(`{"kind":"user","target":"bob@example.com","role":"viewer"}`, 200)
	mustStatus(t, "legacy downgrade", f.granteeToken.do(t, f.s, "PUT", file, "late"), 403)
	mustStatus(t, "no remaining editor", f.ownerToken.do(t, f.s, "PUT", file, "solo"), 204)
	post(`{"kind":"user","target":"Bob@example.com","role":"editor"}`, 200)
	mustStatus(t, "revoke", f.owner.do(t, f.s, "DELETE", grants+"/BOB@EXAMPLE.COM?kind=user", ""), 204)
	mustStatus(t, "revoked", f.granteeToken.do(t, f.s, "GET", file, ""), 404)
}

func TestGrantExactLabels(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	ownedCanvas(t, s, "c", "admin")
	const path = "/api/canvases/c/grants"
	for _, kind := range []string{"group", "user"} {
		mustStatus(t, "grant", do(t, s, adminReq("POST", path, []byte(`{"kind":"`+kind+`","target":"Bob","role":"editor"}`))), 201)
		mustStatus(t, "different case", do(t, s, adminReq("DELETE", path+"/bob?kind="+kind, nil)), 404)
	}
}
