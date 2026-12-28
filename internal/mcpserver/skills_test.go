package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/mcpserver/skill"
)

const skillURI = "skill://canvas/SKILL.md"

// skillCaller sends one request and returns its JSON-RPC result, or its error.
type skillCaller func(t *testing.T, method string, params map[string]any) (result, rpcErr map[string]any)

func splitEnvelope(t *testing.T, env map[string]any) (result, rpcErr map[string]any) {
	t.Helper()
	result, _ = env["result"].(map[string]any)
	rpcErr, _ = env["error"].(map[string]any)
	if (result == nil) == (rpcErr == nil) {
		t.Fatalf("want exactly one of result and error: %v", env)
	}
	return result, rpcErr
}

func httpCaller(build func(string, map[string]any) mcpCall) func(*testing.T) skillCaller {
	return func(t *testing.T) skillCaller {
		ts, _ := newProtocolTestServer(t)
		return func(t *testing.T, method string, params map[string]any) (map[string]any, map[string]any) {
			t.Helper()
			return splitEnvelope(t, postMCP(t, ts, build(method, params)).env)
		}
	}
}

// stdioCaller speaks newline-delimited JSON over pipes, as `scrim mcp` does.
func stdioCaller(t *testing.T) skillCaller {
	serverIn, toServer := io.Pipe()
	fromServer, serverOut := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	srv := NewServer(config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}, "test", nil)
	go func() {
		defer close(done)
		_ = srv.Run(ctx, &mcp.IOTransport{Reader: serverIn, Writer: serverOut})
	}()
	t.Cleanup(func() {
		cancel()
		_ = toServer.Close()
		_ = fromServer.Close()
		<-done
	})
	lines := bufio.NewReader(fromServer)
	send := func(t *testing.T, msg map[string]any) {
		t.Helper()
		msg["jsonrpc"] = "2.0"
		if err := json.NewEncoder(toServer).Encode(msg); err != nil {
			t.Fatal(err)
		}
	}
	call := func(t *testing.T, method string, params map[string]any) (map[string]any, map[string]any) {
		t.Helper()
		send(t, map[string]any{"id": 1, "method": method, "params": params})
		line, err := lines.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var env map[string]any
		if err := json.Unmarshal(line, &env); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		return splitEnvelope(t, env)
	}
	call(t, "initialize", map[string]any{
		"protocolVersion": legacyProtocol,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test", "version": "0"},
	})
	send(t, map[string]any{"method": "notifications/initialized"})
	return call
}

// TestSkillIsServed walks what a client with the Skills extension does, on
// every transport and protocol revision scrim speaks: list, get, then read each
// file and check it against the listed digest and size.
func TestSkillIsServed(t *testing.T) {
	legacy := func(method string, params map[string]any) mcpCall {
		return mcpCall{method: method, params: params, header: http.Header{"Mcp-Protocol-Version": {legacyProtocol}}}
	}
	for name, newCaller := range map[string]func(*testing.T) skillCaller{
		"http " + legacyProtocol: httpCaller(legacy),
		"http " + modernProtocol: httpCaller(modernCall),
		"stdio":                  stdioCaller,
	} {
		t.Run(name, func(t *testing.T) {
			call := newCaller(t)
			ok := func(method string, params map[string]any) map[string]any {
				t.Helper()
				result, rpcErr := call(t, method, params)
				if rpcErr != nil {
					t.Fatalf("%s: %v", method, rpcErr)
				}
				return result
			}

			listed := ok("skills/list", map[string]any{})
			got := ok("skills/get", map[string]any{"uri": skillURI})
			for method, r := range map[string]map[string]any{"skills/list": listed, "skills/get": got} {
				if r["resultType"] != "complete" || r["cacheScope"] != "public" || r["ttlMs"] != float64(0) {
					t.Errorf("%s: missing the required result fields: %v", method, r)
				}
			}
			skills, _ := listed["skills"].([]any)
			if len(skills) != 1 {
				t.Fatalf("skills/list returned %d skills, want 1", len(skills))
			}
			entry, _ := skills[0].(map[string]any)
			listJSON, _ := json.Marshal(entry)
			getJSON, _ := json.Marshal(got["skill"])
			if string(listJSON) != string(getJSON) {
				t.Errorf("skills/get differs from skills/list:\n%s\n%s", getJSON, listJSON)
			}
			if entry["uri"] != skillURI {
				t.Errorf("uri = %v, want %s", entry["uri"], skillURI)
			}

			files, _ := entry["resources"].([]any)
			if len(files) != len(skill.Files) {
				t.Fatalf("%d resources, want %d", len(files), len(skill.Files))
			}
			for _, f := range files {
				f, _ := f.(map[string]any)
				uri, _ := f["uri"].(string)
				contents, _ := ok("resources/read", map[string]any{"uri": uri})["contents"].([]any)
				if len(contents) != 1 {
					t.Fatalf("%s: %d contents, want 1", uri, len(contents))
				}
				content, _ := contents[0].(map[string]any)
				text, _ := content["text"].(string)
				if digest := (skill.File{Text: text}).Digest(); f["digest"] != digest || f["size"] != float64(len(text)) {
					t.Errorf("%s: listed %v, %v bytes; read %s, %d bytes", uri, f["digest"], f["size"], digest, len(text))
				}
			}

			for _, params := range []map[string]any{{"uri": "skill://nope/SKILL.md"}, {}} {
				if _, rpcErr := call(t, "skills/get", params); rpcErr["code"] != float64(-32602) {
					t.Errorf("skills/get %v: error = %v, want code -32602", params, rpcErr)
				}
			}
		})
	}
}

// TestSkillIsAdvertised checks the extension and the instructions, per mode.
func TestSkillIsAdvertised(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}
	for name, tc := range map[string]struct {
		hub  *HubTarget
		want string
	}{
		"local": {nil, "on the machine it runs on"},
		"hub":   {&HubTarget{BaseURL: "http://127.0.0.1:7788", Token: "tok"}, "on a shared hub"},
	} {
		t.Run(name, func(t *testing.T) {
			init := connectInMemory(t, NewServer(cfg, "test", tc.hub)).InitializeResult()
			if _, ok := init.Capabilities.Extensions[skillsExtension]; !ok {
				t.Errorf("extensions = %v, want %s", init.Capabilities.Extensions, skillsExtension)
			}
			if init.Capabilities.Tools == nil || init.Capabilities.Resources == nil {
				t.Errorf("capabilities = %+v, want tools and resources", init.Capabilities)
			}
			if !strings.Contains(init.Instructions, tc.want) || !strings.Contains(init.Instructions, "guide") {
				t.Errorf("instructions = %q, want %q and the guide tool", init.Instructions, tc.want)
			}
			// Claude Code cuts instructions at 4,096 characters.
			if n := len(init.Instructions); n >= 4096 {
				t.Errorf("instructions are %d bytes, want under 4096", n)
			}
		})
	}
}

// TestGuideReturnsTheSkill proves a client without the extension gets the same
// text through the tool.
func TestGuideReturnsTheSkill(t *testing.T) {
	session := connectInMemory(t, NewServer(config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}, "test", nil))
	guide := func(args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "guide", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	textOf := func(res *mcp.CallToolResult) string {
		t.Helper()
		if len(res.Content) != 1 {
			t.Fatalf("%d content blocks, want 1", len(res.Content))
		}
		c, ok := res.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("content is %T, want text", res.Content[0])
		}
		return c.Text
	}

	if res := guide(nil); res.IsError || textOf(res) != skill.Files[0].Text {
		t.Error("guide with no arguments didn't return SKILL.md")
	}
	for _, f := range skill.Files {
		if res := guide(map[string]any{"file": f.Path}); res.IsError || textOf(res) != f.Text {
			t.Errorf("guide %s didn't return that file", f.Path)
		}
	}
	for _, bad := range []string{"nope.md", "../skill.go"} {
		if res := guide(map[string]any{"file": bad}); !res.IsError || !strings.Contains(textOf(res), "references/hub.md") {
			t.Errorf("guide %s: want an error naming the files", bad)
		}
	}
}
