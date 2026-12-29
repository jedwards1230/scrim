// Package credstore is the CLI's per-hub credential store: the device token
// `scrim login` obtained for each hub, kept in one owner-only JSON file under
// the user config dir so `scrim push` and `scrim mcp --hub` (stdio) can find
// it. One credential per hub, keyed by the hub's normalized URL.
//
// There is deliberately no OS keyring (the minimal-dependency rule, #184). The
// file's protection is its permissions: it is written 0600 inside a 0700
// directory, and a file whose mode has grown looser is REFUSED rather than
// read, because a secret that other users could read may already have been
// read (config.RequireOwnerOnly). Writes are atomic: a temp file in the same
// directory, fsynced, then renamed over the old one, so a reader sees the old
// file or the new one, never a torn one.
//
// Writers take turns through a lock file next to the store, so two `scrim
// login`s at once each see the other's credential and none is lost.
package credstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/filelock"
)

// fileName is the store's file under the scrim config dir.
const fileName = "credentials.json"

// fileVersion is the on-disk format version.
const fileVersion = 1

// Credential is what the store keeps for one hub. Token is the device's raw
// secret; the rest is what `scrim login` learned about it, for `scrim whoami`
// to show without a round trip when the hub is unreachable.
type Credential struct {
	Token      string `json:"token"`
	DeviceID   string `json:"device_id,omitempty"`
	DeviceName string `json:"device_name,omitempty"`
	Account    string `json:"account,omitempty"`
	Subject    string `json:"subject,omitempty"`
	// Source is SourceBrowser for a device the login itself made. Empty for a
	// token the person supplied, or an entry from before this was recorded.
	Source       string    `json:"source,omitempty"`
	LoggedInAt   time.Time `json:"logged_in_at"`
	DeviceExpiry time.Time `json:"device_expires_at,omitzero"`
}

// SourceBrowser marks a device made by a browser login on this machine, which
// nothing else has the token of.
const SourceBrowser = "browser"

// file is the on-disk shape.
type file struct {
	Version int                   `json:"version"`
	Hubs    map[string]Credential `json:"hubs"`
}

// DefaultPath is the store's location: <user config dir>/scrim/credentials.json
// (os.UserConfigDir: $XDG_CONFIG_HOME or ~/.config on Linux, ~/Library/Application
// Support on macOS).
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locating the user config dir: %w", err)
	}
	return filepath.Join(dir, "scrim", fileName), nil
}

// NormalizeHubURL is the key a hub's credential is stored under: scheme and
// host lowercased, the scheme's default port dropped, no trailing slash, no
// query or fragment. A path prefix (a hub served under /scrim) is kept.
// Anything but an absolute http(s) URL with a host is an error.
func NormalizeHubURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("parsing hub URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("hub URL %q must be http:// or https://", raw)
	}
	if u.Host == "" {
		return "", fmt.Errorf("hub URL %q has no host", raw)
	}
	if u.User != nil {
		return "", fmt.Errorf("hub URL %q must not carry credentials", raw)
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host + strings.TrimRight(u.EscapedPath(), "/"), nil
}

// Store is the credential file at one path.
type Store struct {
	path string
	// ownsDir is set for the default location, whose scrim/ directory is the
	// store's own and is hardened to owner-only. A path given explicitly may
	// sit in a directory the store has no business changing ($HOME, /tmp), so
	// that directory is only created (0700) when missing, never chmodded.
	ownsDir bool
}

// Open returns the store at path ("" for DefaultPath). Nothing is read until
// it is used.
func Open(path string) (*Store, error) {
	if path == "" {
		p, err := DefaultPath()
		if err != nil {
			return nil, err
		}
		return &Store{path: p, ownsDir: true}, nil
	}
	return &Store{path: path}, nil
}

// prepareDir makes sure the store's directory exists: the default one is
// created and hardened to owner-only, an explicitly chosen one is created
// 0700 if missing and otherwise left exactly as it is.
func (s *Store) prepareDir() (string, error) {
	dir := filepath.Dir(s.path)
	if s.ownsDir {
		if err := config.HardenDir(dir); err != nil {
			return "", fmt.Errorf("credential store: %w", err)
		}
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("credential store: creating %s: %w", dir, err)
	}
	return dir, nil
}

// CheckWritable fails if a later Put could not write the store: an unreadable
// or loosened existing file, or a directory the store cannot create or create
// files in. `scrim login` calls it before signing in, so a person is not
// signed in (and a device minted) for a credential that then cannot be kept.
func (s *Store) CheckWritable() error {
	if _, err := s.load(); err != nil {
		return err
	}
	dir, err := s.prepareDir()
	if err != nil {
		return err
	}
	probe, err := os.CreateTemp(dir, "."+fileName+".probe-*")
	if err != nil {
		return fmt.Errorf("credential store: %s is not writable: %w", dir, err)
	}
	name := probe.Name()
	_ = probe.Close()
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("credential store: removing probe file: %w", err)
	}
	return nil
}

// Path is the file the store reads and writes.
func (s *Store) Path() string { return s.path }

// load reads the file. A missing file is an empty store; one with looser
// permissions than owner-only, or that does not parse, is an error.
func (s *Store) load() (file, error) {
	f := file{Version: fileVersion, Hubs: map[string]Credential{}}
	if _, err := os.Stat(s.path); errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err := config.RequireOwnerOnly(s.path); err != nil {
		return f, fmt.Errorf("credential store: %w", err)
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return f, fmt.Errorf("credential store: reading %s: %w", s.path, err)
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return f, fmt.Errorf("credential store: %s is not valid JSON: %w", s.path, err)
	}
	if f.Version != fileVersion {
		return f, fmt.Errorf("credential store: %s has unsupported version %d", s.path, f.Version)
	}
	if f.Hubs == nil {
		f.Hubs = map[string]Credential{}
	}
	return f, nil
}

// Get returns the credential stored for hubURL.
func (s *Store) Get(hubURL string) (Credential, bool, error) {
	key, err := NormalizeHubURL(hubURL)
	if err != nil {
		return Credential{}, false, err
	}
	f, err := s.load()
	if err != nil {
		return Credential{}, false, err
	}
	c, ok := f.Hubs[key]
	return c, ok, nil
}

// Hubs lists the hubs with a stored credential, sorted.
func (s *Store) Hubs() ([]string, error) {
	f, err := s.load()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(f.Hubs))
	for k := range f.Hubs {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// lock makes writers take turns. It covers the read as well as the write.
func (s *Store) lock() (release func(), err error) {
	if _, err := s.prepareDir(); err != nil {
		return nil, err
	}
	release, err = filelock.Lock(context.Background(), s.path+".lock")
	if err != nil {
		return nil, fmt.Errorf("credential store: %w", err)
	}
	return release, nil
}

// Put stores c for hubURL and returns the credential it replaced, if any.
func (s *Store) Put(hubURL string, c Credential) (old Credential, replaced bool, err error) {
	if c.Token == "" {
		return Credential{}, false, errors.New("credential store: refusing to store an empty token")
	}
	key, err := NormalizeHubURL(hubURL)
	if err != nil {
		return Credential{}, false, err
	}
	release, err := s.lock()
	if err != nil {
		return Credential{}, false, err
	}
	defer release()
	f, err := s.load()
	if err != nil {
		return Credential{}, false, err
	}
	old, replaced = f.Hubs[key]
	f.Hubs[key] = c
	if err := s.save(f); err != nil {
		return Credential{}, false, err
	}
	return old, replaced, nil
}

// Delete removes hubURL's credential if it is still the one with token,
// reporting whether it was. A login that finished meanwhile is kept.
func (s *Store) Delete(hubURL, token string) (bool, error) {
	key, err := NormalizeHubURL(hubURL)
	if err != nil {
		return false, err
	}
	release, err := s.lock()
	if err != nil {
		return false, err
	}
	defer release()
	f, err := s.load()
	if err != nil {
		return false, err
	}
	if c, ok := f.Hubs[key]; !ok || c.Token != token {
		return false, nil
	}
	delete(f.Hubs, key)
	return true, s.save(f)
}

// save writes f atomically: an owner-only temp file in the same directory,
// fsynced, renamed over the old file, then the directory fsynced so the rename
// itself survives a crash.
func (s *Store) save(f file) error {
	f.Version = fileVersion
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("credential store: encoding: %w", err)
	}
	dir, err := s.prepareDir()
	if err != nil {
		return err
	}
	// CreateTemp opens the file 0600, so the secret is never on disk with a
	// looser mode, not even before the rename.
	tmp, err := os.CreateTemp(dir, "."+fileName+".tmp-*")
	if err != nil {
		return fmt.Errorf("credential store: creating temp file: %w", err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("credential store: writing: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("credential store: syncing: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("credential store: closing: %w", err)
	}
	// CreateTemp made the file 0600, so this normally passes. It fails the write
	// on a filesystem that does not honor mode bits, before the file becomes the
	// store.
	if err := config.RequireOwnerOnly(tmpName); err != nil {
		return fmt.Errorf("credential store: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("credential store: replacing %s: %w", s.path, err)
	}
	committed = true
	syncDir(dir)
	return nil
}

// syncDir fsyncs dir so a rename into it is durable. Best-effort: the
// rename has already happened either way.
func syncDir(dir string) {
	d, err := os.Open(dir) //nolint:gosec // G304: the store's own directory
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
