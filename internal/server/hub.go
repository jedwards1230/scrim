package server

import (
	"crypto/rand"
	"sync"
)

// maxChanges caps how many canvases' states the hub remembers (see
// hub.changes), so creating and deleting canvases can't grow it forever.
const maxChanges = 4096

type canvasEvents struct {
	reload   chan struct{}
	comments chan struct{} // nil unless this is an Accounts browser stream
	records  chan string
	uploads  chan struct{}
}

// hub tracks connected SSE clients per canvas ID and broadcasts change
// signals to them. It also backs the idle reaper's "any SSE client
// connected" liveness signal.
type hub struct {
	mu      sync.Mutex
	clients map[string]map[canvasEvents]string // to the viewer (see register)
	// total is the running count of connected clients across every canvas
	// (the sum of the inner map lengths), maintained incrementally so the
	// global-cap check in register stays O(1) under a connection flood
	// rather than re-summing the map on every open.
	total int
	// viewers counts the connections of each viewer with a share (see register).
	viewers map[string]int

	// maxGlobal and maxPerCanvas cap the number of concurrent SSE clients
	// (0 = unlimited). They are set only for a hub (see NewHub); newHub
	// leaves them 0, so the local daemon is uncapped and byte-identical to
	// its prior behavior.
	maxGlobal    int
	maxPerCanvas int

	// instance and changes are what a canvas's state is made of (see
	// stateLocked): one random value shared by every canvas without an entry,
	// and another for each canvas that has changed, replaced on every change.
	// Random rather than a counter, so the value a viewer gets says only
	// "same" or "different". A deleted canvas keeps its entry: dropping it
	// would bring back instance, which a shell may have seen before the
	// change, for a later canvas of the same id. At maxChanges entries they are
	// all dropped and instance is replaced with them, so no old state comes
	// back; the cost is one needless frame reload per viewer that reconnects.
	instance string
	changes  map[string]string

	closeOnce sync.Once
	closed    chan struct{}
}

func newHub() *hub {
	return &hub{
		clients:  make(map[string]map[canvasEvents]string),
		viewers:  make(map[string]int),
		instance: rand.Text(),
		changes:  make(map[string]string),
		closed:   make(chan struct{}),
	}
}

// register adds a new client for canvas id and returns its notification
// channels, the canvas's state, and an unregister func the caller must call
// (typically deferred) when the connection closes. The state is read under the
// same lock as the insert, so a canvas edit is either already in it or still
// to be signaled on reload, never both and never neither. ok is false (and
// unregister nil) when a configured cap is already at its ceiling. Both caps
// are checked under the same lock as the insert.
//
// viewer names who connects. One viewer gets at most half of each cap, so
// nobody can keep everybody else from live reload. anonymousViewers count as one
// viewer, since one share link opens as many as it likes. "" has no share.
func (h *hub) register(id, viewer string, watchComments bool) (events canvasEvents, state string, unregister func(), ok bool) {
	h.mu.Lock()
	if h.maxGlobal > 0 && h.total >= h.maxGlobal {
		h.mu.Unlock()
		return canvasEvents{}, "", nil, false
	}
	if h.maxPerCanvas > 0 && len(h.clients[id]) >= h.maxPerCanvas {
		h.mu.Unlock()
		return canvasEvents{}, "", nil, false
	}
	if h.overShareLocked(id, viewer) {
		h.mu.Unlock()
		return canvasEvents{}, "", nil, false
	}
	events.reload = make(chan struct{}, 1)
	if watchComments {
		events.comments = make(chan struct{}, 1)
		events.records = make(chan string, 1)
		events.uploads = make(chan struct{}, 1)
	}
	if h.clients[id] == nil {
		h.clients[id] = make(map[canvasEvents]string)
	}
	h.clients[id][events] = viewer
	if viewer != "" {
		h.viewers[viewer]++
	}
	h.total++
	state = h.stateLocked(id)
	h.mu.Unlock()

	return events, state, func() {
		h.mu.Lock()
		delete(h.clients[id], events)
		if len(h.clients[id]) == 0 {
			delete(h.clients, id)
		}
		if viewer != "" {
			if h.viewers[viewer]--; h.viewers[viewer] == 0 {
				delete(h.viewers, viewer)
			}
		}
		h.total--
		h.mu.Unlock()
	}, true
}

// anonymousViewers is the viewer of every connection to an Accounts hub that
// nobody signed in for.
const anonymousViewers = "anonymous"

// overShareLocked reports whether viewer already holds its half of a cap.
func (h *hub) overShareLocked(id, viewer string) bool {
	if viewer == "" {
		return false
	}
	if h.maxGlobal > 0 && h.viewers[viewer] >= max(h.maxGlobal/2, 1) {
		return true
	}
	if h.maxPerCanvas == 0 {
		return false
	}
	here := 0
	for _, v := range h.clients[id] {
		if v == viewer {
			here++
		}
	}
	return here >= max(h.maxPerCanvas/2, 1)
}

// stateLocked returns canvas id's state: an opaque value that stays the same
// until the canvas changes, the process restarts, or changes fills up.
func (h *hub) stateLocked(id string) string {
	if state, ok := h.changes[id]; ok {
		return state
	}
	return h.instance
}

// state returns canvas id's current state (see stateLocked).
func (h *hub) state(id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stateLocked(id)
}

// broadcast gives canvas id a new state, whether or not anyone is connected,
// and notifies every currently-connected client of it. It never blocks: a
// client whose channel is already full (a reload it hasn't consumed yet) just
// gets its pending reload coalesced.
func (h *hub) broadcast(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.changes[id]; !ok && len(h.changes) >= maxChanges {
		h.instance = rand.Text()
		clear(h.changes)
	}
	h.changes[id] = rand.Text()
	for events := range h.clients[id] {
		select {
		case events.reload <- struct{}{}:
		default:
		}
	}
}

// notifyComments is independent of canvas edits. A client fetches the latest
// discussion on a signal, so a single pending signal covers multiple writes.
func (h *hub) notifyComments(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for events := range h.clients[id] {
		select {
		case events.comments <- struct{}{}:
		default:
		}
	}
}

// notifyCanvasData coalesces committed changes independently of file reloads.
func (h *hub) notifyCanvasData(id string, uploads bool) {
	if !uploads {
		h.notifyCollection(id, "*") // reserved for shared keys, not a collection name
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for events := range h.clients[id] {
		select {
		case events.uploads <- struct{}{}:
		default:
		}
	}
}

// One pending name covers repeated writes to the same collection or to shared
// keys. Distinct names coalesce to an empty name, which refreshes all subscribers.
func (h *hub) notifyCollection(id, name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for events := range h.clients[id] {
		ch := events.records
		if ch == nil {
			continue
		}
		pending := name
		select {
		case previous := <-ch:
			if previous != name {
				pending = ""
			}
		default:
		}
		ch <- pending
	}
}

// clientCount returns the total number of connected SSE clients across all
// canvases. It reads the incrementally-maintained total (identical to summing
// the per-canvas maps, which it replaced), so the reaper's "any SSE client
// connected" liveness check is unchanged: a non-zero count still means at
// least one live connection.
func (h *hub) clientCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.total
}

// canvasClientCount returns the number of connected SSE clients for one
// canvas.
func (h *hub) canvasClientCount(id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients[id])
}

// closeAll signals every currently- and future-registered SSE handler to
// return promptly, so a graceful http.Server.Shutdown isn't left waiting on
// a client that keeps its connection open indefinitely (e.g. a browser tab
// left open on a canvas). It closes the single shared h.closed channel
// (returned by done), not each client's own per-connection reload channel --
// every SSE handler already selects on h.closed alongside its own reload
// channel and request context, so closing the one shared channel is
// sufficient to unblock all of them at once. Safe to call more than once and
// concurrently with register/unregister; handlers already selecting on done
// pick it up immediately, and any handler that calls register afterward
// finds done already closed.
func (h *hub) closeAll() {
	h.closeOnce.Do(func() { close(h.closed) })
}

// done returns the channel that's closed by closeAll. SSE handlers select
// on it alongside the request context and their own reload channel, so a
// shutdown unblocks them the same way a client disconnect would.
func (h *hub) done() <-chan struct{} {
	return h.closed
}
