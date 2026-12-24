package filepost

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

const lockHelperDir = "SCRIM_TEST_POST_LOCK_DIR"

// TestLockHelperProcess is not a test: TestLockEndsWithItsProcess runs it as
// the other process, which takes the lock and never lets go.
func TestLockHelperProcess(t *testing.T) {
	dir := os.Getenv(lockHelperDir)
	if dir == "" {
		t.Skip("only runs as a helper process")
	}
	if _, err := Lock(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	os.Stdout.WriteString("locked\n") //nolint:errcheck // the parent fails if this doesn't arrive
	time.Sleep(time.Minute)
}

func TestLockEndsWithItsProcess(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLockHelperProcess$") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), lockHelperDir+"="+dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(out).ReadString('\n'); line != "locked\n" {
		t.Fatalf("helper said %q (%v)", line, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := Lock(ctx, dir); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Lock while another process holds it = %v, want a timeout", err)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait() //nolint:errcheck // it was killed
	release, err := Lock(t.Context(), dir)
	if err != nil {
		t.Fatalf("Lock after the holder was killed: %v", err)
	}
	release()
}
