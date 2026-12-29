package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/device"
)

// Raw tokens for internal/device/testdata/usertoken-v0.json, a file written by
// the user-token store this PR replaces. omp-desktop-1 and omp-paseo-daemon
// stand in for the tokens deployed for omp and Paseo.
const (
	legacyDesktopToken = "6U3RqTc3mJBvpQr5exYuLD-gyiDMmF_xCmpvP1u-RUc"
	legacyPaseoToken   = "fxupW1N2teDGwUUyhtFLIIm6gH6fgrhXbALjk4I232I"
	legacyRevokedToken = "fhXCp8XeykU0lfg4HgIsa117hSbOWBUX_cX-Not3s9w"
)

// newHubWithTokensFile starts a non-OIDC hub whose meta dir already holds a
// tokens.json with the given content, as a hub upgraded in place would.
func newHubWithTokensFile(t *testing.T, content []byte) *Server {
	t.Helper()
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0, IdleTimeout: time.Hour, NoAuth: true}
	if err := os.MkdirAll(cfg.MetaDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.MetaDir(), "tokens.json"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewHub(cfg, HubOptions{PushToken: "test-push-token", AllowCIDRs: []string{"127.0.0.0/8"}})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	return s
}

// legacyTokensFile returns the pre-upgrade fixture with its timestamps moved
// to just before now, so the devices it holds are inside their idle window
// whenever the test runs. Everything else -- ids, hashes, owners, and the
// removed auto_share / allowed_grant_targets fields -- is the fixture's own.
func legacyTokensFile(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "device", "testdata", "usertoken-v0.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recs []map[string]any
	if err := json.Unmarshal(data, &recs); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, rec := range recs {
		rec["created_at"] = now.Add(-30 * 24 * time.Hour).Format(time.RFC3339)
		if _, ok := rec["last_used"]; ok {
			rec["last_used"] = now.Add(-time.Hour).Format(time.RFC3339)
		}
	}
	out, err := json.Marshal(recs)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte("allowed_grant_targets")) || !bytes.Contains(out, []byte("auto_share")) {
		t.Fatal("fixture no longer carries the removed fields it exists to exercise")
	}
	return out
}

func bearerReq(method, path, bearer string, body []byte) *http.Request {
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("Authorization", "Bearer "+bearer)
	return r
}

// TestLegacyUserTokensWorkAsDevices is the upgrade guarantee: a hub started on
// a token file written before the device store keeps authenticating the
// tokens already deployed, as their owners, with no re-mint -- and the
// removed auto_share / allowance fields have no effect (the old desktop token
// auto-shared to everyone; the old Paseo token could share to nobody).
func TestLegacyUserTokensWorkAsDevices(t *testing.T) {
	s := newHubWithTokensFile(t, legacyTokensFile(t))
	if err := s.devices.Err(); err != nil {
		t.Fatalf("device store refused the pre-upgrade file: %v", err)
	}

	tests := []struct {
		name       string
		token      string
		id         string
		wantCreate int
	}{
		{"omp-desktop-1 (session-minted)", legacyDesktopToken, "from-desktop", http.StatusCreated},
		{"omp-paseo-daemon (admin-minted)", legacyPaseoToken, "from-paseo", http.StatusCreated},
		{"a token revoked before the upgrade", legacyRevokedToken, "from-revoked", http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := do(t, s, bearerReq(http.MethodPost, "/api/canvases", tt.token, []byte(`{"id":"`+tt.id+`"}`)))
			if rec.Code != tt.wantCreate {
				t.Fatalf("create = %d, want %d (body %q)", rec.Code, tt.wantCreate, rec.Body.String())
			}
			if tt.wantCreate != http.StatusCreated {
				return
			}
			owner, grants, err := canvas.GetOwnerGrants(s.metaDir, tt.id)
			if err != nil {
				t.Fatal(err)
			}
			if owner.Address != "justin@example.com" {
				t.Errorf("owner = %q, want justin@example.com", owner)
			}
			if len(grants) != 0 {
				t.Errorf("grants = %+v, want none: the stored auto_share is ignored", grants)
			}
			// The stored allowance is ignored too: the device shares as its owner.
			grant := do(t, s, bearerReq(http.MethodPost, "/api/canvases/"+tt.id+"/grants", tt.token, []byte(`{"kind":"user","target":"carol@example.com"}`)))
			if grant.Code != http.StatusCreated {
				t.Errorf("grant = %d, want 201 (body %q)", grant.Code, grant.Body.String())
			}
		})
	}
}

// TestCorruptDeviceStoreFailsClosed proves the gate refuses every device
// bearer with 503 while the device file is unreadable, leaves the file
// untouched, and keeps the bare admin push token working as the recovery path.
func TestCorruptDeviceStoreFailsClosed(t *testing.T) {
	corrupt := []byte(`[{"id":"x","hash":`)
	s := newHubWithTokensFile(t, corrupt)
	if s.devices.Err() == nil {
		t.Fatal("device store loaded a corrupt file")
	}

	tests := []struct {
		name string
		req  *http.Request
		want int
	}{
		{"a legacy device token", bearerReq(http.MethodGet, "/api/canvases", legacyPaseoToken, nil), http.StatusServiceUnavailable},
		{"a device write", bearerReq(http.MethodPost, "/api/canvases", legacyPaseoToken, []byte(`{"id":"x"}`)), http.StatusServiceUnavailable},
		{"an unknown bearer", bearerReq(http.MethodGet, "/api/canvases", device.TokenPrefix+"nope", nil), http.StatusServiceUnavailable},
		{"the admin push token still reads", bearerReq(http.MethodGet, "/api/canvases", "test-push-token", nil), http.StatusOK},
		{"an admin mint cannot overwrite the file", bearerReq(http.MethodPost, "/api/tokens", "test-push-token", []byte(`{"name":"x","owner_email":"a@example.com"}`)), http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if rec := do(t, s, tt.req); rec.Code != tt.want {
				t.Errorf("status = %d, want %d (body %q)", rec.Code, tt.want, rec.Body.String())
			}
		})
	}
	got, err := os.ReadFile(filepath.Join(s.metaDir, "tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, corrupt) {
		t.Error("the corrupt device file was overwritten")
	}
}

// TestAdminMintRejectsRemovedFields proves POST /api/tokens refuses the
// per-token policy fields the device model dropped, rather than silently
// minting a device that ignores them.
func TestAdminMintRejectsRemovedFields(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	tests := []struct {
		name string
		body string
		want int
	}{
		{"name and owner only", `{"name":"agent","owner_email":"alice@example.com"}`, http.StatusCreated},
		{"auto_share", `{"name":"agent","owner_email":"alice@example.com","auto_share":[{"kind":"everyone"}]}`, http.StatusBadRequest},
		{"allowed_grant_targets", `{"name":"agent","owner_email":"alice@example.com","allowed_grant_targets":{"everyone":true}}`, http.StatusBadRequest},
		{"empty allowance still refused", `{"name":"agent","owner_email":"alice@example.com","allowed_grant_targets":{}}`, http.StatusBadRequest},
		{"not JSON", `{`, http.StatusBadRequest},
		{"name with an escape", `{"name":"a\u001b[2J"}`, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := do(t, s, bearerReq(http.MethodPost, "/api/tokens", "test-push-token", []byte(tt.body)))
			if rec.Code != tt.want {
				t.Fatalf("POST /api/tokens = %d, want %d (body %q)", rec.Code, tt.want, rec.Body.String())
			}
			if tt.want != http.StatusCreated {
				return
			}
			var resp mintResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(resp.Token, device.TokenPrefix) {
				t.Errorf("token %q lacks the %q prefix", resp.Token, device.TokenPrefix)
			}
			if resp.Meta.ExpiresAt == nil {
				t.Error("mint response carries no expires_at")
			}
			for _, gone := range []string{"auto_share", "allowed_grant_targets", "hash"} {
				if strings.Contains(rec.Body.String(), gone) {
					t.Errorf("mint response carries %q", gone)
				}
			}
		})
	}
}

// TestDeviceListShowsExpiry proves the Devices page's data carries what the
// page shows -- created, last used, expiry -- and nothing secret.
func TestDeviceListShowsExpiry(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	raw := mintTokenViaStepUp(t, s, idp, alice, "sub-alice", "alice@example.com", url.Values{"name": {"laptop"}})
	if code := createCanvasWithToken(t, s, raw, "used"); code != http.StatusCreated {
		t.Fatalf("create = %d", code)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/tokens", nil)
	req.AddCookie(alice)
	rec := do(t, s, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/tokens = %d", rec.Code)
	}
	var list []tokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("listed %d devices, want 1", len(list))
	}
	d := list[0]
	if d.Name != "laptop" || d.LastUsed == nil || d.ExpiresAt == nil || d.Expired || d.Revoked {
		t.Fatalf("device = %+v, want a used, unexpired laptop with an expiry", d)
	}
	if want := d.LastUsed.Add(device.DefaultIdleTTL); !d.ExpiresAt.Equal(want) {
		t.Errorf("expires_at = %v, want last use + 90 days (%v)", d.ExpiresAt, want)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(raw)) || bytes.Contains(rec.Body.Bytes(), []byte("hash")) {
		t.Error("device list leaked the secret or its hash")
	}
}
