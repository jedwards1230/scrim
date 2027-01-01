//go:build !(linux || darwin)

package canvasuploads

// Fail closed where we have no filesystem headroom check.
func freeBytes(string) (int64, bool) { return 0, false }
