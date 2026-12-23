package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jedwards1230/scrim/internal/config"
)

// TestUnshareCanvas drives unshare_canvas in both modes: it removes exactly the
// named grant, and a grant that is not there is an error, not a silent success.
func TestUnshareCanvas(t *testing.T) {
	modes := []struct {
		name  string
		setup func(t *testing.T) (config.Config, *HubTarget)
		// second is a grant to keep while the user grant is removed.
		second map[string]any
	}{
		{name: "hub", second: map[string]any{"id": "c1", "target_kind": "link"}, setup: func(t *testing.T) (config.Config, *HubTarget) {
			hubURL, token := startRealHub(t, false)
			return config.Config{Dir: t.TempDir(), Host: "127.0.0.1"}, &HubTarget{BaseURL: hubURL, Token: token}
		}},
		{name: "local", second: map[string]any{"id": "c1", "target_kind": "everyone"}, setup: func(t *testing.T) (config.Config, *HubTarget) {
			cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}
			if err := os.MkdirAll(filepath.Join(cfg.CanvasesDir(), "c1"), 0o700); err != nil {
				t.Fatal(err)
			}
			return cfg, nil
		}},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			cfg, hub := m.setup(t)
			session := connectInMemory(t, NewServer(cfg, "test", hub))
			if hub != nil {
				callTool(t, session, "add", map[string]any{"id": "c1"})
			}
			callTool(t, session, "share_canvas", map[string]any{"id": "c1", "target_kind": "user", "target": "bob@example.com"})
			_, second := callTool(t, session, "share_canvas", m.second)
			grants := func() int {
				_, sc := callTool(t, session, "list_grants", map[string]any{"id": "c1"})
				return len(sc["grants"].([]any))
			}

			wantToolError(t, callToolRaw(t, session, "unshare_canvas", map[string]any{"id": "c1", "grant": "nobody@example.com"}), "no matching grant")
			wantToolError(t, callToolRaw(t, session, "unshare_canvas", map[string]any{"id": "c1", "grant": ""}), "grant is required")
			if n := grants(); n != 2 {
				t.Fatalf("refused calls left %d grants, want 2", n)
			}

			wantToolError(t, callToolRaw(t, session, "unshare_canvas", map[string]any{"id": "c1", "grant": "bob@example.com", "target_kind": "group"}), "no matching grant")
			wantToolError(t, callToolRaw(t, session, "unshare_canvas", map[string]any{"id": "c1", "grant": "bob@example.com", "target_kind": "x"}), "invalid target_kind")
			callTool(t, session, "unshare_canvas", map[string]any{"id": "c1", "grant": "bob@example.com", "target_kind": "user"})
			if n := grants(); n != 1 {
				t.Fatalf("%d grants after removing one, want 1", n)
			}
			ref, _ := second["link_id"].(string)
			if ref == "" {
				ref = "everyone"
			}
			callTool(t, session, "unshare_canvas", map[string]any{"id": "c1", "grant": ref})
			if n := grants(); n != 0 {
				t.Errorf("%d grants after removing both, want 0", n)
			}
		})
	}
}

// TestUnshareCanvasAnnotations: revoking is a destructive write, so a client
// that asks before destructive calls asks before this one.
func TestUnshareCanvasAnnotations(t *testing.T) {
	session := connectInMemory(t, NewServer(config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}, "test", nil))
	for tool, err := range session.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		if tool.Name != "unshare_canvas" {
			continue
		}
		a := tool.Annotations
		if a == nil || a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
			t.Errorf("annotations = %+v, want a destructive write", a)
		}
		return
	}
	t.Error("unshare_canvas is not registered")
}
