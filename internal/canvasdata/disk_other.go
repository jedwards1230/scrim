//go:build !(linux || darwin)

package canvasdata

var diskSpace = func(string) (free, total uint64, ok bool) { return 0, 0, false }
