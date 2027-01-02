package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
	"github.com/jedwards1230/scrim/internal/server"
)

// newAccountsHubWithCanvas starts an Accounts hub holding one private canvas,
// "desk", and points this process's hub token at the hub's admin token.
func newAccountsHubWithCanvas(t *testing.T) string {
	t.Helper()
	isolateStore(t)
	const admin = "cli-share-admin-token"
	idp := oidctest.New(t)
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
	hub, err := server.NewHub(cfg, server.HubOptions{PushToken: admin, AllowCIDRs: []string{"127.0.0.0/8"}, OIDC: &oidc.Config{
		IssuerURL: idp.Issuer(), ClientID: idp.ClientID(), ClientSecret: idp.ClientSecret(),
		RedirectURL:   "https://hub.test/auth/callback",
		SessionSecret: []byte("cli-share-test-session-secret-00"),
	}})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	if _, err := canvas.Create(cfg.CanvasesDir(), cfg.MetaDir(), "desk", "", "", "", canvas.Ref{Address: "admin"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canvas.Dir(cfg.CanvasesDir(), "desk"), "index.html"), []byte("<p>desk"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)
	t.Setenv(hubTokenEnv, admin)
	return ts.URL
}

func runCLI(args ...string) (code int, stdout, stderr string) {
	var o, e bytes.Buffer
	code = Run(args, &o, &e)
	return code, o.String(), e.String()
}

func mustRun(t *testing.T, args ...string) (stdout, stderr string) {
	t.Helper()
	code, stdout, stderr := runCLI(args...)
	if code != 0 {
		t.Fatalf("scrim %s = %d, want 0 (stderr: %s)", strings.Join(args, " "), code, stderr)
	}
	return stdout, stderr
}

// opens reports whether an anonymous visitor can open rawURL.
func opens(t *testing.T, rawURL string) bool {
	t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/html")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

var linkIDLine = regexp.MustCompile(`(?m)^link id: (\S+)$`)

// TestRotateShareLink is the rotation the verbs exist for: with two links live
// both open the canvas, and revoking the old one by id stops only that one.
func TestRotateShareLink(t *testing.T) {
	hub := newAccountsHubWithCanvas(t)
	if opens(t, hub+"/c/desk/") {
		t.Fatal("the canvas is readable without a link; the test would prove nothing")
	}

	share := func() (link, id string) {
		out, errOut := mustRun(t, "share", "desk", "--link", "--hub", hub)
		m := linkIDLine.FindStringSubmatch(errOut)
		if m == nil {
			t.Fatalf("stderr names no link id: %q", errOut)
		}
		link = strings.TrimSuffix(out, "\n")
		if !strings.HasPrefix(link, hub+"/c/desk/?k=") || strings.ContainsAny(link, " \n") {
			t.Fatalf("stdout = %q, want exactly the share URL", out)
		}
		if secret := strings.TrimPrefix(link, hub+"/c/desk/?k="); strings.Contains(errOut, secret) {
			t.Error("stderr repeats the link secret")
		}
		return link, m[1]
	}
	oldLink, oldID := share()
	newLink, newID := share()
	if !opens(t, oldLink) || !opens(t, newLink) {
		t.Fatal("a fresh share link does not open the canvas")
	}

	out, _ := mustRun(t, "grants", "desk", "--hub", hub)
	for _, want := range []string{"owner     admin\n", oldID + "  [viewer]", newID + "  [viewer]"} {
		if !strings.Contains(out, want) {
			t.Errorf("grants output %q missing %q", out, want)
		}
	}

	mustRun(t, "unshare", "desk", "--link-id", oldID, "--hub", hub)
	if opens(t, oldLink) {
		t.Error("the revoked link still opens the canvas")
	}
	if !opens(t, newLink) {
		t.Error("revoking the old link broke the new one")
	}

	code, _, errText := runCLI("unshare", "desk", "--link-id", oldID, "--hub", hub)
	if code != 1 || !strings.Contains(errText, "no matching grant") {
		t.Errorf("revoking it twice = %d, %q; want 1 and no matching grant", code, errText)
	}
}

func TestShareChangesRoleWithoutDuplicatingGrant(t *testing.T) {
	hub := newAccountsHubWithCanvas(t)
	for _, role := range []string{"editor", "contributor", "commenter", "viewer"} {
		mustRun(t, "share", "desk", "--group", "team", "--role", role, "--hub", hub)
		out, _ := mustRun(t, "grants", "desk", "--hub", hub)
		if strings.Count(out, "team") != 1 || !strings.Contains(out, "["+role+"]") {
			t.Fatalf("after --role %s: %s", role, out)
		}
	}
	if code, _, _ := runCLI("share", "desk", "--link", "--role", "editor", "--hub", hub); code == 0 {
		t.Fatal("minted an editor link")
	}
	for _, target := range []string{"--link", "--everyone"} {
		if code, _, err := runCLI("share", "desk", target, "--role", "contributor", "--hub", hub); code == 0 || !strings.Contains(err, "for users and groups only") {
			t.Errorf("%s contributor grant = %d, %q; want contributor refused", target, code, err)
		}
	}
}

// TestShareUnshareAddressableGrants covers the grants named by who they are for.
func TestShareUnshareAddressableGrants(t *testing.T) {
	hub := newAccountsHubWithCanvas(t)
	for _, tt := range []struct {
		name   string
		flags  []string
		listed string
	}{
		{name: "user", flags: []string{"--user", "bob@example.com"}, listed: "user      bob@example.com (pending"},
		{name: "group", flags: []string{"--group", "team/a b"}, listed: "group     team/a b  [viewer]"},
		{name: "everyone", flags: []string{"--everyone"}, listed: "everyone  [viewer]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tail := append(tt.flags, "--hub", hub)
			mustRun(t, append([]string{"share", "desk"}, tail...)...)
			if out, _ := mustRun(t, "grants", "desk", "--hub", hub); !strings.Contains(out, tt.listed) {
				t.Errorf("grants = %q, want %q listed", out, tt.listed)
			}
			mustRun(t, append([]string{"unshare", "desk"}, tail...)...)
			if out, _ := mustRun(t, "grants", "desk", "--hub", hub); out != "owner     admin\n" {
				t.Errorf("grants after unshare = %q, want the owner alone", out)
			}
		})
	}
}

// TestUnshareKeepsOtherKinds: a group can be called "everyone", or carry another
// grant's link id; removing one kind must leave the others alone.
func TestUnshareKeepsOtherKinds(t *testing.T) {
	hub := newAccountsHubWithCanvas(t)
	_, errOut := mustRun(t, "share", "desk", "--link", "--hub", hub)
	m := linkIDLine.FindStringSubmatch(errOut)
	if m == nil {
		t.Fatalf("stderr names no link id: %q", errOut)
	}
	linkID := m[1]
	mustRun(t, "share", "desk", "--group", linkID, "--hub", hub)
	mustRun(t, "share", "desk", "--group", "everyone", "--hub", hub)
	mustRun(t, "share", "desk", "--everyone", "--hub", hub)

	mustRun(t, "unshare", "desk", "--everyone", "--hub", hub)
	mustRun(t, "unshare", "desk", "--link-id", linkID, "--hub", hub)
	want := "owner     admin\ngroup     " + linkID + "  [viewer]\ngroup     everyone  [viewer]\n"
	if out, _ := mustRun(t, "grants", "desk", "--hub", hub); out != want {
		t.Errorf("grants = %q, want both groups kept: %q", out, want)
	}
}

// TestShareUsesTheStoredLogin: with one login and no --hub, a device shares its
// own canvas and is refused on someone else's.
func TestShareUsesTheStoredLogin(t *testing.T) {
	isolateStore(t)
	hub, mint := newOpenHub(t)
	push := func(id, token string) {
		dir := t.TempDir()
		src := config.Config{Dir: dir}
		if _, err := canvas.Create(src.CanvasesDir(), src.MetaDir(), id, "", "", "", canvas.Ref{}); err != nil {
			t.Fatal(err)
		}
		mustRun(t, "push", id, "--dir", dir, "--to", hub, "--token", token)
	}
	alice := mint("alice@example.com", "alice laptop")
	push("mine", alice)
	push("theirs", mint("bob@example.com", "bob laptop"))
	putCred(t, hub, alice, "alice@example.com")

	mustRun(t, "share", "mine", "--everyone")
	if out, _ := mustRun(t, "grants", "mine"); out != "owner     alice@example.com\neveryone  [viewer]\n" {
		t.Errorf("grants = %q", out)
	}
	if code, _, _ := runCLI("share", "theirs", "--link"); code != 1 {
		t.Errorf("sharing someone else's canvas = %d, want 1", code)
	}

	putCred(t, hub, "scrim_dev_revoked", "alice@example.com")
	if code, _, errText := runCLI("share", "mine", "--link"); code != 1 || !strings.Contains(errText, "run scrim login") {
		t.Errorf("a refused login = %d, %q; want 1 and the scrim login hint", code, errText)
	}
}

// TestUnshareLinkIDMayStartWithDash: link ids are base64url, so one can look
// like a flag; it must reach the hub intact in both spellings.
func TestUnshareLinkIDMayStartWithDash(t *testing.T) {
	isolateStore(t)
	var got string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()
	putCred(t, ts.URL, "tok", "a@example.com")
	for _, args := range [][]string{{"--link-id=-abc_DEF-123"}, {"--link-id", "-abc_DEF-123"}} {
		got = ""
		mustRun(t, append([]string{"unshare", "desk"}, args...)...)
		if want := "/api/canvases/desk/grants/-abc_DEF-123"; got != want {
			t.Errorf("%v: path = %q, want %q", args, got, want)
		}
	}
}

// TestShareUsageErrors: anything but one canvas and one grantee is refused
// before the store or the network is touched.
func TestShareUsageErrors(t *testing.T) {
	isolateStore(t)
	for _, args := range [][]string{
		{"share"}, {"share", "desk"}, {"share", "bad/id", "--link"}, {"share", "desk", "extra", "--link"},
		{"share", "desk", "--link", "--everyone"}, {"share", "desk", "--user", "a@b.c", "--group", "g"},
		{"grants"}, {"unshare"}, {"unshare", "desk"}, {"unshare", "desk", "--link-id", "x", "--everyone"},
	} {
		if code, _, _ := runCLI(args...); code != 2 {
			t.Errorf("scrim %s = %d, want 2", strings.Join(args, " "), code)
		}
	}
	if code, _, errText := runCLI("share", "desk", "--link"); code != 1 || !strings.Contains(errText, "not logged in") {
		t.Errorf("with no login = %d, %q; want 1 and not logged in", code, errText)
	}
}
