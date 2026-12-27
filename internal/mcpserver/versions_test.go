package mcpserver

import (
	"fmt"
	"testing"
)

// show_versions shows each caller the snapshots that snaps would and says
// whether they may restore one. read_file then gives them both sides.
func TestShowVersions(t *testing.T) {
	as := newFakeAS(t)
	h := startAccountsHub(t, as.server.URL, map[string]string{"alice": "alice@example.com", "bob": "bob@example.com"})
	h.seed(t, "report", "alice@example.com")
	b := newHubBackend(h.url, "", h.attestor)
	b.attestor = true
	s := &server{backend: b}
	person := func(who string) actor {
		return actor{ID: who, Email: who + "@example.com", ClientID: "chat", Issuer: h.issuer}
	}
	alice, bob := ctxWithActor(t.Context(), person("alice")), ctxWithActor(t.Context(), person("bob"))
	in := showVersionsInput{ID: "report"}

	res, _, _ := b.handleShowVersions(bob, nil, in)
	wantToolError(t, res, "canvas not found: report")
	if _, err := b.ShareCanvas(alice, "report", "user", "bob@example.com", "viewer"); err != nil {
		t.Fatal(err)
	}

	write := func(content string) string {
		t.Helper()
		_, now, _ := b.handleShowVersions(alice, nil, in)
		res, _, _ := s.handleWriteFile(alice, nil, writeFileInput{ID: "report", Path: "index.html", Content: content, ExpectedVersion: now.Version})
		if res.IsError {
			t.Fatal(mustText(t, res))
		}
		return now.Version
	}
	write("first")
	if _, err := b.Snap(alice, "report", "kept"); err != nil {
		t.Fatal(err)
	}
	base := write("second")

	_, got, _ := b.handleShowVersions(alice, nil, in)
	if !got.CanRestore || got.File != "index.html" || got.FileCount != 1 || got.Total != 3 || len(got.Snapshots) != 3 {
		t.Fatalf("owner sees %+v", got)
	}
	undo := got.Snapshots[0]
	if undo.Revision == nil || undo.Revision.Base != base || undo.Revision.Result != got.Version || got.Snapshots[1].Label != "kept" {
		t.Fatalf("newest first, with who changed what: %+v", got.Snapshots)
	}
	if _, got, _ = b.handleShowVersions(ctxWithGrantedScopes(alice, []string{scopeRead}), nil, in); got.CanRestore {
		t.Error("a connection that may only read is offered a restore")
	}

	_, seen, _ := b.handleShowVersions(bob, nil, in)
	if seen.CanRestore || seen.Total != 1 || len(seen.Snapshots) != 1 || seen.Snapshots[0].Label != "kept" {
		t.Fatalf("viewer sees %+v", seen)
	}
	res, _, _ = s.handleReadFile(bob, nil, readFileInput{ID: "report", Path: "index.html", Snapshot: seen.Snapshots[0].Name})
	if res.IsError || mustText(t, res) != "first" || res.Meta["version"] != nil {
		t.Errorf("the snapshot's file: %q, %v", mustText(t, res), res.Meta)
	}
	res, _, _ = s.handleReadFile(bob, nil, readFileInput{ID: "report", Path: "index.html", Snapshot: undo.Name})
	wantToolError(t, res, "hub responded 404: no such snapshot")
	res, _, _ = s.handleReadFile(alice, nil, readFileInput{ID: "report", Path: "../index.html", Snapshot: undo.Name})
	wantToolError(t, res, "must not contain")

	for i := range maxShownVersions {
		if _, err := b.Snap(alice, "report", fmt.Sprintf("n%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	_, got, _ = b.handleShowVersions(alice, nil, in)
	if len(got.Snapshots) != maxShownVersions || got.Total != maxShownVersions+3 || got.Snapshots[0].Label != fmt.Sprintf("n%d", maxShownVersions-1) {
		t.Errorf("%d of %d snapshots, newest %+v", len(got.Snapshots), got.Total, got.Snapshots[0])
	}
}

func TestReadSnapshotNeedsAHub(t *testing.T) {
	s := &server{backend: &localBackend{}, local: true}
	res, _, _ := s.handleReadFile(t.Context(), nil, readFileInput{ID: "report", Path: "index.html", Snapshot: "20260101-000000.000000000"})
	wantToolError(t, res, "snapshot requires a hub")
}
