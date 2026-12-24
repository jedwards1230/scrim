package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
)

type shellEventsState struct {
	Opened  int      `json:"opened"`  // EventSources created so far
	Pending int      `json:"pending"` // timers running
	Reloads int      `json:"reloads"`
	Waited  float64  `json:"waited"` // the delay the "wait" step ran out, in ms
	Checks  []string `json:"checks"` // the requests that asked whether the frame still works
}

// shellEventsRunner returns a func that takes the shell's own live-reload
// script through steps and returns the state after each.
func shellEventsRunner(t *testing.T) func(t *testing.T, steps ...string) []shellEventsState {
	t.Helper()
	node := requireNode(t)
	s, _ := newTestServer(t)
	if _, err := canvas.Create(s.canvasesDir, s.metaDir, "x", "", "", "", canvas.Ref{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canvas.Dir(s.canvasesDir, "x"), "index.html"), []byte("<p>x"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/c/x/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /c/x/ = %d, want 200", rec.Code)
	}

	return func(t *testing.T, steps ...string) []shellEventsState {
		t.Helper()
		in, err := json.Marshal(map[string]any{"page": rec.Body.String(), "steps": steps})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, "testdata/shell_events.js") // #nosec G204 -- a fixed script; node comes from PATH
		cmd.Stdin = bytes.NewReader(in)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("shell_events.js: %v\n%s", err, stderr.String())
		}
		var states []shellEventsState
		if err := json.Unmarshal(out, &states); err != nil {
			t.Fatalf("shell_events.js output: %v\n%s", err, out)
		}
		return states
	}
}

// TestShellReopensLiveReload: the browser retries a dropped connection by
// itself but never one that was answered with an error, as a proxy does while
// the hub restarts, so the page must open a new one -- and catch up on what it
// missed, exactly once.
func TestShellReopensLiveReload(t *testing.T) {
	run := shellEventsRunner(t)
	last := func(st []shellEventsState) shellEventsState { return st[len(st)-1] }

	if got := last(run(t, "open", "state:A", "reload", "state:B")); got.Opened != 1 || got.Reloads != 1 {
		t.Errorf("an edit: %+v, want one connection and one reload", got)
	}
	if got := last(run(t, "open", "state:A", "drop")); got.Opened != 1 || got.Pending != 0 {
		t.Errorf("a dropped connection: %+v, want it left to the browser", got)
	}
	if got := last(run(t, "open", "state:A", "drop", "open", "state:A", "answer:200")); got.Opened != 1 || got.Pending != 0 || got.Reloads != 0 {
		t.Errorf("the browser's own reconnect: %+v, want nothing reloaded", got)
	}
	if got := last(run(t, "open", "state:A", "drop", "refused", "wait", "refused", "wait", "open", "state:B")); got.Opened != 3 || got.Pending != 0 || got.Reloads != 1 {
		t.Errorf("a hub restart behind a proxy: %+v, want a third connection and one catch-up reload", got)
	}

	// The wait doubles from 2s to a 30s cap, each between half and all of it.
	var steps []string
	for range 7 {
		steps = append(steps, "refused", "wait")
	}
	steps = append(steps, "open", "refused", "wait")
	var waits []float64
	for i, st := range run(t, steps...) {
		if steps[i] == "wait" {
			waits = append(waits, st.Waited)
		}
	}
	for i, top := range []float64{2000, 4000, 8000, 16000, 30000, 30000, 30000, 2000} {
		if waits[i] < top/2 || waits[i] > top {
			t.Errorf("wait %d = %.0fms, want %.0f-%.0fms", i+1, waits[i], top/2, top)
		}
	}
}

// TestShellReconnectReloadsOnlyWhenNeeded: a browser drops the stream of a page
// left in the background, so coming back to a tab is a reconnect. Reloading the
// canvas there would throw away whatever the viewer had open in it, so the
// shell does it only if a change or a restart was missed or the frame's token
// no longer works.
func TestShellReconnectReloadsOnlyWhenNeeded(t *testing.T) {
	run := shellEventsRunner(t)
	const check = "HEAD /c/x/__raw/TOKEN/"
	for _, tc := range []struct {
		name    string
		steps   []string // the page was rendered at state A
		reloads int
		checks  int
		pending int
	}{
		{"first connection", []string{"open", "state:A"}, 0, 0, 0},
		{"edit between the page and its first connection", []string{"open", "state:B"}, 1, 0, 0},
		{"same state, live token", []string{"open", "state:A", "drop", "open", "state:A", "answer:200"}, 0, 1, 0},
		{"same state after an edit", []string{"open", "state:A", "reload", "state:B", "drop", "open", "state:B", "answer:200"}, 1, 1, 0},
		{"back and forth", []string{"open", "state:A", "drop", "open", "state:A", "answer:200", "drop", "open", "state:A", "answer:200"}, 0, 2, 0},
		{"missed edit or restart", []string{"open", "state:A", "drop", "open", "state:B"}, 1, 0, 0},
		{"missed edit, then nothing", []string{"open", "state:A", "drop", "open", "state:B", "drop", "open", "state:B", "answer:200"}, 1, 1, 0},
		{"dead token", []string{"open", "state:A", "drop", "open", "state:A", "answer:404"}, 1, 1, 0},
		{"first connection lost before its state", []string{"open", "drop", "open", "state:A", "answer:200"}, 0, 1, 0},

		// No answer is not a refusal, and the question is asked again.
		{"check without network", []string{"open", "state:A", "drop", "open", "state:A", "answer:0"}, 0, 1, 1},
		{"check without network, then live", []string{"open", "state:A", "drop", "open", "state:A", "answer:0", "wait", "answer:200"}, 0, 2, 0},
		{"check without network, then dead", []string{"open", "state:A", "drop", "open", "state:A", "answer:0", "wait", "answer:404"}, 1, 2, 0},
		{"check answered by a proxy", []string{"open", "state:A", "drop", "open", "state:A", "answer:502", "wait", "answer:200"}, 0, 2, 0},
		{"check answered by a rate limit", []string{"open", "state:A", "drop", "open", "state:A", "answer:429", "wait", "answer:200"}, 0, 2, 0},
		{"check overtaken by a reconnect", []string{"open", "state:A", "drop", "open", "state:A", "drop", "open", "state:A", "answer-first:404", "answer:200"}, 0, 2, 0},
		{"drop while a check waits", []string{"open", "state:A", "drop", "open", "state:A", "answer:0", "drop", "open", "state:A", "wait", "answer:404"}, 1, 2, 0},

		// A server that sends no state: every reconnect reloads.
		{"no state, waiting for one", []string{"open", "drop", "open"}, 0, 0, 1},
		{"no state", []string{"open", "drop", "open", "wait"}, 1, 0, 0},
		{"no state any more", []string{"open", "state:A", "drop", "open", "wait", "drop", "open", "wait"}, 2, 0, 0},
		{"no state, dropped again", []string{"open", "drop", "open", "drop"}, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			states := run(t, tc.steps...)
			got := states[len(states)-1]
			if got.Reloads != tc.reloads || len(got.Checks) != tc.checks || got.Pending != tc.pending {
				t.Errorf("%v: %+v, want %d reloads, %d checks, %d timers", tc.steps, got, tc.reloads, tc.checks, tc.pending)
			}
			for _, c := range got.Checks {
				if c != check {
					t.Errorf("check = %q, want %q", c, check)
				}
			}
		})
	}
}
