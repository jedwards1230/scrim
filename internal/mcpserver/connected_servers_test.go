package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/config"
)

func TestListConnectedServers(t *testing.T) {
	t.Run("local reports hub required", func(t *testing.T) {
		s := connectInMemory(t, NewServer(config.Config{}, "test", nil))
		wantToolError(t, callToolRaw(t, s, "list_connected_servers", nil), "requires a Scrim hub")
	})

	t.Run("hub sends the device bearer", func(t *testing.T) {
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/connected-servers" || r.Header.Get("Authorization") != "Bearer test-device" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"servers":[{"name":"notes","url":"https://notes.example/mcp","transport":"streamable-http","auth":"oauth","issuer":"https://auth.example","tools":["search"]}]}`))
		}))
		defer hub.Close()
		s := connectInMemory(t, NewServer(config.Config{}, "test", &HubTarget{BaseURL: hub.URL, Token: "test-device"}))
		got := callToolRaw(t, s, "list_connected_servers", nil)
		if got.IsError {
			t.Fatalf("unexpected tool error: %v", got.Content)
		}
		data, err := json.Marshal(got.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var result apiclient.ConnectedServersResponse
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Servers) != 1 || result.Servers[0].URL != "https://notes.example/mcp" || len(result.Servers[0].Tools) != 1 || result.Servers[0].Tools[0] != "search" {
			t.Fatalf("unexpected discovery result: %s", data)
		}
	})
}
