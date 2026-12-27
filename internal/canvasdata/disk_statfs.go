//go:build linux || darwin

package canvasdata

import "syscall"

// diskSpace reports the free and total bytes of the filesystem holding dir,
// and false when it can't tell. A variable so a test can fill the disk.
var diskSpace = func(dir string) (free, total uint64, ok bool) {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0, 0, false
	}
	size := uint64(st.Bsize)                                //nolint:gosec,unconvert // a block size is positive; its type differs per OS
	return uint64(st.Bavail) * size, st.Blocks * size, true //nolint:unconvert // as above
}
