package canvasdata

import (
	"encoding/json"
	"io"
)

// Provider owns storage for a hub. Bind selects one key space using the
// server's validated canvas id and bucket, never a viewer supplied by a client.
// Binding does not snapshot data or grant access. All operations on one canvas,
// across all bindings and including lifecycle changes, must serialize together.
// Errors must be safe to log, without paths, identifiers or values.
type Provider interface {
	Bind(id string, b Bucket) Keyspace

	// Local selects one viewer's localStorage for a canvas. Everything below
	// that removes a viewer's or a canvas's data removes it too.
	Local(id, viewer string) LocalStorage

	// PurgeViewers reauthorizes under the data lock before removing only
	// viewer data. ReconcileViewers keeps only viewers still granted access.
	PurgeViewers(id string, authorize func() error) error
	ReconcileViewers(id string, keep func(viewer string, links []string) bool) error

	// Holds includes inaccessible data. Purge must remove all scopes or
	// fail closed. ClearForCreate must prevent inheriting a previous canvas's
	// data or refuse creation. Hold spans owner/content changes, propagating
	// fn's error; the supplied handle is only valid within fn.
	Holds(id string) bool
	Purge(id string) error
	ClearForCreate(id string) error
	Hold(id string, fn func(Held) error) error

	// Stash moves everything stored for canvas id out of reach, into another
	// metadata directory as canvas as's, and Unstash moves it back from there as canvas to's,
	// which the caller has cleared (ClearForCreate). Both move rather than copy,
	// move nothing where there is nothing, and finish the job when run again
	// after an error or a crash.
	Stash(id, metaDir, as string) error
	Unstash(metaDir, id, to string) error
}

// Held lets a change discard data while holding the canvas's data lock.
// A failed Purge returns ErrPurgeFailed and leaves data intact for rollback.
// If rollback is impossible, FailClosed denies all access to the old data.
type Held interface {
	Purge() error
	FailClosed()
}

// Keyspace is one canvas's shared scope or one viewer's private scope.
// Implementations enforce the package's key, strict JSON and quota rules.
// List is sorted; Get returns a caller-owned value and whether the key exists.
// Set returns the new version; Delete reports whether it removed a value.
type Keyspace interface {
	List() ([]KeyInfo, error)
	Get(key string) (Value, bool, error)
	Set(key string, value []byte, opts WriteOptions) (version string, err error)
	Delete(key string, opts WriteOptions) (removed bool, err error)
}

// LocalStorage is what a canvas's localStorage holds for one viewer, as a log
// of JSON lines: ["key","value"] sets, ["key"] removes and [] clears.
type LocalStorage interface {
	// Open returns lines that replay to the current contents.
	Open() (io.ReadCloser, error)
	// Apply commits every change in the log it is given, or none. It runs
	// authorize under the canvas's data lock first.
	Apply(changes io.Reader, authorize Authorize) error
}

// Value pairs canonical JSON with its opaque version. Providers return
// unquoted [A-Za-z0-9_-]{1,128} tokens from Get and Set, valid only for this
// key in this key space until the next write or invalidation.
// Embedding RawMessage preserves its JSON encoding: versions never appear in
// values, count against quota, or change the v1 disk document.
type Value struct {
	json.RawMessage
	Version string
}

// WriteOptions is unconditional at its zero value for Keyspace writes; named
// record writes require a condition. Under the canvas's data lock a provider
// must first run Authorize (even for misses), then check the precondition, then
// commit. A mismatch returns ErrPrecondition with no changes.
type WriteOptions struct {
	Authorize  Authorize
	IfMatch    string // require an existing key with this version
	CreateOnly bool   // Set only: require an absent key instead
}
