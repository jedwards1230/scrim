package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/device"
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
	local := New(config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true, AllowHost: "example.com"})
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

// TestAccountsHubAdminTokenIsRecoveryOnly is #192's rule: on an Accounts hub
// the admin push token reads, fixes, transfers and migrates, but creates
// nothing -- no new canvas by create, push or copy, and no device mint -- and
// each refusal is a 403 telling the client to run `scrim login`. Everything it
// does to a canvas that already exists keeps working.
func TestAccountsHubAdminTokenIsRecoveryOnly(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "legacy", "admin")
	ownedCanvas(t, s, "alices", "alice@example.com")
	tarBody := buildTar(t, []tarEntry{regFile("index.html", "fixed")})

	refused := []struct {
		name, method, path, contentType string
		body                            []byte
		wantMsg, newID                  string
	}{
		{"create", http.MethodPost, "/api/canvases", "application/json", []byte(`{"id":"new-create"}`), adminCreateRefusal, "new-create"},
		{"push of a new id", http.MethodPost, "/api/push/new-push", "application/x-tar", tarBody, adminCreateRefusal, "new-push"},
		{"copy to a new id", http.MethodPost, "/api/canvases/legacy/copy", "application/json", []byte(`{"to":"new-copy"}`), adminCreateRefusal, "new-copy"},
		{"copy to a new id, field case-folded", http.MethodPost, "/api/canvases/legacy/copy", "application/json", []byte(`{"TO":"new-copy-2"}`), adminCreateRefusal, "new-copy-2"},
		{"create with a body too large to read", http.MethodPost, "/api/canvases", "application/json", []byte(`{"id":"big","title":"` + strings.Repeat("x", maxCreateBodyBytes) + `"}`), adminCreateRefusal, "big"},
		{"device mint", http.MethodPost, "/api/tokens", "application/json", []byte(`{"name":"ci","owner_email":"alice@example.com"}`), adminMintRefusal, ""},
	}
	for _, c := range refused {
		t.Run("refused/"+c.name, func(t *testing.T) {
			rec := bearerDo(t, s, c.method, c.path, "test-push-token", c.contentType, c.body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s %s = %d (%q), want 403", c.method, c.path, rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, c.wantMsg) || !strings.Contains(body, "scrim login") {
				t.Errorf("refusal body = %q, want %q plus the `scrim login` hint", body, c.wantMsg)
			}
			if c.newID != "" && canvas.Exists(s.canvasesDir, c.newID) {
				t.Errorf("refused %s created canvas %q", c.name, c.newID)
			}
		})
	}
	if devs, err := s.devices.ListFunc(func(d device.Device) bool { return d.OwnerEmail == "alice@example.com" }); err != nil || len(devs) != 0 {
		t.Errorf("devices for alice after a refused mint = %v (err %v), want none", devs, err)
	}

	allowed := []struct {
		name, method, path, contentType string
		body                            []byte
	}{
		{"read", http.MethodGet, "/api/canvases/legacy/files/index.html", "", nil},
		{"push to an existing canvas", http.MethodPost, "/api/push/alices", "application/x-tar", tarBody},
		{"file write", http.MethodPut, "/api/canvases/legacy/files/index.html", "text/html", []byte("fixed")},
		{"create on an existing id", http.MethodPost, "/api/canvases", "application/json", []byte(`{"id":"legacy","title":"Legacy"}`)},
		{"copy over an existing canvas", http.MethodPost, "/api/canvases/legacy/copy", "application/json", []byte(`{"to":"alices","overwrite":true}`)},
		{"grants", http.MethodPost, "/api/canvases/legacy/grants", "application/json", []byte(`{"kind":"user","target":"bob@example.com"}`)},
		{"snapshot", http.MethodPost, "/api/canvases/legacy/snapshots", "", nil},
		{"list devices", http.MethodGet, "/api/tokens", "", nil},
		{"delete", http.MethodDelete, "/api/canvases/legacy", "", nil},
	}
	for _, c := range allowed {
		t.Run("allowed/"+c.name, func(t *testing.T) {
			rec := bearerDo(t, s, c.method, c.path, "test-push-token", c.contentType, c.body)
			if rec.Code >= 300 {
				t.Errorf("%s %s = %d (%q), want it to succeed", c.method, c.path, rec.Code, rec.Body.String())
			}
		})
	}
	if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "alices"); owner.Address != "alice@example.com" {
		t.Errorf("alices owner after admin fixes = %q, want alice@example.com kept", owner)
	}
}

// TestAccountsHubAccountlessCredentials: on an Accounts hub a credential that
// names a person but acts as no account is refused outright (#208), each with
// a 403 that says what to do -- the admin bearer carrying an actor (asserted
// by whoever holds the token, so it could name anyone), a device whose owner
// is "admin" in any spelling (the admin token's default mint before #192), and
// a device minted for an address no account is bound to. Nothing is created,
// fixed or minted. A device for an address acts as that address's account the
// moment a verified sign-in binds it (#208 decision 3). The attestor plane is
// covered by TestAdminTokenUnchangedByAttestor.
func TestAccountsHubAccountlessCredentials(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "legacy", "admin")
	ownedCanvas(t, s, "bobs", "bob@example.com")
	adminDevice := mintDevice(t, s, "old-ci", "admin")
	// Any spelling of admin is the admin label (see isAdminOwner), and
	// account.Upsert refuses to bind it.
	bindAccount(t, s, "sub-x", "admin", true)
	spelledAdmin := mintDevice(t, s, "old-ci-2", " Admin ")
	// Minted by the admin token for an address no account is bound to.
	unbound := mintDevice(t, s, "bob-ci", "bob@example.com")
	tarBody := string(buildTar(t, []tarEntry{regFile("index.html", "x")}))
	creds := []struct {
		name      string
		creds     apiCreds
		wantMsg   string
		loginHint bool
	}{
		{"admin bearer with an actor", apiCreds{bearer: "test-push-token", actorSub: "sub-victim", actorEmail: "victim@example.com"}, adminActorRefusal, false},
		{"device owned by admin", apiCreds{bearer: adminDevice}, adminDeviceRefusal, true},
		{"device owned by Admin", apiCreds{bearer: spelledAdmin}, adminDeviceRefusal, true},
		{"device for an unbound address", apiCreds{bearer: unbound}, accountlessDeviceRefusal, true},
	}
	for _, cr := range creds {
		n := 0
		for _, c := range []struct{ what, method, path, body string }{
			{"create", http.MethodPost, "/api/canvases", `{"id":"%s"}`},
			{"push of a new id", http.MethodPost, "/api/push/%s", tarBody},
			{"copy to a new id", http.MethodPost, "/api/canvases/legacy/copy", `{"to":"%s"}`},
			{"device mint", http.MethodPost, "/api/tokens", `{"name":"x","owner_email":"victim@example.com"}`},
			{"fix an admin-owned canvas", http.MethodPost, "/api/push/legacy", tarBody},
			{"update its address's canvas", http.MethodPost, "/api/push/bobs", tarBody},
			{"read", http.MethodGet, "/api/canvases", ""},
		} {
			n++
			id := "new-" + strings.ReplaceAll(cr.name, " ", "-") + "-" + string(rune('a'+n))
			path, body := strings.Replace(c.path, "%s", id, 1), strings.Replace(c.body, "%s", id, 1)
			t.Run(cr.name+"/"+c.what, func(t *testing.T) {
				rec := apiRequest(t, s, c.method, path, cr.creds, body)
				if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), cr.wantMsg) {
					t.Errorf("%s = %d (%q), want 403 %q", c.what, rec.Code, rec.Body.String(), cr.wantMsg)
				}
				if cr.loginHint != strings.Contains(rec.Body.String(), "scrim login") {
					t.Errorf("%s: the `scrim login` hint present = %v, want %v (%q)", c.what, !cr.loginHint, cr.loginHint, rec.Body.String())
				}
				if canvas.Exists(s.canvasesDir, id) {
					t.Errorf("refused %s created %q", c.what, id)
				}
			})
		}
	}
	if devs, err := s.devices.ListFunc(func(d device.Device) bool { return d.OwnerEmail == "victim@example.com" }); err != nil || len(devs) != 0 {
		t.Errorf("devices for the named actor after refused mints = %v (err %v), want none", devs, err)
	}
	// A device may still describe itself, so `scrim whoami` can say why.
	if rec := apiRequest(t, s, http.MethodGet, whoamiPath, apiCreds{bearer: unbound}, ""); rec.Code != http.StatusOK {
		t.Errorf("unbound device whoami = %d (%q), want 200", rec.Code, rec.Body.String())
	}
	// Once a verified sign-in binds bob's address, the device acts as bob.
	bindAccount(t, s, "sub-bob", "bob@example.com", true)
	if rec := apiRequest(t, s, http.MethodPost, "/api/push/bobs", apiCreds{bearer: unbound}, tarBody); rec.Code != http.StatusOK {
		t.Errorf("device updating its address's canvas once bound = %d (%q), want 200", rec.Code, rec.Body.String())
	}
	if rec := apiRequest(t, s, http.MethodPost, "/api/canvases", apiCreds{bearer: unbound}, `{"id":"bob-new"}`); rec.Code != http.StatusCreated {
		t.Errorf("device creating once its address is bound = %d (%q), want 201", rec.Code, rec.Body.String())
	}
	if owner, _, _ := canvas.LoadOwnerGrants(s.metaDir, "bob-new"); owner != (canvas.Ref{Subject: "sub-bob", Address: "bob@example.com"}) {
		t.Errorf("bob-new owner = %+v, want sub-bob labelled bob@example.com", owner)
	}
}

// TestAccountsHubAdminCreateRefusedUnderLock covers the window between the
// gate and the write lock: the gate saw an existing canvas and let the admin
// token through as a fix, then the canvas vanished before the lock was taken.
// The handler must decide again under the lock and refuse, not create.
func TestAccountsHubAdminCreateRefusedUnderLock(t *testing.T) {
	tarBody := buildTar(t, []tarEntry{regFile("index.html", "x")})
	cases := []struct {
		name, method, path, contentType string
		body                            []byte
	}{
		{"create", http.MethodPost, "/api/canvases", "application/json", []byte(`{"id":"gone"}`)},
		{"push", http.MethodPost, "/api/push/gone", "application/x-tar", tarBody},
		{"copy", http.MethodPost, "/api/canvases/src/copy", "application/json", []byte(`{"to":"gone","overwrite":true}`)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, _, _ := newOIDCHub(t)
			ownedCanvas(t, s, "src", "admin")
			ownedCanvas(t, s, "gone", "alice@example.com")
			raced := false
			s.hubCfg.beforeWriteLock = func([]string) {
				if raced {
					return
				}
				raced = true
				if err := canvas.Delete(s.canvasesDir, s.metaDir, "gone"); err != nil {
					t.Fatal(err)
				}
			}
			rec := bearerDo(t, s, c.method, c.path, "test-push-token", c.contentType, c.body)
			s.hubCfg.beforeWriteLock = nil
			if !raced {
				t.Fatalf("the write never reached the lock (%d %q)", rec.Code, rec.Body.String())
			}
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), adminCreateRefusal) {
				t.Errorf("%s after the canvas vanished = %d (%q), want the 403 create refusal", c.name, rec.Code, rec.Body.String())
			}
			if canvas.Exists(s.canvasesDir, "gone") {
				t.Errorf("%s recreated the canvas under the admin token", c.name)
			}
		})
	}
}

// TestOpenHubAdminTokenKeepsMint: the mint refusal is Accounts-only. On an
// Open hub the admin token is the root credential and still mints devices.
func TestOpenHubAdminTokenKeepsMint(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	rec := bearerDo(t, s, http.MethodPost, "/api/tokens", "test-push-token", "application/json",
		[]byte(`{"name":"ci","owner_email":"alice@example.com"}`))
	if rec.Code != http.StatusCreated {
		t.Errorf("admin-token mint on an Open hub = %d (%q), want 201", rec.Code, rec.Body.String())
	}
}
