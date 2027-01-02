// Package canvasuploads stores scanned canvas attachments outside published page files.
package canvasuploads

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Upload quotas are decimal byte counts, not binary units.
const (
	MaxFileBytes   = 20_000_000
	MaxCanvasBytes = 1_000_000_000
	MaxCanvasFiles = 5_000

	bodyFile   = "body"
	metaFile   = "metadata.json"
	policyFile = "policy.json"
)

var (
	ErrName        = errors.New("invalid upload filename")
	ErrType        = errors.New("only PNG, JPEG, PDF and UTF-8 CSV files are supported")
	ErrSize        = errors.New("files must be between 1 and 20000000 bytes")
	ErrMalware     = errors.New("upload rejected by malware scanner")
	ErrUnavailable = errors.New("upload scanning is unavailable")
	ErrCanvasQuota = errors.New("canvas upload quota exceeded")
	ErrHubQuota    = errors.New("hub upload quota exceeded")
	ErrDisk        = errors.New("not enough free space for this upload")
	ErrBusy        = errors.New("too many uploads in progress; try again")
)

// File is private attachment metadata. Owner is an account subject, never a
// caller-supplied name or address. The HTTP API must not expose it.
type File struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	Type  string `json:"type"`
	Owner string `json:"owner,omitempty"`
}

// Policy controls whether a named Contributor can upload to this canvas.
type Policy struct {
	Contributors bool `json:"contributors"`
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ValidID reports whether id is a single server-generated filename component.
func ValidID(id string) bool {
	return len(id) == 32 && strings.Trim(id, "0123456789abcdef") == ""
}

// ReadPolicy returns the canvas's policy, defaulting to no contributor uploads.
func ReadPolicy(dir string) (Policy, error) {
	var p Policy
	err := readJSON(filepath.Join(dir, policyFile), &p)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return p, err
}

// WritePolicy atomically replaces the canvas's policy. The caller holds App's lock.
func WritePolicy(dir string, p Policy) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".policy-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if err := writeJSON(f, p); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, policyFile)); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

// List reads committed file metadata, in ID order. It must be called under App.
func List(dir string) ([]File, error) {
	entries, err := readDir(dir)
	if err != nil {
		return nil, err
	}
	files := make([]File, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || !ValidID(entry.Name()) {
			continue
		}
		f, err := Lookup(dir, entry.Name())
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, nil
}

// Lookup reads the named committed upload's metadata under App's lock.
func Lookup(dir, id string) (File, error) {
	var f File
	if !ValidID(id) {
		return f, fs.ErrNotExist
	}
	if err := readJSON(filepath.Join(dir, id, metaFile), &f); err != nil {
		return f, err
	}
	if f.ID != id || f.Size < 1 || f.Size > MaxFileBytes {
		return f, errors.New("invalid upload metadata")
	}
	fType, err := NameType(f.Name, "")
	if err != nil || fType != f.Type {
		return f, errors.New("invalid upload metadata")
	}
	return f, nil
}

// Open opens a committed file under App's lock. The caller owns the handle and
// can stream it after releasing the lock, without reopening by pathname.
func Open(dir string, f File) (*os.File, error) {
	body, err := os.Open(filepath.Join(dir, f.ID, bodyFile)) //nolint:gosec // Lookup validates the ID under App's private directory
	if err != nil {
		return nil, err
	}
	if fi, err := body.Stat(); err != nil || !fi.Mode().IsRegular() || fi.Size() != f.Size {
		_ = body.Close()
		return nil, errors.New("invalid upload body")
	}
	return body, nil
}

func readDir(dir string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path) //nolint:gosec // generated path under the hub's private metadata directory
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func writeJSON(f *os.File, v any) error {
	err := json.NewEncoder(f).Encode(v)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func syncDir(dir string) {
	if f, err := os.Open(dir); err == nil { //nolint:gosec // generated path under the hub's private metadata directory
		_ = f.Sync()
		_ = f.Close()
	}
}

// usage measures payload bytes, not filesystem overhead. The filesystem free
// space reserve is the separate bound on physical usage including overhead.
func usage(dir string) (count int, bytes int64, err error) {
	entries, err := readDir(dir)
	if err != nil {
		return 0, 0, err
	}
	for _, e := range entries {
		if !e.IsDir() || !ValidID(e.Name()) {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, e.Name(), bodyFile))
		if errors.Is(err, fs.ErrNotExist) {
			// A concurrent lifecycle purge can only reduce total usage.
			continue
		}
		if err != nil {
			return 0, 0, err
		}
		count++
		bytes += info.Size()
	}
	return count, bytes, nil
}
