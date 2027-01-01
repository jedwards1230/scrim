package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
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
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
)

// storageCaller is one way of presenting a storage request: a session cookie,
// a bearer, a share-link secret, forwarded-actor headers, or nothing at all. A
// caller with a cookie sends Sec-Fetch-Site: same-origin, as the shell's
// fetch() does, unless site overrides it ("-" sends no Fetch Metadata at all).
type storageCaller struct {
	name    string
	cookie  *http.Cookie
	bearer  string
	linkKey string
	site    string
	headers map[string]string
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
	switch {
	case c.site == "-":
	case c.site != "":
		r.Header.Set("Sec-Fetch-Site", c.site)
	case c.cookie != nil:
		r.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	for k, v := range c.headers {
		r.Header.Set(k, v)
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
// shared with bob (user grant), the "team" group and by link, plus a canvas
// "other" owned by alice with nothing shared. It returns the callers the authz
// matrix runs. Browser callers sign in through the hub's own login, so each has
// an account record, as every real session does.
type storageFixture struct {
	s                                       *Server
	idp                                     *oidctest.IdP
	linkID, linkSecret                      string
	owner, grantee, stranger, link, anon    storageCaller
	admin, ownerToken, granteeToken, forged storageCaller
	groupMember, strangerWithLink           storageCaller
	ownerActor, granteeActor, foreignActor  storageCaller
	ownerCookieBobToken, ownerCookieAdmin   storageCaller
}

func newStorageFixture(t *testing.T) storageFixture {
	t.Helper()
	s, _, idp := newOIDCHub(t)
	ownedCanvas(t, s, "notes", "alice@example.com")
	ownedCanvas(t, s, "other", "alice@example.com")
	for _, g := range []canvas.Grant{
		{Kind: canvas.GrantUser, Target: "bob@example.com"},
		{Kind: canvas.GrantGroup, Target: "team"},
	} {
		if err := canvas.AddGrant(s.metaDir, "notes", g); err != nil {
			t.Fatal(err)
		}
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
	aliceTok, _, err := s.devices.Mint("alice-cli", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	bobTok, _, err := s.devices.Mint("bob-cli", "bob@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	withAttestor(t, s)
	actor := func(name, sub, email string) storageCaller {
		return storageCaller{name: name, bearer: testAttestorToken, headers: attestedActor(s, sub, email)}
	}
	ownerCookie := hubLogin(t, s, idp, "sub-alice", "alice@example.com", true, nil)
	strangerCookie := hubLogin(t, s, idp, "sub-carol", "carol@example.com", true, nil)
	return storageFixture{
		s:                   s,
		idp:                 idp,
		linkID:              linkID,
		linkSecret:          secret,
		owner:               storageCaller{name: "owner", cookie: ownerCookie},
		grantee:             storageCaller{name: "grantee", cookie: hubLogin(t, s, idp, "sub-bob", "bob@example.com", true, nil)},
		stranger:            storageCaller{name: "stranger", cookie: strangerCookie},
		link:                storageCaller{name: "link viewer", linkKey: secret},
		anon:                storageCaller{name: "anonymous"},
		admin:               storageCaller{name: "admin bearer", bearer: "test-push-token"},
		ownerToken:          storageCaller{name: "owner device token", bearer: aliceTok},
		granteeToken:        storageCaller{name: "grantee device token", bearer: bobTok},
		forged:              storageCaller{name: "forged bearer", bearer: "not-a-token"},
		groupMember:         storageCaller{name: "group grantee", cookie: hubLogin(t, s, idp, "sub-dave", "dave@example.com", true, []string{"team"})},
		strangerWithLink:    storageCaller{name: "signed-in link viewer", cookie: strangerCookie, linkKey: secret},
		ownerActor:          actor("owner forwarded actor", "sub-alice", "alice@example.com"),
		granteeActor:        actor("grantee forwarded actor", "sub-bob", "bob@example.com"),
		foreignActor:        actor("forwarded actor naming the grantee's address under another id", "gw-bob", "bob@example.com"),
		ownerCookieBobToken: storageCaller{name: "owner cookie + grantee device token", cookie: ownerCookie, bearer: bobTok},
		ownerCookieAdmin:    storageCaller{name: "owner cookie + admin bearer", cookie: ownerCookie, bearer: "test-push-token"},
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
		sharedKey  = "/api/canvases/notes/data/shared/seed"
		sharedW    = "/api/canvases/notes/data/shared/written"
		viewerKey  = "/api/canvases/notes/data/viewer/pref"
		sharedList = "/api/canvases/notes/data/shared"
		viewerList = "/api/canvases/notes/data/viewer"
	)
	type want struct{ readShared, writeShared, readViewer, writeViewer, listShared, listViewer int }
	cases := []struct {
		caller storageCaller
		want   want
	}{
		// owner: everything. Its own viewer key starts unset, hence 404 then.
		{f.owner, want{200, 204, 404, 204, 200, 200}},
		// view grant: reads shared, may not write it, has its own viewer scope.
		{f.grantee, want{200, 403, 404, 204, 200, 200}},
		// a view grant through a group, and the same through an everyone grant
		// (TestStorageEveryoneGrantee), behave exactly like a user grant.
		{f.groupMember, want{200, 403, 404, 204, 200, 200}},
		// signed in, no access: the canvas does not exist as far as it knows.
		{f.stranger, want{404, 404, 404, 404, 404, 404}},
		// signed in and holding the share link: a viewer like any grantee.
		{f.strangerWithLink, want{200, 403, 404, 204, 200, 200}},
		// share link, no sign-in: reads shared; no principal, so no viewer scope,
		// and the browser plane writes nothing without a session.
		{f.link, want{200, 401, 401, 401, 200, 401}},
		// nobody.
		{f.anon, want{401, 401, 401, 401, 401, 401}},
		// admin push token: shared read/write (the machine API); it is not a
		// person at a browser, so no viewer scope.
		{f.admin, want{200, 204, 403, 403, 200, 403}},
		// a user token acts as its owner on the machine plane -- shared only.
		{f.ownerToken, want{200, 204, 403, 403, 200, 403}},
		{f.granteeToken, want{200, 403, 403, 403, 200, 403}},
		// a forwarded actor (an OAuth agent through scrim mcp) likewise.
		{f.ownerActor, want{200, 204, 403, 403, 200, 403}},
		{f.granteeActor, want{200, 403, 403, 403, 200, 403}},
		// A forwarded actor whose id has never signed in to the hub acts as no
		// account and is refused outright (#208), whatever address it asserts.
		{f.foreignActor, want{403, 403, 403, 403, 403, 403}},
		// A bearer beside a cookie is the credential: the request is the
		// token's, never the session's, so it gets no viewer scope.
		{f.ownerCookieBobToken, want{200, 403, 403, 403, 200, 403}},
		{f.ownerCookieAdmin, want{200, 204, 403, 403, 200, 403}},
		{f.forged, want{401, 401, 401, 401, 401, 401}},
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
			check("list shared", http.MethodGet, sharedList, "", c.want.listShared)
			check("list viewer", http.MethodGet, viewerList, "", c.want.listViewer)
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
	tok, err := f.s.mintFrameToken("notes", canvas.Ref{}, claimsFromSession(t, f.s, f.owner.cookie), "", "", "", nil, false)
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
// -- new content, so a new author's script -- wipes the target's data.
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
	put("/api/canvases/other/data/viewer/k", `"target"`)

	// Copy to a new id: no data comes along.
	if rec := f.owner.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"notes-copy"}`); rec.Code != http.StatusOK {
		t.Fatalf("copy = %d %s", rec.Code, rec.Body)
	}
	for _, scope := range []string{"shared", "viewer"} {
		if rec := f.owner.do(t, f.s, http.MethodGet, "/api/canvases/notes-copy/data/"+scope+"/k", ""); storageCode(rec) != "key_not_found" {
			t.Errorf("copy's %s data = %d %s, want empty", scope, rec.Code, rec.Body)
		}
	}
	// Overwriting copy: the target's data goes, every scope, and none of the
	// source's comes along.
	if rec := f.admin.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"other","overwrite":true}`); rec.Code != http.StatusOK {
		t.Fatalf("overwrite copy = %d %s", rec.Code, rec.Body)
	}
	for _, scope := range []string{"shared", "viewer"} {
		if rec := f.owner.do(t, f.s, http.MethodGet, "/api/canvases/other/data/"+scope+"/k", ""); storageCode(rec) != "key_not_found" {
			t.Errorf("overwritten target's %s data = %d %s, want wiped", scope, rec.Code, rec.Body)
		}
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
		keys, err := f.s.canvasData.Bind("racy", canvasdata.Bucket{Scope: canvasdata.Shared}).List()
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
	if local := strings.Index(body, frameLocalPath); local < client || local > early {
		t.Errorf("hub frame: localStorage at %d, want it between the client (%d) and the canvas's first script (%d)", local, client, early)
	}

	local := New(config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true, AllowHost: "example.com"})
	writeCanvas(t, local, "demo", doc)
	rec = storageCaller{name: "browser"}.do(t, local, http.MethodGet, frameURL(t, local, "demo"), "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "scrim.storage") {
		t.Fatalf("default daemon frame: code %d, storage client present = %v; want none", rec.Code, strings.Contains(rec.Body.String(), "scrim.storage"))
	}
	if strings.Contains(rec.Body.String(), frameLocalPath) {
		t.Error("default daemon frame loads the hub's localStorage")
	}
	rec = storageCaller{name: "browser"}.do(t, local, http.MethodGet, frameURL(t, local, "demo")+frameLocalPath, "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("default daemon: GET %s = %d, want 404", frameLocalPath, rec.Code)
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
	// Stored under the typed subject key.
	if _, ok, err := s.canvasData.Bind("notes", canvasdata.Bucket{Scope: canvasdata.Viewer, Viewer: viewerKey(identity.Claims{Subject: "sub-alice"})}).Get("diary"); err != nil || !ok {
		t.Errorf("alice's value is not under sub:sub-alice: %v %v", ok, err)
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
	otherTok, err := hub.mintFrameToken("demo", canvas.Ref{}, identity.Claims{Email: "someone-else@example.com"}, "", "", "", nil, false)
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

// TestStorageDeletePurgesDataEvenWhenMetadataRemovalFails: once the canvas
// directory is gone its data goes too, even if removing the metadata then
// fails, so a canvas recreated under the id cannot inherit it.
func TestStorageDeletePurgesDataEvenWhenMetadataRemovalFails(t *testing.T) {
	f := newStorageFixture(t)
	if rec := f.owner.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/shared/k", `1`); rec.Code != http.StatusNoContent {
		t.Fatalf("seed = %d", rec.Code)
	}
	orig := removeRecord
	removeRecord = func(string, string, string) error { return os.ErrPermission }
	t.Cleanup(func() { removeRecord = orig })
	rec := f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/notes", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("delete with unremovable metadata = %d, want 500", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(f.s.metaDir, canvasdata.DirName, "notes.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("data survived a delete that removed the canvas directory: %v", err)
	}
}

// viewerHas reports whether viewer sub has key k stored on canvas id.
func viewerHas(t *testing.T, s *Server, id, sub, k string) bool {
	t.Helper()
	_, ok, err := s.canvasData.Bind(id, canvasdata.Bucket{Scope: canvasdata.Viewer, Viewer: viewerKey(identity.Claims{Subject: sub})}).Get(k)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// mustStatus fails the test unless rec answered want.
func mustStatus(t *testing.T, what string, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("%s = %d %s, want %d", what, rec.Code, rec.Body, want)
	}
}

// TestStorageEveryoneGrantee is the authz matrix's everyone-grant cell: any
// signed-in viewer of an everyone-shared canvas reads shared and has a viewer
// scope, and still may not write shared.
func TestStorageEveryoneGrantee(t *testing.T) {
	f := newStorageFixture(t)
	if err := canvas.AddGrant(f.s.metaDir, "other", canvas.Grant{Kind: canvas.GrantEveryone}); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "seed", f.owner.do(t, f.s, http.MethodPut, "/api/canvases/other/data/shared/k", `1`), 204)
	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodGet, "/api/canvases/other/data/shared/k", "", 200},
		{http.MethodGet, "/api/canvases/other/data/shared", "", 200},
		{http.MethodPut, "/api/canvases/other/data/shared/k", `2`, 403},
		{http.MethodPut, "/api/canvases/other/data/viewer/k", `2`, 204},
		{http.MethodGet, "/api/canvases/other/data/viewer", "", 200},
	} {
		if rec := f.stranger.do(t, f.s, c.method, c.path, c.body); rec.Code != c.want {
			t.Errorf("everyone grantee %s %s = %d %s, want %d", c.method, c.path, rec.Code, rec.Body, c.want)
		}
	}
	// An everyone grant is for signed-in principals: a share-link-less
	// anonymous caller still gets nothing.
	if rec := f.anon.do(t, f.s, http.MethodGet, "/api/canvases/other/data/shared/k", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous on an everyone-shared canvas = %d, want 401", rec.Code)
	}
}

// TestStorageRevokingAccessPurgesViewerData proves a viewer's stored data lives
// only as long as their access (M2): removing the grant a viewer reached the
// canvas through drops their scope, and only theirs -- a viewer who can still
// view (another grant, a share link they used that still exists, the owner)
// keeps it. Re-granting does not bring the data back.
func TestStorageRevokingAccessPurgesViewerData(t *testing.T) {
	f := newStorageFixture(t)
	for _, c := range []storageCaller{f.owner, f.grantee, f.groupMember, f.strangerWithLink} {
		mustStatus(t, c.name+" PUT", c.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/viewer/v", `1`), 204)
	}
	mustStatus(t, "shared PUT", f.owner.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/shared/s", `1`), 204)
	revoke := func(ref string) {
		t.Helper()
		mustStatus(t, "revoke "+ref, f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/notes/grants/"+url.PathEscape(ref), ""), 204)
	}
	state := func() string {
		var b strings.Builder
		for _, sub := range []string{"sub-alice", "sub-bob", "sub-dave", "sub-carol"} {
			if viewerHas(t, f.s, "notes", sub, "v") {
				b.WriteString(sub + " ")
			}
		}
		return strings.TrimSpace(b.String())
	}

	revoke("bob@example.com")
	if got := state(); got != "sub-alice sub-dave sub-carol" {
		t.Fatalf("after revoking bob: viewers with data = %q", got)
	}
	revoke(f.linkID)
	if got := state(); got != "sub-alice sub-dave" {
		t.Fatalf("after revoking the link: viewers with data = %q", got)
	}
	revoke("team")
	if got := state(); got != "sub-alice" {
		t.Fatalf("after revoking the group: viewers with data = %q", got)
	}
	if _, ok, _ := f.s.canvasData.Bind("notes", canvasdata.Bucket{Scope: canvasdata.Shared}).Get("s"); !ok {
		t.Error("revoking grants touched the shared scope")
	}

	// Re-granted: access is back, the data is not.
	mustStatus(t, "re-grant", f.owner.do(t, f.s, http.MethodPost, "/api/canvases/notes/grants", `{"kind":"user","target":"bob@example.com"}`), 201)
	if rec := f.grantee.do(t, f.s, http.MethodGet, "/api/canvases/notes/data/viewer/v", ""); storageCode(rec) != "key_not_found" {
		t.Errorf("re-granted viewer's old key = %d %s, want gone", rec.Code, rec.Body)
	}
}

// TestStorageRevokeKeepsDataWhenGrantsUnreadable proves the purge on revoke
// fails closed (#202 review): when the canvas's metadata cannot be read, a
// grant DELETE drops no viewer's data and answers an error, rather than
// reading the canvas as owner-less and grant-less and dropping everyone's.
func TestStorageRevokeKeepsDataWhenGrantsUnreadable(t *testing.T) {
	f := newStorageFixture(t)
	for _, c := range []storageCaller{f.grantee, f.groupMember, f.strangerWithLink} {
		mustStatus(t, c.name+" PUT", c.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/viewer/v", `1`), 204)
	}
	if err := writeFileString(filepath.Join(f.s.metaDir, "notes.json"), "{corrupt"); err != nil {
		t.Fatal(err)
	}
	// The admin token, since an unreadable owner is nobody's session. The ref
	// matches no grant: reconcile runs before the 404, so even this triggers it.
	if rec := f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/notes/grants/nobody@example.com", ""); rec.Code != http.StatusInternalServerError {
		t.Errorf("grant DELETE on unreadable metadata = %d %s, want 500", rec.Code, rec.Body)
	}
	for _, sub := range []string{"sub-bob", "sub-dave", "sub-carol"} {
		if !viewerHas(t, f.s, "notes", sub, "v") {
			t.Errorf("%s's data dropped on unreadable metadata", sub)
		}
	}
}

// TestStorageOverwriteCopyPurgesEvenWhenMetadataFails proves an overwrite
// copy drops the target's stored data even when copying the metadata fails
// (#202 review): the new content is already in place by then, so its script
// must not read what viewers gave the old one.
func TestStorageOverwriteCopyPurgesEvenWhenMetadataFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	mustStatus(t, "shared PUT", f.owner.do(t, f.s, http.MethodPut, "/api/canvases/other/data/shared/k", `1`), 204)
	mustStatus(t, "viewer PUT", f.owner.do(t, f.s, http.MethodPut, "/api/canvases/other/data/viewer/k", `1`), 204)
	// Initialize the version directory first so the copy reaches the swap.
	// Only the final write of <meta>/other.json should fail, not the
	// earlier version change in <meta>/content-versions/.
	mustStatus(t, "read target", f.owner.do(t, f.s, http.MethodGet, "/api/canvases/other/files", ""), 200)
	if err := os.Chmod(f.s.metaDir, 0o500); err != nil {
		t.Fatal(err)
	}
	rec := f.admin.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"other","overwrite":true}`)
	_ = os.Chmod(f.s.metaDir, 0o700)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("overwrite copy with unwritable metadata = %d %s, want 500", rec.Code, rec.Body)
	}
	if _, ok, _ := f.s.canvasData.Bind("other", canvasdata.Bucket{Scope: canvasdata.Shared}).Get("k"); ok {
		t.Error("target's shared data survived the overwrite")
	}
	if viewerHas(t, f.s, "other", "sub-alice", "k") {
		t.Error("target's viewer data survived the overwrite")
	}
}

// TestStorageLinkViewerKeptWhileTheirLinkLives proves the link a viewer's
// writes came through is what keeps their data: removing an unrelated grant
// leaves it alone.
func TestStorageLinkViewerKeptWhileTheirLinkLives(t *testing.T) {
	f := newStorageFixture(t)
	mustStatus(t, "PUT", f.strangerWithLink.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/viewer/v", `1`), 204)
	mustStatus(t, "revoke", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/notes/grants/bob@example.com", ""), 204)
	if !viewerHas(t, f.s, "notes", "sub-carol", "v") {
		t.Fatal("removing someone else's grant dropped a link viewer's data")
	}
}

// transferTo is the admin's transfer of canvas id to the account bound to
// email, as the request body the endpoint takes.
func transferTo(email string) string { return `{"to":"` + email + `"}` }

// TestStorageTransferWipesData proves a canvas that changes hands starts with
// no stored data: the new owner's script must not inherit what viewers gave
// the old one (M2).
func TestStorageTransferWipesData(t *testing.T) {
	f := newStorageFixture(t)
	ownedCanvas(t, f.s, "legacy", "admin")
	if err := canvas.AddGrant(f.s.metaDir, "legacy", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := canvas.AddGrant(f.s.metaDir, "legacy", canvas.Grant{Kind: canvas.GrantUser, Target: "dave@example.com"}); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "admin seeds shared", f.admin.do(t, f.s, http.MethodPut, "/api/canvases/legacy/data/shared/s", `1`), 204)
	mustStatus(t, "dave stores", f.groupMember.do(t, f.s, http.MethodPut, "/api/canvases/legacy/data/viewer/v", `"dave's"`), 204)
	mustStatus(t, "transfer", f.admin.do(t, f.s, http.MethodPost, "/api/canvases/legacy/transfer", transferTo("bob@example.com")), 200)
	if viewerHas(t, f.s, "legacy", "sub-dave", "v") {
		t.Error("another viewer's data survived the canvas changing hands")
	}
	if _, ok, _ := f.s.canvasData.Bind("legacy", canvasdata.Bucket{Scope: canvasdata.Shared}).Get("s"); ok {
		t.Error("shared data survived the canvas changing hands")
	}
	// A transfer to the account that already owns it changes nothing and
	// wipes nothing.
	mustStatus(t, "bob stores", f.grantee.do(t, f.s, http.MethodPut, "/api/canvases/legacy/data/viewer/v", `1`), 204)
	mustStatus(t, "re-transfer", f.admin.do(t, f.s, http.MethodPost, "/api/canvases/legacy/transfer", transferTo("bob@example.com")), 200)
	if !viewerHas(t, f.s, "legacy", "sub-bob", "v") {
		t.Error("a no-op re-transfer wiped data")
	}
}

// TestStorageNewCanvasNeverInheritsData proves every way of creating a canvas
// moves aside data left under its id (a canvas removed out of band, a failed
// purge) before the new canvas exists, and refuses the create when it cannot.
// This replaced the startup sweep (#202 review): it is decided per id, at the
// moment of creation, under the id's write lock.
func TestStorageNewCanvasNeverInheritsData(t *testing.T) {
	f := newStorageFixture(t)
	stale := func(id string) {
		t.Helper()
		if _, err := f.s.canvasData.Bind(id, canvasdata.Bucket{Scope: canvasdata.Viewer, Viewer: viewerKey(identity.Claims{Subject: "sub-old"})}).Set("v", []byte(`"old"`), canvasdata.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.canvasData.Bind(id, canvasdata.Bucket{Scope: canvasdata.Shared}).Set("s", []byte(`"old"`), canvasdata.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	tarBody := string(buildTar(t, []tarEntry{regFile("index.html", "x")}))
	creators := map[string]func(id string) *httptest.ResponseRecorder{
		"create": func(id string) *httptest.ResponseRecorder {
			return f.ownerToken.do(t, f.s, http.MethodPost, "/api/canvases", `{"id":"`+id+`"}`)
		},
		"push": func(id string) *httptest.ResponseRecorder {
			return f.ownerToken.do(t, f.s, http.MethodPost, "/api/push/"+id, tarBody)
		},
		"copy": func(id string) *httptest.ResponseRecorder {
			return f.owner.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"`+id+`"}`)
		},
	}
	for name, create := range creators {
		t.Run(name, func(t *testing.T) {
			id := "fresh-" + name
			stale(id)
			if rec := create(id); rec.Code >= 300 {
				t.Fatalf("%s = %d %s", name, rec.Code, rec.Body)
			}
			if viewerHas(t, f.s, id, "sub-old", "v") {
				t.Error("new canvas inherited viewer data")
			}
			if _, ok, _ := f.s.canvasData.Bind(id, canvasdata.Bucket{Scope: canvasdata.Shared}).Get("s"); ok {
				t.Error("new canvas inherited shared data")
			}
			moved, _ := filepath.Glob(filepath.Join(f.s.metaDir, canvasdata.DirName, canvasdata.OrphanedDirName, id+".*.json"))
			if len(moved) != 1 {
				t.Errorf("stale data not moved aside: %v", moved)
			}
		})
	}

	t.Run("refused when the data cannot be moved aside", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permissions")
		}
		stale("stuck")
		dir := filepath.Join(f.s.metaDir, canvasdata.DirName)
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		for name, create := range creators {
			if rec := create("stuck"); rec.Code != http.StatusInternalServerError {
				t.Errorf("%s over unmovable data = %d %s, want 500", name, rec.Code, rec.Body)
			}
			if canvas.Exists(f.s.canvasesDir, "stuck") {
				t.Fatalf("%s created the canvas over data it could not clear", name)
			}
		}
	})
}

// TestStorageStartupNeverSweeps proves a hub restart decides nothing about
// which data is live (#202 review): a canvases directory that comes up EMPTY
// (a volume not yet populated) leaves every data file in place. Only abandoned
// temp files are cleaned.
func TestStorageStartupNeverSweeps(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0, IdleTimeout: time.Hour, NoAuth: true}
	opts := HubOptions{PushToken: "test-push-token", AllowCIDRs: []string{"0.0.0.0/0"}}
	s1, err := NewHub(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	ownedCanvas(t, s1, "keep", "admin")
	admin := storageCaller{name: "admin", bearer: "test-push-token"}
	mustStatus(t, "PUT", admin.do(t, s1, http.MethodPut, "/api/canvases/keep/data/shared/k", `1`), 204)
	dataDir := filepath.Join(s1.metaDir, canvasdata.DirName)
	stray := filepath.Join(dataDir, ".keep-1.json.tmp")
	if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	aside := s1.canvasesDir + ".aside"
	if err := os.Rename(s1.canvasesDir, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s1.canvasesDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := NewHub(cfg, opts); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "keep.app", "shared.db")); err != nil {
		t.Fatalf("a restart over an empty canvases directory moved live data: %v", err)
	}
	if _, err := os.Stat(stray); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("abandoned temp file survived startup: %v", err)
	}
}

// TestStoragePurgeViewers covers DELETE /api/canvases/{id}/data/viewers (M1):
// the owner's session and the bare admin token clear every viewer scope and
// keep shared; nobody else may, and it never answers with contents.
func TestStoragePurgeViewers(t *testing.T) {
	const path = "/api/canvases/notes/data/viewers"
	seed := func(f storageFixture) {
		t.Helper()
		mustStatus(t, "shared", f.owner.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/shared/s", `1`), 204)
		mustStatus(t, "bob", f.grantee.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/viewer/v", `"bob's"`), 204)
	}
	f := newStorageFixture(t)
	seed(f)
	for _, c := range []struct {
		caller storageCaller
		want   int
	}{
		{f.grantee, 403},
		{f.groupMember, 403},
		{f.stranger, 404},
		{f.strangerWithLink, 403},
		{f.link, 401},
		{f.anon, 401},
		{f.ownerToken, 403},
		{f.ownerActor, 403},
		{f.ownerCookieBobToken, 403},
		{f.forged, 401},
		{storageCaller{name: "owner, cross-site", cookie: f.owner.cookie, site: "same-site"}, 403},
	} {
		rec := c.caller.do(t, f.s, http.MethodDelete, path, "")
		if rec.Code != c.want {
			t.Errorf("%s purge = %d %s, want %d", c.caller.name, rec.Code, rec.Body, c.want)
		}
		if strings.Contains(rec.Body.String(), "bob's") {
			t.Errorf("%s purge response carried stored data", c.caller.name)
		}
	}
	if !viewerHas(t, f.s, "notes", "sub-bob", "v") {
		t.Fatal("a refused purge removed data")
	}

	for _, pick := range []func(storageFixture) storageCaller{
		func(f storageFixture) storageCaller { return f.owner },
		func(f storageFixture) storageCaller { return f.admin },
	} {
		f := newStorageFixture(t)
		seed(f)
		purger := pick(f)
		rec := purger.do(t, f.s, http.MethodDelete, path, "")
		if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
			t.Fatalf("%s purge = %d %q, want an empty 204", purger.name, rec.Code, rec.Body)
		}
		if viewerHas(t, f.s, "notes", "sub-bob", "v") {
			t.Errorf("%s purge left viewer data", purger.name)
		}
		if _, ok, _ := f.s.canvasData.Bind("notes", canvasdata.Bucket{Scope: canvasdata.Shared}).Get("s"); !ok {
			t.Errorf("%s purge removed shared data", purger.name)
		}
	}
	// "viewers" is not a scope of its own for anything else.
	if rec := f.owner.do(t, f.s, http.MethodGet, path, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("GET %s = %d, want 400", path, rec.Code)
	}
	if rec := f.owner.do(t, f.s, http.MethodPut, path+"/k", `1`); rec.Code != http.StatusBadRequest {
		t.Errorf("PUT %s/k = %d, want 400", path, rec.Code)
	}
}

// TestStorageSessionWritesNeedSameOrigin proves a cookie-authenticated storage
// write must show it came from the hub's own origin -- SameSite=Lax alone lets
// a sibling subdomain's page through -- and that a request with no proof at
// all is refused.
func TestStorageSessionWritesNeedSameOrigin(t *testing.T) {
	f := newStorageFixture(t)
	const p = "/api/canvases/notes/data/viewer/v"
	host := httptest.NewRequest(http.MethodGet, "/", nil).Host
	if f.s.publicOrigin != "https://hub.test:443" {
		t.Fatalf("fixture public origin = %q", f.s.publicOrigin)
	}
	for _, c := range []struct {
		name, site, origin string
		want               int
	}{
		{"same-origin", "same-origin", "", 204},
		{"same-site", "same-site", "", 403},
		{"cross-site", "cross-site", "", 403},
		{"user-initiated", "none", "", 403},
		{"no metadata, the hub's Origin", "-", "https://hub.test", 204},
		{"no metadata, the hub's Origin, default port spelled out", "-", "https://HUB.test:443", 204},
		// The Origin fallback compares scheme, host and port, against the
		// origin the operator configured -- not merely the Host header.
		{"no metadata, the hub's host over http", "-", "http://hub.test", 403},
		{"no metadata, the hub's host on another port", "-", "https://hub.test:8443", 403},
		{"no metadata, the request's Host but not the hub's origin", "-", "http://" + host, 403},
		{"no metadata, other Origin", "-", "https://evil.hub.test", 403},
		{"no metadata, null Origin", "-", "null", 403},
		{"no metadata, no Origin", "-", "", 403},
	} {
		caller := storageCaller{name: c.name, cookie: f.owner.cookie, site: c.site}
		if c.origin != "" {
			caller.headers = map[string]string{"Origin": c.origin}
		}
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			rec := caller.do(t, f.s, method, p, `1`)
			if rec.Code != c.want {
				t.Errorf("%s %s = %d %s, want %d", c.name, method, rec.Code, rec.Body, c.want)
			}
		}
	}
	// Reads are unaffected: a navigation or a cross-origin GET changes nothing.
	if rec := (storageCaller{name: "read", cookie: f.owner.cookie, site: "-"}).do(t, f.s, http.MethodGet, "/api/canvases/notes/data/shared", ""); rec.Code != http.StatusOK {
		t.Errorf("read without metadata = %d, want 200", rec.Code)
	}
	// The machine plane carries no cookie and is not subject to it.
	if rec := f.admin.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/shared/k", `1`); rec.Code != http.StatusNoContent {
		t.Errorf("admin bearer write = %d, want 204", rec.Code)
	}
}

// TestStorageGateRefusalsAreInert proves the inert-response headers cover the
// gate's own refusals of a storage path, not only what the handlers write.
func TestStorageGateRefusalsAreInert(t *testing.T) {
	f := newStorageFixture(t)
	for _, c := range []struct {
		caller storageCaller
		method string
		want   int
	}{
		{f.anon, http.MethodGet, 401},
		{f.forged, http.MethodPut, 401},
		{f.stranger, http.MethodGet, 404},
	} {
		rec := c.caller.do(t, f.s, c.method, "/api/canvases/notes/data/shared/k", `1`)
		h := rec.Header()
		if rec.Code != c.want || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "no-store" ||
			!strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
			t.Errorf("%s %s = %d, headers nosniff=%q cache=%q csp=%q", c.caller.name, c.method, rec.Code,
				h.Get("X-Content-Type-Options"), h.Get("Cache-Control"), h.Get("Content-Security-Policy"))
		}
	}
}

// TestStorageRateLimitKeys pins who shares a rate limit (M5): one caller's
// limit is per canvas; every caller of a canvas shares its overall limit; and
// anonymous callers are one caller, whatever address they come from.
func TestStorageRateLimitKeys(t *testing.T) {
	frozen := time.Unix(1_700_000_000, 0)
	freeze := func(s *Server) {
		s.storageLimiter.now = func() time.Time { return frozen }
		s.storageCanvasLimiter.now = func() time.Time { return frozen }
	}

	t.Run("per caller per canvas", func(t *testing.T) {
		f := newStorageFixture(t)
		freeze(f.s)
		for range storageRateBurst {
			f.owner.do(t, f.s, http.MethodGet, "/api/canvases/notes/data/shared", "")
		}
		mustStatus(t, "owner on notes", f.owner.do(t, f.s, http.MethodGet, "/api/canvases/notes/data/shared", ""), 429)
		mustStatus(t, "owner on other", f.owner.do(t, f.s, http.MethodGet, "/api/canvases/other/data/shared", ""), 200)
	})

	t.Run("per canvas across callers", func(t *testing.T) {
		f := newStorageFixture(t)
		f.s.storageCanvasLimiter = newRateLimiter(3, 1, storageLimiterKeys)
		freeze(f.s)
		const shared = "/api/canvases/notes/data/shared"
		for _, c := range []storageCaller{f.grantee, f.groupMember, f.strangerWithLink} {
			mustStatus(t, c.name, c.do(t, f.s, http.MethodGet, shared, ""), 200)
		}
		mustStatus(t, "the canvas-wide bucket, drained", f.grantee.do(t, f.s, http.MethodGet, shared, ""), 429)
		if err := canvas.AddGrant(f.s.metaDir, "other", canvas.Grant{Kind: canvas.GrantUser, Target: "bob@example.com"}); err != nil {
			t.Fatal(err)
		}
		mustStatus(t, "another canvas", f.grantee.do(t, f.s, http.MethodGet, "/api/canvases/other/data/shared", ""), 200)

		// Recovery and the canvas's writers do not draw from that bucket (N1).
		mustStatus(t, "owner read", f.owner.do(t, f.s, http.MethodGet, shared, ""), 200)
		mustStatus(t, "owner viewer write", f.owner.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/viewer/k", `1`), 204)
		mustStatus(t, "owner purge", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/notes/data/viewers", ""), 204)
		mustStatus(t, "bare admin read", f.admin.do(t, f.s, http.MethodGet, shared, ""), 200)
		mustStatus(t, "bare admin purge", f.admin.do(t, f.s, http.MethodDelete, "/api/canvases/notes/data/viewers", ""), 204)
		mustStatus(t, "owner's device", f.ownerToken.do(t, f.s, http.MethodGet, shared, ""), 200)
	})

	t.Run("one person is one caller, whatever the credential", func(t *testing.T) {
		f := newStorageFixture(t)
		freeze(f.s)
		bob := []storageCaller{f.grantee, f.granteeToken, // session; an admin-minted device (email only, bound to sub-bob)
			f.granteeActor}
		for i := range 5 {
			tok, _, err := f.s.devices.Mint(fmt.Sprintf("bob-%d", i), "bob@example.com", "sub-bob")
			if err != nil {
				t.Fatal(err)
			}
			bob = append(bob, storageCaller{name: fmt.Sprintf("bob's device %d", i), bearer: tok})
		}
		const shared = "/api/canvases/notes/data/shared"
		for i := range storageRateBurst {
			c := bob[i%len(bob)]
			mustStatus(t, c.name, c.do(t, f.s, http.MethodGet, shared, ""), 200)
		}
		for _, c := range bob {
			if rec := c.do(t, f.s, http.MethodGet, shared, ""); rec.Code != http.StatusTooManyRequests {
				t.Errorf("%s after bob's bucket drained = %d, want 429", c.name, rec.Code)
			}
		}
		// Another person is untouched.
		mustStatus(t, "dave", f.groupMember.do(t, f.s, http.MethodGet, shared, ""), 200)
		// So is another account's forwarded actor asserting bob's address: the
		// address is display-only (#208), so the actor keys on its own account
		// (it reaches the canvas through its group).
		groupActor := func(name, sub string) storageCaller {
			bindAccount(t, f.s, sub, sub+"@example.com", true)
			h := attestedActor(f.s, sub, "bob@example.com")
			h[actorHeaderGroups] = "team"
			return storageCaller{name: name, bearer: testAttestorToken, headers: h}
		}
		other := groupActor("another account's actor with bob's address", "sub-mallory")
		mustStatus(t, other.name, other.do(t, f.s, http.MethodGet, shared, ""), 200)
		// Its bucket is its own, not one shared by everyone asserting that
		// address: once it drains it, a second account is still served.
		for range storageRateBurst {
			other.do(t, f.s, http.MethodGet, shared, "")
		}
		mustStatus(t, other.name+", drained", other.do(t, f.s, http.MethodGet, shared, ""), 429)
		carol := groupActor("a second account's actor with bob's address", "sub-eve")
		mustStatus(t, carol.name, carol.do(t, f.s, http.MethodGet, shared, ""), 200)
	})

	t.Run("anonymous callers cannot starve signed-in ones", func(t *testing.T) {
		f := newStorageFixture(t)
		f.s.storageCanvasLimiter = newRateLimiter(3, 1, storageLimiterKeys)
		freeze(f.s)
		const shared = "/api/canvases/notes/data/shared"
		for range storageRateBurst {
			f.link.do(t, f.s, http.MethodGet, shared, "")
		}
		mustStatus(t, "share-link visitor, drained", f.link.do(t, f.s, http.MethodGet, shared, ""), 429)
		for _, c := range []storageCaller{f.grantee, f.groupMember, f.strangerWithLink} {
			mustStatus(t, c.name+" after an anonymous loop", c.do(t, f.s, http.MethodGet, shared, ""), 200)
		}
	})

	t.Run("anonymous is one caller", func(t *testing.T) {
		s, _ := newHubTestServer(t, []string{"0.0.0.0/0"}, "")
		writeCanvas(t, s, "demo", "x")
		freeze(s)
		get := func(addr string) int {
			r := httptest.NewRequest(http.MethodGet, "/api/canvases/demo/data/shared", nil)
			r.RemoteAddr = addr
			rec := httptest.NewRecorder()
			s.routes().ServeHTTP(rec, r)
			return rec.Code
		}
		for range storageRateBurst {
			get("192.0.2.1:1234")
		}
		if code := get("192.0.2.99:1234"); code != http.StatusTooManyRequests {
			t.Fatalf("a fresh address = %d, want 429: anonymous callers must not get a limit per address", code)
		}
	})
}

// TestNoDataPathCarriesCanvasBytesUnsandboxed pins that nothing a canvas
// authored reaches a browser on the hub's origin without the CSP sandbox, on
// either path that says "data":
//
//   - /c/{id}/data/... is NOT canvas storage (no /c/ route reads the store); it
//     is a canvas's own files in a "data" folder, served by the deep-path
//     handler. Every response there -- a navigation redirect, a fetch, a
//     missing file, an index, the frame route -- is sandboxed, and a stored
//     value is never served from it.
//   - /api/canvases/{id}/data/... is storage. Its values are canvas-authored
//     (canvas script writes them); every response, refusals included, is
//     sandboxed, nosniff and no-store.
func TestNoDataPathCarriesCanvasBytesUnsandboxed(t *testing.T) {
	sandboxed := func(t *testing.T, what string, rec *httptest.ResponseRecorder) {
		t.Helper()
		csp := rec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "sandbox") || strings.Contains(csp, "allow-same-origin") {
			t.Errorf("%s = %d with CSP %q, want a sandbox without allow-same-origin", what, rec.Code, csp)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s = %d without nosniff", what, rec.Code)
		}
	}

	t.Run("canvas files under /c/{id}/data/", func(t *testing.T) {
		s := newDeepHub(t)
		writeCanvasFile(t, s, "deep", "data/page.html", `<html><body><script>alert(1)</script></body></html>`)
		writeCanvasFile(t, s, "deep", "data/shared/k", `<script>alert(2)</script>`)
		writeCanvasFile(t, s, "deep", "data/pic.svg", `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(3)</script></svg>`)
		writeCanvasFile(t, s, "deep", "data/notes/index.md", "# notes\n")
		if _, err := s.canvasData.Bind("deep", canvasdata.Bucket{Scope: canvasdata.Shared}).Set("k", []byte(`"stored-value"`), canvasdata.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		hdrs := map[string]map[string]string{
			"navigate": navigate,
			"iframe":   {"Sec-Fetch-Dest": "iframe"},
			"fetch":    {"Sec-Fetch-Dest": "empty"},
			"curl":     nil,
		}
		for _, p := range []string{"data/page.html", "data/shared/k", "data/pic.svg", "data/notes/", "data/missing.html", "data/"} {
			for name, h := range hdrs {
				what := name + " /c/deep/" + p
				rec := getWithHeaders(t, s, "/c/deep/"+p, nil, h)
				if rec.Code == http.StatusFound {
					if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/c/deep/?page=") {
						t.Errorf("%s redirected to %q, want the shell", what, loc)
					}
				}
				sandboxed(t, what, rec)
				if strings.Contains(rec.Body.String(), "stored-value") {
					t.Errorf("%s served a stored value", what)
				}
			}
			rec := getWithHeaders(t, s, frameURL(t, s, "deep")+p, nil, hdrs["iframe"])
			sandboxed(t, "frame "+p, rec)
		}
	})

	t.Run("the storage API", func(t *testing.T) {
		f := newStorageFixture(t)
		mustStatus(t, "seed", f.owner.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/shared/k", `"<b>x</b>"`), 204)
		for _, c := range []struct {
			caller       storageCaller
			method, path string
			body         string
		}{
			{f.owner, http.MethodGet, "/api/canvases/notes/data/shared/k", ""},
			{f.owner, http.MethodGet, "/api/canvases/notes/data/shared", ""},
			{f.owner, http.MethodGet, "/api/canvases/notes/data/viewer", ""},
			{f.owner, http.MethodPut, "/api/canvases/notes/data/viewer/k", `1`},
			{f.owner, http.MethodDelete, "/api/canvases/notes/data/viewer/k", ""},
			{f.owner, http.MethodDelete, "/api/canvases/notes/data/viewers", ""},
			{f.owner, http.MethodGet, "/api/canvases/notes/data/shared/missing", ""},
			{f.owner, http.MethodPut, "/api/canvases/notes/data/shared/bad%20key", `1`},
			{f.owner, http.MethodPut, "/api/canvases/notes/data/bogus/k", `1`},
			{f.owner, http.MethodPut, "/api/canvases/notes/data/shared/k", `not json`},
			{f.grantee, http.MethodPut, "/api/canvases/notes/data/shared/k", `1`},
			{f.stranger, http.MethodGet, "/api/canvases/notes/data/shared/k", ""},
			{f.anon, http.MethodGet, "/api/canvases/notes/data/shared/k", ""},
			{f.admin, http.MethodGet, "/api/canvases/notes/data/viewer/k", ""},
			{f.owner, http.MethodGet, "/api/canvases/nope/data/shared/k", ""},
		} {
			rec := c.caller.do(t, f.s, c.method, c.path, c.body)
			sandboxed(t, c.caller.name+" "+c.method+" "+c.path, rec)
		}
	})
}

// TestStorageBridgeUnderTheShellCSP walks the scrim.storage bridge's whole
// HTTP path on a hub with the deep-path sandbox (#205): the shell for a
// canvas's index and for a deep page (?page=) sends only the frame-limiting
// CSP, which leaves the bridge's inline script and its same-origin fetch
// alone; it frames a same-origin __raw URL (allowed by frame-src 'self') whose
// HTML carries the storage client, scripts allowed, holding the shell's
// nonce; and the requests the bridge makes with the viewer's session
// round-trip a viewer and a shared value. The browser half (postMessage) is
// exercised against a running hub; see the PR.
func TestStorageBridgeUnderTheShellCSP(t *testing.T) {
	f := newStorageFixture(t)
	writeCanvasFile(t, f.s, "notes", "page2.html", `<!doctype html><html><head></head><body>two</body></html>`)
	attr := func(t *testing.T, body, name string) string {
		t.Helper()
		_, rest, ok := strings.Cut(body, name+`="`)
		if !ok {
			t.Fatalf("shell has no %s", name)
		}
		v, _, _ := strings.Cut(rest, `"`)
		return html.UnescapeString(v)
	}
	for i, tc := range []struct{ shell, framed string }{
		{"/c/notes/", "/"},
		{"/c/notes/?page=page2.html", "/page2.html"},
	} {
		shell := f.owner.do(t, f.s, http.MethodGet, tc.shell, "")
		mustStatus(t, "shell "+tc.shell, shell, 200)
		directives := map[string]bool{}
		for _, d := range strings.Split(shell.Header().Get("Content-Security-Policy"), ";") {
			if d = strings.TrimSpace(d); d != "" {
				directives[strings.Fields(d)[0]] = true
			}
		}
		for _, blocking := range []string{"default-src", "script-src", "script-src-elem", "connect-src", "sandbox"} {
			if directives[blocking] {
				t.Errorf("shell %s CSP has %s, which would stop the bridge's inline script or fetch", tc.shell, blocking)
			}
		}
		if !directives["frame-src"] {
			t.Errorf("shell %s lost #205's frame-src", tc.shell)
		}
		body := shell.Body.String()
		if !strings.Contains(body, "d.bridge !== bridge") {
			t.Fatalf("shell %s carries no storage bridge", tc.shell)
		}
		base := attr(t, body, "data-storage-url")
		if base != "/api/canvases/notes/data/" {
			t.Errorf("bridge base = %q, want the canvas's own same-origin storage path", base)
		}
		nonce := attr(t, body, "data-storage-bridge")

		src := iframeSrc(t, body)
		if !strings.HasPrefix(src, "/c/notes/"+framePathSegment+"/") || !strings.HasSuffix(strings.SplitN(src, "?", 2)[0], tc.framed) {
			t.Fatalf("shell %s frames %q, want a same-origin frame URL for %s", tc.shell, src, tc.framed)
		}
		frame := storageCaller{name: "frame", headers: map[string]string{"Sec-Fetch-Dest": "iframe"}}.do(t, f.s, http.MethodGet, src, "")
		mustStatus(t, "frame "+src, frame, 200)
		if csp := frame.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "allow-scripts") || strings.Contains(csp, "allow-same-origin") {
			t.Errorf("frame CSP = %q, want scripts allowed on an opaque origin", csp)
		}
		if !strings.Contains(frame.Body.String(), `var BRIDGE = "`+nonce+`"`) {
			t.Errorf("frame %s does not carry the shell's bridge nonce", src)
		}

		// What perform() sends: same-origin fetches with the session cookie.
		v := fmt.Sprintf(`{"round":%d}`, i)
		for _, scope := range []string{"viewer", "shared"} {
			mustStatus(t, scope+" set", f.owner.do(t, f.s, http.MethodPut, base+scope+"/k", v), 204)
			got := f.owner.do(t, f.s, http.MethodGet, base+scope+"/k", "")
			mustStatus(t, scope+" get", got, 200)
			if !strings.Contains(got.Body.String(), v) {
				t.Errorf("%s get after set via %s = %s, want %s", scope, tc.shell, got.Body, v)
			}
		}
	}
}

// TestSessionPlaneWritesNeedSameOrigin proves every write a browser session
// can make refuses a request that does not prove it came from this hub's own
// pages (#202 review, N2), and that the shell's and the Devices & access
// page's own requests -- same-origin fetches and a same-origin form POST --
// still pass. Each refused variant runs first and must change nothing.
func TestSessionPlaneWritesNeedSameOrigin(t *testing.T) {
	f := newStorageFixture(t)
	ownedCanvas(t, f.s, "legacy", "admin")
	if err := canvas.AddGrant(f.s.metaDir, "legacy", canvas.Grant{Kind: canvas.GrantEveryone}); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "bob stores", f.grantee.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/viewer/v", `1`), 204)
	devs, err := f.s.devices.ListFunc(func(d device.Device) bool { return d.OwnerEmail == "alice@example.com" })
	if err != nil || len(devs) == 0 {
		t.Fatalf("alice's devices = %v, %v", devs, err)
	}
	navigation := map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document", "Content-Type": "application/x-www-form-urlencoded"}

	refused := []struct {
		name, site, origin string
	}{
		{"same-site", "same-site", ""},
		{"cross-site", "cross-site", ""},
		{"user-initiated", "none", ""},
		{"no metadata, no Origin", "-", ""},
		{"no metadata, foreign Origin", "-", "https://evil.hub.test"},
	}
	for _, c := range []struct {
		name         string
		caller       storageCaller
		method, path string
		body         string
		headers      map[string]string
		want         int // for the same-origin request
		unchanged    func() bool
	}{
		{"grant delete", f.owner, http.MethodDelete, "/api/canvases/notes/grants/bob@example.com", "", nil, 204,
			func() bool { return viewerHas(t, f.s, "notes", "sub-bob", "v") }},
		{"grant create", f.owner, http.MethodPost, "/api/canvases/other/grants", `{"kind":"user","target":"erin@example.com"}`, nil, 201,
			func() bool { _, g, _ := canvas.GetOwnerGrants(f.s.metaDir, "other"); return len(g) == 0 }},
		{"copy", f.owner, http.MethodPost, "/api/canvases/notes/copy", `{"to":"notes-dup"}`, nil, 200,
			func() bool { return !canvas.Exists(f.s.canvasesDir, "notes-dup") }},
		{"canvas delete", f.owner, http.MethodDelete, "/api/canvases/other", "", nil, 204,
			func() bool { return canvas.Exists(f.s.canvasesDir, "other") }},
		{"token revoke", f.owner, http.MethodDelete, "/api/tokens/" + devs[0].ID, "", nil, 204,
			func() bool {
				d, _ := f.s.devices.ListFunc(func(d device.Device) bool { return d.OwnerEmail == "alice@example.com" })
				return len(d) > 0 && !d[0].Revoked
			}},
		{"token mint step-up", f.owner, http.MethodPost, tokenMintPath, "name=x", navigation, http.StatusSeeOther, nil},
		{"session sign-out", f.owner, http.MethodDelete, "/api/sessions/no-such-session", "", nil, 404, nil},
		{"agent connection revoke", f.owner, http.MethodDelete, agentConnsPath + "/no-such-connection", "", nil, 404, nil},
		{"storage write", f.owner, http.MethodPut, "/api/canvases/notes/data/viewer/k", `1`, nil, 204,
			func() bool { return !viewerHas(t, f.s, "notes", "sub-alice", "k") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, v := range refused {
				caller := c.caller
				caller.site = v.site
				caller.headers = map[string]string{}
				for k, val := range c.headers {
					caller.headers[k] = val
				}
				if v.origin != "" {
					caller.headers["Origin"] = v.origin
				}
				rec := caller.do(t, f.s, c.method, c.path, c.body)
				if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "own pages") {
					t.Errorf("%s %s = %d %s, want the cross-origin 403", v.name, c.path, rec.Code, rec.Body)
				}
				if c.unchanged != nil && !c.unchanged() {
					t.Fatalf("a %s request changed state", v.name)
				}
			}
			caller := c.caller
			caller.site = "same-origin"
			caller.headers = c.headers
			if rec := caller.do(t, f.s, c.method, c.path, c.body); rec.Code != c.want {
				t.Errorf("same-origin %s = %d %s, want %d", c.path, rec.Code, rec.Body, c.want)
			}
		})
	}
	// The machine plane is not ambient, so it is not subject to the check.
	tok, _, err := f.s.devices.Mint("alice-cli-2", "alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec := (storageCaller{name: "device", bearer: tok}).do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"notes-dup2"}`); rec.Code != http.StatusOK {
		t.Errorf("device token copy with no Fetch Metadata = %d %s, want 200", rec.Code, rec.Body)
	}
}

// TestStorageClientOnlyInTheFrame proves the scrim.storage client is injected
// only into the shell's frame (#202 review, N4). A hub's unframed deep page
// has no frame token to derive a bridge nonce from and no shell to answer it,
// so it gets no client -- never one keyed on an empty token.
func TestStorageClientOnlyInTheFrame(t *testing.T) {
	s := newDeepHub(t)
	for _, hdr := range []map[string]string{nil, {"Sec-Fetch-Dest": "iframe"}, {"Sec-Fetch-Dest": "empty"}} {
		for _, p := range []string{"/c/deep/page2.html", "/c/deep/sub/", "/c/deep/notes/"} {
			rec := getWithHeaders(t, s, p, nil, hdr)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d", p, rec.Code)
			}
			if body := rec.Body.String(); strings.Contains(body, "scrim.storage") || strings.Contains(body, s.storageBridgeNonce("")) {
				t.Errorf("unframed deep page %s (%v) carries the storage client", p, hdr)
			}
		}
	}
	framed := getWithHeaders(t, s, frameURL(t, s, "deep")+"page2.html", nil, map[string]string{"Sec-Fetch-Dest": "iframe"})
	if !strings.Contains(framed.Body.String(), "window.scrim.storage") {
		t.Error("the framed page lost the storage client")
	}
}

// TestStorageOpenHubMatrix is the authz table on an Open hub (no OIDC): the
// network position (CIDR) and the optional read token gate reads; nobody
// without a machine credential writes, and nobody has a viewer scope.
func TestStorageOpenHubMatrix(t *testing.T) {
	const shared = "/api/canvases/demo/data/shared/k"
	seed := func(t *testing.T, s *Server) {
		t.Helper()
		writeCanvas(t, s, "demo", "x")
		mustStatus(t, "seed", (storageCaller{name: "admin", bearer: "test-push-token"}).do(t, s, http.MethodPut, shared, `1`), 204)
	}
	s, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "") // httptest's RemoteAddr is 192.0.2.1
	seed(t, s)
	anon := storageCaller{name: "in-CIDR anonymous"}
	mustStatus(t, "in-CIDR read of shared", anon.do(t, s, http.MethodGet, shared, ""), 200)
	mustStatus(t, "in-CIDR list of shared", anon.do(t, s, http.MethodGet, "/api/canvases/demo/data/shared", ""), 200)
	for _, c := range []struct {
		name         string
		caller       storageCaller
		method, path string
		body         string
	}{
		{"anonymous shared write", anon, http.MethodPut, shared, `2`},
		{"anonymous shared delete", anon, http.MethodDelete, shared, ""},
		{"anonymous viewer write", anon, http.MethodPut, "/api/canvases/demo/data/viewer/k", `2`},
		{"anonymous purge", anon, http.MethodDelete, "/api/canvases/demo/data/viewers", ""},
		{"spoofed actor headers, no token", storageCaller{name: "spoof", headers: map[string]string{
			actorHeaderID: "sub-alice", actorHeaderEmail: "alice@example.com"}}, http.MethodPut, shared, `2`},
	} {
		mustStatus(t, c.name, c.caller.do(t, s, c.method, c.path, c.body), 401)
	}
	rec := anon.do(t, s, http.MethodGet, "/api/canvases/demo/data/viewer/k", "")
	if rec.Code != http.StatusUnauthorized || storageCode(rec) != "login_required" {
		t.Errorf("anonymous viewer read = %d %s, want 401 login_required", rec.Code, rec.Body)
	}
	if v, _, _ := s.canvasData.Bind("demo", canvasdata.Bucket{Scope: canvasdata.Shared}).Get("k"); string(v.RawMessage) != "1" {
		t.Errorf("shared value = %s after refused writes, want 1", v.RawMessage)
	}

	out, _ := newHubTestServer(t, []string{"10.0.0.0/8"}, "")
	seed(t, out)
	mustStatus(t, "out-of-CIDR read", anon.do(t, out, http.MethodGet, shared, ""), 403)

	withRead, _ := newHubTestServer(t, []string{"192.0.2.0/24"}, "test-read-token")
	seed(t, withRead)
	mustStatus(t, "in-CIDR read without the read token", anon.do(t, withRead, http.MethodGet, shared, ""), 401)
	mustStatus(t, "the read token as a write bearer", (storageCaller{name: "read token", bearer: "test-read-token"}).do(t, withRead, http.MethodPut, shared, `2`), 401)
}

// TestStoragePurgeCredentials covers two purge cells: an owner's cookie
// riding along with the admin bearer is the admin (allowed), and an owner
// whose account is disabled clears nothing.
func TestStoragePurgeCredentials(t *testing.T) {
	const purge = "/api/canvases/notes/data/viewers"
	t.Run("owner cookie and admin bearer", func(t *testing.T) {
		f := newStorageFixture(t)
		mustStatus(t, "bob stores", f.grantee.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/viewer/v", `1`), 204)
		mustStatus(t, "purge", f.ownerCookieAdmin.do(t, f.s, http.MethodDelete, purge, ""), 204)
		if viewerHas(t, f.s, "notes", "sub-bob", "v") {
			t.Error("purge left a viewer's data")
		}
	})
	t.Run("disabled owner", func(t *testing.T) {
		f := newStorageFixture(t)
		mustStatus(t, "bob stores", f.grantee.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/viewer/v", `1`), 204)
		if _, _, err := f.s.accounts.SetDisabled("sub-alice", true); err != nil {
			t.Fatal(err)
		}
		if rec := f.owner.do(t, f.s, http.MethodDelete, purge, ""); rec.Code < 400 {
			t.Errorf("disabled owner purge = %d, want refused", rec.Code)
		}
		if !viewerHas(t, f.s, "notes", "sub-bob", "v") {
			t.Error("a disabled owner's purge cleared data")
		}
	})
}

// TestStorageTransferRacingViewerWrite proves a transfer and a viewer's write
// in flight serialize on the canvas's data lock: the transfer waits for the
// write, then purges it with everything else; a write after the transfer
// re-checks against the new owner and lands.
func TestStorageTransferRacingViewerWrite(t *testing.T) {
	f := newStorageFixture(t)
	ownedCanvas(t, f.s, "legacy", "admin")
	if err := canvas.AddGrant(f.s.metaDir, "legacy", canvas.Grant{Kind: canvas.GrantEveryone}); err != nil {
		t.Fatal(err)
	}
	dave := canvasdata.Bucket{Scope: canvasdata.Viewer, Viewer: viewerKey(identity.Claims{Subject: "sub-dave"})}
	inWrite, release := make(chan struct{}), make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		_, err := f.s.canvasData.Bind("legacy", dave).Set("v", []byte(`"before"`), canvasdata.WriteOptions{Authorize: func() (string, error) {
			close(inWrite)
			<-release
			return "", nil
		}})
		writeDone <- err
	}()
	<-inWrite
	transferred := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		transferred <- f.admin.do(t, f.s, http.MethodPost, "/api/canvases/legacy/transfer", transferTo("bob@example.com"))
	}()
	select {
	case rec := <-transferred:
		t.Fatalf("transfer finished (%d) while a write held the data lock", rec.Code)
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	if err := <-writeDone; err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "transfer", <-transferred, 200)
	if _, ok, _ := f.s.canvasData.Bind("legacy", dave).Get("v"); ok {
		t.Error("a write that landed just before the transfer survived it")
	}
	mustStatus(t, "dave writes after the transfer", f.groupMember.do(t, f.s, http.MethodPut, "/api/canvases/legacy/data/viewer/v", `"after"`), 204)
	if o, _, _ := canvas.GetOwnerGrants(f.s.metaDir, "legacy"); o.Address != "bob@example.com" {
		t.Errorf("owner = %q, want bob", o)
	}
}

// holdDataLock blocks a storage write to canvas id inside its authorize step,
// so the write holds id's data lock until release is called; the write then
// lands. It returns once the lock is held.
func holdDataLock(t *testing.T, s *Server, id string, b canvasdata.Bucket, key, value string) (release func()) {
	t.Helper()
	in, out, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := s.canvasData.Bind(id, b).Set(key, []byte(value), canvasdata.WriteOptions{Authorize: func() (string, error) {
			close(in)
			<-out
			return "", nil
		}})
		done <- err
	}()
	<-in
	return func() {
		close(out)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

// TestStorageLosingTransferPurgesNothing: a transfer conditioned on the canvas
// still being admin-owned ("from"), which reaches the data lock after the
// owner has changed, purges nothing -- the new owner's data stays -- and is
// told who owns the canvas now (#202 review, carried from Claim to transfer).
func TestStorageLosingTransferPurgesNothing(t *testing.T) {
	f := newStorageFixture(t)
	ownedCanvas(t, f.s, "legacy", "admin")
	if err := canvas.AddGrant(f.s.metaDir, "legacy", canvas.Grant{Kind: canvas.GrantEveryone}); err != nil {
		t.Fatal(err)
	}
	shared := canvasdata.Bucket{Scope: canvasdata.Shared}
	// The winner's write holds the data lock as it lands.
	release := holdDataLock(t, f.s, "legacy", shared, "k", `"alice's"`)
	transferred := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		transferred <- f.admin.do(t, f.s, http.MethodPost, "/api/canvases/legacy/transfer", `{"to":"bob@example.com","from":"admin"}`)
	}()
	select {
	case rec := <-transferred:
		t.Fatalf("transfer finished (%d) while a write held the data lock", rec.Code)
	case <-time.After(150 * time.Millisecond):
	}
	// The transfer holds the write lock and waits on the data lock; the owner
	// changes to alice before it gets there.
	if err := canvas.SetOwner(f.s.metaDir, "legacy", canvas.Ref{Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	release()
	mustStatus(t, "the losing transfer", <-transferred, 409)
	if v, ok, _ := f.s.canvasData.Bind("legacy", shared).Get("k"); !ok || string(v.RawMessage) != `"alice's"` {
		t.Errorf("the new owner's data after a losing transfer = %s, %v; want it kept", v.RawMessage, ok)
	}
	if o, _, _ := canvas.GetOwnerGrants(f.s.metaDir, "legacy"); o.Address != "alice@example.com" {
		t.Errorf("owner = %q, want alice", o)
	}
}

// TestStorageOverwriteCopyKeepsARacingOwnerChange: an admin overwrite copy
// reads the target's owner under the data lock, so an owner change that lands
// while the copy waits for it is kept, not written back to admin (#202 review).
func TestStorageOverwriteCopyKeepsARacingOwnerChange(t *testing.T) {
	f := newStorageFixture(t)
	ownedCanvas(t, f.s, "legacy", "admin")
	release := holdDataLock(t, f.s, "legacy", canvasdata.Bucket{Scope: canvasdata.Shared}, "k", `1`)
	copied := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		copied <- f.admin.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"legacy","overwrite":true}`)
	}()
	select {
	case rec := <-copied:
		t.Fatalf("copy finished (%d) while a write held the target's data lock", rec.Code)
	case <-time.After(150 * time.Millisecond):
	}
	if err := canvas.SetOwner(f.s.metaDir, "legacy", canvas.Ref{Address: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	release()
	mustStatus(t, "overwrite copy", <-copied, 200)
	if o, _, _ := canvas.GetOwnerGrants(f.s.metaDir, "legacy"); o.Address != "bob@example.com" {
		t.Errorf("owner after the copy = %q, want the new owner bob", o)
	}
}

// TestStorageOverwriteCopyFailingEarlyKeepsData: an overwrite copy that fails
// before its content lands (here, the snapshot of the old target) leaves the
// target's viewers their data (#202 review).
func TestStorageOverwriteCopyFailingEarlyKeepsData(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	f := newStorageFixture(t)
	ownedCanvas(t, f.s, "legacy", "admin")
	if err := canvas.AddGrant(f.s.metaDir, "legacy", canvas.Grant{Kind: canvas.GrantEveryone}); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "dave stores", f.groupMember.do(t, f.s, http.MethodPut, "/api/canvases/legacy/data/viewer/v", `"dave's"`), 204)
	versions := f.s.cfg.VersionsDir()
	if err := os.MkdirAll(versions, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(versions, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(versions, 0o700) })
	mustStatus(t, "overwrite copy that cannot snapshot", f.admin.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"legacy","overwrite":true}`), 500)
	mustStatus(t, "dave still reads his data", f.groupMember.do(t, f.s, http.MethodGet, "/api/canvases/legacy/data/viewer/v", ""), 200)
}

// TestStorageChangeOfAuthorAbortsWhenPurgeFails proves a transfer and an
// overwrite-copy whose purge fails change nothing -- not the owner, not the
// content -- and that what is on disk afterwards (read by a fresh store, as
// after a restart) is the old data under the old owner, never the old data
// under a new author (#202 review, N3).
func TestStorageChangeOfAuthorAbortsWhenPurgeFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	f := newStorageFixture(t)
	ownedCanvas(t, f.s, "legacy", "admin")
	if err := canvas.AddGrant(f.s.metaDir, "legacy", canvas.Grant{Kind: canvas.GrantEveryone}); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "dave stores", f.groupMember.do(t, f.s, http.MethodPut, "/api/canvases/legacy/data/viewer/v", `"dave's"`), 204)
	dataDir := filepath.Join(f.s.metaDir, canvasdata.DirName)
	file := filepath.Join(dataDir, "legacy.json")
	// Neither removable, nor movable aside, nor truncatable.
	if err := os.Chmod(file, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dataDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dataDir, 0o700); _ = os.Chmod(file, 0o600) })
	before, err := os.ReadFile(filepath.Join(f.s.canvasesDir, "legacy", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	onDisk := func(t *testing.T) bool {
		t.Helper()
		_, ok, err := canvasdata.New(f.s.metaDir).Bind("legacy", canvasdata.Bucket{Scope: canvasdata.Viewer, Viewer: viewerKey(identity.Claims{Subject: "sub-dave"})}).Get("v")
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	mustStatus(t, "transfer over unpurgeable data", f.admin.do(t, f.s, http.MethodPost, "/api/canvases/legacy/transfer", transferTo("bob@example.com")), 500)
	if o, _, _ := canvas.LoadOwnerGrants(f.s.metaDir, "legacy"); o.Address != "admin" {
		t.Errorf("owner after an aborted transfer = %q, want admin", o)
	}
	mustStatus(t, "admin overwrite copy over unpurgeable data", f.admin.do(t, f.s, http.MethodPost, "/api/canvases/notes/copy", `{"to":"legacy","overwrite":true}`), 500)
	if after, _ := os.ReadFile(filepath.Join(f.s.canvasesDir, "legacy", "index.html")); string(after) != string(before) {
		t.Error("an aborted overwrite copy replaced the content")
	}
	if snaps, _ := os.ReadDir(filepath.Join(f.s.cfg.VersionsDir(), "legacy")); len(snaps) != 0 {
		t.Errorf("an aborted overwrite copy left %d snapshots", len(snaps))
	}
	if !onDisk(t) {
		t.Fatal("the old data is gone although nothing changed hands")
	}
	mustStatus(t, "dave still reads his data", f.groupMember.do(t, f.s, http.MethodGet, "/api/canvases/legacy/data/viewer/v", ""), 200)

	// Once the data can go, the transfer goes through and, across a restart,
	// the data stays gone.
	_ = os.Chmod(dataDir, 0o700)
	mustStatus(t, "transfer", f.admin.do(t, f.s, http.MethodPost, "/api/canvases/legacy/transfer", transferTo("bob@example.com")), 200)
	if onDisk(t) {
		t.Error("data survived a transfer, read after a restart")
	}
}

// TestStorageRevokedCredentials: a revoked device and a revoked agent
// connection reach no storage on their next request.
func TestStorageRevokedCredentials(t *testing.T) {
	f := newStorageFixture(t)
	const shared = "/api/canvases/notes/data/shared/k"

	tok, d, err := f.s.devices.Mint("alice-laptop", "alice@example.com", "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	dev := storageCaller{name: "device", bearer: tok}
	mustStatus(t, "device write", dev.do(t, f.s, http.MethodPut, shared, `1`), 204)
	if ok, err := f.s.devices.Revoke(d.ID, "alice@example.com"); err != nil || !ok {
		t.Fatalf("revoke = %v, %v", ok, err)
	}
	mustStatus(t, "revoked device read", dev.do(t, f.s, http.MethodGet, shared, ""), 401)
	mustStatus(t, "revoked device write", dev.do(t, f.s, http.MethodPut, shared, `2`), 401)

	agent := f.ownerActor // client id claude-desktop
	mustStatus(t, "agent write", agent.do(t, f.s, http.MethodPut, shared, `3`), 204)
	conns, _ := listAgentConns(t, f.s, f.owner.cookie)
	var id string
	for _, c := range conns {
		if c.ClientID == "claude-desktop" {
			id = c.ID
		}
	}
	if id == "" {
		t.Fatalf("no agent connection recorded: %+v", conns)
	}
	if code := deleteAgentConn(t, f.s, f.owner.cookie, id); code != http.StatusNoContent {
		t.Fatalf("revoke agent = %d", code)
	}
	mustStatus(t, "revoked agent read", agent.do(t, f.s, http.MethodGet, shared, ""), 403)
	mustStatus(t, "revoked agent write", agent.do(t, f.s, http.MethodPut, shared, `4`), 403)
	if v, _, _ := f.s.canvasData.Bind("notes", canvasdata.Bucket{Scope: canvasdata.Shared}).Get("k"); string(v.RawMessage) != "3" {
		t.Errorf("shared value = %s, want the last write before revocation (3)", v.RawMessage)
	}
}

// TestStorageForwardedActorOnAnOpenHub: on an Open hub, which has no accounts,
// a forwarded actor on the attestor credential reaches shared data by its own
// access (the Accounts side is TestStorageAuthzMatrix's actor rows), has no
// viewer scope and no purge, and is rate-limited by its subject. The admin
// push token with the same actor gets nothing (#215).
func TestStorageForwardedActorOnAnOpenHub(t *testing.T) {
	s, _ := newHubTestServer(t, []string{"0.0.0.0/0"}, "")
	withAttestor(t, s)
	ownedCanvas(t, s, "notes", "alice@example.com")
	const shared = "/api/canvases/notes/data/shared/k"
	mustStatus(t, "seed", (storageCaller{name: "admin", bearer: "test-push-token"}).do(t, s, http.MethodPut, shared, `1`), 204)
	alice := actorOf("sub-alice", "alice@example.com")
	bob := actorOf("sub-bob", "bob@example.com")
	for _, c := range []struct {
		name               string
		actor              map[string]string
		method, path, body string
		want               int
	}{
		{"owner reads shared", alice, http.MethodGet, shared, "", 200},
		{"owner writes shared", alice, http.MethodPut, shared, `2`, 204},
		{"another person's shared write", bob, http.MethodPut, shared, `3`, 403},
		{"owner reads viewer", alice, http.MethodGet, "/api/canvases/notes/data/viewer/k", "", 403},
		{"owner writes viewer", alice, http.MethodPut, "/api/canvases/notes/data/viewer/k", `2`, 403},
		{"owner purges viewers", alice, http.MethodDelete, "/api/canvases/notes/data/viewers", "", 403},
	} {
		viaAttestor := storageCaller{name: c.name, bearer: testAttestorToken, headers: c.actor}
		mustStatus(t, c.name, viaAttestor.do(t, s, c.method, c.path, c.body), c.want)
		viaAdmin := storageCaller{name: c.name, bearer: "test-push-token", headers: c.actor}
		mustStatus(t, c.name+", on the admin token", viaAdmin.do(t, s, c.method, c.path, c.body), 403)
	}
	r := httptest.NewRequest(http.MethodGet, shared, nil)
	r.Header.Set("Authorization", "Bearer "+testAttestorToken)
	for k, v := range alice {
		r.Header.Set(k, v)
	}
	claims, _, _ := s.resolveClaims(r)
	if got := s.storagePrincipal(r.WithContext(withClaims(r.Context(), claims))); got != "sub:sub-alice" {
		t.Errorf("rate-limit key = %q, want sub:sub-alice", got)
	}
}

// TestStorageViewerSubjectAnyCharacters proves a viewer whose IdP subject has
// a space, a slash and non-ASCII characters gets a viewer scope (#202 review,
// N5: the subject is encoded into the key, not matched against the key
// grammar), and that grant reconciliation reads the subject back out of it.
func TestStorageViewerSubjectAnyCharacters(t *testing.T) {
	f := newStorageFixture(t)
	const sub = "ü ser/1+=ẞ"
	if err := canvas.AddGrant(f.s.metaDir, "notes", canvas.Grant{Kind: canvas.GrantUser, Target: "uma@example.com"}); err != nil {
		t.Fatal(err)
	}
	uma := storageCaller{name: "uma", cookie: hubLogin(t, f.s, f.idp, sub, "uma@example.com", true, nil)}
	mustStatus(t, "uma stores", uma.do(t, f.s, http.MethodPut, "/api/canvases/notes/data/viewer/v", `"mine"`), 204)
	if rec := uma.do(t, f.s, http.MethodGet, "/api/canvases/notes/data/viewer/v", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "mine") {
		t.Fatalf("uma reads = %d %s", rec.Code, rec.Body)
	}
	mustStatus(t, "revoke bob", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/notes/grants/bob@example.com", ""), 204)
	if !viewerHas(t, f.s, "notes", sub, "v") {
		t.Fatal("revoking someone else's grant dropped uma's data: her subject did not round-trip through the key")
	}
	mustStatus(t, "revoke uma", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/notes/grants/uma@example.com", ""), 204)
	if viewerHas(t, f.s, "notes", sub, "v") {
		t.Error("revoking uma's grant kept her data")
	}
}

// TestStorageTransferStampFailurePurgesNothing: a legacy canvas (no owner on
// record) is stamped "admin" BEFORE its data is purged, so a stamp that fails
// aborts the transfer with the data still there -- not purged for a move that
// never happened.
func TestStorageTransferStampFailurePurgesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newStorageFixture(t)
	ownedCanvas(t, f.s, "bare", "")
	shared := canvasdata.Bucket{Scope: canvasdata.Shared}
	if _, err := f.s.canvasData.Bind("bare", shared).Set("k", []byte(`1`), canvasdata.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	// Writing <meta>/bare.json needs write on the meta dir; the data file
	// lives in a subdirectory, which stays writable.
	if err := os.Chmod(f.s.metaDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.s.metaDir, 0o755) })
	if rec := f.admin.do(t, f.s, http.MethodPost, "/api/canvases/bare/transfer", transferTo("bob@example.com")); rec.Code != http.StatusInternalServerError {
		t.Errorf("transfer whose stamp fails = %d %s, want 500", rec.Code, rec.Body)
	}
	if err := os.Chmod(f.s.metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := f.s.canvasData.Bind("bare", shared).Get("k"); err != nil || !ok {
		t.Errorf("shared data after a transfer that failed to stamp: ok=%v err=%v, want it kept", ok, err)
	}
	if o, _, _ := canvas.GetOwnerGrants(f.s.metaDir, "bare"); o.Address != "" {
		t.Errorf("owner = %q, want none recorded", o)
	}
}

// TestStorageReconcileIgnoresForeignEmail: reconciling viewer data after a
// grant change matches an account by its address only when that address is
// bound to it. An account that asserts an address bound to another account
// (#208: it matches nothing through that address) loses data it kept only
// through a grant to that address.
func TestStorageReconcileIgnoresForeignEmail(t *testing.T) {
	f := newStorageFixture(t)
	// bob's address is bound to sub-bob; mallory signed in asserting it,
	// unverified.
	hubLogin(t, f.s, f.idp, "sub-bob", "bob@example.com", true, nil)
	hubLogin(t, f.s, f.idp, "sub-mallory", "bob@example.com", false, nil)
	for _, sub := range []string{"sub-bob", "sub-mallory"} {
		if _, err := f.s.canvasData.Bind("notes", canvasdata.Bucket{Scope: canvasdata.Viewer, Viewer: viewerKey(identity.Claims{Subject: sub})}).Set("v", []byte(`1`), canvasdata.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// Any grant DELETE reconciles, even one that matches nothing (404).
	f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/notes/grants/nobody@example.com", "")
	if !viewerHas(t, f.s, "notes", "sub-bob", "v") {
		t.Error("the bound holder's data was dropped")
	}
	if viewerHas(t, f.s, "notes", "sub-mallory", "v") {
		t.Error("an account kept data through a grant to an address bound to another account")
	}
}
