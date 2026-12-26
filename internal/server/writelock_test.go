package server

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/snapshot"
)

// raceCaller is one non-admin credential alice can write with. Each rides a
// different branch of the gate's serveWrite, so the under-lock re-check is
// proven on every plane that reaches a locked handler.
type raceCaller struct {
	name    string
	session bool // the browser-session plane (reaches copy, delete and grants only)
	req     func(method, path string, body []byte) *http.Request
}

func aliceCallers(t *testing.T, s *Server, cookie *http.Cookie) []raceCaller {
	t.Helper()
	withAttestor(t, s)
	tok, _, err := s.devices.Mint("alice", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	return []raceCaller{
		{name: "user token", req: func(method, path string, body []byte) *http.Request {
			r := httptest.NewRequest(method, path, bytes.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+tok)
			return r
		}},
		// The attestor's OAuth plane: on an Accounts hub it is the only
		// forwarded actor taken for an account (#208).
		{name: "forwarded actor", req: func(method, path string, body []byte) *http.Request {
			r := adminReq(method, path, body)
			r.Header.Set("Authorization", "Bearer "+testAttestorToken)
			for k, v := range attestedActor(s, "sub-alice", "alice@example.com") {
				r.Header.Set(k, v)
			}
			return r
		}},
		{name: "session", session: true, req: func(method, path string, body []byte) *http.Request {
			if body == nil {
				body = []byte{}
			}
			return sessionReq(method, path, cookie, body)
		}},
	}
}

// writeRace is one mutating handler raced against an ownership change. alice
// owns canvas "c" (index.html = "<!doctype html><title>c</title>hi") when the
// request reaches the gate; race runs inside lockForWrite after the gate has
// admitted the request and before the lock is taken.
type writeRace struct {
	name        string
	sessionOK   bool                          // the session plane may make this write
	content     bool                          // an Editor may make this write too
	setup       func(t *testing.T, s *Server) // extra state, before the request
	method      string                        // request method
	path        string                        // request path
	body        func(t *testing.T) []byte     // request body (nil = none)
	race        func(t *testing.T, s *Server) // the change inside the window
	assertClean func(t *testing.T, s *Server) // nothing was written
}

const aliceIndex = "<!doctype html><title>c</title>hi"

// giveToCarol is the default race: "c" changes hands between gate and lock.
func giveToCarol(t *testing.T, s *Server) {
	t.Helper()
	if err := canvas.SetOwner(s.metaDir, "c", canvas.Ref{Address: "carol@example.com"}); err != nil {
		t.Fatal(err)
	}
}

func indexUnchanged(t *testing.T, s *Server) {
	t.Helper()
	if got := readIndex(t, s, "c"); got != aliceIndex {
		t.Errorf("index.html = %q, want it untouched (%q)", got, aliceIndex)
	}
}

func writeRaces() []writeRace {
	jsonBody := func(b string) func(*testing.T) []byte { return func(*testing.T) []byte { return []byte(b) } }
	return []writeRace{
		{
			name: "push", content: true, method: http.MethodPost, path: "/api/push/c",
			body: func(t *testing.T) []byte {
				return buildTar(t, []tarEntry{regFile("index.html", "pwned")})
			},
			race: giveToCarol, assertClean: indexUnchanged,
		},
		{
			// The other way a canvas changes hands in the window: it did not
			// exist at the gate (so the push was a create), and another
			// principal created it before the lock.
			name: "push onto a canvas created in the window", content: true, method: http.MethodPost, path: "/api/push/fresh",
			body: func(t *testing.T) []byte {
				return buildTar(t, []tarEntry{regFile("index.html", "pwned")})
			},
			race: func(t *testing.T, s *Server) { ownedCanvas(t, s, "fresh", "carol@example.com") },
			assertClean: func(t *testing.T, s *Server) {
				if got := readIndex(t, s, "fresh"); got != "<!doctype html><title>fresh</title>hi" {
					t.Errorf("carol's canvas index = %q, want hers", got)
				}
				if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "fresh"); owner.Address != "carol@example.com" {
					t.Errorf("carol's canvas owner = %q", owner)
				}
			},
		},
		{
			name: "file write", content: true, method: http.MethodPut, path: "/api/canvases/c/files/index.html",
			body: jsonBody("pwned"), race: giveToCarol, assertClean: indexUnchanged,
		},
		{
			name: "file edit", content: true, method: http.MethodPatch, path: "/api/canvases/c/files/index.html",
			body: jsonBody(`{"old_string":"hi","new_string":"pwned"}`), race: giveToCarol, assertClean: indexUnchanged,
		},
		{
			name: "snapshot create", content: true, method: http.MethodPost, path: "/api/canvases/c/snapshots",
			body: jsonBody(`{"label":"x"}`), race: giveToCarol,
			assertClean: func(t *testing.T, s *Server) {
				entries, err := snapshot.List(s.cfg.VersionsDir(), "c")
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 0 {
					t.Errorf("snapshots = %d, want none taken", len(entries))
				}
			},
		},
		{
			name: "snapshot revert", content: true,
			setup: func(t *testing.T, s *Server) {
				if _, err := snapshot.Create(canvas.Dir(s.canvasesDir, "c"), s.cfg.VersionsDir(), "c", "old"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(canvas.Dir(s.canvasesDir, "c"), "index.html"), []byte("current"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			method: http.MethodPost, path: "", // filled from the snapshot name below
			race: giveToCarol,
			assertClean: func(t *testing.T, s *Server) {
				if got := readIndex(t, s, "c"); got != "current" {
					t.Errorf("index.html = %q, want the un-reverted content", got)
				}
				entries, _ := snapshot.List(s.cfg.VersionsDir(), "c")
				if len(entries) != 1 {
					t.Errorf("snapshots = %d, want only the original (no prerevert safety snapshot)", len(entries))
				}
			},
		},
		{
			name: "create on an existing id", method: http.MethodPost, path: "/api/canvases",
			body: jsonBody(`{"id":"c","title":"pwned"}`), race: giveToCarol,
			assertClean: func(t *testing.T, s *Server) {
				info, err := canvas.Get(s.canvasesDir, s.metaDir, "c")
				if err != nil {
					t.Fatal(err)
				}
				if info.Title == "pwned" {
					t.Error("create rewrote the canvas title")
				}
			},
		},
		{
			name: "copy from a source that changed hands", sessionOK: true,
			method: http.MethodPost, path: "/api/canvases/c/copy", body: jsonBody(`{"to":"c-dup"}`),
			race: giveToCarol,
			assertClean: func(t *testing.T, s *Server) {
				if canvas.Exists(s.canvasesDir, "c-dup") {
					t.Error("copy created the target from a source alice no longer owns")
				}
			},
		},
		{
			name: "copy over a target that changed hands", sessionOK: true,
			setup:  func(t *testing.T, s *Server) { ownedCanvas(t, s, "src", "alice@example.com") },
			method: http.MethodPost, path: "/api/canvases/src/copy", body: jsonBody(`{"to":"c","overwrite":true}`),
			race: giveToCarol, assertClean: indexUnchanged,
		},
		{
			name: "delete", sessionOK: true, method: http.MethodDelete, path: "/api/canvases/c",
			race: giveToCarol,
			assertClean: func(t *testing.T, s *Server) {
				if !canvas.Exists(s.canvasesDir, "c") {
					t.Error("delete removed a canvas alice no longer owns")
				}
			},
		},
		{
			name: "grant create", sessionOK: true, method: http.MethodPost, path: "/api/canvases/c/grants",
			body: jsonBody(`{"kind":"everyone"}`), race: giveToCarol,
			assertClean: func(t *testing.T, s *Server) {
				if _, grants, _ := canvas.GetOwnerGrants(s.metaDir, "c"); len(grants) != 0 {
					t.Errorf("grants = %+v, want none added", grants)
				}
			},
		},
		{
			name: "grant delete", sessionOK: true,
			setup: func(t *testing.T, s *Server) {
				if err := canvas.AddGrant(s.metaDir, "c", canvas.Grant{Kind: canvas.GrantEveryone}); err != nil {
					t.Fatal(err)
				}
			},
			method: http.MethodDelete, path: "/api/canvases/c/grants/everyone", race: giveToCarol,
			assertClean: func(t *testing.T, s *Server) {
				if _, grants, _ := canvas.GetOwnerGrants(s.metaDir, "c"); len(grants) != 1 {
					t.Errorf("grants = %+v, want carol's share kept", grants)
				}
			},
		},
	}
}

// TestWritesRecheckAuthorizationUnderLock pins #193: every mutating handler
// that takes the per-canvas lock re-decides the gate's authorization while
// holding it. The beforeWriteLock seam changes the canvas's ownership (or
// creates it) after the gate admitted alice's write and before the lock is
// taken -- the exact time-of-check/time-of-use window. The write must be refused
// with the very 403 the gate gives that credential for the canvas's new state,
// and the canvas must be untouched.
func TestWritesRecheckAuthorizationUnderLock(t *testing.T) {
	for _, tc := range writeRaces() {
		t.Run(tc.name, func(t *testing.T) {
			s, auth, idp := newOIDCHub(t)
			cookie := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
			for _, c := range aliceCallers(t, s, cookie) {
				if c.session && !tc.sessionOK {
					continue
				}
				t.Run(c.name, func(t *testing.T) {
					resetCanvases(t, s)
					ownedCanvas(t, s, "c", "alice@example.com")
					if tc.setup != nil {
						tc.setup(t, s)
					}
					path := tc.path
					if path == "" {
						entries, err := snapshot.List(s.cfg.VersionsDir(), "c")
						if err != nil || len(entries) != 1 {
							t.Fatalf("snapshot setup: %v %d", err, len(entries))
						}
						path = "/api/canvases/c/snapshots/" + entries[0].Name + "/revert"
					}
					var body []byte
					if tc.body != nil {
						body = tc.body(t)
					}

					raced := 0
					s.hubCfg.beforeWriteLock = func([]string) {
						raced++
						if raced == 1 {
							tc.race(t, s)
						}
					}
					rec := do(t, s, c.req(tc.method, path, body))
					s.hubCfg.beforeWriteLock = nil

					if raced == 0 {
						t.Fatalf("the write never reached lockForWrite (%d %q): the gate refused it, or the handler skips the under-lock re-check",
							rec.Code, rec.Body.String())
					}
					// The gate's own answer for the same request now that the
					// canvas has changed hands: the raced write must be
					// indistinguishable from it.
					gate := do(t, s, c.req(tc.method, path, body))
					if gate.Code != http.StatusForbidden {
						t.Fatalf("control: gate answer after the change = %d %q, want 403", gate.Code, gate.Body.String())
					}
					if rec.Code != gate.Code || rec.Body.String() != gate.Body.String() {
						t.Errorf("raced write = %d %q, want the gate's forbidden-write %d %q",
							rec.Code, rec.Body.String(), gate.Code, gate.Body.String())
					}
					tc.assertClean(t, s)
				})
			}
		})
	}
}

// TestRoleRecheckedUnderLock is the narrower race: alice loses the canvas inside
// the window but keeps a lesser role on it. As an Editor the check under the lock
// must refuse her every owner-only write but not the content writes; as a
// Commenter it must refuse them all.
func TestRoleRecheckedUnderLock(t *testing.T) {
	for _, role := range []string{canvas.RoleEditor, canvas.RoleCommenter} {
		t.Run(role, func(t *testing.T) { raceDownTo(t, role) })
	}
}

func raceDownTo(t *testing.T, role string) {
	for _, tc := range writeRaces() {
		t.Run(tc.name, func(t *testing.T) {
			s, auth, idp := newOIDCHub(t)
			cookie := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
			c := aliceCallers(t, s, cookie)[0]
			ownedCanvas(t, s, "c", "alice@example.com")
			if tc.setup != nil {
				tc.setup(t, s)
			}
			path := tc.path
			if path == "" {
				entries, _ := snapshot.List(s.cfg.VersionsDir(), "c")
				path = "/api/canvases/c/snapshots/" + entries[0].Name + "/revert"
			}
			var body []byte
			if tc.body != nil {
				body = tc.body(t)
			}
			raced := false
			s.hubCfg.beforeWriteLock = func([]string) {
				s.hubCfg.beforeWriteLock = nil
				raced = true
				tc.race(t, s)
				for _, id := range []string{"c", "fresh"} {
					if !canvas.Exists(s.canvasesDir, id) {
						continue
					}
					g := canvas.Grant{Kind: canvas.GrantUser, Target: "alice@example.com", Role: role}
					if err := canvas.AddGrant(s.metaDir, id, g); err != nil {
						t.Fatal(err)
					}
				}
			}
			rec := do(t, s, c.req(tc.method, path, body))
			// An Editor's write is let through to the version check, which
			// refuses it for naming no version.
			want := http.StatusForbidden
			if tc.content && role == canvas.RoleEditor {
				want = http.StatusPreconditionRequired
			}
			if !raced || rec.Code != want {
				t.Errorf("raced=%v: %d %q, want %d", raced, rec.Code, rec.Body.String(), want)
			}
		})
	}
}

// resetCanvases empties the hub's canvases, metadata and versions, so each
// credential's sub-test starts from the same state.
func resetCanvases(t *testing.T, s *Server) {
	t.Helper()
	for _, id := range []string{"c", "c-dup", "src", "fresh"} {
		_ = canvas.Delete(s.canvasesDir, s.metaDir, id)
	}
	if err := os.RemoveAll(s.cfg.VersionsDir()); err != nil {
		t.Fatal(err)
	}
}

// TestLockForWriteAdmitsUnchangedState is the other half of "no behavior
// change": with the hook firing but changing nothing, every write above that
// the gate admits still succeeds.
func TestLockForWriteAdmitsUnchangedState(t *testing.T) {
	for _, tc := range writeRaces() {
		t.Run(tc.name, func(t *testing.T) {
			s, auth, idp := newOIDCHub(t)
			cookie := sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)
			c := aliceCallers(t, s, cookie)[0]
			ownedCanvas(t, s, "c", "alice@example.com")
			if tc.setup != nil {
				tc.setup(t, s)
			}
			path := tc.path
			if path == "" {
				entries, _ := snapshot.List(s.cfg.VersionsDir(), "c")
				path = "/api/canvases/c/snapshots/" + entries[0].Name + "/revert"
			}
			var body []byte
			if tc.body != nil {
				body = tc.body(t)
			}
			var locked []string
			s.hubCfg.beforeWriteLock = func(ids []string) { locked = append(locked, ids...) }
			rec := do(t, s, c.req(tc.method, path, body))
			if rec.Code >= 300 {
				t.Errorf("unraced write = %d %q, want success", rec.Code, rec.Body.String())
			}
			if len(locked) == 0 {
				t.Error("the write never went through lockForWrite")
			}
		})
	}
}

// TestLockForWriteOrdersAndDedupes pins the deadlock-freedom contract: ids are
// locked in sorted order with duplicates collapsed, whatever order the caller
// names them in.
func TestLockForWriteOrdersAndDedupes(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	var got []string
	s.hubCfg.beforeWriteLock = func(ids []string) { got = ids }
	r := adminReq(http.MethodPost, "/x", nil)
	r = r.WithContext(withClaims(r.Context(), identity.Claims{Admin: true}))
	unlock, ok := s.lockForWrite(httptest.NewRecorder(), r, identity.Manage, "zeta", "alpha", "zeta")
	if !ok {
		t.Fatal("admin lockForWrite refused")
	}
	unlock()
	if strings.Join(got, ",") != "alpha,zeta" {
		t.Errorf("locked ids = %v, want [alpha zeta]", got)
	}
}

// TestPushLocksOnlyThroughLockForWrite is the lint-style guard the issue asks
// for: no handler may take a per-canvas lock without the under-lock re-check,
// because all reads and writes serialize through lockCanvas.
// A new mutating handler that locks directly fails here.
func TestPushLocksOnlyThroughLockForWrite(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "lock" {
					return true
				}
				inner, ok := sel.X.(*ast.SelectorExpr)
				if !ok || inner.Sel.Name != "pushLocks" {
					return true
				}
				if fn.Name.Name != "lockCanvas" {
					t.Errorf("%s: %s takes pushLocks directly; use the shared canvas locking helpers",
						fset.Position(sel.Pos()), fn.Name.Name)
				}
				return true
			})
		}
	}
}
