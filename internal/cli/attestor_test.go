package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSecretFromFileOr covers the file-or-value resolution both the hub's
// --attestor-token-file and scrim mcp's --hub-attestor-file use: the file wins
// and is trimmed, an empty or unreadable file is an error, and with no file
// the value is used as given (trimmed; empty means "not configured").
func TestSecretFromFileOr(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good")
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(good, []byte("  from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(empty, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, file, value, want string
		wantErr                 bool
	}{
		{"neither", "", "", "", false},
		{"value only", "", " from-env ", "from-env", false},
		{"file wins over value", good, "from-env", "from-file", false},
		{"empty file is an error", empty, "from-env", "", true},
		{"missing file is an error", filepath.Join(dir, "missing"), "", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := secretFromFileOr(c.file, c.value, "--some-file")
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// TestResolveMcpAttestor covers scrim mcp's attestor selection: no attestor
// leaves the push-token path alone; an attestor in hub mode is the hub
// credential and an ambient SCRIM_PUSH_TOKEN is ignored with a warning; an
// explicit --hub-token-file alongside it is a conflict; and without --hub the
// file is a no-op worth a warning.
func TestResolveMcpAttestor(t *testing.T) {
	file := filepath.Join(t.TempDir(), "attestor")
	if err := os.WriteFile(file, []byte("att-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name                                               string
		hub, attestorFile, envAttestor, tokenFile, envPush string
		want                                               string
		wantWarn                                           string
		wantErr                                            bool
	}{
		{name: "nothing set", hub: "https://hub.example", want: ""},
		{name: "env attestor", hub: "https://hub.example", envAttestor: "att-env", want: "att-env"},
		{name: "file attestor wins over env", hub: "https://hub.example", attestorFile: file, envAttestor: "att-env", want: "att-file"},
		{name: "ambient push token is ignored with a warning", hub: "https://hub.example", envAttestor: "att-env", envPush: "admin", want: "att-env", wantWarn: "SCRIM_PUSH_TOKEN"},
		{name: "explicit token file conflicts", hub: "https://hub.example", envAttestor: "att-env", tokenFile: "/x", wantErr: true},
		{name: "attestor file without hub warns", attestorFile: file, wantWarn: "--hub-attestor-file"},
		{name: "env attestor without hub is silent", envAttestor: "att-env"},
		// A blank attestor must not fall through to SCRIM_PUSH_TOKEN: the
		// operator meant the narrow credential, not the admin one.
		{name: "whitespace-only env attestor is an error", hub: "https://hub.example", envAttestor: " \n", envPush: "admin", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, warns, err := resolveMcpAttestor(c.hub, c.attestorFile, c.envAttestor, c.tokenFile, c.envPush)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if got != c.want {
				t.Errorf("attestor = %q, want %q", got, c.want)
			}
			joined := strings.Join(warns, "\n")
			if c.wantWarn == "" && joined != "" {
				t.Errorf("warnings = %q, want none", joined)
			}
			if c.wantWarn != "" && !strings.Contains(joined, c.wantWarn) {
				t.Errorf("warnings = %q, want one mentioning %q", joined, c.wantWarn)
			}
		})
	}
}

// TestMcpAttestorNeedsOAuth: an attestor speaks only for an authenticated
// user, so scrim mcp refuses to start with one where no user can ever be
// authenticated -- stdio, or HTTP without OAuth -- rather than start a server
// whose every call fails.
func TestMcpAttestorNeedsOAuth(t *testing.T) {
	t.Setenv("SCRIM_PUSH_TOKEN", "")
	t.Setenv(attestorTokenEnv, "att")
	t.Setenv(oauthIssuerEnv, "")
	for _, args := range [][]string{
		{"mcp", "--hub", "https://hub.example"},
		{"mcp", "--hub", "https://hub.example", "--http", "127.0.0.1:0"},
	} {
		t.Run(strings.Join(args[3:], " "), func(t *testing.T) {
			var out, errb bytes.Buffer
			code := Run(append(args, "--dir", t.TempDir()), &out, &errb)
			if code != 2 {
				t.Fatalf("exit = %d, want 2 (usage); stderr: %s", code, errb.String())
			}
			if !strings.Contains(errb.String(), "attestor") {
				t.Errorf("stderr = %q, want it to explain the attestor needs OAuth", errb.String())
			}
		})
	}
}

// TestMcpOAuthNeedsTheAttestor: with OAuth over HTTP scrim mcp acts for each
// call's user, which only the attestor credential can do (#215), so it refuses
// to start on any other hub token -- an admin or a device token, from a file or
// the environment -- and names the attestor flag.
func TestMcpOAuthNeedsTheAttestor(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("a-hub-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oauthFlags := []string{"--oauth-issuer", "https://idp.example", "--oauth-audience", "scrim-mcp"}
	for _, c := range []struct {
		name     string
		args     []string
		push     string
		oauthEnv bool
	}{
		{"token file", append([]string{"--hub-token-file", tokenFile}, oauthFlags...), "", false},
		{"token in the environment", oauthFlags, "a-hub-token", false},
		{"no token at all", oauthFlags, "", false},
		{"OAuth from the environment", []string{"--hub-token-file", tokenFile}, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("SCRIM_PUSH_TOKEN", c.push)
			t.Setenv(attestorTokenEnv, "")
			t.Setenv(oauthIssuerEnv, "")
			t.Setenv(oauthAudienceEnv, "")
			if c.oauthEnv {
				t.Setenv(oauthIssuerEnv, "https://idp.example")
				t.Setenv(oauthAudienceEnv, "scrim-mcp")
			}
			var out, errb bytes.Buffer
			args := append([]string{"mcp", "--hub", "https://hub.example", "--http", "127.0.0.1:0", "--dir", t.TempDir()}, c.args...)
			if code := Run(args, &out, &errb); code != 2 {
				t.Fatalf("exit = %d, want 2 (usage); stderr: %s", code, errb.String())
			}
			if !strings.Contains(errb.String(), "--hub-attestor-file") {
				t.Errorf("stderr = %q, want it to point at --hub-attestor-file", errb.String())
			}
			if strings.Contains(errb.String(), "a-hub-token") {
				t.Errorf("stderr printed the hub token: %q", errb.String())
			}
		})
	}
}

// TestCheckHubCredential covers the whole table, including the pairings that
// must keep working: single-user scrim mcp (stdio, or HTTP without OAuth) on a
// push or device token, and OAuth on the attestor.
func TestCheckHubCredential(t *testing.T) {
	for _, c := range []struct {
		name                    string
		attestor, authenticates bool
		wantErr                 bool
	}{
		{"single user on their own token", false, false, false},
		{"OAuth on the attestor", true, true, false},
		{"OAuth on another hub token", false, true, true},
		{"the attestor with nobody authenticated", true, false, true},
	} {
		if err := checkHubCredential(c.attestor, c.authenticates); (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", c.name, err, c.wantErr)
		}
	}
}

// TestHubAttestorFlags: scrim hub reads the attestor from --attestor-token-file
// (or SCRIM_ATTESTOR_TOKEN), and refuses to start when it is unreadable or
// equal to the push token.
func TestHubAttestorFlags(t *testing.T) {
	t.Setenv("SCRIM_PUSH_TOKEN", "")
	t.Setenv(attestorTokenEnv, "")
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"unreadable file", []string{"--attestor-token-file", filepath.Join(t.TempDir(), "missing")}, "--attestor-token-file"},
		{"empty file", []string{"--attestor-token-file", empty}, "--attestor-token-file"},
		{"equal to push token", []string{"--attestor-token", "same"}, "attestor"},
		// Blank must not quietly start the hub with the attestor off.
		{"whitespace-only value", []string{"--attestor-token", "  \t"}, "blank"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			args := append([]string{"hub", "--data", t.TempDir(), "--port", "0", "--push-token", "same"}, c.args...)
			if code := Run(args, &out, &errb); code != 1 {
				t.Fatalf("exit = %d, want 1; stderr: %s", code, errb.String())
			}
			if !strings.Contains(errb.String(), c.want) {
				t.Errorf("stderr = %q, want it to mention %q", errb.String(), c.want)
			}
		})
	}
}

// TestSecretFlagsNeverPrintTheirValue: a credential flag fed from the
// environment must not show that value as its "(default ...)" in usage output,
// which -h or any parse error writes to stderr (and so to pod logs). The env
// value must still take effect when the flag is not given.
func TestSecretFlagsNeverPrintTheirValue(t *testing.T) {
	const sentinel = "s3cr3t-sentinel-value"
	for _, env := range []string{
		"SCRIM_PUSH_TOKEN", attestorTokenEnv, "SCRIM_READ_TOKEN",
		"SCRIM_OIDC_CLIENT_SECRET", "SCRIM_OIDC_SESSION_SECRET",
	} {
		t.Setenv(env, sentinel+"-"+env)
	}
	for _, cmd := range []string{"hub", "push"} {
		t.Run(cmd, func(t *testing.T) {
			var out, errb bytes.Buffer
			Run([]string{cmd, "-h"}, &out, &errb)
			if strings.Contains(out.String()+errb.String(), sentinel) {
				t.Errorf("scrim %s -h printed a credential from the environment:\n%s%s", cmd, out.String(), errb.String())
			}
		})
	}

	// The env values still apply: an attestor from the environment equal to the
	// push token from the environment is refused at startup.
	t.Setenv("SCRIM_PUSH_TOKEN", "same")
	t.Setenv(attestorTokenEnv, "same")
	var out, errb bytes.Buffer
	if code := Run([]string{"hub", "--data", t.TempDir(), "--port", "0"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "attestor") {
		t.Errorf("hub with env push token == env attestor: exit %d, stderr %q; want 1 mentioning attestor", code, errb.String())
	}
}
