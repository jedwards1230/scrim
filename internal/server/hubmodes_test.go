package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/oidc"
)

func TestParseHubMode(t *testing.T) {
	tests := []struct {
		in      string
		want    HubMode
		wantErr bool
	}{
		{in: "", want: ""},
		{in: "  ", want: ""},
		{in: "open", want: HubModeOpen},
		{in: "accounts", want: HubModeAccounts},
		{in: " Accounts ", want: HubModeAccounts},
		{in: "OPEN", want: HubModeOpen},
		{in: "oidc", wantErr: true},
		{in: "closed", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseHubMode(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseHubMode(%q) error = %v, wantErr %v", tt.in, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("ParseHubMode(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// TestHubOptionsHubMode covers mode resolution: derived from whether OIDC is
// configured when no mode is set, confirmed when an explicit mode agrees, and
// refused when an explicit mode contradicts the rest of the config.
func TestHubOptionsHubMode(t *testing.T) {
	withOIDC := &oidc.Config{IssuerURL: "https://issuer.invalid"}
	tests := []struct {
		name    string
		opts    HubOptions
		want    HubMode
		wantErr string
	}{
		{name: "no OIDC derives open", opts: HubOptions{}, want: HubModeOpen},
		{name: "OIDC derives accounts", opts: HubOptions{OIDC: withOIDC}, want: HubModeAccounts},
		{name: "explicit open without OIDC", opts: HubOptions{Mode: HubModeOpen}, want: HubModeOpen},
		{name: "explicit accounts with OIDC", opts: HubOptions{Mode: HubModeAccounts, OIDC: withOIDC}, want: HubModeAccounts},
		{name: "explicit open with OIDC is refused", opts: HubOptions{Mode: HubModeOpen, OIDC: withOIDC}, wantErr: "open"},
		{name: "explicit accounts without OIDC is refused", opts: HubOptions{Mode: HubModeAccounts}, wantErr: "accounts"},
		{name: "unknown mode is refused", opts: HubOptions{Mode: "closed"}, wantErr: "closed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.opts.HubMode()
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("HubMode() = %q, nil; want an error mentioning %q", got, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("HubMode() error = %q, want it to mention %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("HubMode() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("HubMode() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestNewHubRefusesContradictoryMode proves the contradiction is a startup
// refusal and that it fires before OIDC discovery: the issuer here does not
// resolve, so reaching discovery would surface a different error.
func TestNewHubRefusesContradictoryMode(t *testing.T) {
	tests := []struct {
		name string
		opts HubOptions
	}{
		{
			name: "open with OIDC",
			opts: HubOptions{PushToken: "tok", Mode: HubModeOpen, OIDC: &oidc.Config{
				IssuerURL: "https://issuer.invalid", ClientID: "c", ClientSecret: "s", RedirectURL: "https://hub.test/auth/callback",
			}},
		},
		{name: "accounts without OIDC", opts: HubOptions{PushToken: "tok", Mode: HubModeAccounts}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewHub(config.Config{Dir: t.TempDir()}, tt.opts)
			if err == nil {
				t.Fatal("NewHub() error = nil, want a contradictory-mode refusal")
			}
			if !strings.Contains(err.Error(), "hub mode") {
				t.Errorf("NewHub() error = %q, want the hub-mode refusal", err)
			}
		})
	}
}

func TestServerHubMode(t *testing.T) {
	local := New(config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true})
	if got := local.HubMode(); got != "" {
		t.Errorf("local daemon HubMode() = %q, want empty (not a hub)", got)
	}

	open, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	if got := open.HubMode(); got != HubModeOpen {
		t.Errorf("CIDR hub HubMode() = %q, want %q", got, HubModeOpen)
	}

	accounts, _, _ := newOIDCHub(t)
	if got := accounts.HubMode(); got != HubModeAccounts {
		t.Errorf("OIDC hub HubMode() = %q, want %q", got, HubModeAccounts)
	}
}

// statusJSON fetches GET /api/status through h with the given bearer and
// returns the decoded body as a generic map, so a test can tell an absent
// field from an empty one.
func statusJSON(t *testing.T, h http.Handler, bearer string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding /api/status: %v", err)
	}
	return body
}

func TestStatusReportsHubMode(t *testing.T) {
	open, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	if got := statusJSON(t, open.routes(), "test-push-token")["hub_mode"]; got != "open" {
		t.Errorf("open hub /api/status hub_mode = %v, want \"open\"", got)
	}

	accounts, _, _ := newOIDCHub(t)
	if got := statusJSON(t, accounts.routes(), "test-push-token")["hub_mode"]; got != "accounts" {
		t.Errorf("OIDC hub /api/status hub_mode = %v, want \"accounts\"", got)
	}
}

// createWithAdminToken POSTs a canvas create with the admin push token and
// returns the status code.
func createWithAdminToken(t *testing.T, h http.Handler, id string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/canvases", strings.NewReader(`{"id":"`+id+`"}`))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer test-push-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// TestOpenHubAdminTokenKeepsCreate pins the rule #184 depends on: on an Open
// hub the admin push token is the root write credential, so it must keep
// create. The Accounts-only "recovery, no create" rule (#192) must never
// reach an Open hub.
func TestOpenHubAdminTokenKeepsCreate(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	if s.HubMode() != HubModeOpen {
		t.Fatalf("precondition: HubMode() = %q, want open", s.HubMode())
	}
	if got := createWithAdminToken(t, s.routes(), "open-create"); got != http.StatusCreated {
		t.Errorf("admin-token create on an Open hub = %d, want 201", got)
	}
}

// TestAccountsHubAdminTokenCreateUnchanged pins that naming the modes changes
// no write behavior: the admin token still creates on an Accounts hub. #192
// is the change that takes create away from it there, and updates this test.
func TestAccountsHubAdminTokenCreateUnchanged(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	if got := createWithAdminToken(t, s.routes(), "accounts-create"); got != http.StatusCreated {
		t.Errorf("admin-token create on an Accounts hub = %d, want 201 (unchanged until #192)", got)
	}
}
