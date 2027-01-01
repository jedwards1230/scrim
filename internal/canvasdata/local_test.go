package canvasdata

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	viewerA = "sub:YWxpY2U"
	viewerB = "sub:Ym9i"
)

func applyLocal(t *testing.T, s *Store, viewer, lines string) {
	t.Helper()
	if err := s.Local("c", viewer).Apply(strings.NewReader(lines), nil); err != nil {
		t.Fatalf("apply %.60q: %v", lines, err)
	}
}

// localLog returns the stored lines as the page would receive them.
func localLog(t *testing.T, s *Store, viewer string) string {
	t.Helper()
	r, err := s.Local("c", viewer).Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// localItems replays the stored lines.
func localItems(t *testing.T, s *Store, viewer string) string {
	t.Helper()
	items := map[string]string{}
	dec := json.NewDecoder(strings.NewReader(localLog(t, s, viewer)))
	for dec.More() {
		var l []string
		if err := dec.Decode(&l); err != nil {
			t.Fatal(err)
		}
		switch len(l) {
		case 0:
			clear(items)
		case 1:
			delete(items, l[0])
		case 2:
			items[l[0]] = l[1]
		}
	}
	return fmt.Sprint(items)
}

func TestLocalRoundTrip(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	if got := localLog(t, s, viewerA); got != "" {
		t.Fatalf("new log = %q", got)
	}
	applyLocal(t, s, viewerA, `["a","1"]`+"\n"+`["any key / \"at\" all","<\/script>é😀\ud800"]`+"\n")
	applyLocal(t, s, viewerA, `["a","2"]`+"\n"+`["b",""]`+"\n")
	applyLocal(t, s, viewerB, `["a","B"]`+"\n")
	applyLocal(t, s, viewerA, `["b"]`+"\n"+`["never set"]`+"\n")
	want := localItems(t, s, viewerA)
	if !strings.HasPrefix(want, "map[a:2 any key") {
		t.Fatalf("viewerA = %s", want)
	}
	s = New(meta)
	if got := localItems(t, s, viewerA); got != want {
		t.Fatalf("after a restart viewerA = %s, want %s", got, want)
	}
	if got := localItems(t, s, viewerB); got != "map[a:B]" {
		t.Fatalf("viewerB = %s", got)
	}
	applyLocal(t, s, viewerA, "[]\n"+`["c","3"]`+"\n")
	if got := localItems(t, s, viewerA); got != "map[c:3]" {
		t.Fatalf("after clear = %s", got)
	}
	// An emptied localStorage leaves no trace of the viewer.
	applyLocal(t, s, viewerA, "[]\n")
	applyLocal(t, s, viewerB, `["a"]`+"\n")
	if s.Holds("c") {
		t.Fatal("empty localStorage still on disk")
	}
}

func TestLocalRejectsAnythingButItsOwnLines(t *testing.T) {
	s := New(t.TempDir())
	applyLocal(t, s, viewerA, `["keep","1"]`+"\n")
	for _, bad := range []string{
		`["a","1"]`, // no line end
		`["a", "1"]` + "\n", ` ["a"]` + "\n", `["a",1]` + "\n", `["a","b","c"]` + "\n", `[[]]` + "\n",
		`{"a":"b"}` + "\n", "\n", `["a","` + "\t" + `"]` + "\n", `["\x"]` + "\n", `["\u12g4"]` + "\n",
		"[\"\xff\"]\n", `alert(1)` + "\n", `["a","1"]` + "\n" + `[];alert(1)` + "\n", `["a"],` + "\n",
	} {
		err := s.Local("c", viewerA).Apply(strings.NewReader(bad), nil)
		if !errors.Is(err, ErrInvalidValue) {
			t.Errorf("%q: err = %v, want ErrInvalidValue", bad, err)
		}
	}
	// A bad line anywhere leaves the whole batch out.
	if got := localItems(t, s, viewerA); got != "map[keep:1]" {
		t.Fatalf("items = %s", got)
	}
	if tmp, _ := filepath.Glob(filepath.Join(s.dir, ".*")); len(tmp) != 0 {
		t.Fatalf("temp files left: %v", tmp)
	}
}

func TestLocalAuthorizeRefusalWritesNothing(t *testing.T) {
	s := New(t.TempDir())
	no := errors.New("no")
	if err := s.Local("c", viewerA).Apply(strings.NewReader(`["a","1"]`+"\n"), deny(no)); !errors.Is(err, no) {
		t.Fatalf("err = %v", err)
	}
	if s.Holds("c") {
		t.Fatal("a refused save wrote something")
	}
}

// repeatReader yields n copies of b.
type repeatReader struct {
	b byte
	n int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.n)
	for i := range p[:n] {
		p[i] = r.b
	}
	r.n -= n
	return n, nil
}

func bigSet(key string, chars int) io.Reader {
	return io.MultiReader(strings.NewReader(`["`+key+`","`), &repeatReader{'x', chars}, strings.NewReader("\"]\n"))
}

func TestLocalLimits(t *testing.T) {
	s := New(t.TempDir())
	l := s.Local("c", viewerA)
	// Far past what any browser allows, and in one value.
	if err := l.Apply(bigSet("k", MaxLocalChars-1), nil); err != nil {
		t.Fatalf("a full localStorage: %v", err)
	}
	if err := l.Apply(strings.NewReader(`["m",""]`+"\n"), nil); !errors.Is(err, ErrQuota) {
		t.Fatalf("one character over: %v, want ErrQuota", err)
	}
	// Replacing the big value is not adding to it.
	if err := l.Apply(strings.NewReader(`["k","é😀\n"]`+"\n"), nil); err != nil {
		t.Fatal(err)
	}
	if got := localItems(t, s, viewerA); got != "map[k:é😀\n]" {
		t.Fatalf("items = %s", got)
	}

	var many bytes.Buffer
	for i := range MaxLocalKeys + 1 {
		fmt.Fprintf(&many, "[\"k%d\",\"\"]\n", i)
	}
	if err := l.Apply(&many, nil); !errors.Is(err, ErrQuota) {
		t.Fatalf("too many keys: %v, want ErrQuota", err)
	}
	if err := l.Apply(strings.NewReader(strings.Repeat("[]\n", maxLocalBatchOps+1)), nil); !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("too many changes: %v, want ErrValueTooLarge", err)
	}
}

// A full canvas refuses only what makes it bigger: a viewer can always remove
// and shrink their items, and what they have already replaced doesn't count.
func TestLocalFullCanvasStillShrinks(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	big := strings.Repeat("x", 1000)
	applyLocal(t, s, viewerA, `["a","1"]`+"\n"+`["b","2"]`+"\n"+`["old","`+big+`"]`+"\n")
	fill := func(size int64) {
		t.Helper()
		// A sparse file, standing in for everyone else's logs.
		f, err := os.Create(filepath.Join(s.localDir("c"), "others.log"))
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(f.Truncate(size), f.Close()); err != nil {
			t.Fatal(err)
		}
	}
	fill(MaxLocalCanvasBytes)
	grow := func(line string) error { return s.Local("c", viewerA).Apply(strings.NewReader(line+"\n"), nil) }
	if err := grow(`["c","3"]`); !errors.Is(err, ErrQuota) {
		t.Fatalf("growing a full canvas: %v, want ErrQuota", err)
	}
	applyLocal(t, s, viewerA, `["a","9"]`+"\n")
	applyLocal(t, s, viewerA, `["b"]`+"\n")
	applyLocal(t, s, viewerA, `["old"]`+"\n")
	if got := localLog(t, s, viewerA); got != `["a","9"]`+"\n" {
		t.Fatalf("log = %q, want it rewritten to what is left", got)
	}
	if got := localItems(t, New(meta), viewerA); got != "map[a:9]" {
		t.Fatalf("after a restart = %s", got)
	}

	// Just enough room once the viewer's own replaced value is gone.
	fill(0)
	applyLocal(t, s, viewerA, `["old","`+big+`"]`+"\n"+`["old"]`+"\n")
	rest, err := s.localBytes("c")
	if err != nil {
		t.Fatal(err)
	}
	fill(MaxLocalCanvasBytes - rest)
	if err := grow(`["c","3"]`); err != nil {
		t.Fatalf("growing into the viewer's own replaced bytes: %v", err)
	}
	if err := grow(`["d","` + big + `` + big + `"]`); !errors.Is(err, ErrQuota) {
		t.Fatalf("growing past them: %v, want ErrQuota", err)
	}
}

// Whatever shares the disk keeps some of it: localStorage stops growing before
// the disk is full, can still shrink, and grows again once there is room.
func TestLocalLeavesDiskSpace(t *testing.T) {
	const gib = 1 << 30
	orig := diskSpace
	t.Cleanup(func() { diskSpace = orig })
	for _, c := range []struct{ total, reserve uint64 }{{5 * gib, 5 * gib / 10}, {1000 * gib, gib}} {
		s := New(t.TempDir())
		set := func(line string) error { return s.Local("c", viewerA).Apply(strings.NewReader(line+"\n"), nil) }
		free := c.reserve + 1000
		diskSpace = func(string) (uint64, uint64, bool) { return free, c.total, true }
		if err := set(`["a","12345"]`); err != nil {
			t.Fatalf("with room: %v", err)
		}
		free = c.reserve
		if err := set(`["b","1"]`); !errors.Is(err, ErrDiskLow) {
			t.Fatalf("growing with the disk low: %v, want ErrDiskLow", err)
		}
		if err := errors.Join(set(`["a","123"]`), set(`["none"]`)); err != nil {
			t.Fatalf("shrinking with the disk low: %v", err)
		}
		if got := localItems(t, s, viewerA); got != "map[a:123]" {
			t.Fatalf("items = %s", got)
		}
		if err := set(`["a"]`); err != nil || s.Holds("c") {
			t.Fatalf("removing the last item with the disk low: %v", err)
		}
		// A large batch is stopped while it is still being read, wherever in it
		// the disk runs low, and leaves nothing behind.
		looks := 0
		diskSpace = func(string) (uint64, uint64, bool) {
			if looks++; looks > 3 {
				return c.reserve, c.total, true
			}
			return c.total, c.total, true
		}
		many := strings.NewReader(strings.Repeat(`["k","`+strings.Repeat("x", 1014)+`"]`+"\n", 20<<10))
		if err := s.Local("c", viewerA).Apply(many, nil); !errors.Is(err, ErrDiskLow) {
			t.Fatalf("a large batch: %v, want ErrDiskLow", err)
		}
		if read := many.Size() - int64(many.Len()); read > 5<<20 {
			t.Errorf("read %d bytes of a batch that didn't fit", read)
		}
		if tmp, _ := filepath.Glob(filepath.Join(s.dir, ".*")); len(tmp) != 0 {
			t.Errorf("temp files left: %v", tmp)
		}
		diskSpace = func(string) (uint64, uint64, bool) { return 0, 0, false }
		if err := set(`["b","1"]`); err != nil {
			t.Fatalf("with the disk unreadable: %v", err)
		}
	}
	if free, total, ok := orig(t.TempDir()); !ok || total == 0 || free > total {
		t.Errorf("the real disk: %d of %d, %v", free, total, ok)
	}
}

// Rewriting a log needs room for the new one beside the old. It may borrow half
// of the reserve, and a save that would need more is refused rather than left
// to pile up replaced bytes.
func TestLocalCompactsWithinTheReserve(t *testing.T) {
	const total, reserve = 5 << 30, 5 << 30 / 10
	orig := diskSpace
	t.Cleanup(func() { diskSpace = orig })
	s := New(t.TempDir())
	free := uint64(total)
	diskSpace = func(string) (uint64, uint64, bool) { return free, total, true }
	for _, k := range []string{"old", "kept"} {
		if err := s.Local("c", viewerA).Apply(bigSet(k, 3<<20), nil); err != nil {
			t.Fatal(err)
		}
	}
	size := func() int64 {
		fi, err := os.Stat(s.localPath("c", viewerA, ".log"))
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	before := size()
	remove := func() error { return s.Local("c", viewerA).Apply(strings.NewReader(`["old"]`+"\n"), nil) }
	free = reserve/2 + 2<<20
	if err := remove(); !errors.Is(err, ErrDiskLow) || size() != before {
		t.Fatalf("no room to rewrite: %v, log %d -> %d", err, before, size())
	}
	free = reserve/2 + 4<<20
	if err := remove(); err != nil || size() > before/2+100 {
		t.Fatalf("room to rewrite: %v, log %d -> %d", err, before, size())
	}
	free = 0
	if err := s.Local("c", viewerA).Apply(strings.NewReader("[]\n"), nil); err != nil || s.Holds("c") {
		t.Fatalf("clearing on a full disk: %v", err)
	}
}

// A read that fails between two lines fails the batch.
func TestLocalReadErrorBetweenLines(t *testing.T) {
	s := New(t.TempDir())
	cut := errors.New("cut")
	r := io.MultiReader(strings.NewReader(`["a","1"]`+"\n"), &failOnce{err: cut}, strings.NewReader(`["b","1"]`+"\n"))
	if err := s.Local("c", viewerA).Apply(r, nil); !errors.Is(err, cut) || s.Holds("c") {
		t.Fatalf("err = %v, want the read error and nothing stored", err)
	}
}

// failOnce fails its first read and then ends.
type failOnce struct{ err error }

func (f *failOnce) Read([]byte) (int, error) {
	err := f.err
	f.err = io.EOF
	return 0, err
}

// Saving one value over and over must not grow the log without end, nor lose
// anything else in it.
func TestLocalCompacts(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	applyLocal(t, s, viewerA, `["first","1"]`+"\n"+`["gone","2"]`+"\n")
	applyLocal(t, s, viewerA, `["gone"]`+"\n")
	for range 40 {
		if err := s.Local("c", viewerA).Apply(bigSet("big", 100<<10), nil); err != nil {
			t.Fatal(err)
		}
	}
	applyLocal(t, s, viewerA, `["last","3"]`+"\n")
	fi, err := os.Stat(s.localPath("c", viewerA, ".log"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > 2*(101<<10)+localSlack {
		t.Fatalf("log is %d bytes for 100 KiB of data", fi.Size())
	}
	want := localItems(t, s, viewerA)
	if !strings.Contains(want, "first:1") || !strings.Contains(want, "last:3") || strings.Contains(want, "gone") {
		t.Fatalf("items = %.80s", want)
	}
	if got := localItems(t, New(meta), viewerA); got != want {
		t.Fatal("contents changed across a restart")
	}
}

func TestLocalUnfinishedAppendIsDropped(t *testing.T) {
	meta := t.TempDir()
	// A bad line that has its line end was not cut short: it is damage.
	for _, tail := range []string{`["b"` + "\n", `["b","2` + "\n", "[\"\\\n", `["\u00` + "\n", "\n", "x\n"} {
		s := New(t.TempDir())
		applyLocal(t, s, viewerA, `["a","1"]`+"\n")
		path := s.localPath("c", viewerA, ".log")
		if err := os.WriteFile(path, []byte(`["a","1"]`+"\n"+tail), 0o600); err != nil {
			t.Fatal(err)
		}
		s = New(filepath.Dir(s.dir))
		if _, err := s.Local("c", viewerA).Open(); !IsUnavailable(err) {
			t.Errorf("tail %q: err = %v, want unavailable", tail, err)
		}
	}
	for _, tail := range []string{`["b","2`, "[", "\x00\x00\x00", `["b"]`} {
		s := New(meta)
		applyLocal(t, s, viewerA, "[]\n"+`["a","1"]`+"\n")
		f, err := os.OpenFile(s.localPath("c", viewerA, ".log"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(tail); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		s = New(meta)
		if got := localItems(t, s, viewerA); got != "map[a:1]" {
			t.Fatalf("tail %q: items = %s", tail, got)
		}
		applyLocal(t, s, viewerA, `["c","3"]`+"\n")
		if got := localItems(t, New(meta), viewerA); got != "map[a:1 c:3]" {
			t.Fatalf("tail %q: after a save items = %s", tail, got)
		}
	}
}

func TestLocalCorruptLogFailsClosed(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	applyLocal(t, s, viewerA, `["a","1"]`+"\n")
	if err := os.WriteFile(s.localPath("c", viewerA, ".log"), []byte("alert(1)\n[\"a\",\"1\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(meta).Local("c", viewerA).Open(); !IsUnavailable(err) {
		t.Fatalf("err = %v, want unavailable", err)
	}
}

// Every way a canvas or a viewer loses its data must take localStorage along.
func TestLocalIsRemovedWithTheRest(t *testing.T) {
	seed := func(t *testing.T) (*Store, string) {
		meta := t.TempDir()
		s := New(meta)
		mustSet(t, s, "c", Bucket{Scope: Shared}, "k", "1")
		applyLocal(t, s, viewerA, `["a","1"]`+"\n")
		if err := s.Local("c", viewerB).Apply(strings.NewReader(`["b","1"]`+"\n"), via("link1")); err != nil {
			t.Fatal(err)
		}
		return s, meta
	}
	for name, remove := range map[string]func(*Store) error{
		"purge":           func(s *Store) error { return s.Purge("c") },
		"purge viewers":   func(s *Store) error { return s.PurgeViewers("c", nil) },
		"clear to create": func(s *Store) error { return s.ClearForCreate("c") },
		"change of hands": func(s *Store) error { return s.Hold("c", func(h Held) error { return h.Purge() }) },
	} {
		t.Run(name, func(t *testing.T) {
			s, meta := seed(t)
			if err := remove(s); err != nil {
				t.Fatal(err)
			}
			for _, s := range []*Store{s, New(meta)} {
				if got := localLog(t, s, viewerA) + localLog(t, s, viewerB); got != "" {
					t.Fatalf("still there: %q", got)
				}
			}
			applyLocal(t, s, viewerA, `["new","1"]`+"\n")
			if got := localItems(t, New(meta), viewerA); got != "map[new:1]" {
				t.Fatalf("afterwards = %s", got)
			}
		})
	}
	t.Run("reconcile", func(t *testing.T) {
		_, meta := seed(t)
		seen := map[string]string{}
		if err := New(meta).ReconcileViewers("c", func(v string, links []string) bool {
			seen[v] = strings.Join(links, ",")
			return v == viewerA
		}); err != nil {
			t.Fatal(err)
		}
		if seen[viewerB] != "link1" || seen[viewerA] != "" {
			t.Fatalf("asked about %v", seen)
		}
		s := New(meta)
		if localItems(t, s, viewerA) != "map[a:1]" || localLog(t, s, viewerB) != "" {
			t.Fatal("kept the wrong viewer")
		}
	})
	t.Run("failed purge keeps it", func(t *testing.T) {
		s, meta := seed(t)
		mustSet(t, s, "c", Bucket{Scope: Viewer, Viewer: viewerA}, "private", `true`)
		// A directory with something in it can be neither removed, moved
		// over nor truncated once the orphan directory is blocked too.
		doc := dataFile(meta, "c")
		if err := errors.Join(os.Remove(doc), os.MkdirAll(filepath.Join(doc, "x"), 0o700),
			os.WriteFile(filepath.Join(s.dir, OrphanedDirName), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		if err := s.Hold("c", func(h Held) error { return h.Purge() }); !IsPurgeFailed(err) {
			t.Fatalf("err = %v, want a failed purge", err)
		}
		if _, err := os.Stat(s.localPath("c", viewerA, ".log")); err != nil {
			t.Fatal("a purge that failed still removed localStorage")
		}
		if _, err := os.Stat(s.sharedPath("c")); err != nil {
			t.Fatal("a purge that failed still removed the shared database")
		}
	})
}

// However a key is escaped it is the same key: a removal in one form must not
// leave the value set in another, nor count it twice.
func TestLocalKeyEscapesAreOneKey(t *testing.T) {
	for _, forms := range [][]string{
		{`a`, `\u0061`},
		{`/`, `\/`, `\u002f`, `\u002F`},
		{`\n`, `\u000a`, `\u000A`},
		{`😀`, `\ud83d\ude00`, `\uD83D\uDE00`},
	} {
		for _, set := range forms {
			for _, remove := range forms {
				s := New(t.TempDir())
				applyLocal(t, s, viewerA, `["`+set+`","1"]`+"\n")
				applyLocal(t, s, viewerA, `["`+remove+`"]`+"\n")
				if s.Holds("c") {
					t.Errorf("set as %s, removed as %s: still stored", set, remove)
				}
			}
		}
	}
	s := New(t.TempDir())
	applyLocal(t, s, viewerA, `["\ud83d","1"]`+"\n"+`["\ude00","2"]`+"\n"+`["\ud83d"]`+"\n")
	if got := localLog(t, s, viewerA); !s.Holds("c") || !strings.Contains(got, `["\ude00","2"]`) {
		t.Errorf("lone surrogates are separate keys, got %q", got)
	}
}

// The first save creates directories, and a crash right after it must not lose
// them.
func TestLocalFirstSaveSyncsNewDirectories(t *testing.T) {
	var synced []string
	orig := fsync
	fsync = func(f *os.File) error {
		synced = append(synced, filepath.Base(f.Name()))
		return orig(f)
	}
	t.Cleanup(func() { fsync = orig })
	s := New(t.TempDir())
	applyLocal(t, s, viewerA, `["a","1"]`+"\n")
	for _, dir := range []string{"c", LocalDirName, DirName} {
		if !slices.Contains(synced, dir) {
			t.Errorf("synced %v, not %s", synced, dir)
		}
	}
}

// One damaged record must not keep the viewers beside it from losing their
// data, and must not be passed over in silence.
func TestLocalReconcileGoesPastADamagedRecord(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "c", Bucket{Scope: Viewer, Viewer: viewerB}, "k", "1")
	viewers := []string{viewerA, viewerB, "sub:Yw"}
	for _, damaged := range viewers {
		for _, v := range viewers {
			applyLocal(t, s, v, `["a","1"]`+"\n")
		}
		if err := os.WriteFile(s.localPath("c", damaged, ".json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := s.ReconcileViewers("c", func(string, []string) bool { return false })
		if !IsUnavailable(err) {
			t.Errorf("err = %v, want it to report the damaged record", err)
		}
		for _, v := range viewers {
			if v == damaged {
				if _, err := s.Local("c", v).Open(); !IsUnavailable(err) {
					t.Errorf("the damaged viewer's data is still served: %v", err)
				}
			} else if got := localLog(t, s, v); got != "" {
				t.Errorf("a viewer without access keeps %q", got)
			}
		}
		if _, ok, _ := s.Bind("c", Bucket{Scope: Viewer, Viewer: viewerB}).Get("k"); ok {
			t.Error("a viewer without access keeps their viewer scope")
		}
		if err := s.Purge("c"); err != nil {
			t.Fatal(err)
		}
	}
}

// If creating a canvas cannot move one of the previous canvas's stores aside,
// the aborted create must leave the old data intact.
func TestLocalFailedClearForCreateKeepsTheDocument(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	meta := t.TempDir()
	s := New(meta)
	private := Bucket{Scope: Viewer, Viewer: viewerA}
	mustSet(t, s, "c", private, "k", "1")
	applyLocal(t, s, viewerA, `["a","1"]`+"\n")
	local := filepath.Join(s.dir, LocalDirName)
	if err := os.Chmod(local, 0o500); err != nil { //nolint:gosec // a directory needs its x bit
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(local, 0o700) }) //nolint:gosec // as above
	if err := s.ClearForCreate("c"); err == nil {
		t.Fatal("the create went ahead")
	}
	for _, store := range []*Store{s, New(meta)} {
		if got, ok, err := store.Bind("c", private).Get("k"); !ok || string(got.RawMessage) != "1" || err != nil {
			t.Fatalf("aborted create lost private data: %s, %v, %v", got.RawMessage, ok, err)
		}
		if got := localItems(t, store, viewerA); got != "map[a:1]" {
			t.Fatalf("aborted create changed localStorage: %s", got)
		}
	}
}

// Creating a canvas moves old data aside and never deletes it, even when the
// move fails and the hub then restarts.
func TestLocalFailedMoveAsideDeletesNothing(t *testing.T) {
	s := New(t.TempDir())
	applyLocal(t, s, viewerA, `["a","1"]`+"\n")
	orphaned := filepath.Join(s.dir, OrphanedDirName)
	if err := os.WriteFile(orphaned, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearForCreate("c"); err == nil {
		t.Fatal("the create went ahead")
	}
	if err := s.CleanTemp(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.localPath("c", viewerA, ".log")); err != nil {
		t.Fatal("localStorage was destroyed")
	}
	if err := errors.Join(os.Remove(orphaned), s.ClearForCreate("c")); err != nil {
		t.Fatal(err)
	}
	if kept, _ := filepath.Glob(filepath.Join(orphaned, "c.*.local", "*.log")); len(kept) != 1 {
		t.Fatalf("moved aside: %v", kept)
	}
}

// A reader that opened the log keeps what it opened, whatever happens next.
func TestLocalOpenIsASnapshot(t *testing.T) {
	s := New(t.TempDir())
	applyLocal(t, s, viewerA, `["a","1"]`+"\n")
	r, err := s.Local("c", viewerA).Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	applyLocal(t, s, viewerA, `["a","2"]`+"\n")
	if err := s.Local("c", viewerA).Apply(bigSet("a", localSlack+1), nil); err != nil {
		t.Fatal(err)
	}
	applyLocal(t, s, viewerA, `["a","3"]`+"\n")
	if b, err := io.ReadAll(r); err != nil || string(b) != `["a","1"]`+"\n" {
		t.Fatalf("read %.40q, %v", b, err)
	}
}

func TestLocalCleanTempRemovesAbandonedPurge(t *testing.T) {
	s := New(t.TempDir())
	applyLocal(t, s, viewerA, `["a","1"]`+"\n")
	if _, err := s.setLocalAside("c"); err != nil {
		t.Fatal(err)
	}
	applyLocal(t, s, viewerB, `["b","1"]`+"\n")
	if err := s.CleanTemp(); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(s.dir, ".*")); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
	if got := localItems(t, s, viewerB); got != "map[b:1]" {
		t.Fatalf("viewerB = %s", got)
	}
}
