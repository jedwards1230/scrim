package server

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
)

type sseEvent struct{ name, data string }

// readSSEEvent returns the stream's next named event, past any heartbeat.
func readSSEEvent(t *testing.T, br *bufio.Reader) sseEvent {
	t.Helper()
	var ev sseEvent
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("reading the event stream: %v", err)
		}
		line = strings.TrimSuffix(line, "\n")
		switch {
		case line == "" && ev.name != "":
			return ev
		case strings.HasPrefix(line, "event: "):
			ev.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			ev.data = strings.TrimPrefix(line, "data: ")
		}
	}
}

// openSSE connects to a canvas's stream. The returned func disconnects and
// waits until the hub has noticed.
func openSSE(t *testing.T, s *Server, base, id string) (*bufio.Reader, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/c/"+id+"/__events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET __events = %d, want 200", resp.StatusCode)
	}
	return bufio.NewReader(resp.Body), func() {
		t.Helper()
		cancel()
		for deadline := time.Now().Add(5 * time.Second); s.hub.canvasClientCount(id) != 0; {
			if time.Now().After(deadline) {
				t.Fatal("the hub still counts a closed connection")
			}
			time.Sleep(time.Millisecond)
		}
	}
}

func TestSSECommentChangesRequireCurrentDiscussionAccess(t *testing.T) {
	f := newStorageFixture(t)
	srv := httptest.NewServer(f.s.routes())
	t.Cleanup(srv.Close)

	open := func(c storageCaller) *bufio.Reader {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		t.Cleanup(cancel)
		path := srv.URL + "/c/notes/__events"
		if c.linkKey != "" {
			path += "?" + url.Values{"k": {c.linkKey}}.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/event-stream")
		if c.cookie != nil {
			req.AddCookie(c.cookie)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: open stream = %d", c.name, resp.StatusCode)
		}
		stream := bufio.NewReader(resp.Body)
		openingState(t, stream)
		return stream
	}

	owner := open(f.owner)
	viewer := open(f.grantee)
	link := open(f.strangerWithLink)
	state := f.s.hub.state("notes")
	thread := startReview(t, f.s, f.owner, notesComments, "Private feedback")
	for _, stream := range []*bufio.Reader{owner, viewer} {
		if got := readSSEEvent(t, stream); got != (sseEvent{name: "comments", data: "changed"}) {
			t.Fatalf("comment event = %+v", got)
		}
	}

	if _, err := canvas.RemoveGrant(f.s.metaDir, "notes", func(g canvas.Grant) bool {
		return g.Kind == canvas.GrantUser && g.Target == "bob@example.com"
	}); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, "resolve thread", f.owner.do(t, f.s, http.MethodPost, notesComments+"/"+thread+"/resolve", ""), http.StatusNoContent)
	if got := readSSEEvent(t, owner); got != (sseEvent{name: "comments", data: "changed"}) {
		t.Fatalf("resolution event = %+v", got)
	}
	if f.s.hub.state("notes") != state {
		t.Fatal("comment activity changed the canvas's reload state")
	}

	// Each stream handles one signal at a time, so once it has taken the
	// comment signal, a comments event could only come before this reload.
	waitFor(t, func() bool {
		f.s.hub.mu.Lock()
		defer f.s.hub.mu.Unlock()
		for events := range f.s.hub.clients["notes"] {
			if len(events.comments) != 0 {
				return false
			}
		}
		return true
	})
	f.s.hub.broadcast("notes")
	for name, stream := range map[string]*bufio.Reader{"revoked viewer": viewer, "share link": link} {
		if got := readSSEEvent(t, stream); got.name != "reload" {
			t.Fatalf("%s: first event = %+v, want the reload", name, got)
		}
	}
}

func openingState(t *testing.T, br *bufio.Reader) string {
	t.Helper()
	ev := readSSEEvent(t, br)
	if ev.name != "state" || ev.data == "" {
		t.Fatalf("first event = %+v, want a state", ev)
	}
	if up := readSSEEvent(t, br); up.name != "updated" {
		t.Fatalf("second event = %+v, want an updated", up)
	}
	return ev.data
}

// TestSSEState: every stream opens with the canvas's state, which is the same
// for every connection until the canvas changes, and follows every reload.
func TestSSEState(t *testing.T) {
	s, ts := newTestServer(t)
	for _, id := range []string{"doc", "other"} {
		writeCanvas(t, s, id, "<p>x")
	}
	connect := func(id string) string {
		t.Helper()
		br, stop := openSSE(t, s, ts.URL, id)
		defer stop()
		return openingState(t, br)
	}

	first, other := connect("doc"), connect("other")
	if again := connect("doc"); again != first {
		t.Errorf("state after a reconnect = %q, want %q", again, first)
	}
	if want := `data-events-state="` + first + `"`; !strings.Contains(getWithHeaders(t, s, "/c/doc/", nil, nil).Body.String(), want) {
		t.Errorf("the shell does not carry %s", want)
	}

	s.hub.broadcast("doc") // with nobody connected
	missed := connect("doc")
	if missed == first {
		t.Error("state unchanged by an edit nobody was connected for")
	}
	if got := connect("other"); got != other {
		t.Errorf("another canvas's state = %q after the edit, want %q", got, other)
	}

	br, stop := openSSE(t, s, ts.URL, "doc")
	if got := openingState(t, br); got != missed {
		t.Errorf("state = %q, want %q", got, missed)
	}
	s.hub.broadcast("doc")
	if ev := readSSEEvent(t, br); ev != (sseEvent{"reload", "reload"}) {
		t.Fatalf("event after an edit = %+v, want a reload", ev)
	}
	ev := readSSEEvent(t, br)
	if ev.name != "state" || ev.data == missed {
		t.Fatalf("event after the reload = %+v, want a new state", ev)
	}
	stop()
	if got := connect("doc"); got != ev.data {
		t.Errorf("state after a reconnect = %q, want %q, the one that followed the reload", got, ev.data)
	}
}

// TestSSEUpdated: the time a canvas last changed follows the state, on
// connecting and after an edit.
func TestSSEUpdated(t *testing.T) {
	s, ts := newTestServer(t)
	writeCanvas(t, s, "doc", "<p>x")
	dir := canvas.Dir(s.canvasesDir, "doc")
	touch := func(at time.Time) {
		t.Helper()
		for _, p := range []string{filepath.Join(dir, "index.html"), dir} {
			if err := os.Chtimes(p, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	first := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	touch(first)

	br, stop := openSSE(t, s, ts.URL, "doc")
	defer stop()
	readSSEEvent(t, br) // state
	if ev, want := readSSEEvent(t, br), (sseEvent{"updated", first.Format(time.RFC3339)}); ev != want {
		t.Errorf("on connecting = %+v, want %+v", ev, want)
	}

	second := first.Add(time.Hour)
	touch(second)
	s.hub.broadcast("doc")
	readSSEEvent(t, br) // reload
	readSSEEvent(t, br) // state
	if ev, want := readSSEEvent(t, br), (sseEvent{"updated", second.Format(time.RFC3339)}); ev != want {
		t.Errorf("after an edit = %+v, want %+v", ev, want)
	}
}

// TestHubState: a state is opaque, belongs to this process, and is never
// repeated.
func TestHubState(t *testing.T) {
	h := newHub()
	opaque := regexp.MustCompile(`^[A-Z2-7]{26,}$`)
	seen := map[string]bool{}
	for range 3 {
		if st := h.state("a"); !opaque.MatchString(st) || seen[st] {
			t.Errorf("state = %q, want a new opaque value", st)
		} else {
			seen[st] = true
		}
		h.broadcast("a")
	}
	if one, two := newHub(), newHub(); one.state("a") == two.state("a") {
		t.Error("two processes give the same state")
	}
}

// TestHubStatesAreBounded: the hub remembers at most maxChanges states, and
// dropping them never returns a canvas to one it had before.
func TestHubStatesAreBounded(t *testing.T) {
	h := newHub()
	unchanged := h.state("edited")
	h.broadcast("edited")
	edited, quiet := h.state("edited"), h.state("quiet")
	for i := range maxChanges - 1 {
		h.broadcast(strconv.Itoa(i))
	}
	if got := h.state("edited"); got != edited {
		t.Errorf("state = %q with the hub just full, want %q still", got, edited)
	}
	h.broadcast("0") // already remembered, so nothing has to go
	if got := h.state("edited"); got != edited {
		t.Errorf("state = %q after a repeat change, want %q still", got, edited)
	}

	h.broadcast("one more")
	if n := len(h.changes); n > maxChanges {
		t.Errorf("%d states remembered, want at most %d", n, maxChanges)
	}
	if got := h.state("edited"); got == edited || got == unchanged {
		t.Errorf("state = %q after the drop, want one never seen before", got)
	}
	if got := h.state("quiet"); got == quiet {
		t.Error("a canvas without an entry kept the replaced shared state")
	}
	if h.state("one more") == h.state("quiet") {
		t.Error("the change that caused the drop was itself lost")
	}
}

// TestHubRegisterStateIsAtomic: a change around a connection's start is either
// in the state it opens with or signaled to it, never both and never neither.
func TestHubRegisterStateIsAtomic(t *testing.T) {
	for range 500 {
		h := newHub()
		before := h.state("a")
		var wg sync.WaitGroup
		wg.Go(func() { h.broadcast("a") })
		events, state, unregister, _ := h.register("a", "", false)
		wg.Wait()
		signaled := len(events.reload) == 1
		if inState := state != before; inState == signaled {
			t.Fatalf("change in the opening state: %t, signaled: %t, want exactly one", inState, signaled)
		}
		unregister()
	}
}

// TestStateNotRepeatedAfterDelete: a deleted canvas must not go back to the
// state it had before its first change. A shell that last saw that state would
// take a canvas recreated under the same id for the one it already shows.
func TestStateNotRepeatedAfterDelete(t *testing.T) {
	cfg := config.Config{Dir: t.TempDir(), Host: "127.0.0.1", IdleTimeout: time.Hour, NoAuth: true}
	s := New(cfg)
	writeCanvas(t, s, "doc", "<p>x")
	done := make(chan error, 1)
	go func() { done <- s.Run(t.Context()) }()
	waitForState(t, cfg.StateFilePath())
	// change repeats do until the state changes: Run saves its state file before
	// it starts watching, so the first try can go unseen. The tries are further
	// apart than the watcher's debounce, which each one restarts.
	change := func(what string, do func() error) {
		t.Helper()
		before := s.hub.state("doc")
		for range 10 {
			if err := do(); err != nil {
				t.Fatal(err)
			}
			for retry := time.Now().Add(5 * defaultDebounce); time.Now().Before(retry); time.Sleep(time.Millisecond) {
				if s.hub.state("doc") != before {
					return
				}
			}
		}
		t.Fatalf("state unchanged by %s", what)
	}

	first := s.hub.state("doc")
	dir := canvas.Dir(s.canvasesDir, "doc")
	change("an edit", func() error { return os.WriteFile(filepath.Join(dir, "index.html"), []byte("<p>y"), 0o600) })
	change("a delete", func() error { return os.RemoveAll(dir) })

	s.initiateShutdown() // Run returns once the watcher's callbacks have finished
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s.hub.state("doc") == first {
		t.Error("the deleted canvas is back to its first state")
	}
}
