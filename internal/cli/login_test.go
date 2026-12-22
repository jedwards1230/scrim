package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/credstore"
	"github.com/jedwards1230/scrim/internal/server"
)

// TestMain points the credential store (and the user config dir it would
// otherwise default to) at a throwaway directory for the whole package, so no
// test -- including ones written before the store existed that run push or
// mcp -- can read or write a developer's real login. Tests that care about the
// store's contents still call isolateStore for a fresh, per-test file.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "scrim-cli-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for k, v := range map[string]string{
		credStorePathEnv:  filepath.Join(dir, "credentials.json"),
		"XDG_CONFIG_HOME": filepath.Join(dir, "xdg"),
		"HOME":            filepath.Join(dir, "home"),
		"AppData":         filepath.Join(dir, "appdata"),
	} {
		_ = os.Setenv(k, v)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// isolateStore gives the test its own empty credential file and clears any
// ambient SCRIM_PUSH_TOKEN, returning the file's path.
func isolateStore(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scrim", "credentials.json")
	t.Setenv(credStorePathEnv, path)
	t.Setenv(hubTokenEnv, "")
	return path
}

// putCred stores a login for hub directly (no hub round trip).
func putCred(t *testing.T, hub, token, account string) {
	t.Helper()
	st, err := openCredStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put(hub, credstore.Credential{Token: token, Account: account, DeviceID: "dev-" + token, DeviceName: "test device"}); err != nil {
		t.Fatal(err)
	}
}

// TestResolveHubTokenPrecedence is the documented precedence matrix: an
// explicit flag beats SCRIM_PUSH_TOKEN beats the stored login, and an explicit
// token that shadows a DIFFERENT stored login for the same hub says so on
// stderr (one that matches it, or a login for another hub, does not).
func TestResolveHubTokenPrecedence(t *testing.T) {
	const hub = "https://hub.example"
	tests := []struct {
		name       string
		flag       string // "" = flag not set
		env        string
		store      string // token stored for hub, "" = none
		storeOther bool   // store the token for a different hub instead
		wantToken  string
		wantSource tokenSource
		wantWarn   bool
	}{
		{name: "nothing", wantToken: ""},
		{name: "store only", store: "st", wantToken: "st", wantSource: sourceStore},
		{name: "env only", env: "ev", wantToken: "ev", wantSource: sourceEnv},
		{name: "flag only", flag: "fl", wantToken: "fl", wantSource: sourceFlag},
		{name: "env beats store, warns", env: "ev", store: "st", wantToken: "ev", wantSource: sourceEnv, wantWarn: true},
		{name: "flag beats store, warns", flag: "fl", store: "st", wantToken: "fl", wantSource: sourceFlag, wantWarn: true},
		{name: "flag beats env and store", flag: "fl", env: "ev", store: "st", wantToken: "fl", wantSource: sourceFlag, wantWarn: true},
		{name: "flag beats env, no store, no warning", flag: "fl", env: "ev", wantToken: "fl", wantSource: sourceFlag},
		{name: "env equal to stored login, no warning", env: "st", store: "st", wantToken: "st", wantSource: sourceEnv},
		{name: "login for another hub is not used", store: "st", storeOther: true, wantToken: ""},
		{name: "login for another hub is not shadowed", env: "ev", store: "st", storeOther: true, wantToken: "ev", wantSource: sourceEnv},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateStore(t)
			if tt.store != "" {
				target := hub
				if tt.storeOther {
					target = "https://other.example"
				}
				putCred(t, target, tt.store, "alice@example.com")
			}
			var stderr bytes.Buffer
			// A trailing slash and upper-case host still find the login:
			// the store keys on the normalized URL.
			got, err := resolveHubToken("HTTPS://Hub.Example/", tt.flag, tt.flag != "", tt.env, &stderr)
			if err != nil {
				t.Fatal(err)
			}
			if got.token != tt.wantToken || (tt.wantToken != "" && got.source != tt.wantSource) {
				t.Errorf("resolveHubToken = %+v, want token %q from %q", got, tt.wantToken, tt.wantSource)
			}
			warned := strings.Contains(stderr.String(), "overrides the stored login")
			if warned != tt.wantWarn {
				t.Errorf("shadow warning = %v, want %v (stderr %q)", warned, tt.wantWarn, stderr.String())
			}
			if tt.wantWarn && !strings.Contains(stderr.String(), "alice@example.com") {
				t.Errorf("shadow warning does not name the stored account: %q", stderr.String())
			}
		})
	}
}

// TestResolveHubTokenUnreadableStore: a store looser than 0600 fails the call
// when it would have been the token's source, and is only reported (not
// fatal) when an explicit token is in play.
func TestResolveHubTokenUnreadableStore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are not the permission model on Windows")
	}
	path := isolateStore(t)
	putCred(t, "https://hub.example", "st", "alice@example.com")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if _, err := resolveHubToken("https://hub.example", "", false, "", &stderr); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("store-sourced resolve error = %v, want a permissions refusal", err)
	}
	got, err := resolveHubToken("https://hub.example", "", false, "ev", &stderr)
	if err != nil || got.token != "ev" {
		t.Errorf("env resolve = %+v, %v; want the env token despite the bad store", got, err)
	}
	if !strings.Contains(stderr.String(), "ignoring the stored login") {
		t.Errorf("stderr %q does not report the unreadable store", stderr.String())
	}
}

// newOpenHub starts a real in-process Open-mode hub and returns its URL plus
// a helper that mints a device for owner with the admin push token.
func newOpenHub(t *testing.T) (string, func(owner, name string) string) {
	t.Helper()
	const admin = "cli-login-admin-token"
	hub, err := server.NewHub(config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true},
		server.HubOptions{PushToken: admin})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)
	mint := func(owner, name string) string {
		t.Helper()
		body := fmt.Sprintf(`{"name":%q,"owner_email":%q}`, name, owner)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/tokens", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+admin)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out struct {
			Token string `json:"token"`
		}
		if resp.StatusCode != http.StatusCreated || json.NewDecoder(resp.Body).Decode(&out) != nil || out.Token == "" {
			t.Fatalf("admin mint = %d", resp.StatusCode)
		}
		return out.Token
	}
	return ts.URL, mint
}

// loginStdin runs `scrim login --hub hub --token-stdin` with token on stdin.
func loginStdin(t *testing.T, hub, token string) (int, string, string) {
	t.Helper()
	old := stdin
	stdin = strings.NewReader(token + "\n")
	t.Cleanup(func() { stdin = old })
	var stdout, stderr bytes.Buffer
	code := Run([]string{"login", "--hub", hub, "--token-stdin"}, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// TestLoginTokenStdin: a device token piped in is checked with the hub and
// stored with what the hub says about it, in an owner-only file; a token the
// hub rejects, an empty stdin and the admin push token store nothing.
func TestLoginTokenStdin(t *testing.T) {
	path := isolateStore(t)
	hub, mint := newOpenHub(t)
	tok := mint("alice@example.com", "laptop")

	for _, tc := range []struct{ name, token, wantErr string }{
		{"rejected token", "scrim_dev_not-a-real-token", "does not accept this token"},
		{"empty stdin", "", "no token on stdin"},
		{"admin push token", "cli-login-admin-token", "admin push token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, errText := loginStdin(t, hub, tc.token)
			if code == 0 || !strings.Contains(errText, tc.wantErr) {
				t.Fatalf("login = %d, stderr %q; want failure mentioning %q", code, errText, tc.wantErr)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("a failed login wrote the store (stat err %v)", err)
			}
		})
	}

	code, out, errText := loginStdin(t, hub, tok)
	if code != 0 {
		t.Fatalf("login = %d (stderr %s)", code, errText)
	}
	if !strings.Contains(out, "alice@example.com") || !strings.Contains(out, `"laptop"`) {
		t.Errorf("login output %q does not name the account and device", out)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("credential file mode = %#o, want 0600", fi.Mode().Perm())
		}
	}
	st, _ := openCredStore()
	cred, ok, err := st.Get(hub)
	if err != nil || !ok {
		t.Fatalf("no stored credential after login: %v", err)
	}
	if cred.Token != tok || cred.Account != "alice@example.com" || cred.DeviceName != "laptop" || cred.DeviceID == "" || cred.DeviceExpiry.IsZero() {
		t.Errorf("stored credential = %+v", cred)
	}
}

// TestLoginWarnsWhenEnvShadowsIt: logging in while SCRIM_PUSH_TOKEN is set
// says the env will keep winning.
func TestLoginWarnsWhenEnvShadowsIt(t *testing.T) {
	isolateStore(t)
	hub, mint := newOpenHub(t)
	tok := mint("alice@example.com", "laptop")
	t.Setenv(hubTokenEnv, "something-else")
	code, _, errText := loginStdin(t, hub, tok)
	if code != 0 || !strings.Contains(errText, "takes precedence over the stored login") {
		t.Errorf("login = %d, stderr %q; want success plus a precedence warning", code, errText)
	}
}

// TestPushUsesStoredLogin: after `scrim login`, `scrim push` with no --token
// and no SCRIM_PUSH_TOKEN pushes as the logged-in person; with neither nor a
// login, it fails closed and says how to log in.
func TestPushUsesStoredLogin(t *testing.T) {
	isolateStore(t)
	hub, mint := newOpenHub(t)

	src := config.Config{Dir: t.TempDir()}
	for _, id := range []string{"report", "bobs"} {
		if _, err := canvas.Create(src.CanvasesDir(), src.MetaDir(), id, "", "", "", canvas.Ref{}); err != nil {
			t.Fatal(err)
		}
	}
	push := func(id string) (int, string) {
		var stdout, stderr bytes.Buffer
		code := cmdPush([]string{id, "--dir", src.Dir, "--to", hub}, &stdout, &stderr)
		return code, stderr.String()
	}

	code, errText := push("report")
	if code != 1 || !strings.Contains(errText, "scrim login --hub "+hub) {
		t.Fatalf("push without any token = %d, stderr %q; want a login hint", code, errText)
	}

	if code, _, errText := loginStdin(t, hub, mint("alice@example.com", "laptop")); code != 0 {
		t.Fatalf("login = %d (stderr %s)", code, errText)
	}
	code, errText = push("report")
	if code != 0 || !strings.Contains(errText, "owner: alice@example.com") {
		t.Errorf("push after login = %d, stderr %q; want it owned by alice", code, errText)
	}

	// An explicit env token wins and is announced.
	t.Setenv(hubTokenEnv, mint("bob@example.com", "ci"))
	code, errText = push("bobs")
	if code != 0 || !strings.Contains(errText, "owner: bob@example.com") || !strings.Contains(errText, "overrides the stored login") {
		t.Errorf("push with env = %d, stderr %q; want it owned by bob with a shadow warning", code, errText)
	}
}

// TestTwoHubsTwoLogins: logins for two hubs live side by side; whoami and
// logout need --hub to choose between them and each acts on its own hub only.
func TestTwoHubsTwoLogins(t *testing.T) {
	isolateStore(t)
	hubA, mintA := newOpenHub(t)
	hubB, mintB := newOpenHub(t)
	if code, _, e := loginStdin(t, hubA, mintA("alice@example.com", "a-dev")); code != 0 {
		t.Fatalf("login A: %s", e)
	}
	if code, _, e := loginStdin(t, hubB, mintB("alice@b.example", "b-dev")); code != 0 {
		t.Fatalf("login B: %s", e)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"whoami"}, &out, &errb); code == 0 || !strings.Contains(errb.String(), "pick one with --hub") {
		t.Errorf("whoami with two logins = %d, stderr %q; want it to ask for --hub", code, errb.String())
	}
	for hub, want := range map[string]string{hubA: "a-dev", hubB: "b-dev"} {
		out.Reset()
		errb.Reset()
		if code := Run([]string{"whoami", "--hub", hub}, &out, &errb); code != 0 || !strings.Contains(out.String(), want) {
			t.Errorf("whoami --hub %s = %d, out %q, stderr %q; want device %q", hub, code, out.String(), errb.String(), want)
		}
	}

	out.Reset()
	if code := Run([]string{"logout", "--hub", hubA}, &out, &errb); code != 0 {
		t.Fatalf("logout A = %d (stderr %s)", code, errb.String())
	}
	st, _ := openCredStore()
	hubs, _ := st.Hubs()
	if len(hubs) != 1 {
		t.Fatalf("hubs after logging out of A = %v, want only B", hubs)
	}
	// With one login left, whoami needs no --hub.
	out.Reset()
	if code := Run([]string{"whoami"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "b-dev") {
		t.Errorf("whoami with one login = %d, out %q", code, out.String())
	}
}

// TestWhoami prints the hub, account, device and expiry for the stored login,
// and for a token the hub no longer accepts says to log in again.
func TestWhoami(t *testing.T) {
	isolateStore(t)
	hub, mint := newOpenHub(t)
	var out, errb bytes.Buffer
	if code := Run([]string{"whoami"}, &out, &errb); code == 0 || !strings.Contains(errb.String(), "not logged in") {
		t.Errorf("whoami with no login = %d, stderr %q", code, errb.String())
	}
	if code, _, e := loginStdin(t, hub, mint("alice@example.com", "laptop")); code != 0 {
		t.Fatalf("login: %s", e)
	}
	out.Reset()
	errb.Reset()
	if code := Run([]string{"whoami"}, &out, &errb); code != 0 {
		t.Fatalf("whoami = %d (stderr %s)", code, errb.String())
	}
	for _, want := range []string{"hub:     " + hub, "account: alice@example.com", "device:  laptop", "expires: ", "source:  stored login"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("whoami output %q missing %q", out.String(), want)
		}
	}

	// Revoke the device behind the login (logout does the revoke), then put
	// the dead token back: whoami must say the hub refuses it.
	st, _ := openCredStore()
	cred, _, _ := st.Get(hub)
	if code := Run([]string{"logout"}, &out, &errb); code != 0 {
		t.Fatalf("logout = %d", code)
	}
	if err := st.Put(hub, cred); err != nil {
		t.Fatal(err)
	}
	errb.Reset()
	if code := Run([]string{"whoami"}, &out, &errb); code == 0 || !strings.Contains(errb.String(), "run scrim login") {
		t.Errorf("whoami with a revoked login = %d, stderr %q", code, errb.String())
	}
}

// TestLogout: a reachable hub revokes the device (its token stops working)
// and the login is removed; an unreachable hub still loses the local login,
// and the output says the device is still active there.
func TestLogout(t *testing.T) {
	t.Run("hub reachable revokes remotely", func(t *testing.T) {
		isolateStore(t)
		hub, mint := newOpenHub(t)
		tok := mint("alice@example.com", "laptop")
		if code, _, e := loginStdin(t, hub, tok); code != 0 {
			t.Fatalf("login: %s", e)
		}
		var out, errb bytes.Buffer
		if code := Run([]string{"logout"}, &out, &errb); code != 0 {
			t.Fatalf("logout = %d (stderr %s)", code, errb.String())
		}
		if !strings.Contains(out.String(), "revoked on the hub") {
			t.Errorf("logout output %q does not say the device was revoked", out.String())
		}
		st, _ := openCredStore()
		if _, ok, _ := st.Get(hub); ok {
			t.Error("login still stored after logout")
		}
		req, _ := http.NewRequest(http.MethodGet, hub+"/api/whoami", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("revoked token's whoami = %d, want 401", resp.StatusCode)
		}
		if code := Run([]string{"logout"}, &out, &errb); code == 0 {
			t.Error("a second logout with nothing stored succeeded")
		}
	})

	t.Run("hub unreachable removes locally and says so", func(t *testing.T) {
		isolateStore(t)
		ts := httptest.NewServer(http.NotFoundHandler())
		dead := ts.URL
		ts.Close()
		putCred(t, dead, "scrim_dev_x", "alice@example.com")
		var out, errb bytes.Buffer
		if code := Run([]string{"logout", "--hub", dead}, &out, &errb); code != 0 {
			t.Fatalf("logout = %d (stderr %s)", code, errb.String())
		}
		if !strings.Contains(out.String(), "locally") || !strings.Contains(errb.String(), "still active there") {
			t.Errorf("logout output %q / stderr %q do not say the device is still active on the hub", out.String(), errb.String())
		}
		st, _ := openCredStore()
		if _, ok, _ := st.Get(dead); ok {
			t.Error("login still stored after logout from an unreachable hub")
		}
	})
}

// TestMcpStdioUsesStoredLogin: `scrim mcp --hub` on stdio accepts the stored
// login as its hub token (it gets past the fail-closed token gate), while
// --http keeps refusing to start without an explicit credential.
func TestMcpStdioUsesStoredLogin(t *testing.T) {
	isolateStore(t)
	const hub = "https://hub.example"

	var out, errb bytes.Buffer
	if code := Run([]string{"mcp", "--dir", t.TempDir(), "--hub", hub}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "scrim login --hub "+hub) {
		t.Fatalf("mcp --hub with no token = %d, stderr %q; want a usage error with a login hint", code, errb.String())
	}

	putCred(t, hub, "scrim_dev_stored", "alice@example.com")
	tgt, _, err := resolveHubTarget(hub, "", "", mustResolve(t, hub))
	if err != nil || tgt.Token != "scrim_dev_stored" {
		t.Fatalf("stdio hub target = %+v, %v; want the stored token", tgt, err)
	}

	errb.Reset()
	code := Run([]string{"mcp", "--dir", t.TempDir(), "--hub", hub, "--http", "127.0.0.1:0"}, &out, &errb)
	if code != 2 || !strings.Contains(errb.String(), "requires a push token") {
		t.Errorf("mcp --http --hub with only a stored login = %d, stderr %q; want the fail-closed refusal", code, errb.String())
	}
}

func mustResolve(t *testing.T, hub string) string {
	t.Helper()
	tok, err := resolveHubToken(hub, "", false, "", &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	return tok.token
}

// TestWhoamiUnreachableHubShowsStoredLogin: with the hub down, whoami fails
// but still shows what the login recorded, labeled as such.
func TestWhoamiUnreachableHubShowsStoredLogin(t *testing.T) {
	isolateStore(t)
	ts := httptest.NewServer(http.NotFoundHandler())
	dead := ts.URL
	ts.Close()
	putCred(t, dead, "scrim_dev_x", "alice@example.com")
	var out, errb bytes.Buffer
	if code := Run([]string{"whoami"}, &out, &errb); code == 0 {
		t.Fatal("whoami against a down hub succeeded")
	}
	if !strings.Contains(out.String(), "unreachable; showing the stored login") || !strings.Contains(out.String(), "alice@example.com") {
		t.Errorf("whoami output %q does not show the labeled stored login", out.String())
	}
}

// TestLoginRefusesAnUnwritableStoreBeforeSigningIn: a store that could not be
// written stops login before anything reaches the hub.
func TestLoginRefusesAnUnwritableStoreBeforeSigningIn(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix mode bits and a non-root user")
	}
	path := isolateStore(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(path), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(path), 0o700) })
	hits := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits++; w.WriteHeader(http.StatusTeapot) }))
	defer hub.Close()
	code, _, errText := loginStdin(t, hub.URL, "scrim_dev_x")
	if code == 0 || !strings.Contains(errText, "not writable") {
		t.Errorf("login = %d, stderr %q; want a not-writable refusal", code, errText)
	}
	if hits != 0 {
		t.Errorf("the hub was contacted %d times before the store was checked", hits)
	}
}

// TestDiscardDevice: a device a browser login minted but could not store is
// revoked on the hub; a --token-stdin token, which the person supplied, is
// left alone.
func TestDiscardDevice(t *testing.T) {
	hub, mint := newOpenHub(t)
	status := func(tok string) int {
		req, _ := http.NewRequest(http.MethodGet, hub+"/api/whoami", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	kept := mint("alice@example.com", "pasted")
	var errb bytes.Buffer
	discardDevice(t.Context(), hub, credstore.Credential{Token: kept, DeviceName: "pasted"}, true, &errb)
	if status(kept) != http.StatusOK {
		t.Error("a --token-stdin token was revoked")
	}

	minted := mint("alice@example.com", "laptop scrim cli")
	discardDevice(t.Context(), hub, credstore.Credential{Token: minted, DeviceName: "laptop scrim cli"}, false, &errb)
	if status(minted) != http.StatusUnauthorized || !strings.Contains(errb.String(), "has been revoked") {
		t.Errorf("minted device after discard: whoami %d, stderr %q; want it revoked and said so", status(minted), errb.String())
	}

	errb.Reset()
	ts := httptest.NewServer(http.NotFoundHandler())
	ts.Close()
	discardDevice(t.Context(), ts.URL, credstore.Credential{Token: "scrim_dev_x", DeviceName: "laptop scrim cli"}, false, &errb)
	if !strings.Contains(errb.String(), "still active on the hub") || !strings.Contains(errb.String(), "/tokens") {
		t.Errorf("unreachable hub: stderr %q; want a revoke-it-yourself hint", errb.String())
	}
}
