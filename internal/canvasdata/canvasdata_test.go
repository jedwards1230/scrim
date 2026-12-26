package canvasdata

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var (
	shared = Bucket{Scope: Shared}
	alice  = Bucket{Scope: Viewer, Viewer: "sub:alice"}
	bob    = Bucket{Scope: Viewer, Viewer: "sub:bob"}
)

func mustSet(t *testing.T, s *Store, id string, b Bucket, key, value string) {
	t.Helper()
	if _, err := s.Bind(id, b).Set(key, []byte(value), WriteOptions{}); err != nil {
		t.Fatalf("Set(%s, %v, %s): %v", id, b, key, err)
	}
}

func get(t *testing.T, s *Store, id string, b Bucket, key string) (string, bool) {
	t.Helper()
	v, ok, err := s.Bind(id, b).Get(key)
	if err != nil {
		t.Fatalf("Get(%s, %v, %s): %v", id, b, key, err)
	}
	return string(v.RawMessage), ok
}

// deny returns an Authorize that refuses with err.
func deny(err error) Authorize { return func() (string, error) { return "", err } }

// via returns an Authorize that admits through share link link.
func via(link string) Authorize { return func() (string, error) { return link, nil } }

func dataFile(meta, id string) string { return filepath.Join(meta, DirName, id+".json") }

func writeRaw(t *testing.T, meta, id, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(meta, DirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dataFile(meta, id), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A value accepted on write must survive the strict read path unchanged.
func FuzzNormalizeValue(f *testing.F) {
	for _, seed := range []string{`{"z": [1.25e-3, true, null], "a": "<&>"}`, `"\ud83d\ude00"`, `{"a":1,"\u0061":2}`, `1e400`, `"\ud800"`} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		canonical, err := normalizeValue(raw)
		if err != nil {
			if !errors.Is(err, ErrInvalidValue) {
				t.Fatal(err)
			}
			return
		}
		again, err := normalizeValue(canonical)
		if err != nil || !bytes.Equal(canonical, again) {
			t.Fatalf("canonical value changed on reload: %q -> %q (%v)", canonical, again, err)
		}
	})
}

func TestMissingFileIsEmpty(t *testing.T) {
	s := New(t.TempDir())
	if _, ok := get(t, s, "demo", shared, "k"); ok {
		t.Fatal("Get on a canvas with no data file found a value")
	}
	keys, err := s.Bind("demo", alice).List()
	if err != nil || len(keys) != 0 {
		t.Fatalf("List = %v, %v; want empty, nil", keys, err)
	}
}

func TestRoundTripPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	mustSet(t, s, "demo", shared, "title", `{ "b" : [1, 2], "a": "<x>" }`)
	mustSet(t, s, "demo", alice, "theme", `"dark"`)

	s2 := New(dir) // a hub restart: nothing in memory
	if v, ok := get(t, s2, "demo", shared, "title"); !ok || v != `{"a":"\u003cx\u003e","b":[1,2]}` {
		t.Fatalf("shared title after restart = %q, %v; want the canonical value", v, ok)
	}
	if v, ok := get(t, s2, "demo", alice, "theme"); !ok || v != `"dark"` {
		t.Fatalf("alice theme after restart = %q, %v", v, ok)
	}
}

// TestDocumentIsVersioned pins the on-disk shape: a format version, and viewer
// scopes under their typed key.
func TestDocumentIsVersioned(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	if _, err := s.Bind("demo", alice).Set("k", []byte(`2`), WriteOptions{Authorize: via("Lnk_1")}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dataFile(meta, "demo"))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"v":1,"shared":{"k":1},"viewers":{"sub:alice":{"data":{"k":2},"links":["Lnk_1"]}}}`
	if string(data) != want {
		t.Fatalf("data file = %s\nwant        %s", data, want)
	}
}

func TestScopesAndCanvasesAreIsolated(t *testing.T) {
	s := New(t.TempDir())
	mustSet(t, s, "a", shared, "k", `"a-shared"`)
	mustSet(t, s, "a", alice, "k", `"a-alice"`)
	mustSet(t, s, "b", shared, "k", `"b-shared"`)

	cases := []struct {
		id     string
		b      Bucket
		want   string
		wantOK bool
	}{
		{"a", shared, `"a-shared"`, true},
		{"a", alice, `"a-alice"`, true},
		{"a", bob, "", false},
		{"b", shared, `"b-shared"`, true},
		{"b", alice, "", false},
		{"c", shared, "", false},
	}
	for _, c := range cases {
		if v, ok := get(t, s, c.id, c.b, "k"); v != c.want || ok != c.wantOK {
			t.Errorf("Get(%s, %v) = %q, %v; want %q, %v", c.id, c.b, v, ok, c.want, c.wantOK)
		}
	}
}

func TestCorruptFileFailsClosedForThatCanvasOnly(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "good", shared, "k", `1`)
	writeRaw(t, meta, "bad", "{not json")

	s = New(meta)
	if _, _, err := s.Bind("bad", shared).Get("k"); !IsUnavailable(err) {
		t.Fatalf("Get on a corrupt file err = %v, want the fail-closed error", err)
	}
	if _, err := s.Bind("bad", shared).Set("k", []byte(`2`), WriteOptions{}); !IsUnavailable(err) {
		t.Fatalf("Set on a corrupt file err = %v, want the fail-closed error", err)
	}
	// The corrupt file was not overwritten by the refused write.
	if data, _ := os.ReadFile(dataFile(meta, "bad")); string(data) != "{not json" {
		t.Fatalf("corrupt file was rewritten to %q", data)
	}
	if v, ok := get(t, s, "good", shared, "k"); !ok || v != "1" {
		t.Fatalf("an unrelated canvas was affected: %q, %v", v, ok)
	}

	// Purging the canvas's data is the recovery: the error clears with the file.
	if err := s.Purge("bad"); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if _, ok := get(t, s, "bad", shared, "k"); ok {
		t.Fatal("data survived Purge")
	}
}

// TestLoadRevalidates proves a file on disk is held to the API's grammar and
// caps: anything Set would refuse, the loader refuses too (fail closed).
func TestLoadRevalidates(t *testing.T) {
	big := `"` + strings.Repeat("x", MaxValueBytes-2) + `"`
	var overShared strings.Builder
	overShared.WriteString(`{"v":1,"shared":{`)
	for i := range MaxSharedBytes/MaxValueBytes + 1 {
		if i > 0 {
			overShared.WriteString(",")
		}
		overShared.WriteString(`"k` + itoa(i) + `":` + big)
	}
	overShared.WriteString(`}}`)

	cases := map[string]string{
		"no version":          `{"shared":{"k":1}}`,
		"future version":      `{"v":2,"shared":{"k":1}}`,
		"unknown field":       `{"v":1,"shared":{"k":1},"extra":true}`,
		"duplicate key":       `{"v":1,"shared":{"k":1,"k":2}}`,
		"duplicate top key":   `{"v":1,"shared":{"k":1},"shared":{"k":2}}`,
		"non-canonical value": `{"v":1,"shared":{"k":{"b":1,"a":2}}}`,
		"unescaped html":      `{"v":1,"shared":{"k":"<script>"}}`,
		"bad key":             `{"v":1,"shared":{"../k":1}}`,
		"untyped viewer":      `{"v":1,"viewers":{"alice@example.com":{"data":{"k":1}}}}`,
		"null viewer":         `{"v":1,"viewers":{"sub:alice":null}}`,
		"bad link":            `{"v":1,"viewers":{"sub:alice":{"data":{"k":1},"links":["a/b"]}}}`,
		"lone surrogate":      `{"v":1,"shared":{"k":"\ud800"}}`,
		"out of range":        `{"v":1,"shared":{"k":1e400}}`,
		"too deep":            `{"v":1,"shared":{"k":` + strings.Repeat("[", MaxValueDepth+1) + strings.Repeat("]", MaxValueDepth+1) + `}}`,
		"over shared cap":     overShared.String(),
		"trailing data":       `{"v":1,"shared":{"k":1}} {}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			meta := t.TempDir()
			writeRaw(t, meta, "demo", content)
			if _, _, err := New(meta).Bind("demo", shared).Get("k"); !IsUnavailable(err) {
				t.Fatalf("Get err = %v, want the fail-closed error", err)
			}
		})
	}
	t.Run("valid document loads", func(t *testing.T) {
		meta := t.TempDir()
		writeRaw(t, meta, "demo", `{"v":1,"shared":{"k":{"a":2,"b":1}},"viewers":{"sub:alice":{"data":{"k":1},"links":["Lnk_1"]}}}`)
		if v, ok := get(t, New(meta), "demo", alice, "k"); !ok || v != "1" {
			t.Fatalf("Get = %q, %v", v, ok)
		}
	})
}

// TestUnreadableFileIsTransient proves a read error fails the request without
// sticking: once the file is readable again, so is the canvas's data.
func TestUnreadableFileIsTransient(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	meta := t.TempDir()
	writeRaw(t, meta, "flaky", `{"v":1,"shared":{"k":1}}`)
	p := dataFile(meta, "flaky")
	if err := os.Chmod(p, 0o000); err != nil {
		t.Fatal(err)
	}
	s := New(meta)
	if _, _, err := s.Bind("flaky", shared).Get("k"); !IsUnavailable(err) {
		t.Fatalf("Get on an unreadable file err = %v, want the fail-closed error", err)
	}
	if _, err := s.Bind("flaky", shared).Set("k", []byte(`2`), WriteOptions{}); !IsUnavailable(err) {
		t.Fatalf("Set on an unreadable file err = %v, want the fail-closed error", err)
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if v, ok := get(t, s, "flaky", shared, "k"); !ok || v != "1" {
		t.Fatalf("after the file became readable Get = %q, %v; want the stored 1", v, ok)
	}
}

func TestValidation(t *testing.T) {
	s := New(t.TempDir())
	cases := []struct {
		name    string
		b       Bucket
		key     string
		value   string
		wantErr error
	}{
		{"ok", shared, "a.b:c-d_e", `1`, nil},
		{"empty key", shared, "", `1`, ErrInvalidKey},
		{"dot key", shared, ".", `1`, ErrInvalidKey},
		{"dotdot key", shared, "..", `1`, ErrInvalidKey},
		{"slash key", shared, "a/b", `1`, ErrInvalidKey},
		{"space key", shared, "a b", `1`, ErrInvalidKey},
		{"long key", shared, strings.Repeat("k", MaxKeyLen+1), `1`, ErrInvalidKey},
		{"max key", shared, strings.Repeat("k", MaxKeyLen), `1`, nil},
		{"bad scope", Bucket{Scope: "global"}, "k", `1`, ErrInvalidScope},
		{"viewer without viewer", Bucket{Scope: Viewer}, "k", `1`, ErrInvalidScope},
		{"untyped viewer", Bucket{Scope: Viewer, Viewer: "alice@example.com"}, "k", `1`, ErrInvalidScope},
		{"viewer with space", Bucket{Scope: Viewer, Viewer: "sub:a b"}, "k", `1`, ErrInvalidScope},
		{"not json", shared, "k", `{`, ErrInvalidValue},
		{"empty value", shared, "k", ``, ErrInvalidValue},
		{"two values", shared, "k", `1 2`, ErrInvalidValue},
		{"too large", shared, "k", `"` + strings.Repeat("x", MaxValueBytes) + `"`, ErrValueTooLarge},
		{"max depth", shared, "k", strings.Repeat("[", MaxValueDepth) + strings.Repeat("]", MaxValueDepth), nil},
		{"too deep", shared, "k", strings.Repeat("[", MaxValueDepth+1) + strings.Repeat("]", MaxValueDepth+1), ErrInvalidValue},
		{"too deep objects", shared, "k", strings.Repeat(`{"a":`, MaxValueDepth+1) + `1` + strings.Repeat("}", MaxValueDepth+1), ErrInvalidValue},
		{"brackets in strings are not depth", shared, "k", `"\"` + strings.Repeat("[{", 100) + `"`, nil},
		{"duplicate key", shared, "k", `{"a":1,"a":2}`, ErrInvalidValue},
		{"nested duplicate key", shared, "k", `[{"x":{"a":1,"a":1}}]`, ErrInvalidValue},
		{"same key in sibling objects", shared, "k", `[{"a":1},{"a":1}]`, nil},
		{"number out of range", shared, "k", `1e400`, ErrInvalidValue},
		{"negative out of range", shared, "k", `[-1e309]`, ErrInvalidValue},
		{"big but in range", shared, "k", `1.7e308`, nil},
		{"lone high surrogate", shared, "k", `"\ud800"`, ErrInvalidValue},
		{"lone low surrogate", shared, "k", `"\udc00"`, ErrInvalidValue},
		{"high then non-low", shared, "k", `"\ud800\u0041"`, ErrInvalidValue},
		{"lone surrogate in a key", shared, "k", `{"\ud83d":1}`, ErrInvalidValue},
		{"surrogate pair", shared, "k", `"\ud83d\ude00"`, nil},
		{"escaped backslash then u", shared, "k", `"\\ud800"`, nil},
		{"invalid utf-8", shared, "k", "\"\xff\"", ErrInvalidValue},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := s.Bind("demo", c.b).Set(c.key, []byte(c.value), WriteOptions{})
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("Set err = %v, want %v", err, c.wantErr)
			}
		})
	}
	if _, err := s.Bind("../x", shared).Set("k", []byte(`1`), WriteOptions{}); err == nil {
		t.Fatal("Set accepted an invalid canvas id")
	}
}

// TestValuesAreCanonical proves two spellings of one value store identically.
func TestValuesAreCanonical(t *testing.T) {
	s := New(t.TempDir())
	mustSet(t, s, "demo", shared, "a", ` { "z": 1, "a": [ true, null, 1.50 ] , "h":"<&>"} `)
	mustSet(t, s, "demo", shared, "b", `{"a":[true,null,1.50],"h":"\u003c\u0026\u003e","z":1}`)
	a, _ := get(t, s, "demo", shared, "a")
	b, _ := get(t, s, "demo", shared, "b")
	if a != b || a != `{"a":[true,null,1.50],"h":"\u003c\u0026\u003e","z":1}` {
		t.Fatalf("canonical forms differ or are wrong:\n a=%s\n b=%s", a, b)
	}
}

func TestQuotas(t *testing.T) {
	big := `"` + strings.Repeat("x", MaxValueBytes-2) + `"`

	t.Run("keys per bucket", func(t *testing.T) {
		s := New(t.TempDir())
		for i := range MaxKeysPerBucket {
			mustSet(t, s, "demo", shared, "k"+itoa(i), `1`)
		}
		if _, err := s.Bind("demo", shared).Set("one-more", []byte(`1`), WriteOptions{}); !errors.Is(err, ErrQuota) {
			t.Fatalf("key %d err = %v, want ErrQuota", MaxKeysPerBucket+1, err)
		}
		// Overwriting an existing key is not a new key.
		mustSet(t, s, "demo", shared, "k0", `2`)
		// The cap is per bucket: a viewer is unaffected.
		mustSet(t, s, "demo", alice, "one-more", `1`)
	})

	t.Run("shared bytes", func(t *testing.T) {
		s := New(t.TempDir())
		n := MaxSharedBytes / (MaxValueBytes + 2)
		for i := range n {
			mustSet(t, s, "demo", shared, "b"+itoa(i), big)
		}
		if _, err := s.Bind("demo", shared).Set("overflow", []byte(big), WriteOptions{}); !errors.Is(err, ErrQuota) {
			t.Fatalf("shared overflow err = %v, want ErrQuota", err)
		}
		// Shrinking a value always fits.
		mustSet(t, s, "demo", shared, "b0", `1`)
	})

	t.Run("bytes per viewer", func(t *testing.T) {
		s := New(t.TempDir())
		half := `"` + strings.Repeat("x", MaxViewerBytes/2) + `"`
		mustSet(t, s, "demo", alice, "a", half)
		if _, err := s.Bind("demo", alice).Set("b", []byte(half), WriteOptions{}); !errors.Is(err, ErrQuota) {
			t.Fatalf("viewer overflow err = %v, want ErrQuota", err)
		}
		// Another viewer has its own allowance.
		mustSet(t, s, "demo", bob, "b", half)
	})

	// Viewers filling their scopes can never lock the owner out of the shared
	// one: the two are budgeted apart.
	t.Run("viewers cannot exhaust shared", func(t *testing.T) {
		s := New(t.TempDir())
		chunk := `"` + strings.Repeat("x", MaxViewerBytes-200) + `"`
		var err error
		viewers := 0
		for ; err == nil && viewers < 1000; viewers++ {
			_, err = s.Bind("demo", Bucket{Scope: Viewer, Viewer: "sub:v" + itoa(viewers)}).Set("k", []byte(chunk), WriteOptions{})
		}
		if !errors.Is(err, ErrQuota) || !strings.Contains(err.Error(), "all viewers") {
			t.Fatalf("viewers overflow err = %v, want the all-viewers ErrQuota", err)
		}
		if viewers > MaxViewersBytes/(MaxViewerBytes-200)+1 {
			t.Fatalf("%d viewers fit, over the %d-byte viewers cap", viewers, MaxViewersBytes)
		}
		for i := range MaxSharedBytes / (MaxValueBytes + 2) {
			mustSet(t, s, "demo", shared, "s"+itoa(i), big)
		}
	})
}

func TestAuthorizeRefusalWritesNothing(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	refused := errors.New("denied")
	if _, err := s.Bind("demo", shared).Set("k", []byte(`2`), WriteOptions{Authorize: deny(refused)}); !errors.Is(err, refused) {
		t.Fatalf("Set err = %v, want the authorize error", err)
	}
	if _, err := s.Bind("demo", shared).Delete("k", WriteOptions{Authorize: deny(refused)}); !errors.Is(err, refused) {
		t.Fatalf("Delete err = %v, want the authorize error", err)
	}
	// A refused delete of a MISSING key is refused too, not a silent no-op.
	if _, err := s.Bind("demo", shared).Delete("missing", WriteOptions{Authorize: deny(refused)}); !errors.Is(err, refused) {
		t.Fatalf("Delete(missing) err = %v, want the authorize error", err)
	}
	if err := s.PurgeViewers("demo", func() error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("PurgeViewers err = %v, want the authorize error", err)
	}
	if v, _ := get(t, New(meta), "demo", shared, "k"); v != "1" {
		t.Fatalf("value after refused writes = %q, want 1", v)
	}
}

func TestDeleteKeyAndPurge(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	mustSet(t, s, "demo", alice, "k", `1`)

	removed, err := s.Bind("demo", shared).Delete("k", WriteOptions{})
	if err != nil || !removed {
		t.Fatalf("Delete = %v, %v; want true, nil", removed, err)
	}
	if removed, _ := s.Bind("demo", shared).Delete("k", WriteOptions{}); removed {
		t.Fatal("second Delete reported a removal")
	}

	if err := s.Purge("demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dataFile(meta, "demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("data file still present after Purge: %v", err)
	}
	if _, ok := get(t, New(meta), "demo", alice, "k"); ok {
		t.Fatal("viewer data survived Purge")
	}
}

// TestPurgeViewersKeepsShared proves the owner's quota-freeing purge clears
// every viewer scope and nothing else.
func TestPurgeViewersKeepsShared(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	mustSet(t, s, "demo", alice, "k", `2`)
	mustSet(t, s, "demo", bob, "k", `3`)
	if err := s.PurgeViewers("demo", nil); err != nil {
		t.Fatal(err)
	}
	s = New(meta)
	if v, ok := get(t, s, "demo", shared, "k"); !ok || v != "1" {
		t.Fatalf("shared after PurgeViewers = %q, %v", v, ok)
	}
	for _, b := range []Bucket{alice, bob} {
		if _, ok := get(t, s, "demo", b, "k"); ok {
			t.Fatalf("%s survived PurgeViewers", b.Viewer)
		}
	}
}

// TestReconcileViewers proves a viewer's scope is dropped exactly when keep
// says so, and that keep sees the links recorded with it.
func TestReconcileViewers(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	if _, err := s.Bind("demo", alice).Set("k", []byte(`1`), WriteOptions{Authorize: via("L1")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Bind("demo", alice).Set("k2", []byte(`1`), WriteOptions{Authorize: via("L2")}); err != nil {
		t.Fatal(err)
	}
	mustSet(t, s, "demo", bob, "k", `1`)
	mustSet(t, s, "demo", shared, "k", `1`)

	seen := map[string][]string{}
	err := s.ReconcileViewers("demo", func(viewer string, links []string) bool {
		seen[viewer] = links
		return viewer == "sub:bob"
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(seen["sub:alice"], []string{"L1", "L2"}) || len(seen["sub:bob"]) != 0 {
		t.Fatalf("keep saw links %v", seen)
	}
	s = New(meta)
	if _, ok := get(t, s, "demo", alice, "k"); ok {
		t.Fatal("a dropped viewer's data survived")
	}
	if _, ok := get(t, s, "demo", bob, "k"); !ok {
		t.Fatal("a kept viewer's data was dropped")
	}
	if _, ok := get(t, s, "demo", shared, "k"); !ok {
		t.Fatal("ReconcileViewers touched the shared scope")
	}
}

func TestLinksAreBounded(t *testing.T) {
	s := New(t.TempDir())
	for i := range maxLinksPerViewer + 5 {
		if _, err := s.Bind("demo", alice).Set("k", []byte(`1`), WriteOptions{Authorize: via("L" + itoa(i))}); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	_ = s.ReconcileViewers("demo", func(_ string, links []string) bool { got = links; return true })
	if len(got) != maxLinksPerViewer || got[len(got)-1] != "L"+itoa(maxLinksPerViewer+4) {
		t.Fatalf("links = %v, want the newest %d", got, maxLinksPerViewer)
	}
}

func TestLastKeyRemovesFile(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", alice, "k", `1`)
	if _, err := s.Bind("demo", alice).Delete("k", WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dataFile(meta, "demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty canvas data left a file behind: %v", err)
	}
}

func TestFileIsOwnerOnly(t *testing.T) {
	meta := t.TempDir()
	mustSet(t, New(meta), "demo", alice, "k", `1`)
	fi, err := os.Stat(dataFile(meta, "demo"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("data file mode = %o, want 600", perm)
	}
}

// TestWritesAreSynced proves a write fsyncs the file before renaming it into
// place and then the directory, so an acknowledged write survives a crash.
func TestWritesAreSynced(t *testing.T) {
	var synced []string
	orig := fsync
	fsync = func(f *os.File) error {
		synced = append(synced, filepath.Base(f.Name()))
		return orig(f)
	}
	t.Cleanup(func() { fsync = orig })

	mustSet(t, New(t.TempDir()), "demo", shared, "k", `1`)
	if len(synced) != 2 || !strings.HasSuffix(synced[0], ".tmp") || synced[1] != DirName {
		t.Fatalf("synced %v, want the temp file then %s", synced, DirName)
	}
}

// TestPurgeIsSynced proves a purge's removal is made durable, as write()'s
// rename is: a crash after it must not bring the old data back (#202 review).
func TestPurgeIsSynced(t *testing.T) {
	s := New(t.TempDir())
	mustSet(t, s, "demo", shared, "k", `1`)
	var synced []string
	orig := fsync
	fsync = func(f *os.File) error {
		synced = append(synced, filepath.Base(f.Name()))
		return orig(f)
	}
	t.Cleanup(func() { fsync = orig })

	if err := s.Purge("demo"); err != nil {
		t.Fatal(err)
	}
	if len(synced) != 1 || synced[0] != DirName {
		t.Fatalf("Purge synced %v, want %s", synced, DirName)
	}
}

func TestCleanTempRemovesOnlyTempFiles(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	stray := filepath.Join(meta, DirName, ".demo-123.json.tmp")
	if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.CleanTemp(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stray); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("CleanTemp left a temp file behind")
	}
	if _, ok := get(t, New(meta), "demo", shared, "k"); !ok {
		t.Fatal("CleanTemp touched a canvas's data")
	}
}

// TestClearForCreate proves a new canvas never inherits data left under its id
// -- and that the leftover is moved aside, not destroyed.
func TestClearForCreate(t *testing.T) {
	meta := t.TempDir()
	mustSet(t, New(meta), "demo", alice, "k", `"stale"`)

	s := New(meta) // a restart: the old canvas was removed out of band
	if err := s.ClearForCreate("demo"); err != nil {
		t.Fatal(err)
	}
	if _, ok := get(t, s, "demo", alice, "k"); ok {
		t.Fatal("a new canvas inherited the old one's data")
	}
	moved, err := filepath.Glob(filepath.Join(meta, DirName, OrphanedDirName, "demo.*.json"))
	if err != nil || len(moved) != 1 {
		t.Fatalf("leftover data not moved aside: %v %v", moved, err)
	}
	if data, _ := os.ReadFile(moved[0]); !strings.Contains(string(data), `"stale"`) {
		t.Fatalf("moved-aside data = %q", data)
	}
	// No data is a no-op.
	if err := s.ClearForCreate("other"); err != nil {
		t.Fatal(err)
	}
	// A corrupt leftover clears too (and the canvas is usable again).
	writeRaw(t, meta, "bad", "{")
	if _, _, err := s.Bind("bad", shared).Get("k"); !IsUnavailable(err) {
		t.Fatalf("Get = %v, want unavailable", err)
	}
	if err := s.ClearForCreate("bad"); err != nil {
		t.Fatal(err)
	}
	mustSet(t, s, "bad", shared, "k", `1`)
}

// TestPurgeFallsBackToMovingAside proves a data file that cannot be removed is
// moved aside instead, so the id still starts empty (#202 review).
func TestPurgeFallsBackToMovingAside(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	// Swap the file for a non-empty directory: os.Remove fails on it, a rename
	// does not.
	p := dataFile(meta, "demo")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(p, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.Purge("demo"); err != nil {
		t.Fatalf("Purge = %v, want the move-aside fallback to succeed", err)
	}
	if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("data path still present after Purge: %v", err)
	}
	if _, ok := get(t, s, "demo", shared, "k"); ok {
		t.Fatal("data survived Purge")
	}
}

// TestPurgeFailureFailsClosed proves data that can be neither removed, moved
// aside, nor truncated is not left readable, and that a later create of the
// id is refused until it can be cleared.
func TestPurgeFailureFailsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	dir := filepath.Join(meta, DirName)
	if err := os.Chmod(dataFile(meta, "demo"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	err := s.Purge("demo")
	if err == nil {
		t.Fatal("Purge reported success for a file it could not remove")
	}
	if !IsPurgeFailed(err) || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Purge error = %v, want a purge failure carrying its cause", err)
	}
	if strings.Contains(err.Error(), meta) || strings.Contains(err.Error(), "demo") {
		t.Errorf("Purge error = %q, want its cause only, with no path or canvas id", err)
	}
	if _, _, err := s.Bind("demo", shared).Get("k"); !IsUnavailable(err) {
		t.Fatalf("Get after a failed purge = %v, want unavailable", err)
	}
	if err := New(meta).ClearForCreate("demo"); err == nil {
		t.Fatal("ClearForCreate succeeded with the old data still in place")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearForCreate("demo"); err != nil {
		t.Fatal(err)
	}
	if _, ok := get(t, s, "demo", shared, "k"); ok {
		t.Fatal("data survived ClearForCreate")
	}
}

// TestPurgeTruncatesWhenItCannotRemove proves the last-resort purge -- the
// directory cannot be written, the file can -- leaves a tombstone that a
// fresh Store on the same directory (a restart) honours: no data, no error,
// and the id can be created again (#202 review, N3).
func TestPurgeTruncatesWhenItCannotRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	dir := filepath.Join(meta, DirName)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := s.Purge("demo"); err != nil {
		t.Fatalf("Purge = %v, want the truncating fallback to succeed", err)
	}
	restarted := New(meta)
	if v, ok, err := restarted.Bind("demo", shared).Get("k"); err != nil || ok {
		t.Fatalf("after a restart Get = %s, %v, %v; want no data and no error", v.RawMessage, ok, err)
	}
	if err := New(meta).ClearForCreate("demo"); err != nil {
		t.Fatalf("ClearForCreate over a tombstone = %v", err)
	}
}

// TestHold proves Hold's purge removes the data under the lock, that a change
// that never purges leaves the data alone, and that a failed purge preserves
// access for the current owner unless the store was already fail-closed.
func TestHold(t *testing.T) {
	s := New(t.TempDir())
	mustSet(t, s, "demo", shared, "k", `1`)
	if err := s.Hold("demo", func(Held) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, ok := get(t, s, "demo", shared, "k"); !ok {
		t.Error("a Hold that never purged removed the data")
	}
	boom := errors.New("boom")
	if err := s.Hold("demo", func(h Held) error {
		if err := h.Purge(); err != nil {
			return err
		}
		if _, err := os.Stat(s.path("demo")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Purge returned with the data still on disk: %v", err)
		}
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("Hold = %v, want fn's error", err)
	}
	if _, ok := get(t, s, "demo", shared, "k"); ok {
		t.Error("data survived a purge")
	}

	if os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	meta := t.TempDir()
	s = New(meta)
	mustSet(t, s, "demo", shared, "k", `3`)
	dir := filepath.Join(meta, DirName)
	if err := os.Chmod(dataFile(meta, "demo"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := s.Hold("demo", func(h Held) error { return h.Purge() }); !IsPurgeFailed(err) {
		t.Fatalf("Hold over unremovable data = %v, want a purge failure", err)
	}
	if v, ok := get(t, s, "demo", shared, "k"); !ok || string(v) != "3" {
		t.Errorf("after a failed purge the data = %s, %v; want it intact", v, ok)
	}
	if err := s.Hold("demo", func(h Held) error { h.FailClosed(); return nil }); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Bind("demo", shared).Get("k"); !IsUnavailable(err) {
		t.Fatalf("Get after FailClosed = %v, want unavailable", err)
	}
	if err := s.Hold("demo", func(h Held) error { return h.Purge() }); !IsPurgeFailed(err) {
		t.Fatalf("Hold after FailClosed = %v, want a purge failure", err)
	}
	if _, _, err := s.Bind("demo", shared).Get("k"); !IsUnavailable(err) {
		t.Fatalf("Get after failed purge of fail-closed data = %v, want unavailable", err)
	}
}

// TestPurgeTruncateSurvivesFailedSync: once the truncating fallback has
// emptied the file, the data is gone, so a sync that then fails must not
// report the purge as failed -- a caller would abort a change believing the
// data intact when it is not (#202 review).
func TestPurgeTruncateSurvivesFailedSync(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	dir := filepath.Join(meta, DirName)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	orig := fsync
	fsync = func(*os.File) error { return errors.New("injected sync failure") }
	t.Cleanup(func() { fsync = orig })
	if err := s.Hold("demo", func(h Held) error { return h.Purge() }); err != nil {
		t.Fatalf("purge whose truncate emptied the file but could not sync = %v, want success", err)
	}
	if v, ok, err := New(meta).Bind("demo", shared).Get("k"); err != nil || ok {
		t.Fatalf("after the purge Get = %s, %v, %v; want no data", v.RawMessage, ok, err)
	}
}

func TestListSortedWithSizes(t *testing.T) {
	s := New(t.TempDir())
	mustSet(t, s, "demo", shared, "b", `"xy"`)
	mustSet(t, s, "demo", shared, "a", `1`)
	keys, err := s.Bind("demo", shared).List()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(keys)
	if want := `[{"key":"a","size":2},{"key":"b","size":5}]`; string(got) != want {
		t.Fatalf("List = %s, want %s", got, want)
	}
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}
