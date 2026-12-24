package canvas

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"
)

// rawSubjects reads canvas id's metadata file as stored and returns its three
// kinds of subject field: owner_subject, previous_owner_subject, and every
// grant's target_subject keyed by its target (or link id).
func rawSubjects(t *testing.T, metaDir, id string) (owner, previous string, targets map[string]string) {
	t.Helper()
	data, err := os.ReadFile(metaPath(metaDir, id))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		OwnerSubject         string `json:"owner_subject"`
		PreviousOwnerSubject string `json:"previous_owner_subject"`
		Grants               []struct {
			Target        string `json:"target"`
			LinkID        string `json:"link_id"`
			TargetSubject string `json:"target_subject"`
		} `json:"grants"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	targets = map[string]string{}
	for _, g := range m.Grants {
		key := g.Target
		if key == "" {
			key = g.LinkID
		}
		targets[key] = g.TargetSubject
	}
	return m.OwnerSubject, m.PreviousOwnerSubject, targets
}

// seedSubjects writes a canvas whose owner, previous owner and user grant all
// carry subjects, plus a group grant and a link grant.
func seedSubjects(t *testing.T, canvasesDir, metaDir, id string) {
	t.Helper()
	if _, err := Create(canvasesDir, metaDir, id, "T", "", "", Ref{Subject: "sub-old", Address: "old@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SetOwnerIf(metaDir, id, Ref{Subject: "sub-alice", Address: "alice@example.com"}, func(Ref) bool { return true }); err != nil {
		t.Fatal(err)
	}
	for _, g := range []Grant{
		{Kind: GrantUser, Target: "bob@example.com", TargetSubject: "sub-bob"},
		{Kind: GrantGroup, Target: "eng"},
		{Kind: GrantLink, LinkID: "lnk", LinkSecretHash: HashLinkSecret("s")},
	} {
		if err := AddGrant(metaDir, id, g); err != nil {
			t.Fatal(err)
		}
	}
}

func wantSubjects(t *testing.T, metaDir, id, owner, previous string, targets map[string]string) {
	t.Helper()
	gotOwner, gotPrev, gotTargets := rawSubjects(t, metaDir, id)
	if gotOwner != owner || gotPrev != previous {
		t.Errorf("%s: owner_subject %q previous_owner_subject %q, want %q and %q", id, gotOwner, gotPrev, owner, previous)
	}
	for k, v := range targets {
		if gotTargets[k] != v {
			t.Errorf("%s: grant %s target_subject %q, want %q (all: %v)", id, k, gotTargets[k], v, gotTargets)
		}
	}
}

// TestSubjectFieldsRoundTripThroughEveryWriter is #208 PR A's storage
// guarantee: every writer of a canvas's metadata keeps the subject fields it
// does not set, and the readers return them.
func TestSubjectFieldsRoundTripThroughEveryWriter(t *testing.T) {
	seeded := map[string]string{"bob@example.com": "sub-bob", "eng": "", "lnk": ""}

	t.Run("seeded record and readers", func(t *testing.T) {
		canvasesDir, metaDir := t.TempDir(), t.TempDir()
		seedSubjects(t, canvasesDir, metaDir, "c")
		wantSubjects(t, metaDir, "c", "sub-alice", "sub-old", seeded)
		for name, load := range map[string]func(string, string) (Ref, []Grant, error){"GetOwnerGrants": GetOwnerGrants, "LoadOwnerGrants": LoadOwnerGrants} {
			owner, grants, err := load(metaDir, "c")
			if err != nil || owner != (Ref{Subject: "sub-alice", Address: "alice@example.com"}) || grants[0].TargetSubject != "sub-bob" {
				t.Errorf("%s = %+v %+v %v, want alice's subject and bob's grant subject", name, owner, grants, err)
			}
		}
		info, err := Get(canvasesDir, metaDir, "c")
		if err != nil || info.Owner.Subject != "sub-alice" || info.PreviousOwner != (Ref{Subject: "sub-old", Address: "old@example.com"}) {
			t.Errorf("Get = %+v, %v; want both subjects", info, err)
		}
		infos, err := List(canvasesDir, metaDir)
		if err != nil || len(infos) != 1 || infos[0].Owner.Subject != "sub-alice" {
			t.Errorf("List = %+v, %v; want the owner subject", infos, err)
		}
	})

	writers := map[string]func(t *testing.T, canvasesDir, metaDir string){
		"Create over an existing record (another owner passed)": func(t *testing.T, canvasesDir, metaDir string) {
			if _, err := Create(canvasesDir, metaDir, "c", "New", "", "", Ref{Subject: "sub-mallory", Address: "mallory@example.com"}); err != nil {
				t.Fatal(err)
			}
		},
		"CreateStrict over an existing record (no owner passed)": func(t *testing.T, canvasesDir, metaDir string) {
			if _, err := CreateStrict(canvasesDir, metaDir, "c", "New", "", "", Ref{}); err != nil {
				t.Fatal(err)
			}
		},
		"AddGrant": func(t *testing.T, _, metaDir string) {
			if err := AddGrant(metaDir, "c", Grant{Kind: GrantEveryone}); err != nil {
				t.Fatal(err)
			}
		},
		"RemoveGrant": func(t *testing.T, _, metaDir string) {
			if _, err := RemoveGrant(metaDir, "c", func(g Grant) bool { return g.Kind == GrantGroup }); err != nil {
				t.Fatal(err)
			}
		},
		"SetOwnerIf refused": func(t *testing.T, _, metaDir string) {
			if _, _, err := SetOwnerIf(metaDir, "c", Ref{Subject: "x", Address: "x@example.com"}, func(Ref) bool { return false }); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			canvasesDir, metaDir := t.TempDir(), t.TempDir()
			seedSubjects(t, canvasesDir, metaDir, "c")
			write(t, canvasesDir, metaDir)
			wantSubjects(t, metaDir, "c", "sub-alice", "sub-old", map[string]string{"bob@example.com": "sub-bob"})
			if owner, _, _ := GetOwnerGrants(metaDir, "c"); owner.Address != "alice@example.com" {
				t.Errorf("owner label = %q, want alice kept", owner.Address)
			}
		})
	}

	t.Run("SetOwner moves the subject with the label and keeps the rest", func(t *testing.T) {
		canvasesDir, metaDir := t.TempDir(), t.TempDir()
		seedSubjects(t, canvasesDir, metaDir, "c")
		if err := SetOwner(metaDir, "c", Ref{Address: "admin"}); err != nil {
			t.Fatal(err)
		}
		// A label written without a subject carries none: the old subject
		// must not survive onto a different label.
		wantSubjects(t, metaDir, "c", "", "sub-old", seeded)
	})

	t.Run("TransferOwnerIf records the previous owner's subject", func(t *testing.T) {
		canvasesDir, metaDir := t.TempDir(), t.TempDir()
		seedSubjects(t, canvasesDir, metaDir, "c")
		if _, swapped, err := TransferOwnerIf(metaDir, "c", Ref{Subject: "sub-carol", Address: "carol@example.com"}, func(Ref) bool { return true }); err != nil || !swapped {
			t.Fatalf("TransferOwnerIf = %v, %v", swapped, err)
		}
		wantSubjects(t, metaDir, "c", "sub-carol", "sub-alice", map[string]string{"bob@example.com": "sub-bob"})
		info, _ := Get(canvasesDir, metaDir, "c")
		if info.PreviousOwner != (Ref{Subject: "sub-alice", Address: "alice@example.com"}) {
			t.Errorf("previous owner = %+v, want alice with her subject", info.PreviousOwner)
		}
	})

	t.Run("CopyMeta carries the owner and grant subjects, not the previous owner's", func(t *testing.T) {
		canvasesDir, metaDir := t.TempDir(), t.TempDir()
		seedSubjects(t, canvasesDir, metaDir, "c")
		if err := CopyMeta(metaDir, "c", "d"); err != nil {
			t.Fatal(err)
		}
		wantSubjects(t, metaDir, "d", "sub-alice", "", map[string]string{"bob@example.com": "sub-bob"})
	})

	t.Run("CopyMetaKeepOwner keeps the target's subjects", func(t *testing.T) {
		canvasesDir, metaDir := t.TempDir(), t.TempDir()
		seedSubjects(t, canvasesDir, metaDir, "src")
		if _, err := Create(canvasesDir, metaDir, "dst", "", "", "", Ref{Subject: "sub-dan", Address: "dan@example.com"}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := SetOwnerIf(metaDir, "dst", Ref{Subject: "sub-erin", Address: "erin@example.com"}, func(Ref) bool { return true }); err != nil {
			t.Fatal(err)
		}
		if err := CopyMetaKeepOwner(metaDir, "src", "dst", Ref{Subject: "sub-erin", Address: "erin@example.com"}, nil); err != nil {
			t.Fatal(err)
		}
		// Same-owner overwrite: the source's grants (and their subjects) come
		// across; the owner and previous owner are the target's own.
		wantSubjects(t, metaDir, "dst", "sub-erin", "sub-dan", map[string]string{"bob@example.com": "sub-bob"})
	})
}

// TestCopyAcrossOwnersNeverCarriesTheSourceSubject: an overwrite copy onto a
// canvas someone else owns records the target owner's subject -- or none,
// when the target owner has none -- never the source owner's.
func TestCopyAcrossOwnersNeverCarriesTheSourceSubject(t *testing.T) {
	for name, target := range map[string]Ref{
		"target owner with a subject":    {Subject: "sub-dan", Address: "dan@example.com"},
		"target owner without a subject": {Address: "dan@example.com"},
		"admin-owned target":             {Address: "admin"},
	} {
		t.Run(name, func(t *testing.T) {
			canvasesDir, metaDir := t.TempDir(), t.TempDir()
			seedSubjects(t, canvasesDir, metaDir, "src")
			if _, err := Create(canvasesDir, metaDir, "dst", "", "", "", target); err != nil {
				t.Fatal(err)
			}
			var asked Ref
			if err := CopyMetaKeepOwner(metaDir, "src", "dst", target, func(src Ref) bool {
				asked = src
				return src.Address != target.Address
			}); err != nil {
				t.Fatal(err)
			}
			if asked != (Ref{Subject: "sub-alice", Address: "alice@example.com"}) {
				t.Errorf("keepTargetGrants asked about %+v, want the source owner with its subject", asked)
			}
			owner, grants, err := LoadOwnerGrants(metaDir, "dst")
			if err != nil {
				t.Fatal(err)
			}
			if owner != target {
				t.Errorf("target owner = %+v, want %+v (never the source's subject sub-alice)", owner, target)
			}
			if len(grants) != 0 {
				t.Errorf("target grants = %+v, want the target's own (none)", grants)
			}
			if o, p, _ := rawSubjects(t, metaDir, "dst"); o != target.Subject || p != "" {
				t.Errorf("stored owner_subject %q previous %q, want %q and none", o, p, target.Subject)
			}
		})
	}
}

func TestCreateRecordsAndKeepsTheOwnerSubject(t *testing.T) {
	canvasesDir, metaDir := t.TempDir(), t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "c", "", "", "", Ref{Subject: "sub-alice", Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	wantSubjects(t, metaDir, "c", "sub-alice", "", nil)
	// A subject with no label is never recorded.
	if _, err := Create(canvasesDir, metaDir, "bare", "", "", "", Ref{Subject: "sub-x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(metaPath(metaDir, "bare")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a subject-only owner wrote metadata (stat err %v), want none", err)
	}
	// An existing owner without a subject is not pinned by a later create.
	if _, err := Create(canvasesDir, metaDir, "legacy", "", "", "", Ref{Address: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(canvasesDir, metaDir, "legacy", "", "", "", Ref{Subject: "sub-bob", Address: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	wantSubjects(t, metaDir, "legacy", "", "", nil)
}

func TestUpdateSubjects(t *testing.T) {
	canvasesDir, metaDir := t.TempDir(), t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "c", "T", "", "", Ref{Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := AddGrant(metaDir, "c", Grant{Kind: GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(metaPath(metaDir, "c"))
	if err != nil {
		t.Fatal(err)
	}

	// An edit reporting no change writes nothing.
	if changed, err := UpdateSubjects(metaDir, "c", func(s *Subjects) bool { s.Owner.Subject = "x"; return false }); err != nil || changed {
		t.Fatalf("no-change UpdateSubjects = %v, %v", changed, err)
	}
	if after, _ := os.ReadFile(metaPath(metaDir, "c")); !bytes.Equal(before, after) {
		t.Fatal("a no-change edit wrote the file")
	}

	// Only subject fields are written back, whatever else the edit touched.
	changed, err := UpdateSubjects(metaDir, "c", func(s *Subjects) bool {
		s.Owner = Ref{Subject: "sub-alice", Address: "mallory@example.com"}
		s.PreviousOwner = Ref{Subject: "sub-p", Address: "p@example.com"}
		s.Grants[0].TargetSubject = "sub-bob"
		s.Grants[0].Target = "mallory@example.com"
		return true
	})
	if err != nil || !changed {
		t.Fatalf("UpdateSubjects = %v, %v", changed, err)
	}
	owner, grants, _ := LoadOwnerGrants(metaDir, "c")
	if owner != (Ref{Subject: "sub-alice", Address: "alice@example.com"}) || grants[0] != (Grant{Kind: GrantUser, Role: RoleViewer, Target: "bob@example.com", TargetSubject: "sub-bob"}) {
		t.Errorf("after UpdateSubjects: owner %+v grants %+v; want only subjects changed", owner, grants)
	}
	if info, _ := Get(canvasesDir, metaDir, "c"); info.Title != "T" || info.PreviousOwner.Address != "" {
		t.Errorf("after UpdateSubjects: %+v; want title kept and no previous-owner label", info)
	}

	// Stripping the subjects again restores the file byte for byte.
	if _, err := UpdateSubjects(metaDir, "c", func(s *Subjects) bool {
		s.Owner.Subject, s.PreviousOwner.Subject, s.Grants[0].TargetSubject = "", "", ""
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(metaPath(metaDir, "c")); !bytes.Equal(before, after) {
		t.Fatalf("after strip:\n%s\nwant:\n%s", after, before)
	}

	// No metadata file: nothing is recorded, so edit is not called.
	if _, err := Create(canvasesDir, metaDir, "bare", "", "", "", Ref{}); err != nil {
		t.Fatal(err)
	}
	if changed, err := UpdateSubjects(metaDir, "bare", func(*Subjects) bool { t.Error("edit called for a canvas with no metadata"); return true }); err != nil || changed {
		t.Fatalf("UpdateSubjects(bare) = %v, %v", changed, err)
	}

	// Unreadable metadata is an error and is left as it is.
	if err := os.WriteFile(metaPath(metaDir, "bad"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateSubjects(metaDir, "bad", func(*Subjects) bool { return true }); !errors.Is(err, ErrMetaUnreadable) {
		t.Fatalf("UpdateSubjects(corrupt) = %v, want ErrMetaUnreadable", err)
	}
}

// TestUpdateSubjectsLeavesUnknownFieldsAlone: metadata carrying a field meta
// does not model, at the top level or in a grant, is refused unwritten, so
// writing the subjects back can never drop it.
func TestUpdateSubjectsLeavesUnknownFieldsAlone(t *testing.T) {
	metaDir := t.TempDir()
	files := map[string]string{
		"top":   `{"owner":"alice@example.com","from_a_newer_scrim":{"x":1}}`,
		"grant": `{"owner":"alice@example.com","grants":[{"kind":"user","target":"bob@example.com","note":"kept"}]}`,
	}
	for id, body := range files {
		if err := os.WriteFile(metaPath(metaDir, id), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for id, body := range files {
		changed, err := UpdateSubjects(metaDir, id, func(s *Subjects) bool {
			t.Errorf("%s: edit called", id)
			s.Owner.Subject = "sub-alice"
			return true
		})
		if !errors.Is(err, ErrMetaUnknownFields) || changed {
			t.Errorf("UpdateSubjects(%s) = %v, %v; want ErrMetaUnknownFields", id, changed, err)
		}
		if got, _ := os.ReadFile(metaPath(metaDir, id)); string(got) != body {
			t.Errorf("%s rewritten: %s", id, got)
		}
	}
}
