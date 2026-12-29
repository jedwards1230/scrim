package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/credstore"
	"github.com/jedwards1230/scrim/internal/loginclient"
)

// tokenWorks asks hub whether it still accepts tok.
func tokenWorks(t *testing.T, hub, tok string) bool {
	t.Helper()
	_, err := loginclient.Whoami(t.Context(), hub, tok)
	return err == nil
}

// TestSecondLoginRevokesTheFirst: nothing else has the token of a device an
// earlier browser login made, so replacing it revokes it. A token the person
// brought, an entry that doesn't say, and --keep-old leave the device alone.
func TestSecondLoginRevokesTheFirst(t *testing.T) {
	for _, tc := range []struct {
		name    string
		source  string
		args    []string
		revoked bool
	}{
		{"browser login", credstore.SourceBrowser, nil, true},
		{"browser login with --keep-old", credstore.SourceBrowser, []string{"--keep-old"}, false},
		{"token from stdin or an older scrim", "", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateStore(t)
			hub, mint := newOpenHub(t)
			first, second := mint("alice@example.com", "first"), mint("alice@example.com", "second")
			st, _ := openCredStore()
			if _, _, err := st.Put(hub, credstore.Credential{Token: first, DeviceID: "first-id", DeviceName: "first", Source: tc.source}); err != nil {
				t.Fatal(err)
			}
			code, _, errText := loginStdin(t, hub, second, tc.args...)
			if code != 0 {
				t.Fatalf("login = %d, %s", code, errText)
			}
			if works := tokenWorks(t, hub, first); works == tc.revoked {
				t.Errorf("the first device works = %v, want revoked = %v", works, tc.revoked)
			}
			if !tokenWorks(t, hub, second) {
				t.Error("the new login does not work")
			}
			if !strings.Contains(errText, `"first"`) || strings.Contains(errText, "Revoked") != tc.revoked {
				t.Errorf("stderr = %q", errText)
			}

			// The same token again is the same device: it must survive.
			if code, _, errText := loginStdin(t, hub, second); code != 0 || !tokenWorks(t, hub, second) {
				t.Errorf("logging in with the same token = %d, %s; want the device kept", code, errText)
			}
		})
	}
}

// TestFailedRevokeKeepsTheNewLogin: the login is done by then, so a hub that
// cannot revoke gives a warning that names the device, and exit 0.
func TestFailedRevokeKeepsTheNewLogin(t *testing.T) {
	for status, warns := range map[int]bool{http.StatusUnauthorized: false, http.StatusBadGateway: true} {
		isolateStore(t)
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/logout" {
				w.WriteHeader(status)
				return
			}
			_, _ = w.Write([]byte(`{"kind":"device","account":{"email":"a@example.com"},"device":{"id":"new-id","name":"new"}}`))
		}))
		st, _ := openCredStore()
		if _, _, err := st.Put(hub.URL, credstore.Credential{Token: "old", DeviceID: "old-id", DeviceName: "old laptop", Source: credstore.SourceBrowser}); err != nil {
			t.Fatal(err)
		}
		code, _, errText := loginStdin(t, hub.URL, "new-token")
		cred, _, _ := st.Get(hub.URL)
		if code != 0 || cred.Token != "new-token" {
			t.Errorf("hub answers %d: login = %d, stored %q; want the new login kept", status, code, cred.Token)
		}
		if got := strings.Contains(errText, "could not revoke") && strings.Contains(errText, `"old laptop"`) && strings.Contains(errText, "/tokens"); got != warns {
			t.Errorf("hub answers %d: stderr = %q, want a warning = %v", status, errText, warns)
		}
		hub.Close()
	}
}

// TestPublishSettingUsesTheStoredLogin: SCRIM_PUSH_TOKEN goes to a hub the
// person named, not to the one the setting picks.
func TestPublishSettingUsesTheStoredLogin(t *testing.T) {
	isolateSettings(t)
	seen := map[string]bool{}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen[r.Header.Get("Authorization")] = true
		w.WriteHeader(http.StatusTeapot)
	}))
	defer hub.Close()
	putCred(t, hub.URL, "stored", "alice@example.com")
	mustRun(t, "config", "set", "publish", "hub")
	t.Setenv(hubTokenEnv, "ambient")

	dir := t.TempDir()
	cfg := config.Config{Dir: dir}
	if _, err := canvas.Create(cfg.CanvasesDir(), cfg.MetaDir(), "page", "", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "page"}, {"push", "page"}, {"link", "page"}, {"post", "relogin_test.go"}} {
		clear(seen)
		_, _, errText := runCLI(append(args, "--dir", dir)...)
		if !seen["Bearer stored"] || len(seen) != 1 {
			t.Errorf("%v sent %v, want the stored login (stderr %q)", args, seen, errText)
		}
		if !strings.Contains(errText, hubTokenEnv+" is not used for ") || !strings.Contains(errText, "the stored login is used instead") {
			t.Errorf("%v: stderr %q does not say the variable is ignored", args, errText)
		}
	}
	clear(seen)
	runCLI("push", "page", "--dir", dir, "--to", hub.URL)
	if !seen["Bearer ambient"] {
		t.Errorf("push --to sent %v, want %s", seen, hubTokenEnv)
	}
}

// TestPlainHTTPWarning: every verb that resolves a hub token warns.
func TestPlainHTTPWarning(t *testing.T) {
	isolateStore(t)
	var errb bytes.Buffer
	if _, err := resolveHubToken("http://hub.example", "tok", true, "", &errb); err != nil || !strings.Contains(errb.String(), "unencrypted") {
		t.Errorf("stderr = %q, %v", errb.String(), err)
	}
	errb.Reset()
	if _, err := resolveHubToken("http://127.0.0.1:7788", "tok", true, "", &errb); err != nil || errb.Len() != 0 {
		t.Errorf("a loopback hub: stderr = %q, %v", errb.String(), err)
	}
}

func TestErrorsEscapeTerminalControls(t *testing.T) {
	if got := printable("a\x1b[2J\u202eb\n\té"); got != `a\x1b[2J\u202eb`+"\n\té" {
		t.Errorf("printable = %q", got)
	}
}
