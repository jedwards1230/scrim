package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"time"
)

const (
	// maxFileViews bounds how many file views are being built at once, and so
	// the memory they hold (up to a few tens of MB each at the size caps).
	maxFileViews = 8
	// maxViewRequests bounds how many file views are being built or waiting for
	// their turn, each with its file open.
	maxViewRequests = 64
	// renderWait is how long a request waits for a free slot.
	renderWait = 3 * time.Second
	// renderStall is how long a client may take to accept one more slice of its
	// page before it is cut off. It holds nothing but its own connection and
	// page meanwhile, so this is generous. It has to be: a slice waits behind
	// what the kernel already buffers for the connection, up to a few MB, and
	// the kernel asks for more only once a good part of that is gone.
	renderStall = 2 * time.Minute
	// renderedSlice is how much of a page is written under one deadline.
	renderedSlice = 16 << 10
	// renderBudget is how long one page's highlighting or markdown may take
	// before the page falls back to plain text.
	renderBudget = 2 * time.Second
	// renderSlowTTL is how long content that overran the budget is shown plain
	// without trying again.
	renderSlowTTL = 10 * time.Minute
	// maxSlowRenders bounds how many such contents are remembered.
	maxSlowRenders = 1024
)

// errRenderBusy reports that no render slot came free in time.
var errRenderBusy = errors.New("server: too many pages are being rendered")

// errRenderSlow reports that rendering this content overran its budget, now or
// recently.
var errRenderSlow = errors.New("server: rendering took too long")

// renderLimits bounds the CPU and memory that rendered pages (highlighted code,
// logs, markdown) can take, so no file, however built, can tie up the hub:
// everything else it serves never waits here.
type renderLimits struct {
	// requests is held by a file view from before it opens its file until its
	// page is built. Neither it nor views is held while the page is sent.
	requests chan struct{}
	// views is held for a whole file view: reading, rendering, compressing.
	views chan struct{}
	// heavy is held by the work whose cost depends on the input's shape and
	// not only on its size -- chroma's regular expressions, goldmark. Neither
	// can be interrupted midway, and either can run for minutes on input built
	// for it. Work that overruns its budget is abandoned but keeps its slot
	// until it really ends, so it never piles up past the number of slots.
	heavy  chan struct{}
	wait   time.Duration
	budget time.Duration
	stall  time.Duration

	mu sync.Mutex
	// flights is the heavy work in progress, by content: everyone who asks for
	// the same content meanwhile (each tab of a live reload) shares one run.
	flights map[renderKey]*flight
	// slow remembers content that overran, and when, so reloading its page
	// doesn't spend another slot on it for renderSlowTTL.
	slow map[renderKey]time.Time
}

// renderKey identifies one piece of heavy work by everything it depends on.
type renderKey [sha256.Size]byte

func newRenderKey(kind, name, text string) renderKey {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%s\x00", kind, name)
	_, _ = io.WriteString(h, text)
	return renderKey(h.Sum(nil))
}

// flight is one run of heavy work; v and err are set before done is closed.
type flight struct {
	done chan struct{}
	v    any
	err  error
}

func newRenderLimits() *renderLimits {
	return &renderLimits{
		requests: make(chan struct{}, maxViewRequests),
		views:    make(chan struct{}, maxFileViews),
		heavy:    make(chan struct{}, min(max(runtime.GOMAXPROCS(0), 2), 4)),
		wait:     renderWait,
		budget:   renderBudget,
		stall:    renderStall,
		flights:  map[renderKey]*flight{},
		slow:     map[renderKey]time.Time{},
	}
}

// acquire takes a slot, waiting at most l.wait.
func (l *renderLimits) acquire(ctx context.Context, slots chan struct{}) error {
	select {
	case slots <- struct{}{}:
		return nil
	default:
	}
	timer := time.NewTimer(l.wait)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		return nil
	case <-timer.C:
		return errRenderBusy
	case <-ctx.Done():
		return ctx.Err()
	}
}

// runHeavy runs work in a heavy slot and returns its result, joining a run of
// the same key already in progress. It fails when the budget is spent, when the
// same content overran recently, when no slot could be had, and when work
// panicked. work gets a context that ends with the budget, and must share
// nothing with the caller, since it may outlive it; its result is shared, so
// nobody may modify it.
func runHeavy[T any](ctx context.Context, l *renderLimits, key renderKey, work func(context.Context) (T, error)) (T, error) {
	var zero T
	f, err := l.join(key, func(ctx context.Context) (any, error) { return work(ctx) })
	if err != nil {
		return zero, err
	}
	// A slot may take l.wait to get, and then the work its budget.
	timer := time.NewTimer(l.wait + l.budget)
	defer timer.Stop()
	select {
	case <-f.done:
	case <-timer.C:
		return zero, errRenderSlow
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	if f.err != nil {
		return zero, f.err
	}
	return f.v.(T), nil
}

// join returns the flight for key, starting one unless it is under way or
// known to be slow.
func (l *renderLimits) join(key renderKey, work func(context.Context) (any, error)) (*flight, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if at, ok := l.slow[key]; ok {
		if time.Since(at) < renderSlowTTL {
			return nil, errRenderSlow
		}
		delete(l.slow, key)
	}
	if f, ok := l.flights[key]; ok {
		return f, nil
	}
	f := &flight{done: make(chan struct{})}
	l.flights[key] = f
	go l.fly(key, f, work)
	return f, nil
}

func (l *renderLimits) fly(key renderKey, f *flight, work func(context.Context) (any, error)) {
	finish := func(v any, err error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.flights, key)
		if errors.Is(err, errRenderSlow) {
			if len(l.slow) >= maxSlowRenders {
				clear(l.slow)
			}
			l.slow[key] = time.Now()
		}
		f.v, f.err = v, err
		close(f.done)
	}
	if err := l.acquire(context.Background(), l.heavy); err != nil {
		finish(nil, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), l.budget)
	defer cancel()
	done := make(chan flight, 1)
	go func() {
		defer func() { <-l.heavy }()
		defer func() {
			if r := recover(); r != nil {
				done <- flight{err: fmt.Errorf("server: render panicked: %v", r)}
			}
		}()
		v, err := work(ctx)
		done <- flight{v: v, err: err}
	}()
	select {
	case r := <-done:
		if errors.Is(r.err, context.DeadlineExceeded) {
			r.err = errRenderSlow
		}
		finish(r.v, r.err)
	case <-ctx.Done():
		finish(nil, errRenderSlow)
	}
}
