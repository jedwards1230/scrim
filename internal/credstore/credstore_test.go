package credstore

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNormalizeHubURL(t *testing.T) {
	tests := []struct {
		in, want string
		wantErr  bool
	}{
		{in: "https://Scrim.Example.com/", want: "https://scrim.example.com"},
		{in: "https://scrim.example.com:443", want: "https://scrim.example.com"},
		{in: "http://scrim.example.com:80/", want: "http://scrim.example.com"},
		{in: "http://127.0.0.1:7788", want: "http://127.0.0.1:7788"},
		{in: "HTTP://[::1]:7788/", want: "http://[::1]:7788"},
		{in: "https://example.com/scrim/?x=1#f", want: "https://example.com/scrim"},
		{in: "  https://example.com  ", want: "https://example.com"},
		{in: "ftp://example.com", wantErr: true},
		{in: "example.com", wantErr: true},
		{in: "https://", wantErr: true},
		{in: "https://user:pw@example.com", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := NormalizeHubURL(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("NormalizeHubURL(%q) err = %v, wantErr %v", tt.in, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("NormalizeHubURL(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "scrim", fileName))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestTwoHubsTwoCredentials: each hub keeps its own credential, keyed by the
// normalized URL, and removing one leaves the other.
func TestTwoHubsTwoCredentials(t *testing.T) {
	s := newStore(t)
	if err := s.Put("https://a.example/", Credential{Token: "tok-a", Account: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Put("http://127.0.0.1:7788", Credential{Token: "tok-b"}); err != nil {
		t.Fatal(err)
	}
	a, ok, err := s.Get("HTTPS://A.EXAMPLE:443")
	if err != nil || !ok || a.Token != "tok-a" || a.Account != "alice@example.com" {
		t.Fatalf("Get(a) = %+v, %v, %v", a, ok, err)
	}
	b, ok, err := s.Get("http://127.0.0.1:7788/")
	if err != nil || !ok || b.Token != "tok-b" {
		t.Fatalf("Get(b) = %+v, %v, %v", b, ok, err)
	}
	hubs, err := s.Hubs()
	if err != nil || len(hubs) != 2 {
		t.Fatalf("Hubs() = %v, %v; want two", hubs, err)
	}

	removed, err := s.Delete("https://a.example")
	if err != nil || !removed {
		t.Fatalf("Delete(a) = %v, %v", removed, err)
	}
	if _, ok, _ := s.Get("https://a.example"); ok {
		t.Error("a still stored after Delete")
	}
	if _, ok, _ := s.Get("http://127.0.0.1:7788"); !ok {
		t.Error("b lost when a was deleted")
	}
	removed, err = s.Delete("https://a.example")
	if err != nil || removed {
		t.Errorf("second Delete(a) = %v, %v; want false, nil", removed, err)
	}
}

func TestMissingFileIsEmpty(t *testing.T) {
	s := newStore(t)
	if _, ok, err := s.Get("https://a.example"); err != nil || ok {
		t.Fatalf("Get on a missing file = %v, %v; want not found, no error", ok, err)
	}
}

// TestFileModeEnforced: the store is written 0600 in a 0700 dir, and a file
// whose mode has grown looser is refused for reads AND writes (a write would
// otherwise read it first and carry its secrets forward).
func TestFileModeEnforced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no mode bits; the store applies the owner-only DACL instead")
	}
	s := newStore(t)
	if err := s.Put("https://a.example", Credential{Token: "tok-a"}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("store file mode = %#o, want 0600", perm)
	}
	di, err := os.Stat(filepath.Dir(s.Path()))
	if err != nil {
		t.Fatal(err)
	}
	if perm := di.Mode().Perm(); perm != 0o700 {
		t.Errorf("store dir mode = %#o, want 0700", perm)
	}

	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o660, 0o700} {
		if err := os.Chmod(s.Path(), mode); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Get("https://a.example"); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("Get with mode %#o: err = %v, want a refusal naming chmod 600", mode, err)
		}
		if err := s.Put("https://b.example", Credential{Token: "tok-b"}); err == nil {
			t.Errorf("Put with mode %#o succeeded, want a refusal", mode)
		}
	}
	if err := os.Chmod(s.Path(), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, ok, err := s.Get("https://a.example"); err != nil || !ok || c.Token != "tok-a" {
		t.Errorf("Get after chmod 600 = %+v, %v, %v", c, ok, err)
	}
	// Owner-read-only is tighter than 0600 and fine to read.
	if err := os.Chmod(s.Path(), 0o400); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Get("https://a.example"); err != nil || !ok {
		t.Errorf("Get with mode 0400 = %v, %v; want accepted", ok, err)
	}
}

// TestAtomicWriteLeavesNoTempFiles: a save renames its temp file into place.
func TestAtomicWriteLeavesNoTempFiles(t *testing.T) {
	s := newStore(t)
	for i := range 3 {
		if err := s.Put("https://a.example", Credential{Token: "tok-" + string(rune('a'+i))}); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(s.Path()))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != fileName {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("store dir holds %v, want only %s", names, fileName)
	}
}

func TestCorruptFileIsAnError(t *testing.T) {
	s := newStore(t)
	if err := os.MkdirAll(filepath.Dir(s.Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Get("https://a.example"); err == nil {
		t.Error("Get on a corrupt file succeeded, want an error")
	}
	if err := s.Put("https://a.example", Credential{Token: "x"}); err == nil {
		t.Error("Put over a corrupt file succeeded, want an error (it must not be overwritten)")
	}
}

func TestPutRefusesEmptyToken(t *testing.T) {
	if err := newStore(t).Put("https://a.example", Credential{}); err == nil {
		t.Error("Put with an empty token succeeded")
	}
}

func TestDefaultPathHonorsXDGConfigHome(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("XDG_CONFIG_HOME is the Linux config dir")
	}
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	got, err := DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "scrim", fileName); got != want {
		t.Errorf("DefaultPath() = %q, want %q", got, want)
	}
}
