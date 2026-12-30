package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/snapshot"
)

// Recently deleted: a hub keeps a deleted canvas for a while, for its owner to
// restore. handlers_trash.go has the routes.
//
// Each deleted canvas is one directory, <data>/trash/<random id>, laid out like
// the hub's own: canvases/<id>, versions/<id> and what belongs to it under meta,
// beside an item.json. Deleting moves the parts there and restoring moves them
// back, always by renaming, so neither copies anything, and removing the
// directory removes the canvas. Nothing outside knows of it: the canvas's ID is
// free at once, and whoever takes it can't come across the old one.
//
// Neither move is one step, so item.json says which is under way, and what
// decides is where the canvas's files are. While they aren't in the item, a
// delete hasn't happened. Once they are, it has, and the rest follows, however
// often it takes (settle). A restore is the same the other way around, with the
// files last. Until a move is finished, the record under the canvas's ID keeps
// others off it.

const (
	trashDirName     = "trash"
	trashItemFile    = "item.json"
	trashItemVersion = 1
	// trashNewPrefix names an item that is still being written, and trashOldPrefix
	// one that is being removed. Neither holds anything to keep.
	trashNewPrefix = ".new-"
	trashOldPrefix = ".purge-"

	trashSweepInterval = time.Hour
	// trashGrace is how long a hub runs before it removes what was already due
	// when it started, in case the clock was wrong then.
	trashGrace = time.Hour
	// trashClockSlack is how far the clock may drift before a sweep corrects when
	// an item is due.
	trashClockSlack = time.Minute
)

type trashState string

const (
	trashDeleting  trashState = "deleting"
	trashKept      trashState = "kept"
	trashRestoring trashState = "restoring"
)

// trashItem is one deleted canvas. Its owner and title are in its record.
type trashItem struct {
	Version   int        `json:"version"`
	Canvas    string     `json:"canvas"` // the ID it had
	State     trashState `json:"state"`
	DeletedAt time.Time  `json:"deleted_at"`
	PurgeAt   time.Time  `json:"purge_at"`
	// RestoreTo is the ID it is being restored as. While it is being deleted, it is
	// the one an unfinished restore had begun to use.
	RestoreTo string `json:"restore_to,omitempty"`
	// LinksDropped is set when it had share links, which stay off for good.
	LinksDropped bool `json:"links_dropped,omitempty"`

	id  string
	dir string
	// notBefore is the uptime before which it isn't removed, whatever the clock
	// says. fresh is set when this process deleted it, and so knows for how long
	// it has been gone.
	notBefore time.Duration
	fresh     bool
	scheduled time.Time // PurgeAt as the delete set it, if fresh
	size      int64     // -1 until somebody asks
}

func (it *trashItem) metaDir() string { return filepath.Join(it.dir, "meta") }

// pendingOn is the live canvas ID that an unfinished move concerns, or "".
func (it *trashItem) pendingOn() string {
	if it.State == trashKept {
		return ""
	}
	return cmp.Or(it.RestoreTo, it.Canvas)
}

// trashStore keeps the items. mu is held through every move, and taken after the
// lock of the live canvas concerned, never before it.
type trashStore struct {
	dir string
	// retention is how long a canvas deleted now is kept. With 0, it isn't.
	retention time.Duration
	now       func() time.Time
	uptime    func() time.Duration

	mu    sync.Mutex
	items map[string]*trashItem
	// beforeStep, when non-nil, runs before each step of a move, and fails it.
	// Test seam only.
	beforeStep func(step string) error
}

func (t *trashStore) step(name string) error {
	if t.beforeStep == nil {
		return nil
	}
	return t.beforeStep(name)
}

// openTrash reads the items there are. One it can't read stays where it is, for
// the operator: it is neither shown nor removed.
func openTrash(dir string, retention time.Duration) *trashStore {
	started := time.Now()
	return openTrashAt(dir, retention, time.Now, func() time.Duration { return time.Since(started) })
}

func openTrashAt(dir string, retention time.Duration, now func() time.Time, uptime func() time.Duration) *trashStore {
	t := &trashStore{dir: dir, retention: retention, items: map[string]*trashItem{}, now: now, uptime: uptime}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		logging.Error(logging.CategoryConfig, fmt.Errorf("recently deleted: listing: %w", fsCause(err)))
	}
	for _, e := range entries {
		switch {
		case strings.HasPrefix(e.Name(), trashNewPrefix):
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		case strings.HasPrefix(e.Name(), "."):
		default:
			it, err := readTrashItem(filepath.Join(dir, e.Name()))
			if err != nil {
				logging.Error(logging.CategoryConfig, fmt.Errorf("recently deleted: an item can't be read, and is left as it is: %w", err))
				continue
			}
			it.id = e.Name()
			period := it.PurgeAt.Sub(it.DeletedAt)
			it.notBefore = max(min(trashGrace, period), min(it.PurgeAt.Sub(t.now()), period))
			t.items[it.id] = it
		}
	}
	return t
}

func readTrashItem(dir string) (*trashItem, error) {
	data, err := os.ReadFile(filepath.Join(dir, trashItemFile)) //nolint:gosec // a directory entry under the hub's own data directory
	if err != nil {
		return nil, fsCause(err)
	}
	it := &trashItem{dir: dir, size: -1}
	if err := json.Unmarshal(data, it); err != nil {
		return nil, errors.New("not valid JSON")
	}
	known := it.State == trashDeleting || it.State == trashKept || it.State == trashRestoring && it.RestoreTo != ""
	if it.RestoreTo != "" && canvas.ValidateID(it.RestoreTo) != nil {
		known = false
	}
	if it.Version != trashItemVersion || !known || canvas.ValidateID(it.Canvas) != nil || it.DeletedAt.IsZero() || it.PurgeAt.IsZero() {
		return nil, errors.New("not an item of this version")
	}
	return it, nil
}

// setState records where a move is. Memory follows the disk.
func (it *trashItem) setState(state trashState, restoreTo string) error {
	next := *it
	next.State, next.RestoreTo = state, restoreTo
	if err := next.save(); err != nil {
		return err
	}
	*it = next
	return nil
}

func (it *trashItem) save() error {
	data, err := json.Marshal(it)
	if err != nil {
		return err
	}
	return writePrivateMetadata(filepath.Join(it.dir, trashItemFile), data)
}

// all is a copy of every item, the newest first.
func (t *trashStore) all() []trashItem {
	t.mu.Lock()
	defer t.mu.Unlock()
	items := make([]trashItem, 0, len(t.items))
	for _, it := range t.items {
		items = append(items, *it)
	}
	slices.SortFunc(items, func(a, b trashItem) int {
		return cmp.Or(b.DeletedAt.Compare(a.DeletedAt), strings.Compare(a.id, b.id))
	})
	return items
}

// sizeOf is what an item takes on disk. It never changes while the item is kept,
// so it is counted once.
func (t *trashStore) sizeOf(it trashItem) int64 {
	if it.size >= 0 {
		return it.size
	}
	size := diskSize(it.dir)
	t.mu.Lock()
	defer t.mu.Unlock()
	if live := t.items[it.id]; live != nil && live.State == trashKept && it.State == trashKept {
		live.size = size
	}
	return size
}

// diskSize adds up the files under dir. Versions share the files that didn't
// change between them (snapshot.CreateUndo), which count once.
func diskSize(dir string) (size int64) {
	seen := map[fileID]bool{}
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // what can't be read isn't counted
		}
		fi, err := d.Info()
		if err != nil {
			return nil //nolint:nilerr // as above
		}
		if id, ok := fileIDOf(fi); ok {
			if seen[id] {
				return nil
			}
			seen[id] = true
		}
		size += fi.Size()
		return nil
	})
	return size
}

// take puts an item out of everybody's reach, to be removed: the caller removes
// the directory it returns, without mu, which the caller holds here.
func (t *trashStore) take(it *trashItem) (string, error) {
	gone := filepath.Join(t.dir, trashOldPrefix+it.id)
	if err := t.step("take"); err != nil {
		return "", err
	}
	if err := os.Rename(it.dir, gone); err != nil {
		return "", err
	}
	delete(t.items, it.id)
	syncMetadataDir(t.dir)
	return gone, nil
}

// removeTaken deletes what take set aside. Failing to takes nothing back: the
// next sweep tries again.
func removeTaken(dir string) {
	if err := os.RemoveAll(dir); err != nil {
		logging.Error(logging.CategoryConfig, fmt.Errorf("recently deleted: removing for good: %w; the next sweep tries again", fsCause(err)))
	}
}

// moveItem renames src to dst, making dst's directory. Nothing at src is fine: an
// earlier try moved it, or the canvas had none.
func moveItem(src, dst string) error {
	if _, err := os.Lstat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	syncMetadataDir(filepath.Dir(dst))
	syncMetadataDir(filepath.Dir(src))
	return nil
}

// at is where an item keeps what the hub has at path.
func (s *Server) at(it *trashItem, path string) string {
	rel, err := filepath.Rel(s.cfg.Dir, path)
	if err != nil { // both are under it, always
		panic(err)
	}
	return filepath.Join(it.dir, rel)
}

// sideParts is what the hub keeps of canvas id besides its files, its record and
// its stored data. Whatever a canvas gets of its own later belongs here, and in
// clearForCreate.
func (s *Server) sideParts(id string) []string {
	return []string{
		snapshot.Dir(s.cfg.VersionsDir(), id), // with who wrote each of them
		s.commentPath(id),
		s.canvasVersionPath(id),
		s.writersPath(id), // only holds for the version, so it goes with it
	}
}

// errTrashPending is that a move of the canvas is still not finished.
var errTrashPending = errors.New("a delete or restore of this canvas was interrupted and can't be finished yet")

// moveToTrash deletes canvas id by moving it to Recently deleted. The caller
// holds its write lock and has seen its directory. With an error and deleted
// unset, nothing has changed. With deleted set, the canvas is gone from the hub,
// and what is left of it under its ID is moved later (settle).
func (s *Server) moveToTrash(id string) (item trashItem, deleted bool, err error) {
	t := s.trash
	t.mu.Lock()
	defer t.mu.Unlock()

	it, err := s.newTrashItem(id)
	if err != nil {
		return trashItem{}, false, fmt.Errorf("preparing: %w", fsCause(err))
	}
	drop := func() {
		if dir, err := t.take(it); err == nil {
			removeTaken(dir)
		}
	}
	live, aside := canvas.Dir(s.canvasesDir, id), s.at(it, canvas.Dir(s.canvasesDir, id))
	if err := s.canMove(it); err != nil {
		drop()
		return trashItem{}, false, fmt.Errorf("the hub's data must all be on one filesystem: %w", fsCause(err))
	}
	err = t.step("files")
	if err == nil {
		err = moveItem(live, aside)
	}
	if err != nil {
		drop()
		return trashItem{}, false, fmt.Errorf("moving the files: %w", fsCause(err))
	}
	// The mark drops the shares, so that from here on everybody else is told
	// what they are for an ID that never was.
	err = t.step("mark")
	if err == nil {
		err = canvas.MarkDeleting(s.metaDir, id)
	}
	if err != nil {
		cause := fmt.Errorf("marking the record: %w", fsCause(err))
		if err := putCanvasBack(aside, live); err != nil {
			return *it, true, errors.Join(cause, fmt.Errorf("moving the canvas back: %w", fsCause(err)))
		}
		drop()
		return trashItem{}, false, cause
	}
	err = s.finishDeleting(it)
	return *it, true, err
}

// canMove tries whether what a canvas has besides its files can be renamed into
// the item, which it can't from another filesystem. Once the files have moved it
// is too late to find out.
func (s *Server) canMove(it *trashItem) error {
	const probe = ".trash-probe"
	for _, dir := range []string{s.cfg.VersionsDir(), s.metaDir} {
		from, to := filepath.Join(dir, probe), filepath.Join(it.dir, probe)
		f, err := os.OpenFile(from, os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // a fixed name in the hub's own directory
		if errors.Is(err, fs.ErrNotExist) {
			continue // no canvas has any yet
		}
		if err != nil {
			return err
		}
		_ = f.Close()
		if err := os.Rename(from, to); err != nil {
			_ = os.Remove(from)
			return err
		}
		_ = os.Remove(to)
	}
	return nil
}

// newTrashItem writes an item for canvas id, with a copy of its record, before
// anything is moved into it. The caller holds the store's lock.
func (s *Server) newTrashItem(id string) (*trashItem, error) {
	t := s.trash
	now := t.now().UTC()
	it := &trashItem{
		Version: trashItemVersion, Canvas: id, State: trashDeleting,
		DeletedAt: now, PurgeAt: now.Add(t.retention),
		id: rand.Text(), size: -1, notBefore: t.uptime() + t.retention, fresh: true, scheduled: now.Add(t.retention),
	}
	it.dir = filepath.Join(t.dir, trashNewPrefix+it.id)
	err := t.step("item")
	if err == nil {
		it.LinksDropped, err = canvas.CopyRecord(s.metaDir, id, it.metaDir(), id)
	}
	if err == nil {
		err = it.save()
	}
	dir := filepath.Join(t.dir, it.id)
	if err == nil {
		err = os.Rename(it.dir, dir)
	}
	if err != nil {
		_ = os.RemoveAll(it.dir)
		return nil, err
	}
	it.dir = dir
	syncMetadataDir(t.dir)
	t.items[it.id] = it
	return it, nil
}

// finishDeleting moves what is left of a canvas whose files are in its item. It
// may run any number of times. The caller holds the lock of the ID it is under
// (pendingOn) and the store's.
func (s *Server) finishDeleting(it *trashItem) error {
	id := it.pendingOn()
	s.endPageTools(ofCanvas(id))
	s.retireFrames(id)
	src, dst := s.sideParts(id), s.sideParts(it.Canvas)
	for i := range src {
		err := s.trash.step("part")
		if err == nil {
			err = moveItem(src[i], s.at(it, dst[i]))
		}
		if err != nil {
			return fmt.Errorf("moving a part: %w", fsCause(err))
		}
	}
	err := s.trash.step("data")
	if err == nil {
		err = s.canvasData.Stash(id, it.metaDir(), it.Canvas)
	}
	if err != nil {
		return fmt.Errorf("moving stored data: %w", err) // which names no path
	}
	// Older copies that a push or an earlier delete set aside.
	if err := canvas.RemoveTombstones(s.canvasesDir, id); err != nil {
		return fmt.Errorf("removing files set aside: %w", fsCause(err))
	}
	if err := snapshot.DeleteAll(s.cfg.VersionsDir(), id, logTombstoneError); err != nil {
		return fmt.Errorf("removing snapshots set aside: %w", fsCause(err))
	}
	err = s.trash.step("record")
	if err == nil {
		err = removeRecord(s.canvasesDir, s.metaDir, id)
	}
	if err != nil {
		return fmt.Errorf("removing the record: %w", fsCause(err))
	}
	err = s.trash.step("kept")
	if err == nil {
		err = it.setState(trashKept, "")
	}
	if err != nil {
		return fmt.Errorf("recording it: %w", fsCause(err))
	}
	return nil
}

// restoreFromTrash brings an item back as canvas target. The caller holds
// target's write lock and the store's, and has cleared the ID (clearForCreate).
func (s *Server) restoreFromTrash(it *trashItem, target string) error {
	// Without its record nothing could finish it.
	if _, err := canvas.ReadRecord(it.metaDir(), it.Canvas); err != nil {
		return fmt.Errorf("reading the record: %w", fsCause(err))
	}
	if err := it.setState(trashRestoring, target); err != nil {
		return fmt.Errorf("recording it: %w", fsCause(err))
	}
	return s.finishRestoring(it)
}

// finishRestoring moves an item that is being restored back, its files last. It
// may run any number of times. The caller holds the target's lock and the
// store's.
func (s *Server) finishRestoring(it *trashItem) error {
	from, to := it.Canvas, it.RestoreTo
	// A page that ever read tools stays cut off from the network, also under
	// another ID: it may have kept what it read.
	if from != to && s.pageTools.isBlocked(from) {
		if err := s.pageTools.block(to); err != nil {
			return err
		}
	}
	// The record first: it keeps everybody else off the ID.
	err := s.trash.step("record")
	if err == nil {
		_, err = canvas.CopyRecord(it.metaDir(), from, s.metaDir, to)
	}
	if err != nil {
		return fmt.Errorf("writing the record: %w", fsCause(err))
	}
	src, dst := s.sideParts(from), s.sideParts(to)
	for i := range src {
		err := s.trash.step("part")
		if err == nil {
			err = moveItem(s.at(it, src[i]), dst[i])
		}
		if err != nil {
			return fmt.Errorf("moving a part: %w", fsCause(err))
		}
	}
	err = s.trash.step("data")
	if err == nil {
		err = s.canvasData.Unstash(it.metaDir(), from, to)
	}
	if err != nil {
		return fmt.Errorf("moving stored data: %w", err) // which names no path
	}
	err = s.trash.step("files")
	if err == nil {
		err = moveItem(s.at(it, canvas.Dir(s.canvasesDir, from)), canvas.Dir(s.canvasesDir, to))
	}
	if err != nil {
		return fmt.Errorf("moving the files: %w", fsCause(err))
	}
	return s.finishRestored(it)
}

// undoRestore takes back a restore that didn't get as far as the files, so that
// the item is kept again, whole. The caller holds the target's lock and the
// store's.
func (s *Server) undoRestore(it *trashItem) error {
	if err := it.setState(trashDeleting, it.RestoreTo); err != nil {
		return fmt.Errorf("recording it: %w", fsCause(err))
	}
	return s.finishDeleting(it)
}

// finishRestored drops the item of a canvas that is back.
func (s *Server) finishRestored(it *trashItem) error {
	if it.LinksDropped {
		// As when a link is revoked: what somebody stored who only had the link
		// goes with it.
		if err := s.reconcileViewerStorage(it.RestoreTo); err != nil {
			logging.Error(logging.CategoryConfig, errors.New("recently deleted: clearing the stored data of viewers with a dropped link failed"))
		}
	}
	dir, err := s.trash.take(it)
	if err != nil {
		// Its files are gone from it, so nothing can restore it twice, and
		// settle drops it.
		logging.Error(logging.CategoryConfig, fmt.Errorf("recently deleted: dropping a restored item: %w", fsCause(err)))
		return nil
	}
	removeTaken(dir)
	return nil
}

// settle finishes the moves of canvas id that an error or a crash interrupted.
// Every write to a canvas starts with it (lockAuthorized), so none finds parts of
// a deleted canvas under the ID it is about to use. The caller holds id's lock.
func (s *Server) settle(id string) error {
	if s.trash == nil {
		return nil
	}
	s.trash.mu.Lock()
	defer s.trash.mu.Unlock()
	for _, it := range slices.Collect(maps.Values(s.trash.items)) {
		if it.pendingOn() != id {
			continue
		}
		if err := s.settleItem(it); err != nil {
			logging.Error(logging.CategoryConfig, fmt.Errorf("recently deleted: finishing an interrupted move: %w", err))
			return errTrashPending
		}
	}
	return nil
}

func (s *Server) settleItem(it *trashItem) error {
	held, err := present(s.at(it, canvas.Dir(s.canvasesDir, it.Canvas)))
	if err != nil {
		return err
	}
	live, err := present(canvas.Dir(s.canvasesDir, it.pendingOn()))
	if err != nil {
		return err
	}
	switch {
	case held && live:
		// Somebody made a canvas under the ID meanwhile, which only happens
		// behind this hub's back: an older version, or by hand. What is there now
		// is theirs. The item keeps what it has.
		if err := it.setState(trashKept, ""); err != nil {
			return fmt.Errorf("recording it: %w", fsCause(err))
		}
		return nil
	case held && it.State == trashDeleting:
		return s.finishDeleting(it)
	case held:
		return s.finishRestoring(it)
	case it.State == trashRestoring && live:
		return s.finishRestored(it)
	}
	// The delete never happened, or the restored canvas is gone again.
	dir, err := s.trash.take(it)
	if err != nil {
		return fsCause(err)
	}
	removeTaken(dir)
	return nil
}

// present reports whether anything is at path.
func present(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fsCause(err)
	}
	return true, nil
}

// settleAll finishes every interrupted move it can.
func (s *Server) settleAll() {
	for _, it := range s.trash.all() {
		if id := it.pendingOn(); id != "" {
			_ = s.settleLocked(id) // it logs
		}
	}
}

func (s *Server) settleLocked(id string) error {
	defer s.lockCanvas(id)()
	return s.settle(id)
}

// sweepTrash removes what is due for good, and finishes what was interrupted.
func (s *Server) sweepTrash() {
	t := s.trash
	s.settleAll()
	for _, seen := range t.all() {
		if dir := t.takeDue(seen.id); dir != "" {
			removeTaken(dir)
		}
	}
	// What an earlier removal left behind.
	entries, _ := os.ReadDir(t.dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), trashOldPrefix) {
			removeTaken(filepath.Join(t.dir, e.Name()))
		}
	}
}

// takeDue takes an item if its time is up, and returns the directory to remove.
//
// Both the clock and the time this hub has been running have to say so, since a
// clock can be set wrong, and then right again: a canvas deleted by this process
// is kept for the whole time as it passed, and one deleted before for what was
// left of it at the start, or trashGrace.
func (t *trashStore) takeDue(id string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	it := t.items[id]
	if it == nil || it.State != trashKept {
		return ""
	}
	now, left := t.now(), it.notBefore-t.uptime()
	due := now.Add(left)
	if due.Before(it.scheduled) {
		due = it.scheduled // never earlier than people were told
	}
	if it.fresh && left > 0 && due.Sub(it.PurgeAt).Abs() > trashClockSlack {
		// The clock was behind when it was deleted, or it is ahead now, or was
		// when this last ran. Written down, so that it holds after a restart too.
		next := *it
		next.PurgeAt = due.UTC()
		if err := next.save(); err != nil {
			logging.Error(logging.CategoryConfig, fmt.Errorf("recently deleted: correcting when an item is due: %w", fsCause(err)))
			return ""
		}
		*it = next
	}
	if left > 0 || now.Before(it.PurgeAt) {
		return ""
	}
	dir, err := t.take(it)
	if err != nil {
		logging.Error(logging.CategoryConfig, fmt.Errorf("recently deleted: removing what is due: %w", fsCause(err)))
		return ""
	}
	return dir
}

// runTrash sweeps now and then every so often, until ctx ends.
func (s *Server) runTrash(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		s.sweepTrash()
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

// RetentionSummary says at startup what a delete does.
func RetentionSummary(d time.Duration) string {
	if d <= 0 {
		return "A deleted canvas is gone at once."
	}
	return "A deleted canvas can be restored for " + forHumans(d) + "."
}

// forHumans is a retention as a person says it: "30 days", "36 hours".
func forHumans(d time.Duration) string {
	unit, name := time.Minute, "minute"
	switch {
	case d%(24*time.Hour) == 0:
		unit, name = 24*time.Hour, "day"
	case d >= time.Hour:
		unit, name = time.Hour, "hour"
	}
	n := max(1, int64(d/unit))
	if n != 1 {
		name += "s"
	}
	return fmt.Sprintf("%d %s", n, name)
}
