package canvasdata

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// Stash moves canvas id's data under metaDir, in the same layout, as canvas
// as's. Corrupt data goes along as it is, but data blocked after a failed
// purge must never reach another viewer, so it is purged instead.
func (s *Store) Stash(id, metaDir, as string) error {
	if err := canvas.ValidateID(as); err != nil {
		return err
	}
	to := New(metaDir)
	return s.relocate(id, func(e *entry) error {
		if errors.Is(e.err, ErrPurgeFailed) {
			return s.discard(id)
		}
		return moveSet(
			pathMove{s.path(id), to.path(as)},
			pathMove{s.localDir(id), to.localDir(as)},
			pathMove{s.appDir(id), to.appDir(as)},
		)
	})
}

// Unstash moves the data Stash put under metaDir for canvas id back, as canvas
// to's.
func (s *Store) Unstash(metaDir, id, to string) error {
	if err := canvas.ValidateID(id); err != nil {
		return err
	}
	from := New(metaDir)
	return s.relocate(to, func(*entry) error {
		s.removeTombstone(to) // A restore interrupted after clearing the ID may still have one.
		return moveSet(
			pathMove{from.appDir(id), s.appDir(to)},
			pathMove{from.localDir(id), s.localDir(to)},
			pathMove{from.path(id), s.path(to)},
		)
	})
}

// relocate runs move under canvas id's data lock, and has what memory holds of
// the canvas read again afterwards, whatever came of it.
func (s *Store) relocate(id string, move func(*entry) error) error {
	if err := canvas.ValidateID(id); err != nil {
		return err
	}
	e := s.entryFor(id)
	e.mu.Lock()
	defer e.mu.Unlock()
	err := move(e)
	if err != nil {
		e.blockIncompleteMove(err)
		return err
	}
	e.reset(nil)
	e.loaded = false
	return nil
}

func (e *entry) blockIncompleteMove(err error) {
	if errors.Is(err, errMoveRollback) && !errors.Is(e.err, ErrPurgeFailed) {
		// Restorable files may be split across directories. Don't turn this
		// into a purge: Stash must not discard files it can still rescue.
		e.reset(errMoveIncomplete)
	}
}

type pathMove struct{ from, to string }

var (
	errMoveRollback   = errors.New("canvas data: move rollback failed")
	errMoveIncomplete = errors.New("canvas data: data move is incomplete")
)

// renameDataPath is the filesystem rename; tests inject an interrupted rollback.
var renameDataPath = os.Rename

// moveSet rolls back the paths it moved if a later rename fails. After a
// process interruption, callers may retry: any missing source is already done.
func moveSet(paths ...pathMove) error {
	done := paths[:0]
	for _, move := range paths {
		if move.from == "" {
			continue
		}
		moved, err := moveInto(move.from, move.to)
		if err != nil {
			for j := len(done) - 1; j >= 0; j-- {
				p := done[j]
				if moved, rb := moveInto(p.to, p.from); rb != nil || !moved {
					err = errors.Join(err, errMoveRollback, rb)
				}
			}
			return err
		}
		if moved {
			done = append(done, move)
		}
	}
	return nil
}

func (s *Store) clearForCreate(id string) error {
	s.inventory.RLock()
	defer s.inventory.RUnlock()
	dir := filepath.Join(s.dir, OrphanedDirName)
	prefix := filepath.Join(dir, id+"."+strconv.FormatInt(time.Now().UnixNano(), 10))
	oldDoc := s.path(id)
	if s.removeTombstone(id) {
		oldDoc = ""
	}
	return moveSet(
		pathMove{oldDoc, prefix + ".json"},
		pathMove{s.localDir(id), prefix + ".local"},
		pathMove{s.appDir(id), prefix + ".app"},
	)
}

// removeTombstone attempts to free the destination without moving an empty
// file to the orphan directory. The caller holds the canvas data lock.
func (s *Store) removeTombstone(id string) bool {
	if !s.isTombstone(id) {
		return false
	}
	if os.Remove(s.path(id)) == nil {
		syncDir(s.dir)
	}
	return true
}

// moveInto renames src to dst, making dst's directory. A missing source is
// fine: there was none, or an earlier try moved it. Never overwrite a target.
func moveInto(src, dst string) (bool, error) {
	if _, err := os.Lstat(src); err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return false, nil
		}
		return false, moveError(err)
	}
	if src == dst {
		return false, nil
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			err = fs.ErrExist
		}
		return false, moveError(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return false, moveError(err)
	}
	if err := renameDataPath(src, dst); err != nil {
		return false, moveError(err)
	}
	toDir, fromDir := filepath.Dir(dst), filepath.Dir(src)
	syncDir(toDir)
	if toDir != fromDir {
		syncDir(fromDir)
	}
	return true, nil
}

func moveError(err error) error {
	var pe *fs.PathError
	var le *os.LinkError
	switch {
	case errors.As(err, &pe):
		err = pe.Err
	case errors.As(err, &le):
		err = le.Err
	}
	return errors.Join(errors.New("canvas data: moving the data failed"), err)
}
