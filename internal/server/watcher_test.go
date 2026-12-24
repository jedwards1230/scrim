package server

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

func TestCanvasIDFromPath(t *testing.T) {
	root := filepath.FromSlash("/canvases")

	tests := []struct {
		name string
		path string
		want string
	}{
		{"top-level file", filepath.Join(root, "report", "index.html"), "report"},
		{"nested file", filepath.Join(root, "report", "assets", "style.css"), "report"},
		{"root itself", root, ""},
		{"outside root", filepath.FromSlash("/somewhere/else"), ""},
		{"invalid id component", filepath.Join(root, ".hidden", "x"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := canvasIDFromPath(root, tt.path); got != tt.want {
				t.Errorf("canvasIDFromPath(%q, %q) = %q, want %q", root, tt.path, got, tt.want)
			}
		})
	}
}

// recordingReloader records onReload calls with timestamps for asserting
// debounce/coalescing behavior.
type recordingReloader struct {
	mu    sync.Mutex
	calls []string
}

func (r *recordingReloader) record(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, id)
}

func (r *recordingReloader) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func TestScheduleReloadDebounce(t *testing.T) {
	const debounce = 30 * time.Millisecond
	rec := &recordingReloader{}
	w := &canvasWatcher{
		debounce: debounce,
		onReload: rec.record,
		timers:   make(map[string]*time.Timer),
	}

	// A burst of events within the debounce window should coalesce into a
	// single reload.
	for i := 0; i < 5; i++ {
		w.scheduleReload("report")
		time.Sleep(debounce / 4)
	}
	waitForCount(t, rec, 1, debounce*3)

	// A second, independent burst after the first fired should produce a
	// second reload.
	w.scheduleReload("report")
	waitForCount(t, rec, 2, debounce*3)

	// A different canvas ID debounces independently.
	w.scheduleReload("other")
	waitForCount(t, rec, 3, debounce*3)
}

// TestCloseWaitsForInFlightDebounceCallback asserts Close is a true
// quiescence barrier: a debounce callback that has already fired (so
// Timer.Stop can't cancel it) must finish running before Close returns,
// rather than being left to run concurrently after the caller believes
// shutdown is complete.
func TestCloseWaitsForInFlightDebounceCallback(t *testing.T) {
	root := t.TempDir()
	started := make(chan struct{})
	release := make(chan struct{})

	w, err := newCanvasWatcher(root, time.Millisecond, func(string) {
		close(started)
		<-release
	})
	if err != nil {
		t.Fatalf("newCanvasWatcher() error = %v", err)
	}

	w.scheduleReload("report")
	<-started // the debounce fired; onReload is now blocked on <-release

	closeDone := make(chan struct{})
	go func() {
		_ = w.Close()
		close(closeDone)
	}()

	select {
	case <-closeDone:
		t.Fatal("Close() returned before the in-flight debounce callback finished")
	case <-time.After(50 * time.Millisecond):
		// Still blocked waiting on the callback, as expected.
	}

	close(release) // let the callback finish
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("Close() did not return after the in-flight callback finished")
	}
}

// TestCloseDuringEventBurst is a regression test for a WaitGroup misuse:
// close(w.done) alone doesn't guarantee loop()'s select immediately stops
// picking the Events case over the done case, so a real fsnotify event
// landing right as Close() runs could call scheduleReload -> fireWG.Add(1)
// concurrently with Close()'s fireWG.Wait() -- an Add concurrent with Wait,
// which sync.WaitGroup can panic on. Close must fully quiesce the event
// loop (fsw.Close() + wg.Wait()) before it ever touches fireWG, so no
// concurrent event can still be in flight when fireWG is inspected. This
// floods the watcher with real filesystem events from a background
// goroutine while repeatedly racing Close() against it, across many
// iterations, to make any surviving ordering bug likely to surface (as a
// panic, and under -race as a reported data race).
func TestCloseDuringEventBurst(t *testing.T) {
	const iterations = 25
	for i := 0; i < iterations; i++ {
		root := t.TempDir()
		canvasDir := filepath.Join(root, "report")
		if err := os.MkdirAll(canvasDir, 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}

		w, err := newCanvasWatcher(root, time.Millisecond, func(string) {})
		if err != nil {
			t.Fatalf("newCanvasWatcher() error = %v", err)
		}

		stopWriting := make(chan struct{})
		writerDone := make(chan struct{})
		go func() {
			defer close(writerDone)
			f := filepath.Join(canvasDir, "index.html")
			for {
				select {
				case <-stopWriting:
					return
				default:
					_ = os.WriteFile(f, []byte("x"), 0o644)
				}
			}
		}()

		// Give the writer a head start so events are actually in flight
		// (queued in fsw.Events or mid-select) when Close() runs.
		time.Sleep(time.Millisecond)

		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			_ = w.Close()
		}()

		select {
		case <-closeDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: Close() did not return (deadlock)", i)
		}

		close(stopWriting)
		<-writerDone
	}
}

// TestScheduleReloadConcurrentSameID is a regression test for issue #20: a
// negative-WaitGroup panic caused by scheduleReload calling t.Reset on a
// timer whose AfterFunc callback had already fired (or was in the process
// of firing). Firing and callback-cleanup happen on their own goroutine,
// independent of when a concurrent scheduleReload call for the same ID
// takes w.mu, so this drives many goroutines hammering scheduleReload for a
// single shared ID against a debounce interval short enough that timers are
// firing (and racing scheduleReload) essentially continuously -- the exact
// conditions that made this reproduce reliably on GitHub's CI runners but
// not in quick local runs. Run with `-race`: a resurfaced bug would either
// panic outright (sync: negative WaitGroup counter) or be flagged as a data
// race on w.timers.
func TestScheduleReloadConcurrentSameID(t *testing.T) {
	const (
		goroutines = 50
		iterations = 500
		debounce   = time.Microsecond
	)

	root := t.TempDir()
	var reloadCount int64
	w, err := newCanvasWatcher(root, debounce, func(string) {
		atomic.AddInt64(&reloadCount, 1)
	})
	if err != nil {
		t.Fatalf("newCanvasWatcher() error = %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				w.scheduleReload("report")
			}
		}()
	}
	wg.Wait()

	// Wait for a reload to actually land BEFORE closing. Asserting on
	// reloadCount after Close() would be racy: scheduleReload debounces with
	// Stop()+Reset, so a call that preempts a still-pending timer produces no
	// callback at all, and Close() then deliberately cancels whatever timer is
	// left pending ("Successfully canceled before it fired: its callback ...
	// will never run"). A burst in which every call preempted its predecessor
	// and Close() cancelled the survivor is a permitted outcome -- the watcher
	// behaving exactly as designed. Now that the bursts have stopped, nothing
	// preempts the last timer, so its 1us debounce fires promptly and this
	// wait is deterministic rather than a race.
	reloadDeadline := time.After(30 * time.Second)
	for atomic.LoadInt64(&reloadCount) == 0 {
		select {
		case <-reloadDeadline:
			t.Fatal("expected at least one onReload call from the concurrent bursts")
		default:
			time.Sleep(time.Millisecond)
		}
	}

	// Close must still be a clean quiescence barrier afterward: no panic,
	// no deadlock, and every in-flight/pending callback accounted for.
	closeDone := make(chan struct{})
	go func() {
		_ = w.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Close() did not return (deadlock)")
	}
}

func waitForCount(t *testing.T, rec *recordingReloader, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if rec.count() >= want {
			if got := rec.count(); got != want {
				t.Fatalf("reload count = %d, want exactly %d", got, want)
			}
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for reload count = %d, got %d", want, rec.count())
}

// TestWatcherTakesErrorsWhileHandlingAnEvent: fsnotify sends an error while
// holding the lock its Add takes, so an error left waiting while an event is
// handled stops both, and with them live reload for every canvas.
func TestWatcherTakesErrorsWhileHandlingAnEvent(t *testing.T) {
	w, err := newCanvasWatcher(t.TempDir(), time.Millisecond, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()

	// Handling this event stops at the lock held here, as it would in Add.
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fsw.Events <- fsnotify.Event{Name: filepath.Join(w.root, "c", "index.html"), Op: fsnotify.Write}
	select {
	case w.fsw.Errors <- errors.New("a watch is gone"):
	case <-time.After(5 * time.Second):
		t.Fatal("an error waits for the event being handled")
	}
}
