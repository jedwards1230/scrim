// Package filelock makes scrim processes take turns at a file.
package filelock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

const (
	// wait bounds the wait for other holders, which each take milliseconds, so
	// a stuck one gives an error and not a silent hang.
	wait = 10 * time.Second
	poll = 10 * time.Millisecond
)

// Lock takes the lock at path, creating the file if needed. It works across
// processes and within one. It is a kernel lock on a file that is never removed,
// so it ends with the process that holds it, however that process dies.
func Lock(ctx context.Context, path string) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // a fixed name in one of scrim's own directories
	if err != nil {
		return nil, fmt.Errorf("opening the lock file: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) //nolint:gosec // a file descriptor fits in an int
		if err == nil {
			return func() { f.Close() }, nil //nolint:errcheck // closing drops the lock; nothing was written
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close() //nolint:errcheck // the lock error is the one to report
			return nil, fmt.Errorf("locking %s: %w", f.Name(), err)
		}
		select {
		case <-ctx.Done():
			f.Close() //nolint:errcheck // the wait's error is the one to report
			return nil, fmt.Errorf("waiting for another scrim to release %s: %w", f.Name(), ctx.Err())
		case <-time.After(poll):
		}
	}
}
