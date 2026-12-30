package mcpserver

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/config"
	scrimserver "github.com/jedwards1230/scrim/internal/server"
)

func deletedSession(t *testing.T, retention time.Duration) func(name string, args map[string]any) (string, map[string]any, bool) {
	t.Helper()
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
	hub, err := scrimserver.NewHub(cfg, scrimserver.HubOptions{PushToken: "deleted-push-token", DeletedRetention: retention})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)
	session := connectInMemory(t, NewServer(cfg, "test", &HubTarget{BaseURL: ts.URL, PublicBaseURL: "https://hub.test", Token: "deleted-push-token"}))
	return func(name string, args map[string]any) (string, map[string]any, bool) {
		t.Helper()
		res := callToolRaw(t, session, name, args)
		sc, _ := res.StructuredContent.(map[string]any)
		return mustText(t, res), sc, res.IsError
	}
}

// TestDeletedTools: an agent can put back what it removed, and is told when it
// can't.
func TestDeletedTools(t *testing.T) {
	call := deletedSession(t, 30*24*time.Hour)
	ok := func(name string, args map[string]any) (string, map[string]any) {
		t.Helper()
		text, sc, failed := call(name, args)
		if failed {
			t.Fatalf("%s: %s", name, text)
		}
		return text, sc
	}
	ok("add", map[string]any{"id": "notes", "title": "Sample notes"})
	ok("write_file", map[string]any{"id": "notes", "path": "index.html", "content": "<p>kept"})

	text, rm := ok("rm", map[string]any{"id": "notes"})
	id, _ := rm["deleted_id"].(string)
	until, err := time.Parse(time.RFC3339, rm["restorable_until"].(string))
	if days := time.Until(until).Hours() / 24; id == "" || err != nil || days < 29.9 || days > 30.1 {
		t.Fatalf("rm = %v, %v", rm, err)
	}
	if !strings.Contains(text, until.UTC().Format(time.DateOnly)) || !strings.Contains(text, id) {
		t.Errorf("rm says %q", text)
	}

	text, list := ok("list_deleted", nil)
	items := list["deleted"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["deleted_id"] != id || !strings.Contains(text, "Sample notes") {
		t.Fatalf("list_deleted = %v, %q", list, text)
	}

	ok("add", map[string]any{"id": "notes"})
	if text, _, failed := call("restore_deleted", map[string]any{"deleted_id": id}); !failed || !strings.Contains(text, "another canvas has this address") {
		t.Errorf("restoring over another canvas = %q, failed %v", text, failed)
	}
	_, back := ok("restore_deleted", map[string]any{"deleted_id": id, "new_id": "notes-2"})
	if back["id"] != "notes-2" || back["url"] != "https://hub.test/c/notes-2/" {
		t.Errorf("restore_deleted = %v", back)
	}
	if text, _ := ok("read_file", map[string]any{"id": "notes-2", "path": "index.html"}); !strings.Contains(text, "<p>kept") {
		t.Errorf("restored file = %q", text)
	}
	if _, list := ok("list_deleted", nil); len(list["deleted"].([]any)) != 0 {
		t.Errorf("still listed after the restore: %v", list)
	}
	if text, _, failed := call("restore_deleted", map[string]any{"deleted_id": id}); !failed {
		t.Errorf("restored twice: %q", text)
	}
	for _, args := range []map[string]any{{"deleted_id": ""}, {"deleted_id": "x", "new_id": "../up"}} {
		if text, _, failed := call("restore_deleted", args); !failed {
			t.Errorf("restore_deleted(%v) = %q", args, text)
		}
	}
}

func TestRmWithoutRecentlyDeleted(t *testing.T) {
	call := deletedSession(t, 0)
	call("add", map[string]any{"id": "notes"})
	text, rm, failed := call("rm", map[string]any{"id": "notes"})
	if failed || text != "removed notes" || len(rm) != 1 {
		t.Errorf("rm = %q, %v", text, rm)
	}
}

// TestNoPermanentDeleteTool: nothing an agent is offered removes a deleted canvas
// for good, and the local daemon, which keeps none, offers nothing at all.
func TestNoPermanentDeleteTool(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: 7799}
	for _, hub := range []*HubTarget{nil, {BaseURL: "http://127.0.0.1:7788", Token: "tok"}} {
		var got []string
		for tool, err := range connectInMemory(t, NewServer(cfg, "test", hub)).Tools(context.Background(), nil) {
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(tool.Name, "deleted") || strings.Contains(tool.Name, "purge") {
				got = append(got, tool.Name)
			}
		}
		want := "list_deleted restore_deleted"
		if hub == nil {
			want = ""
		}
		if strings.Join(got, " ") != want {
			t.Errorf("hub %v: %v, want %q", hub != nil, got, want)
		}
	}
}
