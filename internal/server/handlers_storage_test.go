package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/usertoken"
)

// storageCaller is one way of presenting a storage request: a session cookie,
// a bearer, a share-link secret, or nothing at all.
type storageCaller struct {
	name    string
	cookie  *http.Cookie
	bearer  string
	linkKey string
}

func (c storageCaller) do(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	if c.linkKey != "" {
		path += "?" + url.Values{"k": {c.linkKey}}.Encode()
	}
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	if c.cookie != nil {
		r.AddCookie(c.cookie)
	}
	if c.bearer != "" {
		r.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, r)
	return rec
}

// storageCode decodes a storage error body's code ("" for a non-JSON body, as
// the gate's own refusals are).
func storageCode(rec *httptest.ResponseRecorder) string {
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return body.Code
}

// storageFixture is an OIDC hub with one canvas, "notes", owned by alice and
// shared with bob (user grant) and by link, plus a canvas "other" owned by
// alice with nothing shared. It returns the callers the authz matrix runs.
type storageFixture struct {
	s                                       *Server
	owner, grantee, stranger, link, anon    storageCaller
	admin, ownerToken, granteeToken, forged storageCaller
}

func newStorageFixture(t *testing.T) storageFixture {
	t.Helper()
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "notes", "alice@example.com")
	ownedCanvas(t, s, "other", "alice@example.com")
	if err := canvas.AddGrant(s.metaDir, "notes", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	linkID, secret, err := canvas.NewLink()
	if err != nil {
		t.Fatal(err)
	}
	if err := canvas.AddGrant(s.metaDir, "notes", canvas.Grant{
		Kind: canvas.GrantLink, LinkID: linkID, LinkSecretHash: canvas.HashLinkSecret(secret),
	}); err != nil {
		t.Fatal(err)
	}
	aliceTok, _, err := s.tokens.Mint("alice-cli", "alice@example.com", nil, usertoken.Allowance{})
	if err != nil {
		t.Fatal(err)
	}
	bobTok, _, err := s.tokens.Mint("bob-cli", "bob@example.com", nil, usertoken.Allowance{})
	if err != nil {
		t.Fatal(err)
	}
	return storageFixture{
		s:            s,
		owner:        storageCaller{name: "owner", cookie: sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)},
		grantee:      storageCaller{name: "grantee", cookie: sessionFor(t, auth, idp, "sub-bob", "bob@example.com", nil)},
		stranger:     storageCaller{name: "stranger", cookie: sessionFor(t, auth, idp, "sub-carol", "carol@example.com", nil)},
		link:         storageCaller{name: "link viewer", linkKey: secret},
		anon:         storageCaller{name: "anonymous"},
		admin:        storageCaller{name: "admin bearer", bearer: "test-push-token"},
		ownerToken:   storageCaller{name: "owner user token", bearer: aliceTok},
		granteeToken: storageCaller{name: "grantee user token", bearer: bobTok},
		forged:       storageCaller{name: "forged bearer", bearer: "not-a-token"},
	}
}

// TestStorageAuthzMatrix is the #200 authz table: every caller against both
// scopes, reading and writing. Shared is read by anyone who can view and
// written only with write access; viewer belongs to a signed-in browser session
// that can view the canvas, and to nobody else.
func TestStorageAuthzMatrix(t *testing.T) {
	f := newStorageFixture(t)
	// Seed a shared value the readers can find.
	if rec := f.admin.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/shared/seed", `"hello"`); rec.Code != http.StatusNoContent {
		t.Fatalf("seed = %d %s", rec.Code, rec.Body)
	}

	const (
		sharedKey = "/api/canvases/notes/data/shared/seed"
		sharedW   = "/api/canvases/notes/data/shared/written"
		viewerKey = "/api/canvases/notes/data/viewer/pref"
	)
	type want struct{ readShared, writeShared, readViewer, writeViewer int }
	cases := []struct {
		caller storageCaller
		want   want
	}{
		// owner: everything. Its own viewer key starts unset, hence 404 then.
		{f.owner, want{200, 204, 404, 204}},
		// view grant: reads shared, may not write it, has its own viewer scope.
		{f.grantee, want{200, 403, 404, 204}},
		// signed in, no access: the canvas does not exist as far as it knows.
		{f.stranger, want{404, 404, 404, 404}},
		// share link, no sign-in: reads shared; no principal, so no viewer scope,
		// and the browser plane writes nothing without a session.
		{f.link, want{200, 401, 401, 401}},
		// nobody.
		{f.anon, want{401, 401, 401, 401}},
		// admin push token: shared read/write (the machine API); it is not a
		// person at a browser, so no viewer scope.
		{f.admin, want{200, 204, 403, 403}},
		// a user token acts as its owner on the machine plane -- shared only.
		{f.ownerToken, want{200, 204, 403, 403}},
		{f.granteeToken, want{200, 403, 403, 403}},
		{f.forged, want{401, 401, 401, 401}},
	}
	for _, c := range cases {
		t.Run(c.caller.name, func(t *testing.T) {
			check := func(op, method, path, body string, wantCode int) {
				t.Helper()
				rec := c.caller.do(t, f.s, method, path, body)
				if rec.Code != wantCode {
					t.Errorf("%s = %d, want %d (body %q)", op, rec.Code, wantCode, rec.Body.String())
				}
			}
			check("read shared", http.MethodGet, sharedKey, "", c.want.readShared)
			check("write shared", http.MethodPut, sharedW, `{"by":"`+c.caller.name+`"}`, c.want.writeShared)
			check("delete shared", http.MethodDelete, sharedW, "", c.want.writeShared)
			check("read viewer", http.MethodGet, viewerKey, "", c.want.readViewer)
			check("write viewer", http.MethodPut, viewerKey, `1`, c.want.writeViewer)
			check("delete viewer", http.MethodDelete, viewerKey, "", c.want.writeViewer)
		})
	}

	// The anonymous viewer-scope refusals carry the code the bridge relays.
	if rec := f.link.do(t, f.s, http.MethodGet, viewerKey, ""); storageCode(rec) != "login_required" {
		t.Errorf("link viewer's viewer-scope code = %q, want login_required", storageCode(rec))
	}
	if rec := f.admin.do(t, f.s, http.MethodGet, viewerKey, ""); storageCode(rec) != "viewer_unavailable" {
		t.Errorf("admin's viewer-scope code = %q, want viewer_unavailable", storageCode(rec))
	}
}

// TestStorageViewerScopeIsPrivate proves two viewers of one canvas each get
// their own viewer scope, and the shared scope is one copy for both.
func TestStorageViewerScopeIsPrivate(t *testing.T) {
	f := newStorageFixture(t)
	put := func(c storageCaller, path, body string) {
		t.Helper()
		if rec := c.do(t, f.s, http.MethodPut, path, body); rec.Code != http.StatusNoContent {
			t.Fatalf("%s PUT %s = %d %s", c.name, path, rec.Code, rec.Body)
		}
	}
	value := func(c storageCaller, path string) string {
		t.Helper()
		rec := c.do(t, f.s, http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			return fmt.Sprint(rec.Code)
		}
		var body storageValueResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return string(body.Value)
	}
	put(f.owner, "/api/canvases/notes/data/viewer/theme", `"alice"`)
	put(f.grantee, "/api/canvases/notes/data/viewer/theme", `"bob"`)
	put(f.owner, "/api/canvases/notes/data/shared/title", `"one"`)

	if got := value(f.owner, "/api/canvases/notes/data/viewer/theme"); got != `"alice"` {
		t.Errorf("alice's viewer theme = %s", got)
	}
	if got := value(f.grantee, "/api/canvases/notes/data/viewer/theme"); got != `"bob"` {
		t.Errorf("bob's viewer theme = %s", got)
	}
	if got := value(f.grantee, "/api/canvases/notes/data/shared/title"); got != `"one"` {
		t.Errorf("bob's view of shared title = %s", got)
	}

	rec := f.grantee.do(t, f.s, http.MethodGet, "/api/canvases/notes/data/viewer", "")
	var list storageListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Keys) != 1 || list.Keys[0].Key != "theme" {
		t.Fatalf("bob's viewer list = %d %s, want only his own key", rec.Code, rec.Body)
	}
}

// TestStorageCrossCanvasIsolation proves one canvas's data is never served for
// another, and that the frame token -- the one credential canvas script can see
// -- reaches no storage at all.
func TestStorageCrossCanvasIsolation(t *testing.T) {
	f := newStorageFixture(t)
	if rec := f.owner.do(t, f.s, http.MethodPut, "/api/canvases/other/data/shared/secret", `"other-only"`); rec.Code != http.StatusNoContent {
		t.Fatalf("seed = %d", rec.Code)
	}
	if rec := f.owner.do(t, f.s, http.MethodPut, "/api/canvases/other/data/viewer/secret", `"other-only"`); rec.Code != http.StatusNoContent {
		t.Fatalf("seed = %d", rec.Code)
	}
	for _, scope := range []string{"shared", "viewer"} {
		rec := f.owner.do(t, f.s, http.MethodGet, "/api/canvases/notes/data/"+scope+"/secret", "")
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "other-only") {
			t.Errorf("notes/%s/secret = %d %s, want 404 with no trace of the other canvas", scope, rec.Code, rec.Body)
		}
	}
	// A grantee of notes cannot read other's shared data by naming it.
	if rec := f.grantee.do(t, f.s, http.MethodGet, "/api/canvases/other/data/shared/secret", ""); rec.Code != http.StatusNotFound {
		t.Errorf("grantee reading another canvas's data = %d, want 404", rec.Code)
	}

	// Canvas script holds only its frame URL. A request under it is a file
	// read of the framed canvas, never the storage API.
	tok, err := f.s.mintFrameToken("notes", claimsFromSession(t, f.s, f.owner.cookie), "", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		"/c/notes/__raw/" + tok + "/api/canvases/other/data/shared/secret",
		"/c/notes/__raw/" + tok + "/../../../api/canvases/other/data/shared/secret",
		"/c/other/__raw/" + tok + "/",
	} {
		rec := storageCaller{name: "frame"}.do(t, f.s, http.MethodGet, p, "")
		if strings.Contains(rec.Body.String(), "other-only") {
			t.Errorf("GET %s leaked another canvas's data: %d %s", p, rec.Code, rec.Body)
		}
	}
	// And a frame token presented as a bearer is just a bad credential.
	if rec := (storageCaller{name: "frame bearer", bearer: tok}).do(t, f.s, http.MethodGet, "/api/canvases/notes/data/shared", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("frame token as bearer = %d, want 401", rec.Code)
	}
}

// claimsFromSession resolves the claims a session cookie carries, for minting
// a frame token bound to it.
func claimsFromSession(t *testing.T, s *Server, cookie *http.Cookie) identity.Claims {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(cookie)
	c, _, _ := s.resolveClaims(r)
	return c
}

// TestStorageDeletedWithCanvasAndNotCopied pins the lifecycle decisions: a
// canvas's data goes with it, a copy starts with none, and an overwriting copy
// leaves the target's own data alone.
func TestStorageDeletedWithCanvasAndNotCopied(t *testing.T) {
	f := newStorageFixture(t)
	put := func(path, body string) {
		t.Helper()
		if rec := f.owner.do(t, f.s, http.MethodPut, path, body); rec.Code != http.StatusNoContent {
			t.Fatalf("PUT %s = %d %s", path, rec.Code, rec.Body)
		}
	}
	put("/api/canvases/notes/data/shared/k", `1`)
	put("/api/canvases/notes/data/viewer/k", `1`)
	put("/api/canvases/other/data/shared/k", `"target"`)

	// Copy to a new id: no data comes along.
	if rec := f.owner.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"notes-copy"}`); rec.Code != http.StatusOK {
		t.Fatalf("copy = %d %s", rec.Code, rec.Body)
	}
	for _, scope := range []string{"shared", "viewer"} {
		if rec := f.owner.do(t, f.s, http.MethodGet, "/api/canvases/notes-copy/data/"+scope+"/k", ""); storageCode(rec) != "key_not_found" {
			t.Errorf("copy's %s data = %d %s, want empty", scope, rec.Code, rec.Body)
		}
	}
	// Overwriting copy: the target keeps its own data.
	if rec := f.admin.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"other","overwrite":true}`); rec.Code != http.StatusOK {
		t.Fatalf("overwrite copy = %d %s", rec.Code, rec.Body)
	}
	if rec := f.owner.do(t, f.s, http.MethodGet, "/api/canvases/other/data/shared/k", ""); !strings.Contains(rec.Body.String(), `"target"`) {
		t.Errorf("overwritten target's data = %d %s, want its own value kept", rec.Code, rec.Body)
	}

	// Delete, then recreate the same id: nothing is inherited.
	if rec := f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/notes", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	ownedCanvas(t, f.s, "notes", "alice@example.com")
	for _, scope := range []string{"shared", "viewer"} {
		if rec := f.owner.do(t, f.s, http.MethodGet, "/api/canvases/notes/data/"+scope+"/k", ""); storageCode(rec) != "key_not_found" {
			t.Errorf("recreated canvas's %s data = %d %s, want empty", scope, rec.Code, rec.Body)
		}
	}
}

// TestStorageWriteRacingDeleteLeavesNothing hammers a canvas's storage while it
// is deleted, then recreates the id: no write may survive into the new canvas.
// This is the property the under-data-lock re-check and the delete ordering
// (files first, then the purge) exist for.
func TestStorageWriteRacingDeleteLeavesNothing(t *testing.T) {
	f := newStorageFixture(t)
	f.s.storageLimiter = newRateLimiter(1e9, 1e9, storageLimiterKeys)
	for round := range 20 {
		ownedCanvas(t, f.s, "racy", "alice@example.com")
		var wg sync.WaitGroup
		for w := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range 10 {
					f.admin.do(t, f.s, http.MethodPut, fmt.Sprintf("/api/canvases/racy/data/shared/k%d-%d", w, i), `1`)
				}
			}()
		}
		if rec := f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/racy", ""); rec.Code != http.StatusNoContent {
			t.Fatalf("round %d: delete = %d %s", round, rec.Code, rec.Body)
		}
		wg.Wait()
		ownedCanvas(t, f.s, "racy", "alice@example.com")
		keys, err := f.s.canvasData.List("racy", canvasdata.Bucket{Scope: canvasdata.Shared})
		if err != nil {
			t.Fatal(err)
		}
		if len(keys) != 0 {
			t.Fatalf("round %d: %d keys survived the delete into the recreated canvas", round, len(keys))
		}
		if rec := f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/racy", ""); rec.Code != http.StatusNoContent {
			t.Fatalf("round %d: cleanup delete = %d", round, rec.Code)
		}
	}
}

// TestStorageSurvivesHubRestart proves data is on disk, not just in memory: a
// second hub on the same data dir reads what the first wrote.
func TestStorageSurvivesHubRestart(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0, IdleTimeout: time.Hour, NoAuth: true}
	opts := HubOptions{PushToken: "test-push-token", AllowCIDRs: []string{"0.0.0.0/0"}}
	s1, err := NewHub(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	ownedCanvas(t, s1, "keep", "admin")
	admin := storageCaller{name: "admin", bearer: "test-push-token"}
	if rec := admin.do(t, s1, http.MethodPut, "/api/canvases/keep/data/shared/score", `{"best":42}`); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}

	s2, err := NewHub(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	// An anonymous CIDR-allowed browser reads shared data on an Open hub...
	rec := storageCaller{name: "browser"}.do(t, s2, http.MethodGet, "/api/canvases/keep/data/shared/score", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `{"best":42}`) {
		t.Fatalf("after restart GET = %d %s", rec.Code, rec.Body)
	}
	// ...but may not write it (the browser plane is read-only without accounts),
	// and has no viewer scope (no principal).
	if rec := (storageCaller{name: "browser"}).do(t, s2, http.MethodPut, "/api/canvases/keep/data/shared/score", `1`); rec.Code != http.StatusUnauthorized {
		t.Errorf("Open-hub browser write = %d, want 401", rec.Code)
	}
	if rec := (storageCaller{name: "browser"}).do(t, s2, http.MethodGet, "/api/canvases/keep/data/viewer/score", ""); storageCode(rec) != "login_required" {
		t.Errorf("Open-hub viewer scope = %d %s, want login_required", rec.Code, rec.Body)
	}
}

// TestStorageCorruptDataFailsClosed proves an unreadable data file answers 503
// for that canvas -- never "empty", which would let a write clobber it -- and
// leaves other canvases working.
func TestStorageCorruptDataFailsClosed(t *testing.T) {
	f := newStorageFixture(t)
	if rec := f.owner.do(t, f.s, http.MethodPut, "/api/canvases/other/data/shared/k", `1`); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code)
	}
	if err := writeFileString(f.s.metaDir+"/canvas-data/notes.json", "{oops"); err != nil {
		t.Fatal(err)
	}
	for _, op := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/canvases/notes/data/shared/k", ""},
		{http.MethodGet, "/api/canvases/notes/data/shared", ""},
		{http.MethodPut, "/api/canvases/notes/data/shared/k", `1`},
		{http.MethodDelete, "/api/canvases/notes/data/viewer/k", ""},
	} {
		rec := f.owner.do(t, f.s, op.method, op.path, op.body)
		if rec.Code != http.StatusServiceUnavailable || storageCode(rec) != "storage_unavailable" {
			t.Errorf("%s %s = %d %s, want 503 storage_unavailable", op.method, op.path, rec.Code, rec.Body)
		}
	}
	if rec := f.owner.do(t, f.s, http.MethodGet, "/api/canvases/other/data/shared/k", ""); rec.Code != http.StatusOK {
		t.Errorf("unrelated canvas = %d, want 200", rec.Code)
	}
}

// TestStorageCapsAndValidation covers the request-level limits.
func TestStorageCapsAndValidation(t *testing.T) {
	f := newStorageFixture(t)
	cases := []struct {
		name, method, path, body string
		wantCode                 int
		wantErr                  string
	}{
		{"bad scope", http.MethodGet, "/api/canvases/notes/data/global/k", "", 400, "invalid_scope"},
		{"bad key", http.MethodPut, "/api/canvases/notes/data/shared/bad%20key", `1`, 400, "invalid_key"},
		{"not json", http.MethodPut, "/api/canvases/notes/data/shared/k", `{`, 400, "invalid_value"},
		{"too large", http.MethodPut, "/api/canvases/notes/data/shared/k", `"` + strings.Repeat("x", 70000) + `"`, 413, "value_too_large"},
		{"missing canvas", http.MethodGet, "/api/canvases/nope/data/shared/k", "", 404, ""},
		{"missing key", http.MethodGet, "/api/canvases/notes/data/shared/nope", "", 404, "key_not_found"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := f.owner.do(t, f.s, c.method, c.path, c.body)
			if rec.Code != c.wantCode || (c.wantErr != "" && storageCode(rec) != c.wantErr) {
				t.Fatalf("= %d %s, want %d %s", rec.Code, rec.Body, c.wantCode, c.wantErr)
			}
		})
	}
}

// TestStorageRateLimit proves a caller hammering the API is refused with 429
// and a Retry-After, and that another caller is unaffected.
func TestStorageRateLimit(t *testing.T) {
	f := newStorageFixture(t)
	frozen := time.Unix(1_700_000_000, 0)
	f.s.storageLimiter.now = func() time.Time { return frozen }
	var last *httptest.ResponseRecorder
	for range storageRateBurst + 1 {
		last = f.owner.do(t, f.s, http.MethodGet, "/api/canvases/notes/data/shared", "")
	}
	if last.Code != http.StatusTooManyRequests || last.Header().Get("Retry-After") == "" {
		t.Fatalf("request %d = %d (Retry-After %q), want 429 with Retry-After", storageRateBurst+1, last.Code, last.Header().Get("Retry-After"))
	}
	if rec := f.grantee.do(t, f.s, http.MethodGet, "/api/canvases/notes/data/shared", ""); rec.Code != http.StatusOK {
		t.Fatalf("another caller = %d, want 200", rec.Code)
	}
	frozen = frozen.Add(time.Second)
	if rec := f.owner.do(t, f.s, http.MethodGet, "/api/canvases/notes/data/shared", ""); rec.Code != http.StatusOK {
		t.Fatalf("after refill = %d, want 200", rec.Code)
	}
}

// TestFrameStorageClientInjection pins where the scrim.storage client goes: at
// the top of <head> in a hub's framed HTML, so it exists before canvas script
// runs -- and nowhere on the default daemon, which has no storage.
func TestFrameStorageClientInjection(t *testing.T) {
	const doc = "<!doctype html><html><head><script>window.early = typeof scrim;</script></head><body>x</body></html>"

	hub, _ := newHubTestServer(t, []string{"0.0.0.0/0"}, "")
	writeCanvas(t, hub, "demo", doc)
	rec := storageCaller{name: "browser"}.do(t, hub, http.MethodGet, frameURL(t, hub, "demo"), "")
	body := rec.Body.String()
	client := strings.Index(body, "window.scrim.storage")
	early := strings.Index(body, "window.early")
	if rec.Code != http.StatusOK || client < 0 || early < 0 || client > early {
		t.Fatalf("hub frame: code %d, client at %d, canvas script at %d; want the client before the canvas's first script", rec.Code, client, early)
	}

	local := New(config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true})
	writeCanvas(t, local, "demo", doc)
	rec = storageCaller{name: "browser"}.do(t, local, http.MethodGet, frameURL(t, local, "demo"), "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "scrim.storage") {
		t.Fatalf("default daemon frame: code %d, storage client present = %v; want none", rec.Code, strings.Contains(rec.Body.String(), "scrim.storage"))
	}

	// The shell carries the bridge on a hub only, too.
	shell, _ := shellGET(t, hub, "demo", nil)
	if !strings.Contains(shell, `data-storage-url="/api/canvases/demo/data/"`) || !strings.Contains(shell, `"storage-result"`) {
		t.Error("hub shell is missing the storage bridge")
	}
	shell, _ = shellGET(t, local, "demo", nil)
	if strings.Contains(shell, "data-storage-url") || strings.Contains(shell, `"storage-result"`) {
		t.Error("default-daemon shell renders the storage bridge")
	}
}

func TestInjectAtHeadStart(t *testing.T) {
	const s = "<S>"
	cases := []struct{ in, want string }{
		{"<!doctype html><html><head><title>t</title></head></html>", "<!doctype html><html><head><S><title>t</title></head></html>"},
		{"<HTML><HEAD lang=en>x", "<HTML><HEAD lang=en><S>x"},
		{"<html><header>h</header><head>x", "<html><header>h</header><head><S>x"},
		{"<!doctype html><html lang=en><body>x", "<!doctype html><html lang=en><S><body>x"},
		{"<!doctype html><p>x", "<!doctype html><S><p>x"},
		{"<p>fragment", "<S><p>fragment"},
		{"<header>only</header>", "<S><header>only</header>"},
	}
	for _, c := range cases {
		if got := string(injectAtHeadStart([]byte(c.in), []byte(s))); got != c.want {
			t.Errorf("injectAtHeadStart(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// writeFileString writes s to path, creating its directory.
func writeFileString(path, s string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(s), 0o600)
}

// TestStorageViewerScopeKeysOnSubject proves the viewer scope belongs to the
// IdP subject, not the email: a second account presenting the same email (an
// IdP that lets users edit it, or an address reassigned to a new person) does
// not see the first account's private data.
func TestStorageViewerScopeKeysOnSubject(t *testing.T) {
	s, auth, idp := newOIDCHub(t)
	ownedCanvas(t, s, "notes", "alice@example.com")
	alice := storageCaller{name: "alice", cookie: sessionFor(t, auth, idp, "sub-alice", "alice@example.com", nil)}
	impostor := storageCaller{name: "impostor", cookie: sessionFor(t, auth, idp, "sub-impostor", "alice@example.com", nil)}

	const key = "/api/canvases/notes/data/viewer/diary"
	if rec := alice.do(t, s, http.MethodPut, key, `"private"`); rec.Code != http.StatusNoContent {
		t.Fatalf("alice PUT = %d %s", rec.Code, rec.Body)
	}
	if rec := impostor.do(t, s, http.MethodGet, key, ""); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "private") {
		t.Errorf("same-email impostor read alice's viewer key: %d %s", rec.Code, rec.Body)
	}
	if rec := impostor.do(t, s, http.MethodGet, "/api/canvases/notes/data/viewer", ""); strings.Contains(rec.Body.String(), "diary") {
		t.Errorf("same-email impostor listed alice's viewer keys: %s", rec.Body)
	}
}

// TestStorageRevokedGrantCutsOffImmediately proves access is decided per
// request from the canvas's current grants: once bob's grant or the share link
// is removed, the very next request -- read or write, either scope -- is
// refused, with no cache to wait out.
func TestStorageRevokedGrantCutsOffImmediately(t *testing.T) {
	f := newStorageFixture(t)
	if rec := f.owner.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/shared/s", `1`); rec.Code != http.StatusNoContent {
		t.Fatalf("seed = %d", rec.Code)
	}
	if rec := f.grantee.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/viewer/v", `1`); rec.Code != http.StatusNoContent {
		t.Fatalf("grantee viewer PUT before revoke = %d %s", rec.Code, rec.Body)
	}
	for _, c := range []storageCaller{f.grantee, f.link} {
		if rec := c.do(t, f.s, http.MethodGet, "/api/canvases/notes/data/shared/s", ""); rec.Code != http.StatusOK {
			t.Fatalf("%s read before revoke = %d", c.name, rec.Code)
		}
	}

	if _, err := canvas.RemoveGrant(f.s.metaDir, "notes", func(canvas.Grant) bool { return true }); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		caller       storageCaller
		method, path string
		body         string
	}{
		{f.grantee, http.MethodGet, "/api/canvases/notes/data/shared/s", ""},
		{f.grantee, http.MethodGet, "/api/canvases/notes/data/viewer/v", ""},
		{f.grantee, http.MethodGet, "/api/canvases/notes/data/viewer", ""},
		{f.grantee, http.MethodPut, "/api/canvases/notes/data/viewer/v", `2`},
		{f.grantee, http.MethodDelete, "/api/canvases/notes/data/viewer/v", ""},
		{f.link, http.MethodGet, "/api/canvases/notes/data/shared/s", ""},
		{f.link, http.MethodGet, "/api/canvases/notes/data/shared", ""},
	} {
		rec := tc.caller.do(t, f.s, tc.method, tc.path, tc.body)
		if rec.Code < 400 {
			t.Errorf("%s %s %s after revoke = %d %s, want refused", tc.caller.name, tc.method, tc.path, rec.Code, rec.Body)
		}
	}
}

// TestStorageResponsesAreInertJSON proves a stored value that looks like markup
// is never served as a document: application/json, nosniff, a deny-all sandbox
// CSP, no-store, and the markup itself escaped in the body.
func TestStorageResponsesAreInertJSON(t *testing.T) {
	f := newStorageFixture(t)
	const payload = `"<script>alert(1)</script><img src=x onerror=alert(2)>"`
	if rec := f.owner.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/shared/x", payload); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	for _, p := range []string{
		"/api/canvases/notes/data/shared/x",       // a value
		"/api/canvases/notes/data/shared",         // a listing
		"/api/canvases/notes/data/shared/missing", // an error
	} {
		rec := f.owner.do(t, f.s, http.MethodGet, p, "")
		h := rec.Header()
		if ct := h.Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s Content-Type = %q", p, ct)
		}
		if h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s missing nosniff", p)
		}
		if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "sandbox") {
			t.Errorf("%s CSP = %q", p, csp)
		}
		if h.Get("Cache-Control") != "no-store" {
			t.Errorf("%s Cache-Control = %q", p, h.Get("Cache-Control"))
		}
		if strings.ContainsAny(rec.Body.String(), "<>") {
			t.Errorf("%s body carries raw markup: %s", p, rec.Body)
		}
	}
}

// TestStorageBridgeNonce proves the shell's bridge and the HTML served into its
// frame share a nonce, and that nothing else can know it: it is per frame
// token, it is never the placeholder, and the shell's bridge drops any message
// without it. A page navigated INTO the frame keeps the frame's window (so it
// passes the event.source check) but not this HTML, so it cannot drive the
// bridge.
func TestStorageBridgeNonce(t *testing.T) {
	hub, _ := newHubTestServer(t, []string{"0.0.0.0/0"}, "")
	writeCanvas(t, hub, "demo", "<!doctype html><html><head></head><body>x</body></html>")

	shell, _ := shellGET(t, hub, "demo", nil)
	attr := func(name string) string {
		t.Helper()
		_, rest, ok := strings.Cut(shell, name+`="`)
		if !ok {
			t.Fatalf("shell has no %s", name)
		}
		v, _, _ := strings.Cut(rest, `"`)
		return v
	}
	nonce := attr("data-storage-bridge")
	if len(nonce) < 40 {
		t.Fatalf("bridge nonce %q is too short to be a secret", nonce)
	}
	if !strings.Contains(shell, "d.bridge !== bridge") {
		t.Error("shell bridge does not check the nonce")
	}

	// The frame the shell points at carries the same nonce, in place of the
	// placeholder.
	_, rest, _ := strings.Cut(shell, `id="canvas-frame"`)
	_, rest, _ = strings.Cut(rest, `src="`)
	src, _, _ := strings.Cut(rest, `"`)
	frame := storageCaller{name: "frame"}.do(t, hub, http.MethodGet, src, "").Body.String()
	if !strings.Contains(frame, `var BRIDGE = "`+nonce+`"`) {
		t.Errorf("frame at %s does not carry the shell's nonce", src)
	}
	if strings.Contains(frame, "__SCRIM_BRIDGE_NONCE__") {
		t.Error("frame carries the unfilled placeholder")
	}

	// Another frame token, another nonce; and it is keyed, not a plain hash of
	// the (canvas-visible) token.
	otherTok, err := hub.mintFrameToken("demo", identity.Claims{Email: "someone-else@example.com"}, "", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if hub.storageBridgeNonce(otherTok) == nonce {
		t.Error("two frame tokens share a bridge nonce")
	}
	other := storageCaller{name: "frame"}.do(t, hub, http.MethodGet, "/c/demo/"+framePathSegment+"/"+otherTok+"/", "").Body.String()
	if strings.Contains(other, nonce) {
		t.Error("two frame tokens share a bridge nonce")
	}
	tok := strings.Split(strings.TrimSuffix(src, "/"), "/")
	sum := sha256.Sum256([]byte(tok[len(tok)-1]))
	if nonce == base64.RawURLEncoding.EncodeToString(sum[:]) {
		t.Error("bridge nonce is an unkeyed hash of the frame token")
	}
}

// TestStorageDisabledAccountIsRefused proves the account off switch covers
// storage: a disabled account's live session reaches neither scope.
func TestStorageDisabledAccountIsRefused(t *testing.T) {
	s, _, idp := newOIDCHub(t)
	ownedCanvas(t, s, "notes", "alice@example.com")
	if err := canvas.AddGrant(s.metaDir, "notes", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	bob := storageCaller{name: "bob", cookie: hubLogin(t, s, idp, "sub-bob", "bob@example.com", true, nil)}
	if rec := bob.do(t, s, http.MethodPut, "/api/canvases/notes/data/viewer/v", `1`); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT before disable = %d %s", rec.Code, rec.Body)
	}
	setDisabled(t, s, "sub-bob", true)
	for _, p := range []string{"/api/canvases/notes/data/viewer/v", "/api/canvases/notes/data/shared"} {
		if rec := bob.do(t, s, http.MethodGet, p, ""); rec.Code != http.StatusForbidden {
			t.Errorf("disabled account GET %s = %d, want 403", p, rec.Code)
		}
	}
	if rec := bob.do(t, s, http.MethodPut, "/api/canvases/notes/data/viewer/v", `2`); rec.Code != http.StatusForbidden {
		t.Errorf("disabled account PUT = %d, want 403", rec.Code)
	}
}

// TestStorageOrphanSweepNeverEatsLiveData: the startup sweep moves aside only
// the data of a canvas confirmed gone. A canvases directory that cannot be
// listed (an unmounted volume) sweeps nothing, and a canvas whose directory
// stat fails for another reason is kept.
func TestStorageOrphanSweepNeverEatsLiveData(t *testing.T) {
	f := newStorageFixture(t)
	for _, id := range []string{"notes", "other"} {
		if rec := f.admin.do(t, f.s, http.MethodPut, "/api/canvases/"+id+"/data/shared/k", `1`); rec.Code != http.StatusNoContent {
			t.Fatalf("seed %s = %d", id, rec.Code)
		}
	}
	dataFile := func(id string) string { return filepath.Join(f.s.metaDir, canvasdata.DirName, id+".json") }

	// "other" stats with ELOOP, not ENOENT: kept.
	otherDir := canvas.Dir(f.s.canvasesDir, "other")
	if err := os.RemoveAll(otherDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherDir, otherDir); err != nil {
		t.Fatal(err)
	}
	if err := f.s.pruneOrphanedCanvasData(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dataFile("other")); err != nil {
		t.Errorf("a canvas whose stat failed (not ENOENT) lost its data: %v", err)
	}

	// The whole canvases directory missing: nothing is swept, even though no
	// canvas would stat.
	moved := f.s.canvasesDir + ".unmounted"
	if err := os.Rename(f.s.canvasesDir, moved); err != nil {
		t.Fatal(err)
	}
	if err := f.s.pruneOrphanedCanvasData(); err == nil {
		t.Error("sweep over an unreadable canvases directory reported success")
	}
	if _, err := os.Stat(dataFile("notes")); err != nil {
		t.Errorf("an unreadable canvases directory swept live data: %v", err)
	}
	if err := os.Rename(moved, f.s.canvasesDir); err != nil {
		t.Fatal(err)
	}

	// Truly gone: moved aside.
	if err := os.RemoveAll(canvas.Dir(f.s.canvasesDir, "notes")); err != nil {
		t.Fatal(err)
	}
	if err := f.s.pruneOrphanedCanvasData(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dataFile("notes")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a deleted canvas's data was not swept: %v", err)
	}
}

// TestStorageDeletePurgesDataEvenWhenMetadataRemovalFails: once the canvas
// directory is gone its data goes too, even if removing the metadata then
// fails, so a canvas recreated under the id cannot inherit it.
func TestStorageDeletePurgesDataEvenWhenMetadataRemovalFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	if rec := f.owner.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/shared/k", `1`); rec.Code != http.StatusNoContent {
		t.Fatalf("seed = %d", rec.Code)
	}
	// Removing <meta>/notes.json needs write on the meta dir; the data file
	// lives one level down and is unaffected.
	if err := os.Chmod(f.s.metaDir, 0o500); err != nil {
		t.Fatal(err)
	}
	rec := f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/notes", "")
	_ = os.Chmod(f.s.metaDir, 0o700)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("delete with unremovable metadata = %d, want 500", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(f.s.metaDir, canvasdata.DirName, "notes.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("data survived a delete that removed the canvas directory: %v", err)
	}
}
