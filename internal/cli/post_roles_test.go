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

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
	"github.com/jedwards1230/scrim/internal/pushclient"
	"github.com/jedwards1230/scrim/internal/server"
)

// TestCmdPostRespectsRoles: posting to a hub canvas goes through the hub's own
// role check and, once anyone may edit the canvas, its reviewed-version check.
func TestCmdPostRespectsRoles(t *testing.T) {
	isolateStore(t)
	idp := oidctest.New(t)
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
	if err := os.MkdirAll(cfg.MetaDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	accounts := account.New(cfg.MetaDir())
	devices := device.New(cfg.MetaDir(), device.DefaultIdleTTL, device.DefaultMaxLifetime)
	tokens := map[string]string{}
	for _, who := range []string{"owner", "editor", "commenter", "viewer", "stranger"} {
		email := who + "@example.com"
		if _, _, err := accounts.Upsert(account.Profile{Subject: "sub-" + who, Email: email, EmailVerified: true}); err != nil {
			t.Fatal(err)
		}
		tok, _, err := devices.Mint(who+"-cli", email, "sub-"+who)
		if err != nil {
			t.Fatal(err)
		}
		tokens[who] = tok
	}
	hub, err := server.NewHub(cfg, server.HubOptions{PushToken: "roles-admin-token", OIDC: &oidc.Config{
		IssuerURL: idp.Issuer(), ClientID: idp.ClientID(), ClientSecret: idp.ClientSecret(),
		RedirectURL:   "https://hub.test/auth/callback",
		SessionSecret: []byte("cli-post-test-session-secret-000"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	file := filepath.Join(canvas.Dir(cfg.CanvasesDir(), "report"), "notes.md")
	content := func() string {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	// post posts body as who and checks the outcome: "" is success, anything
	// else must be in the error, with the canvas left as it was.
	post := func(who, body, wantErr string, extra ...string) {
		t.Helper()
		before := ""
		if wantErr != "" {
			before = content()
		}
		var out, errb bytes.Buffer
		args := append([]string{"-", "--name", "notes.md", "--id", "report", "--to", ts.URL, "--token", tokens[who]}, extra...)
		code := cmdPost(args, strings.NewReader(body), &out, &errb)
		if wantErr == "" {
			if code != 0 || content() != body {
				t.Fatalf("%s: post %v = %d, content %q (%s)", who, extra, code, content(), errb.String())
			}
			return
		}
		if code != 1 || out.Len() != 0 || !strings.Contains(errb.String(), wantErr) {
			t.Errorf("%s: post %v = %d, stdout %q, stderr %q; want %q", who, extra, code, out.String(), errb.String(), wantErr)
		}
		if content() != before {
			t.Errorf("%s: a refused post changed the canvas to %q", who, content())
		}
	}
	version := func() string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/canvases/report/files/notes.md", nil)
		req.Header.Set("Authorization", "Bearer "+tokens["owner"])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		return pushclient.Version(resp)
	}
	grant := func(who, role string) {
		t.Helper()
		if err := canvas.AddGrant(cfg.MetaDir(), "report", canvas.Grant{Kind: canvas.GrantUser, Target: who + "@example.com", Role: role}); err != nil {
			t.Fatal(err)
		}
	}

	post("owner", "one", "")
	grant("viewer", canvas.RoleViewer)
	grant("commenter", canvas.RoleCommenter)
	// Shared for reading only: the owner reposts as before, nobody else can.
	post("owner", "two", "")
	for _, who := range []string{"viewer", "commenter", "stranger", "editor"} {
		post(who, "not mine", "403")
	}

	grant("editor", canvas.RoleEditor)
	reviewed := version()
	for _, who := range []string{"owner", "editor"} {
		post(who, "unreviewed", "--expected-version")
	}
	// Knowing the version is no substitute for the role.
	for _, who := range []string{"viewer", "commenter", "stranger"} {
		post(who, "not mine", "403", "--expected-version", reviewed)
	}
	post("editor", "three", "", "--expected-version", reviewed)
	post("owner", "stale", "409", "--expected-version", reviewed)
	post("owner", "four", "", "--expected-version", version())
	if owner, _, err := canvas.LoadOwnerGrants(cfg.MetaDir(), "report"); err != nil || owner.Address != "owner@example.com" {
		t.Errorf("owner after an editor's post = %v, %v", owner, err)
	}

	// A reviewed version doesn't switch off the collision check.
	if err := os.WriteFile(filepath.Join(filepath.Dir(file), "index.html"), []byte("page"), 0o600); err != nil {
		t.Fatal(err)
	}
	post("editor", "over a page", "already exists", "--expected-version", version())
}
