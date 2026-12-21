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

// TestMcpAttestorNeedsAnIdentityPlane: an attestor speaks only for an
// authenticated user, so scrim mcp refuses to start with one where no user can
// ever be authenticated -- stdio, or HTTP with neither OAuth nor the HMAC
// identity secret -- rather than start a server whose every call fails.
func TestMcpAttestorNeedsAnIdentityPlane(t *testing.T) {
	t.Setenv("SCRIM_PUSH_TOKEN", "")
	t.Setenv(attestorTokenEnv, "att")
	t.Setenv("SCRIM_MCP_IDENTITY_HMAC_SECRET", "")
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
				t.Errorf("stderr = %q, want it to explain the attestor needs an identity plane", errb.String())
			}
		})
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
