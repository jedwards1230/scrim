package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/state"
)

func TestBaseURLFor(t *testing.T) {
	tests := []struct {
		name string
		st   *state.State
		path string
		want string
	}{
		{
			name: "auth enabled appends token",
			st:   &state.State{Host: "127.0.0.1", Port: 7777, Token: "abc123", NoAuth: false},
			path: "/",
			want: "http://127.0.0.1:7777/?t=abc123",
		},
		{
			name: "no-auth omits token param entirely",
			st:   &state.State{Host: "127.0.0.1", Port: 7777, Token: "", NoAuth: true},
			path: "/",
			want: "http://127.0.0.1:7777/",
		},
		{
			name: "default HTTP port 80 is omitted from the printed URL",
			st:   &state.State{Host: "127.0.0.1", Port: 80, Token: "", NoAuth: true},
			path: "/",
			want: "http://127.0.0.1/",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := baseURLFor(tt.st, tt.path); got != tt.want {
				t.Errorf("baseURLFor() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFormatHostPort(t *testing.T) {
	tests := []struct {
		name string
		host string
		port int
		want string
	}{
		{name: "default HTTP port omitted", host: "127.0.0.1", port: 80, want: "127.0.0.1"},
		{name: "non-default port kept explicit", host: "127.0.0.1", port: 7777, want: "127.0.0.1:7777"},
		{name: "other well-known port is not special-cased", host: "example.com", port: 443, want: "example.com:443"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatHostPort(tt.host, tt.port); got != tt.want {
				t.Errorf("formatHostPort(%q, %d) = %q, want %q", tt.host, tt.port, got, tt.want)
			}
		})
	}
}

func TestURLLines(t *testing.T) {
	tests := []struct {
		name   string
		host   string
		noMDNS bool
		rawURL string
		want   []string
	}{
		{
			name:   "loopback host: single unchanged line, no mDNS line",
			host:   "127.0.0.1",
			rawURL: "http://127.0.0.1:7777/c/report/?t=abc123",
			want:   []string{"http://127.0.0.1:7777/c/report/?t=abc123"},
		},
		{
			name:   "loopback host, no-auth: single clean line",
			host:   "127.0.0.1",
			rawURL: "http://127.0.0.1:7777/c/report/",
			want:   []string{"http://127.0.0.1:7777/c/report/"},
		},
		{
			name:   "non-loopback host: mDNS line first, plain fallback second",
			host:   "192.0.2.50",
			rawURL: "http://192.0.2.50:7777/c/report/?t=abc123",
			want: []string{
				"http://scrim.local:7777/c/report/?t=abc123",
				"http://192.0.2.50:7777/c/report/?t=abc123",
			},
		},
		{
			name:   "bind-all host: scrim.local line first, but the plain URL is whatever the daemon reported",
			host:   "0.0.0.0",
			rawURL: "http://0.0.0.0:7777/",
			want: []string{
				"http://scrim.local:7777/",
				"http://0.0.0.0:7777/",
			},
		},
		{
			name:   "--no-mdns: another machine may hold scrim.local, so it is left out",
			host:   "192.0.2.50",
			noMDNS: true,
			rawURL: "http://192.0.2.50:7777/?t=abc123",
			want:   []string{"http://192.0.2.50:7777/?t=abc123"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := urlLines(&state.State{Host: tt.host, NoMDNS: tt.noMDNS}, tt.rawURL)
			if len(got) != len(tt.want) {
				t.Fatalf("urlLines() = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("urlLines()[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestPrintURLLines(t *testing.T) {
	tests := []struct {
		name          string
		host          string
		rawURL        string
		wantContains  []string
		wantLineCount int
	}{
		{
			name:          "loopback: exactly one clean line",
			host:          "127.0.0.1",
			rawURL:        "http://127.0.0.1:7777/",
			wantContains:  []string{"http://127.0.0.1:7777/"},
			wantLineCount: 1,
		},
		{
			name:   "non-loopback: both mDNS and plain lines printed",
			host:   "192.0.2.50",
			rawURL: "http://192.0.2.50:7777/?t=xyz",
			wantContains: []string{
				"http://scrim.local:7777/?t=xyz",
				"http://192.0.2.50:7777/?t=xyz",
			},
			wantLineCount: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			printURLLines(&buf, urlLines(&state.State{Host: tt.host}, tt.rawURL))
			out := buf.String()
			for _, want := range tt.wantContains {
				if !strings.Contains(out, want) {
					t.Errorf("output %q missing %q", out, want)
				}
			}
			lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
			if len(lines) != tt.wantLineCount {
				t.Errorf("printed %d lines, want %d; output:\n%s", len(lines), tt.wantLineCount, out)
			}
		})
	}
}

func TestRewriteURLHost(t *testing.T) {
	tests := []struct {
		name    string
		rawURL  string
		newHost string
		want    string
	}{
		{
			name:    "replaces host, keeps port/path/query",
			rawURL:  "http://192.0.2.50:7777/c/report/?t=abc",
			newHost: "scrim.local",
			want:    "http://scrim.local:7777/c/report/?t=abc",
		},
		{
			name:    "no port in host",
			rawURL:  "http://192.0.2.50/",
			newHost: "scrim.local",
			want:    "http://scrim.local/",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := rewriteURLHost(tt.rawURL, tt.newHost)
			if err != nil {
				t.Fatalf("rewriteURLHost() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("rewriteURLHost() = %q, want %q", got, tt.want)
			}
		})
	}
}
