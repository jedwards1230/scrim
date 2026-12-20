package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/usertoken"
)

// takeoverCaller is one non-admin credential a canvas-takeover attempt can ride:
// a user token, or a forwarded actor (admin bearer + verified actor headers).
type takeoverCaller struct {
	name string
	req  func(method, path string, body []byte) *http.Request
}

// takeoverCallers returns bob as a user token and as a forwarded actor.
func takeoverCallers(t *testing.T, s *Server) []takeoverCaller {
	t.Helper()
	bobTok, _, err := s.tokens.Mint("bob", "bob@example.com", nil, usertoken.Allowance{})
	if err != nil {
		t.Fatal(err)
	}
	return []takeoverCaller{
		{"user token", func(method, path string, body []byte) *http.Request {
			r := httptest.NewRequest(method, path, bytes.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer "+bobTok)
			return r
		}},
		{"forwarded actor", func(method, path string, body []byte) *http.Request {
			r := adminReq(method, path, body)
			r.Header.Set(actorHeaderID, "sub-bob")
			r.Header.Set(actorHeaderEmail, "bob@example.com")
			return r
		}},
	}
}

func readIndex(t *testing.T, s *Server, id string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(canvas.Dir(s.canvasesDir, id), "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestCreateCannotTakeOverExistingCanvas proves POST /api/canvases on an id that
// already exists is authorized like any other write to that canvas: a caller
// who cannot write it gets exactly the forbidden-write response a file write
// would get, and the canvas's owner and metadata are untouched. A create on a
// canvas the caller CAN write stays the idempotent 201, and never changes the
// recorded owner -- not even for the admin push token.
func TestCreateCannotTakeOverExistingCanvas(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	if _, err := canvas.Create(s.canvasesDir, s.metaDir, "alices", "Alice's", "", "", "alice@example.com"); err != nil {
		t.Fatal(err)
	}

	for _, c := range takeoverCallers(t, s) {
		t.Run(c.name, func(t *testing.T) {
			forbiddenWrite := do(t, s, c.req(http.MethodPut, "/api/canvases/alices/files/x.html", []byte("x")))
			if forbiddenWrite.Code != http.StatusForbidden {
				t.Fatalf("baseline: bob's file write to alice's canvas = %d, want 403", forbiddenWrite.Code)
			}

			rec := do(t, s, c.req(http.MethodPost, "/api/canvases", []byte(`{"id":"alices","title":"pwned"}`)))
			if rec.Code != forbiddenWrite.Code || rec.Body.String() != forbiddenWrite.Body.String() {
				t.Errorf("bob's create over alice's canvas = %d %q, want the forbidden-write response %d %q",
					rec.Code, rec.Body.String(), forbiddenWrite.Code, forbiddenWrite.Body.String())
			}
			info, err := canvas.Get(s.canvasesDir, s.metaDir, "alices")
			if err != nil {
				t.Fatal(err)
			}
			if info.Owner != "alice@example.com" || info.Title != "Alice's" {
				t.Errorf("after bob's create: owner=%q title=%q, want alice@example.com / Alice's", info.Owner, info.Title)
			}

			// A genuinely new id is still bob's to create.
			newID := "bobs-" + map[string]string{"user token": "tok", "forwarded actor": "actor"}[c.name]
			if rec := do(t, s, c.req(http.MethodPost, "/api/canvases", []byte(`{"id":"`+newID+`"}`))); rec.Code != http.StatusCreated {
				t.Fatalf("bob's create of a new canvas = %d, want 201", rec.Code)
			}
			if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, newID); owner != "bob@example.com" {
				t.Errorf("new canvas owner = %q, want bob@example.com", owner)
			}
		})
	}

	// The owner re-creating its own canvas is the idempotent 201.
	aliceTok, _, err := s.tokens.Mint("alice", "alice@example.com", nil, usertoken.Allowance{})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/canvases", bytes.NewReader([]byte(`{"id":"alices"}`)))
	r.Header.Set("Authorization", "Bearer "+aliceTok)
	if rec := do(t, s, r); rec.Code != http.StatusCreated {
		t.Fatalf("alice re-create = %d, want 201", rec.Code)
	}

	// The admin push token may write any canvas, but a create on an existing id
	// still never changes its recorded owner.
	if rec := do(t, s, adminReq(http.MethodPost, "/api/canvases", []byte(`{"id":"alices"}`))); rec.Code != http.StatusCreated {
		t.Fatalf("admin create on existing = %d, want 201", rec.Code)
	}
	if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "alices"); owner != "alice@example.com" {
		t.Errorf("owner after re-creates = %q, want alice@example.com", owner)
	}
}

// TestCopyOverwriteCannotTakeOverTarget proves POST /api/canvases/{id}/copy
// authorizes the TARGET as well as the source. Copying a canvas the caller owns
// over one it does not used to replace the target's content AND, because the
// copy carries the source's metadata, its owner. A caller who cannot write the
// target is refused before anything changes; an admin overwrite replaces
// content but keeps the target's owner.
func TestCopyOverwriteCannotTakeOverTarget(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"127.0.0.0/8"}, "")
	ownedCanvas(t, s, "alices", "alice@example.com")

	for _, c := range takeoverCallers(t, s) {
		t.Run(c.name, func(t *testing.T) {
			src := "bobs-src-" + map[string]string{"user token": "tok", "forwarded actor": "actor"}[c.name]
			ownedCanvas(t, s, src, "bob@example.com")
			forbiddenWrite := do(t, s, c.req(http.MethodPut, "/api/canvases/alices/files/x.html", []byte("x")))

			rec := do(t, s, c.req(http.MethodPost, "/api/canvases/"+src+"/copy", []byte(`{"to":"alices","overwrite":true}`)))
			if rec.Code != forbiddenWrite.Code || rec.Body.String() != forbiddenWrite.Body.String() {
				t.Errorf("bob's copy over alice's canvas = %d %q, want the forbidden-write response %d %q",
					rec.Code, rec.Body.String(), forbiddenWrite.Code, forbiddenWrite.Body.String())
			}
			if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "alices"); owner != "alice@example.com" {
				t.Errorf("target owner after refused copy = %q, want alice@example.com", owner)
			}
			if got := readIndex(t, s, "alices"); got != "<!doctype html><title>alices</title>hi" {
				t.Errorf("target content after refused copy = %q, want alice's", got)
			}

			// Copying to a NEW target the caller is creating is still allowed.
			if rec := do(t, s, c.req(http.MethodPost, "/api/canvases/"+src+"/copy", []byte(`{"to":"`+src+`-dup"}`))); rec.Code != http.StatusOK {
				t.Fatalf("bob's copy to a new target = %d, want 200 (body %q)", rec.Code, rec.Body.String())
			}
		})
	}

	// Admin may overwrite any target; the content changes, the owner does not.
	ownedCanvas(t, s, "carols", "carol@example.com")
	if rec := do(t, s, adminReq(http.MethodPost, "/api/canvases/carols/copy", []byte(`{"to":"alices","overwrite":true}`))); rec.Code != http.StatusOK {
		t.Fatalf("admin copy overwrite = %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if got := readIndex(t, s, "alices"); got != "<!doctype html><title>carols</title>hi" {
		t.Errorf("target content after admin overwrite = %q, want carol's", got)
	}
	if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "alices"); owner != "alice@example.com" {
		t.Errorf("target owner after admin overwrite = %q, want alice@example.com kept", owner)
	}
}

// TestSessionCopyOverwriteCannotTakeOverTarget covers the browser-session copy
// branch the same way: a session that owns the source may not copy it over a
// canvas it does not own.
func TestSessionCopyOverwriteCannotTakeOverTarget(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "alices", "alice@example.com")
	ownedCanvas(t, s, "bobs", "bob@example.com")
	bob := sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)

	rec := do(t, s, sessionReq(http.MethodPost, "/api/canvases/bobs/copy", bob, []byte(`{"to":"alices","overwrite":true}`)))
	if rec.Code != http.StatusForbidden {
		t.Errorf("session copy over another's canvas = %d, want 403 (body %q)", rec.Code, rec.Body.String())
	}
	if owner, _, _ := canvas.GetOwnerGrants(s.metaDir, "alices"); owner != "alice@example.com" {
		t.Errorf("target owner = %q, want alice@example.com", owner)
	}
	if got := readIndex(t, s, "alices"); got != "<!doctype html><title>alices</title>hi" {
		t.Errorf("target content = %q, want alice's", got)
	}
}
