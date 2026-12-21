package mcpserver

import (
	"context"
	"net/http"
	"strconv"
	"time"
)

// Admission control for POST /mcp. Every request body is held in memory more
// than once (the OAuth scope pre-check, the go-sdk's own read, the JSON-RPC
// decode, the tool's typed arguments), so a near-cap write_file costs tens of
// MiB of heap until it completes. Without a bound, a single caller with a valid
// token could run many such calls at once and push the process past its memory
// limit. Admission bounds that in three ways:
//
//   - a body declared over maxRPCBodyBytes is refused (413) before any of it is
//     read. One that declares no length is cut off at the same cap by whatever
//     reads it: the OAuth scope pre-check (maxRPCPeekBytes) or the go-sdk
//     (StreamableHTTPOptions.MaxRequestBodyBytes);
//   - at most maxInFlight requests are served at once;
//   - of those, at most maxLargeInFlight may carry a large body (one declared
//     over largeBodyBytes, or of unknown length).
//
// A request that cannot get a slot within admissionWait is refused 503 with a
// Retry-After, rather than queued without limit.
const (
	// maxRPCBodyBytes is the largest /mcp request body accepted. It matches the
	// go-sdk's own default (mcp.DefaultMaxRequestBodyBytes), so no body the SDK
	// would refuse is ever buffered first. The largest legitimate call is a
	// write_file of a 2 MiB file (maxFileBytes), which fits as plain text with
	// typical JSON escaping, or as gzip+base64 (at most ~2.7 MiB of base64 even
	// for incompressible content).
	maxRPCBodyBytes = 4 << 20

	// largeBodyBytes is the declared size above which a request also needs a
	// large-body slot. Ordinary tool calls are far below it.
	largeBodyBytes = 256 << 10

	// maxInFlight bounds concurrent /mcp requests of any size.
	maxInFlight = 16

	// maxLargeInFlight bounds concurrent large-body requests, which are what
	// cost memory: each near-cap write_file holds several copies of its body.
	maxLargeInFlight = 2

	// admissionWait is how long a request waits for a slot before it is
	// refused, so a short burst (an agent issuing parallel tool calls) queues
	// rather than fails.
	admissionWait = 5 * time.Second

	// retryAfterSeconds is the Retry-After sent with a busy refusal.
	retryAfterSeconds = 2
)

// admission is the /mcp admission controller. The zero value is unusable;
// build one with newAdmission.
type admission struct {
	all   chan struct{}
	large chan struct{}
	wait  time.Duration
}

func newAdmission(inFlight, largeInFlight int, wait time.Duration) *admission {
	return &admission{
		all:   make(chan struct{}, inFlight),
		large: make(chan struct{}, largeInFlight),
		wait:  wait,
	}
}

// wrap returns next behind admission control.
func (a *admission) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxRPCBodyBytes {
			// Refused on the declared length alone: nothing is read.
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		// A body of unknown length (chunked, or HTTP/2 without a
		// Content-Length) is treated as large.
		large := r.ContentLength < 0 || r.ContentLength > largeBodyBytes

		ctx, cancel := context.WithTimeout(r.Context(), a.wait)
		defer cancel()
		// A large request takes its large slot first, so one waiting for a
		// large slot holds no general slot and cannot crowd out small ones.
		if large {
			if !acquire(ctx, a.large) {
				busy(w)
				return
			}
			defer func() { <-a.large }()
		}
		if !acquire(ctx, a.all) {
			busy(w)
			return
		}
		defer func() { <-a.all }()

		next.ServeHTTP(w, r)
	})
}

// acquire takes a slot from sem, waiting until ctx ends.
func acquire(ctx context.Context, sem chan struct{}) bool {
	select {
	case sem <- struct{}{}:
		return true
	default:
	}
	select {
	case sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// busy writes the refusal for a request that found no slot.
func busy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds))
	http.Error(w, "server busy, retry later", http.StatusServiceUnavailable)
}
