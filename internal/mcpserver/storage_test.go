package mcpserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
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
	issuer   string // the hub's OIDC issuer; empty on an Open hub
	cfg      config.Config
	hits     atomic.Int32
}

// seed puts canvas id, owned by owner, straight onto the hub's disk -- for a
// test whose actor cannot create through the hub (on an Accounts hub the push
// token creates nothing, even for an actor).
func (h *storageHub) seed(t *testing.T, id, owner string) {
	t.Helper()
	dir, err := canvas.Create(h.cfg.CanvasesDir(), h.cfg.MetaDir(), id, "", "", "", canvas.Ref{Address: owner})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>"+id+"</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// startStorageHub runs it as an Accounts hub (OIDC) when withOIDC -- the mode
// the attestor plane is deployed in -- else as an Open hub.
func startStorageHub(t *testing.T, withOIDC bool) *storageHub {
	t.Helper()
	if !withOIDC {
		return startHub(t, "", "", "", nil)
	}
	idp := oidctest.New(t)
	return startHub(t, idp.Issuer(), idp.ClientID(), idp.ClientSecret(), nil)
}

// startAccountsHub runs an Accounts hub whose OIDC issuer is issuer -- so an
// actor whose token that issuer minted is taken for an account (#208) -- with
// each sub in accounts (sub -> verified email) already signed in once, as an
// Accounts hub requires of an actor.
func startAccountsHub(t *testing.T, issuer string, accounts map[string]string) *storageHub {
	t.Helper()
	return startHub(t, issuer, "scrim-hub", "scrim-hub-secret", accounts)
}

func startHub(t *testing.T, issuer, clientID, clientSecret string, accounts map[string]string) *storageHub {
	t.Helper()
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0, IdleTimeout: time.Hour, NoAuth: true}
	h := &storageHub{push: "storage-push-token", attestor: "storage-attestor-token", issuer: issuer, cfg: cfg}
	opts := scrimserver.HubOptions{PushToken: h.push, AttestorToken: h.attestor}
	if issuer != "" {
		opts.OIDC = &oidc.Config{
			IssuerURL:     issuer,
			ClientID:      clientID,
			ClientSecret:  clientSecret,
			RedirectURL:   "https://hub.test/auth/callback",
			SessionSecret: []byte("mcp-storage-test-session-secret-x"),
		}
	}
	if len(accounts) > 0 {
		// The hub loads its account store from the meta dir at start, as it
		// would after these people signed in before a restart.
		if err := os.MkdirAll(cfg.MetaDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		store := account.New(cfg.MetaDir())
		for sub, email := range accounts {
			if _, _, err := store.Upsert(account.Profile{Subject: sub, Email: email, EmailVerified: true}); err != nil {
				t.Fatalf("Upsert(%s): %v", sub, err)
			}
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

	t.Run("legacy hub cannot silently accept a guarded write", func(t *testing.T) {
		wantToolError(t, callToolRaw(t, session, "set_canvas_data", map[string]any{"id": "c1", "key": "k", "value": "2", "create_only": true}))
		wantToolError(t, callToolRaw(t, session, "delete_canvas_data", map[string]any{"id": "c1", "key": "k", "expected_version": "stale"}))
		for _, request := range taken() {
			if !strings.HasPrefix(request, "GET ") {
				t.Fatalf("unguarded mutation reached old hub: %s", request)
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
	if k0["key"] != "prefs" || k0["size"] != json.Number(strconv.Itoa(len("prefs")+len(canonical))) {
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

func TestCanvasDataListAtQuota(t *testing.T) {
	keys := make([]canvasdata.KeyInfo, canvasdata.MaxSharedRecords)
	for i := range keys {
		key := strings.Repeat("k", canvasdata.MaxKeyLen-5) + strconv.Itoa(10_000+i)
		keys[i] = canvasdata.KeyInfo{Key: key, Size: len(key) + 1}
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/canvases/board/data/shared" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(listCanvasDataOutput{ID: "board", Keys: keys})
	}))
	t.Cleanup(hub.Close)
	session := connectInMemory(t, NewServer(config.Config{Dir: t.TempDir()}, "test", &HubTarget{BaseURL: hub.URL, Token: "push"}))
	_, result := callTool(t, session, "list_canvas_data", map[string]any{"id": "board"})
	got, _ := result["keys"].([]any)
	if len(got) != len(keys) {
		t.Fatalf("listed %d keys, want %d", len(got), len(keys))
	}
	if last, _ := got[len(got)-1].(map[string]any); last["key"] != keys[len(keys)-1].Key {
		t.Fatal("last key differs from the hub's response")
	}
}

// TestCanvasDataCaps checks the tools hold to the hub's caps and value rules,
// surfacing its error codes: a value over 64 KiB and a bad key fail before a
// request is sent; the hub rejects a value that is not strict JSON.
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

	t.Run("shared data can grow beyond the old quota", func(t *testing.T) {
		chunk := `"` + strings.Repeat("y", 60000) + `"`
		for i := range 9 {
			callTool(t, session, "set_canvas_data", map[string]any{"id": "caps", "key": "chunk" + strconv.Itoa(i), "value": chunk})
		}
		got, _ := callTool(t, session, "get_canvas_data", map[string]any{"id": "caps", "key": "chunk8"})
		if got != chunk {
			t.Fatalf("ninth value: got %d bytes, want the stored %d-byte value", len(got), len(chunk))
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
	idp := oidctest.New(t)
	h := startAccountsHub(t, idp.Issuer(), map[string]string{"sub-alice": "alice@example.com", "sub-bob": "bob@example.com"})
	b := newHubBackend(h.url, "", h.attestor)
	b.attestor = true
	s := &server{backend: b, data: b}
	// OAuth-plane actors from the hub's own issuer: the only forwarded actor
	// an Accounts hub takes for an account (#208).
	alice := ctxWithActor(context.Background(), actor{ID: "sub-alice", Email: "alice@example.com", ClientID: "test-client", Issuer: h.issuer})
	bob := ctxWithActor(context.Background(), actor{ID: "sub-bob", Email: "bob@example.com", ClientID: "test-client", Issuer: h.issuer})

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
	res, _, _ = s.handleDeleteCanvasData(bob, nil, deleteCanvasDataInput{ID: "alices", Key: "score"})
	wantToolError(t, res, "403")
	// Nor read it: alice has shared the canvas with nobody, so to bob it does
	// not exist.
	res, _, _ = s.handleGetCanvasData(bob, nil, canvasDataKeyInput{ID: "alices", Key: "score"})
	wantToolError(t, res, "404")

	if res, _, _ := s.handleDeleteCanvasData(alice, nil, deleteCanvasDataInput{ID: "alices", Key: "score"}); res.IsError {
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

// TestCanvasDataActsForTheOAuthCaller is the end-to-end proof that every
// storage tool acts for the verified caller, not for the hub credential this
// server holds: over the real streamable-HTTP stack with OAuth and an Accounts
// hub whose issuer is the OAuth server's (so each caller is an account, #208),
// alice's canvas is closed to bob -- holding scrim:write -- on every tool.
//
// Against a push-token HubTarget (which alone would be the admin) every one of
// bob's calls is refused before it is sent (#215): a call that went out without
// its actor would run as the admin, and succeed.
func TestCanvasDataActsForTheOAuthCaller(t *testing.T) {
	as := newFakeAS(t)
	h := startAccountsHub(t, as.server.URL, map[string]string{"alice": "alice@example.com", "bob": "bob@example.com"})
	v := newTestValidator(t, as, "https://scrim-mcp.example")
	connectVia := func(target *HubTarget) func(sub string) *mcp.ClientSession {
		ts := httptest.NewServer(newHTTPHandler(config.Config{Dir: t.TempDir()}, "test", target, v))
		t.Cleanup(ts.Close)
		return func(sub string) *mcp.ClientSession {
			tok := as.mint(t, mintOpts{aud: testAudience, sub: sub, scope: scopeRead + " " + scopeWrite,
				extra: map[string]any{"email": sub + "@example.com", "azp": "test-client"}})
			transport := &mcp.StreamableClientTransport{
				Endpoint:             ts.URL + mcpPath,
				HTTPClient:           &http.Client{Transport: bearerRoundTripper{base: http.DefaultTransport, bearer: tok}},
				DisableStandaloneSSE: true,
			}
			session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).Connect(context.Background(), transport, nil)
			if err != nil {
				t.Fatalf("connect as %s: %v", sub, err)
			}
			t.Cleanup(func() { _ = session.Close() })
			return session
		}
	}
	connect := connectVia(&HubTarget{BaseURL: h.url, Token: h.attestor, Attestor: true})
	alice, bob := connect("alice"), connect("bob")

	h.seed(t, "alices", "alice@example.com")
	callTool(t, alice, "set_canvas_data", map[string]any{"id": "alices", "key": "score", "value": `42`})
	if text, _ := callTool(t, alice, "get_canvas_data", map[string]any{"id": "alices", "key": "score"}); text != "42" {
		t.Fatalf("alice's get = %q, want 42", text)
	}

	wantToolError(t, callToolRaw(t, bob, "set_canvas_data", map[string]any{"id": "alices", "key": "score", "value": `0`}), "403")
	wantToolError(t, callToolRaw(t, bob, "delete_canvas_data", map[string]any{"id": "alices", "key": "score"}), "403")
	wantToolError(t, callToolRaw(t, bob, "get_canvas_data", map[string]any{"id": "alices", "key": "score"}), "404")
	wantToolError(t, callToolRaw(t, bob, "list_canvas_data", map[string]any{"id": "alices"}), "404")

	bobOnPush := connectVia(&HubTarget{BaseURL: h.url, Token: h.push})("bob")
	wantToolError(t, callToolRaw(t, bobOnPush, "set_canvas_data", map[string]any{"id": "alices", "key": "score", "value": `0`}), "--hub-attestor-file")
	wantToolError(t, callToolRaw(t, bobOnPush, "delete_canvas_data", map[string]any{"id": "alices", "key": "score"}), "--hub-attestor-file")
	wantToolError(t, callToolRaw(t, bobOnPush, "get_canvas_data", map[string]any{"id": "alices", "key": "score"}), "--hub-attestor-file")
	wantToolError(t, callToolRaw(t, bobOnPush, "list_canvas_data", map[string]any{"id": "alices"}), "--hub-attestor-file")

	// Bob's refused writes changed nothing.
	if text, _ := callTool(t, alice, "get_canvas_data", map[string]any{"id": "alices", "key": "score"}); text != "42" {
		t.Errorf("after bob's refused writes, alice's get = %q, want 42", text)
	}
}

// TestCanvasDataErrorsLeakNothing: no storage error carries the value, the hub
// URL, the canvas id or the key -- not a refusal whose body is not the hub's
// {error, code} JSON (a proxy echoing the request), not a refused redirect
// (whose Location the hub controls), not a dead connection.
func TestCanvasDataErrorsLeakNothing(t *testing.T) {
	const (
		id    = "leakcanvas"
		key   = "leak-key"
		value = `{"secret":"hunter2-value"}`
	)
	var mode atomic.Value
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load().(string) {
		case "echo":
			// A misbehaving proxy: refuses, echoing the request back.
			body := make([]byte, 1024)
			n, _ := r.Body.Read(body)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(r.URL.String() + " " + string(body[:n])))
		case "json-no-code":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"` + key + `"}`))
		case "redirect":
			http.Redirect(w, r, "https://elsewhere.example/"+id+"/"+key+"?v=hunter2-value", http.StatusFound)
		case "oversize":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":"` + strings.Repeat("p", maxFileBytes) + `"}`))
		case "oversize-list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"keys":[],"pad":"` + strings.Repeat("p", maxSharedListBytes) + `"}`))
		case "oversize-error":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(strings.Repeat("<html>", maxFileBytes/6+1)))
		}
	}))
	b := newHubBackend(hub.URL, "", "tok")
	ctx := context.Background()
	hostport := strings.TrimPrefix(hub.URL, "http://")
	forbidden := []string{"hunter2", id, key, hostport, "elsewhere.example"}
	check := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil {
			t.Fatal("want an error")
		}
		for _, f := range forbidden {
			if strings.Contains(err.Error(), f) {
				t.Errorf("error %q leaks %q", err, f)
			}
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}

	t.Run("a non-hub error body is reported by status only", func(t *testing.T) {
		mode.Store("echo")
		check(t, b.SetData(ctx, id, key, []byte(value)), "502")
		mode.Store("json-no-code")
		err := b.SetData(ctx, id, key, []byte(value))
		check(t, err, "403")
		if !strings.Contains(err.Error(), "write") {
			t.Errorf("a refused write %q does not say it needed write access", err)
		}
		// A refused read is described as a read.
		_, err = b.GetData(ctx, id, key)
		check(t, err, "403")
		if strings.Contains(err.Error(), "write") {
			t.Errorf("a refused read %q talks about write access", err)
		}
	})
	t.Run("a refused redirect", func(t *testing.T) {
		mode.Store("redirect")
		_, err := b.GetData(ctx, id, key)
		check(t, err, "refusing to follow")
		// doJSON shares the rule.
		_, err = b.ListFiles(ctx, id)
		check(t, err, "refusing to follow")
	})
	t.Run("an oversize response is refused, not truncated", func(t *testing.T) {
		mode.Store("oversize")
		_, err := b.GetData(ctx, id, key)
		check(t, err, "limit")
		_, err = b.ListFiles(ctx, id)
		check(t, err, "limit")
		mode.Store("oversize-list")
		_, err = b.ListData(ctx, id)
		check(t, err, "limit")
		// The larger listing allowance applies only to successful responses.
		mode.Store("oversize-error")
		_, err = b.ListData(ctx, id)
		check(t, err, "502 with a body over")
		_, err = b.ListFiles(ctx, id)
		check(t, err, "502")
	})
	t.Run("a dead connection", func(t *testing.T) {
		hub.Close()
		check(t, b.SetData(ctx, id, key, []byte(value)), "calling hub")
		_, err := b.ListFiles(ctx, id)
		check(t, err, "calling hub")
	})
}

// TestCanvasDataHubRawValueCap pins the hub side of SetData's local cap: the
// PUT route refuses a RAW body over MaxValueBytes even when its canonical form
// would fit, so refusing it locally is parity, not a stricter rule.
func TestCanvasDataHubRawValueCap(t *testing.T) {
	h := startStorageHub(t, false)
	admin := newHubBackend(h.url, "", h.push)
	if _, err := admin.Add(context.Background(), "rawcap", "", "", ""); err != nil {
		t.Fatal(err)
	}
	padded := "1" + strings.Repeat(" ", canvasdata.MaxValueBytes) // canonical form: "1"
	req, err := http.NewRequest(http.MethodPut, h.url+"/api/canvases/rawcap/data/shared/k", strings.NewReader(padded))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+h.push)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("hub status for a padded %d-byte body = %d, want 413", len(padded), resp.StatusCode)
	}
	err = admin.SetData(context.Background(), "rawcap", "k", []byte(padded))
	if err == nil || !strings.Contains(err.Error(), "value_too_large") {
		t.Fatalf("SetData = %v, want the same value_too_large refusal", err)
	}
}

// TestTransportErrorsNameNoAddress covers the transport failures that carry
// the hub's host in their own text -- a TLS hostname mismatch, a failed DNS
// lookup, a timeout -- and checks the cause is still there for errors.As.
func TestTransportErrorsNameNoAddress(t *testing.T) {
	ctx := context.Background()
	noAddr := func(t *testing.T, err error, want string, forbidden ...string) {
		t.Helper()
		if err == nil {
			t.Fatal("want an error")
		}
		for _, f := range forbidden {
			if strings.Contains(err.Error(), f) {
				t.Errorf("error %q leaks %q", err, f)
			}
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}

	t.Run("TLS hostname mismatch", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.NotFoundHandler())
		defer ts.Close()
		// The test certificate covers 127.0.0.1 and example.com, not localhost.
		port := ts.URL[strings.LastIndex(ts.URL, ":")+1:]
		b := newHubBackend("https://localhost:"+port, "", "tok")
		b.http.Transport = ts.Client().Transport
		_, err := b.ListData(ctx, "tlscanvas")
		noAddr(t, err, "TLS verification failed", "localhost", port, "127.0.0.1", "example.com", "tlscanvas")
		var hostErr x509.HostnameError
		var cve *tls.CertificateVerificationError
		if !errors.As(err, &hostErr) && !errors.As(err, &cve) {
			t.Errorf("the TLS cause is gone from %v", err)
		}
	})

	t.Run("DNS lookup failure", func(t *testing.T) {
		// No real lookup: the dialer fails as a resolver would, so the
		// subtest never depends on the runner's network.
		b := newHubBackend("http://scrim-hub-test.invalid:7788", "", "tok")
		b.http.Transport = &http.Transport{DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
			return nil, &net.OpError{Op: "dial", Net: network, Err: &net.DNSError{
				Err: "no such host", Name: strings.Split(addr, ":")[0], Server: "10.9.8.7:53", IsNotFound: true}}
		}}
		_, err := b.ListFiles(ctx, "dnscanvas")
		noAddr(t, err, "lookup failed", "scrim-hub-test.invalid", "dnscanvas", "10.9.8.7")
		var dns *net.DNSError
		if !errors.As(err, &dns) {
			t.Errorf("the *net.DNSError is gone from %v", err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		block := make(chan struct{})
		ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
		defer ts.Close()
		defer close(block)
		b := newHubBackend(ts.URL, "", "tok")
		tctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		_, err := b.GetData(tctx, "slowcanvas", "slow-key")
		noAddr(t, err, "timed out", strings.TrimPrefix(ts.URL, "http://"), "slowcanvas", "slow-key")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("errors.Is(DeadlineExceeded) lost from %v", err)
		}
	})
}

// TestRedactTransportUnknownError: an error of a type redactTransport does not
// know is reported by its type alone, whatever its text, and stays unwrappable.
func TestRedactTransportUnknownError(t *testing.T) {
	cause := errors.New("handshake with scrim-hub.internal:7788 failed for canvas secret-canvas")
	err := transportError(&url.Error{Op: "Get", URL: "http://scrim-hub.internal:7788/api/canvases/secret-canvas", Err: cause})
	if strings.Contains(err.Error(), "scrim-hub") || strings.Contains(err.Error(), "secret-canvas") {
		t.Errorf("error %q leaks the hub or canvas", err)
	}
	if !strings.Contains(err.Error(), "hub request failed") || !errors.Is(err, cause) {
		t.Errorf("error = %q (Is cause: %v), want a type-only message that unwraps to the cause", err, errors.Is(err, cause))
	}
}

// TestRedactTransportEdgeCases: a DNS failure is described by its flags, never
// by its resolver-internal text (which can name the DNS server); an OpError
// with no Err does not panic; a malformed hub base names no canvas id or key.
func TestRedactTransportEdgeCases(t *testing.T) {
	resolver := "dial udp 10.9.8.7:53: i/o timeout"
	for _, tc := range []struct {
		dns  *net.DNSError
		want string
	}{
		{&net.DNSError{Err: "no such host", Name: "hub.example", Server: "10.9.8.7:53", IsNotFound: true}, "no such host"},
		{&net.DNSError{Err: resolver, Name: "hub.example", Server: "10.9.8.7:53", IsTimeout: true}, "lookup timed out"},
		{&net.DNSError{Err: resolver, Name: "hub.example", Server: "10.9.8.7:53"}, "lookup failed"},
	} {
		err := redactTransport(&net.OpError{Op: "dial", Err: tc.dns})
		if strings.Contains(err.Error(), "10.9.8.7") || strings.Contains(err.Error(), "hub.example") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("DNS error -> %q, want %q and no resolver or host", err, tc.want)
		}
	}
	if err := redactTransport(&net.OpError{Op: "dial"}); err.Error() != "dial" {
		t.Errorf("OpError with no Err -> %q, want dial", err)
	}

	b := newHubBackend("http://bad host:77", "", "tok")
	_, err := b.GetData(context.Background(), "idcanvas", "key-x")
	if err == nil || strings.Contains(err.Error(), "idcanvas") || strings.Contains(err.Error(), "key-x") {
		t.Errorf("malformed hub base -> %v, want an error naming no canvas id or key", err)
	}
}

// TestCanvasDataInvalidIDNotEchoed: a malformed canvas id is refused without
// quoting it back, by the tools and by the backend.
func TestCanvasDataInvalidIDNotEchoed(t *testing.T) {
	const bad = "../secret-id"
	session := connectInMemory(t, NewServer(config.Config{Dir: t.TempDir()}, "test", &HubTarget{BaseURL: "http://127.0.0.1:1", Token: "tok"}))
	for _, tool := range dataTools {
		args := map[string]any{"id": bad}
		if tool != "list_canvas_data" {
			args["key"] = "k"
		}
		if tool == "set_canvas_data" {
			args["value"] = `1`
		}
		text := wantToolError(t, callToolRaw(t, session, tool, args), "invalid id")
		if strings.Contains(text, "secret-id") {
			t.Errorf("%s error %q echoes the canvas id", tool, text)
		}
	}
	if _, err := newHubBackend("http://127.0.0.1:1", "", "tok").ListData(context.Background(), bad); err == nil || strings.Contains(err.Error(), "secret-id") {
		t.Errorf("backend error %v, want one that does not echo the canvas id", err)
	}
}
