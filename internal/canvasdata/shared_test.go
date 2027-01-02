package canvasdata

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestSharedMigrationDoesNotResurrectOldKeys(t *testing.T) {
	meta := t.TempDir()
	const legacy = `{"v":1,"shared":{"old":1,"remove":null},"viewers":{"sub:alice":{"data":{"mine":2}}}}`
	writeRaw(t, meta, "demo", legacy)
	s := New(meta)
	space := s.Bind("demo", shared)
	before, found, err := space.Get("old")
	if err != nil || !found || string(before.RawMessage) != `1` || before.Version == "" {
		t.Fatalf("migrated Get = %v, %v, %v", before, found, err)
	}
	if _, err := space.Set("old", []byte(`3`), WriteOptions{IfMatch: before.Version}); err != nil {
		t.Fatal(err)
	}
	if removed, err := space.Delete("remove", WriteOptions{}); err != nil || !removed {
		t.Fatalf("Delete = %v, %v", removed, err)
	}
	// A stale copy of the source must not override newer writes, even when the
	// database no longer has any row with the deleted key.
	writeRaw(t, meta, "demo", legacy)
	s = New(meta)
	if got := value(t, s, "demo", shared, "old"); got != `3` {
		t.Fatalf("value after restart = %s, want 3", got)
	}
	if _, ok := get(t, s, "demo", shared, "remove"); ok {
		t.Fatal("a stale shared key came back")
	}
	if got := value(t, s, "demo", alice, "mine"); got != `2` {
		t.Fatalf("private data after migration = %s", got)
	}
	if _, err := s.Bind("demo", shared).Set("old", []byte(`4`), WriteOptions{IfMatch: before.Version}); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("pre-restart legacy version matched: %v", err)
	}
}

func TestSharedMigrationLeavesLegacySourceUntilDurable(t *testing.T) {
	meta := t.TempDir()
	const legacy = `{"v":1,"shared":{"k":null}}`
	writeRaw(t, meta, "demo", legacy)
	s := New(meta)
	orig := fsync
	t.Cleanup(func() { fsync = orig })
	fsync = func(f *os.File) error {
		if f.Name() == s.appDir("demo") {
			return errors.New("injected directory sync failure")
		}
		return orig(f)
	}
	if _, _, err := s.Bind("demo", shared).Get("k"); !IsUnavailable(err) {
		t.Fatalf("Get during interrupted migration = %v, want unavailable", err)
	}
	if raw, err := os.ReadFile(dataFile(meta, "demo")); err != nil || string(raw) != legacy {
		t.Fatalf("legacy data after failed sync = %s, %v", raw, err)
	}
	fsync = orig
	if got := value(t, New(meta), "demo", shared, "k"); got != `null` {
		t.Fatalf("Get after retry = %s, want null", got)
	}
}

func TestSharedMigrationWorksBelowGrowthReserve(t *testing.T) {
	meta := t.TempDir()
	writeRaw(t, meta, "demo", `{"v":1,"shared":{"old":1},"viewers":{"sub:alice":{"data":{"mine":2}}}}`)
	original := diskSpace
	diskSpace = func(string) (uint64, uint64, bool) { return 1, 1 << 30, true }
	t.Cleanup(func() { diskSpace = original })

	s := New(meta)
	if got := value(t, s, "demo", shared, "old"); got != `1` {
		t.Fatalf("shared read below reserve: %q", got)
	}
	if got := value(t, s, "demo", alice, "mine"); got != `2` {
		t.Fatalf("viewer read below reserve: %q", got)
	}
	if err := s.PurgeViewers("demo", nil); err != nil {
		t.Fatal(err)
	}
	if _, found := get(t, New(meta), "demo", alice, "mine"); found {
		t.Fatal("viewer cleanup did not persist")
	}
	if _, err := s.Bind("demo", shared).Set("new", []byte(`3`), WriteOptions{}); !errors.Is(err, ErrQuota) {
		t.Fatalf("new shared data should still honor reserve: %v", err)
	}
}

func TestNamedRecordsAuthorizationAndConditions(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	owner := testRecordAccess("owner", false)
	writer := testRecordAccess("viewer", true)
	another := testRecordAccess("different", true)
	create := WriteOptions{CreateOnly: true}
	if _, found, err := s.GetRecord("demo", "todos", "k"); found || !errors.Is(err, ErrCollectionNotFound) {
		t.Fatalf("Get before configuration = %v, %v", found, err)
	}
	denied := errors.New("revoked")
	if _, err := s.DeleteRecord("demo", "todos", "k", WriteOptions{IfMatch: "stale"}, func() (RecordAccess, error) {
		return RecordAccess{}, denied
	}); !errors.Is(err, denied) {
		t.Fatalf("unauthorized delete didn't return authorization failure: %v", err)
	}
	if err := s.ConfigureCollection("demo", "todos", false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetRecord("demo", "todos", "k", []byte(`1`), create, writer); !errors.Is(err, ErrRecordForbidden) {
		t.Fatalf("write without contributor opt-in = %v", err)
	}
	if err := s.ConfigureCollection("demo", "todos", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetRecord("demo", "todos", "k", []byte(`1`), WriteOptions{}, owner); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("unconditional set = %v", err)
	}
	first, err := s.SetRecord("demo", "todos", "k", []byte(`{"z":1,"a":2}`), create, writer)
	if err != nil || first == "" {
		t.Fatalf("contributor create = %q, %v", first, err)
	}
	// Persisted versions are valid across restart; authorization is still
	// independent of knowing a valid version and precedes conflict checks.
	s = New(meta)
	match := WriteOptions{IfMatch: first}
	if _, err := s.DeleteRecord("demo", "todos", "k", match, another); !errors.Is(err, ErrRecordForbidden) {
		t.Fatalf("other contributor delete = %v", err)
	}
	if _, err := s.SetRecord("demo", "todos", "k", []byte(`2`), create, writer); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("duplicate create = %v", err)
	}
	record, found, err := s.GetRecord("demo", "todos", "k")
	if err != nil || !found || string(record.Value) != `{"a":2,"z":1}` || record.Version != first {
		t.Fatalf("Get after restart = %+v, %v, %v", record, found, err)
	}
	encoded, err := json.Marshal(record)
	if err != nil || string(encoded) != `{"key":"k","value":{"a":2,"z":1},"version":"`+first+`"}` {
		t.Fatalf("record JSON = %s, %v", encoded, err)
	}
	next, err := s.SetRecord("demo", "todos", "k", []byte(`null`), match, owner)
	if err != nil || next == "" || next == first {
		t.Fatalf("owner replace = %q, %v", next, err)
	}
	if _, err := s.DeleteRecord("demo", "todos", "k", match, writer); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("stale delete = %v", err)
	}
	if _, err := s.DeleteRecord("demo", "todos", "k", WriteOptions{}, writer); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("unconditional delete = %v", err)
	}
	match = WriteOptions{IfMatch: next}
	if err := s.ConfigureCollection("demo", "todos", false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteRecord("demo", "todos", "k", match, writer); !errors.Is(err, ErrRecordForbidden) {
		t.Fatalf("delete after policy change = %v", err)
	}
	if err := s.ConfigureCollection("demo", "todos", true, nil); err != nil {
		t.Fatal(err)
	}
	if removed, err := s.DeleteRecord("demo", "todos", "k", match, writer); err != nil || !removed {
		t.Fatalf("creator lost ownership through owner edit: %v, %v", removed, err)
	}
}

func testRecordAccess(author string, own bool) func() (RecordAccess, error) {
	return func() (RecordAccess, error) { return RecordAccess{Author: author, OwnOnly: own}, nil }
}

func TestRecordPagesAreOrderedAndFiltered(t *testing.T) {
	s := New(t.TempDir())
	mustSet(t, s, "demo", shared, "item-0", `true`)
	if err := s.ConfigureCollection("demo", "legacy", true, nil); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"item-3", "item-1", "z", "a", "item-2"} {
		if _, err := s.SetRecord("demo", "legacy", key, []byte(`1`), WriteOptions{CreateOnly: true}, nil); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.ListRecords("demo", "legacy", "item-", "a", 2)
	if keys := recordKeys(page); err != nil || !page.Contributors || !slices.Equal(keys, []string{"item-1", "item-2"}) || page.Next != "item-2" {
		t.Fatalf("first page = %v, next %q, contributors %v: %v", keys, page.Next, page.Contributors, err)
	}
	if _, err := s.DeleteRecord("demo", "legacy", page.Next, WriteOptions{IfMatch: page.Records[1].Version}, nil); err != nil {
		t.Fatal(err)
	}
	page, err = s.ListRecords("demo", "legacy", "item-", page.Next, 1)
	if keys := recordKeys(page); err != nil || !slices.Equal(keys, []string{"item-3"}) || page.Next != "" {
		t.Fatalf("second page beyond deleted cursor = %v, next %q: %v", keys, page.Next, err)
	}
	page, err = s.ListRecords("demo", "legacy", "item-", "z", MaxRecordPage+1)
	if err != nil || len(page.Records) != 0 || page.Next != "" {
		t.Fatalf("after the prefix range = %+v, %v", page, err)
	}
}

func recordKeys(p RecordPage) []string {
	keys := make([]string, 0, len(p.Records))
	for _, r := range p.Records {
		keys = append(keys, r.Key)
	}
	return keys
}

func TestSharedRecordQuotaIncludesLegacyKeys(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	if err := s.ConfigureCollection("demo", "todos", false, nil); err != nil {
		t.Fatal(err)
	}
	// Seed many tiny records in one transaction, then test the actual
	// consumer-facing quota at the boundary without 25,000 disk commits.
	err := runShared(s.sharedPath("demo"), true, func(b sharedBuckets) error {
		col, _, err := b.collection("todos")
		if err != nil {
			return err
		}
		value := json.RawMessage(`null`)
		encoded := encodeStored(value, "seed", "")
		for i := range MaxSharedRecords - 2 {
			if err := writeSharedRecord(b, col, []byte(strconv.Itoa(i)), nil, value, encoded); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	mustSet(t, s, "demo", shared, "legacy", `1`)
	create := WriteOptions{CreateOnly: true}
	if _, err := s.SetRecord("demo", "todos", "edge", []byte(`1`), create, nil); err != nil {
		t.Fatal(err)
	}
	s = New(meta)
	if _, err := s.Bind("demo", shared).Set("too-many", []byte(`1`), create); !errors.Is(err, ErrQuota) {
		t.Fatalf("legacy write beyond shared cap = %v", err)
	}
	if _, err := s.SetRecord("demo", "todos", "too-many", []byte(`1`), create, nil); !errors.Is(err, ErrQuota) {
		t.Fatalf("named write beyond shared cap = %v", err)
	}
	mustSet(t, s, "demo", shared, "legacy", `2`)
	if removed, err := s.Bind("demo", shared).Delete("legacy", WriteOptions{}); err != nil || !removed {
		t.Fatalf("delete at capacity = %v, %v", removed, err)
	}
	if _, err := s.SetRecord("demo", "todos", "too-many", []byte(`3`), create, nil); err != nil {
		t.Fatalf("named write after freeing a legacy slot = %v", err)
	}
	page, err := s.ListRecords("demo", "todos", "", "", MaxRecordPage+1)
	if err != nil || len(page.Records) != MaxRecordPage || page.Next == "" {
		t.Fatalf("bounded page = %d items, next %q, %v", len(page.Records), page.Next, err)
	}
}

func TestSharedByteQuotaChargesKeyAndCanonicalValue(t *testing.T) {
	for _, tt := range []struct {
		name string
		u    sharedUsage
		old  json.RawMessage
		next json.RawMessage
		want error
	}{
		{"key and JSON fit exactly", sharedUsage{bytes: MaxSharedBytes - 6, records: 10}, nil, json.RawMessage(`null`), nil},
		{"key pushes over", sharedUsage{bytes: MaxSharedBytes - 5, records: 10}, nil, json.RawMessage(`null`), ErrQuota},
		{"overwrite uses delta", sharedUsage{bytes: MaxSharedBytes, records: 10}, json.RawMessage(`null`), json.RawMessage(`true`), nil},
		{"overwrite does not exceed byte cap", sharedUsage{bytes: MaxSharedBytes, records: 10}, json.RawMessage(`1`), json.RawMessage(`true`), ErrQuota},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.u.change(2, tt.old, tt.next); !errors.Is(err, tt.want) {
				t.Fatalf("quota = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestSharedDiskReservePermitsDelete(t *testing.T) {
	s := New(t.TempDir())
	mustSet(t, s, "demo", shared, "a", `1`)
	orig := diskSpace
	diskSpace = func(string) (uint64, uint64, bool) { return 1, 1 << 30, true }
	t.Cleanup(func() { diskSpace = orig })
	if _, err := s.Bind("demo", shared).Set("b", []byte(`2`), WriteOptions{}); !errors.Is(err, ErrQuota) {
		t.Fatalf("shared growth past disk reserve = %v", err)
	}
	if removed, err := s.Bind("demo", shared).Delete("a", WriteOptions{}); err != nil || !removed {
		t.Fatalf("shared delete at disk reserve = %v, %v", removed, err)
	}
}

func TestAppStashRollbackAndRestore(t *testing.T) {
	meta, away := t.TempDir(), t.TempDir()
	s, archived := New(meta), New(away)
	if err := s.App("demo", func(dir string) error {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read-only App created its directory: %v", err)
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "file"), []byte("attachment"), 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfigureCollection("demo", "todos", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetRecord("demo", "todos", "k", []byte(`1`), WriteOptions{CreateOnly: true}, nil); err != nil {
		t.Fatal(err)
	}
	mustSet(t, s, "demo", alice, "mine", `2`)
	// A collision on the last rename must not move the private JSON alone.
	if err := os.MkdirAll(archived.appDir("backup"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.Stash("demo", away, "backup"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("Stash with occupied destination = %v", err)
	}
	if got := value(t, New(meta), "demo", alice, "mine"); got != `2` {
		t.Fatalf("private data lost after Stash rollback: %s", got)
	}
	if err := os.Remove(archived.appDir("backup")); err != nil {
		t.Fatal(err)
	}
	if err := s.Stash("demo", away, "backup"); err != nil {
		t.Fatal(err)
	}
	if s.Holds("demo") {
		t.Fatal("trashed data still reachable by the original canvas")
	}
	if err := s.Unstash(away, "backup", "restored"); err != nil {
		t.Fatal(err)
	}
	r, ok, err := New(meta).GetRecord("restored", "todos", "k")
	if err != nil || !ok || string(r.Value) != `1` {
		t.Fatalf("restored record = %v, %v, %v", r, ok, err)
	}
	if err := s.App("restored", func(dir string) error {
		raw, err := os.ReadFile(filepath.Join(dir, "file"))
		if err == nil && string(raw) != "attachment" {
			t.Fatalf("restored attachment = %q", raw)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearForCreate("restored"); err != nil {
		t.Fatal(err)
	}
	if New(meta).Holds("restored") {
		t.Fatal("reuse inherited data from a prior canvas")
	}
}

func TestStashRetryPreservesRestorableDataAfterFailedRollback(t *testing.T) {
	meta, away := t.TempDir(), t.TempDir()
	s, archived := New(meta), New(away)
	mustSet(t, s, "demo", alice, "mine", `2`)
	mustSet(t, s, "demo", shared, "k", `1`)
	blocker := archived.appDir("backup")
	if err := os.MkdirAll(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	renameDataPath = func(src, dst string) error {
		if src == archived.path("backup") && dst == s.path("demo") {
			return os.ErrPermission
		}
		return os.Rename(src, dst)
	}
	t.Cleanup(func() { renameDataPath = os.Rename })
	if err := s.Stash("demo", away, "backup"); !errors.Is(err, errMoveRollback) {
		t.Fatalf("stash with failed rollback: %v", err)
	}
	if _, _, err := s.Bind("demo", shared).Get("k"); !IsUnavailable(err) {
		t.Fatalf("partially moved data is still readable: %v", err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := s.Stash("demo", away, "backup"); err != nil {
		t.Fatal(err)
	}
	if s.Holds("demo") {
		t.Fatal("a completed stash left data under the old ID")
	}
	if err := s.Unstash(away, "backup", "restored"); err != nil {
		t.Fatal(err)
	}
	if got := value(t, s, "restored", shared, "k"); got != `1` {
		t.Fatalf("shared record lost after a retried stash: %s", got)
	}
	if got := value(t, s, "restored", alice, "mine"); got != `2` {
		t.Fatalf("viewer record lost after a retried stash: %s", got)
	}
}

func TestPurgeRollbackFailureRetainsSharedDataOnRestart(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	if err := os.MkdirAll(filepath.Join(s.path("demo"), "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, OrphanedDirName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var parked string
	renameDataPath = func(src, dst string) error {
		if dst == s.appDir("demo") {
			parked = src
			return os.ErrPermission
		}
		return os.Rename(src, dst)
	}
	t.Cleanup(func() { renameDataPath = os.Rename })
	err := s.Hold("demo", func(h Held) error { return h.Purge() })
	if !IsPurgeFailed(err) || !errors.Is(err, errMoveRollback) || parked == "" {
		t.Fatalf("failed to exercise rollback failure: %v", err)
	}
	restarted := New(meta)
	if err := restarted.CleanTemp(); err != nil {
		t.Fatal(err)
	}
	if err := runShared(filepath.Join(parked, "shared.db"), false, func(b sharedBuckets) error {
		got, err := decodeStored(b.legacy.Get([]byte("k")))
		if err == nil && string(got.value) != `1` {
			t.Fatalf("stranded record = %q", got.value)
		}
		return err
	}); err != nil {
		t.Fatalf("startup cleanup lost recoverable shared data: %v", err)
	}
}

func TestHeldPurgeRollsBackAppAndCanFailClosed(t *testing.T) {
	meta := t.TempDir()
	s := New(meta)
	mustSet(t, s, "demo", shared, "k", `1`)
	// Prevent removing, orphaning or truncating the viewer document without
	// relying on permission failures (the service may run as root in tests).
	if err := os.MkdirAll(filepath.Join(s.path("demo"), "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, OrphanedDirName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Hold("demo", func(h Held) error { return h.Purge() }); !IsPurgeFailed(err) || strings.Contains(err.Error(), meta) {
		t.Fatalf("Held.Purge over unremovable data = %v", err)
	}
	if got := value(t, s, "demo", shared, "k"); got != `1` {
		t.Fatalf("app was not restored after the failed purge: %s", got)
	}
	if err := s.Hold("demo", func(h Held) error { h.FailClosed(); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.App("demo", func(string) error { t.Error("entered fail-closed app"); return nil }); !IsUnavailable(err) {
		t.Fatalf("App after FailClosed = %v", err)
	}
	if _, _, err := s.GetRecord("demo", "todos", "k"); !IsUnavailable(err) {
		t.Fatalf("GetRecord after FailClosed = %v", err)
	}
	if err := os.RemoveAll(s.path("demo")); err != nil {
		t.Fatal(err)
	}
	if err := s.Hold("demo", func(h Held) error { return h.Purge() }); err != nil {
		t.Fatal(err)
	}
	if New(meta).Holds("demo") {
		t.Fatal("a successful retry left data from the old canvas")
	}
}
