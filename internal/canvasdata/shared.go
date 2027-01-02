package canvasdata

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"
)

const (
	// MaxSharedBytes is the combined key and canonical JSON budget of a
	// canvas's legacy shared keys and named collection records.
	MaxSharedBytes = 100_000_000
	// MaxSharedRecords caps the total number of records in that same budget.
	MaxSharedRecords = 25_000
	// MaxCollections caps even empty named collections.
	MaxCollections = 256
	// MaxRecordPage is the largest result from ListRecords.
	MaxRecordPage     = 100
	defaultRecordPage = 50
	maxRecordAuthor   = 1024
	sharedWriteMargin = 64 << 10 // allow for copy-on-write B-tree pages
)

var (
	ErrCollectionNotFound = errors.New("canvas data: collection not found")
	ErrRecordForbidden    = errors.New("canvas data: record write forbidden")

	sharedMeta   = []byte("usage-v1")
	sharedLegacy = []byte("legacy")
	sharedNamed  = []byte("collections")
	usageKey     = []byte("usage")
	policyKey    = []byte("!") // cannot be a record key and sorts before all of them
)

// Record is a named collection entry. Its author is not exposed to readers.
type Record struct {
	Key     string          `json:"key"`
	Value   json.RawMessage `json:"value"`
	Version string          `json:"version"`
}

// RecordPage is a lexicographically ordered page with an optional continuation.
type RecordPage struct {
	Records      []Record `json:"records"`
	Next         string   `json:"next,omitempty"`
	Contributors bool     `json:"contributors"`
}

// RecordAccess is the server's decision about a writer at the point of mutation.
// Author is the writer's stable, server-derived identity; OwnOnly limits them
// to their own records in collections with contributor writes enabled.
type RecordAccess struct {
	Author  string
	OwnOnly bool
}

func (s *Store) appDir(id string) string { return filepath.Join(s.dir, id+".app") }

func (s *Store) sharedPath(id string) string { return filepath.Join(s.appDir(id), "shared.db") }

// LockUploadInventory prevents purge and clear-for-create from moving app
// directories during an upload quota recount. Call the returned function to
// unlock. The caller must separately exclude concurrent stash/restore and
// must not acquire a canvas data lock while holding this lock.
func (s *Store) LockUploadInventory() func() {
	s.inventory.Lock()
	return s.inventory.Unlock
}

// App runs fn with the canvas data lock held and gives it the canvas's private
// uploads path. It does not create that directory. Do not call back into Store
// for this canvas from fn.
func (s *Store) App(id string, fn func(dir string) error) error {
	return s.locked(id, func(e *entry) error {
		if _, err := s.hasShared(id, e); err != nil {
			return err
		}
		return fn(filepath.Join(s.appDir(id), "uploads"))
	})
}

// loadDocument imports the old shared map exactly once. Installing an entire
// initialized database is the durable migration marker. Until that succeeds,
// the legacy JSON is untouched. If we crash before clearing the shared JSON,
// the existing database always wins; we never merge in old keys.
func (s *Store) loadDocument(id string) (document, error) {
	d, err := s.read(id)
	if err != nil || len(d.Shared) == 0 {
		return d, err
	}
	exists, err := s.hasShared(id, nil)
	if err != nil {
		return document{}, err
	}
	if !exists {
		// The legacy bucket was limited to 512 KiB. Moving existing bytes can
		// use the reserve; requiring it here would block reads and cleanup.
		u := sharedUsage{bytes: bucketBytes(d.Shared), records: len(d.Shared)}
		err = s.createShared(id, func(db sharedBuckets) error {
			for k, v := range d.Shared {
				if err := db.legacy.Put([]byte(k), encodeStored(v.RawMessage, rand.Text(), "")); err != nil {
					return err
				}
			}
			return db.writeUsage(u)
		})
	} else {
		err = runShared(s.sharedPath(id), false, func(sharedBuckets) error { return nil })
		// Ensure the existing database's name is durable before removing the
		// migration source, including on a retry after a failed directory sync.
		if err == nil {
			err = s.syncSharedLayout(id)
		}
	}
	if err != nil {
		return document{}, err
	}
	d.Shared = nil
	if err := s.write(id, d); err != nil {
		return document{}, ErrUnavailable
	}
	return d, nil
}

// hasShared detects an absent database without opening it for create. Keep a
// corrupt layout fail-closed; never replace it with a new database.
func (s *Store) hasShared(id string, e *entry) (bool, error) {
	for i, p := range []string{s.appDir(id), s.sharedPath(id)} {
		fi, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return false, nil
		case err != nil:
			return false, errUnreadable
		case i == 0 && !fi.IsDir(), i == 1 && (!fi.Mode().IsRegular() || fi.Size() == 0):
			if e != nil {
				e.err = errCorrupt
			}
			return false, errCorrupt
		}
	}
	return true, nil
}

// withShared opens at most one database for the operation, never pinning a
// descriptor or mapped address range for an idle canvas. The data lock keeps
// it from being renamed under a transaction; bbolt uses its own file lock too.
// An absent database is passed to fn as zero buckets, with no disk writes.
func (s *Store) withShared(id string, e *entry, write bool, fn func(sharedBuckets) error) error {
	exists, err := s.hasShared(id, e)
	if err != nil {
		return err
	}
	if !exists {
		return fn(sharedBuckets{})
	}
	err = runShared(s.sharedPath(id), write, fn)
	if errors.Is(err, errCorrupt) {
		e.err = err
	}
	return err
}

func runShared(path string, write bool, fn func(sharedBuckets) error) (err error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{ReadOnly: !write, Timeout: time.Second})
	if err != nil {
		if errors.Is(err, bolterrors.ErrInvalid) || errors.Is(err, bolterrors.ErrChecksum) || errors.Is(err, bolterrors.ErrVersionMismatch) {
			return errCorrupt
		}
		return errUnreadable
	}
	defer func() { _ = db.Close() }()
	transact := db.View
	if write {
		transact = db.Update
	}
	var callbackErr error
	err = transact(func(tx *bolt.Tx) error {
		b := sharedBuckets{tx.Bucket(sharedMeta), tx.Bucket(sharedLegacy), tx.Bucket(sharedNamed)}
		if b.meta == nil || b.legacy == nil || b.named == nil {
			callbackErr = errCorrupt
		} else {
			callbackErr = fn(b)
		}
		return callbackErr
	})
	if callbackErr != nil {
		return callbackErr
	}
	if err != nil {
		return ErrUnavailable
	}
	return nil
}

// createShared publishes no database until its schema and initial mutation
// have both committed. Startup temp cleanup can finish interrupted creates.
func (s *Store) createShared(id string, fn func(sharedBuckets) error) error {
	if err := os.MkdirAll(s.appDir(id), 0o700); err != nil {
		return ErrUnavailable
	}
	f, err := os.CreateTemp(s.dir, ".shared-*.tmp")
	if err != nil {
		return ErrUnavailable
	}
	name := f.Name()
	defer func() { _ = os.Remove(name) }()
	if err := f.Close(); err != nil {
		return ErrUnavailable
	}
	db, err := bolt.Open(name, 0o600, nil)
	if err != nil {
		return ErrUnavailable
	}
	err = db.Update(func(tx *bolt.Tx) error {
		meta, err := tx.CreateBucket(sharedMeta)
		if err != nil {
			return ErrUnavailable
		}
		legacy, err := tx.CreateBucket(sharedLegacy)
		if err != nil {
			return ErrUnavailable
		}
		named, err := tx.CreateBucket(sharedNamed)
		if err != nil {
			return ErrUnavailable
		}
		b := sharedBuckets{meta, legacy, named}
		if err := b.writeUsage(sharedUsage{}); err != nil {
			return err
		}
		return fn(b)
	})
	closeErr := db.Close()
	if err != nil {
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			return ErrUnavailable
		}
		return err
	}
	if closeErr != nil || os.Rename(name, s.sharedPath(id)) != nil {
		return ErrUnavailable
	}
	return s.syncSharedLayout(id)
}

func (s *Store) syncSharedLayout(id string) error {
	for _, dir := range []string{s.appDir(id), s.dir, filepath.Dir(s.dir)} {
		if err := flushDir(dir); err != nil {
			return ErrUnavailable
		}
	}
	return nil
}

func flushDir(dir string) error {
	f, err := os.Open(dir) // #nosec G304 -- private store path
	if err != nil {
		return err
	}
	err = fsync(f)
	closeErr := f.Close()
	// Some filesystems/platforms do not support fsync on directories.
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
		err = nil
	}
	return errors.Join(err, closeErr)
}

type sharedBuckets struct {
	meta, legacy, named *bolt.Bucket
}

type sharedUsage struct {
	bytes, records, collections int
}

func (b sharedBuckets) usage() (sharedUsage, error) {
	v := b.meta.Get(usageKey)
	if len(v) != 12 {
		return sharedUsage{}, errCorrupt
	}
	n, r, c := binary.BigEndian.Uint32(v), binary.BigEndian.Uint32(v[4:]), binary.BigEndian.Uint32(v[8:])
	if n > MaxSharedBytes || r > MaxSharedRecords || c > MaxCollections {
		return sharedUsage{}, errCorrupt
	}
	return sharedUsage{int(n), int(r), int(c)}, nil
}

func (b sharedBuckets) writeUsage(u sharedUsage) error {
	v := make([]byte, 12)
	binary.BigEndian.PutUint32(v, uint32(u.bytes))           // #nosec G115 -- constrained by shared quotas
	binary.BigEndian.PutUint32(v[4:], uint32(u.records))     // #nosec G115 -- constrained by shared quotas
	binary.BigEndian.PutUint32(v[8:], uint32(u.collections)) // #nosec G115 -- constrained by shared quotas
	if err := b.meta.Put(usageKey, v); err != nil {
		return ErrUnavailable
	}
	return nil
}

func (u *sharedUsage) change(keyLen int, old, next json.RawMessage) error {
	if old != nil {
		u.bytes -= keyLen + len(old)
		u.records--
		if u.bytes < 0 || u.records < 0 {
			return errCorrupt
		}
	}
	if next != nil {
		u.bytes += keyLen + len(next)
		u.records++
	}
	if u.bytes > MaxSharedBytes || u.records > MaxSharedRecords {
		return fmt.Errorf("%w: shared data holds at most %d bytes and %d records", ErrQuota, MaxSharedBytes, MaxSharedRecords)
	}
	return nil
}

// Disk values have a short binary envelope so the record's author and version
// do not get parsed as JSON or charged to the user's canonical data budget.
func encodeStored(value json.RawMessage, version, author string) []byte {
	v := make([]byte, 4+len(version)+len(author)+len(value))
	binary.BigEndian.PutUint16(v, uint16(len(version)))    // #nosec G115 -- rand.Text is short
	binary.BigEndian.PutUint16(v[2:], uint16(len(author))) // #nosec G115 -- checked before writing
	n := 4 + copy(v[4:], version)
	n += copy(v[n:], author)
	copy(v[n:], value)
	return v
}

type storedRecord struct {
	version, author []byte
	value           json.RawMessage
}

func decodeStored(v []byte) (storedRecord, error) {
	if v == nil {
		return storedRecord{}, nil
	}
	if len(v) < 4 {
		return storedRecord{}, errCorrupt
	}
	n, a := int(binary.BigEndian.Uint16(v)), int(binary.BigEndian.Uint16(v[2:]))
	end := 4 + n + a
	if n == 0 || n > 64 || a > maxRecordAuthor || end >= len(v) || len(v)-end > MaxValueBytes {
		return storedRecord{}, errCorrupt
	}
	return storedRecord{v[4 : 4+n], v[4+n : end], v[end:]}, nil
}

func (e *entry) legacyVersion(version []byte) string {
	if version == nil {
		return ""
	}
	if e.sharedEpoch == "" {
		e.sharedEpoch = rand.Text()
	}
	return e.sharedEpoch + "-" + string(version)
}

func (d diskBucket) getShared(key string) (Value, bool, error) {
	var out Value
	err := d.store.locked(d.id, func(e *entry) error {
		return d.store.withShared(d.id, e, false, func(b sharedBuckets) error {
			if b.legacy == nil {
				return nil
			}
			r, err := decodeStored(b.legacy.Get([]byte(key)))
			if err != nil || r.value == nil {
				return err
			}
			if !json.Valid(r.value) {
				return errCorrupt
			}
			out = Value{RawMessage: slices.Clone(r.value), Version: e.legacyVersion(r.version)}
			return nil
		})
	})
	return out, out.RawMessage != nil, err
}

func (d diskBucket) listShared() ([]KeyInfo, error) {
	out := []KeyInfo{}
	err := d.store.locked(d.id, func(e *entry) error {
		return d.store.withShared(d.id, e, false, func(b sharedBuckets) error {
			if b.legacy == nil {
				return nil
			}
			return b.legacy.ForEach(func(k, v []byte) error {
				r, err := decodeStored(v)
				if err != nil || r.value == nil {
					return errCorrupt
				}
				out = append(out, KeyInfo{Key: string(k), Size: len(k) + len(r.value)})
				return nil
			})
		})
	})
	return out, err
}

func (d diskBucket) setShared(key string, value json.RawMessage, opts WriteOptions) (string, error) {
	return d.store.mutateShared(d.id, "", key, value, opts, nil)
}

func (d diskBucket) deleteShared(key string, opts WriteOptions) (bool, error) {
	version, err := d.store.mutateShared(d.id, "", key, nil, opts, nil)
	return version != "", err
}

// ConfigureCollection creates a named collection or updates its contributor policy.
func (s *Store) ConfigureCollection(id, collection string, contributors bool, authorize func() error) error {
	if err := ValidateKey(collection); err != nil {
		return err
	}
	name := []byte(collection)
	return s.locked(id, func(e *entry) error {
		if authorize != nil {
			if err := authorize(); err != nil {
				return err
			}
		}
		configure := func(b sharedBuckets) error {
			col := b.named.Bucket(name)
			if col == nil {
				u, err := b.usage()
				if err != nil {
					return err
				}
				if u.collections >= MaxCollections {
					return fmt.Errorf("%w: at most %d collections", ErrQuota, MaxCollections)
				}
				col, err = b.named.CreateBucket(name)
				if err != nil {
					return ErrUnavailable
				}
				u.collections++
				if err := b.writeUsage(u); err != nil {
					return err
				}
			}
			var policy byte
			if contributors {
				policy = 1
			}
			if err := col.Put(policyKey, []byte{policy}); err != nil {
				return ErrUnavailable
			}
			return nil
		}
		return s.withShared(id, e, true, func(b sharedBuckets) error {
			if (b.named == nil || b.named.Bucket(name) == nil) && s.sharedDiskLow(0) {
				return errSharedDiskLow
			}
			if b.named == nil {
				return s.createShared(id, configure)
			}
			return configure(b)
		})
	})
}

func (b sharedBuckets) collection(name string) (*bolt.Bucket, bool, error) {
	if b.named == nil {
		return nil, false, ErrCollectionNotFound
	}
	col := b.named.Bucket([]byte(name))
	if col == nil {
		return nil, false, ErrCollectionNotFound
	}
	policy := col.Get(policyKey)
	if len(policy) != 1 || policy[0] > 1 {
		return nil, false, errCorrupt
	}
	return col, policy[0] == 1, nil
}

// ListRecords returns up to limit records matching prefix strictly after the
// given key. The cursor is neither an offset nor a snapshot and still works
// after deletion of that key.
func (s *Store) ListRecords(id, collection, prefix, after string, limit int) (RecordPage, error) {
	if err := ValidateKey(collection); err != nil {
		return RecordPage{}, err
	}
	for _, key := range []string{prefix, after} {
		if key != "" {
			if err := ValidateKey(key); err != nil {
				return RecordPage{}, err
			}
		}
	}
	if limit <= 0 {
		limit = defaultRecordPage
	}
	limit = min(limit, MaxRecordPage)
	var page RecordPage
	err := s.locked(id, func(e *entry) error {
		return s.withShared(id, e, false, func(b sharedBuckets) error {
			col, contributors, err := b.collection(collection)
			if err != nil {
				return err
			}
			page = RecordPage{Records: make([]Record, 0, limit), Contributors: contributors}
			cursor := col.Cursor()
			k, v := cursor.Seek([]byte(max(prefix, after)))
			if bytes.Equal(k, policyKey) || (k != nil && string(k) == after) {
				k, v = cursor.Next()
			}
			p := []byte(prefix)
			for ; k != nil && bytes.HasPrefix(k, p); k, v = cursor.Next() {
				if len(page.Records) == limit {
					page.Next = page.Records[limit-1].Key
					break
				}
				if v == nil {
					return errCorrupt
				}
				r, err := readRecord(string(k), v)
				if err != nil {
					return err
				}
				page.Records = append(page.Records, r)
			}
			return nil
		})
	})
	if err != nil {
		return RecordPage{}, err
	}
	return page, nil
}

// GetRecord looks up an entry in a configured named collection.
func (s *Store) GetRecord(id, collection, key string) (Record, bool, error) {
	if err := validateRecordKey(collection, key); err != nil {
		return Record{}, false, err
	}
	var record Record
	err := s.locked(id, func(e *entry) error {
		return s.withShared(id, e, false, func(b sharedBuckets) error {
			col, _, err := b.collection(collection)
			if err != nil {
				return err
			}
			record, err = readRecord(key, col.Get([]byte(key)))
			return err
		})
	})
	return record, record.Value != nil, err
}

func readRecord(key string, v []byte) (Record, error) {
	r, err := decodeStored(v)
	if err != nil || r.value == nil {
		return Record{}, err
	}
	if !json.Valid(r.value) {
		return Record{}, errCorrupt
	}
	return Record{Key: key, Value: slices.Clone(r.value), Version: string(r.version)}, nil
}

func validateRecordKey(collection, key string) error {
	if err := ValidateKey(collection); err != nil {
		return err
	}
	return ValidateKey(key)
}

// SetRecord conditionally creates or replaces an entry in a named collection.
func (s *Store) SetRecord(id, collection, key string, value []byte, opts WriteOptions, authorize func() (RecordAccess, error)) (string, error) {
	if err := validateRecordKey(collection, key); err != nil {
		return "", err
	}
	canon, err := prepareValue(value)
	if err != nil {
		return "", err
	}
	return s.mutateShared(id, collection, key, canon, opts, authorize)
}

// DeleteRecord conditionally removes an entry in a named collection.
func (s *Store) DeleteRecord(id, collection, key string, opts WriteOptions, authorize func() (RecordAccess, error)) (bool, error) {
	if err := validateRecordKey(collection, key); err != nil {
		return false, err
	}
	version, err := s.mutateShared(id, collection, key, nil, opts, authorize)
	return version != "", err
}

// mutateShared uses a single transaction for the record and its quota delta.
// A nil next value means delete; JSON null is a non-nil stored document.
func (s *Store) mutateShared(id, collection, key string, next json.RawMessage, opts WriteOptions, authorize func() (RecordAccess, error)) (string, error) {
	var version string
	err := s.locked(id, func(e *entry) error {
		if opts.Authorize != nil {
			if _, err := opts.Authorize(); err != nil {
				return err
			}
		}
		var access RecordAccess
		if authorize != nil {
			var err error
			access, err = authorize()
			if err != nil {
				return err
			}
		}
		if len(access.Author) > maxRecordAuthor {
			return ErrRecordForbidden
		}
		k := []byte(key)
		return s.withShared(id, e, true, func(b sharedBuckets) error {
			bucket := b.legacy
			var contributors bool
			if collection != "" {
				var err error
				bucket, contributors, err = b.collection(collection)
				if err != nil {
					return err
				}
			}
			var old storedRecord
			if bucket != nil {
				var err error
				old, err = decodeStored(bucket.Get(k))
				if err != nil {
					return err
				}
			}
			found := old.value != nil
			if access.OwnOnly && (!contributors || access.Author == "" || (found && string(old.author) != access.Author)) {
				return ErrRecordForbidden
			}
			current := string(old.version)
			if collection == "" {
				current = e.legacyVersion(old.version)
			} else if opts.CreateOnly == (opts.IfMatch != "") || (next == nil && opts.CreateOnly) {
				return ErrPrecondition
			}
			if err := opts.checkCondition(current, found); err != nil {
				return err
			}
			if next == nil && !found {
				return nil
			}
			if next != nil && len(next) >= len(old.value) && s.sharedDiskLow(len(next)) {
				return errSharedDiskLow
			}
			if next == nil {
				version = current
				return writeSharedRecord(b, bucket, k, old.value, nil, nil)
			}
			token, author := rand.Text(), access.Author
			if found {
				// Replacing a record doesn't change its creator, even if an owner edits it.
				author = string(old.author)
			}
			encoded := encodeStored(next, token, author)
			version = token
			if collection == "" {
				version = e.legacyVersion([]byte(token))
			}
			if bucket == nil {
				return s.createShared(id, func(b sharedBuckets) error {
					return writeSharedRecord(b, b.legacy, k, nil, next, encoded)
				})
			}
			return writeSharedRecord(b, bucket, k, old.value, next, encoded)
		})
	})
	if err != nil {
		return "", err
	}
	return version, nil
}

func writeSharedRecord(b sharedBuckets, bucket *bolt.Bucket, key []byte, old, next json.RawMessage, encoded []byte) error {
	u, err := b.usage()
	if err != nil {
		return err
	}
	if err := u.change(len(key), old, next); err != nil {
		return err
	}
	if next == nil {
		err = bucket.Delete(key)
	} else {
		err = bucket.Put(key, encoded)
	}
	if err != nil {
		return ErrUnavailable
	}
	if len(old) == len(next) {
		return nil
	}
	return b.writeUsage(u)
}

var errSharedDiskLow = fmt.Errorf("%w: not enough free disk space for shared data", ErrQuota)

func (s *Store) sharedDiskLow(size int) bool {
	free, total, ok := diskSpace(s.dir)
	if !ok {
		// The first write may be about to create the data root.
		free, total, ok = diskSpace(filepath.Dir(s.dir))
	}
	return ok && belowDiskReserve(free, total, int64(size)+sharedWriteMargin, 1)
}
