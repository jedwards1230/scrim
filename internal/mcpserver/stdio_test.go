package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
)

func callText(t *testing.T, session *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	c, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("%s: content is %T", tool, res.Content[0])
	}
	return c.Text, res.IsError
}

// TestStdioUnavailable: every tool says what to do, and only the guide works.
func TestStdioUnavailable(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}
	session := connectInMemory(t, newStdioServer(cfg, "test", nil, StdioOptions{Unavailable: "log in first"}))
	n := 0
	for tool, err := range session.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		n++
		text, isErr := callText(t, session, tool.Name, map[string]any{})
		if tool.Name == "guide" {
			if isErr || !strings.Contains(text, "scrim canvases") {
				t.Errorf("guide = %q, error %v", text, isErr)
			}
		} else if !isErr || text != "log in first" {
			t.Errorf("%s = %q, error %v; want the reason", tool.Name, text, isErr)
		}
	}
	if n == 0 {
		t.Fatal("no tools listed")
	}
}

// TestPushUsesStoredLogin: without a token the push tool uses the person's
// login, with one it doesn't, and a server without logins still asks for one.
func TestPushUsesStoredLogin(t *testing.T) {
	var gotAuth string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"url":"/c/page/"}`))
	}))
	t.Cleanup(hub.Close)
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}
	if _, err := canvas.Create(cfg.CanvasesDir(), cfg.MetaDir(), "page", "Page", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	login := func(to string) (string, string, error) {
		if to != "" && to != hub.URL {
			return "", "", errors.New("not logged in to " + to)
		}
		return hub.URL, "stored", nil
	}
	session := connectInMemory(t, newStdioServer(cfg, "test", nil, StdioOptions{Login: login}))

	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"only hub", map[string]any{"id": "page"}, "Bearer stored"},
		{"named hub", map[string]any{"id": "page", "to": hub.URL}, "Bearer stored"},
		{"explicit token", map[string]any{"id": "page", "to": hub.URL, "token": "mine"}, "Bearer mine"},
	} {
		gotAuth = ""
		if text, isErr := callText(t, session, "push", tc.args); isErr || gotAuth != tc.want {
			t.Errorf("%s: sent %q, want %q (%s)", tc.name, gotAuth, tc.want, text)
		}
	}
	gotAuth = ""
	if text, isErr := callText(t, session, "push", map[string]any{"id": "page", "to": "https://other.example"}); !isErr || !strings.Contains(text, "not logged in") {
		t.Errorf("unknown hub: %q, error %v", text, isErr)
	}

	// In hub mode the server's own hub and credential come first, whatever the
	// stored logins are.
	own := &HubTarget{BaseURL: hub.URL, Token: "server"}
	otherLogin := func(string) (string, string, error) { return "https://other.example", "other", nil }
	hubMode := connectInMemory(t, newStdioServer(cfg, "test", own, StdioOptions{Login: otherLogin}))
	for _, to := range []string{"", hub.URL, hub.URL + "/"} {
		gotAuth = ""
		if text, isErr := callText(t, hubMode, "push", map[string]any{"id": "page", "to": to}); isErr || gotAuth != "Bearer server" {
			t.Errorf("hub mode to %q: sent %q, want the server's own token (%s)", to, gotAuth, text)
		}
	}
	// Another hub gets its own login, never this server's token.
	asked := ""
	elsewhere := connectInMemory(t, newStdioServer(cfg, "test", &HubTarget{BaseURL: "https://own.example", Token: "server"},
		StdioOptions{Login: func(to string) (string, string, error) { asked = to; return login(to) }}))
	gotAuth = ""
	if text, isErr := callText(t, elsewhere, "push", map[string]any{"id": "page", "to": hub.URL}); isErr || gotAuth != "Bearer stored" || asked != hub.URL {
		t.Errorf("another hub: sent %q after asking for %q (%s)", gotAuth, asked, text)
	}

	gotAuth = ""
	noLogin := connectInMemory(t, NewServer(cfg, "test", nil))
	if text, isErr := callText(t, noLogin, "push", map[string]any{"id": "page", "to": hub.URL}); !isErr || !strings.Contains(text, "token is required") || gotAuth != "" {
		t.Errorf("without logins: %q, error %v, sent %q", text, isErr, gotAuth)
	}
}
