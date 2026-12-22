package server

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jedwards1230/scrim/internal/account"
)

// pinLedgerFile is the identity migration's record of the subjects it has
// pinned, under the meta directory. Its name holds a dot before ".json", which
// no canvas id can (canvas.ValidateID), so it never shares a path with a
// canvas's metadata.
const pinLedgerFile = "identity-migration.pins.json"

// errPinLedger is the ledger's fail-closed state: it exists but cannot be read
// or parsed. Path-free, like the other stores' errors.
var errPinLedger = errors.New("identity migration: the pin ledger exists but cannot be read")

// pinEntry is one subject the identity migration pinned: on canvas or device
// id, which field, the address (normalized) and the subject.
type pinEntry struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Field   string `json:"field"`
	Address string `json:"address"`
	Subject string `json:"subject"`
}

// pinKey identifies the record an entry pins, without its subject.
type pinKey struct{ kind, id, field, address string }

// pinLedger is the migration's memory of what it pinned, so a run after a
// rollback -- an older scrim drops the subject fields when it rewrites a file
// -- never pins a record to an account other than the one an earlier run
// pinned it to (#208). The older scrim never touches this file. Only the
// migration reads or writes it, under identityMigrationMu.
type pinLedger struct {
	path    string
	entries map[pinKey]string
	changed bool
}

// loadPinLedger reads the ledger under metaDir. A missing file is an empty
// ledger; one that cannot be read or parsed is errPinLedger (fail closed: a
// run that cannot see earlier pins must not pin anything).
func loadPinLedger(metaDir string) (*pinLedger, error) {
	l := &pinLedger{path: filepath.Join(metaDir, pinLedgerFile), entries: map[pinKey]string{}}
	data, err := os.ReadFile(l.path) //nolint:gosec // a fixed file under the hub's meta dir
	if errors.Is(err, fs.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, errPinLedger
	}
	var entries []pinEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, errPinLedger
	}
	for _, e := range entries {
		l.entries[pinKeyOf(e.Kind, e.ID, e.Field, e.Address)] = e.Subject
	}
	return l, nil
}

func pinKeyOf(kind, id, field, address string) pinKey {
	return pinKey{kind, id, field, account.NormalizeEmail(address)}
}

// earlier returns the subject an earlier run pinned the record to, if any.
func (l *pinLedger) earlier(kind, id, field, address string) (string, bool) {
	sub, ok := l.entries[pinKeyOf(kind, id, field, address)]
	return sub, ok
}

// record notes a pin.
func (l *pinLedger) record(kind, id, field, address, subject string) {
	k := pinKeyOf(kind, id, field, address)
	if l.entries[k] != subject {
		l.entries[k] = subject
		l.changed = true
	}
}

// adopt notes a pin found already on a record, unless the ledger has an entry
// for it (an earlier pin stays what it was).
func (l *pinLedger) adopt(kind, id, field, address, subject string) {
	k := pinKeyOf(kind, id, field, address)
	if _, ok := l.entries[k]; !ok {
		l.entries[k] = subject
		l.changed = true
	}
}

// forget drops a pin a revert removed.
func (l *pinLedger) forget(kind, id, field, address string) {
	k := pinKeyOf(kind, id, field, address)
	if _, ok := l.entries[k]; ok {
		delete(l.entries, k)
		l.changed = true
	}
}

// save writes the ledger back when it changed, atomically (temp file +
// rename), owner-only. An empty ledger removes the file, so a revert of
// everything an apply pinned leaves the meta directory as it found it.
func (l *pinLedger) save() error {
	if !l.changed {
		return nil
	}
	if len(l.entries) == 0 {
		if err := os.Remove(l.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return errors.New("identity migration: removing the pin ledger failed")
		}
		return nil
	}
	entries := make([]pinEntry, 0, len(l.entries))
	for k, sub := range l.entries {
		entries = append(entries, pinEntry{Kind: k.kind, ID: k.id, Field: k.field, Address: k.address, Subject: sub})
	}
	slices.SortFunc(entries, func(a, b pinEntry) int {
		return strings.Compare(a.Kind+"\x00"+a.ID+"\x00"+a.Field+"\x00"+a.Address, b.Kind+"\x00"+b.ID+"\x00"+b.Field+"\x00"+b.Address)
	})
	data, err := json.Marshal(entries)
	if err != nil {
		return errors.New("identity migration: encoding the pin ledger failed")
	}
	dir := filepath.Dir(l.path)
	tmp, err := os.CreateTemp(dir, ".identity-pins-*.tmp")
	if err != nil {
		return errors.New("identity migration: creating the pin ledger failed")
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }() // no-op once renamed
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return errors.New("identity migration: writing the pin ledger failed")
	}
	if err := tmp.Close(); err != nil {
		return errors.New("identity migration: writing the pin ledger failed")
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return errors.New("identity migration: writing the pin ledger failed")
	}
	if err := os.Rename(tmpPath, l.path); err != nil {
		return errors.New("identity migration: writing the pin ledger failed")
	}
	l.changed = false
	return nil
}
