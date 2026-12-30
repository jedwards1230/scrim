package server

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/logging"
)

// localStorage for framed canvases.
//
//	GET  /c/{id}/__raw/{token}/__scrim/local-storage.js   the stand-in, with the viewer's items
//	POST /api/canvases/{id}/data/local                    save changes, one JSON line each
//
// localStorage is synchronous, so its contents have to be in the page before
// the page's first script runs. Every framed HTML page therefore starts with a
// blocking script (assets/frame-local.js) that carries them. If it fails to
// load, localStorage throws as it did before: a page never sees an empty
// storage, and so never saves its defaults over what is really there.
//
// The frame has no cookie, so the script's request is authorized like the
// frame's other files, by the frame token, and shows the items of the person
// whose session minted it. That token is known to the canvas's own script,
// which can read the same items anyway. Saving goes through the shell with the
// viewer's session, under the rules of the viewer scope of scrim.storage:
// same access, same lifetime, and off when storage.viewer is.

//go:embed assets/frame-local.js
var frameLocalScript string

const (
	// localScope is the storage path segment saves go to.
	localScope = "local"
	// frameLocalPath is where a frame loads its localStorage from, below its
	// frame root. It is the one framed path a canvas file cannot use.
	frameLocalPath = "__scrim/local-storage.js"
	// localUploadTimeout replaces the server's read timeout for a save, which
	// can be large and come from a slow phone.
	localUploadTimeout = 10 * time.Minute
	// maxLocalSaves is how many saves one viewer may have under way. Each can
	// take canvasdata.MaxLocalBatchBytes of disk before it is accepted. A tab
	// sends one at a time, so this is only reached by several tabs together.
	maxLocalSaves = 4
)

// saveSlots counts what each viewer has under way. Its zero value is ready.
type saveSlots struct {
	mu sync.Mutex
	n  map[string]int
}

// take reserves a slot for viewer, unless all of them are taken.
func (s *saveSlots) take(viewer string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n[viewer] >= maxLocalSaves {
		return false
	}
	if s.n == nil {
		s.n = map[string]int{}
	}
	s.n[viewer]++
	return true
}

func (s *saveSlots) release(viewer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n[viewer]--; s.n[viewer] == 0 {
		delete(s.n, viewer)
	}
}

// frameLocalTag is the script element that loads a frame's localStorage.
func frameLocalTag(id, frameTok string) string {
	return `<script src="` + canvasFrameRoot(id, frameTok) + frameLocalPath + `"></script>` + "\n"
}

// handleFrameLocalStorage serves frame-local.js applied to the viewer's items.
func (s *Server) handleFrameLocalStorage(w http.ResponseWriter, r *http.Request) {
	id, tok := r.PathValue("id"), r.PathValue("frame")
	h := w.Header()
	h.Set("Content-Type", "text/javascript; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox")

	// The gate has just checked the token and everything behind it. A saved
	// version's frame gets none of the canvas's stored data.
	g, ok := s.frames.lookup(tok, id)
	if !ok || g.snapshot != "" {
		http.NotFound(w, r)
		return
	}
	opts := struct {
		Persist  bool   `json:"persist"`
		Bridge   string `json:"bridge"`
		MaxChars int    `json:"maxChars"`
		MaxKeys  int    `json:"maxKeys"`
	}{MaxChars: canvasdata.MaxLocalChars, MaxKeys: canvasdata.MaxLocalKeys}
	items := io.NopCloser(strings.NewReader(""))
	if g.sessionID != "" && g.claims.Subject != "" && s.enabled(id, canvas.ViewerStorage) {
		opts.Persist, opts.Bridge = true, s.storageBridgeNonce(tok)
		var err error
		if items, err = s.canvasData.Local(id, viewerKey(g.claims)).Open(); err != nil {
			s.storageFailure(w, err)
			return
		}
	}
	defer func() { _ = items.Close() }()
	tail, err := json.Marshal(opts)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// The log's lines are JSON arrays with no newline inside them, so a comma
	// after each makes them the elements of one JavaScript array. A copy cut
	// short is a syntax error, never a shorter list.
	_, _ = io.WriteString(w, strings.TrimSpace(frameLocalScript)+"([\n")
	if _, err := io.Copy(&commaLines{w}, items); err != nil {
		return
	}
	_, _ = io.WriteString(w, "],"+string(tail)+");\n")
}

// commaLines writes what it is given with a comma before every newline.
type commaLines struct{ w io.Writer }

func (c *commaLines) Write(p []byte) (int, error) {
	if _, err := c.w.Write(bytes.ReplaceAll(p, []byte("\n"), []byte(",\n"))); err != nil {
		return 0, err
	}
	return len(p), nil
}

// handleSaveLocalStorage serves POST /api/canvases/{id}/data/local: all of the
// changes in the body, or none.
func (s *Server) handleSaveLocalStorage(w http.ResponseWriter, r *http.Request) {
	storageHeaders(w)
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		storageError(w, http.StatusBadRequest, "invalid_id", "invalid canvas id")
		return
	}
	if !s.enabled(id, canvas.ViewerStorage) {
		storageError(w, http.StatusForbidden, "capability_disabled", "this storage scope is disabled")
		return
	}
	if !s.storageRateAllowed(w, r, id, false) || !s.storageCanvasExists(w, id) {
		return
	}
	viewer, ok := s.storageViewer(w, r)
	if !ok {
		return
	}
	if !s.framesBlocked(r, id) {
		refuseStale(w)
		return
	}
	if r.ContentLength > canvasdata.MaxLocalBatchBytes {
		localSaveTooLarge(w)
		return
	}
	if !s.localSaves.take(viewer) {
		w.Header().Set("Retry-After", "2")
		storageError(w, http.StatusTooManyRequests, "rate_limited", "too many saves at once; try again shortly")
		return
	}
	defer s.localSaves.release(viewer)
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(localUploadTimeout))
	check := s.storageWriteCheck(r, id, canvasdata.Viewer, claimsFrom(r.Context()))
	body := &uploadReader{r: r.Body}
	switch err := s.canvasData.Local(id, viewer).Apply(body, check); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case body.failed:
		// The viewer left or their connection dropped. Not logged: nothing is
		// wrong with the hub. If the shell is still there, a 5xx has it retry.
		storageError(w, http.StatusServiceUnavailable, "incomplete", "the save did not arrive in full")
	case errors.Is(err, canvasdata.ErrInvalidValue):
		storageError(w, http.StatusBadRequest, "invalid_value", `each line must be ["key","value"], ["key"] or [], as JSON without spaces`)
	case errors.Is(err, canvasdata.ErrValueTooLarge):
		localSaveTooLarge(w)
	case errors.Is(err, canvasdata.ErrDiskLow):
		// The shell keeps the change and tries again, so it is saved once
		// someone has made room.
		logging.Error(logging.CategoryConfig, err)
		w.Header().Set("Retry-After", "60")
		storageError(w, http.StatusInsufficientStorage, "storage_full", "the hub's disk is almost full; the change is not saved yet")
	default:
		s.storageFailure(w, err)
	}
}

// uploadReader notes whether reading r failed, to tell a broken upload from a
// storage failure.
type uploadReader struct {
	r      io.Reader
	failed bool
}

func (u *uploadReader) Read(p []byte) (int, error) {
	n, err := u.r.Read(p)
	u.failed = u.failed || err != nil && !errors.Is(err, io.EOF)
	return n, err
}

func localSaveTooLarge(w http.ResponseWriter) {
	storageError(w, http.StatusRequestEntityTooLarge, "value_too_large", "one save has too many changes or bytes")
}
