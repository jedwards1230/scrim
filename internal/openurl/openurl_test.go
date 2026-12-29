package openurl

import (
	"os/exec"
	"reflect"
	"testing"
	"time"
)

func TestCommandFor(t *testing.T) {
	tests := []struct {
		name     string
		goos     string
		rawURL   string
		wantName string
		wantArgs []string
		wantErr  bool
	}{
		{
			name:     "darwin uses open",
			goos:     "darwin",
			rawURL:   "http://127.0.0.1:7777/?t=abc",
			wantName: "open",
			wantArgs: []string{"http://127.0.0.1:7777/?t=abc"},
		},
		{
			name:     "linux uses xdg-open",
			goos:     "linux",
			rawURL:   "http://127.0.0.1:7777/",
			wantName: "xdg-open",
			wantArgs: []string{"http://127.0.0.1:7777/"},
		},
		{
			name:    "unsupported platform errors instead of guessing",
			goos:    "plan9",
			rawURL:  "http://127.0.0.1:7777/",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, args, err := commandFor(tt.goos, tt.rawURL)
			if (err != nil) != tt.wantErr {
				t.Fatalf("commandFor() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if name != tt.wantName {
				t.Errorf("commandFor() name = %q, want %q", name, tt.wantName)
			}
			if !reflect.DeepEqual(args, tt.wantArgs) {
				t.Errorf("commandFor() args = %v, want %v", args, tt.wantArgs)
			}
		})
	}
}

// TestStartDoesNotWaitForTheBrowser: a launcher that becomes the browser must
// not hold up scrim, and one that fails at once must still say so.
func TestStartDoesNotWaitForTheBrowser(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := start(cmd, 50*time.Millisecond); err != nil {
		t.Errorf("a launcher that keeps running: %v", err)
	}
	_ = cmd.Process.Kill()
	if err := start(exec.Command("false"), 10*time.Second); err == nil {
		t.Error("a launcher that failed reported no error")
	}
}
