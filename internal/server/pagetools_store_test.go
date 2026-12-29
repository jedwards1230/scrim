package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/toolconn/toolconntest"
)

// failSaves makes every save of the approvals fail until restore.
func (h *pageHub) failSaves() (restore func()) {
	h.t.Helper()
	p := h.s.pageTools
	real, file := p.path, filepath.Join(h.t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		h.t.Fatal(err)
	}
	set := func(path string) {
		p.writing.Lock()
		defer p.writing.Unlock()
		p.path = path
	}
	set(filepath.Join(file, pageToolsFile))
	return func() { set(real) }
}

func (b *browser) withdraw(id string) int {
	b.h.t.Helper()
	status, _ := b.fetch(http.MethodDelete, "/api/canvases/"+id+"/tools/approval")
	return status
}

// TestApprovalCountsOnceSaved: the approval and the canvas's block have to be on
// disk before a page gets anything.
func TestApprovalCountsOnceSaved(t *testing.T) {
	h := newPageHub(t)
	h.alice.mustConnect("notes", "alice")
	v := h.alice.open("/c/board/")
	question := v.state().Question

	restore := h.failSaves()
	if status, code := v.answer(question); status != http.StatusServiceUnavailable || code != "unavailable" {
		t.Errorf("allowing = %d %s", status, code)
	}
	v.wants("approve")
	restore()
	v.wants("approve")
	// The file may have changed all the same, so the canvas counts as blocked.
	if err := h.s.pageTools.flush(); err != nil {
		t.Fatal(err)
	}
	h.reopenPageTools()
	h.put("alice", "board", "scrim.json", `{}`)
	if !h.s.blocks("board") {
		t.Error("the canvas lost its block")
	}

	// While a save takes its time, other requests go on.
	h.put("alice", "board", "scrim.json", boardTools)
	v = h.alice.open("/c/board/")
	p, saved := h.s.pageTools, make(chan error, 1)
	p.writing.Lock()
	go func() {
		saved <- p.approve(pageApproval{Subject: "alice", Canvas: "slow", Content: "x"})
	}()
	waitFor(t, func() bool { return p.isBlocked("slow") })
	if _, ok := p.approval("alice", "slow"); ok {
		t.Error("an approval counts before it is saved")
	}
	v.wants("approve")
	p.writing.Unlock()
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	if _, ok := p.approval("alice", "slow"); !ok {
		t.Error("a saved approval doesn't count")
	}
}

// TestEndedApprovalStaysEnded has saves fail while an approval ends, and starts
// the hub again after.
func TestEndedApprovalStaysEnded(t *testing.T) {
	h := newPageHub(t)
	h.allowed(h.alice, "alice", "board")
	h.allowed(h.carol, "carol", "board")
	restore := h.failSaves()
	for range 2 {
		if status := h.alice.withdraw("board"); status != http.StatusServiceUnavailable {
			t.Errorf("withdrawing without a save = %d, want 503", status)
		}
	}
	restore()
	if status := h.alice.withdraw("board"); status != http.StatusNoContent {
		t.Errorf("withdrawing again = %d", status)
	}
	h.reopenPageTools()
	h.alice.open("/c/board/").wants("approve")

	// Nobody asks again after this one, so the hub has to try again itself.
	restore = h.failSaves()
	h.unshare("board", "carol")
	restore()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.s.pageTools.run(ctx) // as when the hub stops
	h.reopenPageTools()
	h.share("board", "carol", "viewer")
	h.carol.open("/c/board/").wants("approve")
}

// TestRunSavesApprovals: a hub that stops leaves nothing unsaved.
func TestRunSavesApprovals(t *testing.T) {
	h := newPageHub(t)
	h.allowed(h.alice, "alice", "board")
	h.put("alice", "board", "index.html", "<p>her own edit") // carried, not saved
	ctx, stop := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- h.s.Run(ctx) }()
	waitForState(t, h.s.cfg.StateFilePath())
	stop()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	h.reopenPageTools()
	h.alice.open("/c/board/").wants(`"person":"alice"`)
}

func TestApprovingAgainWritesNothing(t *testing.T) {
	h := newPageHub(t)
	v := h.allowed(h.alice, "alice", "board")
	if err := os.Remove(h.s.pageTools.path); err != nil {
		t.Fatal(err)
	}
	v.allow()
	if status := h.bob.withdraw("board"); status != http.StatusNoContent { // who has none
		t.Error(status)
	}
	if _, err := os.Stat(h.s.pageTools.path); !os.IsNotExist(err) {
		t.Errorf("saved again: %v", err)
	}
	v.wants(`"person":"alice"`)
}

// TestWithdrawingBeatsAnEditUnderWay: a change keeps its author's approval, which
// must not bring back one that they end meanwhile.
func TestWithdrawingBeatsAnEditUnderWay(t *testing.T) {
	h := newPageHub(t)
	h.allowed(h.alice, "alice", "board")
	if status := h.alice.withdraw("board"); status != http.StatusNoContent {
		t.Fatal(status)
	}
	h.s.carryApproval("board", "alice") // the edit read that she had one before
	if ids := h.s.pageTools.approvedCanvases("alice"); len(ids) != 0 {
		t.Errorf("approved = %v", ids)
	}
}

// TestLosingAccessEndsApprovals: getting the access back is not being asked
// again, whichever way it went.
func TestLosingAccessEndsApprovals(t *testing.T) {
	h := newPageHub(t)
	const board = "/c/board/"
	t.Run("a group", func(t *testing.T) {
		h.must("alice", http.MethodPost, "/api/canvases/board/grants", `{"kind":"group","target":"family","role":"viewer"}`)
		h.idp.Groups = []string{"family"}
		h.allowed(h.signIn("dave"), "dave", "board")
		again := h.signIn("dave") // nothing changed, so it holds
		again.mustConnect("notes", "dave")
		again.open(board).wants(`"person":"dave"`)
		h.idp.Groups = nil
		h.signIn("dave")
		h.idp.Groups = []string{"family"}
		back := h.signIn("dave")
		back.mustConnect("notes", "dave")
		back.open(board).wants("approve")
		h.idp.Groups = nil
	})
	t.Run("the account", func(t *testing.T) {
		h.allowed(h.carol, "carol", "board")
		h.allowed(h.bob, "bob", "board")
		h.must("admin", http.MethodPatch, "/api/accounts/carol", `{"disabled":true}`)
		h.must("admin", http.MethodPatch, "/api/accounts/carol", `{"disabled":false}`)
		if st := h.carol.open(board).state(); st.Approved || st.Asked {
			t.Errorf("state = %+v", st)
		}
		h.bob.open(board).wants(`"person":"bob"`)
	})
	t.Run("found out by a request", func(t *testing.T) {
		v := h.allowed(h.bob, "bob", "board")
		// Behind the hub's back, as when a sidecar is edited or put back.
		var bobs canvas.Grant
		n, err := canvas.RemoveGrant(h.s.metaDir, "board", func(g canvas.Grant) bool {
			if g.Target != "bob@example.com" {
				return false
			}
			bobs = g
			return true
		})
		if err != nil || n != 1 {
			t.Fatal(n, err)
		}
		v.wants("not_found")
		if err := canvas.AddGrant(h.s.metaDir, "board", bobs); err != nil {
			t.Fatal(err)
		}
		h.bob.open(board).wants("approve")
	})
	t.Run("a canvas gone from the disk", func(t *testing.T) {
		h.allowed(h.alice, "alice", "board")
		if err := os.RemoveAll(canvas.Dir(h.s.canvasesDir, "board")); err != nil {
			t.Fatal(err)
		}
		h.create("alice", "board")
		if ids := h.s.pageTools.approvedCanvases("alice"); len(ids) != 0 {
			t.Errorf("approved = %v", ids)
		}
	})
	t.Run("a canvas of the admin's that moves", func(t *testing.T) {
		h.create("alice", "old")
		if err := canvas.SetOwner(h.s.metaDir, "old", canvas.Ref{Address: adminLabel}); err != nil {
			t.Fatal(err)
		}
		if err := h.s.pageTools.approve(pageApproval{Subject: "bob", Canvas: "old"}); err != nil {
			t.Fatal(err)
		}
		moved, _, err := h.s.migrateToOperator("old", canvas.Ref{Address: "alice@example.com", Subject: "alice"})
		if err != nil || !moved {
			t.Fatal(moved, err)
		}
		if _, ok := h.s.pageTools.approval("bob", "old"); ok {
			t.Error("the approval of the old owner's canvas holds for the new one's")
		}
	})
}

// TestApprovalNamesTheOwner is without the end that a transfer brings.
func TestApprovalNamesTheOwner(t *testing.T) {
	h := newPageHub(t)
	v := h.allowed(h.carol, "carol", "board")
	if err := canvas.SetOwner(h.s.metaDir, "board", canvas.Ref{Address: "bob@example.com", Subject: "bob"}); err != nil {
		t.Fatal(err)
	}
	v.wants("approve")
}

func TestAnswerIsForOnePerson(t *testing.T) {
	h := newPageHub(t)
	question := h.alice.open("/c/board/").state().Question
	// The tab is still open when bob signs in in the same browser.
	if status, code := h.bob.open("/c/board/").answer(question); status != http.StatusConflict || code != "changed" {
		t.Errorf("bob's session with alice's answer = %d %s", status, code)
	}
}

// TestLinkedCanvasIsWatched: a canvas directory may be a link to one elsewhere.
func TestLinkedCanvasIsWatched(t *testing.T) {
	h := newPageHub(t)
	dir, elsewhere := canvas.Dir(h.s.canvasesDir, "board"), filepath.Join(t.TempDir(), "elsewhere")
	if err := os.CopyFS(elsewhere, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, dir); err != nil {
		t.Fatal(err)
	}
	v := h.allowed(h.alice, "alice", "board")
	if err := os.WriteFile(filepath.Join(elsewhere, "index.html"), []byte("<p>something else entirely"), 0o600); err != nil {
		t.Fatal(err)
	}
	v.wants("changed")
	h.alice.open("/c/board/").wants("approve")
}

// ---- Limits.

// begun lists n calls of subject from canvas id, until the returned func.
func (h *pageHub) begun(subject, id string, n int) (finish func()) {
	h.t.Helper()
	var all []func()
	for range n {
		end, ok := h.s.pageTools.begin(&pageCall{subject: subject, canvas: id, cancel: func() {}})
		if !ok {
			h.t.Fatalf("a call of %s's from %s is one too many", subject, id)
		}
		all = append(all, end)
	}
	return func() {
		for _, end := range all {
			end()
		}
	}
}

func TestCallsAtOnce(t *testing.T) {
	h := newPageHub(t)
	v := h.allowed(h.alice, "alice", "board")
	for _, tc := range []struct {
		name  string
		begin func() []func()
		want  string
	}{
		{"others' on this page", func() []func() { return []func(){h.begun("bob", "board", 6)} }, `"person"`},
		{"nearly all of hers", func() []func() { return []func(){h.begun("alice", "a", 6), h.begun("alice", "b", 5)} }, `"person"`},
		{"all of hers", func() []func() { return []func(){h.begun("alice", "a", 6), h.begun("alice", "b", 6)} }, "busy"},
		{"everybody's", func() []func() {
			var all []func()
			for i := range 16 {
				all = append(all, h.begun(fmt.Sprint("p", i), "board", 4))
			}
			return all
		}, "busy"},
	} {
		finish := tc.begin()
		if status, body := v.call("notes", "search", `{}`); !strings.Contains(body, tc.want) {
			t.Errorf("%s: %d %s, want %s", tc.name, status, body, tc.want)
		}
		for _, end := range finish {
			end()
		}
	}
	v.wants(`"person"`)
}

func TestToolRates(t *testing.T) {
	h := newPageHub(t)
	v := h.allowed(h.alice, "alice", "board")
	bob := h.allowed(h.bob, "bob", "board")
	h.create("alice", "second")
	h.put("alice", "second", "scrim.json", boardTools)
	h.put("alice", "second", "index.html", "<p>")
	second := h.allowed(h.alice, "alice", "second")

	h.s.pageToolLimits.person = newRateLimiter(2, 0.001, 10)
	v.wants(`"person"`)
	second.wants(`"person"`)
	v.wants("rate_limited")
	bob.wants(`"person"`)

	question := v.state().Question
	h.s.pageToolLimits.answers = newRateLimiter(2, 0.001, 10)
	if status := h.alice.withdraw("board"); status != http.StatusNoContent {
		t.Error(status)
	}
	if status, _ := v.answer(question); status != http.StatusNoContent {
		t.Error(status)
	}
	if status, code := v.answer(question); status != http.StatusTooManyRequests || code != "rate_limited" {
		t.Errorf("allowing too often = %d %s", status, code)
	}
	if status := h.alice.withdraw("board"); status != http.StatusTooManyRequests {
		t.Errorf("withdrawing too often = %d", status)
	}
	if status := h.bob.withdraw("board"); status != http.StatusNoContent {
		t.Errorf("bob's = %d", status)
	}
}

// TestToolRoutesTakeCanvasIDs: locks and limiters must not remember just any
// string.
func TestToolRoutesTakeCanvasIDs(t *testing.T) {
	h := newPageHub(t)
	id := strings.Repeat("x", 10<<10)
	unlock := h.s.lockCanvas(id) // a handler that came to it would wait
	defer unlock()
	for path, method := range map[string]string{
		"": http.MethodGet, "/approval": http.MethodPost, "/approval?": http.MethodDelete, "/notes/search": http.MethodPost,
	} {
		if status, body := h.alice.send(method, "/api/canvases/"+id+"/tools"+path, `{"arguments":{}}`, nil); status != http.StatusNotFound || codeOr(body) != "not_found" {
			t.Errorf("%s %s = %d %s", method, path, status, body)
		}
	}
	for _, l := range []*rateLimiter{h.s.pageToolLimits.page, h.s.pageToolLimits.person, h.s.pageToolLimits.answers} {
		if len(l.buckets) != 0 {
			t.Errorf("%d callers remembered", len(l.buckets))
		}
	}
}

// TestSlowReadersKeepTheirSlots: an answer takes up memory until it has gone
// out, so its call counts until then, and nobody may take forever.
func TestSlowReadersKeepTheirSlots(t *testing.T) {
	t.Run("they count", func(t *testing.T) {
		h, v, stall := newSlowReaders(t, renderStall)
		var leave []func()
		for range maxPageToolCalls {
			leave = append(leave, stall())
		}
		if n := h.underWay(); n != maxPageToolCalls {
			t.Errorf("%d answers count while nobody reads them, want %d", n, maxPageToolCalls)
		}
		v.wants("busy")
		for _, f := range leave {
			f()
		}
		waitFor(t, func() bool { return h.underWay() == 0 })
		if status, body := v.call("notes", "search", `{}`); status != http.StatusOK || len(body) < 7<<20 {
			t.Errorf("a call that is read = %d, %d bytes", status, len(body))
		}
	})
	t.Run("they are cut off", func(t *testing.T) {
		h, _, stall := newSlowReaders(t, 300*time.Millisecond)
		defer stall()()
		waitFor(t, func() bool { return h.underWay() == 0 })
	})
}

func (h *pageHub) underWay() int {
	h.s.pageTools.mu.Lock()
	defer h.s.pageTools.mu.Unlock()
	return len(h.s.pageTools.calls)
}

// newSlowReaders has a tool answer 7 MiB. stall makes a call and reads only the
// start of its answer, until leave.
func newSlowReaders(t *testing.T, patience time.Duration) (h *pageHub, v *view, stall func() (leave func())) {
	t.Helper()
	h = newPageHub(t)
	h.s.render.stall = patience
	v = h.allowed(h.alice, "alice", "board")
	answer := &mcp.CallToolResult{StructuredContent: map[string]any{"b": strings.Repeat("a", 7<<20)}}
	h.notes.Set(func(k *toolconntest.Knobs) {
		k.Answer = func(context.Context, string, string, json.RawMessage) (*mcp.CallToolResult, error) {
			return answer, nil
		}
	})
	at, _ := url.Parse(h.url)
	var cookies []string
	for _, c := range h.alice.client.Jar.Cookies(at) {
		cookies = append(cookies, c.String())
	}
	body, _ := json.Marshal(pageToolRequest{Frame: v.frame, Proof: v.proof, Arguments: json.RawMessage(`{}`)})
	return h, v, func() func() {
		t.Helper()
		c, err := net.Dial("tcp", at.Host)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.(*net.TCPConn).SetReadBuffer(4096)
		_, _ = fmt.Fprintf(c, "POST /api/canvases/board/tools/notes/search HTTP/1.1\r\nHost: %s\r\nSec-Fetch-Site: same-origin\r\nCookie: %s\r\nContent-Length: %d\r\n\r\n%s",
			at.Host, strings.Join(cookies, "; "), len(body), body)
		if line, err := bufio.NewReaderSize(c, 16).ReadString('\n'); err != nil || !strings.Contains(line, " 200 ") {
			t.Fatalf("%q, %v", line, err)
		}
		return func() { _ = c.Close() }
	}
}

// ---- What a blocked page isn't given.

func TestBlockedPageHasNoHelpers(t *testing.T) {
	h := newPageHub(t)
	measured(t, h.s) // the activity script is for a hub that measures
	h.create("alice", "doc")
	h.put("alice", "doc", "index.md", "# Words\n")
	// The editor is for a canvas of one file, so its block comes from before.
	block := func(id string) {
		t.Helper()
		if err := h.s.pageTools.approve(pageApproval{Subject: "alice", Canvas: id}); err != nil {
			t.Fatal(err)
		}
	}
	helpers := []struct {
		name, id string
		in       func(v *view) string
		has      string
	}{
		{"the editor", "doc", func(v *view) string { return v.shell }, "edit-toggle"},
		{"the activity script in a document", "doc", func(v *view) string { return v.page }, frameActiveScriptLean},
		{"the activity script", "board", func(v *view) string { return v.page }, frameActiveScriptLean},
		{"element review", "board", func(v *view) string { return v.page }, "var selectorPattern"},
	}
	h.put("alice", "board", "scrim.json", `{}`)
	for _, blocked := range []bool{false, true} {
		if blocked {
			block("board")
			block("doc")
		}
		for _, helper := range helpers {
			has := strings.Contains(helper.in(h.alice.open("/c/"+helper.id+"/")), helper.has)
			if has == blocked {
				t.Errorf("blocked %v: %s is there: %v", blocked, helper.name, has)
			}
		}
	}
}

// TestOldVersionIsNoLivePage: the frame of a saved version has the block and the
// person's session, but it isn't the page they allowed.
func TestOldVersionIsNoLivePage(t *testing.T) {
	h := newPageHub(t)
	h.put("alice", "board", "index.html", "<p>v2")
	var saved []struct{ Name string }
	_ = json.Unmarshal([]byte(h.must("alice", http.MethodGet, "/api/canvases/board/snapshots", "")), &saved)
	now := h.allowed(h.alice, "alice", "board")
	old := h.alice.open("/c/board/__history/" + saved[0].Name)
	content, err := h.s.contentMark("board")
	if err != nil {
		t.Fatal(err)
	}
	old.proof = h.s.documentProof(old.frame, content)
	old.wants("changed")
	put := func(frame string) int {
		status, _ := h.alice.send(http.MethodPut, "/api/canvases/board/data/viewer/k", `1`, http.Header{frameHeader: {frame}, "Content-Type": {"application/json"}})
		return status
	}
	if got := put(old.frame); got != http.StatusConflict {
		t.Errorf("her data from an old version = %d, want 409", got)
	}
	if got := put(now.frame); got != http.StatusNoContent {
		t.Errorf("her data from the page = %d", got)
	}
}

func TestBlockedFavicon(t *testing.T) {
	h := newPageHub(t)
	for _, authored := range []bool{false, true} {
		if authored {
			h.put("alice", "board", "favicon.ico", "<script>1</script>")
		}
		resp := h.alice.do(http.MethodGet, "/c/board/favicon.ico", http.Header{"Sec-Fetch-Dest": {"image"}}, false)
		if csp := resp.Header.Get("Content-Security-Policy"); resp.StatusCode != http.StatusOK || csp != blockedFileCSP {
			t.Errorf("authored %v = %d, policy %q", authored, resp.StatusCode, csp)
		}
	}
}

// TestFrameAddressIsOnlyAHost: without an address of its own, a hub names the
// one it was asked at, which the request picks.
func TestFrameAddressIsOnlyAHost(t *testing.T) {
	s := &Server{}
	for host, want := range map[string]string{
		"hub.example":      "http://hub.example/c/a/__raw/tok/",
		"hub.example:8080": "http://hub.example:8080/c/a/__raw/tok/",
		"[::1]:80":         "http://[::1]:80/c/a/__raw/tok/",
		"*":                "'none'", "*.example": "'none'", "": "'none'", "a b": "'none'",
		"a; script-src *": "'none'", "a,b": "'none'", "a/b": "'none'", "a:*": "'none'", "a\nb": "'none'",
	} {
		if got := s.frameAddress(&http.Request{Host: host}, "a", "tok"); got != want {
			t.Errorf("%q = %s, want %s", host, got, want)
		}
	}
}
