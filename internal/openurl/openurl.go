// Package openurl launches the user's default browser at a given URL, using
// the appropriate command for the current platform.
package openurl

import (
	"fmt"
	"os/exec"
	"runtime"
	"time"
)

// commandFor returns the external command and arguments used to open rawURL
// in the default browser on goos. It's a pure, side-effect-free function
// (no exec, no I/O) precisely so the platform-selection logic can be unit
// tested without actually launching a browser -- something that can't be
// meaningfully verified in CI anyway (no browser, no display).
func commandFor(goos, rawURL string) (name string, args []string, err error) {
	switch goos {
	case "darwin":
		return "open", []string{rawURL}, nil
	case "linux":
		return "xdg-open", []string{rawURL}, nil
	default:
		return "", nil, fmt.Errorf("don't know how to open a browser on %s", goos)
	}
}

// Open launches rawURL in the current platform's default browser. Callers
// should treat a returned error as non-fatal: the caller always has the URL
// itself as a fallback to print/hand to the user.
func Open(rawURL string) error {
	name, args, err := commandFor(runtime.GOOS, rawURL)
	if err != nil {
		return err
	}
	cmd := exec.Command(name, args...) //nolint:gosec // name/args come from commandFor's fixed per-platform table; rawURL is passed as a single argv element (never through a shell), so it can't inject additional arguments or commands
	return start(cmd, launchWait)
}

// launchWait is how long Open waits for the launcher to report a failure.
const launchWait = 2 * time.Second

// start runs cmd and returns its error if it fails within wait. After that it is
// left running: where no browser was open yet, xdg-open can last as long as the
// browser it became.
func start(cmd *exec.Cmd, wait time.Duration) error {
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("running %s: %w", cmd.Path, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("running %s: %w", cmd.Path, err)
		}
	case <-time.After(wait):
	}
	return nil
}
