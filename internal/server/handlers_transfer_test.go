package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
)

// bindAccount records a sign-in for sub with email, so the account exists and,
// when verified, the address is bound to it.
func bindAccount(t *testing.T, s *Server, sub, email string, verified bool) {
	t.Helper()
	if _, _, err := s.accounts.Upsert(account.Profile{Subject: sub, Email: email, EmailVerified: verified}); err != nil {
		t.Fatalf("Upsert(%s): %v", sub, err)
	}
}

func ownerOf(t *testing.T, s *Server, id string) string {
	t.Helper()
	owner, _, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		t.Fatalf("LoadOwnerGrants(%s): %v", id, err)
	}
	return ownerOrAdmin(owner).Address
}

func transferReq(t *testing.T, s *Server, id string, creds apiCreds, body string) *httptest.ResponseRecorder {
	t.Helper()
	return apiRequest(t, s, http.MethodPost, "/api/canvases/"+id+"/transfer", creds, body)
}

var adminCreds = apiCreds{bearer: "test-push-token"}

// ownershipCallers are every credential other than the bare admin token, each
// of which must be refused a transfer and the migration -- the canvas owner
// among them.
func ownershipCallers(t *testing.T, s *Server, aliceCookie *http.Cookie) map[string]func(method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	withAttestor(t, s)
	aliceDevice, _, err := s.devices.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	via := func(creds apiCreds) func(method, path, body string) *httptest.ResponseRecorder {
		return func(method, path, body string) *httptest.ResponseRecorder {
			return apiRequest(t, s, method, path, creds, body)
		}
	}
	return map[string]func(method, path, body string) *httptest.ResponseRecorder{
		"owner's device":          via(apiCreds{bearer: aliceDevice}),
		"owner's session":         via(apiCreds{cookie: aliceCookie}),
		"anonymous":               via(apiCreds{}),
		"admin bearer with actor": via(apiCreds{bearer: "test-push-token", actorSub: "sub-alice", actorEmail: "alice@example.com"}),
		"attestor with owner actor": func(method, path, body string) *httptest.ResponseRecorder {
			return attestorRequest(t, s, method, path, actorOf("sub-alice", "alice@example.com"), body)
		},
	}
}

// TestTransferIsAdminOnly: moving a canvas to another account is the
// operator's recovery power. Its owner cannot do it with any credential, nor
// can a forwarded actor, the attestor, or an anonymous caller.
func TestTransferIsAdminOnly(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
	bindAccount(t, s, "sub-bob", "bob@example.com", true)
	ownedCanvas(t, s, "c", "alice@example.com")

	for name, call := range ownershipCallers(t, s, alice) {
		t.Run(name, func(t *testing.T) {
			rec := call(http.MethodPost, "/api/canvases/c/transfer", `{"to":"bob@example.com"}`)
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
				t.Errorf("transfer = %d (%q), want 401 or 403", rec.Code, rec.Body.String())
			}
			if got := ownerOf(t, s, "c"); got != "alice@example.com" {
				t.Fatalf("owner after a refused transfer = %q, want alice@example.com", got)
			}
		})
	}
	if rec := transferReq(t, s, "c", adminCreds, `{"to":"bob@example.com"}`); rec.Code != http.StatusOK {
		t.Fatalf("admin transfer = %d (%q), want 200", rec.Code, rec.Body.String())
	}
	if got := ownerOf(t, s, "c"); got != "bob@example.com" {
		t.Errorf("owner after the admin transfer = %q, want bob@example.com", got)
	}
}

// TestTransferTargetMustBeAUsableAccount: a canvas only ever goes to an
// enabled account its address is bound to (a verified sign-in claimed it) --
// never to a typo, an unverified claimant, or a disabled account. Any address
// bound to the account will do (#208): the canvas records the account's
// subject, which is all that is matched, so the address it signs in with now
// does not matter.
func TestTransferTargetMustBeAUsableAccount(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "c", "admin")
	bindAccount(t, s, "sub-unverified", "unverified@example.com", false)
	bindAccount(t, s, "sub-dis", "disabled@example.com", true)
	if _, _, err := s.accounts.SetDisabled("sub-dis", true); err != nil {
		t.Fatal(err)
	}
	// moved@ was bound by sub-mover, who now signs in as new@: the binding is
	// sticky, so moved@ still names sub-mover.
	bindAccount(t, s, "sub-mover", "moved@example.com", true)
	bindAccount(t, s, "sub-mover", "new@example.com", true)

	for _, c := range []struct{ name, body, wantMsg string }{
		{"no account", `{"to":"nobody@example.com"}`, "no account owns"},
		{"unverified address", `{"to":"unverified@example.com"}`, "no account owns"},
		{"disabled account", `{"to":"disabled@example.com"}`, "is disabled"},
		{"empty address", `{"to":""}`, "required"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := transferReq(t, s, "c", adminCreds, c.body)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), c.wantMsg) {
				t.Errorf("transfer = %d (%q), want 409 mentioning %q", rec.Code, rec.Body.String(), c.wantMsg)
			}
			if got := ownerOf(t, s, "c"); got != "admin" {
				t.Fatalf("owner after a refused transfer = %q, want admin", got)
			}
		})
	}
	for _, c := range []struct {
		name, id, body string
		want           int
	}{
		{"unknown field", "c", `{"to":"new@example.com","owner":"x"}`, http.StatusBadRequest},
		{"missing canvas", "missing", `{"to":"new@example.com"}`, http.StatusNotFound},
	} {
		t.Run(c.name, func(t *testing.T) {
			if rec := transferReq(t, s, c.id, adminCreds, c.body); rec.Code != c.want {
				t.Errorf("transfer = %d (%q), want %d", rec.Code, rec.Body.String(), c.want)
			}
		})
	}

	// An address the account no longer signs in with still names it.
	if rec := transferReq(t, s, "c", adminCreds, `{"to":"Moved@Example.com"}`); rec.Code != http.StatusOK {
		t.Fatalf("transfer to the account's older address = %d (%q), want 200", rec.Code, rec.Body.String())
	}
	owner, _, err := canvas.LoadOwnerGrants(s.metaDir, "c")
	if err != nil {
		t.Fatal(err)
	}
	if owner != (canvas.Ref{Subject: "sub-mover", Address: "moved@example.com"}) {
		t.Errorf("owner = %+v, want sub-mover labelled moved@example.com", owner)
	}
}

// TestTransferOnOpenHubIsRefused: an Open hub has no accounts to move a
// canvas between.
func TestTransferOnOpenHubIsRefused(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	ownedCanvas(t, s, "c", "admin")
	rec := bearerDo(t, s, http.MethodPost, "/api/canvases/c/transfer", "test-push-token", "application/json", []byte(`{"to":"a@example.com"}`))
	if rec.Code != http.StatusConflict {
		t.Errorf("transfer on an Open hub = %d (%q), want 409", rec.Code, rec.Body.String())
	}
	rec = bearerDo(t, s, http.MethodPost, operatorMigrationPath, "test-push-token", "", nil)
	if rec.Code != http.StatusConflict {
		t.Errorf("migration on an Open hub = %d (%q), want 409", rec.Code, rec.Body.String())
	}
}

// TestTransferRecordsPreviousOwnerAndKeepsGrants: a transfer records who owned
// the canvas, keeps its user/group/everyone sharing but drops its share links
// (a bearer credential the previous owner holds), lists the surviving grants,
// uses the account's own spelling of the address as the label, is a no-op when
// repeated, and with "from" refuses a canvas that
// has changed hands.
func TestTransferRecordsPreviousOwnerAndKeepsGrants(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "c", "admin")
	for _, g := range []canvas.Grant{
		{Kind: canvas.GrantUser, Target: "bob@example.com"},
		{Kind: canvas.GrantLink, LinkID: "old-link", LinkSecretHash: canvas.HashLinkSecret("old-secret")},
	} {
		if err := canvas.AddGrant(s.metaDir, "c", g); err != nil {
			t.Fatal(err)
		}
	}
	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	bindAccount(t, s, "sub-bob", "bob@example.com", true)

	rec := transferReq(t, s, "c", adminCreds, `{"to":"ALICE@example.com","from":"admin"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("transfer = %d (%q), want 200", rec.Code, rec.Body.String())
	}
	var got transferResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != "c" || got.Owner != "alice@example.com" || got.PreviousOwner != "admin" || !got.Transferred {
		t.Errorf("response = %+v", got)
	}
	if len(got.Grants) != 1 || got.Grants[0].Kind != canvas.GrantUser || got.Grants[0].Target != "bob@example.com" {
		t.Errorf("response grants = %+v, want only bob's user grant (the link dropped)", got.Grants)
	}
	info, err := canvas.Get(s.canvasesDir, s.metaDir, "c")
	if err != nil {
		t.Fatal(err)
	}
	if info.Owner.Address != "alice@example.com" || info.PreviousOwner.Address != "admin" {
		t.Errorf("stored owner/previous = %q/%q, want alice@example.com/admin", info.Owner, info.PreviousOwner)
	}
	if _, grants, _ := canvas.GetOwnerGrants(s.metaDir, "c"); len(grants) != 1 || grants[0].Target != "bob@example.com" {
		t.Errorf("grants after transfer = %+v, want bob's grant kept and the link dropped", grants)
	}
	// The previous owner's link no longer reads the canvas.
	if rec := apiRequest(t, s, http.MethodGet, "/api/canvases/c/files/index.html?k=old-secret", apiCreds{}, ""); rec.Code == http.StatusOK {
		t.Errorf("read through the dropped link = %d, want refused", rec.Code)
	}

	// A canvas with no owner on record is admin-owned, and its transfer
	// records "admin" as the previous owner, not nothing.
	ownedCanvas(t, s, "unstamped", "")
	if rec := transferReq(t, s, "unstamped", adminCreds, `{"to":"alice@example.com"}`); rec.Code != http.StatusOK {
		t.Fatalf("transfer of an unstamped canvas = %d (%q)", rec.Code, rec.Body.String())
	}
	if info, err := canvas.Get(s.canvasesDir, s.metaDir, "unstamped"); err != nil || info.PreviousOwner.Address != "admin" {
		t.Errorf("unstamped canvas previous owner = %q (err %v), want admin", info.PreviousOwner, err)
	}

	// Alice's own device can now write it: the owner string matches her.
	aliceDevice, _, err := s.devices.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	if rec := apiRequest(t, s, http.MethodPut, "/api/canvases/c/files/index.html", apiCreds{bearer: aliceDevice}, "mine"); rec.Code >= 300 {
		t.Errorf("new owner's write = %d (%q), want it allowed", rec.Code, rec.Body.String())
	}

	// Repeating it changes nothing.
	rec = transferReq(t, s, "c", adminCreds, `{"to":"alice@example.com"}`)
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || got.Transferred || got.Owner != "alice@example.com" {
		t.Errorf("repeat transfer = %d %+v, want 200, not transferred", rec.Code, got)
	}

	// A compare-and-set against an owner it no longer has: 409, no change.
	rec = transferReq(t, s, "c", adminCreds, `{"to":"bob@example.com","from":"admin"}`)
	if rec.Code != http.StatusConflict {
		t.Errorf("transfer from a stale owner = %d (%q), want 409", rec.Code, rec.Body.String())
	}
	if owner := ownerOf(t, s, "c"); owner != "alice@example.com" {
		t.Errorf("owner after a stale transfer = %q, want alice@example.com", owner)
	}
}

// operatorHub is an Accounts hub whose operator account is configured and
// bound.
func operatorHub(t *testing.T) (*Server, *oidc.Authenticator, *oidctest.IdP) {
	t.Helper()
	s, auth, idp := newOIDCHub(t)
	s.hubCfg.operatorEmail = "op@example.com"
	bindAccount(t, s, "sub-op", "op@example.com", true)
	return s, auth, idp
}

func runMigration(t *testing.T, s *Server, query string) (int, operatorMigrationResponse) {
	t.Helper()
	rec := apiRequest(t, s, http.MethodPost, operatorMigrationPath+query, adminCreds, "")
	var resp operatorMigrationResponse
	if rec.Code == http.StatusOK || rec.Code == http.StatusInternalServerError {
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decoding %q: %v", rec.Body.String(), err)
		}
	}
	return rec.Code, resp
}

func migratedIDs(resp operatorMigrationResponse) []string {
	ids := make([]string, 0, len(resp.Canvases))
	for _, c := range resp.Canvases {
		if c.PreviousOwner != "admin" {
			return append(ids, "bad previous owner on "+c.ID+": "+c.PreviousOwner)
		}
		ids = append(ids, c.ID)
	}
	return ids
}

// TestOperatorMigration moves every admin-owned canvas -- a stamped one and one
// with no owner on record -- to the operator account, records the previous
// owner, drops share links in the same write (counting them per canvas, the
// dry run included) while keeping user grants and stored data, leaves
// everyone else's canvases alone, and moves nothing on a re-run. The dry run
// reports exactly that set and changes nothing.
func TestOperatorMigration(t *testing.T) {
	s, _, _ := operatorHub(t)
	ownedCanvas(t, s, "legacy", "admin")
	ownedCanvas(t, s, "unstamped", "")
	ownedCanvas(t, s, "alices", "alice@example.com")
	for _, g := range []canvas.Grant{
		{Kind: "user", Target: "bob@example.com"},
		{Kind: canvas.GrantLink, LinkID: "l1", LinkSecretHash: canvas.HashLinkSecret("one")},
		{Kind: canvas.GrantLink, LinkID: "l2", LinkSecretHash: canvas.HashLinkSecret("two")},
	} {
		if err := canvas.AddGrant(s.metaDir, "legacy", g); err != nil {
			t.Fatal(err)
		}
	}
	linksDropped := func(resp operatorMigrationResponse) map[string]int {
		out := map[string]int{}
		for _, c := range resp.Canvases {
			out[c.ID] = c.LinksDropped
		}
		return out
	}
	shared := canvasdata.Bucket{Scope: canvasdata.Shared}
	if _, err := s.canvasData.Bind("legacy", shared).Set("k", []byte(`1`), canvasdata.WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	code, dry := runMigration(t, s, "?dry_run=true")
	if code != http.StatusOK || !dry.DryRun {
		t.Fatalf("dry run = %d %+v", code, dry)
	}
	if got := strings.Join(migratedIDs(dry), ","); got != "legacy,unstamped" {
		t.Errorf("dry run lists %q, want legacy,unstamped", got)
	}
	if got := linksDropped(dry); got["legacy"] != 2 || got["unstamped"] != 0 {
		t.Errorf("dry run links_dropped = %v, want legacy:2 unstamped:0", got)
	}
	if _, grants, _ := canvas.GetOwnerGrants(s.metaDir, "legacy"); len(grants) != 3 {
		t.Errorf("legacy grants after a dry run = %+v, want all three", grants)
	}
	if dry.Operator != (migrationOperator{Subject: "sub-op", Email: "op@example.com"}) {
		t.Errorf("dry run operator = %+v", dry.Operator)
	}
	for _, id := range []string{"legacy", "unstamped"} {
		if got := ownerOf(t, s, id); got != "admin" {
			t.Errorf("%s owner after a dry run = %q, want admin", id, got)
		}
	}

	code, run := runMigration(t, s, "")
	if code != http.StatusOK || run.DryRun {
		t.Fatalf("migration = %d %+v", code, run)
	}
	if got := strings.Join(migratedIDs(run), ","); got != "legacy,unstamped" {
		t.Errorf("migration moved %q, want legacy,unstamped", got)
	}
	if got := linksDropped(run); got["legacy"] != 2 || got["unstamped"] != 0 {
		t.Errorf("migration links_dropped = %v, want legacy:2 unstamped:0", got)
	}
	for _, id := range []string{"legacy", "unstamped"} {
		info, err := canvas.Get(s.canvasesDir, s.metaDir, id)
		if err != nil {
			t.Fatal(err)
		}
		if info.Owner.Address != "op@example.com" || info.PreviousOwner.Address != "admin" {
			t.Errorf("%s owner/previous = %q/%q, want op@example.com/admin", id, info.Owner, info.PreviousOwner)
		}
	}
	if got := ownerOf(t, s, "alices"); got != "alice@example.com" {
		t.Errorf("alices owner = %q, want it untouched", got)
	}
	if _, grants, _ := canvas.GetOwnerGrants(s.metaDir, "legacy"); len(grants) != 1 || grants[0].Target != "bob@example.com" {
		t.Errorf("legacy grants = %+v, want only bob's kept (links dropped)", grants)
	}
	if _, ok, err := s.canvasData.Bind("legacy", shared).Get("k"); err != nil || !ok {
		t.Errorf("legacy shared data after migration: ok=%v err=%v, want it kept (the migration purges nothing)", ok, err)
	}

	code, again := runMigration(t, s, "")
	if code != http.StatusOK || len(again.Canvases) != 0 {
		t.Errorf("re-run = %d moved %v, want nothing", code, migratedIDs(again))
	}
}

// TestOperatorMigrationRefusals: the migration runs only for the bare admin
// token, only with an operator configured, and only when that operator is an
// enabled account its address is bound to. Every refusal changes nothing.
func TestOperatorMigrationRefusals(t *testing.T) {
	t.Run("callers other than the admin token", func(t *testing.T) {
		s, auth, idp := operatorHub(t)
		ownedCanvas(t, s, "legacy", "admin")
		alice := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
		for name, call := range ownershipCallers(t, s, alice) {
			if rec := call(http.MethodPost, operatorMigrationPath, ""); rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
				t.Errorf("%s: migration = %d (%q), want 401 or 403", name, rec.Code, rec.Body.String())
			}
		}
		if got := ownerOf(t, s, "legacy"); got != "admin" {
			t.Errorf("owner = %q, want admin", got)
		}
	})

	for _, c := range []struct {
		name    string
		setup   func(t *testing.T, s *Server)
		query   string
		want    int
		wantMsg string
	}{
		{"no operator configured", func(t *testing.T, s *Server) { s.hubCfg.operatorEmail = "" }, "", http.StatusConflict, "--operator-email"},
		{"operator never signed in", func(t *testing.T, s *Server) { s.hubCfg.operatorEmail = "ghost@example.com" }, "", http.StatusConflict, "no account owns"},
		{"operator unverified", func(t *testing.T, s *Server) {
			s.hubCfg.operatorEmail = "unverified@example.com"
			bindAccount(t, s, "sub-u", "unverified@example.com", false)
		}, "", http.StatusConflict, "no account owns"},
		{"operator disabled", func(t *testing.T, s *Server) {
			if _, _, err := s.accounts.SetDisabled("sub-op", true); err != nil {
				t.Fatal(err)
			}
		}, "", http.StatusConflict, "is disabled"},
		{"bad dry_run", nil, "?dry_run=maybe", http.StatusBadRequest, "dry_run"},
		{"account store unreadable", func(t *testing.T, s *Server) {
			if err := os.WriteFile(filepath.Join(s.metaDir, "accounts.json"), []byte("{ not json"), 0o600); err != nil {
				t.Fatal(err)
			}
			s.accounts = account.New(s.metaDir)
		}, "", http.StatusServiceUnavailable, "unavailable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _, _ := operatorHub(t)
			ownedCanvas(t, s, "legacy", "admin")
			if c.setup != nil {
				c.setup(t, s)
			}
			rec := apiRequest(t, s, http.MethodPost, operatorMigrationPath+c.query, adminCreds, "")
			if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.wantMsg) {
				t.Errorf("migration = %d (%q), want %d mentioning %q", rec.Code, rec.Body.String(), c.want, c.wantMsg)
			}
			if got := ownerOf(t, s, "legacy"); got != "admin" {
				t.Errorf("owner after a refused migration = %q, want admin", got)
			}
		})
	}
}

// TestOperatorEmailOption: HubOptions.OperatorEmail reaches the hub trimmed.
func TestOperatorEmailOption(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0, IdleTimeout: time.Hour, NoAuth: true}
	s, err := NewHub(cfg, HubOptions{PushToken: "test-push-token", AllowCIDRs: []string{"127.0.0.0/8"}, OperatorEmail: "  op@example.com "})
	if err != nil {
		t.Fatal(err)
	}
	if s.hubCfg.operatorEmail != "op@example.com" {
		t.Errorf("operatorEmail = %q, want op@example.com", s.hubCfg.operatorEmail)
	}
}

// TestTransferRechecksTheAccountUnderTheLock: the target account is resolved
// again once the transfer holds the canvas's locks, so an account disabled
// between the request's check and the move does not receive the canvas, and
// nothing is purged.
func TestTransferRechecksTheAccountUnderTheLock(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "c", "admin")
	bindAccount(t, s, "sub-bob", "bob@example.com", true)
	shared := canvasdata.Bucket{Scope: canvasdata.Shared}
	if _, err := s.canvasData.Bind("c", shared).Set("k", []byte(`1`), canvasdata.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	raced := false
	s.hubCfg.beforeWriteLock = func([]string) {
		raced = true
		setDisabled(t, s, "sub-bob", true)
	}
	rec := transferReq(t, s, "c", adminCreds, `{"to":"bob@example.com"}`)
	s.hubCfg.beforeWriteLock = nil
	if !raced {
		t.Fatalf("the transfer never reached the lock (%d %q)", rec.Code, rec.Body.String())
	}
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "disabled") {
		t.Errorf("transfer to an account disabled under the lock = %d (%q), want 409 naming it disabled", rec.Code, rec.Body.String())
	}
	if got := ownerOf(t, s, "c"); got != "admin" {
		t.Errorf("owner = %q, want admin (not moved)", got)
	}
	if _, ok, err := s.canvasData.Bind("c", shared).Get("k"); err != nil || !ok {
		t.Errorf("shared data after a refused transfer: ok=%v err=%v, want it kept", ok, err)
	}
}

// TestOperatorMigrationListsAdminDevices: the migration (dry run included)
// lists the live devices owned by "admin" (any spelling) -- id and name,
// nothing else -- and, separately, the live devices the admin token minted for
// an address no account is bound to, for the operator to revoke. A revoked
// one is not listed, a device of a bound address or pinned to an account is
// not unbound, and the migration revokes nothing itself.
func TestOperatorMigrationListsAdminDevices(t *testing.T) {
	s, _, _ := operatorHub(t)
	_, live, err := s.devices.Mint("old-ci", "admin", "")
	if err != nil {
		t.Fatal(err)
	}
	_, gone, err := s.devices.Mint("retired", "admin", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.devices.Revoke(gone.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	_, spelled, err := s.devices.Mint("old-ci-2", "ADMIN", "")
	if err != nil {
		t.Fatal(err)
	}
	_, unbound, err := s.devices.Mint("bob-ci", "bob@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	mintDevice(t, s, "op-ci", "op@example.com") // bound: the operator's
	if _, _, err := s.devices.Mint("carol-laptop", "carol@example.com", "sub-carol"); err != nil {
		t.Fatal(err) // pinned to an account
	}

	for _, q := range []string{"?dry_run=true", ""} {
		rec := apiRequest(t, s, http.MethodPost, operatorMigrationPath+q, adminCreds, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("migration%s = %d (%q)", q, rec.Code, rec.Body.String())
		}
		var raw struct {
			AdminDevices   []map[string]any `json:"admin_devices"`
			UnboundDevices []map[string]any `json:"unbound_devices"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		ids := map[any]bool{}
		for _, d := range raw.AdminDevices {
			ids[d["id"]] = true
			if len(d) != 2 {
				t.Errorf("migration%s admin device %v carries more than id and name", q, d)
			}
		}
		if len(raw.AdminDevices) != 2 || !ids[live.ID] || !ids[spelled.ID] {
			t.Errorf("migration%s admin_devices = %v, want %s/old-ci and %s/old-ci-2", q, raw.AdminDevices, live.ID, spelled.ID)
		}
		if len(raw.UnboundDevices) != 1 || raw.UnboundDevices[0]["id"] != unbound.ID || raw.UnboundDevices[0]["name"] != "bob-ci" || len(raw.UnboundDevices[0]) != 2 {
			t.Errorf("migration%s unbound_devices = %v, want only %s/bob-ci, id and name", q, raw.UnboundDevices, unbound.ID)
		}
	}
	if d, ok, err := s.devices.Get(live.ID); err != nil || !ok || d.Revoked {
		t.Errorf("the migration revoked the admin device: %+v ok=%v err=%v", d, ok, err)
	}
}

// TestForeignEmailClaimantIsNotTheOwner: an account that asserts an address
// bound to another account (an IdP that let it sign in with
// email_verified=false) is not matched by that address (#208) -- not by its
// session, not by a device pinned to it, not as a forwarded actor naming its
// subject -- and a forwarded actor whose id is no account here at all (an IdP
// user who has never signed in to the hub) is
// refused outright. The operator's migrated canvas, and a grant to the
// operator's address, stay the operator's.
func TestForeignEmailClaimantIsNotTheOwner(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	withAttestor(t, s)
	holder := hubLogin(t, s, idp, "sub-op", "op@example.com", true, nil)
	claimant := hubLogin(t, s, idp, "sub-mallory", "op@example.com", false, nil)
	ownedCanvas(t, s, "migrated", "op@example.com")
	ownedCanvas(t, s, "bobs", "bob@example.com")
	if err := canvas.AddGrant(s.metaDir, "bobs", canvas.Grant{Kind: canvas.GrantUser, Target: "op@example.com"}); err != nil {
		t.Fatal(err)
	}
	claimantDevice, _, err := s.devices.Mint("laptop", "op@example.com", "sub-mallory")
	if err != nil {
		t.Fatal(err)
	}
	read := func(id string, do func(method, path, body string) *httptest.ResponseRecorder) int {
		return do(http.MethodGet, "/api/canvases/"+id+"/files/index.html", "").Code
	}
	via := func(creds apiCreds) func(method, path, body string) *httptest.ResponseRecorder {
		return func(method, path, body string) *httptest.ResponseRecorder {
			return apiRequest(t, s, method, path, creds, body)
		}
	}
	attestor := func(sub string) func(method, path, body string) *httptest.ResponseRecorder {
		return func(method, path, body string) *httptest.ResponseRecorder {
			return attestorRequest(t, s, method, path, attestedActor(s, sub, "op@example.com"), body)
		}
	}

	for _, id := range []string{"migrated", "bobs"} {
		if code := read(id, via(apiCreds{cookie: holder})); code != http.StatusOK {
			t.Errorf("holder's session reading %s = %d, want 200", id, code)
		}
		if code := read(id, attestor("sub-op")); code != http.StatusOK {
			t.Errorf("forwarded actor naming the holder, reading %s = %d, want 200", id, code)
		}
	}
	claimants := map[string]func(method, path, body string) *httptest.ResponseRecorder{
		"session":                                                  via(apiCreds{cookie: claimant}),
		"device pinned to the claimant":                            via(apiCreds{bearer: claimantDevice}),
		"forwarded actor naming the claimant":                      attestor("sub-mallory"),
		"forwarded actor whose id is no account here":              attestor("sub-never-signed-in"),
		"admin-bearer forwarded actor whose id is no account here": via(apiCreds{bearer: "test-push-token", actorSub: "sub-never-signed-in", actorEmail: "op@example.com"}),
	}
	for name, do := range claimants {
		for _, id := range []string{"migrated", "bobs"} {
			if code := read(id, do); code == http.StatusOK {
				t.Errorf("claimant's %s reading %s = 200, want refused", name, id)
			}
		}
		if rec := do(http.MethodDelete, "/api/canvases/migrated", ""); rec.Code < 400 {
			t.Errorf("claimant's %s deleting the migrated canvas = %d, want refused", name, rec.Code)
		}
		if rec := do(http.MethodPost, "/api/canvases", `{"id":"as-op-`+strings.ReplaceAll(name, " ", "-")+`"}`); rec.Code != http.StatusForbidden {
			t.Errorf("claimant's %s creating a canvas = %d (%q), want 403", name, rec.Code, rec.Body.String())
		}
	}
	if !canvas.Exists(s.canvasesDir, "migrated") {
		t.Fatal("the claimant deleted the migrated canvas")
	}
	if got := ownerOf(t, s, "migrated"); got != "op@example.com" {
		t.Errorf("migrated owner = %q, want op@example.com", got)
	}
}

// TestRecoveryRefusalsHappenAtTheGate pins the gate's half of the two
// recovery-only rules, which the handlers' own checks would otherwise mask:
// a refused create never reaches a handler (no write lock is taken, a push
// body is never extracted), and a transfer from any credential but the admin
// token is the gate's refusal, not the handler's.
func TestRecoveryRefusalsHappenAtTheGate(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "legacy", "admin")
	ownedCanvas(t, s, "alices", "alice@example.com")
	adminDevice := mintDevice(t, s, "old-ci", "admin")
	tarBody := string(buildTar(t, []tarEntry{regFile("index.html", "x")}))
	admin := apiCreds{bearer: "test-push-token"}
	adminActor := apiCreds{bearer: "test-push-token", actorSub: "sub-victim", actorEmail: "victim@example.com"}
	rows := []struct {
		name, path, body string
		creds            apiCreds
	}{
		{"admin create", "/api/canvases", `{"id":"n1"}`, admin},
		{"admin push of a new id", "/api/push/n2", tarBody, admin},
		{"admin copy to a new id", "/api/canvases/legacy/copy", `{"to":"n3"}`, admin},
		{"admin bearer with an actor, create", "/api/canvases", `{"id":"n4"}`, adminActor},
		{"device owned by admin, push of a new id", "/api/push/n5", tarBody, apiCreds{bearer: adminDevice}},
	}
	for _, c := range rows {
		t.Run(c.name, func(t *testing.T) {
			locked := false
			s.hubCfg.beforeWriteLock = func([]string) { locked = true }
			rec := apiRequest(t, s, http.MethodPost, c.path, c.creds, c.body)
			s.hubCfg.beforeWriteLock = nil
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s = %d (%q), want 403", c.name, rec.Code, rec.Body.String())
			}
			if locked {
				t.Errorf("%s reached the handler's write lock: the gate did not refuse it", c.name)
			}
		})
	}

	bindAccount(t, s, "sub-alice", "alice@example.com", true)
	aliceDevice, _, err := s.devices.Mint("laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	rec := transferReq(t, s, "alices", apiCreds{bearer: aliceDevice}, `{"to":"bob@example.com"}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "requires the admin push token") {
		t.Fatalf("owner's device transferring its canvas = %d (%q), want 403", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); strings.HasPrefix(ct, "application/json") {
		t.Errorf("the transfer refusal came from the handler (Content-Type %q), want the gate's", ct)
	}
}

// TestHubOwnerReadsFailClosed: on a hub, a create on an existing id and an
// overwrite copy read the canvas's recorded owner strictly. Metadata that
// cannot be read fails the request (500) and is left as it was, rather than
// reading as "no owner" and being re-recorded as admin's.
func TestHubOwnerReadsFailClosed(t *testing.T) {
	const corrupt = "{corrupt"
	setup := func(t *testing.T) *Server {
		t.Helper()
		s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
		ownedCanvas(t, s, "src", "admin")
		ownedCanvas(t, s, "c", "alice@example.com")
		if err := os.WriteFile(filepath.Join(s.metaDir, "c.json"), []byte(corrupt), 0o644); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, c := range []struct{ name, path, body string }{
		{"create on an existing id", "/api/canvases", `{"id":"c","title":"T"}`},
		{"overwrite copy", "/api/canvases/src/copy", `{"to":"c","overwrite":true}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := setup(t)
			rec := apiRequest(t, s, http.MethodPost, c.path, adminCreds, c.body)
			if rec.Code != http.StatusInternalServerError {
				t.Errorf("%s over unreadable metadata = %d (%q), want 500", c.name, rec.Code, rec.Body.String())
			}
			if got, err := os.ReadFile(filepath.Join(s.metaDir, "c.json")); err != nil || string(got) != corrupt {
				t.Errorf("metadata after a refused %s = %q (err %v), want it untouched", c.name, got, err)
			}
		})
	}
}
