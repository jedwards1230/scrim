package filepost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	lockName = "post.lock"
	// lockWait bounds the wait for other posts, which each take milliseconds,
	// so a stuck one gives an error and not a silent hang.
	lockWait = 10 * time.Second
	lockPoll = 10 * time.Millisecond
)

// Lock makes posts to the local data directory dir take turns, across
// processes and within one. Hold it from looking at a canvas until the file is
// written: otherwise two posts can both find the canvas free and leave it with
// two files. A hub needs none of this, since it checks and writes under its own
// lock.
//
// It is a kernel lock on a file that is never removed, so it ends with the
// process that holds it, however that process dies. Only posts take it;
// `scrim add`, write_file and direct edits do not.
func Lock(ctx context.Context, dir string) (release func(), err error) {
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // a fixed name in our own data dir
	if err != nil {
		return nil, fmt.Errorf("opening the post lock: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, lockWait)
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
			return nil, fmt.Errorf("waiting for another post to finish: %w", ctx.Err())
		case <-time.After(lockPoll):
		}
	}
}
