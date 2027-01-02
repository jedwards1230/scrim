package mcpserver

import (
	"strings"
	"testing"
)

func TestToolCanvasVersionRoundTrip(t *testing.T) {
	ctx := t.Context()
	b := newHubBackendAgainstRealHub(t)
	s := &server{backend: b}
	if _, err := b.Add(ctx, "report", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := b.WriteFile(ctx, "report", "index.html", []byte("first")); err != nil {
		t.Fatal(err)
	}
	res, listing, err := s.handleListFiles(ctx, nil, listFilesInput{ID: "report"})
	if err != nil || res.IsError || listing.Version == "" || strings.Contains(listing.Version, `"`) {
		t.Fatalf("list_files: %+v, %+v, %v", listing, res, err)
	}
	res, _, err = s.handleReadFile(ctx, nil, readFileInput{ID: "report", Path: "index.html"})
	if err != nil || res.IsError || mustText(t, res) != "first" || res.Meta["version"] != listing.Version {
		t.Fatalf("read_file: %+v, %v", res, err)
	}
	if _, err := b.ShareCanvas(ctx, "report", "user", "bob@example.com", "editor"); err != nil {
		t.Fatal(err)
	}
	res, _, err = s.handleWriteFile(ctx, nil, writeFileInput{ID: "report", Path: "index.html", Content: "must not replace"})
	if err != nil || !res.IsError || !strings.Contains(mustText(t, res), "expected_version") {
		t.Fatalf("unversioned replacement: %+v %v", res, err)
	}
	res, _, err = s.handleWriteFile(ctx, nil, writeFileInput{ID: "report", Path: "other.txt", Content: "other", ExpectedVersion: listing.Version})
	if err != nil || res.IsError {
		t.Fatalf("write_file: %+v, %v", res, err)
	}
	_, updated, err := s.handleListFiles(ctx, nil, listFilesInput{ID: "report"})
	if err != nil || updated.Version == "" || updated.Version == listing.Version {
		t.Fatalf("version did not advance: %+v, %v", updated, err)
	}
	res, _, err = s.handleEditFile(ctx, nil, editFileInput{ID: "report", Path: "index.html", OldString: "first", NewString: "second", ExpectedVersion: listing.Version})
	if err != nil || !res.IsError || !strings.Contains(mustText(t, res), updated.Version) || !strings.Contains(mustText(t, res), "re-read") {
		t.Fatalf("edit_file should report a recoverable conflict: %+v, %v", res, err)
	}
	data, err := b.ReadFile(ctx, "report", "index.html")
	if err != nil || string(data) != "first" {
		t.Fatalf("stale edit changed file: %q, %v", data, err)
	}
	_, history, err := s.handleSnaps(ctx, nil, snapsInput{ID: "report"})
	if err != nil || len(history.Snapshots) != 1 {
		t.Fatalf("only the accepted edit should have an undo point: %+v, %v", history, err)
	}
	undo := history.Snapshots[0]
	if rev := undo.Revision; rev == nil || rev.Base != listing.Version || rev.Result != updated.Version || rev.Actor.Principal != "admin" {
		t.Fatalf("cannot identify the change: %+v", rev)
	}
	res, _, err = s.handleRevert(ctx, nil, revertInput{ID: "report", Snapshot: undo.Name, ExpectedVersion: updated.Version})
	if err != nil || res.IsError {
		t.Fatalf("restore guarded write: %+v, %v", res, err)
	}
	_, restored, err := s.handleListFiles(ctx, nil, listFilesInput{ID: "report"})
	if err != nil || restored.Version == listing.Version || restored.Version == updated.Version || len(restored.Files) != 1 || restored.Files[0].Path != "index.html" {
		t.Fatalf("restore should recover original files at a fresh revision: %+v, %v", restored, err)
	}
}

func TestToolGrantRoles(t *testing.T) {
	ctx := t.Context()
	b := newHubBackendAgainstRealHub(t)
	s := &server{backend: b}
	if _, err := b.Add(ctx, "report", "", "", ""); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"viewer", "commenter", "contributor", "editor"} {
		in := shareCanvasInput{ID: "report", TargetKind: "user", Target: "bob@example.com"}
		if role != "viewer" {
			in.Role = role
		}
		res, grant, err := s.handleShareCanvas(ctx, nil, in)
		if err != nil || res.IsError || grant.Role != role {
			t.Fatalf("share_canvas: %+v, %+v, %v", grant, res, err)
		}
		res, out, err := s.handleListGrants(ctx, nil, listGrantsInput{ID: "report"})
		if err != nil || res.IsError || len(out.Grants) != 1 || out.Grants[0].Role != role {
			t.Fatalf("list_grants: %+v, %+v, %v", out, res, err)
		}
	}
	for _, forbidden := range []shareCanvasInput{
		{ID: "report", TargetKind: "link", Role: "editor"},
		{ID: "report", TargetKind: "link", Role: "contributor"},
		{ID: "report", TargetKind: "everyone", Role: "contributor"},
	} {
		res, _, err := s.handleShareCanvas(ctx, nil, forbidden)
		if err != nil || !res.IsError {
			t.Errorf("%s %s grant should be rejected: %+v, %v", forbidden.Role, forbidden.TargetKind, res, err)
		}
	}
}
