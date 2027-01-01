package mcpserver

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
	scrimserver "github.com/jedwards1230/scrim/internal/server"
)

// startRealHub runs an in-process hub (with OIDC when withOIDC, so visibility
// is enforced) behind httptest and returns its URL and admin push token.
func startRealHub(t *testing.T, withOIDC bool) (string, string) {
	t.Helper()
	const token = "ownership-push-token"
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0, IdleTimeout: time.Hour, NoAuth: true}
	opts := scrimserver.HubOptions{PushToken: token}
	if withOIDC {
		idp := oidctest.New(t)
		opts.OIDC = &oidc.Config{
			IssuerURL:     idp.Issuer(),
			ClientID:      idp.ClientID(),
			ClientSecret:  idp.ClientSecret(),
			RedirectURL:   "https://hub.test/auth/callback",
			SessionSecret: []byte("mcp-ownership-test-session-secret"),
		}
	}
	s, err := scrimserver.NewHub(cfg, opts)
	if err != nil {
		t.Fatalf("server.NewHub: %v", err)
	}
	if withOIDC {
		// On an Accounts hub the admin token is recovery-only and creates
		// nothing, so the canvases these tests write already exist there as
		// legacy admin-owned canvases -- the case the warning is for.
		for _, id := range []string{"made", "made-copy", "pushed"} {
			if _, err := canvas.Create(cfg.CanvasesDir(), cfg.MetaDir(), id, "", "", "", canvas.Ref{Address: "admin"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts.URL, token
}

func callTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) (string, map[string]any) {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("%s tool error: %s", name, mustText(t, res))
	}
	sc, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("%s StructuredContent type = %T, want map", name, res.StructuredContent)
	}
	return mustText(t, res), sc
}

// TestHubModeToolsReportOwnership drives add, copy_canvas, and push over the
// MCP transport against a real hub, admin token in hand, and checks each
// result names the owner, says who can see the canvas, and -- only on a hub
// that enforces visibility -- carries the plain-words warning both in the text
// an agent reads and in the structured output it can branch on.
func TestHubModeToolsReportOwnership(t *testing.T) {
	tests := []struct {
		name        string
		oidc        bool
		wantWarning bool
		wantSummary string
	}{
		{name: "OIDC hub", oidc: true, wantWarning: true, wantSummary: "no signed-in person"},
		{name: "non-OIDC hub", oidc: false, wantWarning: false, wantSummary: "anyone allowed to browse this hub"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hubURL, token := startRealHub(t, tt.oidc)
			cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0}
			// A local canvas on THIS process's disk, for the push tool.
			if _, err := canvas.Create(cfg.CanvasesDir(), cfg.MetaDir(), "pushed", "", "", "", canvas.Ref{}); err != nil {
				t.Fatal(err)
			}
			session := connectInMemory(t, NewServer(cfg, "test", &HubTarget{BaseURL: hubURL, Token: token}))

			calls := []struct {
				tool string
				args map[string]any
			}{
				{"add", map[string]any{"id": "made"}},
				{"copy_canvas", map[string]any{"from": "made", "to": "made-copy", "overwrite": true}},
				{"push", map[string]any{"id": "pushed", "to": hubURL, "token": token}},
			}
			for _, c := range calls {
				text, sc := callTool(t, session, c.tool, c.args)
				if sc["owner"] != "admin" {
					t.Errorf("%s: structured owner = %v, want admin", c.tool, sc["owner"])
				}
				vis, ok := sc["visibility"].(map[string]any)
				if !ok {
					t.Fatalf("%s: structured visibility missing: %v", c.tool, sc)
				}
				if vis["admin_owned"] != true || vis["enforced"] != tt.oidc {
					t.Errorf("%s: visibility = %v, want admin_owned=true enforced=%v", c.tool, vis, tt.oidc)
				}
				if !strings.Contains(text, "owner: admin") || !strings.Contains(text, "visible to: "+tt.wantSummary) {
					t.Errorf("%s: text %q missing owner/visibility lines", c.tool, text)
				}
				warning, _ := sc["warning"].(string)
				if (warning != "") != tt.wantWarning {
					t.Errorf("%s: structured warning = %q, want present=%v", c.tool, warning, tt.wantWarning)
				}
				if tt.wantWarning {
					if !strings.Contains(text, "warning: ") || !strings.Contains(warning, hubURL+"/tokens") {
						t.Errorf("%s: warning not surfaced in text or missing the /tokens link: text=%q warning=%q", c.tool, text, warning)
					}
				}
			}
		})
	}
}

// TestLocalShareCanvasSaysNotEnforced pins share_canvas's local-mode honesty.
// user/group/everyone grants are recorded (a readable statement of intent that
// list_grants reports) but the result says outright that nothing was shared. A
// link grant is refused before anything is written: the local daemon never
// reads ?k=, so its secret could never be redeemed, and a hash nobody can use
// would be dead state on disk.
func TestLocalShareCanvasSaysNotEnforced(t *testing.T) {
	tests := []struct {
		name       string
		args       map[string]any
		wantRefuse string
		wantGrants int
	}{
		{name: "user grant is recorded, not enforced", args: map[string]any{"id": "c1", "target_kind": "user", "target": "bob@example.com"}, wantGrants: 1},
		{name: "group grant is recorded, not enforced", args: map[string]any{"id": "c1", "target_kind": "group", "target": "eng"}, wantGrants: 1},
		{name: "everyone grant is recorded, not enforced", args: map[string]any{"id": "c1", "target_kind": "everyone"}, wantGrants: 1},
		{name: "link grant is refused and writes nothing", args: map[string]any{"id": "c1", "target_kind": "link"}, wantRefuse: "Nothing was recorded"},
		{name: "contributor grant is refused and writes nothing", args: map[string]any{"id": "c1", "target_kind": "user", "target": "bob@example.com", "role": "contributor"}, wantRefuse: "only available on a hub"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0}
			if _, err := canvas.Create(cfg.CanvasesDir(), cfg.MetaDir(), "c1", "", "", "", canvas.Ref{}); err != nil {
				t.Fatal(err)
			}
			session := connectInMemory(t, NewServer(cfg, "test", nil))
			if tt.wantRefuse != "" {
				res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "share_canvas", Arguments: tt.args})
				if err != nil {
					t.Fatalf("CallTool: %v", err)
				}
				if !res.IsError {
					t.Fatalf("local grant succeeded, want a tool error: %s", mustText(t, res))
				}
				text := mustText(t, res)
				if !strings.Contains(text, tt.wantRefuse) {
					t.Errorf("refusal does not explain itself: %q", text)
				}
			} else {
				text, sc := callTool(t, session, "share_canvas", tt.args)
				if sc["not_enforced"] != true {
					t.Errorf("not_enforced = %v, want true", sc["not_enforced"])
				}
				if _, ok := sc["link_secret"]; ok {
					t.Errorf("local share returned a link_secret: %v", sc)
				}
				if !strings.Contains(text, "NOT enforced") || !strings.Contains(text, "shares the canvas with nobody") {
					t.Errorf("text does not say the grant is unenforced: %q", text)
				}
			}
			_, grants, err := canvas.GetOwnerGrants(cfg.MetaDir(), "c1")
			if err != nil {
				t.Fatal(err)
			}
			if len(grants) != tt.wantGrants {
				t.Errorf("recorded grants = %+v, want %d", grants, tt.wantGrants)
			}
			for _, g := range grants {
				if g.LinkSecretHash != "" {
					t.Errorf("a link secret hash was written in local mode: %+v", g)
				}
			}
		})
	}
}

// TestHubShareCanvasUnchanged guards hub mode against the local-mode change: a
// hub link grant still returns its one-time secret and claims no
// non-enforcement.
func TestHubShareCanvasUnchanged(t *testing.T) {
	hubURL, token := startRealHub(t, false)
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0}
	session := connectInMemory(t, NewServer(cfg, "test", &HubTarget{BaseURL: hubURL, Token: token}))
	callTool(t, session, "add", map[string]any{"id": "h1"})
	text, sc := callTool(t, session, "share_canvas", map[string]any{"id": "h1", "target_kind": "link"})
	if s, _ := sc["link_secret"].(string); s == "" {
		t.Errorf("hub link grant returned no secret: %v", sc)
	}
	if _, ok := sc["not_enforced"]; ok {
		t.Errorf("hub share claims not_enforced: %v", sc)
	}
	if strings.Contains(text, "NOT enforced") {
		t.Errorf("hub share text claims non-enforcement: %q", text)
	}
}

// TestPushWarningUsesPublicBase pins where the push tool's warning sends the
// human: to the configured --hub-public-url when `to` is this server's own
// (possibly in-cluster) --hub, and to `to` itself for any other hub.
func TestPushWarningUsesPublicBase(t *testing.T) {
	hubURL, token := startRealHub(t, true)
	const public = "https://scrim.example"
	tests := []struct {
		name      string
		target    *HubTarget
		to        string
		wantLink  string
		avoidLink string
	}{
		{
			name:     "same hub with a public base: public base wins",
			target:   &HubTarget{BaseURL: hubURL, PublicBaseURL: public, Token: token},
			to:       hubURL,
			wantLink: public + "/tokens", avoidLink: hubURL + "/tokens",
		},
		{
			name:     "same hub, trailing slash on to: still the public base",
			target:   &HubTarget{BaseURL: hubURL, PublicBaseURL: public, Token: token},
			to:       hubURL + "/",
			wantLink: public + "/tokens", avoidLink: hubURL + "/tokens",
		},
		{
			name:     "different hub: its own base",
			target:   &HubTarget{BaseURL: "http://other-hub.invalid:7788", PublicBaseURL: public, Token: token},
			to:       hubURL,
			wantLink: hubURL + "/tokens", avoidLink: public + "/tokens",
		},
		{
			name:     "local mode: the to base",
			target:   nil,
			to:       hubURL,
			wantLink: hubURL + "/tokens", avoidLink: public + "/tokens",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 0}
			if _, err := canvas.Create(cfg.CanvasesDir(), cfg.MetaDir(), "pushed", "", "", "", canvas.Ref{}); err != nil {
				t.Fatal(err)
			}
			session := connectInMemory(t, NewServer(cfg, "test", tt.target))
			text, sc := callTool(t, session, "push", map[string]any{"id": "pushed", "to": tt.to, "token": token})
			warning, _ := sc["warning"].(string)
			if !strings.Contains(warning, tt.wantLink) || strings.Contains(warning, tt.avoidLink) {
				t.Errorf("warning = %q, want it to link %q and not %q", warning, tt.wantLink, tt.avoidLink)
			}
			if !strings.Contains(text, tt.wantLink) {
				t.Errorf("text %q does not carry the warning link %q", text, tt.wantLink)
			}
		})
	}
}
