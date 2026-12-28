package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
)

// isolateSettings gives the test no settings, no logins and its own SCRIM_DIR.
// Port 1 can't be bound, so a verb that wrongly goes local fails instead of
// starting a daemon.
func isolateSettings(t *testing.T) (settingsFile, dir string) {
	t.Helper()
	isolateStore(t)
	settingsFile = filepath.Join(t.TempDir(), "scrim", "config.json")
	dir = t.TempDir()
	t.Setenv(settingsPathEnv, settingsFile)
	t.Setenv("SCRIM_DIR", dir)
	t.Setenv("SCRIM_PORT", "1")
	return settingsFile, dir
}

func TestConfigSetPublish(t *testing.T) {
	file, _ := isolateSettings(t)
	const hub = "https://hub.example"

	if out, _ := mustRun(t, "config"); out != "publish: local\n" {
		t.Errorf("default = %q", out)
	}
	for _, args := range [][]string{{"config", "set", "publish", "hub"}, {"config", "set", "publish", "hub", "--hub", hub}} {
		if code, _, stderr := runCLI(args...); code != 1 || !strings.Contains(stderr, "scrim login") {
			t.Errorf("%v without a login = %d, %q; want 1 and how to log in", args, code, stderr)
		}
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("a refused set wrote the settings (%v)", err)
	}

	putCred(t, hub, "tok", "alice@example.com")
	mustRun(t, "config", "set", "publish", "hub")
	if out, _ := mustRun(t, "config"); out != "publish: hub "+hub+"\n" {
		t.Errorf("after set = %q", out)
	}
	putCred(t, "https://other.example", "tok2", "alice@example.com")
	if code, _, stderr := runCLI("config", "set", "publish", "hub"); code != 1 || !strings.Contains(stderr, "--hub") {
		t.Errorf("two logins = %d, %q; want 1 and a mention of --hub", code, stderr)
	}
	mustRun(t, "config", "set", "publish", "hub", "--hub", "https://OTHER.example/")
	if out, _ := mustRun(t, "config"); out != "publish: hub https://other.example\n" {
		t.Errorf("after set --hub = %q", out)
	}

	// Local always works, also over a file that can't be read.
	if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runCLI("config"); code != 1 {
		t.Errorf("config with a broken file = %d, want 1", code)
	}
	mustRun(t, "config", "set", "publish", "local")
	if out, _ := mustRun(t, "config"); out != "publish: local\n" {
		t.Errorf("after set local = %q", out)
	}

	for _, args := range [][]string{
		{"config", "get"}, {"config", "--hub", hub}, {"config", "set", "publish"},
		{"config", "set", "publish", "nowhere"}, {"config", "set", "publish", "local", "--hub", hub},
	} {
		if code, _, _ := runCLI(args...); code != 2 {
			t.Errorf("%v = %d, want 2", args, code)
		}
	}
}

// TestPublishToHubByDefault runs the everyday verbs against a real hub.
func TestPublishToHubByDefault(t *testing.T) {
	_, dir := isolateSettings(t)
	hub, mint := newOpenHub(t)
	if code, out, stderr := loginStdin(t, hub, mint("alice@example.com", "laptop")); code != 0 || !strings.Contains(out, "scrim config set publish hub") {
		t.Fatalf("login = %d, %q, %q; want the publish hint", code, out, stderr)
	}
	mustRun(t, "config", "set", "publish", "hub")

	url := hub + "/c/report/"
	out, stderr := mustRun(t, "add", "report", "--title", "Report")
	canvasDir := filepath.Join(dir, "canvases", "report")
	if out != canvasDir+"\n"+url+"\n" {
		t.Errorf("add printed %q, want the directory and %s", out, url)
	}
	if !strings.Contains(stderr, "scrim push report") || !strings.Contains(stderr, "owner: alice@example.com") {
		t.Errorf("add stderr = %q, want the owner and the push to run", stderr)
	}
	if err := os.WriteFile(filepath.Join(canvasDir, "index.html"), []byte("<p>hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, _ := mustRun(t, "push", "report"); out != url+"\n" {
		t.Errorf("push printed %q, want %s", out, url)
	}
	if out, _ := mustRun(t, "link", "report"); out != url+"\n" {
		t.Errorf("link printed %q, want %s", out, url)
	}
	if out, _ := mustRun(t, "link"); out != hub+"/\n" {
		t.Errorf("link without an id printed %q, want the hub", out)
	}
	if code, out, stderr := runCLI("link", "never-pushed"); code != 1 || out != "" || !strings.Contains(stderr, "scrim push never-pushed") {
		t.Errorf("link to a missing canvas = %d, %q, %q", code, out, stderr)
	}

	file := filepath.Join(t.TempDir(), "notes.md")
	if err := os.WriteFile(file, []byte("# Notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, _ := mustRun(t, "post", file, "--id", "notes"); !strings.HasPrefix(out, hub+"/c/notes/") {
		t.Errorf("post printed %q, want a URL on %s", out, hub)
	}

	info, err := canvas.Get(filepath.Join(dir, "canvases"), filepath.Join(dir, "meta"), "report")
	if err != nil || info.Title != "Report" {
		t.Errorf("local copy = %+v, %v; want the title for a later push", info, err)
	}
}

// TestAddHubRetriesAfterALocalFailure: when only the local half fails, add says
// so, and running it again finishes the job.
func TestAddHubRetriesAfterALocalFailure(t *testing.T) {
	_, dir := isolateSettings(t)
	hub, mint := newOpenHub(t)
	putCred(t, hub, mint("alice@example.com", "laptop"), "alice@example.com")
	mustRun(t, "config", "set", "publish", "hub")
	blocker := filepath.Join(dir, "canvases")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, stderr := runCLI("add", "report"); code != 1 || out != "" || !strings.Contains(stderr, "on the hub at "+hub+"/c/report/") {
		t.Fatalf("add = %d, %q, %q; want 1 and where the canvas is", code, out, stderr)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "add", "report")
}

// TestAddHubLostReply: no answer from the hub doesn't mean no canvas there, but
// a refusal does.
func TestAddHubLostReply(t *testing.T) {
	isolateSettings(t)
	var refuse atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if refuse.Load() {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		panic(http.ErrAbortHandler) // drops the connection
	}))
	t.Cleanup(ts.Close)
	putCred(t, ts.URL, "tok", "alice@example.com")
	mustRun(t, "config", "set", "publish", "hub")
	const hint = "may have created it anyway"
	if code, _, stderr := runCLI("add", "report"); code != 1 || !strings.Contains(stderr, hint) {
		t.Errorf("lost reply = %d, %q; want 1 and %q", code, stderr, hint)
	}
	refuse.Store(true)
	if code, _, stderr := runCLI("add", "report"); code != 1 || strings.Contains(stderr, hint) {
		t.Errorf("refusal = %d, %q; want 1 without %q", code, stderr, hint)
	}
}

// TestPublishHubNormalizesAHandEditedURL: the URL is a prefix for API calls and
// links, so a trailing slash must not survive.
func TestPublishHubNormalizesAHandEditedURL(t *testing.T) {
	isolateSettings(t)
	putCred(t, "https://hub.example", "tok", "alice@example.com")
	for raw, want := range map[string]string{"HTTPS://Hub.example/": "https://hub.example", "hub.example": ""} {
		if err := saveSettings(settings{PublishHub: raw}); err != nil {
			t.Fatal(err)
		}
		if got, err := publishHub(); got != want || (err != nil) != (want == "") {
			t.Errorf("publishHub with %q = %q, %v; want %q", raw, got, err, want)
		}
	}
}

// TestPublishDefaultFailsClosed proves a missing login or unreadable settings
// stop every verb instead of leaving the page on this machine.
func TestPublishDefaultFailsClosed(t *testing.T) {
	const hub = "https://hub.example"
	file := filepath.Join(t.TempDir(), "notes.md")
	if err := os.WriteFile(file, []byte("# Notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ settings, want string }{
		"no login":        {`{"publish_hub": "` + hub + `"}`, "scrim login --hub " + hub},
		"broken settings": {`{"publish_hub": `, "reading scrim's settings"},
	} {
		t.Run(name, func(t *testing.T) {
			settingsFile, dir := isolateSettings(t)
			// An ambient token is no substitute for the login.
			t.Setenv(hubTokenEnv, "ambient")
			if err := os.MkdirAll(filepath.Dir(settingsFile), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(settingsFile, []byte(tc.settings), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"add", "x"}, {"post", file}, {"push", "x"}, {"link", "x"}, {"config"}} {
				if code, _, stderr := runCLI(args...); code != 1 || !strings.Contains(stderr, tc.want) {
					t.Errorf("%v = %d, %q; want 1 and %q", args, code, stderr, tc.want)
				}
			}
			if canvas.Exists(config.Config{Dir: dir}.CanvasesDir(), "x") {
				t.Error("a refused add left a local canvas")
			}
		})
	}
}

func TestPublishTarget(t *testing.T) {
	isolateSettings(t)
	const hub = "https://hub.example"
	putCred(t, hub, "tok", "alice@example.com")
	mustRun(t, "config", "set", "publish", "hub")
	for _, tc := range []struct {
		to    string
		local bool
		want  string
	}{
		{"", false, hub},
		{"", true, ""},
		{"https://other.example", false, "https://other.example"},
	} {
		if got, err := publishTarget(tc.to, tc.local); err != nil || got != tc.want {
			t.Errorf("publishTarget(%q, %v) = %q, %v; want %q", tc.to, tc.local, got, err, tc.want)
		}
	}
	for _, args := range [][]string{{"post", "f.md", "--local", "--to", hub}, {"mcp", "--local", "--hub", hub}} {
		if code, _, stderr := runCLI(args...); code != 2 || !strings.Contains(stderr, "exclude each other") {
			t.Errorf("%v = %d, %q; want a usage error", args, code, stderr)
		}
	}
}

// TestMcpPublishHubIgnoresAmbientAttestor: stdin is empty under go test, so the
// stdio server starts, sees the end of input and exits 0. One that refuses its
// credential exits 2.
func TestMcpPublishHubIgnoresAmbientAttestor(t *testing.T) {
	isolateSettings(t)
	const hub = "https://hub.example"
	putCred(t, hub, "tok", "alice@example.com")
	mustRun(t, "config", "set", "publish", "hub")
	t.Setenv(attestorTokenEnv, "ambient-attestor")
	if code, _, stderr := runCLI("mcp"); code != 0 {
		t.Errorf("mcp = %d, %q; want it to start with the stored login", code, stderr)
	}
	if code, _, stderr := runCLI("mcp", "--hub", hub); code != 2 || !strings.Contains(stderr, "attestor") {
		t.Errorf("mcp --hub = %d, %q; want the attestor refused as before", code, stderr)
	}
}

func TestLogoutWarnsAboutThePublishHub(t *testing.T) {
	isolateSettings(t)
	hub, mint := newOpenHub(t)
	if code, _, stderr := loginStdin(t, hub, mint("alice@example.com", "laptop")); code != 0 {
		t.Fatal(stderr)
	}
	mustRun(t, "config", "set", "publish", "hub")
	if _, stderr := mustRun(t, "logout"); !strings.Contains(stderr, "scrim config set publish local") {
		t.Errorf("logout stderr = %q, want a warning about the publish setting", stderr)
	}
}

// TestStoredLogin covers the MCP push tool's credential: the stored login only,
// never SCRIM_PUSH_TOKEN.
func TestStoredLogin(t *testing.T) {
	isolateSettings(t)
	const hub = "https://hub.example"
	t.Setenv(hubTokenEnv, "ambient")
	if _, _, err := storedLogin(hub); err == nil || !strings.Contains(err.Error(), "scrim login") {
		t.Errorf("no login: err = %v", err)
	}
	putCred(t, hub, "tok", "alice@example.com")
	for _, to := range []string{"", hub + "/"} {
		if gotHub, tok, err := storedLogin(to); err != nil || gotHub != hub || tok != "tok" {
			t.Errorf("storedLogin(%q) = %q, %q, %v", to, gotHub, tok, err)
		}
	}
	if _, tok, err := storedLogin("https://evil.example"); err == nil || tok != "" {
		t.Errorf("another hub got token %q, err %v", tok, err)
	}
}
