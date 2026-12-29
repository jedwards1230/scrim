package canvas

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
)

// ErrReservedID refuses a canvas id whose metadata file would be one of the
// hub's own files.
var ErrReservedID = errors.New("that name is reserved for one of the hub's own files; choose another")

// reserved maps a metadata directory to the set of canvas ids reserved in it.
// It is package-level, like metaLocks, so it holds for every caller that
// writes canvas metadata there, whichever handler or startup step that is.
var reserved sync.Map // map[string]map[string]bool

// ReserveFiles declares that metaDir also holds the named files, which are not
// canvas metadata. From then on no function of this package makes, writes,
// copies or deletes a canvas there whose metadata file would be one of them,
// even if its directory exists: they fail with ErrReservedID. Reads are as
// before. A hub calls it once, before it opens anything in the directory; the
// local daemon keeps no such files and never does.
func ReserveFiles(metaDir string, names ...string) {
	ids := make(map[string]bool, len(names))
	for _, name := range names {
		if id, ok := idOfFile(name); ok {
			ids[id] = true
		}
	}
	reserved.Store(filepath.Clean(metaDir), ids)
}

// CheckReserved returns an error wrapping ErrReservedID when id is reserved in
// metaDir (ReserveFiles). Case does not matter: on a case-insensitive
// filesystem "Tokens" and "tokens" have the same metadata file, and a data
// directory can move to one.
func CheckReserved(metaDir, id string) error {
	ids, ok := reserved.Load(filepath.Clean(metaDir))
	if ok && ids.(map[string]bool)[strings.ToLower(id)] {
		return fmt.Errorf("%w: %q", ErrReservedID, id)
	}
	return nil
}

// idOfFile returns the canvas id, in lower case, whose metadata file would be
// name, or false when no id's could: one with another dot in it, say.
func idOfFile(name string) (string, bool) {
	id, ok := strings.CutSuffix(strings.ToLower(name), ".json")
	return id, ok && ValidateID(id) == nil
}
