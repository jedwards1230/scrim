package toolconn

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	// FileName is the grant store's file under the hub's meta directory.
	FileName             = "tool-connections.json"
	tempPrefix           = ".tool-connections-"
	storeVersion         = 1
	storeFileMode        = 0o600
	maxTokenBytes        = 8 << 10
	maxAccountGrantBytes = 1 << 20
	maxGrantFileBytes    = 64 << 20
)

var (
	errUnreadable = errors.New("tool connections: the file cannot be read")
	errCorrupt    = errors.New("tool connections: the file is corrupt or from another version of scrim")
	errNotWritten = errors.New("tool connections: the file cannot be written")
)

// record is one grant on disk.
type record struct {
	Session string `json:"session"`
	Subject string `json:"subject"`
	Server  string `json:"server"`
	// ID is a new one for every login, so work for an earlier login can tell that
	// it is over.
	ID          string    `json:"id"`
	ConnectedAt time.Time `json:"connected_at"`
	// Connector distinguishes a removed registration from a later one with
	// the same name, even if a stale grants file still exists.
	Connector string `json:"connector,omitempty"`
	// Sealed is the encrypted token. It is empty once the server ended the login:
	// the person has to connect again, and the page says so.
	Sealed []byte `json:"sealed,omitempty"`
}

// place is where a grant belongs: one browser session at one server.
type place struct{ session, server string }

func (r record) place() place { return place{r.Session, r.Server} }

// store is the grant file and its contents in memory. The Manager's lock guards
// it.
type store struct {
	path    string
	records map[place]record
	// err is set when the file exists but can't be used. Nothing is then read as
	// connected and nothing is written over it.
	err error
	// dirty is set while the file may differ from records because writing it
	// failed, so it may still hold something that was removed.
	dirty bool
}

func openStore(metaDir string) *store {
	s := &store{path: filepath.Join(metaDir, FileName), records: map[place]record{}}
	s.removeTemp()
	fileHandle, err := os.Open(s.path) //nolint:gosec // the hub's own grant store
	if errors.Is(err, fs.ErrNotExist) {
		return s
	}
	if err != nil {
		s.err = errUnreadable
		return s
	}
	defer func() { _ = fileHandle.Close() }()
	data, err := io.ReadAll(io.LimitReader(fileHandle, maxGrantFileBytes+1))
	if err != nil {
		s.err = errUnreadable
		return s
	}
	var file struct {
		Version int      `json:"version"`
		Grants  []record `json:"grants"`
	}
	if len(data) > maxGrantFileBytes || json.Unmarshal(data, &file) != nil || file.Version != storeVersion {
		s.err = errCorrupt
		return s
	}
	for _, r := range file.Grants {
		if r.Session == "" || r.Subject == "" || r.Server == "" || r.ID == "" {
			s.err = errCorrupt
			return s
		}
		s.records[r.place()] = r
	}
	return s
}

// removeTemp removes what a crash in the middle of a save left, which may hold
// a grant that has ended since.
func (s *store) removeTemp() {
	dir := filepath.Dir(s.path)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempPrefix) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// put saves r. It counts only once it is on disk for good.
func (s *store) put(r record) error {
	if s.err != nil {
		return s.err
	}
	key := r.place()
	old, had := s.records[key]
	// Admit new logins against the account budget, but never strand a
	// refresh token that the issuer has already rotated. Renewals still have
	// the individual response limit and the store-wide file ceiling.
	if !had || old.ID != r.ID || old.Subject != r.Subject {
		bytes := len(r.Sealed)
		for p, other := range s.records {
			if other.Subject == r.Subject && p != key {
				bytes += len(other.Sealed)
			}
		}
		if bytes > maxAccountGrantBytes {
			return ErrBusy
		}
	}
	s.records[key] = r
	if err := s.save(); err != nil {
		if had {
			s.records[key] = old
		} else {
			delete(s.records, key)
		}
		s.dirty = true // the file may have changed all the same
		return err
	}
	return nil
}

// drop removes what is at each place. It counts at once, whether or not the
// file can be written; sweep tries that again. A file that can't be read may hold
// more, which the next start could bring back, so that is an error too.
func (s *store) drop(places ...place) error {
	if s.err != nil {
		return s.err
	}
	for _, p := range places {
		if _, ok := s.records[p]; ok {
			delete(s.records, p)
			s.dirty = true
		}
	}
	return s.flush()
}

// empty removes the token at r's place and keeps the note that it ended.
func (s *store) empty(r record) error {
	r.Sealed = nil
	s.records[r.place()] = r
	s.dirty = true
	return s.flush()
}

func (s *store) flush() error {
	if !s.dirty || s.err != nil {
		return nil
	}
	return s.save()
}

// save replaces the file so that a crash at any point leaves the whole old one
// or the whole new one, and what it reports as saved survives a power cut.
func (s *store) save() error {
	file := struct {
		Version int      `json:"version"`
		Grants  []record `json:"grants"`
	}{Version: storeVersion, Grants: make([]record, 0, len(s.records))}
	for _, r := range s.records {
		file.Grants = append(file.Grants, r)
	}
	slices.SortFunc(file.Grants, func(a, b record) int { return strings.Compare(a.ID, b.ID) })
	data, err := json.Marshal(file)
	if err != nil {
		return errNotWritten
	}
	if len(data) > maxGrantFileBytes {
		return ErrBusy
	}
	if err := writeStoreFile(s.path, tempPrefix, data); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

func writeStoreFile(path, prefix string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // the meta dir, which the hub's owner-only data dir holds
		return errNotWritten
	}
	tmp, err := os.CreateTemp(dir, prefix+"*")
	if err != nil {
		return errNotWritten
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // gone already once renamed
	_, err = tmp.Write(data)
	err = errors.Join(err, tmp.Chmod(storeFileMode), tmp.Sync(), tmp.Close())
	if err != nil || os.Rename(tmp.Name(), path) != nil || syncDir(dir) != nil {
		return errNotWritten
	}
	return nil
}

// syncDir makes a rename in dir last. Windows has no such call.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir) //nolint:gosec // the hub's own meta dir
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
