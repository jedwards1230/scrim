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

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
	"github.com/jedwards1230/scrim/internal/pushclient"
	"github.com/jedwards1230/scrim/internal/server"
)

// TestCmdPushReportsOwnership pushes a real local canvas to a real in-process
// hub with the admin token and checks the contract scripts and humans each
// rely on: stdout is EXACTLY the URL line, and stderr names the owner, says who
// can see it, and -- only on a hub that enforces visibility -- warns that no
// signed-in person can. On the OIDC (Accounts) hub the admin token creates
// nothing, so there it pushes over an existing legacy admin-owned canvas -- the
// recovery case the warning is for.
func TestCmdPushReportsOwnership(t *testing.T) {
	tests := []struct {
		name        string
		oidc        bool
		wantVisible string
		wantWarning bool
	}{
		{name: "OIDC hub warns", oidc: true, wantVisible: "visible to: no signed-in person", wantWarning: true},
		{name: "non-OIDC hub does not warn", oidc: false, wantVisible: "visible to: anyone allowed to browse this hub"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const token = "cli-push-token"
			opts := server.HubOptions{PushToken: token}
			if tt.oidc {
				idp := oidctest.New(t)
				opts.OIDC = &oidc.Config{
					IssuerURL: idp.Issuer(), ClientID: idp.ClientID(), ClientSecret: idp.ClientSecret(),
					RedirectURL:   "https://hub.test/auth/callback",
					SessionSecret: []byte("cli-ownership-test-session-secret"),
				}
			}
			hubCfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
			hub, err := server.NewHub(hubCfg, opts)
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			if tt.oidc {
				if _, err := canvas.Create(hubCfg.CanvasesDir(), hubCfg.MetaDir(), "report", "", "", "", canvas.Ref{Address: "admin"}); err != nil {
					t.Fatal(err)
				}
			}
			ts := httptest.NewServer(hub.Handler())
			t.Cleanup(ts.Close)

			src := config.Config{Dir: t.TempDir()}
			if _, err := canvas.Create(src.CanvasesDir(), src.MetaDir(), "report", "", "", "", canvas.Ref{}); err != nil {
				t.Fatal(err)
			}

			var stdout, stderr bytes.Buffer
			args := []string{"report", "--dir", src.Dir, "--to", ts.URL, "--token", token}
			if code := cmdPush(args, &stdout, &stderr); code != 0 {
				t.Fatalf("cmdPush = %d, want 0 (stderr: %s)", code, stderr.String())
			}
			if want := ts.URL + "/c/report/\n"; stdout.String() != want {
				t.Errorf("stdout = %q, want exactly the URL line %q", stdout.String(), want)
			}
			errText := stderr.String()
			for _, want := range []string{"owner: admin\n", tt.wantVisible} {
				if !strings.Contains(errText, want) {
					t.Errorf("stderr %q missing %q", errText, want)
				}
			}
			hasWarning := strings.Contains(errText, "warning: owned by the hub admin token")
			if hasWarning != tt.wantWarning {
				t.Errorf("stderr warning present = %v, want %v:\n%s", hasWarning, tt.wantWarning, errText)
			}
			if tt.wantWarning && !strings.Contains(errText, ts.URL+"/tokens") {
				t.Errorf("warning does not point at the hub's /tokens page:\n%s", errText)
			}
		})
	}
}

func TestReportOwnership(t *testing.T) {
	userOwned := apiclient.NewVisibility(true, "alice@example.com", nil)
	adminOwned := apiclient.NewVisibility(true, "admin", nil)
	tests := []struct {
		name        string
		res         pushclient.Result
		last        string
		wantOut     string
		wantWarning bool
	}{
		{
			name:    "user-owned",
			res:     pushclient.Result{Owner: "alice@example.com", Visibility: &userOwned},
			wantOut: "owner: alice@example.com\nvisible to: only alice@example.com\n",
		},
		{
			name:        "admin-owned on an enforcing hub",
			res:         pushclient.Result{Owner: "admin", Visibility: &adminOwned},
			wantOut:     "owner: admin\nvisible to: no signed-in person (owned by the hub admin token and not shared)\n",
			wantWarning: true,
		},
		{name: "legacy hub reports nothing", res: pushclient.Result{URL: "u"}},
		{
			name: "unchanged report is not repeated",
			res:  pushclient.Result{Owner: "alice@example.com", Visibility: &userOwned},
			last: "owner: alice@example.com\nvisible to: only alice@example.com\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			reportOwnership(&buf, "https://hub.example", tt.res, tt.last)
			got := buf.String()
			if !strings.HasPrefix(got, tt.wantOut) || (tt.wantOut == "" && got != "") {
				t.Errorf("output = %q, want prefix %q", got, tt.wantOut)
			}
			if has := strings.Contains(got, "warning: "); has != tt.wantWarning {
				t.Errorf("warning present = %v, want %v: %q", has, tt.wantWarning, got)
			}
		})
	}
}

// TestCmdPushAdminCreateRefusedOnAccountsHub: on an Accounts hub the admin push
// token cannot create a canvas, and scrim push says what to do instead.
func TestCmdPushAdminCreateRefusedOnAccountsHub(t *testing.T) {
	const token = "cli-push-token"
	idp := oidctest.New(t)
	opts := server.HubOptions{PushToken: token, OIDC: &oidc.Config{
		IssuerURL: idp.Issuer(), ClientID: idp.ClientID(), ClientSecret: idp.ClientSecret(),
		RedirectURL:   "https://hub.test/auth/callback",
		SessionSecret: []byte("cli-ownership-test-session-secret"),
	}}
	hub, err := server.NewHub(config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}, opts)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	src := config.Config{Dir: t.TempDir()}
	if _, err := canvas.Create(src.CanvasesDir(), src.MetaDir(), "fresh", "", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := cmdPush([]string{"fresh", "--dir", src.Dir, "--to", ts.URL, "--token", token}, &stdout, &stderr); code == 0 {
		t.Fatalf("cmdPush of a new canvas with the admin token = 0, want a failure (stdout %q)", stdout.String())
	}
	if !strings.Contains(stderr.String(), "403") || !strings.Contains(stderr.String(), "scrim login") {
		t.Errorf("stderr = %q, want the 403 and the scrim login hint", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want nothing on a refused push", stdout.String())
	}
}

func TestCmdPushRequiresReviewedVersionWithEditors(t *testing.T) {
	const token = "cli-push-token"
	hubCfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", NoAuth: true}
	hub, err := server.NewHub(hubCfg, server.HubOptions{PushToken: token})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()
	src := config.Config{Dir: t.TempDir()}
	dir, err := canvas.Create(src.CanvasesDir(), src.MetaDir(), "report", "", "", "", canvas.Ref{})
	if err != nil {
		t.Fatal(err)
	}
	store := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	push := func(want int, msg string, extra ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		args := append([]string{"report", "--dir", src.Dir, "--to", ts.URL, "--token", token}, extra...)
		if code := cmdPush(args, &stdout, &stderr); code != want || !strings.Contains(stderr.String(), msg) || (want != 0 && stdout.Len() != 0) {
			t.Fatalf("push %v: %d %q %q", extra, code, stdout.String(), stderr.String())
		}
	}
	store("initial")
	push(0, "")
	if err := canvas.AddGrant(hubCfg.MetaDir(), "report", canvas.Grant{Kind: canvas.GrantEveryone, Role: canvas.RoleEditor}); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/canvases/report/files/index.html", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	response, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	v := pushclient.Version(response)
	if v == "" {
		t.Fatal("no read version")
	}
	store("reviewed")
	push(1, "--expected-version")
	push(1, "--expected-version", "--watch")
	push(0, "", "--expected-version", v)
	store("late")
	push(1, "409", "--expected-version", v)
	got, err := os.ReadFile(filepath.Join(hubCfg.CanvasesDir(), "report", "index.html"))
	if err != nil || string(got) != "reviewed" {
		t.Fatalf("stale CLI push changed canvas: %q, %v", got, err)
	}
}
