package mcpserver

import (
	"testing"

	"github.com/jedwards1230/scrim/internal/config"
)

func TestReadOnlyCapabilityScope(t *testing.T) {
	b := newHubBackendAgainstRealHub(t)
	if _, err := b.Add(t.Context(), "report", "", "", ""); err != nil {
		t.Fatal(err)
	}
	caps, err := b.capabilities(ctxWithGrantedScopes(t.Context(), []string{scopeRead}), "report")
	if err != nil || len(caps.Available) == 0 {
		t.Fatalf("missing read access: %+v, %v", caps, err)
	}
	for name, access := range caps.Available {
		if access.Write {
			t.Fatalf("read-only OAuth connection offered %s writes", name)
		}
	}
}

func TestCanvasDataVersionOverMCP(t *testing.T) {
	h := startStorageHub(t, false)
	s := connectInMemory(t, NewServer(config.Config{Dir: t.TempDir()}, "test", &HubTarget{BaseURL: h.url, Token: h.push}))
	callTool(t, s, "add", map[string]any{"id": "board"})
	_, caps := callTool(t, s, "canvas_capabilities", map[string]any{"id": "board"})
	available := caps["available"].(map[string]any)
	if available["storage.viewer"] != nil || available["storage.shared"].(map[string]any)["write"] != true {
		t.Fatalf("machine capability mismatch: %v", available)
	}
	key := map[string]any{"id": "board", "key": "column"}
	create := map[string]any{"id": "board", "key": "column", "value": "null", "create_only": true}
	_, first := callTool(t, s, "set_canvas_data", create)
	wantToolError(t, callToolRaw(t, s, "set_canvas_data", create), "412", "precondition_failed")
	_, read := callTool(t, s, "get_canvas_data", key)
	version, ok := read["version"].(string)
	if !ok || version == "" || first["version"] != version || read["value"] != "null" {
		t.Fatalf("created and read versions: %v, %v", first, read)
	}
	update := map[string]any{"id": "board", "key": "column", "value": "2", "expected_version": version}
	_, next := callTool(t, s, "set_canvas_data", update)
	update["value"] = "3"
	wantToolError(t, callToolRaw(t, s, "set_canvas_data", update), "412")
	key["expected_version"] = version
	wantToolError(t, callToolRaw(t, s, "delete_canvas_data", key), "412")
	key["expected_version"] = next["version"]
	callTool(t, s, "delete_canvas_data", key)
	callTool(t, s, "set_canvas_data", create)
	wantToolError(t, callToolRaw(t, s, "set_canvas_data", update), "412")
}
