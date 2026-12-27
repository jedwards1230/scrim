package mcpserver

import (
	"context"
	"fmt"
	"testing"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// show_versions shows people who can edit the snapshots and says whether they
// may restore one, and read_file gives them both sides. Nobody else sees any.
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
	if !got.CanEdit || !got.CanRestore || got.File != "index.html" || got.FileCount != 1 || got.Total != 3 || len(got.Snapshots) != 3 {
		t.Fatalf("owner sees %+v", got)
	}
	undo := got.Snapshots[0]
	if undo.Revision == nil || undo.Revision.Base != base || undo.Revision.Result != got.Version || got.Snapshots[1].Label != "kept" {
		t.Fatalf("newest first, with who changed what: %+v", got.Snapshots)
	}
	if _, got, _ = b.handleShowVersions(ctxWithGrantedScopes(alice, []string{scopeRead}), nil, in); got.CanRestore || got.Total != 3 {
		t.Errorf("a connection that may only read sees %+v", got)
	}

	res, seen, _ := b.handleShowVersions(bob, nil, in)
	if res.IsError || mustText(t, res) != "Only people who can edit report can see its older versions." {
		t.Errorf("a viewer is told %q", mustText(t, res))
	}
	if seen.ID != "report" || seen.CanEdit || seen.CanRestore || seen.Snapshots == nil || len(seen.Snapshots) != 0 || seen.Total != 0 || seen.Version != "" {
		t.Fatalf("viewer sees %+v", seen)
	}
	old := func(who context.Context, name string) *mcp.CallToolResult {
		res, _, _ := s.handleReadFile(who, nil, readFileInput{ID: "report", Path: "index.html", Snapshot: name})
		return res
	}
	kept := got.Snapshots[1]
	for _, name := range []string{undo.Name, kept.Name, "20200101-000000.000000000"} {
		wantToolError(t, old(bob, name), "hub responded 404: no such snapshot, or you may not edit this canvas")
	}
	if _, err := b.ShareCanvas(alice, "report", "user", "bob@example.com", "editor"); err != nil {
		t.Fatal(err)
	}
	for _, who := range []context.Context{alice, bob} {
		if res = old(who, kept.Name); res.IsError || mustText(t, res) != "first" || res.Meta["version"] != nil {
			t.Errorf("the snapshot's file: %q, %v", mustText(t, res), res.Meta)
		}
	}
	if _, seen, _ = b.handleShowVersions(bob, nil, in); !seen.CanEdit || !seen.CanRestore || seen.Total != 3 {
		t.Errorf("editor sees %+v", seen)
	}
	if _, err := b.ShareCanvas(alice, "report", "user", "bob@example.com", "viewer"); err != nil {
		t.Fatal(err)
	}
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
