package server

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
)

const sseHeartbeatInterval = 15 * time.Second

// sseStateEvent is the format of the event that carries a canvas's state.
const sseStateEvent = "event: state\ndata: %s\n\n"

// writeUpdated sends when the canvas's files last changed, for the shell's
// "Updated" label. A canvas that is gone sends nothing.
func writeUpdated(w io.Writer, root string) error {
	t := canvas.LastModified(root)
	if t.IsZero() {
		return nil
	}
	_, err := fmt.Fprintf(w, "event: updated\ndata: %s\n\n", t.UTC().Format(time.RFC3339))
	return err
}

// handleSSE serves /c/<id>/__events: a per-canvas Server-Sent Events stream
// that emits a "reload" event whenever the filesystem watcher detects a
// (debounced) change under that canvas's directory.
//
// The canvas's state (see hub.stateLocked) opens the stream and follows every
// reload. A shell that reconnects compares it with the last one it saw, and so
// knows whether it missed a change or a restart without reloading to find out.
// An "updated" event with the time of the last change comes after each state.
// Authorized Accounts browsers can also receive a "comments" invalidation;
// it never changes canvas state or contains any discussion data.
func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		http.NotFound(w, r)
		return
	}
	root := canvas.Dir(s.canvasesDir, id)
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		http.NotFound(w, r)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	// Register with the hub *before* writing the response headers: once the
	// client observes a 200, it (and anything asserting on hub.clientCount,
	// e.g. the shutdown tests) must be able to assume the connection is
	// already tracked. Registering after the header write/flush leaves a
	// window where the client sees "connected" before the server has
	// actually recorded it -- a real, if narrow, TOCTOU race between the
	// two goroutines.
	watchData := s.HubMode() == HubModeAccounts && sessionIDFrom(r.Context()) != ""
	events, state, unregister, ok := s.hub.register(id, s.streamViewer(r), watchData)
	if !ok {
		// A configured SSE cap (hub-only; the local daemon leaves both caps
		// at 0/unlimited) is at its ceiling. Reject before writing any 200
		// headers, so the client never observes a "connected" stream that
		// was never tracked -- keeping the TOCTOU note above accurate.
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		return
	}
	defer unregister()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	// Flushed together with the headers, so the state is there as soon as the
	// stream is open. Firefox also needs a first body byte to call it open.
	if _, err := fmt.Fprintf(w, sseStateEvent, state); err != nil {
		return
	}
	flusher.Flush()
	if err := writeUpdated(w, root); err != nil {
		return
	}
	flusher.Flush()
	// An open SSE connection counts as activity for its whole lifetime (via
	// the reaper's separate SSE-client-count check); touching activity
	// again on disconnect restarts the idle clock from the moment the
	// connection actually closes rather than from when it was opened.
	defer s.activity.touch()

	heartbeat := time.NewTicker(sseHeartbeatInterval)
	defer heartbeat.Stop()

	// The gate decided once, when the stream opened. Asked again before each
	// event and heartbeat, so a stream ends within a heartbeat of the access.
	linkID := ""
	if _, grants, err := canvas.LoadOwnerGrants(s.metaDir, id); err == nil {
		linkID = matchingLink(grants, linkSecretFrom(r))
	}
	viewer := s.requestGrant(r, id, linkID)
	ended := func() bool {
		if allowed, _ := s.frameGrantAccess(viewer); allowed {
			return false
		}
		// The reload brings the page to what its viewer may see now.
		_, _ = io.WriteString(w, "event: reload\ndata: reload\n\n")
		flusher.Flush()
		return true
	}
	sendDataChange := func(kind, name string) bool {
		if ended() {
			return false
		}
		if kind == "records" && !s.enabled(id, canvas.SharedStorage) {
			return true
		}
		// A stream that still has a share link is not necessarily a member.
		if _, err := s.canvasAppAccess(r, id, identity.ReadComments); err != nil {
			return true
		}
		if name != "" {
			kind += ":" + name
		}
		if _, err := fmt.Fprintf(w, "event: canvas-data\ndata: %s\n\n", kind); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.hub.done():
			// The server is shutting down: return promptly instead of
			// waiting for this client to disconnect on its own, so a
			// graceful http.Server.Shutdown isn't blocked on a browser tab
			// left open indefinitely (see initiateShutdown).
			return
		case <-events.reload:
			if ended() {
				return
			}
			// Reload first: a client that gets only half of this must reload
			// once too often rather than believe it is up to date.
			if _, err := fmt.Fprintf(w, "event: reload\ndata: reload\n\n"+sseStateEvent, s.hub.state(id)); err != nil {
				return
			}
			if err := writeUpdated(w, root); err != nil {
				return
			}
			flusher.Flush()
		case <-events.comments:
			if ended() {
				return
			}
			// Admission to the canvas stream is not permission to read
			// comments: a share link can watch the canvas, and a grant or
			// session may have been revoked since the stream opened.
			if !s.canStreamComments(r, id) {
				continue
			}
			if _, err := io.WriteString(w, "event: comments\ndata: changed\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case name := <-events.records:
			if !sendDataChange("records", name) {
				return
			}
		case <-events.uploads:
			if !sendDataChange("uploads", "") {
				return
			}
		case <-heartbeat.C:
			if ended() {
				return
			}
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// streamViewer names who r's stream counts against (see hub.register): a person's
// sessions, devices and agents together. An Open hub and the local daemon know
// no people, so they have no shares.
func (s *Server) streamViewer(r *http.Request) string {
	if s.HubMode() != HubModeAccounts {
		return ""
	}
	g := frameGrant{claims: claimsFrom(r.Context()), sessionID: sessionIDFrom(r.Context())}
	if tok := deviceFrom(r.Context()); tok != nil {
		g.userTokenID = tok.ID
	}
	if !g.claims.Authenticated() && !g.claims.Admin && g.sessionID == "" && g.userTokenID == "" {
		return anonymousViewers
	}
	return g.principal()
}

func (s *Server) canStreamComments(r *http.Request, id string) bool {
	if s.hubCfg == nil {
		return false
	}
	defer s.lockCanvas(id)()
	a, ok := s.reviewer(r)
	if !ok || !a.browser || !s.enabled(id, canvas.Comments) {
		return false
	}
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	return err == nil && a.claims.Can(identity.ReadComments, ownerOrAdmin(owner), grants)
}
