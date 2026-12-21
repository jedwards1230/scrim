// Package memlimit sets the Go runtime's soft memory limit from the
// container's memory limit, leaving headroom below it.
package memlimit

import (
	"fmt"
	"strconv"
	"strings"
)

// EnvLimitBytes names the variable carrying the container's memory limit in
// bytes. The Helm chart sets it from limits.memory through the downward API.
const EnvLimitBytes = "SCRIM_MEMORY_LIMIT_BYTES"

// Apply sets the runtime's soft memory limit to 90% of the limit in
// EnvLimitBytes, so the garbage collector works harder before the container
// reaches its limit, with room left for memory the runtime does not count.
// It does nothing when GOMEMLIMIT is set (the operator's explicit value,
// which the runtime has already applied: "off" means no limit, and a value it
// cannot parse stops the process at startup, before this runs) or
// EnvLimitBytes is unset. It
// returns the limit it set, or 0, and an error for a value it cannot use.
//
// getenv and set are os.Getenv and debug.SetMemoryLimit outside tests.
func Apply(getenv func(string) string, set func(int64) int64) (int64, error) {
	if strings.TrimSpace(getenv("GOMEMLIMIT")) != "" {
		return 0, nil
	}
	raw := strings.TrimSpace(getenv(EnvLimitBytes))
	if raw == "" {
		return 0, nil
	}
	limit, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || limit <= 0 {
		return 0, fmt.Errorf("%s=%q is not a positive number of bytes; memory limit left unset", EnvLimitBytes, raw)
	}
	soft := limit - limit/10
	set(soft)
	return soft, nil
}
