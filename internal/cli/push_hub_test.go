package cli

import (
	"bytes"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestSplitCSV(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{name: "two CIDRs", in: "127.0.0.0/8,::1/128", want: []string{"127.0.0.0/8", "::1/128"}},
		{name: "trims whitespace and drops empties", in: " a , b ,, c ", want: []string{"a", "b", "c"}},
		{name: "single entry", in: "10.0.0.0/8", want: []string{"10.0.0.0/8"}},
		{name: "empty string", in: "", want: nil},
		{name: "only separators and spaces", in: " , , ", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := splitCSV(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("splitCSV(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestEnvOr(t *testing.T) {
	const key = "SCRIM_TEST_ENVOR"
	t.Run("unset falls back", func(t *testing.T) {
		if got := envOr(key, "fallback"); got != "fallback" {
			t.Errorf("envOr(unset) = %q, want fallback", got)
		}
	})
	t.Run("set non-empty wins", func(t *testing.T) {
		t.Setenv(key, "value")
		if got := envOr(key, "fallback"); got != "value" {
			t.Errorf("envOr(set) = %q, want value", got)
		}
	})
	t.Run("set empty falls back", func(t *testing.T) {
		t.Setenv(key, "")
		if got := envOr(key, "fallback"); got != "fallback" {
			t.Errorf("envOr(empty) = %q, want fallback", got)
		}
	})
}

func TestEnvIntOr(t *testing.T) {
	const key = "SCRIM_TEST_ENVINTOR"
	tests := []struct {
		name string
		set  bool
		val  string
		want int
	}{
		{name: "unset falls back", set: false, want: 7788},
		{name: "valid int wins", set: true, val: "9000", want: 9000},
		{name: "empty falls back", set: true, val: "", want: 7788},
		{name: "malformed falls back", set: true, val: "not-a-number", want: 7788},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv(key, tt.val)
			}
			if got := envIntOr(key, 7788); got != tt.want {
				t.Errorf("envIntOr(%q) = %d, want %d", tt.val, got, tt.want)
			}
		})
	}
}

// TestCmdPushUsageErrors covers push's argument-validation exits, all of which
// happen before any filesystem or network access.
func TestCmdPushUsageErrors(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want int
	}{
		{name: "no positional id", args: []string{"--to", "http://127.0.0.1:1"}, want: 2},
		{name: "guarded watch", args: []string{"report", "--to", "http://127.0.0.1:1", "--expected-version", "v1", "--watch"}, want: 2},
		{name: "invalid id", args: []string{"--to", "http://127.0.0.1:1", "bad/id"}, want: 2},
		{name: "valid id but no --to", args: []string{"report"}, want: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"--dir", t.TempDir()}, tt.args...)
			var stdout, stderr bytes.Buffer
			if got := cmdPush(args, &stdout, &stderr); got != tt.want {
				t.Errorf("cmdPush(%v) = %d, want %d (stderr: %s)", args, got, tt.want, stderr.String())
			}
		})
	}
}

// TestCmdPushTokenPrecedence proves the push token comes from --token or, in
// its absence, SCRIM_PUSH_TOKEN -- and that with neither, push fails closed at
// the "no token" gate (which points at scrim login). The two supplied-token cases get PAST that gate
// and fail later at "canvas not found" (the canvas dir is empty), which is how
// the test distinguishes "token accepted" from "token missing" without any
// network I/O.
func TestCmdPushTokenPrecedence(t *testing.T) {
	tests := []struct {
		name     string
		env      string // SCRIM_PUSH_TOKEN, "" means leave unset
		tokenArg []string
		wantCode int
		wantErr  string
	}{
		{name: "no token anywhere fails closed", wantCode: 1, wantErr: "no token for"},
		{name: "SCRIM_PUSH_TOKEN accepted", env: "envtok", wantCode: 1, wantErr: "not found"},
		{name: "--token accepted", tokenArg: []string{"--token", "flagtok"}, wantCode: 1, wantErr: "not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env != "" {
				t.Setenv("SCRIM_PUSH_TOKEN", tt.env)
			}
			args := append([]string{"--dir", t.TempDir(), "--to", "http://127.0.0.1:1", "report"}, tt.tokenArg...)
			var stdout, stderr bytes.Buffer
			if got := cmdPush(args, &stdout, &stderr); got != tt.wantCode {
				t.Fatalf("cmdPush(%v) = %d, want %d (stderr: %s)", args, got, tt.wantCode, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.wantErr) {
				t.Errorf("cmdPush stderr = %q, want it to contain %q", stderr.String(), tt.wantErr)
			}
		})
	}
}

// TestCmdHubUsageAndTokenGate covers hub's argument/env plumbing on the paths
// that resolve before the (blocking) server run: an unexpected positional arg,
// the push-token gate, and the CIDR-parse path. The push-token cases feed a
// deliberately malformed --allow so server.NewHub fails fast (proving the
// token was accepted and splitCSV's output reached the CIDR parser) instead of
// starting a long-lived hub the test would then have to tear down.
func TestCmdHubUsageAndTokenGate(t *testing.T) {
	tests := []struct {
		name     string
		env      string // SCRIM_PUSH_TOKEN, "" means leave unset
		args     []string
		wantCode int
		wantErr  string
	}{
		{name: "unexpected positional arg", args: []string{"stray"}, wantCode: 2, wantErr: "usage"},
		{name: "no push token fails closed", wantCode: 1, wantErr: "push-token"},
		{
			name:     "--push-token accepted, malformed CIDR fails at NewHub",
			args:     []string{"--push-token", "flagtok", "--allow", "not-a-cidr"},
			wantCode: 1, wantErr: "",
		},
		{
			name:     "SCRIM_PUSH_TOKEN accepted, malformed CIDR fails at NewHub",
			env:      "envtok",
			args:     []string{"--allow", "not-a-cidr"},
			wantCode: 1, wantErr: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env != "" {
				t.Setenv("SCRIM_PUSH_TOKEN", tt.env)
			}
			args := append([]string{"--data", t.TempDir()}, tt.args...)
			var stdout, stderr bytes.Buffer
			if got := cmdHub(args, &stdout, &stderr); got != tt.wantCode {
				t.Fatalf("cmdHub(%v) = %d, want %d (stderr: %s)", args, got, tt.wantCode, stderr.String())
			}
			if tt.wantErr != "" && !strings.Contains(stderr.String(), tt.wantErr) {
				t.Errorf("cmdHub stderr = %q, want it to contain %q", stderr.String(), tt.wantErr)
			}
		})
	}
}

// TestCmdHubOIDCFailsClosed proves the --oidc-* flags reach server.NewHub and
// that setting --oidc-issuer with a required field missing fails closed BEFORE
// any network/discovery -- the client-ID check runs first, so no real issuer
// is contacted and the test needs no network.
func TestCmdHubOIDCFailsClosed(t *testing.T) {
	args := []string{
		"--data", t.TempDir(),
		"--push-token", "flagtok",
		"--oidc-issuer", "https://issuer.invalid",
		// deliberately no --oidc-client-id / --oidc-client-secret / redirect
	}
	var stdout, stderr bytes.Buffer
	if got := cmdHub(args, &stdout, &stderr); got != 1 {
		t.Fatalf("cmdHub with a half-configured OIDC = %d, want 1 (stderr: %s)", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), "client ID is required") {
		t.Errorf("cmdHub stderr = %q, want it to name the missing OIDC client ID", stderr.String())
	}
}

// TestCmdHubModeFlag covers --mode: an unknown value is a usage-level refusal,
// and an explicit mode that contradicts the OIDC config refuses to start
// before any OIDC discovery (the issuer does not resolve).
func TestCmdHubModeFlag(t *testing.T) {
	tests := []struct {
		name    string
		env     string // SCRIM_HUB_MODE, "" means leave unset
		args    []string
		wantErr string
	}{
		{name: "unknown mode", args: []string{"--mode", "closed"}, wantErr: "closed"},
		{name: "accounts without OIDC", args: []string{"--mode", "accounts"}, wantErr: "hub mode"},
		{name: "SCRIM_HUB_MODE accounts without OIDC", env: "accounts", wantErr: "hub mode"},
		{
			name: "open with OIDC",
			args: []string{
				"--mode", "open",
				"--oidc-issuer", "https://issuer.invalid", "--oidc-client-id", "c",
				"--oidc-client-secret", "s", "--oidc-redirect-url", "https://hub.test/auth/callback",
			},
			wantErr: "hub mode",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateHubModeEnv(t)
			if tt.env != "" {
				t.Setenv("SCRIM_HUB_MODE", tt.env)
			}
			// A taken port: if the mode check ever stops refusing, the hub fails
			// to bind instead of blocking the test, and the stderr check fails.
			args := append([]string{"--data", t.TempDir(), "--push-token", "tok", "--host", "127.0.0.1", "--port", takenPort(t)}, tt.args...)
			var stdout, stderr bytes.Buffer
			if got := cmdHub(args, &stdout, &stderr); got != 1 {
				t.Fatalf("cmdHub(%v) = %d, want 1 (stderr: %s)", args, got, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.wantErr) {
				t.Errorf("cmdHub stderr = %q, want it to contain %q", stderr.String(), tt.wantErr)
			}
		})
	}
}

// TestCmdHubRefusesUnclearRetention: an operator who meant "delete at once" isn't
// left with a hub that keeps everything.
func TestCmdHubRefusesUnclearRetention(t *testing.T) {
	isolateHubModeEnv(t)
	for _, v := range []string{"0d", "30d", "never"} {
		t.Setenv("SCRIM_HUB_DELETED_RETENTION", v)
		var stdout, stderr bytes.Buffer
		if got := cmdHub([]string{"--data", t.TempDir(), "--push-token", "tok", "--host", "127.0.0.1", "--port", takenPort(t)}, &stdout, &stderr); got != 2 || !strings.Contains(stderr.String(), "168h") {
			t.Errorf("%q: %d, %q", v, got, stderr.String())
		}
	}
}

// TestCmdHubAnnouncesMode proves the startup output names the hub's mode. The
// port is already taken, so the hub is built (and announces itself) and then
// fails to bind instead of blocking the test.
func TestCmdHubAnnouncesMode(t *testing.T) {
	isolateHubModeEnv(t)
	args := []string{"--data", t.TempDir(), "--push-token", "tok", "--host", "127.0.0.1", "--port", takenPort(t)}
	var stdout, stderr bytes.Buffer
	if got := cmdHub(args, &stdout, &stderr); got != 1 {
		t.Fatalf("cmdHub on a taken port = %d, want 1 (stderr: %s)", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Open mode") {
		t.Errorf("cmdHub stderr = %q, want it to announce Open mode", stderr.String())
	}
}

// takenPort returns a loopback port held by a listener for the rest of the
// test, so a hub told to bind it fails at Run rather than serving forever.
func takenPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
}

// isolateHubModeEnv clears the ambient settings that decide the hub mode, so
// a developer's shell (an OIDC issuer, a pinned mode) can't change which mode
// these tests see or send them to a real issuer. Empty counts as unset.
func isolateHubModeEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"SCRIM_HUB_MODE", "SCRIM_OIDC_ISSUER", "SCRIM_OIDC_CLIENT_ID",
		"SCRIM_OIDC_CLIENT_SECRET", "SCRIM_OIDC_REDIRECT_URL",
	} {
		t.Setenv(key, "")
	}
}
