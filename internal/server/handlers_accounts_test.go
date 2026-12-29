package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
)

// hubLogin drives a full login through the HUB's own authenticator -- the one
// wired to the account store -- as the given identity, returning the session
// cookie. (newOIDCHub's parallel authenticator deliberately has no account
// hook; it only mints sessions.)
func hubLogin(t *testing.T, s *Server, idp *oidctest.IdP, sub, email string, verified bool, groups []string) *http.Cookie {
	t.Helper()
	idp.Subject, idp.Email, idp.EmailVerified, idp.Groups = sub, email, verified, groups
	return idp.Login(t, s.oidcAuth, "/")
}

// hubCallbackStatus runs a login through the hub's authenticator and returns
// the callback's status, for logins expected to be refused.
func hubCallbackStatus(t *testing.T, s *Server, idp *oidctest.IdP, sub, email string) int {
	t.Helper()
	idp.Subject, idp.Email, idp.EmailVerified = sub, email, true
	flow, query := idp.CallbackLocation(t, s.oidcAuth)
	req := httptest.NewRequest(http.MethodGet, oidc.CallbackPath+"?"+query, nil)
	req.AddCookie(flow)
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec.Code
}

// apiRequest performs method path with the given credentials and body and
// returns the recorder. bearer may be empty; cookie may be nil; actorSub and
// actorEmail, when set, ride the bearer as a forwarded actor, with
// actorClientID and actorIssuer (the OAuth plane's client id and token
// issuer) when those are set too.
type apiCreds struct {
	bearer        string
	cookie        *http.Cookie
	actorSub      string
	actorEmail    string
	actorClientID string
	actorIssuer   string
}

func apiRequest(t *testing.T, s *Server, method, path string, creds apiCreds, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *bytes.Reader
	if body != "" {
		rdr = bytes.NewReader([]byte(body))
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if creds.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+creds.bearer)
	}
	if creds.cookie != nil {
		req.AddCookie(creds.cookie)
		req.Header.Set("Sec-Fetch-Site", "same-origin") // the hub's own pages
	}
	if creds.actorSub != "" || creds.actorEmail != "" {
		req.Header.Set("X-Scrim-Actor-Id", creds.actorSub)
		req.Header.Set("X-Scrim-Actor-Email", creds.actorEmail)
	}
	if creds.actorClientID != "" {
		req.Header.Set(actorHeaderClientID, creds.actorClientID)
	}
	if creds.actorIssuer != "" {
		req.Header.Set(actorHeaderIssuer, creds.actorIssuer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

// attestedCreds configures the attestor on s and returns the credentials of
// sub's agent arriving through it on the OAuth plane: the client id and the
// hub's own token issuer, the only forwarded actor an Accounts hub takes for
// an account (#208).
func attestedCreds(t *testing.T, s *Server, sub, email string) apiCreds {
	t.Helper()
	withAttestor(t, s)
	return apiCreds{
		bearer:        testAttestorToken,
		actorSub:      sub,
		actorEmail:    email,
		actorClientID: "claude-desktop",
		actorIssuer:   s.hubCfg.oidcIssuer,
	}
}

func setDisabled(t *testing.T, s *Server, sub string, disabled bool) {
	t.Helper()
	body := `{"disabled":false}`
	if disabled {
		body = `{"disabled":true}`
	}
	rec := apiRequest(t, s, http.MethodPatch, accountsPath+"/"+sub, apiCreds{bearer: "test-push-token"}, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH %s/%s = %d (%s), want 200", accountsPath, sub, rec.Code, rec.Body.String())
	}
}

// TestAccountCreatedAndRefreshedAtLogin: the first login creates the record
// from the ID token, a later one refreshes it -- a new email and new groups
// replace the old ones -- and it stays ONE record, keyed on sub.
func TestAccountCreatedAndRefreshedAtLogin(t *testing.T) {
	s, _, idp := newOIDCHub(t)

	logins := []struct {
		name     string
		email    string
		verified bool
		groups   []string
	}{
		{"first login creates", "bob@example.com", true, []string{"eng"}},
		{"new email and groups refresh", "robert@example.com", true, []string{"ops", "admins"}},
		{"groups dropped, email unverified", "robert@example.com", false, nil},
	}
	for _, l := range logins {
		t.Run(l.name, func(t *testing.T) {
			hubLogin(t, s, idp, "sub-bob", l.email, l.verified, l.groups)
			recs, err := s.accounts.List()
			if err != nil {
				t.Fatal(err)
			}
			if len(recs) != 1 {
				t.Fatalf("accounts = %+v, want exactly one (keyed on sub)", recs)
			}
			rec := recs[0]
			if rec.Subject != "sub-bob" || rec.Email != l.email || rec.EmailVerified != l.verified ||
				!slices.Equal(rec.Groups, l.groups) {
				t.Errorf("record = %+v, want sub-bob / %s / verified=%v / %v", rec, l.email, l.verified, l.groups)
			}
		})
	}
}

// TestEmailGrantResolvesOnlyForVerifiedEmail: a user grant written to an
// address before its holder ever signed in resolves to the account that first
// logs in with it VERIFIED, and never to one asserting it unverified.
func TestEmailGrantResolvesOnlyForVerifiedEmail(t *testing.T) {
	cases := []struct {
		name   string
		logins []struct {
			sub, email string
			verified   bool
		}
		wantSub string
	}{
		{
			name: "verified login inherits the pending grant",
			logins: []struct {
				sub, email string
				verified   bool
			}{{"sub-bob", "bob@example.com", true}},
			wantSub: "sub-bob",
		},
		{
			name: "unverified login does not",
			logins: []struct {
				sub, email string
				verified   bool
			}{{"sub-mallory", "bob@example.com", false}},
		},
		{
			name: "an unverified squatter does not block the verified holder",
			logins: []struct {
				sub, email string
				verified   bool
			}{
				{"sub-mallory", "bob@example.com", false},
				{"sub-bob", "bob@example.com", true},
			},
			wantSub: "sub-bob",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _, idp := newOIDCHub(t)
			ownedCanvas(t, s, "plans", "admin")
			if err := canvas.AddGrant(s.metaDir, "plans", canvas.Grant{Kind: canvas.GrantUser, Target: "Bob@Example.com"}); err != nil {
				t.Fatal(err)
			}

			for _, l := range tc.logins {
				hubLogin(t, s, idp, l.sub, l.email, l.verified, nil)
			}

			_, grants, err := canvas.GetOwnerGrants(s.metaDir, "plans")
			if err != nil || len(grants) != 1 {
				t.Fatalf("grants = %v, %v", grants, err)
			}
			rec, ok, err := s.accounts.ResolveEmail(grants[0].Target)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case tc.wantSub == "" && ok:
				t.Errorf("pending grant resolved to %s, want it to stay pending", rec.Subject)
			case tc.wantSub != "" && (!ok || rec.Subject != tc.wantSub):
				t.Errorf("pending grant resolved to %q (ok=%v), want %q", rec.Subject, ok, tc.wantSub)
			}
		})
	}
}

// TestDisabledAccountIsRefusedEverywhere: disabling an account at the hub
// refuses its browser session, its user token, and its agent connections, and
// its next login; re-enabling restores every one of them, since nothing was
// deleted. Another person is untouched throughout.
func TestDisabledAccountIsRefusedEverywhere(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	bobSession := hubLogin(t, s, idp, "sub-bob", "bob@example.com", true, nil)
	aliceSession := hubLogin(t, s, idp, "sub-alice", "alice@example.com", true, nil)
	bobToken, _, err := s.devices.Mint("laptop", "bob@example.com", "")
	if err != nil {
		t.Fatal(err)
	}

	bobCreds := []struct {
		name  string
		creds apiCreds
	}{
		{"browser session", apiCreds{cookie: bobSession}},
		{"user token", apiCreds{bearer: bobToken}},
		{"agent connection (OAuth plane)", attestedCreds(t, s, "sub-bob", "bob@example.com")},
	}
	read := func(c apiCreds) int { return apiRequest(t, s, http.MethodGet, "/api/canvases", c, "").Code }
	aliceRead := func() int { return read(apiCreds{cookie: aliceSession}) }

	for _, c := range bobCreds {
		if code := read(c.creds); code != http.StatusOK {
			t.Fatalf("%s before disable = %d, want 200", c.name, code)
		}
	}

	setDisabled(t, s, "sub-bob", true)
	for _, c := range bobCreds {
		if code := read(c.creds); code != http.StatusForbidden {
			t.Errorf("%s while disabled = %d, want 403", c.name, code)
		}
	}
	// A write is refused too, not only reads.
	if code := apiRequest(t, s, http.MethodPost, "/api/canvases", apiCreds{bearer: bobToken}, `{"id":"new-one"}`).Code; code != http.StatusForbidden {
		t.Errorf("user-token create while disabled = %d, want 403", code)
	}
	if code := hubCallbackStatus(t, s, idp, "sub-bob", "bob@example.com"); code != http.StatusForbidden {
		t.Errorf("login while disabled = %d, want 403", code)
	}
	if code := aliceRead(); code != http.StatusOK {
		t.Errorf("another person's session while bob is disabled = %d, want 200", code)
	}
	if code := read(apiCreds{bearer: "test-push-token"}); code != http.StatusOK {
		t.Errorf("bare admin token while bob is disabled = %d, want 200", code)
	}

	setDisabled(t, s, "sub-bob", false)
	for _, c := range bobCreds {
		if code := read(c.creds); code != http.StatusOK {
			t.Errorf("%s after re-enable = %d, want 200", c.name, code)
		}
	}
	if code := hubCallbackStatus(t, s, idp, "sub-bob", "bob@example.com"); code != http.StatusFound {
		t.Errorf("login after re-enable = %d, want 302", code)
	}
}

// TestCorruptAccountStoreFailsClosed: a corrupt accounts.json never resets to
// empty. Every account-bearing request is refused (503), a login fails before
// any session exists, the admin list reports the failure, the file is left as
// it was -- and the bare admin push token keeps working as the recovery path.
func TestCorruptAccountStoreFailsClosed(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	session := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)
	tokenRaw, _, err := s.devices.Mint("laptop", "bob@example.com", "")
	if err != nil {
		t.Fatal(err)
	}

	corrupt := []byte("{ not the account registry")
	path := filepath.Join(s.metaDir, "accounts.json")
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	s.accounts = account.New(s.metaDir) // as a restart against the file would
	if s.accounts.Err() == nil {
		t.Fatal("account.New over a corrupt file reported no error")
	}

	refused := []struct {
		name  string
		creds apiCreds
	}{
		{"browser session", apiCreds{cookie: session}},
		{"user token", apiCreds{bearer: tokenRaw}},
		{"agent connection", attestedCreds(t, s, "sub-bob", "bob@example.com")},
	}
	for _, c := range refused {
		if code := apiRequest(t, s, http.MethodGet, "/api/canvases", c.creds, "").Code; code != http.StatusServiceUnavailable {
			t.Errorf("%s against a corrupt account store = %d, want 503", c.name, code)
		}
	}
	if code := hubCallbackStatus(t, s, idp, "sub-carol", "carol@example.com"); code != http.StatusInternalServerError {
		t.Errorf("login against a corrupt account store = %d, want 500", code)
	}
	if code := apiRequest(t, s, http.MethodGet, accountsPath, apiCreds{bearer: "test-push-token"}, "").Code; code != http.StatusServiceUnavailable {
		t.Errorf("GET %s against a corrupt store = %d, want 503 rather than an empty list", accountsPath, code)
	}
	if code := apiRequest(t, s, http.MethodGet, "/api/canvases", apiCreds{bearer: "test-push-token"}, "").Code; code != http.StatusOK {
		t.Errorf("bare admin token against a corrupt account store = %d, want 200 (recovery path)", code)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, corrupt) {
		t.Errorf("corrupt accounts.json was rewritten to %q, want it untouched", got)
	}
}

// TestAccountEndpointsAreAdminOnly: listing accounts and flipping the switch is
// an operator control. No person -- by session, user token, or agent -- may
// list everyone or re-enable themselves.
func TestAccountEndpointsAreAdminOnly(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	bobSession := hubLogin(t, s, idp, "sub-bob", "bob@example.com", true, nil)
	bobToken, _, err := s.devices.Mint("laptop", "bob@example.com", "")
	if err != nil {
		t.Fatal(err)
	}

	nonAdmins := []struct {
		name  string
		creds apiCreds
	}{
		{"anonymous", apiCreds{}},
		{"browser session", apiCreds{cookie: bobSession}},
		{"user token", apiCreds{bearer: bobToken}},
		{"agent connection", attestedCreds(t, s, "sub-bob", "bob@example.com")},
	}
	for _, c := range nonAdmins {
		t.Run(c.name, func(t *testing.T) {
			if rec := apiRequest(t, s, http.MethodGet, accountsPath, c.creds, ""); rec.Code == http.StatusOK {
				t.Errorf("GET %s = 200 (%s), want refused", accountsPath, rec.Body.String())
			}
			if rec := apiRequest(t, s, http.MethodPatch, accountsPath+"/sub-bob", c.creds, `{"disabled":true}`); rec.Code == http.StatusOK {
				t.Errorf("PATCH %s/sub-bob = 200, want refused", accountsPath)
			}
			if disabled, _ := s.accounts.SubjectDisabled("sub-bob"); disabled {
				t.Fatal("a non-admin disabled an account")
			}
		})
	}

	admin := apiCreds{bearer: "test-push-token"}
	t.Run("admin", func(t *testing.T) {
		rec := apiRequest(t, s, http.MethodGet, accountsPath, admin, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("admin GET %s = %d", accountsPath, rec.Code)
		}
		var list []accountResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 1 || list[0].Subject != "sub-bob" {
			t.Fatalf("admin list = %s (%v), want bob's account", rec.Body.String(), err)
		}

		bad := []struct {
			path, body string
			want       int
		}{
			{accountsPath + "/sub-nobody", `{"disabled":true}`, http.StatusNotFound},
			{accountsPath + "/sub-bob", `{}`, http.StatusBadRequest},
			{accountsPath + "/sub-bob", `{"disabled":"yes"}`, http.StatusBadRequest},
			{accountsPath + "/sub-bob", `{"disabled":true,"email":"x@example.com"}`, http.StatusBadRequest},
			{accountsPath + "/sub-bob", `not json`, http.StatusBadRequest},
		}
		for _, b := range bad {
			if rec := apiRequest(t, s, http.MethodPatch, b.path, admin, b.body); rec.Code != b.want {
				t.Errorf("PATCH %s %s = %d, want %d", b.path, b.body, rec.Code, b.want)
			}
		}
		if disabled, _ := s.accounts.SubjectDisabled("sub-bob"); disabled {
			t.Fatal("a rejected PATCH disabled the account")
		}

		rec = apiRequest(t, s, http.MethodPatch, accountsPath+"/sub-bob", admin, `{"disabled":true}`)
		var got accountResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || !got.Disabled || got.DisabledAt == nil {
			t.Fatalf("admin disable = %d %s, want 200 with disabled + disabled_at", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "hash") {
			t.Errorf("account response carries credential-looking fields: %s", rec.Body.String())
		}
	})
}

// TestDisabledAccountTokenAfterEmailChange: a subject-less user token names
// its owner's email as it was at mint time, and acts as the account that
// address is bound to (#208 decision 3). Bindings are sticky, so it stays that
// account's -- and disabling the account still reaches it -- after the
// account has signed in under a different, unverified address.
func TestDisabledAccountTokenAfterEmailChange(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	hubLogin(t, s, idp, "sub-alice", "alice@example.com", true, nil)
	token, _, err := s.devices.Mint("laptop", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	hubLogin(t, s, idp, "sub-alice", "alice2@example.com", false, nil)

	read := func() int {
		return apiRequest(t, s, http.MethodGet, "/api/canvases", apiCreds{bearer: token}, "").Code
	}
	if code := read(); code != http.StatusOK {
		t.Fatalf("token before disable = %d, want 200", code)
	}
	setDisabled(t, s, "sub-alice", true)
	if code := read(); code != http.StatusForbidden {
		t.Errorf("token minted under the account's old address, after disable = %d, want 403", code)
	}
	setDisabled(t, s, "sub-alice", false)
	if code := read(); code != http.StatusOK {
		t.Errorf("token after re-enable = %d, want 200", code)
	}
}

// mintViaSession mints a user token the way a person does -- the step-up
// flow, which pins the token to the session's sub -- and returns the secret
// and the stored token.
func mintViaSession(t *testing.T, s *Server, idp *oidctest.IdP, cookie *http.Cookie, sub, email string) (string, device.Device) {
	t.Helper()
	raw := mintTokenViaStepUp(t, s, idp, cookie, sub, email, url.Values{"name": {"laptop"}})
	d, ok, err := s.devices.Authenticate(raw)
	if err != nil || !ok {
		t.Fatalf("minted token does not authenticate: ok=%v err=%v", ok, err)
	}
	return raw, d
}

// TestSessionMintedTokenIsPinnedToItsAccount: a token minted from a session is
// pinned to the minting account's sub, so disabling an unverified claimant of
// someone else's bound address refuses the claimant's token -- and leaves the
// real holder's pinned token working. The holder's email-only token and her
// forwarded agent are decided by the account her address is bound to, so the
// claimant's state never reaches them either.
func TestSessionMintedTokenIsPinnedToItsAccount(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	withAttestor(t, s)
	holder := hubLogin(t, s, idp, "sub-alice", "alice@example.com", true, nil)
	claimant := hubLogin(t, s, idp, "sub-mallory", "alice@example.com", false, nil)

	holderToken, holderMeta := mintViaSession(t, s, idp, holder, "sub-alice", "alice@example.com")
	// The claimant is an account of her own (#208): she may mint a device, and
	// it is pinned to her, never to the holder of the address she asserts.
	if begin := beginMint(t, s, claimant, url.Values{"name": {"laptop"}}, nil); begin.Code != http.StatusSeeOther {
		t.Errorf("claimant starting a mint = %d, want 303", begin.Code)
	}
	claimantToken, claimantMeta, mintErr := s.devices.Mint("laptop", "alice@example.com", "sub-mallory")
	if mintErr != nil {
		t.Fatal(mintErr)
	}
	if holderMeta.OwnerSubject != "sub-alice" || claimantMeta.OwnerSubject != "sub-mallory" {
		t.Fatalf("OwnerSubject = %q / %q, want sub-alice / sub-mallory", holderMeta.OwnerSubject, claimantMeta.OwnerSubject)
	}
	// An email-only token for the same address, as the admin mints or as every
	// token minted before pinning existed.
	legacyToken, _, err := s.devices.Mint("old", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}

	read := func(bearer string) int {
		return apiRequest(t, s, http.MethodGet, "/api/canvases", apiCreds{bearer: bearer}, "").Code
	}
	setDisabled(t, s, "sub-mallory", true)
	if code := read(claimantToken); code != http.StatusForbidden {
		t.Errorf("disabled claimant's token = %d, want 403", code)
	}
	if code := read(holderToken); code != http.StatusOK {
		t.Errorf("bound holder's pinned token while the claimant is disabled = %d, want 200", code)
	}
	if code := read(legacyToken); code != http.StatusOK {
		t.Errorf("email-only token for the holder's bound address while the claimant is disabled = %d, want 200", code)
	}
	agent := func() int {
		return attestorRequest(t, s, http.MethodGet, "/api/canvases", attestedActor(s, "sub-alice", "alice@example.com"), "").Code
	}
	if code := agent(); code != http.StatusOK {
		t.Errorf("bound holder's forwarded agent while the claimant is disabled = %d, want 200", code)
	}
	if code := apiRequest(t, s, http.MethodGet, "/api/canvases", apiCreds{cookie: holder}, "").Code; code != http.StatusOK {
		t.Errorf("bound holder's session while the claimant is disabled = %d, want 200", code)
	}

	setDisabled(t, s, "sub-mallory", false)
	setDisabled(t, s, "sub-alice", true)
	if code := read(holderToken); code != http.StatusForbidden {
		t.Errorf("disabled holder's pinned token = %d, want 403", code)
	}
	if code := read(legacyToken); code != http.StatusForbidden {
		t.Errorf("email-only token for a disabled holder's bound address = %d, want 403", code)
	}
	if code := agent(); code != http.StatusForbidden {
		t.Errorf("disabled holder's forwarded agent = %d, want 403", code)
	}
	if code := read(claimantToken); code != http.StatusOK {
		t.Errorf("enabled claimant's pinned token while the holder is disabled = %d, want 200", code)
	}
}

// TestStepUpMintRefusedWhenDisabledMidFlight: an account disabled while its
// holder is at the IdP for a mint's step-up gets no token.
func TestStepUpMintRefusedWhenDisabledMidFlight(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	cookie := hubLogin(t, s, idp, "sub-bob", "bob@example.com", true, nil)

	begin := beginMint(t, s, cookie, url.Values{"name": {"laptop"}}, nil)
	if begin.Code != http.StatusSeeOther {
		t.Fatalf("POST %s = %d, want 303", tokenMintPath, begin.Code)
	}
	setDisabled(t, s, "sub-bob", true)
	cb := deliverCallback(t, s, cookie, idp.Authorize(t, begin.Header().Get("Location")), nil)
	if cb.Code != http.StatusForbidden {
		t.Errorf("step-up callback for an account disabled mid-flight = %d, want 403", cb.Code)
	}
	if strings.Contains(cb.Body.String(), "secret-value") {
		t.Error("a disabled account was shown a minted secret")
	}
	if n := len(listDevices(t, s, "bob@example.com")); n != 0 {
		t.Errorf("tokens minted for a disabled account = %d, want 0", n)
	}
}

// TestDisabledAccountLosesItsFrame: the shell's sandboxed frame is served on a
// frame token, not through the gate's account check, so disabling an account
// must reach it through frameAccess's per-request re-check -- for every
// credential a shell can be loaded with. A frame of the account's own canvas
// ends with the disable (retireFrames), so re-enabling serves only a newly
// loaded shell; an unreadable account store refuses that one too (fail closed).
func TestDisabledAccountLosesItsFrame(t *testing.T) {
	agentShellRec := func(s *Server, sub string) *httptest.ResponseRecorder {
		withAttestor(t, s)
		req := httptest.NewRequest(http.MethodGet, "/c/framed/", nil)
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Authorization", "Bearer "+testAttestorToken)
		for k, v := range attestedActor(s, sub, "bob@example.com") {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		return rec
	}
	agentShell := func(t *testing.T, s *Server, sub string) string {
		t.Helper()
		rec := agentShellRec(s, sub)
		if rec.Code != http.StatusOK {
			t.Fatalf("shell as a forwarded agent = %d, want 200", rec.Code)
		}
		return iframeSrc(t, rec.Body.String())
	}
	bearerShell := func(t *testing.T, s *Server, raw string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/c/framed/", nil)
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Authorization", "Bearer "+raw)
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("shell via user token = %d, want 200", rec.Code)
		}
		return iframeSrc(t, rec.Body.String())
	}

	cases := []struct {
		name  string
		shell func(t *testing.T, s *Server, idp *oidctest.IdP, session *http.Cookie) string
	}{
		{"browser session", func(t *testing.T, s *Server, _ *oidctest.IdP, session *http.Cookie) string {
			return iframeSrc(t, getAs(t, s, "/c/framed/", session, "text/html").Body.String())
		}},
		{"step-up-minted user token (pinned to sub)", func(t *testing.T, s *Server, idp *oidctest.IdP, session *http.Cookie) string {
			raw, tok := mintViaSession(t, s, idp, session, "sub-bob", "bob@example.com")
			if tok.OwnerSubject != "sub-bob" {
				t.Fatalf("minted token OwnerSubject = %q, want sub-bob", tok.OwnerSubject)
			}
			return bearerShell(t, s, raw)
		}},
		{"admin-minted user token (email only)", func(t *testing.T, s *Server, _ *oidctest.IdP, _ *http.Cookie) string {
			raw, _, err := s.devices.Mint("laptop", "bob@example.com", "")
			if err != nil {
				t.Fatal(err)
			}
			return bearerShell(t, s, raw)
		}},
		{"agent connection (OAuth plane, sub matches)", func(t *testing.T, s *Server, _ *oidctest.IdP, _ *http.Cookie) string {
			return agentShell(t, s, "sub-bob")
		}},
	}
	// A forwarded actor whose id is no account here -- an IdP subject that has
	// never signed in to the hub -- is refused outright (#208), so it gets no
	// shell (and no frame) for bob's canvas to begin with.
	t.Run("agent connection whose id is no account gets no shell", func(t *testing.T) {
		s, _, idp := newOIDCHub(t)
		ownedCanvas(t, s, "framed", "bob@example.com")
		hubLogin(t, s, idp, "sub-bob", "bob@example.com", true, nil)
		if rec := agentShellRec(s, "gw-bob"); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), accountlessActorRefusal) {
			t.Errorf("shell as a forwarded agent with an unknown id = %d (%s), want 403 %q", rec.Code, rec.Body.String(), accountlessActorRefusal)
		}
	})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _, idp := newOIDCHub(t)
			ownedCanvas(t, s, "framed", "bob@example.com")
			session := hubLogin(t, s, idp, "sub-bob", "bob@example.com", true, nil)
			src := tc.shell(t, s, idp, session)
			frame := func() int { return getAs(t, s, src, nil, "").Code }

			if code := frame(); code != http.StatusOK {
				t.Fatalf("frame before disable = %d, want 200", code)
			}
			setDisabled(t, s, "sub-bob", true)
			if code := frame(); code != http.StatusNotFound {
				t.Errorf("frame while disabled = %d, want 404", code)
			}
			setDisabled(t, s, "sub-bob", false)
			if code := frame(); code != http.StatusNotFound {
				t.Errorf("old frame after re-enable = %d, want 404", code)
			}
			src = tc.shell(t, s, idp, session)
			if code := frame(); code != http.StatusOK {
				t.Errorf("new frame after re-enable = %d, want 200", code)
			}

			if err := os.WriteFile(filepath.Join(s.metaDir, "accounts.json"), []byte("{ corrupt"), 0o600); err != nil {
				t.Fatal(err)
			}
			s.accounts = account.New(s.metaDir)
			if code := frame(); code != http.StatusNotFound {
				t.Errorf("frame with an unreadable account store = %d, want 404", code)
			}
		})
	}
}
