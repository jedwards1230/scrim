package canvas

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestReservedFilesAreNeverWritten: once a name is reserved, no function that
// changes a canvas's metadata touches the file, whether it exists or not and
// whatever the case of the id.
func TestReservedFilesAreNeverWritten(t *testing.T) {
	root := t.TempDir()
	canvases, metaDir := filepath.Join(root, "canvases"), filepath.Join(root, "meta")
	ReserveFiles(metaDir, "store.json", "dotted.store.json")
	owner := Ref{Address: "alice@example.com"}
	if _, err := Create(canvases, metaDir, "src", "Source", "", "", owner); err != nil {
		t.Fatal(err)
	}
	always := func(Ref) bool { return true }
	const content = `{"version":1}`

	for name, change := range map[string]func(id string) error{
		"Create":       func(id string) error { _, err := Create(canvases, metaDir, id, "", "", "", Ref{}); return err },
		"CreateStrict": func(id string) error { _, err := CreateStrict(canvases, metaDir, id, "t", "", "", owner); return err },
		"SetOwner":     func(id string) error { return SetOwner(metaDir, id, owner) },
		"SetOwnerIf":   func(id string) error { _, _, err := SetOwnerIf(metaDir, id, owner, always); return err },
		"TransferOwnerIf": func(id string) error {
			_, _, err := TransferOwnerIf(metaDir, id, owner, always)
			return err
		},
		"MarkDeleting":           func(id string) error { return MarkDeleting(metaDir, id) },
		"AddGrant":               func(id string) error { return AddGrant(metaDir, id, Grant{Kind: GrantEveryone}) },
		"CopyMeta onto":          func(id string) error { return CopyMeta(metaDir, "src", id) },
		"CopyMeta of nothing":    func(id string) error { return CopyMeta(metaDir, "none", id) },
		"CopyMeta from":          func(id string) error { return CopyMeta(metaDir, id, "dst") },
		"CopyMetaKeepOwner onto": func(id string) error { return CopyMetaKeepOwner(metaDir, "src", id, owner, nil) },
		"CopyMetaKeepOwner from": func(id string) error { return CopyMetaKeepOwner(metaDir, id, "dst", owner, nil) },
		"Delete":                 func(id string) error { return Delete(canvases, metaDir, id) },
	} {
		for _, id := range []string{"store", "Store", "STORE"} {
			for _, exists := range []bool{false, true} {
				dir, file := Dir(canvases, id), metaPath(metaDir, id)
				if exists {
					if err := os.MkdirAll(dir, 0o750); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if err := change(id); !errors.Is(err, ErrReservedID) {
					t.Errorf("%s(%s), file exists %v: error = %v, want ErrReservedID", name, id, exists, err)
				}
				got, err := os.ReadFile(file) //nolint:gosec // a test's own temp dir
				if exists && (err != nil || string(got) != content || !Exists(canvases, id)) {
					t.Errorf("%s(%s): the file is now %q (%v), directory there %v; want both untouched", name, id, got, err, Exists(canvases, id))
				}
				if !exists && (err == nil || Exists(canvases, id)) {
					t.Errorf("%s(%s) made a file or directory", name, id)
				}
				_, _ = os.RemoveAll(dir), os.RemoveAll(file)
			}
		}
	}
	if ok, err := HasRecord(metaDir, "dst"); ok || err != nil {
		t.Errorf("HasRecord(dst) = %v, %v; want no record copied from a reserved name", ok, err)
	}

	// Only those names, and only in that directory.
	if _, err := Create(canvases, metaDir, "dotted", "t", "", "", Ref{}); err != nil {
		t.Errorf("Create(dotted) = %v; its file is not a reserved one", err)
	}
	other := t.TempDir()
	if _, err := Create(other, filepath.Join(other, "meta"), "store", "t", "", "", Ref{}); err != nil {
		t.Errorf("Create(store) in a directory that reserves nothing = %v", err)
	}
}
