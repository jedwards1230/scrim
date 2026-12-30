package canvas

import (
	"os"
)

// CopyRecord writes canvas from's record in fromDir as canvas to's in toDir, for
// a hub moving a deleted canvas into Recently deleted and back. What was true of
// the canvas stays: its owner and previous owner, title, and the people and
// groups it is shared with. Share links don't come along, since whoever holds
// one is unknown to the owner by now, nor does the mark of a delete under way.
// A canvas with no record gets one that names no owner, which is the admin's.
//
// The copy is on the disk when it returns, so that the original can go.
//
// It reports whether links were dropped. fromDir and toDir are metadata
// directories; toDir is made if it isn't there.
func CopyRecord(fromDir, from, toDir, to string) (linksDropped bool, err error) {
	if err := ValidateID(from); err != nil {
		return false, err
	}
	if err := ValidateID(to); err != nil {
		return false, err
	}
	m, err := readMetaStrict(fromDir, from)
	if err != nil {
		return false, err
	}
	var kept []Grant
	for _, g := range m.Grants {
		if g.Kind != GrantLink {
			kept = append(kept, g)
		}
	}
	linksDropped = len(kept) != len(m.Grants)
	m.Grants, m.DeletingAt = kept, nil
	if err := os.MkdirAll(toDir, 0o700); err != nil {
		return false, err
	}
	defer metaLocks.Lock(to)()
	if err := writeMeta(toDir, to, m); err != nil {
		return false, err
	}
	return linksDropped, syncRecord(toDir, to)
}

// syncRecord puts canvas id's record on the disk, since the caller is about to
// remove the only other one.
func syncRecord(metaDir, id string) error {
	f, err := os.Open(metaPath(metaDir, id))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := f.Sync(); err != nil {
		return err
	}
	// Best effort: not all platforms can sync a directory.
	if d, err := os.Open(metaDir); err == nil { //nolint:gosec // the hub's own directory
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// ReadRecord is what canvas id's record says of it, as GetStrict has it, for a
// canvas whose files are elsewhere. Dir and ModTime stay empty.
func ReadRecord(metaDir, id string) (Info, error) {
	if err := ValidateID(id); err != nil {
		return Info{}, err
	}
	m, err := readMetaStrict(metaDir, id)
	if err != nil {
		return Info{}, err
	}
	return infoFrom(id, m), nil
}
