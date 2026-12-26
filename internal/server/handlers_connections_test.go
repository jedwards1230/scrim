package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/hubconn"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/oidc"
)

const connectionToken = "connection-secret-0123456789"

// loadConnections loads a file holding these entries, whose token is
// connectionToken.
func loadConnections(t *testing.T, entries ...map[string]any) *hubconn.Set {
	t.Helper()
	t.Setenv("CONNECTION_TOKEN", connectionToken)
	data, err := json.Marshal(map[string]any{"connections": entries})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "connections.json")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	set, err := hubconn.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// connectionFixture is the storage fixture on a hub with connections: "parts"
// on alice's canvas "notes" and "tools" on her canvas "other", both to one
// service, whose answers a test sets with serve. forwarded counts what reached
// the service, and log collects what the hub logged.
type connectionFixture struct {
	storageFixture
	forwarded atomic.Int64
	log       *syncBuffer
	mu        sync.Mutex
	handler   http.HandlerFunc
}

func newConnectionFixture(t *testing.T) *connectionFixture {
	t.Helper()
	f := &connectionFixture{storageFixture: newStorageFixture(t), log: &syncBuffer{}}
	f.serve(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"path":"`+r.URL.Path+`"}`)
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.forwarded.Add(1)
		f.mu.Lock()
		h := f.handler
		f.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	allow := []any{
		map[string]any{"method": "GET", "path": "/v1/items/{id}"},
		map[string]any{"method": "POST", "path": "/v1/items/{id}/reserve"},
	}
	conn := func(id, name string) map[string]any {
		return map[string]any{
			"canvas": id, "owner": "alice@example.com", "name": name, "base_url": srv.URL,
			"token_env": "CONNECTION_TOKEN", "allow": allow, "timeout": "1s",
			"max_request_bytes": 100, "max_response_bytes": 100_000,
		}
	}
	f.s.connections = loadConnections(t, conn("notes", "parts"), conn("other", "tools"))
	f.s.connectionLimiter = newRateLimiter(1e9, 1e9, storageLimiterKeys)
	logging.SetOutput(f.log)
	t.Cleanup(func() { logging.SetOutput(nil) })
	return f
}

func (f *connectionFixture) serve(h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handler = h
}

const (
	connectionList    = "/api/canvases/notes/connections"
	connectionItem    = "/api/canvases/notes/connections/parts/v1/items/1"
	connectionReserve = "/api/canvases/notes/connections/parts/v1/items/1/reserve"
)

// refuse checks that a request is refused with this status and code and that
// nothing reached the service.
func (f *connectionFixture) refuse(t *testing.T, caller storageCaller, method, path, body string, status int, code string) *httptest.ResponseRecorder {
	t.Helper()
	before := f.forwarded.Load()
	rec := caller.do(t, f.s, method, path, body)
	if rec.Code != status || storageCode(rec) != code {
		t.Errorf("%s: %s %s = %d %q %s, want %d %q", caller.name, method, path, rec.Code, storageCode(rec), rec.Body, status, code)
	}
	if n := f.forwarded.Load() - before; n != 0 {
		t.Errorf("%s: %s %s reached the service", caller.name, method, path)
	}
	if rec.Header().Get(relayedHeader) != "" {
		t.Errorf("%s: %s %s carries the service marker on a refusal", caller.name, method, path)
	}
	return rec
}

// TestConnectionsAuthzMatrix: the canvas owner's own browser session is the one
// credential that works, for listing, reading and posting alike.
func TestConnectionsAuthzMatrix(t *testing.T) {
	f := newConnectionFixture(t)

	rec := f.owner.do(t, f.s, http.MethodGet, connectionList, "")
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"connections":["parts"]}` {
		t.Errorf("owner's list = %d %s, want only this canvas's connection", rec.Code, rec.Body)
	}
	for path, method := range map[string]string{connectionItem: http.MethodGet, connectionReserve: http.MethodPost} {
		if rec := f.owner.do(t, f.s, method, path, ""); rec.Code != 200 || rec.Header().Get(relayedHeader) == "" {
			t.Errorf("owner %s %s = %d %s", method, path, rec.Code, rec.Body)
		}
	}

	with := func(c storageCaller, name string, change func(*storageCaller)) storageCaller {
		c.name = name
		change(&c)
		return c
	}
	for _, c := range []struct {
		caller storageCaller
		status int
		code   string
	}{
		{f.anon, 401, "login_required"},
		{f.link, 401, "login_required"},
		{f.forged, 401, "login_required"},
		{f.stranger, 404, "not_found"},
		{f.strangerWithLink, 403, "owner_only"},
		{f.grantee, 403, "owner_only"},
		{f.groupMember, 403, "owner_only"},
		{f.admin, 403, "session_required"},
		{f.ownerToken, 403, "session_required"},
		{f.granteeToken, 403, "session_required"},
		{f.ownerActor, 403, "session_required"},
		{f.granteeActor, 403, "session_required"},
		{f.foreignActor, 403, ""}, // the gate's: that actor has no account
		{storageCaller{name: "bare attestor", bearer: testAttestorToken}, 403, ""},
		// A bearer beside the owner's cookie is the credential.
		{f.ownerCookieBobToken, 403, "session_required"},
		{f.ownerCookieAdmin, 403, "session_required"},
		// The owner's session, but not from one of the hub's own pages.
		{with(f.owner, "owner, cross-site", func(c *storageCaller) { c.site = "cross-site" }), 403, "cross_origin"},
		{with(f.owner, "owner, same-site", func(c *storageCaller) { c.site = "same-site" }), 403, "cross_origin"},
		{with(f.owner, "owner, typed URL", func(c *storageCaller) { c.site = "none" }), 403, "cross_origin"},
		{with(f.owner, "owner, no origin at all", func(c *storageCaller) { c.site = "-" }), 403, "cross_origin"},
		{with(f.owner, "owner, opaque origin", func(c *storageCaller) {
			c.site, c.headers = "-", map[string]string{"Origin": "null"}
		}), 403, "cross_origin"},
	} {
		t.Run(c.caller.name, func(t *testing.T) {
			f.refuse(t, c.caller, http.MethodGet, connectionList, "", c.status, c.code)
			f.refuse(t, c.caller, http.MethodGet, connectionItem, "", c.status, c.code)
			f.refuse(t, c.caller, http.MethodPost, connectionReserve, "{}", c.status, c.code)
		})
	}
}

// TestConnectionsHandlerDecidesAlone: a request the gate didn't recognise as a
// connection's still meets every check. Calling the handler with no gate in
// front is the worst case of that.
func TestConnectionsHandlerDecidesAlone(t *testing.T) {
	f := newConnectionFixture(t)
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, connectionItem, nil)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	f.s.handleConnections(rec, r)
	if rec.Code != 401 || f.forwarded.Load() != 0 {
		t.Errorf("ungated anonymous request = %d, forwarded %d", rec.Code, f.forwarded.Load())
	}
}

// TestConnectionsFollowTheOwner: a connection belongs to one account's canvas,
// checked on every request, so neither a new owner nor a new canvas under the
// id gets it.
func TestConnectionsFollowTheOwner(t *testing.T) {
	works := func(t *testing.T, f *connectionFixture) {
		t.Helper()
		if rec := f.owner.do(t, f.s, http.MethodGet, connectionItem, ""); rec.Code != 200 {
			t.Fatalf("owner = %d %s, want 200", rec.Code, rec.Body)
		}
	}
	// bob now owns notes; the file still says alice.
	bobGetsNothing := func(t *testing.T, f *connectionFixture) {
		t.Helper()
		if rec := f.grantee.do(t, f.s, http.MethodGet, connectionList, ""); strings.TrimSpace(rec.Body.String()) != `{"connections":[]}` {
			t.Errorf("new owner's list = %d %s, want none", rec.Code, rec.Body)
		}
		f.refuse(t, f.grantee, http.MethodGet, connectionItem, "", 404, "connection_not_found")
	}

	t.Run("transferred", func(t *testing.T) {
		f := newConnectionFixture(t)
		works(t, f)
		mustStatus(t, "transfer", f.admin.do(t, f.s, http.MethodPost, "/api/canvases/notes/transfer", transferTo("bob@example.com")), 200)
		bobGetsNothing(t, f)
		if rec := f.owner.do(t, f.s, http.MethodGet, connectionItem, ""); rec.Code != 404 && rec.Code != 403 {
			t.Errorf("previous owner = %d %s, want refused", rec.Code, rec.Body)
		}
	})
	t.Run("deleted and recreated by someone else", func(t *testing.T) {
		f := newConnectionFixture(t)
		works(t, f)
		mustStatus(t, "delete", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/notes", ""), 204)
		f.refuse(t, f.owner, http.MethodGet, connectionItem, "", 404, "not_found")
		ownedCanvas(t, f.s, "notes", "bob@example.com")
		bobGetsNothing(t, f)
		f.refuse(t, f.owner, http.MethodGet, connectionItem, "", 404, "not_found")
	})
	t.Run("owned by the admin token", func(t *testing.T) {
		f := newConnectionFixture(t)
		mustStatus(t, "delete", f.owner.do(t, f.s, http.MethodDelete, "/api/canvases/notes", ""), 204)
		ownedCanvas(t, f.s, "notes", "admin")
		f.refuse(t, f.admin, http.MethodGet, connectionItem, "", 403, "session_required")
		f.refuse(t, f.owner, http.MethodGet, connectionItem, "", 404, "not_found")
	})
	t.Run("another account reports the owner's address", func(t *testing.T) {
		f := newConnectionFixture(t)
		mallory := storageCaller{name: "mallory", cookie: hubLogin(t, f.s, f.idp, "sub-mallory", "alice@example.com", false, nil)}
		ownedCanvasRef(t, f.s, "hers", canvas.Ref{Subject: "sub-mallory", Address: "alice@example.com"})
		f.s.connections = loadConnections(t, map[string]any{
			"canvas": "hers", "owner": "alice@example.com", "name": "parts", "base_url": "http://parts.example.com",
			"token_env": "CONNECTION_TOKEN", "allow": []any{map[string]any{"method": "GET", "path": "/v1"}},
		})
		f.refuse(t, mallory, http.MethodGet, "/api/canvases/hers/connections/parts/v1", "", 404, "connection_not_found")
	})
	t.Run("disabled account", func(t *testing.T) {
		f := newConnectionFixture(t)
		setDisabled(t, f.s, "sub-alice", true)
		f.refuse(t, f.owner, http.MethodGet, connectionItem, "", 403, "")
	})
	t.Run("files gone, record left", func(t *testing.T) {
		f := newConnectionFixture(t)
		if err := os.RemoveAll(canvas.Dir(f.s.canvasesDir, "notes")); err != nil {
			t.Fatal(err)
		}
		f.refuse(t, f.owner, http.MethodGet, connectionItem, "", 404, "not_found")
	})
	t.Run("unreadable metadata", func(t *testing.T) {
		f := newConnectionFixture(t)
		if err := os.WriteFile(filepath.Join(f.s.metaDir, "notes.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.refuse(t, f.owner, http.MethodGet, connectionItem, "", 503, "unavailable")
	})
}

// TestConnectionsChangeOfOwnerWhileSending: the canvas changes hands between
// the first check and the end of the request body; nothing is forwarded.
func TestConnectionsChangeOfOwnerWhileSending(t *testing.T) {
	f := newConnectionFixture(t)
	body := readerFunc(func(p []byte) (int, error) {
		if rec := f.admin.do(t, f.s, http.MethodPost, "/api/canvases/notes/transfer", transferTo("bob@example.com")); rec.Code != 200 {
			t.Errorf("transfer = %d %s", rec.Code, rec.Body)
		}
		return copy(p, "{}"), io.EOF
	})
	r := httptest.NewRequest(http.MethodPost, connectionReserve, body)
	r.AddCookie(f.owner.cookie)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	f.s.routes().ServeHTTP(rec, r)
	if rec.Code != 404 || f.forwarded.Load() != 0 {
		t.Errorf("request = %d %s, forwarded %d; want 404 and nothing forwarded", rec.Code, rec.Body, f.forwarded.Load())
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// TestConnectionsOffWhileAnotherPersonCanEdit: an Editor's script would run in
// the owner's page and use the owner's connections.
func TestConnectionsOffWhileAnotherPersonCanEdit(t *testing.T) {
	f := newConnectionFixture(t)
	if err := canvas.AddGrant(f.s.metaDir, "notes", canvas.Grant{Kind: canvas.GrantUser, Target: "carol@example.com", Role: canvas.RoleEditor}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{connectionList, connectionItem} {
		f.refuse(t, f.owner, http.MethodGet, p, "", 403, "shared_editing")
		f.refuse(t, f.stranger, http.MethodGet, p, "", 403, "owner_only") // carol, now an editor
	}
}

// TestConnectionsPerCanvas: one canvas can't use another's connection, even
// when the same person owns both, and can't tell it from one that isn't there.
func TestConnectionsPerCanvas(t *testing.T) {
	f := newConnectionFixture(t)
	theirs := f.refuse(t, f.owner, http.MethodGet, "/api/canvases/notes/connections/tools/v1/items/1", "", 404, "connection_not_found")
	absent := f.refuse(t, f.owner, http.MethodGet, "/api/canvases/notes/connections/nothing/v1/items/1", "", 404, "connection_not_found")
	if theirs.Body.String() != absent.Body.String() {
		t.Errorf("another canvas's connection answers %s, a missing one %s", theirs.Body, absent.Body)
	}
}

// TestConnectionsRefusePaths sends encoding tricks through the whole hub, over
// a real connection: every one is refused by the hub itself, never redirected
// or forwarded.
func TestConnectionsRefusePaths(t *testing.T) {
	f := newConnectionFixture(t)
	srv := httptest.NewServer(f.s.routes())
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, p := range []string{
		"/v1/items/.", "/v1/items/..", "/v1/items/%2e%2e", "/v1/items/%2E", "/v1/items/x/../1", "/v1//items/1", "//v1/items/1",
		"/v1/items/1/", "/v1/items/", "/v1/items/a%2Fb", "/v1/items/a%2fb", "/v1/items/a%5Cb", `/v1/items/a\b`, "/v1/items/%00",
		"/v1/items/%0d%0aX-Evil:1", "/v1/items/a%20b", "/v1/items/%41", "/v1/items/a%252Fb", "/v1/items/a;b", "/v1/items/a:b",
		"/v1/items/%C0%AE%C0%AE", "/v1/items/é", "/../../../../api/accounts", "/%2e%2e/%2e%2e/data/shared", "/", "",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			req, err := http.NewRequest(method, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.URL.Opaque = "//" + req.URL.Host + connectionList + "/parts" + p // sent as written
			req.AddCookie(f.owner.cookie)
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s %q: %v", method, p, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != 400 || !strings.Contains(string(body), `"invalid_path"`) {
				t.Errorf("%s %q = %d %s, want 400 invalid_path", method, p, resp.StatusCode, body)
			}
		}
	}
	// An id spelled with an encoded slash is not a connection request to the
	// gate, and still isn't one to the handler.
	rec := f.owner.do(t, f.s, http.MethodGet, "/api/canvases/x%2Fnotes/connections/parts/v1/items/1", "")
	if rec.Code != 400 && rec.Code != 404 {
		t.Errorf("encoded id = %d %s", rec.Code, rec.Body)
	}
	if n := f.forwarded.Load(); n != 0 {
		t.Errorf("%d requests reached the service", n)
	}
}

func TestConnectionsRefuseRequests(t *testing.T) {
	f := newConnectionFixture(t)
	for _, c := range []struct {
		name, method, path, body string
		status                   int
		code                     string
	}{
		{"path not allowed", "GET", connectionList + "/parts/v1/other", "", 403, "request_not_allowed"},
		{"method not allowed there", "GET", connectionReserve, "", 403, "request_not_allowed"},
		{"HEAD", "HEAD", connectionItem, "", 405, "invalid_method"},
		{"PUT", "PUT", connectionItem, "", 405, ""}, // the mux's
		{"DELETE", "DELETE", connectionItem, "", 405, ""},
		{"POST to the list", "POST", connectionList, "", 405, "invalid_method"},
		{"name only", "GET", connectionList + "/parts", "", 400, "invalid_path"},
		{"repeated query key", "GET", connectionItem + "?a=1&a=2", "", 400, "invalid_query"},
		{"semicolon query", "GET", connectionItem + "?a=1;b=2", "", 400, "invalid_query"},
		{"broken query escape", "GET", connectionItem + "?a=%zz", "", 400, "invalid_query"},
		{"newline in query", "GET", connectionItem + "?a=%0d%0aX:1", "", 400, "invalid_query"},
		{"bad UTF-8 in query", "GET", connectionItem + "?a=%ff", "", 400, "invalid_query"},
		{"no query name", "GET", connectionItem + "?=1", "", 400, "invalid_query"},
		{"long query", "GET", connectionItem + "?a=" + strings.Repeat("b", maxConnectionQueryBytes), "", 400, "invalid_query"},
		{"many parameters", "GET", connectionItem + "?" + manyParams(maxConnectionQueryParams+1), "", 400, "invalid_query"},
		{"body on GET", "GET", connectionItem, "{}", 400, "invalid_body"},
		{"body not JSON", "POST", connectionReserve, "a=b", 400, "invalid_body"},
		{"two documents", "POST", connectionReserve, "{} {}", 400, "invalid_body"},
		{"body too large", "POST", connectionReserve, `"` + strings.Repeat("a", 99) + `"`, 413, "request_too_large"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f.refuse(t, f.owner, c.method, c.path, c.body, c.status, c.code)
		})
	}
	for name, h := range map[string]string{"unquoted": "abc", "any": "*", "list": `"a", "b"`} {
		caller := f.owner
		caller.name, caller.headers = name+" etag", map[string]string{"If-None-Match": h}
		f.refuse(t, caller, http.MethodGet, connectionItem, "", 400, "invalid_etag")
	}
	caller := f.owner
	caller.name, caller.headers = "etag on POST", map[string]string{"If-None-Match": `"a"`}
	f.refuse(t, caller, http.MethodPost, connectionReserve, "{}", 400, "invalid_etag")
}

func manyParams(n int) string {
	params := make([]string, n)
	for i := range params {
		params[i] = fmt.Sprintf("p%d=1", i)
	}
	return strings.Join(params, "&")
}

// TestConnectionsForwardNothingOfTheViewer: whatever the browser sent, the
// service sees the allowed parts of the request and the connection's token.
func TestConnectionsForwardNothingOfTheViewer(t *testing.T) {
	f := newConnectionFixture(t)
	var got http.Header
	var uri string
	f.serve(func(w http.ResponseWriter, r *http.Request) {
		got, uri = r.Header.Clone(), r.RequestURI
		w.WriteHeader(http.StatusNoContent)
	})
	caller := f.owner
	caller.headers = map[string]string{
		"X-Forwarded-For": "192.0.2.7", "X-Forwarded-User": "alice@example.com", "Referer": "https://hub.test/c/notes/", "X-Custom": "1",
		"User-Agent": "a browser", "Accept-Language": "eo", "If-None-Match": `W/"v1"`, "X-Scrim-Actor-Email": "alice@example.com", "Range": "bytes=0-1",
	}
	mustStatus(t, "request", caller.do(t, f.s, http.MethodGet, connectionItem+"?b=2&a=x%20y", ""), 204)
	if uri != "/v1/items/1?a=x+y&b=2" {
		t.Errorf("forwarded URI = %q", uri)
	}
	want := map[string]string{
		"Authorization": "Bearer " + connectionToken, "User-Agent": "scrim-hub", "If-None-Match": `W/"v1"`,
		"Accept": "application/json, model/gltf-binary, application/octet-stream", "Accept-Encoding": "identity",
	}
	for k, v := range want {
		if got.Get(k) != v {
			t.Errorf("forwarded %s = %q, want %q", k, got.Get(k), v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("forwarded headers = %v, want only %v", got, want)
	}
}

// TestConnectionsRelayOnlyTheContract: the page gets the status, type, ETag,
// Retry-After and body, under the inert headers, and nothing else the service
// set.
func TestConnectionsRelayOnlyTheContract(t *testing.T) {
	f := newConnectionFixture(t)
	model := bytes.Repeat([]byte{0, 1, 2, 255}, 25_000) // max_response_bytes exactly
	f.serve(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "model/gltf-binary; x=y")
		h.Set("Content-Length", "100000")
		h.Set("ETag", `"m1"`)
		h.Set("Retry-After", "3")
		h.Set("Set-Cookie", "scrim_session=evil")
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Content-Security-Policy", "default-src *")
		h.Set("Cache-Control", "public, max-age=9999")
		h.Set("Location", "https://elsewhere.example.com")
		h.Set("X-Service", "internal")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write(model)
	})
	rec := f.owner.do(t, f.s, http.MethodGet, connectionItem, "")
	if rec.Code != 409 || !bytes.Equal(rec.Body.Bytes(), model) {
		t.Fatalf("relayed %d with %d bytes, want 409 with the model's %d", rec.Code, rec.Body.Len(), len(model))
	}
	want := map[string]string{
		"Content-Type": "model/gltf-binary", "Etag": `"m1"`, "Retry-After": "3", "Content-Length": "100000", relayedHeader: "relayed",
		"Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
		"Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'; sandbox",
	}
	for k, v := range want {
		if got := rec.Header().Values(k); len(got) != 1 || got[0] != v {
			t.Errorf("relayed %s = %q, want %q", k, got, v)
		}
	}
	for k := range rec.Header() {
		if _, ok := want[k]; !ok && k != "Referrer-Policy" {
			t.Errorf("relayed an extra header %s: %q", k, rec.Header().Values(k))
		}
	}
}

// TestConnectionsHideUpstreamFailures: an answer that can't be used becomes one
// of the hub's own errors. Neither the page nor the log learns the path, the
// canvas, the token or what the service said.
func TestConnectionsHideUpstreamFailures(t *testing.T) {
	f := newConnectionFixture(t)
	const detail = "upstream-detail"
	reply := func(status int, typ string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", typ)
			w.Header().Set("WWW-Authenticate", detail)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":"`+detail+r.Header.Get("Authorization")+`"}`)
		}
	}
	for _, c := range []struct {
		name    string
		handler http.HandlerFunc
		status  int
		code    string
	}{
		{"401", reply(401, "application/json"), 502, "connection_error"},
		{"403", reply(403, "application/json"), 502, "connection_error"},
		{"redirect", reply(302, "application/json"), 502, "connection_error"},
		{"html", reply(200, "text/html"), 502, "connection_error"},
		{"declared too large", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "100001")
			_, _ = w.Write(make([]byte, 100_001))
		}, 502, "response_too_large"},
		{"slow", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, 504, "connection_timeout"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f.serve(c.handler)
			before := len(f.log.String())
			rec := f.owner.do(t, f.s, http.MethodGet, connectionItem, "")
			if rec.Code != c.status || storageCode(rec) != c.code || rec.Header().Get(relayedHeader) != "" {
				t.Errorf("answer = %d %s, want %d %s from the hub", rec.Code, rec.Body, c.status, c.code)
			}
			line := f.log.String()[before:]
			if !strings.Contains(line, "connections[0]: ") || strings.Contains(line, "withheld") {
				t.Errorf("log = %q, want a line naming the connection by position", line)
			}
			for _, private := range []string{detail, connectionToken, "notes", "parts", "items", "alice", "127.0.0.1"} {
				if strings.Contains(line, private) || strings.Contains(rec.Body.String()+fmt.Sprint(rec.Header()), private) {
					t.Errorf("%q leaked: answer %s, log %q", private, rec.Body, line)
				}
			}
		})
	}
}

// TestConnectionsCutShortAnswers: once the status is sent, a body that breaks
// off or grows past the limit cuts the connection, so the page's read fails
// instead of returning part of an answer.
func TestConnectionsCutShortAnswers(t *testing.T) {
	f := newConnectionFixture(t)
	srv := httptest.NewServer(f.s.routes())
	defer srv.Close()
	for name, h := range map[string]http.HandlerFunc{
		"too large": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.(http.Flusher).Flush()
			_, _ = w.Write(make([]byte, 100_001))
		},
		"broken off": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.(http.Flusher).Flush()
			_, _ = w.Write(make([]byte, 90_000))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f.serve(h)
			req, err := http.NewRequest(http.MethodGet, srv.URL+connectionItem, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.AddCookie(f.owner.cookie)
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return // cut before the headers left the hub's buffer
			}
			defer resp.Body.Close() //nolint:errcheck // test
			if _, err := io.ReadAll(resp.Body); err == nil {
				t.Error("the body read to its end, want an error")
			}
		})
	}
}

// TestConnectionsLimits: the rate limit is per canvas and separate from the
// others, and requests over the in-flight limit are refused, not queued.
func TestConnectionsLimits(t *testing.T) {
	f := newConnectionFixture(t)
	f.s.connectionLimiter = newRateLimiter(2, 0.5, storageLimiterKeys)
	mustStatus(t, "first", f.owner.do(t, f.s, http.MethodGet, connectionItem, ""), 200)
	mustStatus(t, "second", f.owner.do(t, f.s, http.MethodGet, connectionItem, ""), 200)
	if rec := f.refuse(t, f.owner, http.MethodGet, connectionItem, "", 429, "rate_limited"); rec.Header().Get("Retry-After") == "" {
		t.Error("rate_limited carries no Retry-After")
	}
	mustStatus(t, "another canvas", f.owner.do(t, f.s, http.MethodGet, "/api/canvases/other/connections/tools/v1/items/1", ""), 200)
	mustStatus(t, "storage", f.owner.do(t, f.s, http.MethodGet, "/api/canvases/notes/data/shared", ""), 200)

	f.s.connectionLimiter = newRateLimiter(1e9, 1e9, storageLimiterKeys)
	release := make(chan struct{})
	f.serve(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(http.StatusNoContent)
	})
	before := f.forwarded.Load()
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() { f.owner.do(t, f.s, http.MethodGet, connectionItem, "") })
	}
	for deadline := time.Now().Add(5 * time.Second); f.forwarded.Load()-before < 16 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if rec := f.refuse(t, f.owner, http.MethodGet, connectionItem, "", 429, "busy"); rec.Header().Get("Retry-After") != "1" {
		t.Error("busy carries no Retry-After")
	}
	close(release)
	wg.Wait()
}

// TestNewHubConnections: connections need accounts and a token of their own,
// and without any the hub is what it was: no route, no bridge, no page API.
func TestNewHubConnections(t *testing.T) {
	set := loadConnections(t, map[string]any{
		"canvas": "notes", "owner": "alice@example.com", "name": "parts", "base_url": "http://parts.example.com",
		"token_env": "CONNECTION_TOKEN", "allow": []any{map[string]any{"method": "GET", "path": "/v1"}},
	})
	cfg := func() config.Config {
		return config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
	}
	if _, err := NewHub(cfg(), HubOptions{PushToken: "push", AllowCIDRs: []string{"0.0.0.0/0"}, Connections: set}); err != errConnectionsNeedAccounts {
		t.Errorf("Open hub with connections = %v, want a refusal to start", err)
	}
	f := newStorageFixture(t)
	oidcCfg := oidc.Config{
		IssuerURL: f.idp.Issuer(), ClientID: f.idp.ClientID(), ClientSecret: f.idp.ClientSecret(),
		RedirectURL: "https://hub.test/auth/callback", SessionSecret: oidcTestSecret,
	}
	for name, opts := range map[string]HubOptions{
		"push":     {PushToken: connectionToken},
		"attestor": {PushToken: "push", AttestorToken: connectionToken},
	} {
		opts.OIDC, opts.Connections = &oidcCfg, set
		if _, err := NewHub(cfg(), opts); err != errConnectionTokenNotDistinct {
			t.Errorf("connection token equal to the %s token = %v, want a refusal to start", name, err)
		}
	}
	s, err := NewHub(cfg(), HubOptions{PushToken: "push", OIDC: &oidcCfg, Connections: set})
	if err != nil || !s.connections.Any() {
		t.Errorf("Accounts hub with connections = %v, want it to start with them", err)
	}

	mustStatus(t, "no connections: list", f.owner.do(t, f.s, http.MethodGet, connectionList, ""), 404)
	mustStatus(t, "no connections: request", f.owner.do(t, f.s, http.MethodGet, connectionItem, ""), 404)
	if shell := f.owner.do(t, f.s, http.MethodGet, "/c/notes/", "").Body.String(); strings.Contains(shell, "connections") {
		t.Error("the shell of a hub without connections mentions them")
	}
}

// TestConnectionsBridgeMarkup: with connections configured, the shell carries
// the bridge for its own canvas and the frame the client with the same nonce.
func TestConnectionsBridgeMarkup(t *testing.T) {
	f := newConnectionFixture(t)
	shell := f.owner.do(t, f.s, http.MethodGet, "/c/notes/", "").Body.String()
	if !strings.Contains(shell, `data-connections-url="/api/canvases/notes/connections"`) {
		t.Error("the shell has no connections URL for its canvas")
	}
	_, rest, _ := strings.Cut(shell, `data-storage-bridge="`)
	nonce, _, _ := strings.Cut(rest, `"`)
	frame := storageCaller{name: "frame"}.do(t, f.s, http.MethodGet, iframeSrc(t, shell), "").Body.String()
	if nonce == "" || strings.Count(frame, `var BRIDGE = "`+nonce+`"`) != 2 || strings.Contains(frame, "__SCRIM_BRIDGE_NONCE__") {
		t.Error("the frame's two clients don't both carry the shell's nonce")
	}
	// Each client in a script element of its own.
	if !strings.Contains(frame, "</script>\n<script>\n"+frameConnectionsScript[:200]) || strings.Contains(frame, connectionToken) {
		t.Error("the frame has no connections client, or has the token")
	}
}
