//go:build linux || darwin

package server

import (
	"io/fs"
	"syscall"
)

// fileID tells two names of one file from two files.
type fileID struct{ dev, ino uint64 }

func fileIDOf(fi fs.FileInfo) (fileID, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false
	}
	return fileID{uint64(st.Dev), st.Ino}, true //nolint:gosec,unconvert // only compared; its type differs per OS
}
