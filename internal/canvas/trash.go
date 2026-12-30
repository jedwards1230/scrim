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
	return linksDropped, writeMeta(toDir, to, m)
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
