// Package canvasdata is the hub's per-canvas key/value store: the data a
// sandboxed canvas keeps through the shell's scrim.storage bridge (#200), and
// that the machine API reads and writes for a canvas's shared scope.
//
// A canvas framed by the shell runs on an opaque origin (#138), so
// localStorage, sessionStorage, IndexedDB and cookies all throw inside it. This
// store is what it gets instead. The canvas never talks to it directly: the
// shell page relays each call over postMessage to the hub API, which applies
// the viewer's own credential and then calls in here.
//
// Each canvas's data is two kinds of key space ("buckets"):
//
//   - Shared: one per canvas. Everyone who may view the canvas reads it;
//     writing it needs write access to the canvas.
//   - Viewer: one per (canvas, signed-in viewer). Private to that viewer -- the
//     replacement for the localStorage the sandbox took away.
//
// Who may reach which bucket is the server's decision, not this package's: it
// stores and caps, it does not authorize. Its one authorization hook is the
// authorize callback Set and Delete run under the canvas's lock, so the server
// can re-decide a write against the canvas's current state at the moment it
// lands (see the server's storage handlers for why that is the right lock).
//
// Storage follows the internal/session pattern, one document per canvas: a
// whole-file JSON document at <metaDir>/canvas-data/<id>.json, written
// atomically (temp file + rename), cached in memory once read, and written
// through on every mutation. The hub is single-replica, so one process owning
// the files is the whole concurrency model.
//
// It FAILS CLOSED, per canvas. A file that exists but cannot be read or parsed
// puts that one canvas's data in an error state: every read and write of it
// fails until the hub restarts with the file repaired or removed, or the canvas
// is deleted (DeleteCanvas clears the error along with the file). A MISSING file
// is not a failure -- it is empty data, which is what every canvas starts with.
// Other canvases are unaffected by one canvas's corrupt file.
//
// Errors are deliberately path-free.
package canvasdata

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// DirName is the subdirectory of the meta directory the store keeps its
// per-canvas files in.
const DirName = "canvas-data"

// Limits. They are deliberately small: this is a place for a canvas's settings,
// a game's high score, a checklist's ticks -- not a database. Sizes count the
// key plus the compact JSON encoding of the value.
const (
	// MaxKeyLen is the longest key, in bytes.
	MaxKeyLen = 128
	// MaxValueBytes is the largest single value, compact-encoded.
	MaxValueBytes = 64 << 10
	// MaxValueDepth is the deepest a value's arrays and objects may nest, so
	// a hostile value cannot make a later decode recurse without bound.
	MaxValueDepth = 32
	// MaxKeysPerBucket is how many keys one bucket (the shared scope, or one
	// viewer's scope) may hold.
	MaxKeysPerBucket = 256
	// MaxBucketBytes is the most one bucket may hold.
	MaxBucketBytes = 512 << 10
	// MaxCanvasBytes is the most one canvas may hold across ALL its buckets, so
	// many viewers of one canvas cannot grow its file without bound.
	MaxCanvasBytes = 4 << 20
	// maxViewerIDLen bounds the viewer principal a bucket is keyed by.
	maxViewerIDLen = 320
)

// Scope names one of a canvas's two kinds of key space.
type Scope string

// The two scopes.
const (
	Shared Scope = "shared"
	Viewer Scope = "viewer"
)

// ParseScope returns the Scope named by s, or false for anything else.
func ParseScope(s string) (Scope, bool) {
	switch Scope(s) {
	case Shared, Viewer:
		return Scope(s), true
	default:
		return "", false
	}
}

// Bucket addresses one key space of a canvas: the shared scope, or one
// viewer's private scope.
type Bucket struct {
	Scope Scope
	// Viewer is the stable principal id (the server passes the session's IdP
	// subject) a Viewer-scope bucket belongs to. Required for Viewer, ignored
	// for Shared.
	Viewer string
}

// Errors callers map to responses. Every one is path-free.
var (
	ErrInvalidKey    = errors.New("canvas data: invalid key")
	ErrInvalidScope  = errors.New("canvas data: invalid scope")
	ErrInvalidValue  = errors.New("canvas data: value is not valid JSON")
	ErrValueTooLarge = errors.New("canvas data: value too large")
	ErrQuota         = errors.New("canvas data: storage quota exceeded")
	errUnreadable    = errors.New("canvas data: data file exists but cannot be read")
	errCorrupt       = errors.New("canvas data: data file is not valid JSON")
)

// IsUnavailable reports whether err is the fail-closed state of a canvas's
// data (an unreadable or corrupt file), as opposed to a bad request.
func IsUnavailable(err error) bool {
	return errors.Is(err, errUnreadable) || errors.Is(err, errCorrupt)
}

// keyPattern is what a key may look like: URL-path-safe without escaping, and
// starting with a letter or digit so "." and ".." -- which a browser and the
// mux would collapse out of the request path -- can never be keys.
var keyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

// ValidateKey reports whether key is a usable key.
func ValidateKey(key string) error {
	if len(key) == 0 || len(key) > MaxKeyLen || !keyPattern.MatchString(key) {
		return fmt.Errorf("%w: must be 1-%d characters of A-Z a-z 0-9 . _ : -, starting with a letter or digit", ErrInvalidKey, MaxKeyLen)
	}
	return nil
}

// KeyInfo describes one stored key.
type KeyInfo struct {
	Key string `json:"key"`
	// Size is the key's share of the bucket's quota: the key plus its value's
	// compact encoding, in bytes.
	Size int `json:"size"`
}

// document is one canvas's file.
type document struct {
	Shared  map[string]json.RawMessage            `json:"shared,omitempty"`
	Viewers map[string]map[string]json.RawMessage `json:"viewers,omitempty"`
}

// entry is one canvas's in-memory state. Its mutex is the canvas's data lock:
// every read and write of the canvas's data, and its deletion, hold it.
type entry struct {
	mu     sync.Mutex
	loaded bool
	doc    document
	err    error
}

// Store is the hub's canvas data store. Construct it with New. It is safe for
// concurrent use.
type Store struct {
	dir string

	mu sync.Mutex
	// entries is never pruned. An entry outlives its canvas on purpose: a
	// writer that looked an entry up before DeleteCanvas must find the SAME
	// entry (now empty) when it takes the lock, never a stale copy beside a
	// fresh one. The key space is canvas ids, as with the server's per-canvas
	// write locks, and a deleted canvas's entry holds no data.
	entries map[string]*entry
}

// New returns a Store keeping its files under <metaDir>/canvas-data. Nothing is
// read until a canvas's data is first touched.
func New(metaDir string) *Store {
	return &Store{
		dir:     filepath.Join(metaDir, DirName),
		entries: make(map[string]*entry),
	}
}

// entryFor returns id's entry, creating it unloaded.
func (s *Store) entryFor(id string) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	if !ok {
		e = &entry{}
		s.entries[id] = e
	}
	return e
}

// locked runs fn holding id's data lock, with the canvas's data loaded. It
// returns the fail-closed error without running fn when the data cannot be
// loaded.
func (s *Store) locked(id string, fn func(e *entry) error) error {
	if err := canvas.ValidateID(id); err != nil {
		return err
	}
	e := s.entryFor(id)
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.loaded {
		e.doc, e.err = s.read(id)
		e.loaded = true
	}
	if e.err != nil {
		return e.err
	}
	return fn(e)
}

// Get returns the value stored under key in bucket b of canvas id, and whether
// there was one.
func (s *Store) Get(id string, b Bucket, key string) (json.RawMessage, bool, error) {
	if err := validate(b, key); err != nil {
		return nil, false, err
	}
	var (
		val   json.RawMessage
		found bool
	)
	err := s.locked(id, func(e *entry) error {
		v, ok := e.doc.bucket(b)[key]
		if ok {
			val, found = slicesClone(v), true
		}
		return nil
	})
	return val, found, err
}

// List returns the keys in bucket b of canvas id, sorted.
func (s *Store) List(id string, b Bucket) ([]KeyInfo, error) {
	if err := validateBucket(b); err != nil {
		return nil, err
	}
	var out []KeyInfo
	err := s.locked(id, func(e *entry) error {
		m := e.doc.bucket(b)
		out = make([]KeyInfo, 0, len(m))
		for k, v := range m {
			out = append(out, KeyInfo{Key: k, Size: len(k) + len(v)})
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, err
}

// Set stores value under key in bucket b of canvas id. value must be valid
// JSON; it is stored compacted.
//
// authorize runs under the canvas's data lock, after the data is loaded and
// before anything changes; a non-nil error from it is returned unchanged and
// nothing is written. It is how the caller re-decides the write against the
// canvas's state at the moment it lands. nil authorizes unconditionally.
func (s *Store) Set(id string, b Bucket, key string, value []byte, authorize func() error) error {
	if err := validate(b, key); err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, value); err != nil {
		return ErrInvalidValue
	}
	if buf.Len() > MaxValueBytes {
		return ErrValueTooLarge
	}
	if nestingDepth(buf.Bytes()) > MaxValueDepth {
		return fmt.Errorf("%w: nested deeper than %d levels", ErrInvalidValue, MaxValueDepth)
	}
	compact := json.RawMessage(buf.Bytes())

	return s.locked(id, func(e *entry) error {
		if authorize != nil {
			if err := authorize(); err != nil {
				return err
			}
		}
		m := e.doc.bucket(b)
		old, existed := m[key]
		if !existed && len(m) >= MaxKeysPerBucket {
			return fmt.Errorf("%w: a scope holds at most %d keys", ErrQuota, MaxKeysPerBucket)
		}
		delta := len(compact) - len(old)
		if !existed {
			delta += len(key)
		}
		if bucketBytes(m)+delta > MaxBucketBytes {
			return fmt.Errorf("%w: a scope holds at most %d bytes", ErrQuota, MaxBucketBytes)
		}
		if e.doc.bytes()+delta > MaxCanvasBytes {
			return fmt.Errorf("%w: a canvas holds at most %d bytes", ErrQuota, MaxCanvasBytes)
		}

		next := e.doc.clone()
		next.ensureBucket(b)[key] = compact
		if err := s.write(id, next); err != nil {
			return err
		}
		e.doc = next
		return nil
	})
}

// Delete removes key from bucket b of canvas id, reporting whether it was
// there. authorize is as for Set; a miss still runs it, so a caller with no
// write access learns nothing about which keys exist.
func (s *Store) Delete(id string, b Bucket, key string, authorize func() error) (bool, error) {
	if err := validate(b, key); err != nil {
		return false, err
	}
	var removed bool
	err := s.locked(id, func(e *entry) error {
		if authorize != nil {
			if err := authorize(); err != nil {
				return err
			}
		}
		if _, ok := e.doc.bucket(b)[key]; !ok {
			return nil
		}
		next := e.doc.clone()
		next.removeKey(b, key)
		if err := s.write(id, next); err != nil {
			return err
		}
		e.doc = next
		removed = true
		return nil
	})
	return removed, err
}

// DeleteCanvas removes every byte stored for canvas id -- every scope, every
// viewer -- and its file. It also clears a fail-closed state, so deleting a
// canvas whose data file is corrupt is the way to recover it. A canvas with no
// data is a no-op.
func (s *Store) DeleteCanvas(id string) error {
	if err := canvas.ValidateID(id); err != nil {
		return err
	}
	e := s.entryFor(id)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := os.Remove(s.path(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		// The file is still there, but the canvas is going: fail closed rather
		// than keep serving the cached document.
		e.doc, e.err, e.loaded = document{}, errUnreadable, true
		return errors.New("canvas data: removing data file failed")
	}
	e.doc, e.err, e.loaded = document{}, nil, true
	return nil
}

// orphanedDir is where PruneOrphans moves data it finds without a canvas.
const orphanedDir = "orphaned"

// quarantine moves canvas id's data file into orphanedDir and empties its
// cached entry, so the id starts empty but nothing is destroyed.
func (s *Store) quarantine(id string) error {
	e := s.entryFor(id)
	e.mu.Lock()
	defer e.mu.Unlock()
	dir := filepath.Join(s.dir, orphanedDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.New("canvas data: creating the orphaned-data directory failed")
	}
	dst := filepath.Join(dir, id+"."+strconv.FormatInt(time.Now().UnixNano(), 10)+".json")
	if err := os.Rename(s.path(id), dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
		e.doc, e.err, e.loaded = document{}, errUnreadable, true
		return errors.New("canvas data: moving orphaned data aside failed")
	}
	e.doc, e.err, e.loaded = document{}, nil, true
	return nil
}

// PruneOrphans moves aside the data of every canvas keep reports false for --
// the data a canvas removed out of band (not through DeleteCanvas) left behind,
// so a canvas later created with the same id never inherits it. It MOVES rather
// than deletes, into <dir>/orphaned/<id>.<unix-nanos>.json: a startup sweep
// runs before anyone can look, and a canvases volume that is briefly missing
// or empty at boot would otherwise erase every canvas's data. keep should
// report false only for a canvas confirmed gone. It also removes abandoned
// temp files. Best-effort: the first error is returned after the whole sweep
// has been attempted.
func (s *Store) PruneOrphans(keep func(id string) bool) error {
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return errors.New("canvas data: listing data files failed")
	}
	var first error
	for _, de := range ents {
		name := de.Name()
		if de.IsDir() {
			continue
		}
		if strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".tmp") {
			_ = os.Remove(filepath.Join(s.dir, name))
			continue
		}
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || canvas.ValidateID(id) != nil || keep(id) {
			continue
		}
		if err := s.quarantine(id); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// path returns canvas id's data file. id is validated by every caller.
func (s *Store) path(id string) string {
	return filepath.Join(s.dir, id+".json")
}

// read loads canvas id's document. A missing file is empty data.
func (s *Store) read(id string) (document, error) {
	data, err := os.ReadFile(s.path(id))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return document{}, nil
		}
		return document{}, errUnreadable
	}
	var d document
	if err := json.Unmarshal(data, &d); err != nil {
		return document{}, errCorrupt
	}
	return d, nil
}

// write persists d as canvas id's document atomically (temp file + rename), or
// removes the file when d holds nothing. Owner-only: viewer data is private.
func (s *Store) write(id string, d document) error {
	if d.empty() {
		if err := os.Remove(s.path(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return errors.New("canvas data: removing data file failed")
		}
		return nil
	}
	data, err := json.Marshal(d)
	if err != nil {
		return errors.New("canvas data: encoding data failed")
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return errors.New("canvas data: creating data dir failed")
	}
	tmp, err := os.CreateTemp(s.dir, "."+id+"-*.json.tmp")
	if err != nil {
		return errors.New("canvas data: creating temp data file failed")
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }() // no-op once renamed

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return errors.New("canvas data: writing temp data file failed")
	}
	if err := tmp.Close(); err != nil {
		return errors.New("canvas data: closing temp data file failed")
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return errors.New("canvas data: setting data file permissions failed")
	}
	if err := os.Rename(tmpPath, s.path(id)); err != nil {
		return errors.New("canvas data: renaming data file into place failed")
	}
	return nil
}

// validate checks b and key.
func validate(b Bucket, key string) error {
	if err := validateBucket(b); err != nil {
		return err
	}
	return ValidateKey(key)
}

// validateBucket checks b.
// nestingDepth returns how deeply data's arrays and objects nest. data must be
// valid JSON; brackets inside strings are skipped.
func nestingDepth(data []byte) int {
	depth, deepest := 0, 0
	inString, escaped := false, false
	for _, c := range data {
		switch {
		case inString:
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
		case c == '"':
			inString = true
		case c == '[' || c == '{':
			depth++
			deepest = max(deepest, depth)
		case c == ']' || c == '}':
			depth--
		}
	}
	return deepest
}

func validateBucket(b Bucket) error {
	switch b.Scope {
	case Shared:
	case Viewer:
		if b.Viewer == "" || len(b.Viewer) > maxViewerIDLen {
			return fmt.Errorf("%w: viewer scope needs a viewer", ErrInvalidScope)
		}
	default:
		return ErrInvalidScope
	}
	return nil
}

// bucket returns b's map, nil (readable as empty) when it does not exist.
func (d document) bucket(b Bucket) map[string]json.RawMessage {
	if b.Scope == Shared {
		return d.Shared
	}
	return d.Viewers[b.Viewer]
}

// ensureBucket returns b's map, creating it. d must be a private clone.
func (d *document) ensureBucket(b Bucket) map[string]json.RawMessage {
	if b.Scope == Shared {
		if d.Shared == nil {
			d.Shared = make(map[string]json.RawMessage)
		}
		return d.Shared
	}
	if d.Viewers == nil {
		d.Viewers = make(map[string]map[string]json.RawMessage)
	}
	m := d.Viewers[b.Viewer]
	if m == nil {
		m = make(map[string]json.RawMessage)
		d.Viewers[b.Viewer] = m
	}
	return m
}

// removeKey deletes key from b, dropping a bucket it empties. d must be a
// private clone.
func (d *document) removeKey(b Bucket, key string) {
	if b.Scope == Shared {
		delete(d.Shared, key)
		if len(d.Shared) == 0 {
			d.Shared = nil
		}
		return
	}
	delete(d.Viewers[b.Viewer], key)
	if len(d.Viewers[b.Viewer]) == 0 {
		delete(d.Viewers, b.Viewer)
	}
	if len(d.Viewers) == 0 {
		d.Viewers = nil
	}
}

// clone copies d's maps (not its values, which are never mutated in place), so
// a write that fails to persist leaves the in-memory view untouched.
func (d document) clone() document {
	var out document
	if d.Shared != nil {
		out.Shared = make(map[string]json.RawMessage, len(d.Shared))
		for k, v := range d.Shared {
			out.Shared[k] = v
		}
	}
	if d.Viewers != nil {
		out.Viewers = make(map[string]map[string]json.RawMessage, len(d.Viewers))
		for viewer, m := range d.Viewers {
			cm := make(map[string]json.RawMessage, len(m))
			for k, v := range m {
				cm[k] = v
			}
			out.Viewers[viewer] = cm
		}
	}
	return out
}

// bytes is d's total size against MaxCanvasBytes.
func (d document) bytes() int {
	n := bucketBytes(d.Shared)
	for _, m := range d.Viewers {
		n += bucketBytes(m)
	}
	return n
}

func (d document) empty() bool {
	return len(d.Shared) == 0 && len(d.Viewers) == 0
}

func bucketBytes(m map[string]json.RawMessage) int {
	n := 0
	for k, v := range m {
		n += len(k) + len(v)
	}
	return n
}

func slicesClone(v json.RawMessage) json.RawMessage {
	return append(json.RawMessage(nil), v...)
}
