package canvasdata

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/jedwards1230/scrim/internal/canvas"
)

// Stash moves canvas id's data under metaDir, in the same layout, as canvas as's:
// see Provider.
// A document that can't be read goes along as it is, so it is still there to be
// repaired once it is back. Data that a purge should have removed and couldn't
// (FailClosed) must reach nobody again: it is purged now.
func (s *Store) Stash(id, metaDir, as string) error {
	return s.relocate(id, func(e *entry) error {
		if errors.Is(e.err, ErrPurgeFailed) {
			return s.discard(id)
		}
		return moveData(s, id, New(metaDir), as)
	})
}

// Unstash moves the data Stash put under metaDir for canvas id back, as canvas
// to's.
func (s *Store) Unstash(metaDir, id, to string) error {
	return s.relocate(to, func(*entry) error { return moveData(New(metaDir), id, s, to) })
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
	if err != nil && errors.Is(e.err, ErrPurgeFailed) {
		return err
	}
	e.reset(nil)
	e.loaded = false
	return err
}

func moveData(from *Store, id string, to *Store, as string) error {
	return errors.Join(
		moveInto(from.path(id), to.path(as)),
		moveInto(from.localDir(id), to.localDir(as)))
}

// moveInto renames src to dst, making dst's directory. Nothing at src is fine:
// there was none, or an earlier try moved it. Errors carry no path.
func moveInto(src, dst string) error {
	if _, err := os.Lstat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	err := os.MkdirAll(filepath.Dir(dst), 0o700)
	if err == nil {
		err = os.Rename(src, dst)
	}
	if err != nil {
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
	syncDir(filepath.Dir(dst))
	syncDir(filepath.Dir(src))
	return nil
}
