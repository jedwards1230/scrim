//go:build linux || darwin

package canvasuploads

import (
	"math"
	"syscall"
)

func freeBytes(dir string) (int64, bool) {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil || st.Bsize <= 0 {
		return 0, false
	}
	block := uint64(st.Bsize)  //nolint:gosec,unconvert // positive above, platform-specific type
	avail := uint64(st.Bavail) //nolint:gosec,unconvert // type varies by platform
	if avail > math.MaxInt64/block {
		return math.MaxInt64, true
	}
	return int64(avail * block), true //nolint:gosec // bounded by MaxInt64 above
}
