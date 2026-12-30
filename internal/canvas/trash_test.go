package canvas

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestCopyRecord: a record keeps what was true of the canvas, and loses its links
// and the mark of the delete that moves it.
func TestCopyRecord(t *testing.T) {
	from, to := t.TempDir(), filepath.Join(t.TempDir(), "meta")
	marked := time.Now()
	if err := writeMeta(from, "a", meta{
		Title: "Sample", Icon: "🍋", Owner: "alice@example.com", OwnerSubject: "sub-alice", DeletingAt: &marked,
		Grants: []Grant{{Kind: GrantUser, Target: "bob@example.com", Role: RoleEditor}, {Kind: GrantLink, LinkID: "l1", LinkSecretHash: "h"}, {Kind: GrantEveryone}},
	}); err != nil {
		t.Fatal(err)
	}
	dropped, err := CopyRecord(from, "a", to, "b")
	if err != nil || !dropped {
		t.Fatalf("CopyRecord = %v, %v", dropped, err)
	}
	info, err := ReadRecord(to, "b")
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != "b" || info.Title != "Sample" || info.Icon != "🍋" || info.Owner != (Ref{Address: "alice@example.com", Subject: "sub-alice"}) {
		t.Errorf("the copy = %+v", info)
	}
	kinds := []string{}
	for _, g := range info.Grants {
		kinds = append(kinds, g.Kind)
	}
	if !slices.Equal(kinds, []string{GrantUser, GrantEveryone}) || info.Grants[0].Role != RoleEditor {
		t.Errorf("grants = %+v", info.Grants)
	}
	if deleting, err := Deleting(to, "b"); err != nil || deleting {
		t.Errorf("still marked: %v, %v", deleting, err)
	}

	if dropped, err := CopyRecord(to, "b", to, "c"); err != nil || dropped {
		t.Errorf("without links = %v, %v", dropped, err)
	}
}

// TestCopyRecordRefuses: no record is the admin's, but one that can't be read is
// never taken for none, which would lose whose the canvas is.
func TestCopyRecordRefuses(t *testing.T) {
	from, to := t.TempDir(), t.TempDir()
	if _, err := CopyRecord(from, "none", to, "none"); err != nil {
		t.Fatal(err)
	}
	if info, err := ReadRecord(to, "none"); err != nil || info.Owner.Address != "" {
		t.Errorf("the copy of no record = %+v, %v", info, err)
	}
	if err := os.WriteFile(filepath.Join(from, "bad.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := CopyRecord(from, "bad", to, "bad"); err == nil {
		t.Error("an unreadable record was copied")
	}
	if _, err := os.Lstat(filepath.Join(to, "bad.json")); !os.IsNotExist(err) {
		t.Errorf("and written: %v", err)
	}
	for _, ids := range [][2]string{{"../x", "a"}, {"a", "../x"}} {
		if _, err := CopyRecord(from, ids[0], to, ids[1]); err == nil {
			t.Errorf("CopyRecord(%q, %q) = nil", ids[0], ids[1])
		}
	}
}
