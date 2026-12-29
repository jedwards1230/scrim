package filepost

import (
	"context"
	"path/filepath"

	"github.com/jedwards1230/scrim/internal/filelock"
)

const lockName = "post.lock"

// Lock makes posts to the local data directory dir take turns, across
// processes and within one. Hold it from looking at a canvas until the file is
// written: otherwise two posts can both find the canvas free and leave it with
// two files. A hub needs none of this, since it checks and writes under its own
// lock.
//
// Only posts take it; `scrim add`, write_file and direct edits do not.
func Lock(ctx context.Context, dir string) (release func(), err error) {
	return filelock.Lock(ctx, filepath.Join(dir, lockName))
}
