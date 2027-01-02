package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/config"
)

// TestDefaultServerHasNoHubSurface is the HARD INVARIANT test: the default
// daemon path (server.New) gets zero new behavior, deps, or surface from
// hub mode. It asserts both halves in one place:
//
//  1. A default-mode Server's hubCfg is nil (isHub() is false), and its
//     routes() never registers the push route at all -- POST /api/push/foo
//     returns 404, not merely "401 from some gate", proving the route
//     itself doesn't exist rather than existing-but-rejecting.
//  2. A default-mode Server does not CIDR-gate: a request carrying a
//     non-loopback RemoteAddr is served exactly as it always has been --
//     still capability-token gated by withAuth (unchanged), never 403'd by
//     a CIDR check that must not run in this mode at all.
func TestDefaultServerHasNoHubSurface(t *testing.T) {
	ed, err := editor()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := config.Config{
		Dir:         dir,
		Host:        "127.0.0.1",
		Port:        0,
		IdleTimeout: time.Hour,
		NoAuth:      true,
		AllowHost:   "example.com",
	}
	s := New(cfg)

	if s.isHub() {
		t.Fatal("server.New(cfg) reports isHub() = true, want false")
	}
	if s.hubCfg != nil {
		t.Fatal("server.New(cfg) has a non-nil hubCfg, want nil")
	}

	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)

	// 1. The push route doesn't exist at all in default mode.
	resp, err := http.Post(ts.URL+"/api/push/foo", "application/x-tar", nil)
	if err != nil {
		t.Fatalf("POST /api/push/foo: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("POST /api/push/foo status = %d, want 404 (route not registered in default mode)", resp.StatusCode)
	}

	// 1b. A representative sample of the machine-API routes -- the list-files,
	// read-file, copy, snapshot, and spec routes -- are absent in default mode
	// too, hub-only exactly like push. A 404 (not a gate rejection) proves the
	// routes themselves are unregistered. It is a sample, not the full hub-only
	// set: grants and /api/tokens* have no absence assertion here.
	for _, mr := range []struct {
		method, path string
	}{
		{http.MethodGet, "/api/comment-inbox"},
		{http.MethodGet, "/api/canvases/foo/comments"},
		{http.MethodPost, "/api/canvases/foo/comments"},
		{http.MethodGet, "/api/canvases/foo/files"},
		{http.MethodGet, "/api/canvases/foo/files/index.html"},
		{http.MethodPost, "/api/canvases/foo/copy"},
		{http.MethodPatch, "/api/canvases/foo/labels"},
		{http.MethodGet, "/api/canvases/foo/snapshots"},
		{http.MethodGet, "/api/canvases/foo/snapshots/bar/files/index.html"},
		{http.MethodGet, "/api/openapi.yaml"},
		// Editing markdown in the browser saves with a person's session.
		{http.MethodGet, ed.path},
		// The readiness probe is hub-only: the local daemon has no state
		// stores to report on.
		{http.MethodGet, readyzPath},
		// The browser-session registry endpoints are hub-only too: the local
		// daemon has no OIDC, no sessions, and must gain no surface from #145.
		{http.MethodGet, "/api/sessions"},
		{http.MethodDelete, "/api/sessions/abc"},
		// The agent-connection registry is hub-only as well: list, revoke and
		// the owner's restore.
		{http.MethodGet, "/api/agent-connections"},
		{http.MethodDelete, "/api/agent-connections/abc"},
		{http.MethodPost, "/api/agent-connections/abc/restore"},
		// Canvas storage (#200) is hub-only: the local daemon has no store, and
		// its frames get no storage client (TestFrameStorageClientInjection).
		{http.MethodGet, "/api/canvases/foo/data/shared"},
		{http.MethodGet, "/api/canvases/foo/data/viewer/k"},
		{http.MethodPut, "/api/canvases/foo/data/shared/k"},
		{http.MethodDelete, "/api/canvases/foo/data/shared/k"},
		{http.MethodPost, "/api/canvases/foo/data/local"},
		{http.MethodGet, "/api/canvases/foo/collections/notes"},
		{http.MethodPut, "/api/canvases/foo/collections/notes"},
		{http.MethodGet, "/api/canvases/foo/collections/notes/first"},
		{http.MethodPut, "/api/canvases/foo/collections/notes/first"},
		{http.MethodDelete, "/api/canvases/foo/collections/notes/first"},
		{http.MethodGet, "/api/canvases/foo/uploads"},
		{http.MethodPost, "/api/canvases/foo/uploads"},
		{http.MethodPut, "/api/canvases/foo/uploads/policy"},
		{http.MethodGet, "/api/canvases/foo/uploads/file"},
		{http.MethodDelete, "/api/canvases/foo/uploads/file"},
		// So are the account-record admin endpoints (#187).
		{http.MethodGet, "/api/accounts"},
		{http.MethodPatch, "/api/accounts/sub-1"},
		// And `scrim login`'s surface (#189): the bearer's whoami and
		// self-logout, and the CLI login page and code exchange.
		{http.MethodGet, "/api/whoami"},
		{http.MethodPost, "/api/logout"},
		{http.MethodGet, "/cli/login"},
		{http.MethodPost, "/cli/login"},
		{http.MethodPost, "/cli/token"},
		// The operator's ownership moves (#192): transfer and the migration.
		{http.MethodPost, "/api/canvases/foo/transfer"},
		{http.MethodPost, operatorMigrationPath},
		// The identity migration (#208).
		{http.MethodPost, identityMigrationPath},
		// Recently deleted: the local daemon deletes at once.
		{http.MethodGet, "/deleted"},
		{http.MethodGet, "/api/deleted-canvases"},
		{http.MethodPost, "/api/deleted-canvases/abc/restore"},
		{http.MethodDelete, "/api/deleted-canvases/abc"},
		// Tool connections need an Accounts hub, and an operator who asked.
		{http.MethodGet, "/api/tool-connections"},
		{http.MethodPost, "/api/tool-connections/inspect"},
		{http.MethodPost, "/api/tool-connections/notes/check"},
		{http.MethodDelete, "/api/tool-connections/notes"},
		{http.MethodPost, "/tool-connections/notes/connect"},
		{http.MethodGet, "/tool-connections/notes/callback"},
	} {
		req := httptest.NewRequest(mr.method, mr.path, nil)
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404 (hub-only route absent in default mode)", mr.method, mr.path, rec.Code)
		}
		// The mux's own not-found body, not a handler's: several hub handlers
		// answer 404 themselves when their store is absent, which would pass
		// the status check with the route registered.
		if body := rec.Body.String(); body != "404 page not found\n" {
			t.Errorf("%s %s body = %q, want the mux's not-found (route registered?)", mr.method, mr.path, body)
		}
	}

	// 1c. No hub mode: the local daemon is not a hub, so it reports none and
	// its /api/status carries no hub_mode field at all.
	if got := s.HubMode(); got != "" {
		t.Errorf("server.New(cfg).HubMode() = %q, want empty", got)
	}
	if _, ok := statusJSON(t, s.routes(), "")["hub_mode"]; ok {
		t.Error("default daemon /api/status has a hub_mode field, want it absent")
	}

	// 2. No CIDR gating: a request claiming a non-loopback RemoteAddr must
	// be served identically to one from loopback -- default mode's only
	// gate is withAuth (capability token), which NoAuth: true bypasses
	// entirely here, so both should succeed with 200.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.7:54321" // TEST-NET-3, deliberately non-loopback
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("GET / from non-loopback RemoteAddr status = %d, want 200 (default mode must not CIDR-gate)", rec.Code)
	}
}

// TestDefaultServerAuthUnaffectedByNonLoopbackRemoteAddr confirms the same
// non-CIDR-gating invariant holds when auth IS enabled: a non-loopback
// RemoteAddr changes nothing about withAuth's token requirement -- no token
// still gets 401 (never a CIDR-driven 403), and a valid token still
// succeeds, exactly as if the request had come from loopback.
func TestDefaultServerAuthUnaffectedByNonLoopbackRemoteAddr(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		Dir:         dir,
		Host:        "127.0.0.1",
		Port:        0,
		IdleTimeout: time.Hour,
		NoAuth:      false,
	}
	s := New(cfg)
	s.token = testToken

	routes := s.routes()

	// No token: 401, not 403 -- proves the gate is still withAuth, not a
	// CIDR check that would 403 instead.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.7:54321"
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("GET / (no token, non-loopback RemoteAddr) status = %d, want 401", rec.Code)
	}

	// Valid token: succeeds despite the non-loopback RemoteAddr.
	req2 := httptest.NewRequest(http.MethodGet, "/?t="+testToken, nil)
	req2.RemoteAddr = "203.0.113.7:54321"
	rec2 := httptest.NewRecorder()
	routes.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusFound {
		t.Errorf("GET /?t=<valid> (non-loopback RemoteAddr) status = %d, want 302 (token-stripping redirect)", rec2.Code)
	}
}
