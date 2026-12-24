package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
)

// TestPostFileRespectsRoles is TestCmdPostRespectsRoles for post_file, with the
// hub acting for a verified person as it does for a shared MCP server.
func TestPostFileRespectsRoles(t *testing.T) {
	idp := oidctest.New(t)
	people := map[string]string{}
	for _, who := range []string{"owner", "editor", "commenter", "viewer", "stranger"} {
		people["sub-"+who] = who + "@example.com"
	}
	h := startAccountsHub(t, idp.Issuer(), people)
	b := newHubBackend(h.url, "", h.attestor)
	b.attestor = true
	s := &server{backend: b, data: b}
	as := func(who string) context.Context {
		return ctxWithActor(context.Background(), actor{ID: "sub-" + who, Email: who + "@example.com", ClientID: "test-client", Issuer: h.issuer})
	}
	state := func() string {
		t.Helper()
		data, err := b.ReadFile(as("owner"), "report", "notes.md")
		if err != nil {
			t.Fatal(err)
		}
		all, err := b.List(as("owner"))
		if err != nil || len(all) != 1 {
			t.Fatalf("owner's canvases = %v, %v", all, err)
		}
		return all[0].Title + ": " + string(data) + " (" + all[0].Owner + ")"
	}
	// post updates the canvas as who and checks the outcome: "" is success,
	// anything else must be in the error, with content, title and owner kept.
	post := func(who, title, body, version, wantErr string) {
		t.Helper()
		before := ""
		if wantErr != "" {
			before = state()
		}
		res, _, err := s.handlePostFile(as(who), nil, postFileInput{ID: "report", Name: "notes.md", Title: title, Content: body, ExpectedVersion: version})
		if err != nil {
			t.Fatal(err)
		}
		if wantErr == "" {
			if res.IsError || !strings.Contains(state(), ": "+body+" (owner@example.com)") || !strings.HasPrefix(state(), title) {
				t.Fatalf("%s: post = %q, now %q", who, mustText(t, res), state())
			}
			return
		}
		if !res.IsError || !strings.Contains(mustText(t, res), wantErr) {
			t.Errorf("%s (title %q): post = %v %q, want an error with %q", who, title, res.IsError, mustText(t, res), wantErr)
		}
		if after := state(); after != before {
			t.Errorf("%s (title %q): a refused post changed %q to %q", who, title, before, after)
		}
	}
	version := func() string {
		t.Helper()
		_, out, err := s.handleListFiles(as("owner"), nil, listFilesInput{ID: "report"})
		if err != nil || out.Version == "" {
			t.Fatalf("list_files: %+v, %v", out, err)
		}
		return out.Version
	}
	grant := func(who string) {
		t.Helper()
		if _, err := b.ShareCanvas(as("owner"), "report", "user", who+"@example.com", who); err != nil {
			t.Fatal(err)
		}
	}

	post("owner", "", "one", "", "")
	grant("viewer")
	grant("commenter")
	for _, title := range []string{"", "Retitled"} {
		post("owner", title, "two", "", "")
		for _, who := range []string{"viewer", "commenter", "stranger", "editor"} {
			post(who, title+"!", "not mine", "", "403")
			post(who, "", "not mine", "", "403")
		}
	}

	grant("editor")
	for _, title := range []string{"", "Edited"} {
		reviewed := version()
		for _, who := range []string{"owner", "editor"} {
			post(who, title, "unreviewed", "", "expected_version")
		}
		for _, who := range []string{"viewer", "commenter", "stranger"} {
			post(who, title, "not mine", reviewed, "403")
		}
		post("editor", title, "three", reviewed, "")
		post("owner", title, "stale", reviewed, "409")
	}

	if err := b.WriteFile(context.WithValue(as("owner"), expectedVersionKey{}, version()), "report", "index.html", []byte("page")); err != nil {
		t.Fatal(err)
	}
	post("editor", "", "over a page", version(), "already exists")

	// A version belongs to a canvas somebody looked at.
	for _, in := range []postFileInput{
		{Name: "a.md", Content: "x", ExpectedVersion: "ABC"},
		{Name: "a.md", Content: "x", ExpectedVersion: "ABC", ID: "missing"},
	} {
		if res, _, _ := s.handlePostFile(as("owner"), nil, in); !res.IsError {
			t.Errorf("post_file with a version and id %q succeeded", in.ID)
		}
	}
	if all, err := b.List(as("owner")); err != nil || len(all) != 1 {
		t.Errorf("a refused post left a canvas behind: %v, %v", all, err)
	}
}
