package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
	scrimserver "github.com/jedwards1230/scrim/internal/server"
)

var dataTools = []string{"list_canvas_data", "get_canvas_data", "set_canvas_data", "delete_canvas_data"}

// storageHub is an in-process hub for the storage tests, with a request
// counter in front so a test can prove a refused call never left the process.
type storageHub struct {
	url      string
	push     string
	attestor string
	hits     atomic.Int32
}

// startStorageHub runs it as an Accounts hub (OIDC) when withOIDC -- the mode
// the attestor plane is deployed in -- else as an Open hub.
func startStorageHub(t *testing.T, withOIDC bool) *storageHub {
	t.Helper()
	h := &storageHub{push: "storage-push-token", attestor: "storage-attestor-token"}
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0, IdleTimeout: time.Hour, NoAuth: true}
	opts := scrimserver.HubOptions{PushToken: h.push, AttestorToken: h.attestor}
	if withOIDC {
		idp := oidctest.New(t)
		opts.OIDC = &oidc.Config{
			IssuerURL:     idp.Issuer(),
			ClientID:      idp.ClientID(),
			ClientSecret:  idp.ClientSecret(),
			RedirectURL:   "https://hub.test/auth/callback",
			SessionSecret: []byte("mcp-storage-test-session-secret-x"),
		}
	}
	s, err := scrimserver.NewHub(cfg, opts)
	if err != nil {
		t.Fatalf("server.NewHub: %v", err)
	}
	inner := s.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.hits.Add(1)
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	h.url = ts.URL
	return h
}

// callToolRaw calls a tool and returns its result, failing only on a protocol
// error -- a tool error comes back as IsError for the caller to inspect.
func callToolRaw(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	return res
}

// wantToolError asserts res is a tool error whose text contains every want.
func wantToolError(t *testing.T, res *mcp.CallToolResult, wants ...string) string {
	t.Helper()
	text := mustText(t, res)
	if !res.IsError {
		t.Fatalf("want a tool error, got success: %q", text)
	}
	for _, w := range wants {
		if !strings.Contains(text, w) {
			t.Errorf("tool error %q does not mention %q", text, w)
		}
	}
	return text
}

// TestCanvasDataToolsHubOnly: the four storage tools exist in hub mode, and
// not in local mode, where there is no store; no input schema has a scope.
func TestCanvasDataToolsHubOnly(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}
	for _, tc := range []struct {
		name string
		hub  *HubTarget
		want bool
	}{
		{"local", nil, false},
		{"hub", &HubTarget{BaseURL: "http://127.0.0.1:7788", Token: "tok"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := connectInMemory(t, NewServer(cfg, "test", tc.hub))
			got := map[string]*mcp.Tool{}
			for tool, err := range session.Tools(context.Background(), nil) {
				if err != nil {
					t.Fatalf("Tools: %v", err)
				}
				got[tool.Name] = tool
			}
			for _, name := range dataTools {
				tool, present := got[name]
				if present != tc.want {
					t.Fatalf("%s present = %v in %s mode, want %v", name, present, tc.name, tc.want)
				}
				if !present {
					continue
				}
				schema, err := json.Marshal(tool.InputSchema)
				if err != nil {
					t.Fatal(err)
				}
				var s struct {
					Properties           map[string]any `json:"properties"`
					AdditionalProperties *bool          `json:"additionalProperties"`
				}
				if err := json.Unmarshal(schema, &s); err != nil {
					t.Fatal(err)
				}
				if _, ok := s.Properties["scope"]; ok {
					t.Errorf("%s takes a scope argument; storage tools must address the shared scope only", name)
				}
				if s.AdditionalProperties == nil || *s.AdditionalProperties {
					t.Errorf("%s accepts unknown arguments (additionalProperties = %v)", name, s.AdditionalProperties)
				}
			}
		})
	}
}

// TestCanvasDataNeverReachesViewerScope is the viewer/purge negative. The
// viewer scope is private to a signed-in browser person, and DELETE
// .../data/viewers -- which the bare admin push token this server may hold is
// allowed to call -- clears every viewer's data. Against a recording hub, every
// request any argument produces must address /data/shared; a crafted key, id or
// scope argument must be refused before any request is sent.
func TestCanvasDataNeverReachesViewerScope(t *testing.T) {
	var mu sync.Mutex
	var reqs []string
	rec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, r.Method+" "+r.URL.EscapedPath())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/data/shared"):
			_, _ = w.Write([]byte(`{"scope":"shared","keys":[]}`))
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"key":"k","value":1}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer rec.Close()
	taken := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := reqs
		reqs = nil
		return out
	}
	session := connectInMemory(t, NewServer(config.Config{Dir: t.TempDir()}, "test", &HubTarget{BaseURL: rec.URL, Token: "admin-push-token"}))
	sharedPath := regexp.MustCompile(`^(GET|PUT|DELETE) /api/canvases/c1/data/shared(/[A-Za-z0-9._:-]+)?$`)

	t.Run("legal arguments only ever address the shared scope", func(t *testing.T) {
		// "viewer" and "viewers" are legal KEYS -- in the shared scope.
		for _, key := range []string{"k", "viewer", "viewers", "a.b:c-d_e"} {
			for _, tool := range dataTools {
				args := map[string]any{"id": "c1"}
				if tool != "list_canvas_data" {
					args["key"] = key
				}
				if tool == "set_canvas_data" {
					args["value"] = `1`
				}
				if res := callToolRaw(t, session, tool, args); res.IsError {
					t.Fatalf("%s key=%q: %s", tool, key, mustText(t, res))
				}
			}
		}
		got := taken()
		if len(got) == 0 {
			t.Fatal("no requests recorded")
		}
		for _, r := range got {
			if !sharedPath.MatchString(r) {
				t.Errorf("request %q is outside /data/shared", r)
			}
			if strings.HasSuffix(r, "/data/viewers") || strings.Contains(r, "/data/viewer/") || strings.HasSuffix(r, "/data/viewer") {
				t.Errorf("request %q reaches the viewer scope or the purge route", r)
			}
		}
	})

	t.Run("crafted keys and ids are refused before any request", func(t *testing.T) {
		badKeys := []string{"", ".", "..", "../viewers", "../../viewers", "/viewers", "viewers/", "a/../../viewers",
			"%2e%2e%2fviewers", "..%2Fviewers", ".hidden", "a b", "k?x=1", "k#f", strings.Repeat("k", canvasdata.MaxKeyLen+1)}
		for _, key := range badKeys {
			for _, tool := range dataTools[1:] {
				args := map[string]any{"id": "c1", "key": key}
				if tool == "set_canvas_data" {
					args["value"] = `1`
				}
				wantToolError(t, callToolRaw(t, session, tool, args))
			}
		}
		for _, id := range []string{"c1/data/viewers", "../c1", "c1%2Fdata%2Fviewers", ""} {
			for _, tool := range dataTools {
				args := map[string]any{"id": id, "key": "k", "value": `1`}
				if tool == "list_canvas_data" {
					delete(args, "key")
					delete(args, "value")
				}
				if tool == "get_canvas_data" || tool == "delete_canvas_data" {
					delete(args, "value")
				}
				wantToolError(t, callToolRaw(t, session, tool, args))
			}
		}
		if got := taken(); len(got) != 0 {
			t.Errorf("crafted arguments sent %d request(s): %v", len(got), got)
		}
	})

	t.Run("a scope argument is refused", func(t *testing.T) {
		for _, scope := range []string{"viewer", "viewers", "shared"} {
			for _, tool := range dataTools {
				args := map[string]any{"id": "c1", "scope": scope}
				if tool != "list_canvas_data" {
					args["key"] = "k"
				}
				if tool == "set_canvas_data" {
					args["value"] = `1`
				}
				wantToolError(t, callToolRaw(t, session, tool, args), "scope")
			}
		}
		if got := taken(); len(got) != 0 {
			t.Errorf("a scope argument sent %d request(s): %v", len(got), got)
		}
	})

	t.Run("the backend itself refuses a crafted key", func(t *testing.T) {
		// Bypassing the handlers' own checks: the backend is the choke point.
		b := newHubBackend(rec.URL, "", "admin-push-token")
		ctx := context.Background()
		for _, key := range []string{"", "..", "../viewers", "/viewers", "x/../../viewers"} {
			if err := b.DeleteData(ctx, "c1", key); err == nil {
				t.Errorf("DeleteData(%q) succeeded", key)
			}
			if _, err := b.GetData(ctx, "c1", key); err == nil {
				t.Errorf("GetData(%q) succeeded", key)
			}
			if err := b.SetData(ctx, "c1", key, []byte(`1`)); err == nil {
				t.Errorf("SetData(%q) succeeded", key)
			}
		}
		if _, err := b.ListData(ctx, "c1/data/viewers"); err == nil {
			t.Error("ListData with a crafted id succeeded")
		}
		if got := taken(); len(got) != 0 {
			t.Errorf("the backend sent %d request(s) for crafted input: %v", len(got), got)
		}
	})
}

// TestCanvasDataRoundTripPushToken drives the four tools over MCP against a
// real hub with the admin push token.
func TestCanvasDataRoundTripPushToken(t *testing.T) {
	h := startStorageHub(t, false)
	session := connectInMemory(t, NewServer(config.Config{Dir: t.TempDir()}, "test", &HubTarget{BaseURL: h.url, Token: h.push}))
	callTool(t, session, "add", map[string]any{"id": "board"})

	text, sc := callTool(t, session, "set_canvas_data", map[string]any{"id": "board", "key": "prefs", "value": `{ "b": [1, 2], "a": "x" }`})
	if sc["key"] != "prefs" || !strings.Contains(text, "prefs") {
		t.Errorf("set result = %q %v", text, sc)
	}
	// Stored canonically: keys sorted, whitespace dropped.
	const canonical = `{"a":"x","b":[1,2]}`
	text, sc = callTool(t, session, "get_canvas_data", map[string]any{"id": "board", "key": "prefs"})
	if text != canonical || sc["value"] != canonical {
		t.Errorf("get = %q / %v, want %s", text, sc["value"], canonical)
	}
	_, sc = callTool(t, session, "list_canvas_data", map[string]any{"id": "board"})
	keys, _ := sc["keys"].([]any)
	if len(keys) != 1 {
		t.Fatalf("list keys = %v, want one", sc["keys"])
	}
	k0, _ := keys[0].(map[string]any)
	if k0["key"] != "prefs" || k0["size"] != float64(len("prefs")+len(canonical)) {
		t.Errorf("list entry = %v", k0)
	}

	callTool(t, session, "delete_canvas_data", map[string]any{"id": "board", "key": "prefs"})
	wantToolError(t, callToolRaw(t, session, "get_canvas_data", map[string]any{"id": "board", "key": "prefs"}), "404", "key_not_found")
	// Deleting a key that isn't stored succeeds, as the HTTP API does.
	callTool(t, session, "delete_canvas_data", map[string]any{"id": "board", "key": "prefs"})
	_, sc = callTool(t, session, "list_canvas_data", map[string]any{"id": "board"})
	if keys, _ := sc["keys"].([]any); keys == nil || len(keys) != 0 {
		t.Errorf("list after delete = %v, want an empty array", sc["keys"])
	}
	// A canvas that does not exist is the hub's 404 not_found.
	wantToolError(t, callToolRaw(t, session, "list_canvas_data", map[string]any{"id": "nope"}), "404", "not_found")
}

// TestCanvasDataCaps checks the tools hold to the hub's caps and value rules,
// surfacing its error codes: a value over 64 KiB and a bad key fail before a
// request is sent; a value that is not strict JSON and a full shared scope are
// the hub's refusals.
func TestCanvasDataCaps(t *testing.T) {
	h := startStorageHub(t, false)
	session := connectInMemory(t, NewServer(config.Config{Dir: t.TempDir()}, "test", &HubTarget{BaseURL: h.url, Token: h.push}))
	callTool(t, session, "add", map[string]any{"id": "caps"})

	t.Run("oversize value never leaves the process", func(t *testing.T) {
		before := h.hits.Load()
		big := `"` + strings.Repeat("x", canvasdata.MaxValueBytes) + `"`
		wantToolError(t, callToolRaw(t, session, "set_canvas_data", map[string]any{"id": "caps", "key": "big", "value": big}), "value_too_large")
		if h.hits.Load() != before {
			t.Error("an oversize value reached the hub")
		}
	})

	t.Run("invalid key never leaves the process", func(t *testing.T) {
		before := h.hits.Load()
		wantToolError(t, callToolRaw(t, session, "set_canvas_data", map[string]any{"id": "caps", "key": "-bad", "value": `1`}), "invalid key")
		wantToolError(t, callToolRaw(t, session, "set_canvas_data", map[string]any{"id": "caps", "key": "k", "value": ""}), "value is required")
		if h.hits.Load() != before {
			t.Error("an invalid call reached the hub")
		}
	})

	t.Run("value must be strict JSON", func(t *testing.T) {
		for _, v := range []string{`hello`, `{"a":1,"a":2}`, `1e400`, `"\ud800"`, `1 2`} {
			text := wantToolError(t, callToolRaw(t, session, "set_canvas_data", map[string]any{"id": "caps", "key": "v", "value": v}), "400", "invalid_value", "quote a string")
			if strings.Contains(text, v) {
				t.Errorf("error %q echoes the value", text)
			}
		}
	})

	t.Run("shared scope byte quota", func(t *testing.T) {
		// Eight ~60 KB values fit in 512 KiB; the ninth does not.
		chunk := `"` + strings.Repeat("y", 60000) + `"`
		var quotaErr string
		for i := 0; i < 9; i++ {
			res := callToolRaw(t, session, "set_canvas_data", map[string]any{"id": "caps", "key": "chunk" + string(rune('0'+i)), "value": chunk})
			if res.IsError {
				if i < 8 {
					t.Fatalf("value %d refused below the quota: %s", i, mustText(t, res))
				}
				quotaErr = mustText(t, res)
			}
		}
		if !strings.Contains(quotaErr, "413") || !strings.Contains(quotaErr, "quota_exceeded") {
			t.Errorf("ninth value: %q, want a 413 quota_exceeded", quotaErr)
		}
	})

	t.Run("rate limit", func(t *testing.T) {
		callTool(t, session, "add", map[string]any{"id": "rate"})
		for i := 0; i < 1000; i++ {
			res := callToolRaw(t, session, "list_canvas_data", map[string]any{"id": "rate"})
			if res.IsError {
				wantToolError(t, res, "429", "rate_limited", "retry after")
				return
			}
		}
		t.Fatal("1000 storage calls were never rate-limited")
	})
}

// TestCanvasDataAttestor: with the hub's attestor credential the tools act
// for the verified actor, so the hub's own rules decide -- the owner reads and
// writes the shared scope, another person may not write it -- and a call with
// no actor is refused before any request is sent.
func TestCanvasDataAttestor(t *testing.T) {
	h := startStorageHub(t, true)
	b := newHubBackend(h.url, "", h.attestor)
	b.attestor = true
	s := &server{backend: b, data: b}
	alice := ctxWithActor(context.Background(), actor{ID: "sub-alice", Email: "alice@example.com"})
	bob := ctxWithActor(context.Background(), actor{ID: "sub-bob", Email: "bob@example.com"})

	if res, _, _ := s.handleAdd(alice, nil, addInput{ID: "alices"}); res.IsError {
		t.Fatalf("add as alice: %s", mustText(t, res))
	}
	if res, _, _ := s.handleSetCanvasData(alice, nil, setCanvasDataInput{ID: "alices", Key: "score", Value: `42`}); res.IsError {
		t.Fatalf("set as the owner: %s", mustText(t, res))
	}
	res, out, _ := s.handleGetCanvasData(alice, nil, canvasDataKeyInput{ID: "alices", Key: "score"})
	if res.IsError || out.Value != "42" {
		t.Fatalf("get as the owner = %v %q: %s", res.IsError, out.Value, mustText(t, res))
	}
	if res, out, _ := s.handleListCanvasData(alice, nil, listCanvasDataInput{ID: "alices"}); res.IsError || len(out.Keys) != 1 {
		t.Fatalf("list as the owner = %v %v", res.IsError, out.Keys)
	}

	// The same value is in the shared scope the admin push token sees.
	admin := newHubBackend(h.url, "", h.push)
	if v, err := admin.GetData(context.Background(), "alices", "score"); err != nil || string(v) != "42" {
		t.Fatalf("admin read of the shared scope = %s, %v", v, err)
	}

	// Another person may not write alice's shared data: the hub's 403.
	res, _, _ = s.handleSetCanvasData(bob, nil, setCanvasDataInput{ID: "alices", Key: "score", Value: `0`})
	wantToolError(t, res, "403")
	res, _, _ = s.handleDeleteCanvasData(bob, nil, canvasDataKeyInput{ID: "alices", Key: "score"})
	wantToolError(t, res, "403")
	// Nor read it: alice has shared the canvas with nobody, so to bob it does
	// not exist.
	res, _, _ = s.handleGetCanvasData(bob, nil, canvasDataKeyInput{ID: "alices", Key: "score"})
	wantToolError(t, res, "404")

	if res, _, _ := s.handleDeleteCanvasData(alice, nil, canvasDataKeyInput{ID: "alices", Key: "score"}); res.IsError {
		t.Fatalf("delete as the owner: %s", mustText(t, res))
	}

	// No actor: refused locally, nothing sent.
	before := h.hits.Load()
	for _, call := range []func() *mcp.CallToolResult{
		func() *mcp.CallToolResult {
			r, _, _ := s.handleListCanvasData(context.Background(), nil, listCanvasDataInput{ID: "alices"})
			return r
		},
		func() *mcp.CallToolResult {
			r, _, _ := s.handleSetCanvasData(context.Background(), nil, setCanvasDataInput{ID: "alices", Key: "k", Value: `1`})
			return r
		},
	} {
		wantToolError(t, call(), "attestor")
	}
	if h.hits.Load() != before {
		t.Error("an actor-less attestor call reached the hub")
	}
}

// TestCanvasDataScopeGate: under OAuth, the read tools need scrim:read and the
// write tools scrim:write.
func TestCanvasDataScopeGate(t *testing.T) {
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")
	token := func(scope string) string {
		return as.mint(t, mintOpts{aud: testAudience, sub: "u-1", scope: scope, extra: map[string]any{"email": "u-1@example.com"}})
	}
	for _, tc := range []struct {
		tool, scope string
		reach       bool
	}{
		{"list_canvas_data", scopeRead, true},
		{"get_canvas_data", scopeRead, true},
		{"set_canvas_data", scopeRead, false},
		{"delete_canvas_data", scopeRead, false},
		{"set_canvas_data", scopeWrite, true},
		{"delete_canvas_data", scopeWrite, true},
		{"get_canvas_data", scopeWrite, true},
	} {
		t.Run(tc.tool+" with "+tc.scope, func(t *testing.T) {
			rec, reached := callMCP(t, v, token(tc.scope), rpcBody(tc.tool))
			if reached != tc.reach {
				t.Fatalf("reached = %v (code %d), want %v", reached, rec.Code, tc.reach)
			}
			if !tc.reach && rec.Code != http.StatusForbidden {
				t.Errorf("code = %d, want 403", rec.Code)
			}
		})
	}
}
