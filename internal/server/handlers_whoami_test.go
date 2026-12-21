package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func whoami(t *testing.T, s *Server, bearer, remoteAddr string) (*httptest.ResponseRecorder, whoamiResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, whoamiPath, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	var got whoamiResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
	}
	return rec, got
}

// TestWhoami: a device bearer learns whose device it is; the admin push token
// is named as such; anything else is a 401.
func TestWhoami(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	tok := mintTokenAsAdmin(t, s, `{"name":"ci laptop","owner_email":"alice@example.com"}`)

	rec, got := whoami(t, s, tok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("whoami(device) = %d (body %q)", rec.Code, rec.Body.String())
	}
	if got.Kind != "device" || got.HubMode != HubModeAccounts || got.Account == nil || got.Account.Email != "alice@example.com" ||
		got.Device == nil || got.Device.Name != "ci laptop" || got.Device.ExpiresAt == nil {
		t.Errorf("whoami(device) = %+v", got)
	}
	if strings.Contains(rec.Body.String(), tok) {
		t.Error("whoami echoed the token")
	}

	if rec, got := whoami(t, s, "test-push-token", ""); rec.Code != http.StatusOK || got.Kind != "admin" || got.Account != nil {
		t.Errorf("whoami(admin) = %d %+v", rec.Code, got)
	}
	if rec, _ := whoami(t, s, "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("whoami(anonymous) = %d, want 401", rec.Code)
	}
	if rec, _ := whoami(t, s, "not-a-token", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("whoami(garbage bearer) = %d, want 401", rec.Code)
	}

	// A browser session is not a bearer and has no device to describe.
	idp.Subject, idp.Email = "sub-alice", "alice@example.com"
	sess := idp.Login(t, auth, "/")
	req := httptest.NewRequest(http.MethodGet, whoamiPath, nil)
	req.AddCookie(sess)
	srec := httptest.NewRecorder()
	s.routes().ServeHTTP(srec, req)
	if srec.Code != http.StatusUnauthorized {
		t.Errorf("whoami(session) = %d, want 401", srec.Code)
	}
}

// TestWhoamiOnOpenHubIgnoresTheCIDRGate: on an Open hub a device bearer is
// answered on the bearer plane, from outside the read allowlist too, exactly
// as its writes are.
func TestWhoamiOnOpenHubIgnoresTheCIDRGate(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"10.0.0.0/8"}, "")
	tok := mintTokenAsAdmin(t, s, `{"name":"ci","owner_email":"bob@example.com"}`)
	rec, got := whoami(t, s, tok, "203.0.113.9:5555")
	if rec.Code != http.StatusOK || got.Kind != "device" || got.HubMode != HubModeOpen || got.Account.Email != "bob@example.com" {
		t.Fatalf("whoami(device) on an Open hub from outside --allow = %d %+v (body %q)", rec.Code, got, rec.Body.String())
	}
	if rec, _ := whoami(t, s, "", "203.0.113.9:5555"); rec.Code != http.StatusUnauthorized {
		t.Errorf("whoami(anonymous) on an Open hub = %d, want 401", rec.Code)
	}
}

func deviceLogout(t *testing.T, s *Server, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, deviceLogoutPath, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

// TestDeviceLogoutRevokesOnlyItself: POST /api/logout revokes the presenting
// device and nothing else, and a device has no route to revoke another --
// not even one of the same person's.
func TestDeviceLogoutRevokesOnlyItself(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	mine := mintTokenAsAdmin(t, s, `{"name":"laptop","owner_email":"alice@example.com"}`)
	sibling := mintTokenAsAdmin(t, s, `{"name":"desktop","owner_email":"alice@example.com"}`)
	other := mintTokenAsAdmin(t, s, `{"name":"bobs","owner_email":"bob@example.com"}`)
	_, siblingInfo := whoami(t, s, sibling, "")
	_, otherInfo := whoami(t, s, other, "")

	// A device cannot revoke another device through the token routes.
	for _, id := range []string{siblingInfo.Device.ID, otherInfo.Device.ID} {
		rec := bearerDo(t, s, http.MethodDelete, "/api/tokens/"+id, mine, "", nil)
		if rec.Code != http.StatusForbidden {
			t.Errorf("device DELETE /api/tokens/%s = %d, want 403", id, rec.Code)
		}
	}

	if rec := deviceLogout(t, s, mine); rec.Code != http.StatusNoContent {
		t.Fatalf("POST %s = %d (body %q)", deviceLogoutPath, rec.Code, rec.Body.String())
	}
	if rec, _ := whoami(t, s, mine, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("whoami after logout = %d, want 401 (revoked)", rec.Code)
	}
	for name, tok := range map[string]string{"sibling": sibling, "other": other} {
		if rec, _ := whoami(t, s, tok, ""); rec.Code != http.StatusOK {
			t.Errorf("%s device after the first logged out = %d, want still 200", name, rec.Code)
		}
	}
	// Logging out twice: the token is dead, so the second call is a 401.
	if rec := deviceLogout(t, s, mine); rec.Code != http.StatusUnauthorized {
		t.Errorf("second logout = %d, want 401", rec.Code)
	}
	if rec := deviceLogout(t, s, "test-push-token"); rec.Code != http.StatusBadRequest {
		t.Errorf("admin logout = %d, want 400", rec.Code)
	}
	if rec := deviceLogout(t, s, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous logout = %d, want 401", rec.Code)
	}
}

// TestBearerlessWriteTellsClientToLogIn: a machine write without a bearer --
// what an old client sends when it has no token -- is refused with a body that
// points at scrim login.
func TestBearerlessWriteTellsClientToLogIn(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	req := httptest.NewRequest(http.MethodPost, "/api/push/demo", strings.NewReader(""))
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bearer-less push = %d, want 401", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "scrim login --hub") {
		t.Errorf("bearer-less push body = %q, want it to point at scrim login", body)
	}

	rec2 := httptest.NewRecorder()
	writeNeedsLogin(rec2, http.StatusForbidden, "forbidden: the admin push token cannot create canvases here")
	if rec2.Code != http.StatusForbidden || !strings.Contains(rec2.Body.String(), "scrim login --hub") {
		t.Errorf("writeNeedsLogin = %d %q", rec2.Code, rec2.Body.String())
	}
}
