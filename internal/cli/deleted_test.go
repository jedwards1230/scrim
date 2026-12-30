package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/server"
)

func TestDeletedAndRestore(t *testing.T) {
	isolateStore(t)
	const admin = "cli-deleted-admin-token"
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
	hub, err := server.NewHub(cfg, server.HubOptions{PushToken: admin, AllowCIDRs: []string{"127.0.0.0/8"}, DeletedRetention: 30 * 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)
	t.Setenv(hubTokenEnv, admin)
	client := apiclient.NewHub(ts.URL, admin)
	create := func(title string) {
		t.Helper()
		if _, err := client.CreateCanvas(t.Context(), "desk", title, "", ""); err != nil {
			t.Fatal(err)
		}
	}

	if out, _ := mustRun(t, "deleted", "--hub", ts.URL); out != "no deleted canvases\n" {
		t.Errorf("deleted on a new hub = %q", out)
	}
	create("Sample desk")
	if err := client.DeleteCanvas(t.Context(), "desk"); err != nil {
		t.Fatal(err)
	}
	out, _ := mustRun(t, "deleted", "--hub", ts.URL)
	cols := strings.Split(strings.TrimSpace(out), "\t")
	if len(cols) != 4 || cols[1] != "desk" || cols[2] != "Sample desk" || !strings.Contains(cols[3], time.Now().Add(30*24*time.Hour).Format(time.DateOnly)) {
		t.Fatalf("deleted = %q", out)
	}

	create("Another")
	if code, stdout, stderr := runCLI("restore", cols[0], "--hub", ts.URL); code != 1 || stdout != "" ||
		!strings.Contains(stderr, "another canvas has this address now") || strings.Contains(stderr, "{") {
		t.Errorf("restore over another canvas = %d, %q, %q", code, stdout, stderr)
	}
	out, stderr := mustRun(t, "restore", cols[0], "--id", "desk-2", "--hub", ts.URL)
	if out != ts.URL+"/c/desk-2/\n" || !strings.Contains(stderr, "share links are off") {
		t.Errorf("restore = %q, %q", out, stderr)
	}
	if code, _, stderr := runCLI("restore", cols[0], "--hub", ts.URL); code != 1 || !strings.Contains(stderr, "no such deleted canvas") {
		t.Errorf("restoring twice = %d, %q", code, stderr)
	}
	for _, args := range [][]string{{"restore"}, {"restore", "a", "b"}, {"restore", "a", "--id", "../up"}, {"deleted", "x"}} {
		if code, _, _ := runCLI(args...); code != 2 {
			t.Errorf("scrim %s = %d, want 2", strings.Join(args, " "), code)
		}
	}

	t.Setenv(hubTokenEnv, "not-the-token")
	if code, _, stderr := runCLI("deleted", "--hub", ts.URL); code != 1 || !strings.Contains(stderr, hubTokenEnv) {
		t.Errorf("with a refused token = %d, %q", code, stderr)
	}
}

func TestDeletedOnAnOlderHub(t *testing.T) {
	isolateStore(t)
	ts := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(ts.Close)
	t.Setenv(hubTokenEnv, "any-token")
	if code, _, stderr := runCLI("deleted", "--hub", ts.URL); code != 1 || !strings.Contains(stderr, "does not keep deleted canvases") {
		t.Errorf("deleted = %d, %q", code, stderr)
	}
}
