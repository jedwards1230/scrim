package server

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/version"
)

// The routes of Recently deleted (trash.go). An item is its owner's, or the
// admin's, and nobody else is told that it exists: not the people the canvas was
// shared with either.

//go:embed templates/deleted.html.tmpl
var deletedTemplateSrc string

var deletedTemplate = mustPageTemplate("deleted", deletedTemplateSrc)

type deletedPageData struct {
	Version string
	Account accountData
	// Kept is how long the hub keeps what is deleted now, empty when it doesn't.
	Kept string
}

const deletedPath = "/api/deleted-canvases"

const errNoDeletedCanvas = "no such deleted canvas"

// recoverStranded puts canvas id's directory back when it is missing although
// nothing deleted the canvas: from the files an interrupted change moved aside,
// or else empty. Its history and data can then be kept with it. The caller holds
// id's write lock.
func (s *Server) recoverStranded(w http.ResponseWriter, id string) (recovered, ok bool) {
	if recovered, ok := s.putBackSetAside(w, id); recovered || !ok {
		return recovered, ok
	}
	stranded, err := s.stranded(id)
	if err == nil && stranded {
		err = os.MkdirAll(canvas.Dir(s.canvasesDir, id), 0o755) //nolint:gosec // as canvas.Create does
	}
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "deleting the canvas failed")
		return false, false
	}
	return stranded, true
}

// stranded reports whether canvas id has a record that no delete marked. For an
// ID without a directory, that is a canvas whose files went missing.
func (s *Server) stranded(id string) (bool, error) {
	rec, err := canvas.HasRecord(s.metaDir, id)
	if err != nil || !rec {
		return false, err
	}
	deleting, err := canvas.Deleting(s.metaDir, id)
	return !deleting, err
}

// deleteToTrash answers a DELETE by moving canvas id to Recently deleted. The
// caller holds its write lock.
func (s *Server) deleteToTrash(w http.ResponseWriter, id string) {
	it, deleted, err := s.moveToTrash(id)
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: %w", err))
		msg := "deleting the canvas failed; nothing was changed"
		if deleted {
			msg = "the canvas was deleted and can be restored, but some of it is still under its id; the hub keeps trying to move that"
		}
		writeJSONError(w, http.StatusInternalServerError, msg)
		return
	}
	writeJSON(w, http.StatusOK, apiclient.DeleteResponse{DeletedID: it.id, RestorableUntil: it.PurgeAt})
}

// deletedInfo is what the record of an item says, if c may have it.
func (s *Server) deletedInfo(c identity.Claims, it trashItem) (canvas.Info, bool) {
	if it.State != trashKept {
		// An interrupted delete that never happened, or a restore that did.
		if held, err := present(s.at(&it, canvas.Dir(s.canvasesDir, it.Canvas))); err != nil || !held {
			return canvas.Info{}, false
		}
	}
	info, err := canvas.ReadRecord(it.metaDir(), it.Canvas)
	if err != nil {
		// As with a live canvas, that isn't the owner's any more.
		return canvas.Info{ID: it.Canvas}, c.Admin
	}
	return info, c.Admin || c.Can(identity.Delete, ownerOrAdmin(info.Owner), nil)
}

// deletedItem is the item called id, if c may have it.
func (s *Server) deletedItem(c identity.Claims, id string) (trashItem, bool) {
	s.trash.mu.Lock()
	it := s.trash.items[id]
	if it == nil {
		s.trash.mu.Unlock()
		return trashItem{}, false
	}
	item := *it
	s.trash.mu.Unlock()
	_, ok := s.deletedInfo(c, item)
	return item, ok
}

// deletedItems is what c has in Recently deleted, the newest first.
func (s *Server) deletedItems(c identity.Claims) []apiclient.DeletedCanvas {
	out := []apiclient.DeletedCanvas{}
	for _, it := range s.trash.all() {
		info, ok := s.deletedInfo(c, it)
		if !ok {
			continue
		}
		d := apiclient.DeletedCanvas{
			DeletedID: it.id, ID: it.Canvas, Title: info.Title, Icon: info.Icon, Color: info.Color,
			DeletedAt: it.DeletedAt, RestorableUntil: it.PurgeAt, SizeBytes: s.trash.sizeOf(it),
		}
		if c.Admin {
			d.Owner = ownerOrAdmin(info.Owner).Address
		}
		out = append(out, d)
	}
	return out
}

// handleListDeleted serves GET /api/deleted-canvases.
func (s *Server) handleListDeleted(w http.ResponseWriter, r *http.Request) {
	c := claimsFrom(r.Context())
	if !c.Authenticated() {
		// An Open hub lets anybody read, so an empty list would pass for the
		// answer to a token it refused.
		writeNeedsLogin(w, http.StatusUnauthorized, "unauthorized: missing or invalid token")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.deletedItems(c))
}

// hasDeleted reports whether c has anything in Recently deleted.
func (s *Server) hasDeleted(c identity.Claims) bool {
	return slices.ContainsFunc(s.trash.all(), func(it trashItem) bool {
		_, ok := s.deletedInfo(c, it)
		return ok
	})
}

// deletedKept is how long a canvas deleted now is kept, for people: "30 days".
func (s *Server) deletedKept() string {
	if s.trash == nil || s.trash.retention <= 0 {
		return ""
	}
	return forHumans(s.trash.retention)
}

// handleDeletedPage serves GET /deleted, which lists the items with
// GET /api/deleted-canvases.
func (s *Server) handleDeletedPage(w http.ResponseWriter, r *http.Request) {
	data := deletedPageData{Version: version.Short(), Account: accountFrom(claimsFrom(r.Context())), Kept: s.deletedKept()}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", shellCSP)
	w.Header().Set("Cache-Control", "no-store")
	if err := deletedTemplate.Execute(w, data); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// handleRestoreDeleted serves POST /api/deleted-canvases/{item}/restore: the
// canvas is back as it was, under its old ID or the one the body names, except
// that share links stay off and everybody is asked about its tools again.
func (s *Server) handleRestoreDeleted(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	c := claimsFrom(r.Context())
	it, ok := s.deletedItem(c, r.PathValue("item"))
	if !ok {
		writeJSONError(w, http.StatusNotFound, errNoDeletedCanvas)
		return
	}
	target := cmp.Or(body.ID, it.Canvas)
	if err := canvas.ValidateID(target); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if pending := it.pendingOn(); pending != "" {
		if err := s.settleLocked(pending); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error()+"; try again")
			return
		}
		if it.State == trashRestoring {
			if _, still := s.deletedItem(c, it.id); !still {
				s.writeRestored(w, c, it.RestoreTo) // that was all it needed
				return
			}
		}
	}

	const taken = "another canvas has this address now; restore this one under another id"
	unlock, err := s.lockAuthorized(c, identity.Manage, target)
	switch {
	case errors.Is(err, errWriteDenied):
		writeJSONError(w, http.StatusConflict, taken)
		return
	case errors.Is(err, canvas.ErrReservedID):
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		logging.Error(logging.CategoryHTTP, fmt.Errorf("restore canvas: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "restoring the canvas failed; nothing was changed")
		return
	}
	defer unlock()
	if !s.credentialStillLive(w, r) {
		return
	}
	used, err := present(canvas.Dir(s.canvasesDir, target))
	if err == nil && !used {
		used, err = s.stranded(target)
	}
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("restore canvas: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "restoring the canvas failed; nothing was changed")
		return
	}
	if used {
		writeJSONError(w, http.StatusConflict, taken)
		return
	}

	s.trash.mu.Lock()
	defer s.trash.mu.Unlock()
	item := s.trash.items[it.id]
	if item == nil || item.State != trashKept {
		// Restored or removed by somebody else meanwhile.
		writeJSONError(w, http.StatusNotFound, errNoDeletedCanvas)
		return
	}
	if !s.clearForCreate(w, target) {
		return
	}
	if err = s.removeCanvasVersion(target); err != nil {
		err = fmt.Errorf("clearing the ID: %w", fsCause(err))
	} else {
		err = s.restoreFromTrash(item, target)
	}
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("restore canvas: %w", err))
		msg := "restoring the canvas failed; nothing was changed"
		if item.State != trashKept {
			msg = "restoring the canvas didn't finish; the hub keeps trying, and you can try again"
		}
		writeJSONError(w, http.StatusInternalServerError, msg)
		return
	}
	s.writeRestored(w, c, target)
}

func (s *Server) writeRestored(w http.ResponseWriter, c identity.Claims, id string) {
	info, err := canvas.GetStrict(s.canvasesDir, s.metaDir, id)
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("restore canvas: reading it back: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "the canvas was restored, but reading it back failed")
		return
	}
	writeJSON(w, http.StatusOK, s.canvasResponse(info, c))
}

// handlePurgeDeleted serves DELETE /api/deleted-canvases/{item}: gone for good.
func (s *Server) handlePurgeDeleted(w http.ResponseWriter, r *http.Request) {
	c := claimsFrom(r.Context())
	it, ok := s.deletedItem(c, r.PathValue("item"))
	if !ok {
		writeJSONError(w, http.StatusNotFound, errNoDeletedCanvas)
		return
	}
	pending := it.pendingOn()
	if pending != "" {
		defer s.lockCanvas(pending)()
	}
	if !s.credentialStillLive(w, r) {
		return
	}
	dir, err := s.takeForGood(it.id, pending)
	if errors.Is(err, errNotKept) {
		writeJSONError(w, http.StatusNotFound, errNoDeletedCanvas)
		return
	}
	if errors.Is(err, errTrashPending) {
		writeJSONError(w, http.StatusInternalServerError, err.Error()+"; try again")
		return
	}
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("recently deleted: removing for good: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "deleting it for good failed; nothing was changed")
		return
	}
	removeTaken(dir)
	w.WriteHeader(http.StatusNoContent)
}

// errNotKept is that somebody else restored or removed the item meanwhile.
var errNotKept = errors.New("not in Recently deleted")

// takeForGood takes the item called id, to be removed. If a delete of it isn't
// finished, that is finished first. An unfinished restore is taken back: it must
// not go on now, nor leave parts of the canvas behind. The caller holds the lock
// of pending, the canvas such a move concerned when it looked.
func (s *Server) takeForGood(id, pending string) (string, error) {
	t := s.trash
	t.mu.Lock()
	defer t.mu.Unlock()
	it := t.items[id]
	if it == nil || it.State != trashKept && it.pendingOn() != pending {
		return "", errNotKept
	}
	if it.State != trashKept {
		held, err := present(s.at(it, canvas.Dir(s.canvasesDir, it.Canvas)))
		if err == nil && !held {
			return "", errNotKept
		}
		if err == nil && it.State == trashRestoring {
			err = s.undoRestore(it)
		} else if err == nil {
			err = s.finishDeleting(it)
		}
		if err != nil {
			logging.Error(logging.CategoryHTTP, fmt.Errorf("recently deleted: finishing an interrupted move: %w", err))
			return "", errTrashPending
		}
	}
	return t.take(it)
}
