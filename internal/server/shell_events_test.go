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
	Opened  int     `json:"opened"`  // EventSources created so far
	Pending int     `json:"pending"` // retries waiting on a timer
	Reloads int     `json:"reloads"`
	Waited  float64 `json:"waited"` // the delay the "wait" step ran out, in ms
}

// TestShellReopensLiveReload runs the shell's own script. The browser retries a
// dropped connection by itself but never one that was answered with an error,
// as a proxy does while the hub restarts, so the page must open a new one --
// and catch up on what it missed, exactly once.
func TestShellReopensLiveReload(t *testing.T) {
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

	run := func(steps ...string) []shellEventsState {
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
	last := func(st []shellEventsState) shellEventsState { return st[len(st)-1] }

	if got := last(run("open", "reload")); got.Opened != 1 || got.Reloads != 1 {
		t.Errorf("an edit: %+v, want one connection and one reload", got)
	}
	if got := last(run("open", "drop")); got.Opened != 1 || got.Pending != 0 {
		t.Errorf("a dropped connection: %+v, want it left to the browser", got)
	}
	if got := last(run("open", "drop", "open")); got.Opened != 1 || got.Reloads != 1 {
		t.Errorf("the browser's own reconnect: %+v, want one catch-up reload", got)
	}
	if got := last(run("open", "drop", "refused", "wait", "refused", "wait", "open")); got.Opened != 3 || got.Pending != 0 || got.Reloads != 1 {
		t.Errorf("a hub restart behind a proxy: %+v, want a third connection and one catch-up reload", got)
	}

	// The wait doubles from 2s to a 30s cap, each between half and all of it.
	var steps []string
	for range 7 {
		steps = append(steps, "refused", "wait")
	}
	steps = append(steps, "open", "refused", "wait")
	var waits []float64
	for i, st := range run(steps...) {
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
