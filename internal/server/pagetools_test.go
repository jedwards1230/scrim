package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/toolconn/toolconntest"
)

// pageHub is a tool hub with alice's page "board", which reads search from notes
// and is shared with bob, who may edit it, and carol, who may view it. All three
// are trusted page authors: pageauthors_test.go is about those who aren't.
type pageHub struct {
	*toolHub
	alice, bob, carol *browser
	devices           map[string]string
	held              atomic.Int32 // calls that hold made wait
}

const boardTools = `{"tools":{"notes":["search"]}}`

func newPageHub(t *testing.T) *pageHub {
	t.Helper()
	h := &pageHub{toolHub: newToolHubWith(t, "search", "missing", "write", "other"), devices: map[string]string{}}
	h.alice, h.bob, h.carol = h.signIn("alice"), h.signIn("bob"), h.signIn("carol")
	h.trust("alice", "bob", "carol")
	h.create("alice", "board")
	h.put("alice", "board", "index.html", "<!doctype html><title>Board</title><p>v1</p>")
	h.put("alice", "board", "scrim.json", boardTools)
	h.share("board", "bob", "editor")
	h.share("board", "carol", "viewer")
	return h
}

// trust makes these people the operator's list of page authors.
func (h *pageHub) trust(people ...string) {
	h.s.hubCfg.pageAuthors = nil
	for _, name := range people {
		h.s.hubCfg.pageAuthors = append(h.s.hubCfg.pageAuthors, name+"@example.com")
	}
}

// writers are who the hub says wrote canvas id.
func (h *pageHub) writers(id string) writers {
	defer h.s.lockCanvas(id)()
	return h.s.writersOf(id)
}

// push replaces every file of the canvas with a page that says body.
func (h *pageHub) push(subject, id, body string) {
	h.t.Helper()
	archive := buildTar(h.t, []tarEntry{regFile("index.html", "<!doctype html><title>Board</title><p>"+body), regFile("scrim.json", boardTools)})
	h.must(subject, http.MethodPost, "/api/push/"+id, string(archive))
}

// as sends a request of subject's laptop, or the admin token's for "admin".
func (h *pageHub) as(subject, method, path, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	token := "test-push-token"
	if subject != "admin" {
		if h.devices[subject] == "" {
			raw, _, err := h.s.devices.Mint("laptop", subject+"@example.com", subject)
			if err != nil {
				h.t.Fatal(err)
			}
			h.devices[subject] = raw
		}
		token = h.devices[subject]
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	// A canvas with editors takes no change that doesn't say what it is based on.
	parts := append(strings.Split(path, "/"), "", "")
	if push := parts[2] == "push"; method != http.MethodGet && (push || slices.Contains([]string{"files", "snapshots", "copy"}, parts[4])) {
		target := parts[3]
		if parts[4] == "copy" { // the version of what is overwritten
			var to struct{ To string }
			_ = json.Unmarshal([]byte(body), &to)
			target = to.To
		}
		if canvas.Exists(h.s.canvasesDir, target) {
			version, err := h.s.canvasVersion(target)
			if err != nil {
				h.t.Fatal(err)
			}
			req.Header.Set("If-Match", `"`+version+`"`)
		}
	}
	rec := httptest.NewRecorder()
	h.s.routes().ServeHTTP(rec, req)
	return rec
}

func (h *pageHub) must(subject, method, path, body string) string {
	h.t.Helper()
	rec := h.as(subject, method, path, body)
	if rec.Code >= 300 {
		h.t.Fatalf("%s: %s %s = %d %s", subject, method, path, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func (h *pageHub) create(subject, id string) {
	h.t.Helper()
	h.must(subject, http.MethodPost, "/api/canvases", `{"id":"`+id+`"}`)
}

func (h *pageHub) put(subject, id, file, body string) {
	h.t.Helper()
	h.must(subject, http.MethodPut, "/api/canvases/"+id+"/files/"+file, body)
}

func (h *pageHub) share(id, subject, role string) {
	h.t.Helper()
	h.must("alice", http.MethodPost, "/api/canvases/"+id+"/grants", `{"kind":"user","target":"`+subject+`@example.com","role":"`+role+`"}`)
}

func (h *pageHub) unshare(id, subject string) {
	h.t.Helper()
	h.must("alice", http.MethodDelete, "/api/canvases/"+id+"/grants/"+url.PathEscape(subject+"@example.com"), "")
}

// send is fetch with a body and more headers.
func (b *browser) send(method, path, body string, more http.Header) (int, string) {
	b.h.t.Helper()
	req, err := http.NewRequest(method, b.h.url+path, strings.NewReader(body))
	if err != nil {
		b.h.t.Fatal(err)
	}
	req.Header = http.Header{"Sec-Fetch-Mode": {"cors"}, "Sec-Fetch-Site": {"same-origin"}}
	for k, v := range more {
		req.Header[k] = v
	}
	client := *b.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

// view is a page as a browser has it open: scrim's shell and the document in it.
type view struct {
	b                  *browser
	id, frame, mark    string
	shell, page        string
	shellHead, docHead http.Header
}

var frameTokenIn = regexp.MustCompile(`/__raw/([A-Za-z0-9_-]{43})/`)
var blockedMarkIn = regexp.MustCompile(`"X-Scrim-Blocked-Shell": "([A-Za-z0-9_-]{43})"`)

func (b *browser) open(path string) *view {
	b.h.t.Helper()
	v := &view{b: b, id: strings.Split(path, "/")[2]}
	resp := b.navigate(http.MethodGet, path)
	body, _ := io.ReadAll(resp.Body)
	m := frameTokenIn.FindStringSubmatch(string(body))
	if resp.StatusCode != http.StatusOK || m == nil {
		b.h.t.Fatalf("opening %s = %d", path, resp.StatusCode)
	}
	v.shell, v.shellHead, v.frame = string(body), resp.Header, m[1]
	if m := blockedMarkIn.FindStringSubmatch(v.shell); m != nil {
		v.mark = m[1]
	}
	resp = v.file("")
	body, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		b.h.t.Fatalf("the frame of %s = %d", path, resp.StatusCode)
	}
	v.page, v.docHead = string(body), resp.Header
	return v
}

// file loads another file of the page into its frame.
func (v *view) file(name string) *http.Response {
	v.b.h.t.Helper()
	return v.b.do(http.MethodGet, "/c/"+v.id+"/__raw/"+v.frame+"/"+name, http.Header{"Sec-Fetch-Dest": {"iframe"}, "Sec-Fetch-Mode": {"navigate"}}, false)
}

func (v *view) call(server, tool, args string) (int, string) {
	v.b.h.t.Helper()
	body, _ := json.Marshal(pageToolRequest{Frame: v.frame, Arguments: json.RawMessage(args)})
	status, answer := v.b.send(http.MethodPost, "/api/canvases/"+v.id+"/tools/"+server+"/"+tool, string(body), nil)
	return status, codeOr(answer)
}

// codeOr is the code in a refusal, or body itself.
func codeOr(body string) string {
	var refusal struct{ Code string }
	if json.Unmarshal([]byte(body), &refusal) == nil && refusal.Code != "" {
		return refusal.Code
	}
	return strings.TrimSpace(body)
}

func (v *view) state() pageToolsResponse {
	v.b.h.t.Helper()
	status, body := v.b.fetch(http.MethodGet, "/api/canvases/"+v.id+"/tools")
	var st pageToolsResponse
	if status != http.StatusOK || json.Unmarshal([]byte(body), &st) != nil {
		v.b.h.t.Fatalf("GET tools = %d %s", status, body)
	}
	return st
}

func (v *view) answer(question string) (int, string) {
	v.b.h.t.Helper()
	status, body := v.b.send(http.MethodPost, "/api/canvases/"+v.id+"/tools/approval", `{"question":"`+question+`"}`, nil)
	return status, codeOr(body)
}

func (v *view) allow() {
	v.b.h.t.Helper()
	if status, body := v.answer(v.state().Question); status != http.StatusNoContent {
		v.b.h.t.Fatalf("allowing = %d %s", status, body)
	}
}

// allowed opens id as a person who is connected to notes and allowed it.
func (h *pageHub) allowed(b *browser, person, id string) *view {
	h.t.Helper()
	if b.state("notes") != "connected" {
		b.mustConnect("notes", person)
	}
	v := b.open("/c/" + id + "/")
	v.allow()
	v.wants(`"person":"` + person + `"`)
	return v
}

// wants makes a call and expects its answer to hold want: data, or a code.
func (v *view) wants(want string) {
	v.b.h.t.Helper()
	if status, body := v.call("notes", "search", `{"q":1}`); !strings.Contains(body, want) {
		v.b.h.t.Errorf("a call = %d %.200s, want %s", status, body, want)
	}
}

func TestPageReadsAsWhoeverLooks(t *testing.T) {
	h := newPageHub(t)
	v := h.alice.open("/c/board/")
	st := v.state()
	if st.Approved || st.Asked || !st.Owned || len(st.Servers) != 1 || st.Servers[0].Name != "notes" ||
		st.Servers[0].State != "disconnected" || !slices.Equal(st.Servers[0].Tools, []string{"search"}) {
		t.Fatalf("state = %+v", st)
	}
	v.wants("approve")
	v.allow()
	v.wants("connect") // allowed, but nothing to read with
	h.alice.mustConnect("notes", "alice")
	if status, body := v.call("notes", "search", `{"q":"x"}`); status != http.StatusOK || body != `{"arguments":{"q":"x"},"person":"alice","tool":"search"}` {
		t.Fatalf("call = %d %s", status, body)
	}
	// Two people, one page.
	h.allowed(h.bob, "bob", "board").wants(`"person":"bob"`)
	v.wants(`"person":"alice"`)
	other := h.carol.open("/c/board/")
	if st := other.state(); st.Approved || st.Owned || st.Owner != "alice@example.com" {
		t.Errorf("carol's state = %+v", st)
	}
	for name, want := range map[string]string{"Al": "Al (alice@example.com)", "Al\u202e": "alice@example.com"} {
		if _, _, err := h.s.accounts.Upsert(account.Profile{Subject: "alice", Email: "alice@example.com", EmailVerified: true, Name: name}); err != nil {
			t.Fatal(err)
		}
		if st := other.state(); st.Owner != want {
			t.Errorf("the owner %q is shown as %q", name, st.Owner)
		}
	}
	h.carol.mustConnect("notes", "carol")
	other.wants("approve") // nobody allows it for somebody else

	resp := h.alice.do(http.MethodGet, "/api/canvases/board/tools", http.Header{}, false)
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("headers = %v", resp.Header)
	}
}

// TestPageToolCallNeedsEverything breaks one condition of a call at a time.
func TestPageToolCallNeedsEverything(t *testing.T) {
	h := newPageHub(t)
	v := h.allowed(h.alice, "alice", "board")

	t.Run("a browser session", func(t *testing.T) {
		h.as("alice", http.MethodGet, "/api/status", "") // makes her device
		actor := func(token string) http.Header {
			return http.Header{
				"Authorization": {"Bearer " + token}, actorHeaderID: {"alice"}, actorHeaderEmail: {"alice@example.com"}, actorHeaderIssuer: {h.idp.Issuer()},
			}
		}
		body, _ := json.Marshal(pageToolRequest{Frame: v.frame, Arguments: json.RawMessage(`{}`)})
		for name, header := range map[string]http.Header{
			"nobody":           {},
			"admin push token": {"Authorization": {"Bearer test-push-token"}},
			"device token":     {"Authorization": {"Bearer " + h.devices["alice"]}},
			"forwarded agent":  actor("test-attestor-token"),
			"actor on admin":   actor("test-push-token"),
		} {
			for path, method := range map[string]string{
				"": http.MethodGet, "/approval": http.MethodPost, "/approval?": http.MethodDelete, "/notes/search": http.MethodPost,
			} {
				req := httptest.NewRequest(method, "/api/canvases/board/tools"+path, strings.NewReader(string(body)))
				req.Header = http.Header{"Sec-Fetch-Site": {"same-origin"}}
				for k, v := range header {
					req.Header[k] = v
				}
				rec := httptest.NewRecorder()
				h.s.routes().ServeHTTP(rec, req)
				if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
					t.Errorf("%s: %s %q = %d, want 401 or 403", name, method, path, rec.Code)
				}
			}
			// Nor beside her session.
			if status, _ := h.alice.send(http.MethodPost, "/api/canvases/board/tools/notes/search", string(body), header); name != "nobody" && status != http.StatusForbidden {
				t.Errorf("%s beside a session = %d, want 403", name, status)
			}
		}
		if status, _ := h.alice.send(http.MethodPost, "/api/canvases/board/tools/notes/search", string(body), http.Header{"Sec-Fetch-Site": {"cross-site"}}); status != http.StatusForbidden {
			t.Errorf("another site = %d, want 403", status)
		}
	})
	t.Run("view access of their own", func(t *testing.T) {
		carol := h.allowed(h.carol, "carol", "board")
		var link createGrantResponse
		_ = json.Unmarshal([]byte(h.must("alice", http.MethodPost, "/api/canvases/board/grants", `{"kind":"link"}`)), &link)
		k := link.LinkSecret
		h.unshare("board", "carol")
		carol.wants("not_found")
		byLink := h.carol.open("/c/board/?k=" + k)
		if status, body := byLink.b.fetch(http.MethodGet, "/api/canvases/board/tools?k="+k); status != http.StatusNotFound {
			t.Errorf("a link visitor's state = %d %s", status, body)
		}
		byLink.wants("not_found")
		// Being let in again is not being asked again.
		h.share("board", "carol", "viewer")
		h.carol.open("/c/board/").wants("approve")
	})
	t.Run("a frame that ended with an editor's access", func(t *testing.T) {
		alice := h.allowed(h.alice, "alice", "board")
		h.share("board", "bob", "editor")
		h.unshare("board", "bob")
		alice.wants("changed")
		h.alice.open("/c/board/").wants(`"person":"alice"`) // nothing to ask her
	})
	t.Run("the operator's list", func(t *testing.T) {
		h.put("alice", "board", "scrim.json", `{"tools":{"notes":["search","login-of-alice"],"elsewhere":["x"]}}`)
		w := h.allowed(h.alice, "alice", "board")
		if st := w.state(); len(st.Servers) != 1 || !slices.Equal(st.Servers[0].Tools, []string{"search"}) {
			t.Errorf("state = %+v, want what the operator lists only", st)
		}
		for _, call := range [][2]string{{"notes", "login-of-alice"}, {"elsewhere", "x"}} {
			if status, code := w.call(call[0], call[1], `{}`); status != http.StatusForbidden || code != "not_listed" {
				t.Errorf("%v = %d %s", call, status, code)
			}
		}
	})
	t.Run("a tool that only reads", func(t *testing.T) {
		h.put("alice", "board", "scrim.json", `{"tools":{"notes":["search","write","missing"]}}`)
		w := h.allowed(h.alice, "alice", "board")
		if status, code := w.call("notes", "write", `{}`); status != http.StatusForbidden || code != "not_read_only" {
			t.Errorf("write = %d %s", status, code)
		}
		if status, code := w.call("notes", "missing", `{}`); status != http.StatusForbidden || code != "no_access" {
			t.Errorf("missing = %d %s", status, code)
		}
	})
	t.Run("the page's own list", func(t *testing.T) {
		h.put("alice", "board", "scrim.json", `{"tools":{"notes":["other"]}}`)
		w := h.alice.open("/c/board/")
		w.allow()
		w.wants("not_listed")
	})
	t.Run("this document", func(t *testing.T) {
		h.put("alice", "board", "scrim.json", boardTools)
		w := h.allowed(h.alice, "alice", "board")
		h.put("alice", "board", "index.html", "<p>v2")
		w.wants("changed") // the open one is v1, whatever she allows now
		now := h.allowed(h.alice, "alice", "board")
		// Nor does it help that one to load the new page into its own frame.
		if body, _ := io.ReadAll(w.file("").Body); !strings.Contains(string(body), "<p>v2") {
			t.Errorf("the old frame loads %.80s", body)
		}
		w.wants("changed")
		now.wants(`"person":"alice"`)
		// Another session's frame, and one of another canvas.
		again := h.signIn("alice")
		again.mustConnect("notes", "alice")
		borrowed := *now
		borrowed.b = again
		borrowed.wants("changed")
		h.create("alice", "second")
		h.put("alice", "second", "index.html", "<p>")
		h.put("alice", "second", "scrim.json", boardTools)
		second := h.allowed(h.alice, "alice", "second")
		mixed := *second
		mixed.frame = now.frame
		mixed.wants("changed")
	})
	t.Run("this person's leave", func(t *testing.T) {
		w := h.allowed(h.alice, "alice", "board")
		if status, _ := h.alice.fetch(http.MethodDelete, "/api/canvases/board/tools/approval"); status != http.StatusNoContent {
			t.Fatalf("withdrawing = %d", status)
		}
		w.wants("approve")
		if status, _ := h.alice.fetch(http.MethodDelete, "/api/canvases/board/tools/approval"); status != http.StatusNoContent {
			t.Errorf("withdrawing nothing = %d", status)
		}
	})
}

// TestApprovalLasts lists what does and doesn't end an approval.
func TestApprovalLasts(t *testing.T) {
	h := newPageHub(t)
	const (
		keeps = `"person":"carol"`
		asks  = "approve"
	)
	// carol views, so for her every change is somebody else's. A step makes the
	// change as who it names.
	h.share("board", "carol", "editor")
	h.must("alice", http.MethodPost, "/api/canvases/board/snapshots", `{"label":"first"}`)
	edit := func(who string) func() {
		return func() { h.put(who, "board", "index.html", "<p>by "+who+time.Now().String()) }
	}
	for _, step := range []struct {
		name   string
		change func()
		want   string
	}{
		{"nothing", func() {}, keeps},
		{"her own write", edit("carol"), keeps},
		{"her own edit", func() {
			h.put("carol", "board", "note.txt", "one")
			h.must("carol", http.MethodPatch, "/api/canvases/board/files/note.txt", `{"old_string":"one","new_string":"two"}`)
		}, keeps},
		{"her own next one", edit("carol"), keeps},
		{"the owner's write", edit("alice"), keeps}, // both are authors she trusts
		{"another editor's write", edit("bob"), keeps},
		{"the admin token's write", edit("admin"), "not_trusted"}, // whoever held it
		{"a push of hers", func() { h.push("carol", "board", "pushed") }, keeps},
		{"a push of the owner's", func() { h.push("alice", "board", "pushed") }, keeps},
		{"her write on top of another's", func() { edit("bob")(); edit("carol")() }, keeps},
		{"another tool, by somebody else", func() { h.put("bob", "board", "scrim.json", `{"tools":{"notes":["search","other"]}}`) }, asks},
		{"that tool taken out again", func() { h.put("bob", "board", "scrim.json", boardTools) }, keeps},
		{"her own change of tools", func() { h.put("carol", "board", "scrim.json", `{"tools":{"notes":["search","other"]}}`) }, asks},
		{"her own change back", func() { h.put("carol", "board", "scrim.json", boardTools) }, keeps},
		{"a tool in and out and in again", func() {
			for _, tools := range []string{`{}`, boardTools} {
				h.put("alice", "board", "scrim.json", tools)
			}
		}, keeps},
		{"her own revert", func() {
			edit("carol")() // saves the version before it, with the same tools
			var saved []struct{ Name string }
			_ = json.Unmarshal([]byte(h.must("carol", http.MethodGet, "/api/canvases/board/snapshots", "")), &saved)
			h.must("carol", http.MethodPost, "/api/canvases/board/snapshots/"+saved[0].Name+"/revert", "")
		}, asks},
		{"an edit on the hub's disk", func() {
			path := filepath.Join(canvas.Dir(h.s.canvasesDir, "board"), "index.html")
			if err := os.WriteFile(path, []byte("<p>from nowhere"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, asks},
		{"her write on top of that", func() {
			path := filepath.Join(canvas.Dir(h.s.canvasesDir, "board"), "index.html")
			if err := os.WriteFile(path, []byte("<p>from nowhere else"), 0o644); err != nil {
				t.Fatal(err)
			}
			h.put("carol", "board", "note.txt", "three")
		}, asks},
		{"another title", func() { h.create("alice", "board") }, keeps},
		{"more people", func() { h.share("board", "dave", "viewer") }, keeps},
		{"a new owner", func() { h.must("admin", http.MethodPost, "/api/canvases/board/transfer", `{"to":"bob@example.com"}`) }, asks},
	} {
		if h.writers("board") == nil {
			h.push("alice", "board", "whole again")
		}
		h.allowed(h.carol, "carol", "board")
		step.change()
		t.Run(step.name, func(t *testing.T) {
			v := h.carol.open("/c/board/")
			if status, body := v.call("notes", "search", `{}`); !strings.Contains(body, step.want) {
				t.Errorf("a call = %d %s, want %s", status, body, step.want)
			}
			if got := v.state(); got.Approved != (step.want == keeps) {
				t.Errorf("state = %+v", got)
			}
		})
	}
	t.Run("a copy", func(t *testing.T) {
		h.allowed(h.bob, "bob", "board")
		h.must("bob", http.MethodPost, "/api/canvases/board/copy", `{"to":"bobs"}`)
		h.bob.open("/c/bobs/").wants(asks)
	})
	t.Run("a copy over it", func(t *testing.T) {
		h.allowed(h.bob, "bob", "bobs")
		h.must("bob", http.MethodPost, "/api/canvases/board/copy", `{"to":"bobs","overwrite":true}`)
		h.bob.open("/c/bobs/").wants(asks)
	})
	t.Run("deleted and made again", func(t *testing.T) {
		h.allowed(h.bob, "bob", "bobs")
		h.must("bob", http.MethodDelete, "/api/canvases/bobs", "")
		h.create("bob", "bobs")
		h.put("bob", "bobs", "index.html", "<p>")
		h.put("bob", "bobs", "scrim.json", boardTools)
		h.bob.open("/c/bobs/").wants(asks)
	})
}

func TestApprovalIsForWhatWasShown(t *testing.T) {
	h := newPageHub(t)
	v := h.bob.open("/c/board/")
	question := v.state().Question
	h.put("alice", "board", "scrim.json", `{"tools":{"notes":["search","other"]}}`)
	if status, code := v.answer(question); status != http.StatusConflict || code != "changed" {
		t.Errorf("an old answer = %d %s", status, code)
	}
	if st := v.state(); st.Approved || st.Asked {
		t.Errorf("state = %+v", st)
	}
	h.put("alice", "board", "scrim.json", `{}`)
	if status, code := v.answer(v.state().Question); status != http.StatusForbidden || code != "not_listed" {
		t.Errorf("allowing nothing = %d %s", status, code)
	}
	if h.s.pageTools.isBlocked("board") {
		t.Error("a refused approval left its mark")
	}
}

func TestPageToolLimits(t *testing.T) {
	h := newPageHub(t)
	v := h.allowed(h.alice, "alice", "board")
	fill := func(n int) string { return `"` + strings.Repeat("a", n-2) + `"` }
	if status, body := v.call("notes", "search", `{"q":`+fill(maxPageToolArgs-6)+`}`); status != http.StatusOK {
		t.Errorf("64 KiB of arguments = %d %.80s", status, body)
	}
	for _, n := range []int{maxPageToolArgs - 5, maxPageToolArgs * 2} {
		if status, code := v.call("notes", "search", `{"q":`+fill(n)+`}`); status != http.StatusRequestEntityTooLarge || code != "arguments_too_large" {
			t.Errorf("more of them = %d %s", status, code)
		}
	}
	for _, args := range []string{`[1]`, `"x"`} {
		if status, _ := v.call("notes", "search", args); status != http.StatusBadRequest {
			t.Errorf("arguments %s = %d", args, status)
		}
	}

	answer := func(result *mcp.CallToolResult, err error) {
		h.notes.Set(func(k *toolconntest.Knobs) {
			k.Answer = func(context.Context, string, string, json.RawMessage) (*mcp.CallToolResult, error) {
				return result, err
			}
		})
	}
	text := func(s string) []mcp.Content { return []mcp.Content{&mcp.TextContent{Text: s}} }
	answer(&mcp.CallToolResult{Content: text(strings.Repeat("a", 9<<20))}, nil)
	if status, code := v.call("notes", "search", `{}`); status != http.StatusFailedDependency || code != "result_too_large" {
		t.Errorf("9 MiB back = %d %.80s", status, code)
	}
	answer(&mcp.CallToolResult{Content: text("no such note"), IsError: true}, nil)
	if status, body := v.call("notes", "search", `{}`); status != http.StatusFailedDependency || body != "tool_error" {
		t.Errorf("a tool's own error = %d %s", status, body)
	}
	h.notes.Set(func(k *toolconntest.Knobs) {
		k.Answer = nil
		k.Serve = func(w http.ResponseWriter, _ *http.Request) bool { http.Error(w, "down", 500); return true }
	})
	if status, code := v.call("notes", "search", `{}`); status != http.StatusFailedDependency || code != "down" {
		t.Errorf("a server that is down = %d %s", status, code)
	}
	h.notes.Set(func(k *toolconntest.Knobs) { k.Serve = nil })

	t.Run("at once", func(t *testing.T) {
		release := h.hold()
		answers := make(chan string, maxPageToolCalls)
		for range maxPageToolCalls {
			go func() { _, body := v.call("notes", "search", `{}`); answers <- body }()
		}
		h.waitCalls(maxPageToolCalls)
		if status, code := v.call("notes", "search", `{}`); status != http.StatusTooManyRequests || code != "busy" {
			t.Errorf("one more = %d %s", status, code)
		}
		// Somebody else on the same page has calls of their own.
		h.bob.open("/c/board/").wants("approve")
		release()
		for range maxPageToolCalls {
			if body := <-answers; !strings.Contains(body, `held`) {
				t.Errorf("a call = %s", body)
			}
		}
	})
	t.Run("in a burst", func(t *testing.T) {
		h.s.pageToolLimits.page = newRateLimiter(3, 0.001, 10)
		h.notes.Set(func(k *toolconntest.Knobs) { k.Answer = nil })
		for range 3 {
			v.wants("alice")
		}
		v.wants("rate_limited")
		h.bob.open("/c/board/").wants("approve")
	})
}

// hold makes tools wait until release.
func (h *pageHub) hold() (release func()) {
	gate := make(chan struct{})
	h.notes.Set(func(k *toolconntest.Knobs) {
		k.Answer = func(context.Context, string, string, json.RawMessage) (*mcp.CallToolResult, error) {
			h.held.Add(1)
			select {
			case <-gate:
			case <-time.After(20 * time.Second):
			}
			return &mcp.CallToolResult{StructuredContent: map[string]any{"held": true}}, nil
		}
	})
	return func() { close(gate) }
}

func (h *pageHub) waitCalls(n int) {
	h.t.Helper()
	before := time.Now()
	for {
		under := h.underWay()
		if under == n && int(h.held.Load()) >= n {
			return
		}
		if time.Since(before) > 10*time.Second {
			h.t.Fatalf("%d calls under way, want %d", under, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestPageToolCallsStop ends access while a call is under way.
func TestPageToolCallsStop(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(h *pageHub, v *view)
		want string
	}{
		{"withdrawn", func(h *pageHub, v *view) { v.b.fetch(http.MethodDelete, "/api/canvases/board/tools/approval") }, "ended"},
		{"unshared", func(h *pageHub, v *view) { h.unshare("board", "carol") }, "ended"},
		{"deleted", func(h *pageHub, v *view) { h.must("alice", http.MethodDelete, "/api/canvases/board", "") }, "ended"},
		{"a new owner", func(h *pageHub, v *view) {
			h.must("admin", http.MethodPost, "/api/canvases/board/transfer", `{"to":"bob@example.com"}`)
		}, "ended"},
		{"signed out", func(h *pageHub, v *view) { v.b.do(http.MethodPost, "/auth/logout", navigation(), false) }, "ended"},
		{"disconnected", func(h *pageHub, v *view) { v.b.fetch(http.MethodDelete, "/api/tool-connections/notes") }, "ended"},
		{"account disabled", func(h *pageHub, v *view) {
			h.must("admin", http.MethodPatch, "/api/accounts/carol", `{"disabled":true}`)
		}, "ended"},
		{"changed by another", func(h *pageHub, v *view) { h.put("bob", "board", "index.html", "<p>other") }, "changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newPageHub(t)
			v := h.allowed(h.carol, "carol", "board")
			defer h.hold()()
			got := make(chan string, 1)
			go func() { _, body := v.call("notes", "search", `{}`); got <- body }()
			h.waitCalls(1)
			tc.end(h, v)
			select {
			case body := <-got:
				if body != tc.want {
					t.Errorf("the call = %s, want %s", body, tc.want)
				}
			case <-time.After(5 * time.Second):
				t.Error("the call went on")
			}
		})
	}
}

// TestPageToolCallStopsWithItsPage is a tab that closes.
func TestPageToolCallStopsWithItsPage(t *testing.T) {
	h := newPageHub(t)
	v := h.allowed(h.alice, "alice", "board")
	defer h.hold()()
	ctx, leave := context.WithCancel(context.Background())
	body, _ := json.Marshal(pageToolRequest{Frame: v.frame, Arguments: json.RawMessage(`{}`)})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.url+"/api/canvases/board/tools/notes/search", strings.NewReader(string(body)))
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	done := make(chan error, 1)
	go func() { _, err := h.alice.client.Do(req); done <- err }() //nolint:bodyclose // it fails
	h.waitCalls(1)
	leave()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	h.waitCalls(0)
}

func (h *pageHub) reopenPageTools() {
	h.t.Helper()
	h.s.pageTools = openPageTools(h.s.metaDir)
}

func TestApprovalsSurviveARestart(t *testing.T) {
	h := newPageHub(t)
	v := h.allowed(h.alice, "alice", "board")
	h.reopenPageTools()
	v.wants(`"person":"alice"`)
	path := filepath.Join(h.s.metaDir, pageToolsFile)
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	if status, _ := h.alice.fetch(http.MethodDelete, "/api/canvases/board/tools/approval"); status != http.StatusNoContent {
		t.Fatal(status)
	}
	h.reopenPageTools()
	v.wants("approve")

	v.allow()
	for _, tc := range []struct {
		name  string
		spoil func() error
	}{
		{"corrupt", func() error { return os.WriteFile(path, []byte("{"), 0o600) }},
		{"without its lists", func() error { return os.WriteFile(path, []byte(`{"version":1,"approvals":[]}`), 0o600) }},
		{"with empty lists of nothing", func() error { return os.WriteFile(path, []byte(`{"version":1,"blocked":[],"approvals":null}`), 0o600) }},
		{"about nobody", func() error {
			return os.WriteFile(path, []byte(`{"version":1,"blocked":[],"approvals":[{"canvas":"board"}]}`), 0o600)
		}},
		{"another build", func() error { return os.WriteFile(path, []byte(`{"version":2}`), 0o600) }},
		{"unreadable", func() error { return errors.Join(os.Remove(path), os.Mkdir(path, 0o700)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.spoil(); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(path)
			h.reopenPageTools()
			w := h.alice.open("/c/board/")
			w.wants("approve")
			if status, body := h.alice.fetch(http.MethodGet, "/api/canvases/board/tools"); status != http.StatusServiceUnavailable {
				t.Errorf("state = %d %s", status, body)
			}
			if status, body := h.alice.fetch(http.MethodDelete, "/api/canvases/board/tools/approval"); status != http.StatusServiceUnavailable {
				t.Errorf("withdrawing = %d %s", status, body)
			}
			// Not a page of its own making: any canvas has the block now.
			h.must("alice", http.MethodPost, "/api/canvases", `{"id":"plain"}`)
			h.put("alice", "plain", "index.html", "<p>")
			if v := h.alice.open("/c/plain/"); !strings.Contains(v.docHead.Get("Content-Security-Policy"), "connect-src") {
				t.Error("a canvas is served without the block")
			}
			if err := h.s.pageTools.approve(pageApproval{Subject: "alice", Canvas: "board"}); err == nil {
				t.Error("an approval was saved over it")
			}
			if after, _ := os.ReadFile(path); string(after) != string(before) {
				t.Error("the file was replaced")
			}
			if rec := h.as("admin", http.MethodGet, "/readyz", ""); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), pageToolsFile) {
				t.Errorf("readyz = %d %s", rec.Code, rec.Body)
			}
		})
	}
}

// ---- The block.

// hasBlock reports whether v was served with all of it.
func (v *view) hasBlock() error {
	root := v.b.h.url + "/c/" + v.id + "/__raw/" + v.frame + "/"
	csp := v.docHead.Get("Content-Security-Policy")
	switch {
	case !strings.HasPrefix(csp, "sandbox allow-scripts allow-modals; default-src "+root+" "), !strings.Contains(csp, "; connect-src "+root+" data: blob:; frame-src 'none'"):
		return fmt.Errorf("page policy = %q", csp)
	case strings.Contains(strings.ReplaceAll(csp, "frame-ancestors 'self'", ""), "'self'"):
		return fmt.Errorf("the page's policy names the whole hub: %q", csp)
	case v.docHead.Get("Connection-Allowlist") != "(response-origin)":
		return errors.New("no Connection-Allowlist")
	case !strings.HasPrefix(v.page, "<!doctype html>\n<script>\n"+frameGuardLean):
		return fmt.Errorf("the guard isn't first: %.80q", v.page)
	case !strings.HasPrefix(v.shellHead.Get("Content-Security-Policy"), "frame-src "+root+"; "):
		return fmt.Errorf("shell policy = %q", v.shellHead.Get("Content-Security-Policy"))
	case v.shellHead.Get("Cross-Origin-Opener-Policy") != "same-origin":
		return errors.New("the shell keeps its opener")
	case !strings.Contains(v.shell, `sandbox="allow-scripts allow-modals" allow=""`):
		return errors.New("the shell's frame has the ordinary sandbox")
	case v.docHead.Get("X-Frame-Options") != "" || v.shellHead.Get("X-Frame-Options") != "DENY":
		return errors.New("the page can't be framed, or its shell can")
	}
	return nil
}

func TestBlockCoversEveryDocument(t *testing.T) {
	h := newPageHub(t)
	const evil = `<script>top.leak = 1</script>`
	for name, body := range map[string]string{
		"page2.html": "\ufeff<html><body>" + evil + `<div><template ShadowRootMode="closed"><iframe></iframe></template></div>`,
		"notes.md":   "# Notes\n\n" + evil,
		"code.go":    "package x // " + evil,
		"a.svg":      `<svg xmlns="http://www.w3.org/2000/svg">` + evil + `</svg>`,
		"a.xhtml":    `<html xmlns="http://www.w3.org/1999/xhtml"><body>` + evil + `</body></html>`,
		"a.xml":      `<?xml version="1.0"?><html xmlns="http://www.w3.org/1999/xhtml"><body>` + evil + `</body></html>`,
		"app.js":     "1",
		"a.htm":      evil,
		"data.json":  "{}",
	} {
		h.put("alice", "board", name, body)
	}
	v := h.alice.open("/c/board/")
	if err := v.hasBlock(); err != nil {
		t.Error(err)
	}
	for _, name := range []string{"page2.html", "a.htm", "notes.md?view", "notes.md", "code.go?view", "index.html"} {
		resp := v.file(name)
		body, _ := io.ReadAll(resp.Body)
		w := *v
		w.page, w.docHead = string(body), resp.Header
		runs := strings.Contains(resp.Header.Get("Content-Security-Policy"), "allow-scripts")
		if err := w.hasBlock(); runs && err != nil || resp.StatusCode != http.StatusOK || !runs && strings.HasPrefix(name, "page2") {
			t.Errorf("%s = %d: %v", name, resp.StatusCode, err)
		}
		if strings.Contains(string(body), "\ufeff") {
			t.Errorf("%s has a byte order mark in the middle", name)
		}
		if runs && regexp.MustCompile(`(?i)[^-]shadowrootmode`).Match(body[len(frameGuardLean):]) {
			t.Errorf("%s lets the parser make a shadow root", name)
		}
	}
	for _, name := range []string{"a.svg", "a.xhtml", "a.xml", "app.js", "data.json", "nothing-here", "code.go"} {
		if resp := v.file(name); resp.Header.Get("Content-Security-Policy") != blockedFileCSP {
			t.Errorf("%s = %d, policy %q", name, resp.StatusCode, resp.Header.Get("Content-Security-Policy"))
		}
	}
	// Outside the frame, where nothing holds the page.
	for _, name := range []string{"page2.html", "a.svg", "notes.md?view", "index.html"} {
		resp := h.alice.do(http.MethodGet, "/c/board/"+name, http.Header{"Sec-Fetch-Dest": {"iframe"}}, false)
		if resp.Header.Get("Content-Security-Policy") != blockedFileCSP {
			t.Errorf("deep %s has policy %q", name, resp.Header.Get("Content-Security-Policy"))
		}
	}
	resp := h.alice.do(http.MethodGet, "/c/board/__raw/"+v.frame+"/page2.html?x=1", navigation(), false)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/c/board/" {
		t.Errorf("a tab of its own = %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	// A redirect would take what is in the address along, past the policy.
	for _, path := range []string{"/../../../../api/status", "//x", "/./x", "/a/../../b", "/%2e%2e/%2e%2e/x"} {
		resp := h.alice.do(http.MethodGet, "/c/board/__raw/"+v.frame+path, http.Header{"Sec-Fetch-Dest": {"empty"}}, false)
		if resp.StatusCode != http.StatusNotFound || resp.Header.Get("Location") != "" {
			t.Errorf("%s = %d to %q", path, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	// What has no guard has no links either where the frame goes.
	h.put("alice", "board", "bare", "<html><a href=//example.com>")
	h.put("alice", "board", "a.png", "png")
	v = h.alice.open("/c/board/")
	for name, want := range map[string]string{
		"a.svg": "text/plain", "a.xhtml": "text/plain", "a.xml": "text/plain", "bare": "text/plain", "data.json": "text/plain",
		"a.png": "image/png", "page2.html": "text/html",
	} {
		resp := h.alice.do(http.MethodGet, "/c/board/__raw/"+v.frame+"/"+name, http.Header{"Sec-Fetch-Dest": {"iframe"}}, false)
		if kind := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || !strings.HasPrefix(kind, want) {
			t.Errorf("going to %s = %d, %s", name, resp.StatusCode, kind)
		}
	}
	if kind := h.alice.do(http.MethodGet, "/c/board/__raw/"+v.frame+"/a.svg", http.Header{"Sec-Fetch-Dest": {"image"}}, false).Header.Get("Content-Type"); kind != "image/svg+xml" {
		t.Errorf("a drawing in the page is %s", kind)
	}

	// The gallery's picture of it runs nothing, as ever, and loads only its own
	// files. The page can't go there: it would get itself, with the guard.
	resp = h.alice.do(http.MethodGet, "/c/board/?"+previewQuery, http.Header{"Sec-Fetch-Dest": {"iframe"}}, true)
	root := strings.TrimSuffix(resp.Request.URL.Path, "/")
	csp, own := resp.Header.Get("Content-Security-Policy"), h.url+root+"/"
	if strings.HasSuffix(root, v.frame) {
		t.Error("the preview has the page's own frame token")
	}
	if resp := v.file("?" + previewQuery); !strings.Contains(resp.Header.Get("Content-Security-Policy"), "allow-scripts") {
		t.Errorf("the page's preview has policy %q", resp.Header.Get("Content-Security-Policy"))
	}
	if resp.StatusCode != http.StatusOK || csp != previewCSPAt(own) || !strings.HasPrefix(csp, "sandbox; ") || strings.Count(csp, "'self'") != 1 {
		t.Errorf("preview = %d, policy %q", resp.StatusCode, csp)
	}
}

func TestOldVersionsHaveTheBlock(t *testing.T) {
	h := newPageHub(t)
	h.put("alice", "board", "index.html", "<p>v2")
	var saved []struct{ Name string }
	_ = json.Unmarshal([]byte(h.must("alice", http.MethodGet, "/api/canvases/board/snapshots", "")), &saved)
	v := h.alice.open("/c/board/__history/" + saved[0].Name)
	root := h.url + "/c/board/__raw/" + v.frame + "/"
	if csp := v.docHead.Get("Content-Security-Policy"); !strings.HasPrefix(csp, "sandbox allow-scripts; default-src "+root) ||
		!strings.Contains(v.page, frameGuardLean) || strings.Contains(v.page, "scrim: \"tools\"") {
		t.Errorf("an old version: %q %.100s", csp, v.page)
	}
	if !strings.HasPrefix(v.shellHead.Get("Content-Security-Policy"), "frame-src "+root+";") {
		t.Errorf("its page = %v", v.shellHead)
	}
	now := h.allowed(h.alice, "alice", "board")
	now.frame = v.frame
	now.wants("changed")
}

// TestBlockIsForGood: a page can leave what it read where a later version of it
// looks, so what was once allowed keeps the block, whatever becomes of it.
func TestBlockIsForGood(t *testing.T) {
	h := newPageHub(t)
	// Not allowed by anyone yet, so nothing was read.
	h.put("alice", "board", "scrim.json", `{}`)
	old := h.alice.open("/c/board/")
	if old.hasBlock() == nil {
		t.Fatal("a page without tools has the block")
	}
	h.put("alice", "board", "scrim.json", boardTools)
	if resp := old.file(""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("the frame from before = %d, want 404", resp.StatusCode)
	}
	h.allowed(h.bob, "bob", "board")

	for _, step := range []struct {
		name   string
		change func()
	}{
		{"no tools", func() { h.put("alice", "board", "scrim.json", `{}`) }},
		{"no scrim.json", func() { h.must("alice", http.MethodDelete, "/api/canvases/board/files/scrim.json", "") }},
		{"withdrawn", func() { h.bob.fetch(http.MethodDelete, "/api/canvases/board/tools/approval") }},
		{"a hub restart", h.reopenPageTools},
		{"no tool servers any more", func() { h.s.tools = nil }},
		{"a new owner", func() { h.must("admin", http.MethodPost, "/api/canvases/board/transfer", `{"to":"bob@example.com"}`) }},
		{"deleted and made again", func() {
			h.must("bob", http.MethodDelete, "/api/canvases/board", "")
			h.create("bob", "board")
			h.put("bob", "board", "index.html", "<p>new")
		}},
	} {
		if step.name == "no scrim.json" && h.as("alice", http.MethodDelete, "/api/canvases/board/files/scrim.json", "").Code == http.StatusMethodNotAllowed {
			continue
		}
		step.change()
		if err := h.bob.open("/c/board/").hasBlock(); err != nil {
			t.Errorf("%s: %v", step.name, err)
		}
	}
}

func TestOrdinaryCanvasKeepsItsPolicy(t *testing.T) {
	h := newPageHub(t)
	h.create("alice", "plain")
	h.put("alice", "plain", "index.html", "<p>hi")
	for name, config := range map[string]string{
		"nothing": `{}`, "no servers": `{"tools":{}}`, "no tools": `{"tools":{"notes":[]}}`, "not JSON": `{`, "another shape": `{"tools":["x"]}`,
		"too big": `{"tools":{"notes":["` + strings.Repeat("a", maxCanvasConfig) + `"]}}`,
	} {
		h.put("alice", "plain", "scrim.json", config)
		v := h.alice.open("/c/plain/")
		if v.docHead.Get("Content-Security-Policy") != "sandbox "+frameSandboxPolicy || strings.Contains(v.page, "scrim: \"tools\"") ||
			v.shellHead.Get("Content-Security-Policy") != shellCSP || strings.Contains(v.shell, "tools-") {
			t.Errorf("%s: policy %q", name, v.docHead.Get("Content-Security-Policy"))
		}
	}
	// Not through a link that leads elsewhere.
	path := filepath.Join(canvas.Dir(h.s.canvasesDir, "plain"), canvasConfigFile)
	other := filepath.Join(canvas.Dir(h.s.canvasesDir, "board"), canvasConfigFile)
	if err := errors.Join(os.Remove(path), os.Symlink(other, path)); err != nil {
		t.Fatal(err)
	}
	if h.s.blocks("plain") {
		t.Error("a symlink was followed")
	}
}

// TestBlockedPageReachesNobodyElse: what the shell and the hub refuse a page
// that reads tools, or read them once.
func TestBlockedPageReachesNobodyElse(t *testing.T) {
	h := newPageHub(t)
	h.must("alice", http.MethodPut, "/api/canvases/board/data/shared/seed", `"by its owner's agent"`)
	h.put("alice", "board", "scrim.json", `{}`)
	before := h.alice.open("/c/board/")
	put := func(b *browser, mark, scope string) int {
		status, _ := b.send(http.MethodPut, "/api/canvases/board/data/"+scope+"/k", `1`, http.Header{blockedShellHeader: {mark}, "Content-Type": {"application/json"}})
		return status
	}
	if got := put(h.alice, "", "shared"); got != http.StatusNoContent {
		t.Fatalf("shared storage without tools = %d", got)
	}
	if got := put(h.alice, "", "viewer"); got != http.StatusNoContent {
		t.Fatalf("viewer storage without tools = %d", got)
	}
	h.put("alice", "board", "scrim.json", boardTools)
	v := h.alice.open("/c/board/")
	if got := put(h.alice, v.mark, "shared"); got != http.StatusForbidden {
		t.Errorf("writing shared data = %d, want 403", got)
	}
	if status, _ := h.alice.send(http.MethodDelete, "/api/canvases/board/data/shared/k", "", http.Header{blockedShellHeader: {v.mark}}); status != http.StatusForbidden {
		t.Errorf("deleting shared data = %d, want 403", status)
	}
	if status, body := h.alice.fetch(http.MethodGet, "/api/canvases/board/data/shared/seed"); status != http.StatusOK {
		t.Errorf("reading shared data = %d %s", status, body)
	}
	if _, body := h.alice.fetch(http.MethodGet, "/api/canvases/board/capabilities"); !strings.Contains(body, `"storage.shared":{"write":false}`) || !strings.Contains(body, `"storage.viewer":{"write":true}`) {
		t.Errorf("capabilities = %s", body)
	}
	if rec := h.as("alice", http.MethodPut, "/api/canvases/board/data/shared/seed", `2`); rec.Code != http.StatusNoContent {
		t.Errorf("her agent's shared data = %d", rec.Code)
	}
	// Her own data takes a shell with the block, and hers of this canvas.
	h.create("alice", "other")
	h.put("alice", "other", "index.html", "<p>hi")
	h.put("alice", "other", "scrim.json", boardTools)
	if before.mark != "" {
		t.Errorf("a shell without the block has the mark %s", before.mark)
	}
	for name, mark := range map[string]string{"none": "", "a frame token": v.frame, "bob's": h.bob.open("/c/board/").mark, "another page's": h.alice.open("/c/other/").mark} {
		if got := put(h.alice, mark, "viewer"); got != http.StatusConflict {
			t.Errorf("%s: writing her data = %d, want 409", name, got)
		}
		header := http.Header{blockedShellHeader: {mark}}
		for path, method := range map[string]string{"viewer": http.MethodGet, "viewer/k": http.MethodGet, "viewer/k?": http.MethodDelete, "local": http.MethodPost} {
			if status, body := h.alice.send(method, "/api/canvases/board/data/"+path, "", header); status != http.StatusConflict {
				t.Errorf("%s: %s %s = %d %s, want 409", name, method, path, status, body)
			}
		}
	}
	if got := put(h.alice, v.mark, "viewer"); got != http.StatusNoContent {
		t.Errorf("her data from her frame = %d", got)
	}
	// Also when the hub restarted or the tab was idle, and every frame token ended.
	h.s.frames.dropCanvas("board")
	if got := put(h.alice, v.mark, "viewer"); got != http.StatusNoContent {
		t.Errorf("her data after the frame token ended = %d", got)
	}
	if status, body := h.alice.send(http.MethodPost, "/api/canvases/board/data/local", `["a","b"]`+"\n", http.Header{blockedShellHeader: {v.mark}}); status != http.StatusNoContent {
		t.Errorf("localStorage from her frame = %d %s", status, body)
	}
	for _, gone := range []string{"fullscreen; clipboard-write", "edit-toggle", `"line"`} {
		if strings.Contains(v.shell, gone) {
			t.Errorf("the shell still has %s", gone)
		}
	}
}

func TestConnectComesBackToThePage(t *testing.T) {
	h := newPageHub(t)
	connect := func(canvas string) *url.URL {
		h.notes.Set(func(k *toolconntest.Knobs) { k.Person = "alice" })
		req, _ := http.NewRequest(http.MethodPost, h.url+"/tool-connections/notes/connect", strings.NewReader(url.Values{"canvas": {canvas}}.Encode()))
		req.Header = navigation()
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := h.alice.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.Request.URL
	}
	if at := connect("board"); at.Path != "/c/board/" || at.RawQuery != "result=connected&tool=notes" {
		t.Errorf("ended at %s", at)
	}
	for _, bad := range []string{"", "../x", "//example.com", "a/b"} {
		if at := connect(bad); at.Path != "/tokens" {
			t.Errorf("%q ended at %s", bad, at)
		}
	}
	h.notes.Set(func(k *toolconntest.Knobs) {
		k.Serve = func(w http.ResponseWriter, _ *http.Request) bool { http.Error(w, "down", 500); return true }
	})
	h.alice.fetch(http.MethodDelete, "/api/tool-connections/notes")
	if at := connect("board"); at.Path != "/c/board/" || at.Query().Get("result") != "failed" {
		t.Errorf("a server that is down ended at %s", at)
	}
}

func TestPageToolPaths(t *testing.T) {
	for path, want := range map[string]bool{
		"/api/canvases/a/tools": true, "/api/canvases/a/tools/approval": true, "/api/canvases/a/tools/n/t": true, "/api/canvases/a/tools/": true,
		"/api/canvases/tools": false, "/api/canvases/a/toolset": false, "/api/canvases/a/files/tools": false, "/api/canvases/a": false,
	} {
		if isPageToolPath(path) != want {
			t.Errorf("%s: want %v", path, want)
		}
	}
}
