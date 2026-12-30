package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/toolconn/toolconntest"
)

// snapshots are the names of canvas id's saved versions, newest first.
func (h *pageHub) snapshots(id string) []string {
	h.t.Helper()
	var saved []struct{ Name string }
	if err := json.Unmarshal([]byte(h.must("alice", http.MethodGet, "/api/canvases/"+id+"/snapshots", "")), &saved); err != nil || len(saved) == 0 {
		h.t.Fatalf("snapshots = %v %v", saved, err)
	}
	var names []string
	for _, s := range saved {
		names = append(names, s.Name)
	}
	return names
}

func (h *pageHub) revert(subject, id, name string) {
	h.t.Helper()
	h.must(subject, http.MethodPost, "/api/canvases/"+id+"/snapshots/"+name+"/revert", "")
}

// save is an edit in b's browser.
func (h *pageHub) save(b *browser, id, file, body string) {
	h.t.Helper()
	version, err := h.s.canvasVersion(id)
	if err != nil {
		h.t.Fatal(err)
	}
	if status, answer := b.send(http.MethodPut, "/api/canvases/"+id+"/files/"+file, body, http.Header{"If-Match": {`"` + version + `"`}}); status != http.StatusNoContent {
		h.t.Fatalf("saving in the browser = %d %s", status, answer)
	}
}

func (h *pageHub) onDisk(id, file, body string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(canvas.Dir(h.s.canvasesDir, id), file), []byte(body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// toAdmin makes id a canvas of the admin's, as canvases from before accounts are.
func (h *pageHub) toAdmin(id string) {
	h.t.Helper()
	if _, ok, err := canvas.TransferOwnerIf(h.s.metaDir, id, canvas.Ref{Address: "admin"}, func(canvas.Ref) bool { return true }); err != nil || !ok {
		h.t.Fatal(ok, err)
	}
}

// TestWritersOfEveryChange walks one canvas through every way of changing its
// files, and says after each who may have written them. "?" is that nobody knows.
func TestWritersOfEveryChange(t *testing.T) {
	h := newPageHub(t)
	dave := h.signIn("dave")
	h.share("board", "carol", "editor")
	h.share("board", "dave", "editor")
	var mixed, unknown string // snapshots
	push := func() { h.push("alice", "board", "whole") }
	for _, step := range []struct {
		name   string
		change func()
		id     string
		want   string
	}{
		{"made", func() { h.create("alice", "new") }, "new", "alice"},
		{"written by its owner", func() { h.put("alice", "new", "index.html", "<p>") }, "new", "alice"},
		{"PUT", func() { h.put("bob", "board", "plan.md", "one") }, "board", "alice bob"},
		{"made again where it is", func() { h.create("alice", "board") }, "board", "alice bob"},
		{"PATCH", func() {
			h.must("carol", http.MethodPatch, "/api/canvases/board/files/plan.md", `{"old_string":"one","new_string":"two"}`)
		}, "board", "alice bob carol"},
		{"saved in the browser", func() { h.save(dave, "board", "plan.md", "three") }, "board", "alice bob carol dave"},
		{"pushed", push, "board", "alice"},
		{"pushed by another", func() { h.push("bob", "board", "bob's") }, "board", "bob"},
		{"pushed as it was", func() { h.push("alice", "board", "bob's") }, "board", "alice"},

		// A browser's saves in a row share the version from before the first.
		{"a first save", func() {
			h.put("alice", "board", "plan.md", "one")
			h.save(dave, "board", "plan.md", "two")
		}, "board", "alice dave"},
		{"a save that shares its undo", func() { h.save(dave, "board", "plan.md", "three") }, "board", "alice dave"},
		{"undone", func() { h.revert("alice", "board", h.snapshots("board")[0]) }, "board", "alice"},

		{"saved as a version", func() {
			h.put("bob", "board", "plan.md", "bob's")
			h.must("alice", http.MethodPost, "/api/canvases/board/snapshots", `{"label":"mixed"}`)
			mixed = h.snapshots("board")[0]
		}, "board", "alice bob"},
		{"pushed over it", push, "board", "alice"},
		{"back to that version", func() { h.revert("carol", "board", mixed) }, "board", "alice bob carol"},
		{"back to what the push replaced", func() {
			h.put("dave", "board", "plan.md", "dave's")
			push()
			h.revert("alice", "board", h.snapshots("board")[0])
		}, "board", "alice bob carol dave"},

		{"a new copy", func() {
			h.share("new", "bob", "editor")
			h.push("bob", "new", "bob's")
			h.must("alice", http.MethodPost, "/api/canvases/new/copy", `{"to":"copied"}`)
		}, "copied", "alice bob"},
		{"a copy over another canvas", func() {
			h.must("alice", http.MethodPost, "/api/canvases/board/copy", `{"to":"copied","overwrite":true}`)
		}, "copied", "alice bob carol dave"},
		{"deleted and made by another", func() {
			h.must("alice", http.MethodDelete, "/api/canvases/copied", "")
			h.create("carol", "copied")
		}, "copied", "carol"},

		{"one file posted", func() { h.must("dave", http.MethodPut, "/api/push/doc", string(postArchive(t, "notes.md", "one"))) }, "doc", "dave"},
		{"posted by another", func() {
			h.must("dave", http.MethodPost, "/api/canvases/doc/grants", `{"kind":"user","target":"bob@example.com","role":"editor"}`)
			h.must("bob", http.MethodPut, "/api/push/doc", string(postArchive(t, "notes.md", "two")))
		}, "doc", "bob"},

		{"written by dave's agent", func() {
			push()
			actor := attestedActor(h.s, "dave", "dave@example.com")
			version, _ := h.s.canvasVersion("board")
			actor["If-Match"] = `"` + version + `"`
			req := httptest.NewRequest(http.MethodPut, "/api/canvases/board/files/plan.md", strings.NewReader("agent"))
			req.Header.Set("Authorization", "Bearer test-attestor-token")
			for k, v := range actor {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.s.routes().ServeHTTP(rec, req)
			if rec.Code >= 300 {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
		}, "board", "alice dave"},

		{"transferred", func() {
			h.must("admin", http.MethodPost, "/api/canvases/board/transfer", `{"to":"bob@example.com"}`)
			h.must("admin", http.MethodPost, "/api/canvases/board/transfer", `{"to":"alice@example.com"}`)
		}, "board", "alice dave"},
		{"identities recorded", func() { h.must("admin", http.MethodPost, identityMigrationPath+"?mode=apply", "") }, "board", "alice dave"},
		{"moved to the operator", func() {
			h.s.hubCfg.operatorEmail = "carol@example.com"
			h.toAdmin("new")
			if answer := h.must("admin", http.MethodPost, operatorMigrationPath, ""); !strings.Contains(answer, `"new"`) {
				t.Fatal(answer)
			}
		}, "new", "bob"},
		{"changed on the hub's disk", func() { h.onDisk("board", "plan.md", "disk") }, "board", "alice dave"},

		{"written with the admin token", func() { h.put("admin", "board", "plan.md", "whose?") }, "board", "?"},
		{"written after that", func() {
			h.put("alice", "board", "plan.md", "alice's")
			h.must("alice", http.MethodPost, "/api/canvases/board/snapshots", `{"label":"unknown"}`)
			unknown = h.snapshots("board")[0]
		}, "board", "?"},
		{"pushed whole", push, "board", "alice"},
		{"back to the unknown", func() { h.revert("alice", "board", unknown) }, "board", "?"},
		{"a copy of the unknown", func() { h.must("alice", http.MethodPost, "/api/canvases/board/copy", `{"to":"another"}`) }, "another", "?"},
		{"pushed with the admin token", func() { push(); h.push("admin", "board", "whose?") }, "board", "?"},

		{"a write that failed", func() {
			push()
			version, _ := h.s.canvasVersion("board")
			change, ok := h.s.startChange(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/", nil), "board", version, "file.write")
			if !ok {
				t.Fatal("no change")
			}
			h.s.rollbackChange(change)
		}, "board", "alice"},
		{"a write that the hub's end cut short", func() {
			version, _ := h.s.canvasVersion("board")
			if _, ok := h.s.startChange(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/", nil), "board", version, "file.write"); !ok {
				t.Fatal("no change")
			}
		}, "board", "?"},
		{"a canvas from before there was a record", func() {
			if err := os.MkdirAll(canvas.Dir(h.s.canvasesDir, "old"), 0o755); err != nil {
				t.Fatal(err)
			}
			h.onDisk("old", "index.html", "<p>")
			if _, err := canvas.CreateStrict(h.s.canvasesDir, h.s.metaDir, "old", "", "", "", canvas.Ref{Subject: "alice", Address: "alice@example.com"}); err != nil {
				t.Fatal(err)
			}
			h.put("alice", "old", "index.html", "<p>one file of it")
		}, "old", "?"},
	} {
		step.change()
		got := h.writers(step.id)
		if want := strings.Fields(step.want); step.want == "?" && got != nil || step.want != "?" && !slices.Equal(got, want) {
			t.Fatalf("%s: writers = %q, want %s", step.name, []string(got), step.want)
		}
	}

	// The record goes with the canvas.
	h.must("alice", http.MethodDelete, "/api/canvases/board", "")
	if _, err := os.Stat(h.s.writersPath("board")); !os.IsNotExist(err) {
		t.Errorf("a deleted canvas left its record: %v", err)
	}
}

// losses are the ways a page stops being by trusted people only. alice and bob
// are trusted, and bob may edit alice's board. carol views it. dave isn't
// trusted, and neither is erin, who never signed in.
var losses = []struct {
	name string
	lose func(h *pageHub)
	// owner is what alice is told, "" if the page isn't hers any more.
	owner string
	// quiet is a change that no request makes, so that a call under way only
	// ends as its answer comes.
	quiet bool
}{
	{"a new editor", func(h *pageHub) { h.share("board", "dave", "editor") }, `{"can_edit":["dave@example.com"]}`, false},
	{"a viewer made an editor", func(h *pageHub) {
		h.share("board", "dave", "viewer")
		h.share("board", "dave", "editor")
	}, `{"can_edit":["dave@example.com"]}`, false},
	{"an editor who never signed in", func(h *pageHub) { h.share("board", "erin", "editor") }, `{"can_edit":["erin@example.com"]}`, false},
	{"a group that may edit", func(h *pageHub) {
		h.must("alice", http.MethodPost, "/api/canvases/board/grants", `{"kind":"group","target":"team","role":"editor"}`)
	}, `{"can_edit":["the group team"]}`, false},
	{"a group that is named like an author", func(h *pageHub) {
		h.must("alice", http.MethodPost, "/api/canvases/board/grants", `{"kind":"group","target":"bob@example.com","role":"editor"}`)
	}, `{"can_edit":["the group bob@example.com"]}`, false},
	{"everyone may edit", func(h *pageHub) {
		h.must("alice", http.MethodPost, "/api/canvases/board/grants", `{"kind":"everyone","role":"editor"}`)
	}, `{"can_edit":["everyone who is signed in"]}`, false},
	{"an editor who left", func(h *pageHub) {
		h.share("board", "dave", "editor")
		h.put("dave", "board", "x.js", "dave()")
		h.unshare("board", "dave")
	}, `{"written_by_others":true}`, false},
	{"trusted hands on top of that", func(h *pageHub) {
		h.share("board", "dave", "editor")
		h.put("dave", "board", "x.js", "dave()")
		h.unshare("board", "dave")
		h.put("alice", "board", "index.html", "<p>alice again")
	}, `{"written_by_others":true}`, false},
	{"an old version with it", func(h *pageHub) {
		h.share("board", "dave", "editor")
		h.push("dave", "board", "dave's")
		h.unshare("board", "dave")
		h.push("alice", "board", "alice's")
		h.revert("alice", "board", h.snapshots("board")[0])
	}, `{"written_by_others":true}`, false},
	{"a copy of a page with it", func(h *pageHub) {
		h.create("alice", "draft")
		h.share("draft", "carol", "viewer")
		h.share("draft", "dave", "editor")
		h.push("dave", "draft", "dave's")
		h.unshare("draft", "dave")
		h.must("alice", http.MethodPost, "/api/canvases/draft/copy", `{"to":"board","overwrite":true}`)
	}, `{"written_by_others":true}`, false},
	{"the admin token's change", func(h *pageHub) { h.put("admin", "board", "x.js", "whose()") }, `{"written_by_others":true}`, false},
	{"a new owner", func(h *pageHub) {
		h.must("admin", http.MethodPost, "/api/canvases/board/transfer", `{"to":"dave@example.com"}`)
	}, "", false},
	{"an author's account disabled", func(h *pageHub) {
		h.must("admin", http.MethodPatch, "/api/accounts/bob", `{"disabled":true}`)
	}, `{"can_edit":["bob@example.com"]}`, false},
	{"an author off the list", func(h *pageHub) { h.trust("alice") }, `{"can_edit":["bob@example.com"]}`, true},
	{"the record gone", func(h *pageHub) { _ = os.Remove(h.s.writersPath("board")) }, `{"written_by_others":true}`, true},
	{"the record spoiled", func(h *pageHub) { _ = os.WriteFile(h.s.writersPath("board"), []byte(`{"writers":["alice"]`), 0o600) }, `{"written_by_others":true}`, true},
	{"the record of another version", func(h *pageHub) {
		_ = os.WriteFile(h.s.writersPath("board"), []byte(`{"version":"other","writers":["alice"]}`), 0o600)
	}, `{"written_by_others":true}`, true},
	{"a record of nobody", func(h *pageHub) {
		version, _ := h.s.canvasVersion("board")
		_ = os.WriteFile(h.s.writersPath("board"), []byte(`{"version":"`+version+`","writers":[]}`), 0o600)
	}, `{"written_by_others":true}`, true},
}

func newTrustHub(t *testing.T) *pageHub {
	h := newPageHub(t)
	h.signIn("dave")
	h.trust("alice", "bob", "nobody")
	return h
}

// TestUntrustedPageReadsNothing: whatever way the rule stops holding, the state,
// Allow and a call all say so, to somebody who had allowed the page.
func TestUntrustedPageReadsNothing(t *testing.T) {
	for _, tc := range losses {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newTrustHub(t)
			v := h.allowed(h.carol, "carol", "board")
			question := v.state().Question // as asked before
			tc.lose(h)
			if tc.owner == "" {
				h.must("dave", http.MethodPost, "/api/canvases/board/grants", `{"kind":"user","target":"carol@example.com"}`)
			}
			var served atomic.Int32
			h.notes.Set(func(k *toolconntest.Knobs) {
				k.Answer = func(context.Context, string, string, json.RawMessage) (*mcp.CallToolResult, error) {
					served.Add(1)
					return nil, errors.New("called")
				}
			})

			w := h.carol.open("/c/board/")
			w.wants("not_trusted")
			if status, body := h.carol.fetch(http.MethodGet, "/api/canvases/board/tools"); status != http.StatusOK ||
				!strings.Contains(body, `"not_trusted":{}`) || !strings.Contains(body, `"servers":[],"approved":false`) {
				t.Errorf("a viewer's state = %d %s", status, body)
			}
			for _, name := range []string{"dave@", "erin@", "bob@", "team"} {
				if _, body := h.carol.fetch(http.MethodGet, "/api/canvases/board/tools"); strings.Contains(body, name) && (tc.owner != "" || name != "dave@") {
					t.Errorf("a viewer is told of %s: %s", name, body)
				}
			}
			if status, code := w.answer(question); status != http.StatusForbidden || code != "not_trusted" {
				t.Errorf("allowing = %d %s", status, code)
			}
			if a, ok := h.s.pageTools.approval("carol", "board"); ok {
				t.Errorf("an approval is left: %+v", a)
			}
			h.notes.Set(func(k *toolconntest.Knobs) { k.Answer = nil })
			if served.Load() != 0 {
				t.Error("the tool server was called")
			}
			if tc.owner != "" {
				if _, body := h.alice.fetch(http.MethodGet, "/api/canvases/board/tools"); !strings.Contains(body, `"not_trusted":`+tc.owner) {
					t.Errorf("the owner's state = %s, want %s", body, tc.owner)
				}
			}

			// Trust regained is no approval regained, and a page that a trusted
			// author pushes whole is theirs alone.
			if tc.owner == "" {
				return
			}
			h.trust("alice", "bob")
			h.unshare("board", "bob")
			for _, ref := range []string{"dave@example.com", "erin@example.com", "team", "bob@example.com", "everyone"} {
				h.as("alice", http.MethodDelete, "/api/canvases/board/grants/"+ref, "")
			}
			h.push("alice", "board", "whole")
			v = h.carol.open("/c/board/")
			v.wants("approve")
			v.allow()
			v.wants(`"person":"carol"`)
		})
	}
}

// TestUntrustedPageStopsItsCalls loses the rule while a call is under way.
func TestUntrustedPageStopsItsCalls(t *testing.T) {
	for _, tc := range losses {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newTrustHub(t)
			v := h.allowed(h.carol, "carol", "board")
			release := h.hold()
			got := make(chan string, 1)
			go func() { _, body := v.call("notes", "search", `{}`); got <- body }()
			h.waitCalls(1)
			tc.lose(h)
			want := "ended"
			if tc.quiet {
				want = "not_trusted"
				release()
			} else {
				defer release()
			}
			select {
			case body := <-got:
				if body != want {
					t.Errorf("the call = %s, want %s", body, want)
				}
			case <-time.After(5 * time.Second):
				t.Error("the call went on")
			}
			if a, ok := h.s.pageTools.approval("carol", "board"); ok {
				t.Errorf("an approval is left: %+v", a)
			}
		})
	}
}

// TestNobodyListed is a hub without the setting: a page reads only as a viewer
// who is its one author.
func TestNobodyListed(t *testing.T) {
	h := newPageHub(t)
	h.trust()
	for _, b := range []*browser{h.alice, h.bob, h.carol} {
		if st := b.open("/c/board/").state(); st.NotTrusted == nil {
			t.Errorf("a page that bob may edit asks: %+v", st)
		}
	}
	h.trust("alice")
	if st := h.bob.open("/c/board/").state(); st.NotTrusted != nil || st.OwnOnly {
		t.Errorf("a trusted author's page that only its viewer may edit too = %+v", st)
	}
	h.trust()
	h.unshare("board", "bob")
	own := h.allowed(h.alice, "alice", "board")
	v := h.carol.open("/c/board/")
	v.wants("not_trusted")
	if !own.state().OwnOnly || v.state().OwnOnly {
		t.Error("the page's owner, and only she, has to be told that it reads for nobody else")
	}
	h.trust("alice")
	v.wants("approve")
	if own.state().OwnOnly {
		t.Error("a trusted author's page is said to work for her alone")
	}

	// Commenters and viewers write no code, whoever they are.
	h.must("alice", http.MethodPost, "/api/canvases/board/grants", `{"kind":"everyone","role":"commenter"}`)
	h.must("alice", http.MethodPost, "/api/canvases/board/grants", `{"kind":"group","target":"team"}`)
	h.allowed(h.carol, "carol", "board")
	h.create("bob", "bobs")
	h.push("bob", "bobs", "unshared")
	if st := h.bob.open("/c/bobs/").state(); st.OwnOnly || st.NotTrusted != nil {
		t.Errorf("a page nobody else sees = %+v", st)
	}

	// A page that names no tools has nothing to refuse.
	h.create("bob", "plain")
	h.put("bob", "plain", "index.html", "<p>")
	h.must("bob", http.MethodPost, "/api/canvases/plain/grants", `{"kind":"user","target":"carol@example.com"}`)
	if st := h.carol.open("/c/plain/").state(); st.NotTrusted != nil {
		t.Errorf("a page without tools = %+v", st)
	}

	// The admin token's canvas is nobody's.
	h.toAdmin("board")
	if st := h.carol.open("/c/board/").state(); st.NotTrusted == nil || st.Owned {
		t.Errorf("an admin-owned page = %+v", st)
	}
}

// TestPageAuthorIsAnAccount: an entry means whoever holds the address with the
// hub, never somebody who only says it.
func TestPageAuthorIsAnAccount(t *testing.T) {
	h := newPageHub(t)
	h.unshare("board", "bob")
	trusted := func() bool { return h.carol.open("/c/board/").state().NotTrusted == nil }

	h.trust("frank")
	if trusted() {
		t.Fatal("an entry of nobody's trusts alice")
	}
	for _, p := range []account.Profile{
		{Subject: "alice", Email: "frank@example.com"}, // not verified
		{Subject: "alice", Email: "alice@example.com", EmailVerified: true, Name: "frank@example.com"},
	} {
		if _, _, err := h.s.accounts.Upsert(p); err != nil {
			t.Fatal(err)
		}
		if trusted() {
			t.Errorf("%+v is trusted as frank", p)
		}
	}
	// The address is alice's by now, whoever else reports it.
	if _, _, err := h.s.accounts.Upsert(account.Profile{Subject: "mallory", Email: "alice@example.com", EmailVerified: true}); err != nil {
		t.Fatal(err)
	}
	h.trust("alice")
	if !trusted() {
		t.Error("alice lost her address")
	}
	if got := h.s.pageAuthor("alice@example.com"); got != "alice" {
		t.Errorf("alice's address is %q's", got)
	}
}

// pageAuthorsHub starts a hub on dir as an operator would, with this list.
func (h *pageHub) startWith(dir string, authors ...string) (*Server, error) {
	h.t.Helper()
	return NewHub(config.Config{Dir: dir, Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}, HubOptions{
		PushToken: "test-push-token", PageAuthors: authors, Tools: &h.cfg,
		OIDC: &oidc.Config{
			IssuerURL: h.idp.Issuer(), ClientID: h.idp.ClientID(), ClientSecret: h.idp.ClientSecret(),
			RedirectURL: h.url + "/auth/callback", SessionSecret: oidcTestSecret,
		},
	})
}

// TestAuthorsAreCheckedAtTheStart: a restart with a shorter list ends what people
// allowed the pages of whoever is off it, without anybody looking.
func TestAuthorsAreCheckedAtTheStart(t *testing.T) {
	for _, tc := range []struct {
		authors []string
		keeps   bool
	}{
		{[]string{"Alice@Example.com", " bob@example.com"}, true},
		{[]string{"alice@example.com"}, false},
		{nil, false},
	} {
		h := newTrustHub(t)
		h.allowed(h.carol, "carol", "board")
		s, err := h.startWith(h.s.cfg.Dir, tc.authors...)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := s.pageTools.approval("carol", "board"); ok != tc.keeps {
			t.Errorf("started with %q, carol's approval stays: %v", tc.authors, ok)
		}
	}
}

func TestPageAuthorsAreRefused(t *testing.T) {
	h := newPageHub(t)
	for _, bad := range [][]string{
		{"alice"}, {"*"}, {"*@example.com"}, {"@example.com"}, {"alice@"}, {""}, {"Alice <alice@example.com>"}, {"<alice@example.com>"},
		{"alice@example.com bob@example.com"}, {"alice@example.com;bob@example.com"}, {"fine@example.com", "team"}, {"alice@example.com", "ALICE@example.com"},
	} {
		s, err := h.startWith(t.TempDir(), bad...)
		if err == nil || s != nil {
			t.Errorf("%q is taken", bad)
		} else if strings.Contains(err.Error(), "example.com") {
			t.Errorf("the error quotes an address: %v", err)
		}
	}
	// A list that nothing would use is a setting gone wrong.
	if _, err := parsePageAuthors([]string{"alice@example.com"}, false); err == nil {
		t.Error("a list without tool servers is taken")
	}
	if got, err := parsePageAuthors(nil, false); err != nil || got != nil {
		t.Errorf("no list = %q %v", got, err)
	}
}

// TestNoWritersWithoutAccounts: only a hub where people sign in keeps the record.
func TestNoWritersWithoutAccounts(t *testing.T) {
	s, _ := newHubTestServer(t, nil, "")
	for _, req := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/canvases", `{"id":"x"}`},
		{http.MethodPut, "/api/canvases/x/files/index.html", "<p>"},
		{http.MethodPost, "/api/canvases/x/snapshots", `{}`},
	} {
		if rec := apiRequest(t, s, req.method, req.path, adminCreds, req.body); rec.Code >= 300 {
			t.Fatalf("%s = %d %s", req.path, rec.Code, rec.Body)
		}
	}
	if _, err := os.Stat(filepath.Join(s.metaDir, "content-writers")); !os.IsNotExist(err) {
		t.Errorf("an open hub keeps a record of writers: %v", err)
	}
	if found, _ := filepath.Glob(filepath.Join(s.cfg.VersionsDir(), "x", "*.writers")); len(found) > 0 {
		t.Errorf("and of a snapshot's: %q", found)
	}
}
