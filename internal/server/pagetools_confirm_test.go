package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/toolconn/toolconntest"
)

// discoverNotes offers every tool of notes. Calls to the ones listed need no
// confirmation.
func (h *pageHub) discoverNotes(listed ...string) {
	h.t.Helper()
	for i := range h.cfg.Servers {
		if srv := &h.cfg.Servers[i]; srv.Name == "notes" {
			srv.DiscoverTools, srv.Tools = true, listed
		}
	}
	h.restart()
}

func (v *view) action(tool, args, token string, headers http.Header) (int, string) {
	v.b.h.t.Helper()
	body, err := json.Marshal(pageToolRequest{Frame: v.frame, Arguments: json.RawMessage(args), Confirmation: token})
	if err != nil {
		v.b.h.t.Fatal(err)
	}
	return v.b.send(http.MethodPost, "/api/canvases/"+v.id+"/tools/notes/"+tool, string(body), headers)
}

func (v *view) propose(tool, args string) string {
	v.b.h.t.Helper()
	status, body := v.action(tool, args, "", nil)
	var challenge pageToolChallenge
	if status != http.StatusConflict || json.Unmarshal([]byte(body), &challenge) != nil || challenge.Code != "confirmation_required" ||
		challenge.Token == "" || challenge.Endpoint != v.b.h.notes.URL() || challenge.ExpiresMS <= 0 {
		v.b.h.t.Fatalf("proposing action = %d %s", status, body)
	}
	return challenge.Token
}

func TestDiscoveredPageToolsRequireExactConfirmation(t *testing.T) {
	h := newPageHub(t)
	h.discoverNotes()
	h.put("alice", "board", "scrim.json", `{"tools":{"notes":["search","write"]}}`)
	var calls atomic.Int32
	h.notes.Set(func(k *toolconntest.Knobs) {
		k.Answer = func(context.Context, string, string, json.RawMessage) (*mcp.CallToolResult, error) {
			calls.Add(1)
			return &mcp.CallToolResult{StructuredContent: map[string]any{"ran": true}}, nil
		}
	})
	v := h.alice.open("/c/board/")
	if state := v.state(); len(state.Servers) != 0 || !state.CatalogSetup {
		t.Fatalf("an undiscovered catalog was offered: %+v", state)
	}
	h.alice.mustConnect("notes", "alice")
	if status, body := h.alice.send(http.MethodPost, toolConnsPath+"/notes/check", "", nil); status != http.StatusOK {
		t.Fatalf("refreshing catalog = %d %s", status, body)
	}
	if state := v.state(); len(state.Servers) != 1 || !slices.Equal(state.Servers[0].Tools, []string{"search", "write"}) ||
		!slices.Contains(state.Servers[0].Confirm, "search") || !slices.Contains(state.Servers[0].Confirm, "write") {
		t.Fatalf("discovered tools = %+v", state)
	}
	v.allow()
	const args = `{"q":"<h1>just text</h1>"}`
	want := func(view *view, tool, args, token string, status int, code string) {
		t.Helper()
		if got, body := view.action(tool, args, token, nil); got != status || codeOr(body) != code {
			t.Fatalf("call = %d %s; want %d %s", got, body, status, code)
		}
	}
	before := len(h.notes.Requests("/mcp"))
	token := v.propose("search", args) // read-only upstream annotations do not grant trust
	if got := len(h.notes.Requests("/mcp")); got != before {
		t.Fatalf("unconfirmed call contacted the tool server: %d new requests", got-before)
	}
	want(v, "search", `{"q":"something else"}`, token, http.StatusForbidden, "declined")
	want(v, "search", args, token, http.StatusForbidden, "declined")
	want(v, "write", args, v.propose("search", args), http.StatusForbidden, "declined")
	want(v, "search", args, v.propose("search", args), http.StatusOK, `{"ran":true}`)
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected only the confirmed call to run, got %d", got)
	}
	token = v.propose("write", args)
	if status, _ := v.action("write", args, token, http.Header{"Sec-Fetch-Site": {"cross-site"}}); status != http.StatusForbidden {
		t.Fatalf("cross-site confirmation = %d", status)
	}
	want(v, "write", args, token, http.StatusOK, `{"ran":true}`)
	want(v, "write", args, token, http.StatusForbidden, "declined")

	token = v.propose("search", args)
	h.put("alice", "board", "index.html", "<p>Edited while the question was open</p>")
	want(v, "search", args, token, http.StatusConflict, "changed")
	v = h.alice.open("/c/board/")
	v.allow()
	want(v, "search", args, token, http.StatusForbidden, "declined")

	token = v.propose("search", args)
	if status, body := h.alice.send(http.MethodDelete, toolConnsPath+"/notes", "", nil); status != http.StatusNoContent {
		t.Fatalf("disconnect = %d %s", status, body)
	}
	want(v, "search", args, token, http.StatusConflict, "connect")
	h.alice.mustConnect("notes", "alice")
	want(v, "search", args, token, http.StatusForbidden, "declined")

	token = v.propose("search", args)
	question := v.state().Question
	mutate := func(method, suffix, request string) (int, string) {
		t.Helper()
		status, body := h.alice.fetch(http.MethodGet, toolConnsPath)
		var settings toolConnsResponse
		if status != http.StatusOK || json.Unmarshal([]byte(body), &settings) != nil {
			t.Fatalf("read settings = %d %s", status, body)
		}
		headers := http.Header{}
		for _, server := range settings.Servers {
			if server.Name == "notes" {
				headers.Set(toolSettingsHeader, server.SettingsToken)
			}
		}
		for _, server := range settings.Dismissed {
			if server.Name == "notes" {
				headers.Set(toolSettingsHeader, server.SettingsToken)
			}
		}
		return h.alice.send(method, toolConnsPath+"/notes"+suffix, request, headers)
	}
	for _, step := range []struct {
		body, code string
	}{
		{`{"tool":"search","enabled":false}`, "not_listed"},
		{`{"tool":"search","enabled":true}`, "approve"},
	} {
		if status, body := mutate(http.MethodPut, "/tools", step.body); status != http.StatusNoContent {
			t.Fatalf("changing tool policy = %d %s", status, body)
		}
		want(v, "search", args, token, http.StatusForbidden, step.code)
	}
	if state := v.state(); state.Approved || state.Question == question {
		t.Fatalf("re-enabling revived the old approval: %+v", state)
	}
	v.allow()
	want(v, "search", args, token, http.StatusForbidden, "declined")
	token = v.propose("search", args)
	if status, body := mutate(http.MethodDelete, "/registry", ""); status != http.StatusNoContent {
		t.Fatalf("removing connector = %d %s", status, body)
	}
	want(v, "search", args, token, http.StatusForbidden, "not_listed")
	if status, body := mutate(http.MethodPost, "/restore", ""); status != http.StatusNoContent {
		t.Fatalf("restoring connector = %d %s", status, body)
	}
	h.alice.mustConnect("notes", "alice")
	if status, body := h.alice.send(http.MethodPost, toolConnsPath+"/notes/check", "", nil); status != http.StatusOK {
		t.Fatalf("refreshing restored catalog = %d %s", status, body)
	}
	want(v, "search", args, token, http.StatusForbidden, "approve")
	if got := calls.Load(); got != 2 {
		t.Fatalf("stale or replayed confirmations reached the tool; got %d calls", got)
	}
}

func TestPageToolListedBesideDiscovered(t *testing.T) {
	h := newPageHub(t)
	h.discoverNotes("search")
	h.put("alice", "board", "scrim.json", `{"tools":{"notes":["search","write"]}}`)
	h.alice.mustConnect("notes", "alice")
	if status, body := h.alice.send(http.MethodPost, toolConnsPath+"/notes/check", "", nil); status != http.StatusOK {
		t.Fatalf("refreshing catalog = %d %s", status, body)
	}
	v := h.alice.open("/c/board/")
	if state := v.state(); len(state.Servers) != 1 || !slices.Equal(state.Servers[0].Tools, []string{"search", "write"}) ||
		!slices.Equal(state.Servers[0].Confirm, []string{"write"}) {
		t.Fatalf("state = %+v", state)
	}
	if status, body := v.action("search", `{}`, "", nil); status != http.StatusForbidden || codeOr(body) != "approve" {
		t.Fatalf("before the page is allowed = %d %s", status, body)
	}
	v.allow()
	if status, body := v.action("search", `{}`, "", nil); status != http.StatusOK {
		t.Fatalf("the listed tool = %d %s", status, body)
	}
	token := v.propose("write", `{}`)
	if status, body := v.action("write", `{}`, token, nil); status != http.StatusOK {
		t.Fatalf("the confirmed tool = %d %s", status, body)
	}
}

func TestPageToolConfirmsNormalizedArguments(t *testing.T) {
	h := newPageHub(t)
	h.discoverNotes()
	h.alice.mustConnect("notes", "alice")
	if status, body := h.alice.send(http.MethodPost, toolConnsPath+"/notes/check", "", nil); status != http.StatusOK {
		t.Fatalf("refreshing catalog = %d %s", status, body)
	}
	v := h.alice.open("/c/board/")
	v.allow()
	path := "/api/canvases/board/tools/notes/search"
	submit := func(args string) (int, string) {
		return h.alice.send(http.MethodPost, path, `{"frame":"`+v.frame+`","arguments":`+args+`}`, nil)
	}
	before := len(h.notes.Requests("/mcp"))
	for _, args := range []string{
		`{"count":1,"count":2}`,
		`{"records":[{"label":"one","\u006cabel":"two"}]}`,
		`{"records":` + strings.Repeat("[", maxPageToolArgDepth) + `null` + strings.Repeat("]", maxPageToolArgDepth) + `}`,
	} {
		if status, body := submit(args); status != http.StatusBadRequest || codeOr(body) != "invalid_request" {
			t.Fatalf("ambiguous or oversized nesting returned %d %s", status, body)
		}
	}

	padded := "{\"name\":\"sample\"," + strings.Repeat("\n\t", 2048) + `"records":[{"count":9007199254740993123}]}`
	want := `{"name":"sample","records":[{"count":9007199254740993123}]}`
	status, body := submit(padded)
	var challenge pageToolChallenge
	if status != http.StatusConflict || json.Unmarshal([]byte(body), &challenge) != nil ||
		challenge.Code != "confirmation_required" || challenge.Arguments != want {
		t.Fatalf("proposing normalized arguments = %d %s", status, body)
	}
	if got := len(h.notes.Requests("/mcp")); got != before {
		t.Fatalf("argument validation or proposal contacted the tool server: %d new requests", got-before)
	}

	// The confirmed request uses the compact form the trusted shell presented.
	got := make(chan string, 1)
	h.notes.Set(func(k *toolconntest.Knobs) {
		k.Answer = func(_ context.Context, _, _ string, args json.RawMessage) (*mcp.CallToolResult, error) {
			got <- string(args)
			return &mcp.CallToolResult{StructuredContent: map[string]any{"ran": true}}, nil
		}
	})
	if status, body := v.action("search", challenge.Arguments, challenge.Token, nil); status != http.StatusOK || codeOr(body) != `{"ran":true}` {
		t.Fatalf("sending normalized arguments = %d %s", status, body)
	}
	select {
	case args := <-got:
		if args != want {
			t.Fatalf("upstream arguments = %q, want %q", args, want)
		}
	default:
		t.Fatal("the confirmed call did not reach upstream")
	}
}

func TestPageToolEditAroundUpstreamDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, block, code string
		viaHub            bool
		status            int
	}{
		{"disk edit caught at dispatch", "tools/list", "changed", false, http.StatusConflict},
		{"hub edit cancels before dispatch", "tools/list", "changed", true, http.StatusConflict},
		{"hub edit cancels after dispatch", "tools/call", "action_outcome_unknown", true, http.StatusFailedDependency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPageHub(t)
			h.discoverNotes()
			h.alice.mustConnect("notes", "alice")
			if status, body := h.alice.send(http.MethodPost, toolConnsPath+"/notes/check", "", nil); status != http.StatusOK {
				t.Fatalf("refreshing catalog = %d %s", status, body)
			}
			v := h.alice.open("/c/board/")
			v.allow()
			token := v.propose("search", `{}`)

			release, blocked := make(chan struct{}), make(chan struct{}, 1)
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var dispatched atomic.Bool
			h.notes.Set(func(k *toolconntest.Knobs) {
				k.Serve = func(_ http.ResponseWriter, r *http.Request) bool {
					if r.Method != http.MethodPost || r.URL.Path != "/mcp" {
						return false
					}
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return true
					}
					r.Body = io.NopCloser(bytes.NewReader(body))
					var req struct{ Method string }
					if json.Unmarshal(body, &req) != nil {
						return false
					}
					if req.Method == "tools/call" {
						dispatched.Store(true)
					}
					if req.Method == tc.block {
						select {
						case blocked <- struct{}{}:
						default:
						}
						select {
						case <-r.Context().Done():
							return true
						case <-release:
						}
					}
					return false
				}
			})
			type response struct {
				status int
				code   string
			}
			done := make(chan response, 1)
			go func() {
				status, body := v.action("search", `{}`, token, nil)
				done <- response{status, codeOr(body)}
			}()
			select {
			case <-blocked:
			case <-time.After(5 * time.Second):
				t.Fatalf("the confirmed action did not reach %s", tc.block)
			}
			if tc.viaHub {
				h.put("alice", "board", "index.html", "<p>Edited through the hub</p>")
			} else {
				path := filepath.Join(canvas.Dir(h.s.canvasesDir, "board"), "index.html")
				if err := os.WriteFile(path, []byte("<p>Edited on disk during listing</p>"), 0o600); err != nil {
					t.Fatal(err)
				}
				// Let the list succeed without server cancellation: the dispatch
				// hook must catch the edit before the MCP call goes upstream.
				unblock()
			}
			select {
			case got := <-done:
				if got.status != tc.status || got.code != tc.code {
					t.Fatalf("confirmed action = %+v, want %d %s", got, tc.status, tc.code)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the confirmed action went on")
			}
			if dispatched.Load() != (tc.block == "tools/call") {
				t.Fatalf("reached tools/call: %t", dispatched.Load())
			}
			if tc.viaHub && !h.alice.open("/c/board/").state().Approved {
				t.Fatal("the owner's compatible edit withdrew page approval")
			}
		})
	}
}

func TestPageOnlyOffersViewersDiscoveredTools(t *testing.T) {
	h := newPageHub(t)
	h.discoverNotes()
	ownTool := toolconntest.PersonTool("alice")
	h.put("alice", "board", "scrim.json", `{"tools":{"notes":["`+ownTool+`"]}}`)
	for _, b := range []struct {
		browser *browser
		person  string
	}{{h.alice, "alice"}, {h.bob, "bob"}} {
		b.browser.mustConnect("notes", b.person)
		if status, body := b.browser.send(http.MethodPost, toolConnsPath+"/notes/check", "", nil); status != http.StatusOK {
			t.Fatalf("refreshing catalog = %d %s", status, body)
		}
	}
	alice := h.alice.open("/c/board/")
	if state := alice.state(); len(state.Servers) != 1 || !slices.Equal(state.Servers[0].Tools, []string{ownTool}) {
		t.Fatalf("Alice's catalog = %+v", state)
	}
	bob := h.bob.open("/c/board/")
	if state := bob.state(); len(state.Servers) != 0 || !state.CatalogSetup {
		t.Fatalf("Bob saw a tool only Alice had: %+v", state)
	}
	if status, body := bob.call("notes", ownTool, `{}`); status != http.StatusForbidden || body != "not_listed" {
		t.Fatalf("Bob's call = %d %s", status, body)
	}
}

func TestPageToolConfirmationRejectsOtherBindings(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*pageToolBinding, *time.Time)
	}{
		{"another account", func(b *pageToolBinding, _ *time.Time) { b.subject = "bob" }},
		{"another browser", func(b *pageToolBinding, _ *time.Time) { b.session = "other" }},
		{"another canvas", func(b *pageToolBinding, _ *time.Time) { b.canvas = "other" }},
		{"another frame", func(b *pageToolBinding, _ *time.Time) { b.frame = "other" }},
		{"another revision", func(b *pageToolBinding, _ *time.Time) { b.grant.content = "v2" }},
		{"another connector", func(b *pageToolBinding, _ *time.Time) { b.server = "elsewhere" }},
		{"another generation", func(b *pageToolBinding, _ *time.Time) { b.grant.stamp = "new-policy" }},
		{"expired", func(_ *pageToolBinding, now *time.Time) { *now = now.Add(pageToolConfirmationTTL) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var p pageToolConfirmations
			binding := pageToolBinding{
				subject: "alice", session: "browser", canvas: "board", frame: "frame", server: "notes",
				grant: pageToolGrant{content: "v1", stamp: "policy", connection: "connection"},
			}
			now := time.Unix(1, 0)
			challenge, ok := p.issue(binding, now)
			if !ok {
				t.Fatal("no challenge")
			}
			tt.change(&binding, &now)
			if p.use(challenge.token, binding, now) {
				t.Fatal("a stale or mismatched challenge authorized a call")
			}
		})
	}
}
