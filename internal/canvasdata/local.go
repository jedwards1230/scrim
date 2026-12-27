package canvasdata

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/logging"
)

// localStorage. A framed canvas has no localStorage of its own, so the hub
// gives it a stand-in and keeps each viewer's copy here, apart from the
// scrim.storage document: it can be far larger, so nothing on this path ever
// holds a viewer's data in memory or rewrites it to save one key.
//
// Each (canvas, viewer) has one append-only log of JSON lines:
//
//	["key","value"]   set
//	["key"]           remove
//	[]                clear
//
// Replaying it from the top gives the current contents, and the page that
// loads it does exactly that. A save appends its lines and syncs; once more
// than half of the log is superseded it is rewritten with only the live lines.
// Beside the log, a small record names the viewer and the share links their
// writes came through. The files are <metaDir>/canvas-data/local/<canvas>/
// <hash of the viewer key>.{log,json}. The canvas's data lock covers them all.

// LocalDirName is the subdirectory of DirName holding the localStorage logs.
const LocalDirName = "local"

// localStorage limits. A browser stops at about 5 million characters per site;
// this is meant never to be reached. Characters are UTF-16 code units of keys
// and values together, which is how browsers count.
const (
	// MaxLocalChars is the most one viewer's localStorage of one canvas holds.
	MaxLocalChars = 64 << 20
	// MaxLocalKeys is the most keys it holds, which bounds the index kept in
	// memory.
	MaxLocalKeys = 100_000
	// MaxLocalBatchBytes is the largest encoded batch of changes.
	MaxLocalBatchBytes = 256 << 20
	// MaxLocalCanvasBytes is the most every viewer's log of one canvas may
	// take on disk together.
	MaxLocalCanvasBytes = 1 << 30

	// maxLocalBatchOps bounds the memory a batch's index takes. A page sends
	// at most one change per key.
	maxLocalBatchOps = 2*MaxLocalKeys + 1
	// diskReserve is the most free disk space localStorage leaves alone, and
	// diskReservePart the part of a smaller disk (see lowDisk).
	diskReserve     = 1 << 30
	diskReservePart = 10
	// diskCheckEvery is how much of a batch is written between looks at the
	// disk. A batch smaller than this can always be read, so a viewer can still
	// remove items when the disk is low.
	diskCheckEvery = 1 << 20

	// localSlack is how many superseded bytes a log may carry before it is
	// worth rewriting.
	localSlack = 1 << 20
)

// errLocalLine is a line that is not one of the three forms above.
var errLocalLine = fmt.Errorf("%w: not a localStorage change", ErrInvalidValue)

// ErrDiskLow refuses a localStorage change that would grow what is stored while
// the disk is low. It passes once there is room again.
var ErrDiskLow = errors.New("canvas data: the disk is almost full, so localStorage is not growing")

// lowDisk reports whether writing size more bytes would leave less than a tenth
// of the disk free, or less than 1 GiB on a large one. That much is kept for
// what shares the disk: canvases, comments, sign-ins. localStorage is the one
// thing on it a page can fill by itself.
func (s *Store) lowDisk(size int64) bool { return s.diskBelow(size, 1) }

// diskBelow is lowDisk for the reserve divided by part.
func (s *Store) diskBelow(size int64, part uint64) bool {
	free, total, ok := diskSpace(s.dir)
	return ok && free < uint64(size)+min(total/diskReservePart, diskReserve)/part //nolint:gosec // sizes are never negative
}

// roomWriter stops a batch that would eat into the disk's reserve. Batches
// being written at the same time see each other in the free space.
type roomWriter struct {
	s         *Store
	w         io.Writer
	unchecked int
}

func (r *roomWriter) Write(p []byte) (int, error) {
	if r.unchecked += len(p); r.unchecked >= diskCheckEvery {
		r.unchecked = 0
		if r.s.lowDisk(int64(len(p))) {
			return 0, ErrDiskLow
		}
	}
	return r.w.Write(p)
}

// localKey identifies a key by a hash of its UTF-16 code units, so the index
// stays small however long keys are, and a key is the same one however it was
// escaped.
type localKey [16]byte

// localLine is one change and where its line sits in the file it came from.
type localLine struct {
	kind      byte // 's'et, 'r'emove or 'c'lear
	key       localKey
	chars     int64
	off, size int64
}

// localIndex is what is known about one viewer's log without reading it again.
type localIndex struct {
	keys  map[localKey]localLine // live values only
	chars int64
	live  int64 // bytes of the live lines
	size  int64 // bytes of the log
	links []string
}

func (x *localIndex) apply(l localLine) {
	if l.kind == 'c' {
		x.keys, x.chars, x.live = make(map[localKey]localLine), 0, 0
		return
	}
	if old, ok := x.keys[l.key]; ok {
		x.chars -= old.chars
		x.live -= old.size
		delete(x.keys, l.key)
	}
	if l.kind == 's' {
		x.keys[l.key] = l
		x.chars += l.chars
		x.live += l.size
	}
}

// localRecord is the file beside a log.
type localRecord struct {
	Viewer string   `json:"viewer"`
	Links  []string `json:"links,omitempty"`
}

// Local returns viewer's localStorage for canvas id.
func (s *Store) Local(id, viewer string) LocalStorage {
	return diskLocal{s, id, viewer}
}

type diskLocal struct {
	store  *Store
	id     string
	viewer string
}

// Open implements LocalStorage. The log is only ever appended to or replaced,
// so what was committed when Open returned stays readable without the lock.
func (d diskLocal) Open() (io.ReadCloser, error) {
	if err := ValidateViewer(d.viewer); err != nil {
		return nil, err
	}
	var out io.ReadCloser
	err := d.store.locked(d.id, func(e *entry) error {
		x, err := d.store.localIndex(d.id, d.viewer, e)
		if err != nil {
			return err
		}
		if x.size == 0 {
			out = io.NopCloser(strings.NewReader(""))
			return nil
		}
		f, err := os.Open(d.store.localPath(d.id, d.viewer, ".log"))
		if err != nil {
			return errUnreadable
		}
		out = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(f, x.size), f}
		return nil
	})
	return out, err
}

// Apply implements LocalStorage.
func (d diskLocal) Apply(changes io.Reader, authorize Authorize) error {
	if err := canvas.ValidateID(d.id); err != nil {
		return err
	}
	if err := ValidateViewer(d.viewer); err != nil {
		return err
	}
	// Take the whole batch in before the lock: a slow upload must not hold up
	// everyone else, and a broken one must change nothing.
	spool, lines, size, err := d.store.spoolLocal(changes)
	if err != nil {
		return err
	}
	defer func() {
		_ = spool.Close()
		_ = os.Remove(spool.Name())
	}()
	return d.store.locked(d.id, func(e *entry) error {
		var link string
		if authorize != nil {
			if link, err = authorize(); err != nil {
				return err
			}
		}
		x, err := d.store.localIndex(d.id, d.viewer, e)
		if err != nil {
			return err
		}
		return d.store.appendLocal(d.id, d.viewer, link, e, x, spool, lines, size)
	})
}

// spoolLocal copies a batch to a temp file, checking every line.
func (s *Store) spoolLocal(changes io.Reader) (*os.File, []localLine, int64, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, nil, 0, errors.New("canvas data: creating data dir failed")
	}
	f, err := os.CreateTemp(s.dir, ".local-*.tmp") // 0600
	if err != nil {
		return nil, nil, 0, errors.New("canvas data: creating temp data file failed")
	}
	var lines []localLine
	size, err := scanLocal(io.TeeReader(io.LimitReader(changes, MaxLocalBatchBytes+1), &roomWriter{s: s, w: f}), func(l localLine) error {
		if len(lines) == maxLocalBatchOps {
			return ErrValueTooLarge
		}
		lines = append(lines, l)
		return nil
	})
	if fi, serr := f.Stat(); serr == nil && fi.Size() > MaxLocalBatchBytes {
		err = ErrValueTooLarge
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = errLocalLine
	}
	if err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, nil, 0, err
	}
	return f, lines, size, nil
}

// appendLocal commits a checked batch to the viewer's log. The caller holds
// id's data lock.
func (s *Store) appendLocal(id, viewer, link string, e *entry, x *localIndex, batch io.ReadSeeker, lines []localLine, size int64) error {
	next := *x
	next.keys = maps.Clone(x.keys)
	for _, l := range lines {
		l.off += x.size
		next.apply(l)
	}
	next.size += size
	if len(next.keys) > MaxLocalKeys {
		return fmt.Errorf("%w: localStorage holds at most %d keys", ErrQuota, MaxLocalKeys)
	}
	if next.chars > MaxLocalChars {
		return fmt.Errorf("%w: localStorage holds at most %d characters", ErrQuota, MaxLocalChars)
	}
	path := s.localPath(id, viewer, ".log")
	if len(next.keys) == 0 {
		// Nothing left to remember, so nothing left on disk either.
		return s.dropLocal(id, viewer, e)
	}
	used, err := s.localBytes(id)
	if err != nil {
		return err
	}
	// A full canvas refuses only what adds to it. Anything else goes through and
	// is compacted at once, so what it replaced doesn't count either.
	full, low := used+size > MaxLocalCanvasBytes, s.lowDisk(size)
	// On a low disk replaced bytes are given back early. That takes room for a
	// second copy first, for which it may borrow half of the reserve. Without
	// that much, refuse: skipping it would let small overwrites fill the disk.
	reclaim := low && (full || next.size > next.live+localSlack)
	if low && next.live > x.live || reclaim && s.diskBelow(next.live, 2) {
		return ErrDiskLow
	}
	if full && next.live > x.live && used-x.size+next.live > MaxLocalCanvasBytes {
		return fmt.Errorf("%w: this canvas's localStorage is full (%d bytes across all viewers)", ErrQuota, MaxLocalCanvasBytes)
	}

	dir := s.localDir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.New("canvas data: creating data dir failed")
	}
	// The record goes first: a log always says whose it is.
	if x.size == 0 || (link != "" && !slices.Contains(x.links, link)) {
		vd := viewerData{Links: slices.Clone(x.links)}
		if link != "" {
			vd.addLink(link)
		}
		next.links = vd.Links
		data, err := json.Marshal(localRecord{Viewer: viewer, Links: next.links})
		if err != nil {
			return errors.New("canvas data: encoding data failed")
		}
		if err := writeAtomic(s.dir, s.localPath(id, viewer, ".json"), data); err != nil {
			return err
		}
	}

	if _, err := batch.Seek(0, io.SeekStart); err != nil {
		return errUnreadable
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // the store's own file, named by a hash
	if err != nil {
		return errors.New("canvas data: opening data file failed")
	}
	defer func() { _ = f.Close() }()
	_, err = f.Seek(x.size, io.SeekStart)
	if err == nil {
		_, err = io.Copy(f, batch)
	}
	if err == nil {
		err = fsync(f)
	}
	if err != nil {
		// Put the log back as it was. If even that fails, forget the index:
		// the next load reads what is really there.
		if f.Truncate(x.size) != nil {
			e.local = nil
		}
		return errors.New("canvas data: writing data file failed")
	}
	if x.size == 0 {
		// The directories above may be new as well.
		for _, d := range []string{dir, filepath.Dir(dir), s.dir} {
			syncDir(d)
		}
	}
	if (full || reclaim || next.size > 2*next.live+localSlack) && !s.compactLocal(path, f, &next) {
		// The log is complete either way, and the next save tries again. But
		// it only grows until one succeeds.
		logging.Error(logging.CategoryConfig, errors.New("canvas data: compacting a localStorage log failed"))
	}
	e.setLocal(viewer, &next)
	return nil
}

// compactLocal replaces the log at path, open as f, with its live lines, and
// reports whether it did. If not, the log is as it was.
func (s *Store) compactLocal(path string, f *os.File, x *localIndex) bool {
	live := slices.SortedFunc(maps.Values(x.keys), func(a, b localLine) int { return int(a.off - b.off) })
	tmp, err := os.CreateTemp(s.dir, ".local-*.tmp")
	if err != nil {
		return false
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name()) // no-op once renamed
	}()
	w := bufio.NewWriterSize(tmp, 64<<10)
	keys := make(map[localKey]localLine, len(live))
	var size int64
	for _, l := range live {
		if _, err := io.Copy(w, io.NewSectionReader(f, l.off, l.size)); err != nil {
			return false
		}
		l.off = size
		size += l.size
		keys[l.key] = l
	}
	if w.Flush() != nil || fsync(tmp) != nil || tmp.Close() != nil || os.Rename(tmp.Name(), path) != nil {
		return false
	}
	syncDir(filepath.Dir(path))
	x.keys, x.size = keys, size
	return true
}

// localIndex returns the index of viewer's log, reading the log the first
// time. The caller holds id's data lock.
func (s *Store) localIndex(id, viewer string, e *entry) (*localIndex, error) {
	if x := e.local[viewer]; x != nil {
		return x, nil
	}
	x := &localIndex{keys: make(map[localKey]localLine)}
	f, err := os.OpenFile(s.localPath(id, viewer, ".log"), os.O_RDWR, 0) //nolint:gosec // the store's own file, named by a hash
	switch {
	case errors.Is(err, fs.ErrNotExist):
		e.setLocal(viewer, x)
		return x, nil
	case err != nil:
		return nil, errUnreadable
	}
	defer func() { _ = f.Close() }()
	x.size, err = scanLocal(f, func(l localLine) error { x.apply(l); return nil })
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF):
		// A crash cut the last append short, before it was acknowledged.
		if f.Truncate(x.size) != nil {
			return nil, errUnreadable
		}
	case errors.Is(err, ErrInvalidValue):
		return nil, errCorrupt
	case err != nil:
		return nil, errUnreadable
	}
	rec, err := s.readLocalRecord(s.localPath(id, viewer, ".json"))
	if err != nil {
		return nil, err
	}
	x.links = rec.Links
	e.setLocal(viewer, x)
	return x, nil
}

func (e *entry) setLocal(viewer string, x *localIndex) {
	if e.local == nil {
		e.local = make(map[string]*localIndex)
	}
	e.local[viewer] = x
}

func (s *Store) readLocalRecord(path string) (localRecord, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the store's own file, named by a hash
	if err != nil {
		return localRecord{}, errUnreadable
	}
	var rec localRecord
	if json.Unmarshal(data, &rec) != nil || ValidateViewer(rec.Viewer) != nil {
		return localRecord{}, errCorrupt
	}
	return rec, nil
}

// dropLocal removes one viewer's files: the log first, so what a crash can
// leave is a record with no data. The caller holds id's data lock.
func (s *Store) dropLocal(id, viewer string, e *entry) error {
	delete(e.local, viewer)
	for _, ext := range []string{".log", ".json"} {
		if err := os.Remove(s.localPath(id, viewer, ext)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return errors.New("canvas data: removing data file failed")
		}
	}
	syncDir(s.localDir(id))
	_ = os.Remove(s.localDir(id)) // only when it is empty
	return nil
}

// reconcileLocal is ReconcileViewers for localStorage. A record that cannot be
// read does not stop it: whose it is stays unknown, so its log is not served
// either, and the error is returned once everyone else is dealt with. The
// caller holds id's data lock.
func (s *Store) reconcileLocal(id string, e *entry, keep func(viewer string, links []string) bool) error {
	ents, err := os.ReadDir(s.localDir(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errUnreadable
	}
	var failed error
	for _, de := range ents {
		if !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		rec, err := s.readLocalRecord(filepath.Join(s.localDir(id), de.Name()))
		if err != nil {
			e.local = nil // every log's next use reads its record again
		} else if !keep(rec.Viewer, rec.Links) {
			err = s.dropLocal(id, rec.Viewer, e)
		}
		failed = errors.Join(failed, err)
	}
	return failed
}

// localBytes is what every viewer's log of canvas id takes on disk.
func (s *Store) localBytes(id string) (int64, error) {
	ents, err := os.ReadDir(s.localDir(id))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, errUnreadable
	}
	var n int64
	for _, de := range ents {
		if fi, err := de.Info(); err == nil {
			n += fi.Size()
		}
	}
	return n, nil
}

func (s *Store) localDir(id string) string {
	return filepath.Join(s.dir, LocalDirName, id)
}

// localPath names a viewer's file by a hash: a viewer key can be longer than a
// file name may be, and it identifies a person.
func (s *Store) localPath(id, viewer, ext string) string {
	sum := sha256.Sum256([]byte(viewer))
	return filepath.Join(s.localDir(id), hex.EncodeToString(sum[:])+ext)
}

// setLocalAside renames every viewer's localStorage of canvas id out of reach
// in one step, to be deleted, and returns its new path, "" when there was none.
// CleanTemp removes one a crash leaves. The caller holds id's data lock.
func (s *Store) setLocalAside(id string) (string, error) {
	aside := filepath.Join(s.dir, ".local-"+id+"-"+strconv.FormatInt(time.Now().UnixNano(), 10)+".tmp")
	err := os.Rename(s.localDir(id), aside)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	syncDir(filepath.Join(s.dir, LocalDirName))
	syncDir(s.dir)
	return aside, nil
}

// removeAside deletes what setLocalAside set aside. That is already out of
// everyone's reach, so failing to doesn't fail the purge: CleanTemp tries again
// at the next start.
func removeAside(aside string) {
	if os.RemoveAll(aside) != nil {
		logging.Error(logging.CategoryConfig, errors.New("canvas data: deleting purged localStorage failed; the next start tries again"))
	}
}

// moveLocalAside moves canvas id's localStorage into OrphanedDirName, as
// moveAside does its document: in one step, so it is either there or still
// where it was. The caller holds id's data lock.
func (s *Store) moveLocalAside(id string) error {
	if _, err := os.Lstat(s.localDir(id)); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	orphaned := filepath.Join(s.dir, OrphanedDirName)
	if err := os.MkdirAll(orphaned, 0o700); err != nil {
		return errors.New("canvas data: creating the orphaned-data directory failed")
	}
	dst := filepath.Join(orphaned, id+"."+strconv.FormatInt(time.Now().UnixNano(), 10)+".local")
	if err := os.Rename(s.localDir(id), dst); err != nil {
		return errors.New("canvas data: moving data aside failed")
	}
	for _, dir := range []string{orphaned, s.dir, filepath.Join(s.dir, LocalDirName)} {
		syncDir(dir)
	}
	return nil
}

// scanLocal reads localStorage lines from r, checking each strictly: exactly
// the compact form JSON.stringify writes, and no raw control character, which
// is what makes a line safe to splice into a script. It streams, so a line's
// size does not matter. It returns the offset just past the last good line,
// with io.ErrUnexpectedEOF when only an unfinished line follows it.
func scanLocal(r io.Reader, fn func(localLine) error) (int64, error) {
	sc := &localScanner{r: bufio.NewReaderSize(r, 64<<10)}
	for {
		if _, err := sc.r.Peek(1); errors.Is(err, io.EOF) {
			return sc.off, nil
		} else if err != nil {
			return sc.off, err // Peek reports it once only
		}
		start := sc.off
		l, err := sc.line()
		if errors.Is(err, errLocalLine) {
			if sc.last == '\n' {
				return start, errLocalLine
			}
			// Damage with no line end after it is still an unfinished line.
			for err != nil && !errors.Is(err, io.EOF) {
				if _, err = sc.r.ReadSlice('\n'); err == nil {
					return start, errLocalLine
				} else if !errors.Is(err, bufio.ErrBufferFull) && !errors.Is(err, io.EOF) {
					return start, err
				}
			}
			return start, io.ErrUnexpectedEOF
		}
		if errors.Is(err, io.EOF) {
			return start, io.ErrUnexpectedEOF
		}
		if err != nil {
			return start, err
		}
		l.off, l.size = start, sc.off-start
		if err := fn(l); err != nil {
			return start, err
		}
	}
}

type localScanner struct {
	r    *bufio.Reader
	off  int64
	last rune // the last one read
}

func (s *localScanner) next() (byte, error) {
	b, err := s.r.ReadByte()
	if err == nil {
		s.off++
		s.last = rune(b)
	}
	return b, err
}

func (s *localScanner) line() (localLine, error) {
	l := localLine{kind: 'c'}
	b, err := s.next()
	if err != nil {
		return l, err
	}
	if b != '[' {
		return l, errLocalLine
	}
	if b, err = s.next(); err != nil {
		return l, err
	}
	if b == '"' {
		l.kind = 'r'
		h := sha256.New()
		if l.chars, err = s.str(h); err != nil {
			return l, err
		}
		copy(l.key[:], h.Sum(nil))
		if b, err = s.next(); err != nil {
			return l, err
		}
		if b == ',' {
			l.kind = 's'
			if b, err = s.next(); err != nil {
				return l, err
			}
			if b != '"' {
				return l, errLocalLine
			}
			n, err := s.str(io.Discard)
			if err != nil {
				return l, err
			}
			l.chars += n
			if b, err = s.next(); err != nil {
				return l, err
			}
		}
	}
	if b != ']' {
		return l, errLocalLine
	}
	if b, err = s.next(); err != nil {
		return l, err
	}
	if b != '\n' {
		return l, errLocalLine
	}
	return l, nil
}

// str reads the rest of a JSON string whose opening quote has been read,
// writing its UTF-16 code units to w, and returns how many there are. An
// escaped surrogate counts as the one unit it is, paired or not: a browser's
// localStorage keeps lone surrogates, so this does too.
func (s *localScanner) str(w io.Writer) (int64, error) {
	var units int64
	buf := make([]byte, 0, 512)
	for {
		if len(buf) > 500 {
			_, _ = w.Write(buf) // a hash or io.Discard: neither fails
			buf = buf[:0]
		}
		r, size, err := s.r.ReadRune()
		if err != nil {
			return 0, err
		}
		s.off += int64(size)
		s.last = r
		unit := r
		switch {
		case r == '"':
			_, _ = w.Write(buf)
			return units, nil
		case r < 0x20, r == utf8.RuneError && size == 1:
			return 0, errLocalLine
		case r == '\\':
			c, err := s.next()
			if err != nil {
				return 0, err
			}
			if c == 'u' {
				unit = 0
				for range 4 {
					h, err := s.next()
					if err != nil {
						return 0, err
					}
					digit := strings.IndexByte("0123456789abcdef", h|0x20)
					if digit < 0 || h < '0' {
						return 0, errLocalLine
					}
					unit = unit<<4 | rune(digit) //nolint:gosec // digit is below 16
				}
			} else if i := strings.IndexByte(`"\/bfnrt`, c); i >= 0 {
				unit = rune("\"\\/\b\f\n\r\t"[i])
			} else {
				return 0, errLocalLine
			}
		case r > 0xFFFF:
			var high rune
			high, unit = utf16.EncodeRune(r)
			buf = append(buf, byte(high>>8), byte(high)) //nolint:gosec // a surrogate is 16 bits
			units++
		}
		buf = append(buf, byte(unit>>8), byte(unit))
		units++
	}
}
