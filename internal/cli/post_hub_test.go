package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/server"
)

func postTo(url, token string) (stdout, stderr string, code int) {
	var out, errb bytes.Buffer
	code = cmdPost([]string{"-", "--name", "notes.md", "--id", "report", "--to", url, "--token", token}, strings.NewReader("mine"), &out, &errb)
	return out.String(), errb.String(), code
}

// TestCmdPostNeedsNoReadAccess: a device may write to an Open hub it may not
// read, because of --read-token or --allow, so a post must not need a read.
func TestCmdPostNeedsNoReadAccess(t *testing.T) {
	isolateStore(t)
	for name, opts := range map[string]server.HubOptions{
		"read token":    {PushToken: "admin-token", ReadToken: "read-token"},
		"outside allow": {PushToken: "admin-token", AllowCIDRs: []string{"203.0.113.0/24"}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
			tok, _, err := device.New(cfg.MetaDir(), device.DefaultIdleTTL, device.DefaultMaxLifetime).Mint("laptop", "me@example.com", "")
			if err != nil {
				t.Fatal(err)
			}
			hub, err := server.NewHub(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(hub.Handler())
			defer ts.Close()
			for range 2 {
				if out, errText, code := postTo(ts.URL, tok); code != 0 || out != ts.URL+"/c/report/\n" {
					t.Fatalf("post = %d, %q (%s)", code, out, errText)
				}
			}
			req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/canvases", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
				t.Errorf("reading the hub with the device token = %d; it must stay refused", resp.StatusCode)
			}
		})
	}
}

// TestCmdPostToAnOlderHub: a hub without the guarded request must not be given
// an unguarded one.
func TestCmdPostToAnOlderHub(t *testing.T) {
	isolateStore(t)
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
	hub, err := server.NewHub(cfg, server.HubOptions{PushToken: "admin-token"})
	if err != nil {
		t.Fatal(err)
	}
	old := http.NewServeMux()
	old.Handle("POST /api/push/{id}", hub.Handler())
	old.Handle("GET /api/", hub.Handler())
	ts := httptest.NewServer(old)
	defer ts.Close()

	dir, err := canvas.Create(cfg.CanvasesDir(), cfg.MetaDir(), "report", "Theirs", "", "", canvas.Ref{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errText, code := postTo(ts.URL, "admin-token"); code != 1 || !strings.Contains(errText, "too old") || !strings.Contains(errText, "report") {
		t.Errorf("post = %d, %q", code, errText)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "notes.md")); string(data) != "theirs" {
		t.Errorf("the canvas changed to %q", data)
	}

	redirect := httptest.NewServer(http.RedirectHandler(ts.URL+"/api/push/report", http.StatusMovedPermanently))
	defer redirect.Close()
	if _, errText, code := postTo(redirect.URL, "admin-token"); code != 1 || !strings.Contains(errText, "redirects") {
		t.Errorf("post through a redirect = %d, %q", code, errText)
	}
}
