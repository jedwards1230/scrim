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
//   - Viewer: one per (canvas, signed-in viewer). Private to that viewer from
//     every OTHER viewer -- the replacement for the localStorage the sandbox
//     took away. Not private from the canvas's author, whose script reads it
//     in the viewer's browser, nor from the hub's operator.
//
// The two are budgeted separately (MaxSharedBytes, and MaxViewerBytes per
// viewer within MaxViewersBytes for them all), so viewers filling their own
// scopes can never lock the owner out of the shared one.
//
// Who may reach which bucket is the server's decision, not this package's: it
// stores and caps, it does not authorize. Its one authorization hook is the
// Authorize callback Set and Delete run under the canvas's lock, so the server
// can re-decide a write against the canvas's current state at the moment it
// lands (see the server's storage handlers for why that is the right lock).
//
// A viewer's localStorage is a third kind, kept apart from the other two: see
// local.go. The rest of this comment is about the document that holds them.
//
// Storage follows the internal/session pattern, one document per canvas: a
// whole-file JSON document at <metaDir>/canvas-data/<id>.json, written
// atomically (temp file, fsync, rename, fsync of the directory), cached in
// memory once read, and written through on every mutation. The hub is
// single-replica, so one process owning the files is the whole concurrency
// model. Every value is stored in one canonical encoding (see normalizeValue),
// and a document read back from disk is held to the same grammar and caps as a
// write, so a file edited or damaged out of band cannot smuggle in what the API
// would refuse.
//
// It FAILS CLOSED, per canvas. A file that exists but does not parse or does
// not validate puts that one canvas's data in an error state: every read and
// write of it fails until the hub restarts with the file repaired or removed,
// or the canvas's data is purged (Purge, ClearForCreate). A file that cannot be
// READ (EIO, EMFILE, a permission error) fails that one request and is retried
// on the next, so a transient error never sticks. A MISSING file is not a
// failure -- it is empty data, which is what every canvas starts with. Other
// canvases are unaffected by one canvas's bad file.
//
// Errors are deliberately path-free.
package canvasdata

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// DirName is the subdirectory of the meta directory the store keeps its
// per-canvas files in.
const DirName = "canvas-data"

// OrphanedDirName is the subdirectory of DirName that data is moved into when
// it is set aside rather than deleted (see ClearForCreate and Purge). Nothing
// reads it back; an operator may delete it.
const OrphanedDirName = "orphaned"

// Limits. They are deliberately small: this is a place for a canvas's settings,
// a game's high score, a checklist's ticks -- not a database. Sizes count the
// key plus the canonical encoding of the value; a viewer's scope also counts
// its viewer id and the link ids recorded with it.
const (
	// MaxKeyLen is the longest key, in bytes.
	MaxKeyLen = 128
	// MaxValueBytes is the largest single value, canonically encoded.
	MaxValueBytes = 64 << 10
	// MaxValueDepth is the deepest a value's arrays and objects may nest, so
	// a hostile value cannot make a later decode recurse without bound.
	MaxValueDepth = 32
	// MaxKeysPerBucket is how many keys one bucket (the shared scope, or one
	// viewer's scope) may hold.
	MaxKeysPerBucket = 256
	// MaxSharedBytes is the most a canvas's shared scope may hold. Viewer data
	// never counts against it.
	MaxSharedBytes = 512 << 10
	// MaxViewerBytes is the most one viewer's scope may hold.
	MaxViewerBytes = 64 << 10
	// MaxViewersBytes is the most all of a canvas's viewer scopes may hold
	// together, so many viewers of one canvas cannot grow its file without
	// bound. The owner can clear them (PurgeViewers).
	MaxViewersBytes = 4 << 20
	// maxLinksPerViewer bounds the share-link ids recorded with one viewer's
	// scope; the oldest is dropped past it.
	maxLinksPerViewer = 16
	// maxFileBytes is the largest data file the store will read. A file within
	// every cap above is far smaller; a larger one is corrupt.
	maxFileBytes = 32 << 20
	// docVersion is the document format version, the file's "v".
	docVersion = 1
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
	// Viewer is the typed principal key a Viewer-scope bucket belongs to,
	// "<kind>:<id>" -- the server passes "sub:<base64url(IdP subject)>" (see
	// ValidateViewer). Required for Viewer, ignored for Shared.
	Viewer string
}

// Authorize re-decides a write under the canvas's data lock, after the data is
// loaded and before anything changes; a non-nil error is returned to the
// caller unchanged and nothing is written. For a viewer-scope write it also
// returns the id of the share link the writer's access comes through, or ""
// when they may view the canvas without one: the store records it with the
// viewer's scope, so revoking that link can find the data it let in (see
// ReconcileViewers). nil authorizes unconditionally.
type Authorize func() (link string, err error)

// Errors callers map to responses. Every one is path-free.
var (
	ErrInvalidKey    = errors.New("canvas data: invalid key")
	ErrInvalidScope  = errors.New("canvas data: invalid scope")
	ErrInvalidValue  = errors.New("canvas data: value is not a valid JSON document")
	ErrValueTooLarge = errors.New("canvas data: value too large")
	ErrQuota         = errors.New("canvas data: storage quota exceeded")
	ErrPrecondition  = errors.New("canvas data: key precondition failed")
	ErrUnavailable   = errors.New("canvas data: storage unavailable")
	errUnreadable    = errors.New("canvas data: data file exists but cannot be read")
	errCorrupt       = errors.New("canvas data: data file is not a valid data document")
	ErrPurgeFailed   = errors.New("canvas data: data that should have been removed could not be")
)

// IsUnavailable reports whether err is the fail-closed state of a canvas's
// data (an unreadable, corrupt or unremovable file), as opposed to a bad
// request.
func IsUnavailable(err error) bool {
	return errors.Is(err, ErrUnavailable) || errors.Is(err, errUnreadable) || errors.Is(err, errCorrupt) || errors.Is(err, ErrPurgeFailed)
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

// viewerPattern is a typed viewer key: a short lowercase kind, a colon, and an
// id in the base64url alphabet. Callers encode the principal's id (the server
// base64url-encodes an IdP subject, which may hold any character), so the
// grammar stays this narrow. 400 characters is a 300-byte id; an OIDC subject
// is at most 255. The kind leaves room for principals that are not an IdP
// subject (#188) without a later migration having to guess what an untyped
// key meant.
var viewerPattern = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}:[A-Za-z0-9_-]{1,400}$`)

// ValidateViewer reports whether v is a usable viewer key.
func ValidateViewer(v string) error {
	if !viewerPattern.MatchString(v) {
		return fmt.Errorf("%w: viewer scope needs a typed viewer key", ErrInvalidScope)
	}
	return nil
}

// linkPattern is a share link's public id as canvas.NewLink mints it.
var linkPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// KeyInfo describes one stored key.
type KeyInfo struct {
	Key string `json:"key"`
	// Size is the key's share of the scope's quota: the key plus its value's
	// canonical encoding, in bytes.
	Size int `json:"size"`
}

// document is one canvas's file.
type document struct {
	V       int                    `json:"v"`
	Shared  map[string]Value       `json:"shared,omitempty"`
	Viewers map[string]*viewerData `json:"viewers,omitempty"`
}

// viewerData is one viewer's scope.
type viewerData struct {
	Data map[string]Value `json:"data"`
	// Links are the share-link ids this viewer's writes came through, oldest
	// first. ReconcileViewers keeps the scope while any of them still exists.
	Links []string `json:"links,omitempty"`
}

// entry is one canvas's in-memory state. Its mutex is the canvas's data lock:
// every read and write of the canvas's data, and its removal, hold it.
type entry struct {
	mu     sync.Mutex
	loaded bool
	doc    document
	// local indexes the localStorage logs read so far, by viewer key (see
	// local.go).
	local map[string]*localIndex
	// err is a STICKY failure (a corrupt file, data that could not be
	// purged): every access returns it until the data is purged or the hub
	// restarts. A transient read error is never stored here.
	err error
}

// reset makes the canvas's data empty in memory, or err to every access.
func (e *entry) reset(err error) {
	e.doc, e.local, e.err, e.loaded = document{}, nil, err, true
}

// Store is the hub's canvas data store. Construct it with New. It is safe for
// concurrent use.
type Store struct {
	dir string

	mu sync.Mutex
	// entries is never pruned. An entry outlives its canvas on purpose: a
	// writer that looked an entry up before a purge must find the SAME entry
	// (now empty) when it takes the lock, never a stale copy beside a fresh
	// one. The key space is canvas ids, as with the server's per-canvas write
	// locks, and a purged canvas's entry holds no data.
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
	if e.err != nil {
		return e.err
	}
	if !e.loaded {
		doc, err := s.read(id)
		switch {
		case errors.Is(err, errCorrupt):
			e.err = err
			return err
		case err != nil:
			// Transient: fail this request, retry the read on the next.
			return err
		}
		e.doc, e.loaded = doc, true
	}
	return fn(e)
}

// Bind selects the key space for a request. Even a long-lived binding must
// resolve the current data under lock, not retain a pre-purge document.
func (s *Store) Bind(id string, b Bucket) Keyspace {
	return diskBucket{s, id, b}
}

type diskBucket struct {
	store *Store
	id    string
	b     Bucket
}

func (d diskBucket) Get(key string) (Value, bool, error) {
	if err := validate(d.b, key); err != nil {
		return Value{}, false, err
	}
	var val Value
	var found bool
	err := d.store.locked(d.id, func(e *entry) error {
		m := e.doc.bucket(d.b)
		val, found = m[key]
		if found {
			// Versions are process-local: a restart invalidates old matches
			// safely. Mint one on first read, without rewriting legacy data.
			if val.Version == "" {
				val.Version = rand.Text()
				m[key] = val
			}
			val.RawMessage = slices.Clone(val.RawMessage)
		}
		return nil
	})
	return val, found, err
}

func (d diskBucket) List() ([]KeyInfo, error) {
	if err := validateBucket(d.b); err != nil {
		return nil, err
	}
	var out []KeyInfo
	err := d.store.locked(d.id, func(e *entry) error {
		m := e.doc.bucket(d.b)
		out = make([]KeyInfo, 0, len(m))
		for k, v := range m {
			out = append(out, KeyInfo{Key: k, Size: len(k) + len(v.RawMessage)})
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, err
}

// check always reauthorizes before testing a version or revealing a miss.
// An existing but not yet read value has no version and cannot match one.
func (o WriteOptions) check(current Value, found bool) (string, error) {
	var link string
	if o.Authorize != nil {
		var err error
		link, err = o.Authorize()
		if err != nil {
			return "", err
		}
	}
	if (o.CreateOnly && found) || (o.IfMatch != "" && current.Version != o.IfMatch) {
		return "", ErrPrecondition
	}
	return link, nil
}

func (d diskBucket) Set(key string, value []byte, opts WriteOptions) (string, error) {
	if err := validate(d.b, key); err != nil {
		return "", err
	}
	if len(value) > MaxValueBytes*2 {
		// Far past the cap before normalizing: refuse without parsing it.
		return "", ErrValueTooLarge
	}
	canon, err := normalizeValue(value)
	if err != nil {
		return "", err
	}
	if len(canon) > MaxValueBytes {
		return "", ErrValueTooLarge
	}

	var version string
	err = d.store.locked(d.id, func(e *entry) error {
		current, found := e.doc.bucket(d.b)[key]
		link, err := opts.check(current, found)
		if err != nil {
			return err
		}
		next := e.doc.clone()
		// A fresh token even for identical bytes prevents a stale write
		// after a delete/recreate or a change that was later undone.
		v := Value{RawMessage: canon, Version: rand.Text()}
		next.ensureBucket(d.b)[key] = v
		if d.b.Scope == Viewer && link != "" {
			next.Viewers[d.b.Viewer].addLink(link)
		}
		if err := next.checkCaps(d.b); err != nil {
			return err
		}
		if err := d.store.commit(d.id, e, next); err != nil {
			return err
		}
		version = v.Version
		return nil
	})
	return version, err
}

func (d diskBucket) Delete(key string, opts WriteOptions) (bool, error) {
	if err := validate(d.b, key); err != nil {
		return false, err
	}
	var removed bool
	err := d.store.locked(d.id, func(e *entry) error {
		current, found := e.doc.bucket(d.b)[key]
		if _, err := opts.check(current, found); err != nil {
			return err
		}
		if !found {
			return nil
		}
		next := e.doc.clone()
		next.removeKey(d.b, key)
		if err := d.store.commit(d.id, e, next); err != nil {
			return err
		}
		removed = true
		return nil
	})
	return removed, err
}

// PurgeViewers removes every viewer's scope of canvas id, leaving the shared
// scope. It is how the owner (or the hub's operator) frees the viewers' quota
// without reading what is in it. authorize is as for Delete.
func (s *Store) PurgeViewers(id string, authorize func() error) error {
	return s.locked(id, func(e *entry) error {
		if authorize != nil {
			if err := authorize(); err != nil {
				return err
			}
		}
		aside, err := s.setLocalAside(id)
		if err != nil {
			return errors.New("canvas data: removing data file failed")
		}
		if aside != "" {
			e.local = nil
			_ = os.RemoveAll(aside) // as in discard
		}
		if len(e.doc.Viewers) == 0 {
			return nil
		}
		next := e.doc.clone()
		next.Viewers = nil
		return s.commit(id, e, next)
	})
}

// ReconcileViewers removes the scope of every viewer of canvas id that keep
// reports false for. keep gets the viewer key and the share-link ids recorded
// with its scope. The server calls it after a canvas's grants shrink, so data
// a viewer stored while they had access does not outlive that access.
func (s *Store) ReconcileViewers(id string, keep func(viewer string, links []string) bool) error {
	return s.locked(id, func(e *entry) error {
		localErr := s.reconcileLocal(id, e, keep)
		var drop []string
		for v, vd := range e.doc.Viewers {
			if !keep(v, slices.Clone(vd.Links)) {
				drop = append(drop, v)
			}
		}
		if len(drop) == 0 {
			return localErr
		}
		next := e.doc.clone()
		for _, v := range drop {
			delete(next.Viewers, v)
		}
		if len(next.Viewers) == 0 {
			next.Viewers = nil
		}
		return errors.Join(localErr, s.commit(id, e, next))
	})
}

// Purge removes every byte stored for canvas id -- every scope, every viewer --
// for a canvas that is being deleted. It also clears a fail-closed state, so
// purging a canvas whose data file is corrupt is the way to recover it. A
// canvas with no data is a no-op.
//
// The file is removed; failing that, moved aside into OrphanedDirName;
// failing that, truncated to an empty file, which read honours as "no data"
// (a tombstone that, unlike an in-memory flag, survives a restart). If even
// that fails, the canvas's data is left fail-closed (every access errors)
// until the hub restarts, and the next ClearForCreate of the id refuses a
// canvas that would reuse it.
func (s *Store) Purge(id string) error {
	if err := canvas.ValidateID(id); err != nil {
		return err
	}
	e := s.entryFor(id)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := s.discard(id); err != nil {
		e.reset(ErrPurgeFailed)
		return err
	}
	e.reset(nil)
	return nil
}

// held is the disk adapter's handle for the duration of Hold.
type held struct {
	s  *Store
	id string
	e  *entry
}

// Purge removes every byte stored for the held canvas, as Store.Purge does.
// When it cannot (IsPurgeFailed), the caller must abort or undo its change.
// The data remains on disk without changing the store's prior fail-closed state.
func (h *held) Purge() error {
	if err := h.s.discard(h.id); err != nil {
		// Reload from disk on next use unless access is already blocked.
		h.e.doc, h.e.local, h.e.loaded = document{}, nil, false
		return ErrPurgeFailed
	}
	h.e.reset(nil)
	return nil
}

// FailClosed makes every access to the held canvas's data error until the hub
// restarts, as a failed Store.Purge does: for a change that could neither
// purge the data nor undo itself, so the data must not reach the new author.
func (h *held) FailClosed() {
	h.e.reset(ErrPurgeFailed)
}

// Hold runs fn with canvas id's data lock held, for a canvas changing hands or
// content (#200). fn reads the state it decides on, makes its change and
// purges, all under the lock, so a storage request racing it waits and then
// sees the result, and a second change of hands racing it decides on the
// first one's outcome. Hold returns fn's error.
func (s *Store) Hold(id string, fn func(Held) error) error {
	if err := canvas.ValidateID(id); err != nil {
		return err
	}
	e := s.entryFor(id)
	e.mu.Lock()
	defer e.mu.Unlock()
	return fn(&held{s: s, id: id, e: e})
}

// IsPurgeFailed reports whether err is a purge that could not remove a
// canvas's data.
func IsPurgeFailed(err error) bool {
	return errors.Is(err, ErrPurgeFailed)
}

// discard makes canvas id's data durably gone, or leaves all of it where it
// was. The caller holds id's data lock.
func (s *Store) discard(id string) error {
	aside, err := s.setLocalAside(id)
	if err != nil {
		var le *os.LinkError
		if errors.As(err, &le) {
			err = le.Err
		}
		return fmt.Errorf("%w: %w", ErrPurgeFailed, err)
	}
	if err := s.discardDocument(id); err != nil {
		if aside != "" && os.Rename(aside, s.localDir(id)) != nil {
			err = fmt.Errorf("%w; localStorage could not be put back and is gone", err)
		}
		return err
	}
	if aside != "" {
		// Nothing can reach it any more. CleanTemp removes what this leaves.
		_ = os.RemoveAll(aside)
	}
	return nil
}

// discardDocument makes canvas id's document durably gone: removed, else moved
// aside, else truncated to the empty-file tombstone. The caller holds id's
// data lock.
func (s *Store) discardDocument(id string) error {
	err := os.Remove(s.path(id))
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		// Make the removal durable, as write() does its rename: a crash must
		// not bring back data a new owner's script would then read.
		syncDir(s.dir)
		return nil
	}
	if s.moveAside(id) == nil {
		return nil
	}
	if s.truncate(id) == nil {
		return nil
	}
	// ErrPurgeFailed, carrying the removal's own cause for the caller's log:
	// the cause only, never the PathError's path, which names the canvas.
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return fmt.Errorf("%w: %w", ErrPurgeFailed, err)
}

// truncate empties canvas id's data file in place -- the last resort when the
// data directory cannot be written but the file can -- and syncs it. It fails
// only when it could not truncate, so a failure leaves the data untouched. An empty
// file is never written otherwise (write() renames a complete document into
// place), so read takes it as the tombstone of purged data.
func (s *Store) truncate(id string) error {
	fi, err := os.Lstat(s.path(id))
	if err != nil || !fi.Mode().IsRegular() {
		return ErrPurgeFailed
	}
	f, err := os.OpenFile(s.path(id), os.O_WRONLY|os.O_TRUNC, 0) //nolint:gosec // the store's own data file; id is validated by every caller
	if err != nil {
		return ErrPurgeFailed
	}
	// The bytes are gone from here on: what the store reads back is the empty
	// tombstone, so a failed sync or close below does not undo the purge.
	// Syncing is best effort, as the directory sync after a remove is.
	_ = fsync(f)
	_ = f.Close()
	return nil
}

// ClearForCreate makes sure canvas id starts with no data, for a canvas about
// to be created with that id. Data still on disk under the id -- left by a
// canvas removed out of band, or one whose Purge failed -- is moved aside into
// OrphanedDirName rather than deleted (nothing is destroyed if, say, the
// canvases volume was briefly missing and the "new" canvas is really an old
// one). It errors when the data cannot be moved aside; the caller must then
// refuse the create, or the new canvas would inherit it.
func (s *Store) ClearForCreate(id string) error {
	if err := canvas.ValidateID(id); err != nil {
		return err
	}
	e := s.entryFor(id)
	e.mu.Lock()
	defer e.mu.Unlock()
	// A move that fails halfway leaves disk and memory apart, so read the disk
	// again on next use. A sticky e.err stays.
	e.doc, e.local, e.loaded = document{}, nil, false
	if err := s.moveAside(id); err != nil && !s.isTombstone(id) {
		return err
	}
	if err := s.moveLocalAside(id); err != nil {
		return err
	}
	e.reset(nil)
	return nil
}

// Holds reports whether anything is stored on disk for canvas id: a data
// file other than the empty tombstone a truncating purge leaves. A file that
// cannot be inspected counts as holding data.
func (s *Store) Holds(id string) bool {
	if canvas.ValidateID(id) != nil {
		return false
	}
	if _, err := os.Lstat(s.localDir(id)); !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return true
	}
	fi, err := os.Lstat(s.path(id))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false
	}
	return err != nil || !fi.Mode().IsRegular() || fi.Size() > 0
}

// isTombstone reports whether canvas id's data file is the empty file a
// truncating purge leaves: nothing a new canvas could inherit.
func (s *Store) isTombstone(id string) bool {
	fi, err := os.Lstat(s.path(id))
	return err == nil && fi.Mode().IsRegular() && fi.Size() == 0
}

// moveAside renames canvas id's data file into OrphanedDirName. A missing file
// is a no-op. The caller holds id's data lock.
func (s *Store) moveAside(id string) error {
	if _, err := os.Lstat(s.path(id)); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		// Absent -- or a path component is not a directory, so it cannot exist.
		return nil
	}
	dir := filepath.Join(s.dir, OrphanedDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.New("canvas data: creating the orphaned-data directory failed")
	}
	dst := filepath.Join(dir, id+"."+strconv.FormatInt(time.Now().UnixNano(), 10)+".json")
	if err := os.Rename(s.path(id), dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.New("canvas data: moving data aside failed")
	}
	syncDir(s.dir)
	return nil
}

// CleanTemp removes temp files a write abandoned (a crash between create and
// rename) and localStorage a purge had set aside. It touches nothing else:
// which data belongs to a live canvas is decided when an id is created
// (ClearForCreate), never by a sweep.
func (s *Store) CleanTemp() error {
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return errors.New("canvas data: listing data files failed")
	}
	for _, de := range ents {
		name := de.Name()
		if strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".tmp") &&
			(de.Type().IsRegular() || (de.IsDir() && strings.HasPrefix(name, ".local-"))) {
			_ = os.RemoveAll(filepath.Join(s.dir, name))
		}
	}
	return nil
}

// commit persists next as canvas id's document and makes it current. The
// caller holds id's data lock.
func (s *Store) commit(id string, e *entry, next document) error {
	if err := s.write(id, next); err != nil {
		return err
	}
	e.doc = next
	return nil
}

// path returns canvas id's data file. id is validated by every caller.
func (s *Store) path(id string) string {
	return filepath.Join(s.dir, id+".json")
}

// read loads canvas id's document. A missing file, or an empty one (a purge's
// tombstone), is empty data; one that cannot be read is errUnreadable (transient); one that does not parse or
// validate is errCorrupt.
func (s *Store) read(id string) (document, error) {
	f, err := os.Open(s.path(id))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return document{}, nil
		}
		return document{}, errUnreadable
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return document{}, errUnreadable
	}
	if len(data) > maxFileBytes {
		return document{}, errCorrupt
	}
	if len(data) == 0 {
		// The tombstone a purge leaves when it can only truncate (see
		// truncate): the data is gone, durably.
		return document{}, nil
	}
	d, err := parseDocument(data)
	if err != nil {
		return document{}, errCorrupt
	}
	return d, nil
}

// parseDocument decodes and validates a data file: the same strictness as the
// API (no duplicate keys anywhere, nothing unknown, canonical values, every
// key, viewer and link well-formed, every cap respected).
func parseDocument(data []byte) (document, error) {
	// A document is at most 4 levels of its own above a value.
	if err := checkTokens(data, MaxValueDepth+4); err != nil {
		return document{}, err
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	var d document
	if err := dec.Decode(&d); err != nil {
		return document{}, err
	}
	if d.V != docVersion {
		return document{}, errors.New("unknown document version")
	}
	if err := validateValues(d.Shared); err != nil {
		return document{}, err
	}
	for v, vd := range d.Viewers {
		if ValidateViewer(v) != nil || vd == nil || len(vd.Links) > maxLinksPerViewer {
			return document{}, errors.New("invalid viewer scope")
		}
		for _, l := range vd.Links {
			if !linkPattern.MatchString(l) {
				return document{}, errors.New("invalid link id")
			}
		}
		if err := validateValues(vd.Data); err != nil {
			return document{}, err
		}
	}
	if err := d.checkCaps(Bucket{Scope: Shared}); err != nil {
		return document{}, err
	}
	for v := range d.Viewers {
		if err := d.checkCaps(Bucket{Scope: Viewer, Viewer: v}); err != nil {
			return document{}, err
		}
	}
	return d, nil
}

// validateValues checks every key and value of one scope as Set would.
func validateValues(m map[string]Value) error {
	for k, v := range m {
		if ValidateKey(k) != nil || len(v.RawMessage) > MaxValueBytes {
			return errors.New("invalid entry")
		}
		canon, err := normalizeValue(v.RawMessage)
		if err != nil || string(canon) != string(v.RawMessage) {
			return errors.New("non-canonical value")
		}
	}
	return nil
}

// write persists d as canvas id's document atomically and durably (temp file,
// fsync, rename, fsync of the directory), or removes the file when d holds
// nothing. Owner-only: viewer data is private.
func (s *Store) write(id string, d document) error {
	if d.empty() {
		if err := os.Remove(s.path(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return errors.New("canvas data: removing data file failed")
		}
		syncDir(s.dir)
		return nil
	}
	d.V = docVersion
	data, err := json.Marshal(d)
	if err != nil {
		return errors.New("canvas data: encoding data failed")
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return errors.New("canvas data: creating data dir failed")
	}
	return writeAtomic(s.dir, s.path(id), data)
}

// writeAtomic writes data to dst through a temp file in tmpDir: fsync, rename,
// fsync of dst's directory.
func writeAtomic(tmpDir, dst string, data []byte) error {
	tmp, err := os.CreateTemp(tmpDir, "."+strings.TrimSuffix(filepath.Base(dst), ".json")+"-*.json.tmp")
	if err != nil {
		return errors.New("canvas data: creating temp data file failed")
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }() // no-op once renamed

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return errors.New("canvas data: setting data file permissions failed")
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return errors.New("canvas data: writing temp data file failed")
	}
	if err := fsync(tmp); err != nil {
		_ = tmp.Close()
		return errors.New("canvas data: syncing temp data file failed")
	}
	if err := tmp.Close(); err != nil {
		return errors.New("canvas data: closing temp data file failed")
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return errors.New("canvas data: renaming data file into place failed")
	}
	syncDir(filepath.Dir(dst))
	return nil
}

// fsync flushes f to stable storage. A variable so a test can observe it.
var fsync = (*os.File).Sync

// syncDir fsyncs dir so a rename or removal in it survives a crash.
// Best-effort: not every platform can sync a directory.
func syncDir(dir string) {
	if f, err := os.Open(dir); err == nil { //nolint:gosec // dir is the store's own data directory, never request input
		_ = fsync(f)
		_ = f.Close()
	}
}

// validate checks b and key.
func validate(b Bucket, key string) error {
	if err := validateBucket(b); err != nil {
		return err
	}
	return ValidateKey(key)
}

// validateBucket checks b.
func validateBucket(b Bucket) error {
	switch b.Scope {
	case Shared:
		return nil
	case Viewer:
		return ValidateViewer(b.Viewer)
	default:
		return ErrInvalidScope
	}
}

// bucket returns b's map, nil (readable as empty) when it does not exist.
func (d document) bucket(b Bucket) map[string]Value {
	if b.Scope == Shared {
		return d.Shared
	}
	if vd := d.Viewers[b.Viewer]; vd != nil {
		return vd.Data
	}
	return nil
}

// ensureBucket returns b's map, creating it. d must be a private clone.
func (d *document) ensureBucket(b Bucket) map[string]Value {
	if b.Scope == Shared {
		if d.Shared == nil {
			d.Shared = make(map[string]Value)
		}
		return d.Shared
	}
	if d.Viewers == nil {
		d.Viewers = make(map[string]*viewerData)
	}
	vd := d.Viewers[b.Viewer]
	if vd == nil {
		vd = &viewerData{}
		d.Viewers[b.Viewer] = vd
	}
	if vd.Data == nil {
		vd.Data = make(map[string]Value)
	}
	return vd.Data
}

// addLink records link with vd, oldest dropped past maxLinksPerViewer.
func (vd *viewerData) addLink(link string) {
	if slices.Contains(vd.Links, link) {
		return
	}
	vd.Links = append(vd.Links, link)
	if len(vd.Links) > maxLinksPerViewer {
		vd.Links = vd.Links[len(vd.Links)-maxLinksPerViewer:]
	}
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
	if vd := d.Viewers[b.Viewer]; vd != nil {
		delete(vd.Data, key)
		if len(vd.Data) == 0 {
			delete(d.Viewers, b.Viewer)
		}
	}
	if len(d.Viewers) == 0 {
		d.Viewers = nil
	}
}

// checkCaps reports whether the scope b names, and the canvas's viewer scopes
// together, are within their caps.
func (d document) checkCaps(b Bucket) error {
	if b.Scope == Shared {
		if len(d.Shared) > MaxKeysPerBucket {
			return fmt.Errorf("%w: a scope holds at most %d keys", ErrQuota, MaxKeysPerBucket)
		}
		if bucketBytes(d.Shared) > MaxSharedBytes {
			return fmt.Errorf("%w: the shared scope holds at most %d bytes", ErrQuota, MaxSharedBytes)
		}
		return nil
	}
	vd := d.Viewers[b.Viewer]
	if vd == nil {
		return nil
	}
	if len(vd.Data) > MaxKeysPerBucket {
		return fmt.Errorf("%w: a scope holds at most %d keys", ErrQuota, MaxKeysPerBucket)
	}
	if viewerBytes(b.Viewer, vd) > MaxViewerBytes {
		return fmt.Errorf("%w: a viewer's scope holds at most %d bytes", ErrQuota, MaxViewerBytes)
	}
	total := 0
	for v, x := range d.Viewers {
		total += viewerBytes(v, x)
	}
	if total > MaxViewersBytes {
		return fmt.Errorf("%w: this canvas's viewer scopes are full (%d bytes across all viewers)", ErrQuota, MaxViewersBytes)
	}
	return nil
}

// clone copies d's maps and viewer scopes (not its values, which are never
// mutated in place), so a write that fails to persist leaves the in-memory
// view untouched.
func (d document) clone() document {
	out := document{V: d.V, Shared: maps.Clone(d.Shared)}
	if d.Viewers != nil {
		out.Viewers = make(map[string]*viewerData, len(d.Viewers))
		for viewer, vd := range d.Viewers {
			out.Viewers[viewer] = &viewerData{Data: maps.Clone(vd.Data), Links: slices.Clone(vd.Links)}
		}
	}
	return out
}

func (d document) empty() bool {
	return len(d.Shared) == 0 && len(d.Viewers) == 0
}

func bucketBytes(m map[string]Value) int {
	n := 0
	for k, v := range m {
		n += len(k) + len(v.RawMessage)
	}
	return n
}

// viewerBytes is one viewer scope's size against MaxViewerBytes and
// MaxViewersBytes: its data, plus its viewer key and recorded link ids, so a
// flood of near-empty viewer scopes is not free.
func viewerBytes(viewer string, vd *viewerData) int {
	n := len(viewer) + bucketBytes(vd.Data)
	for _, l := range vd.Links {
		n += len(l)
	}
	return n
}
