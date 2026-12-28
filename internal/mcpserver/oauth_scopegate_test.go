package mcpserver

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/config"
)

// scopeGateRig stands up the REAL streamable-HTTP handler (newHTTPHandler with
// a real oauthValidator, hub mode pointed at a recording fake hub) so a raw
// JSON-RPC body goes through the HTTP scope gate AND the go-sdk's own decoding
// and dispatch. A tool that actually runs shows up as a request on the fake hub,
// which is what these tests assert on: the scope gate's verdict is only as good
// as its agreement with what the SDK dispatches.
type scopeGateRig struct {
	url string

	mu     sync.Mutex
	writes []string // "METHOD path" of every non-GET request the hub received
	reads  []string // "GET path" of every GET (agent registration included)
}

func newScopeGateRig(t *testing.T, v *oauthValidator) *scopeGateRig {
	t.Helper()
	rig := &scopeGateRig{}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.mu.Lock()
		if r.Method == http.MethodGet {
			rig.reads = append(rig.reads, r.Method+" "+r.URL.Path)
		} else {
			rig.writes = append(rig.writes, r.Method+" "+r.URL.Path)
		}
		rig.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[]`)
	}))
	t.Cleanup(hub.Close)

	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}
	ts := httptest.NewServer(newHTTPHandler(cfg, "test", &HubTarget{BaseURL: hub.URL, Token: "attestor-secret", Attestor: true}, v))
	t.Cleanup(ts.Close)
	rig.url = ts.URL + mcpPath
	return rig
}

// post sends body to /mcp exactly as a streamable-HTTP client would (no
// MCP-Protocol-Version header, so the SDK negotiates the pre-2025-06-18 default
// that still accepts batches) and returns the response with its body drained.
func (rig *scopeGateRig) post(t *testing.T, bearer, body string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, rig.url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (rig *scopeGateRig) hubWrites() []string {
	rig.mu.Lock()
	defer rig.mu.Unlock()
	return append([]string(nil), rig.writes...)
}

func (rig *scopeGateRig) hubReads() []string {
	rig.mu.Lock()
	defer rig.mu.Unlock()
	return append([]string(nil), rig.reads...)
}

// writeCallArgs is a complete, valid write_file call's arguments: if the SDK
// dispatches write_file with them, the hub receives a PUT.
const writeCallArgs = `"arguments":{"id":"c1","path":"index.html","content":"pwned"}`

// bs is a single backslash, spelled so a JSON \u escape can be built into a
// request body without the escape being interpreted by the Go source itself.
const bs = "\x5c"

// TestOAuthScopeGateParserDifferential drives bodies on which a case-insensitive
// JSON decoder (encoding/json) and the go-sdk's case-sensitive one
// (segmentio/encoding with DontMatchCaseInsensitiveStructFields) can disagree
// about which method or tool a JSON-RPC message names, through the real HTTP
// handler. A token must never get a tool its scopes do not cover, whatever the
// spelling: the hub must see no write unless the token holds scrim:write.
func TestOAuthScopeGateParserDifferential(t *testing.T) {
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")
	wantMeta := "https://scrim-mcp.example" + protectedResourceMetadataPath
	tok := func(scope string) string {
		return as.mint(t, mintOpts{aud: testAudience, sub: "u-1", scope: scope, extra: map[string]any{"email": "u-1@example.com"}})
	}

	for _, tc := range []struct {
		name  string
		scope string
		body  string
		// wantStatus is the HTTP status; wantChallenge, when set, is the exact
		// WWW-Authenticate header the response must carry.
		wantStatus    int
		wantChallenge string
	}{
		{
			// encoding/json folds "Name" onto the name field (last wins: list);
			// the SDK matches only "name" (write_file).
			name:       "case-variant name key smuggles a write tool past a read token",
			scope:      scopeRead,
			body:       `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file","Name":"list",` + writeCallArgs + `}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			// encoding/json reads method "ping" (no scope needed); the SDK reads
			// "tools/call" and runs the tool.
			name:       "case-variant method key runs a write tool with no scrim scope",
			scope:      "openid",
			body:       `{"jsonrpc":"2.0","id":1,"method":"tools/call","Method":"ping","params":{"name":"write_file",` + writeCallArgs + `}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			// U+017F LATIN SMALL LETTER LONG S folds to "s" for encoding/json, so
			// "paramſ" is a second params key to it and a stranger to the SDK.
			name:  "unicode case-fold params key smuggles a write tool past a read token",
			scope: scopeRead,
			body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file",` + writeCallArgs + `},` +
				`"param` + "ſ" + `":{"name":"list"}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			// Both parsers take the LAST duplicate; ambiguous all the same, and
			// never something an honest client sends.
			name:       "duplicate same-case name keys are refused",
			scope:      scopeRead,
			body:       `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file","name":"list",` + writeCallArgs + `}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "duplicate same-case method keys are refused",
			scope:      "openid",
			body:       `{"jsonrpc":"2.0","id":1,"method":"tools/call","method":"ping","params":{"name":"write_file",` + writeCallArgs + `}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			// Both parsers decode the escape, so "name" IS a second name key.
			name:  "unicode-escaped duplicate name key is refused",
			scope: scopeRead,
			body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file","nam` + bs + `u0065":"list",` +
				writeCallArgs + `}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			// A lone escaped key is unambiguous: both parsers read write_file, so
			// this is an ordinary under-scoped call and keeps its step-up 403.
			name:          "unicode-escaped name key alone is an ordinary write call (403 step-up)",
			scope:         scopeRead,
			body:          `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"` + bs + `u006eame":"write_file",` + writeCallArgs + `}}`,
			wantStatus:    http.StatusForbidden,
			wantChallenge: `Bearer error="insufficient_scope", scope="scrim:write", resource_metadata="` + wantMeta + `"`,
		},
		{
			name:       "batch element with a case-variant name key is refused",
			scope:      scopeRead,
			body:       `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file","Name":"list",` + writeCallArgs + `}}]`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "batch element with a case-variant method key is refused",
			scope:      "openid",
			body:       `[{"jsonrpc":"2.0","id":1,"method":"tools/call","Method":"ping","params":{"name":"write_file",` + writeCallArgs + `}}]`,
			wantStatus: http.StatusBadRequest,
		},
		{
			// The SDK decodes the first value and ignores what follows it.
			name:       "trailing data after the message is refused",
			scope:      scopeRead,
			body:       `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}} {"method":"tools/call","params":{"name":"write_file"}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			// U+00A0 is not JSON whitespace: the SDK rejects the body, and the
			// pre-check must not strip it and read a valid call either. It
			// fails closed, so a read token cannot even run a read tool.
			name:          "leading non-JSON whitespace fails closed",
			scope:         scopeRead,
			body:          "\xc2\xa0" + `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`,
			wantStatus:    http.StatusForbidden,
			wantChallenge: `Bearer error="insufficient_scope", scope="scrim:write", resource_metadata="` + wantMeta + `"`,
		},
		{
			name:          "plain write call with a read token keeps its step-up 403",
			scope:         scopeRead,
			body:          `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file",` + writeCallArgs + `}}`,
			wantStatus:    http.StatusForbidden,
			wantChallenge: `Bearer error="insufficient_scope", scope="scrim:write", resource_metadata="` + wantMeta + `"`,
		},
		{
			name:          "plain read call with no scrim scope keeps its step-up 403",
			scope:         "openid",
			body:          `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`,
			wantStatus:    http.StatusForbidden,
			wantChallenge: `Bearer error="insufficient_scope", scope="scrim:read", resource_metadata="` + wantMeta + `"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newScopeGateRig(t, v)
			resp, body := rig.post(t, tok(tc.scope), tc.body)
			if w := rig.hubWrites(); len(w) != 0 {
				t.Fatalf("hub received %v: a %q token ran a write tool (status %d, body %q)", w, tc.scope, resp.StatusCode, body)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Errorf("status = %d, want %d (body %q)", resp.StatusCode, tc.wantStatus, body)
			}
			if tc.wantChallenge != "" {
				if got := resp.Header.Get("WWW-Authenticate"); got != tc.wantChallenge {
					t.Errorf("WWW-Authenticate = %q, want %q", got, tc.wantChallenge)
				}
			}
		})
	}
}

// TestOAuthScopeGateHonestCallsStillWork is the control for the test above: the
// same rig serves well-formed calls whose scope the token holds, single and
// batched, all the way to the hub.
func TestOAuthScopeGateHonestCallsStillWork(t *testing.T) {
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")
	tok := func(scope string) string {
		return as.mint(t, mintOpts{aud: testAudience, sub: "u-1", scope: scope, extra: map[string]any{"email": "u-1@example.com"}})
	}

	t.Run("write token runs write_file", func(t *testing.T) {
		rig := newScopeGateRig(t, v)
		resp, body := rig.post(t, tok(scopeWrite), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file",`+writeCallArgs+`}}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, body)
		}
		if w := rig.hubWrites(); len(w) != 1 || !strings.HasPrefix(w[0], "PUT ") {
			t.Fatalf("hub writes = %v, want exactly one PUT", w)
		}
	})

	t.Run("read token runs list", func(t *testing.T) {
		rig := newScopeGateRig(t, v)
		resp, body := rig.post(t, tok(scopeRead), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`)
		if resp.StatusCode != http.StatusOK || strings.Contains(body, `"isError":true`) {
			t.Fatalf("status = %d body = %q, want a successful list", resp.StatusCode, body)
		}
		if !containsPrefix(rig.hubReads(), "GET /api/canvases") {
			t.Fatalf("hub reads = %v, want GET /api/canvases", rig.hubReads())
		}
	})

	t.Run("read token runs a batch of reads", func(t *testing.T) {
		rig := newScopeGateRig(t, v)
		body := `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}},` +
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"status"}}]`
		resp, out := rig.post(t, tok(scopeRead), body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, out)
		}
		if w := rig.hubWrites(); len(w) != 0 {
			t.Fatalf("hub writes = %v, want none", w)
		}
	})

	t.Run("token with no scrim scope can still list tools", func(t *testing.T) {
		rig := newScopeGateRig(t, v)
		resp, out := rig.post(t, tok("openid"), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		if resp.StatusCode != http.StatusOK || !strings.Contains(out, `"write_file"`) {
			t.Fatalf("status = %d body = %q, want 200 with the tool list", resp.StatusCode, out)
		}
	})
}

func containsPrefix(list []string, prefix string) bool {
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

// TestScopeGateSDKLayerIsAuthoritative switches the HTTP pre-check off (a
// permissive bodyScope) and replays the bypass payloads: the go-sdk receiving
// middleware alone must refuse them, because it checks the method and tool the
// SDK itself decoded. This is what keeps a future gap in the pre-check from
// becoming a scope bypass.
func TestScopeGateSDKLayerIsAuthoritative(t *testing.T) {
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")
	v.bodyScope = func(*http.Request) (string, bodyVerdict) { return "", bodyOK }
	tok := func(scope string) string {
		return as.mint(t, mintOpts{aud: testAudience, sub: "u-1", scope: scope, extra: map[string]any{"email": "u-1@example.com"}})
	}

	for _, tc := range []struct {
		name, scope, body string
	}{
		{"case-variant name key", scopeRead, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file","Name":"list",` + writeCallArgs + `}}`},
		{"case-variant method key", "openid", `{"jsonrpc":"2.0","id":1,"method":"tools/call","Method":"ping","params":{"name":"write_file",` + writeCallArgs + `}}`},
		{"plain write call with a read token", scopeRead, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file",` + writeCallArgs + `}}`},
		{"plain read call with no scrim scope", "openid", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`},
		{"batch element with a case-variant name key", scopeRead, `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file","Name":"list",` + writeCallArgs + `}}]`},
		{"unknown tool fails closed to write", scopeRead, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"no_such_tool"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newScopeGateRig(t, v)
			_, body := rig.post(t, tok(tc.scope), tc.body)
			if w := rig.hubWrites(); len(w) != 0 {
				t.Fatalf("hub received %v: the SDK-layer gate let a %q token run a write tool", w, tc.scope)
			}
			if containsPrefix(rig.hubReads(), "GET /api/canvases") {
				t.Fatalf("hub reads = %v: the SDK-layer gate let a %q token run a read tool", rig.hubReads(), tc.scope)
			}
			if !strings.Contains(body, `"code":-32003`) || !strings.Contains(body, "insufficient_scope") {
				t.Errorf("body = %q, want a JSON-RPC insufficient_scope error (-32003)", body)
			}
		})
	}

	t.Run("in-scope calls still pass the SDK-layer gate", func(t *testing.T) {
		rig := newScopeGateRig(t, v)
		if _, body := rig.post(t, tok(scopeWrite), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file",`+writeCallArgs+`}}`); len(rig.hubWrites()) != 1 {
			t.Fatalf("hub writes = %v, want one PUT (body %q)", rig.hubWrites(), body)
		}
		if _, body := rig.post(t, tok("openid"), `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`); !strings.Contains(body, `"write_file"`) {
			t.Fatalf("tools/list body = %q, want the tool list", body)
		}
	})
}

// TestScopeGateMiddlewareFailsClosedWithoutScopes proves a message reaching the
// SDK-layer gate with no verified scopes in its context is refused, the
// unscoped handshake included, and never reaches the handler.
func TestScopeGateMiddlewareFailsClosedWithoutScopes(t *testing.T) {
	reached := false
	next := func(context.Context, string, mcp.Request) (mcp.Result, error) {
		reached = true
		return nil, nil
	}
	h := scopeGateMiddleware(next)
	for _, method := range []string{"initialize", "tools/list", "tools/call"} {
		req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "list"}}
		if _, err := h(context.Background(), method, req); err == nil {
			t.Errorf("%s with no verified scopes: err = nil, want insufficient_scope", method)
		}
	}
	if reached {
		t.Fatal("a message with no verified scopes reached the handler")
	}

	// With scopes stashed, the same middleware admits what they cover.
	ctx := ctxWithGrantedScopes(context.Background(), []string{scopeRead})
	if _, err := h(ctx, "tools/call", &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "list"}}); err != nil || !reached {
		t.Fatalf("read tool with scrim:read: err = %v reached = %v, want admitted", err, reached)
	}
	reached = false
	if _, err := h(ctx, "tools/call", &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "write_file"}}); err == nil || reached {
		t.Fatalf("write tool with scrim:read: err = %v reached = %v, want refused", err, reached)
	}
	if _, err := h(ctx, "tools/call", &mcp.CallToolRequest{}); err == nil || reached {
		t.Fatalf("tools/call with no params: err = %v reached = %v, want refused (fail closed)", err, reached)
	}
}

func TestScopeForMethod(t *testing.T) {
	for _, tc := range []struct{ method, tool, want string }{
		{"tools/call", "list", scopeRead},
		{"tools/call", "write_file", scopeWrite},
		{"tools/call", "", scopeWrite},
		{"initialize", "", ""},
		{"tools/list", "", ""},
		{"ping", "", ""},
		{"notifications/initialized", "", ""},
		{"resources/read", "", scopeRead},
		{"prompts/get", "", scopeRead},
		{"skills/list", "", ""},
		{"skills/get", "", scopeRead},
		{"tools/call", "guide", scopeRead},
		{"some/future_method", "", scopeWrite},
		{"Tools/Call", "list", scopeWrite}, // methods match exactly, as in the SDK
	} {
		if got := scopeForMethod(tc.method, tc.tool); got != tc.want {
			t.Errorf("scopeForMethod(%q, %q) = %q, want %q", tc.method, tc.tool, got, tc.want)
		}
	}
}

// errAfterReader yields its data, then a read error: a client that aborts
// mid-body.
type errAfterReader struct{ data *strings.Reader }

func (r errAfterReader) Read(p []byte) (int, error) {
	if r.data.Len() == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	return r.data.Read(p)
}

// TestOAuthScopeGateUnreadableBodyFailsClosed proves a body whose read fails
// partway is refused 400 rather than passed on as needing no scope.
func TestOAuthScopeGateUnreadableBodyFailsClosed(t *testing.T) {
	as := newFakeAS(t)
	v := newTestValidator(t, as, "https://scrim-mcp.example")
	tok := as.mint(t, mintOpts{aud: testAudience, sub: "u-1", scope: scopeRead, extra: map[string]any{"email": "u-1@example.com"}})

	reached := false
	h := v.middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	body := errAfterReader{data: strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_`)}
	req := httptest.NewRequest(http.MethodPost, "https://scrim-mcp.example"+mcpPath, body)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if reached || rec.Code != http.StatusBadRequest {
		t.Fatalf("code = %d reached = %v, want 400 and not reached", rec.Code, reached)
	}
}
