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
	return ownerOrAdmin(owner)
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
// enabled account its address is bound to (a verified sign-in claimed it), and
// to the address that account signs in with now -- never to a typo, an
// unverified claimant, or a disabled account.
func TestTransferTargetMustBeAUsableAccount(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "c", "admin")
	bindAccount(t, s, "sub-unverified", "unverified@example.com", false)
	bindAccount(t, s, "sub-dis", "disabled@example.com", true)
	if _, _, err := s.accounts.SetDisabled("sub-dis", true); err != nil {
		t.Fatal(err)
	}
	// moved@ was bound by sub-mover, who now signs in as new@: the binding is
	// sticky, but the canvas must name the address the sessions carry.
	bindAccount(t, s, "sub-mover", "moved@example.com", true)
	bindAccount(t, s, "sub-mover", "new@example.com", true)

	for _, c := range []struct{ name, body, wantMsg string }{
		{"no account", `{"to":"nobody@example.com"}`, "no account owns"},
		{"unverified address", `{"to":"unverified@example.com"}`, "no account owns"},
		{"disabled account", `{"to":"disabled@example.com"}`, "is disabled"},
		{"address its account moved off", `{"to":"moved@example.com"}`, "now signs in as new@example.com"},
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
// the canvas, keeps its sharing, uses the account's own spelling of the
// address (ownership still matches on it exactly), is a no-op when repeated,
// and with "from" refuses a canvas that has changed hands.
func TestTransferRecordsPreviousOwnerAndKeepsGrants(t *testing.T) {
	s, _, _ := newOIDCHub(t)
	ownedCanvas(t, s, "c", "admin")
	if err := canvas.AddGrant(s.metaDir, "c", canvas.Grant{Kind: "user", Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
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
	if got != (transferResponse{ID: "c", Owner: "alice@example.com", PreviousOwner: "admin", Transferred: true}) {
		t.Errorf("response = %+v", got)
	}
	info, err := canvas.Get(s.canvasesDir, s.metaDir, "c")
	if err != nil {
		t.Fatal(err)
	}
	if info.Owner != "alice@example.com" || info.PreviousOwner != "admin" {
		t.Errorf("stored owner/previous = %q/%q, want alice@example.com/admin", info.Owner, info.PreviousOwner)
	}
	if _, grants, _ := canvas.GetOwnerGrants(s.metaDir, "c"); len(grants) != 1 || grants[0].Target != "bob@example.com" {
		t.Errorf("grants after transfer = %+v, want bob's grant kept", grants)
	}

	// A canvas with no owner on record is admin-owned, and its transfer
	// records "admin" as the previous owner, not nothing.
	ownedCanvas(t, s, "unstamped", "")
	if rec := transferReq(t, s, "unstamped", adminCreds, `{"to":"alice@example.com"}`); rec.Code != http.StatusOK {
		t.Fatalf("transfer of an unstamped canvas = %d (%q)", rec.Code, rec.Body.String())
	}
	if info, err := canvas.Get(s.canvasesDir, s.metaDir, "unstamped"); err != nil || info.PreviousOwner != "admin" {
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
// owner, keeps grants and stored data, leaves everyone else's canvases alone,
// and moves nothing on a re-run. The dry run reports exactly that set and
// changes nothing.
func TestOperatorMigration(t *testing.T) {
	s, _, _ := operatorHub(t)
	ownedCanvas(t, s, "legacy", "admin")
	ownedCanvas(t, s, "unstamped", "")
	ownedCanvas(t, s, "alices", "alice@example.com")
	if err := canvas.AddGrant(s.metaDir, "legacy", canvas.Grant{Kind: "user", Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	shared := canvasdata.Bucket{Scope: canvasdata.Shared}
	if err := s.canvasData.Set("legacy", shared, "k", []byte(`1`), nil); err != nil {
		t.Fatal(err)
	}

	code, dry := runMigration(t, s, "?dry_run=true")
	if code != http.StatusOK || !dry.DryRun {
		t.Fatalf("dry run = %d %+v", code, dry)
	}
	if got := strings.Join(migratedIDs(dry), ","); got != "legacy,unstamped" {
		t.Errorf("dry run lists %q, want legacy,unstamped", got)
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
	for _, id := range []string{"legacy", "unstamped"} {
		info, err := canvas.Get(s.canvasesDir, s.metaDir, id)
		if err != nil {
			t.Fatal(err)
		}
		if info.Owner != "op@example.com" || info.PreviousOwner != "admin" {
			t.Errorf("%s owner/previous = %q/%q, want op@example.com/admin", id, info.Owner, info.PreviousOwner)
		}
	}
	if got := ownerOf(t, s, "alices"); got != "alice@example.com" {
		t.Errorf("alices owner = %q, want it untouched", got)
	}
	if _, grants, _ := canvas.GetOwnerGrants(s.metaDir, "legacy"); len(grants) != 1 || grants[0].Target != "bob@example.com" {
		t.Errorf("legacy grants = %+v, want bob's kept", grants)
	}
	if _, ok, err := s.canvasData.Get("legacy", shared, "k"); err != nil || !ok {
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
