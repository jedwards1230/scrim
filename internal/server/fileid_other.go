//go:build !(linux || darwin)

package server

import "io/fs"

type fileID struct{}

func fileIDOf(fs.FileInfo) (fileID, bool) { return fileID{}, false }
