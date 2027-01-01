package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
)

const labelNameError = "labels must have 1–48 characters, include visible text, and have no control or directional formatting characters"

func isLabelPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/canvases/")
	if !ok {
		return false
	}
	id, tail, ok := strings.Cut(rest, "/")
	return ok && tail == "labels" && canvas.ValidateID(id) == nil
}

func (s *Server) handleUpdateCanvasLabels(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if canvas.ValidateID(id) != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid canvas id")
		return
	}
	// Parse before taking the canvas lock; the limit accommodates both sets of
	// twenty labels, even if every character is represented by a surrogate pair.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "label request too large")
		} else {
			writeJSONError(w, http.StatusBadRequest, "invalid label request")
		}
		return
	}
	var in struct {
		Add    []string `json:"add"`
		Remove []string `json:"remove"`
	}
	if !utf8.Valid(body) || json.Unmarshal(body, &in) != nil || len(in.Add)+len(in.Remove) == 0 {
		writeJSONError(w, http.StatusBadRequest, "provide labels to add or remove")
		return
	}
	unlock, ok := s.lockForWrite(w, r, identity.Edit, id)
	if !ok {
		return
	}
	defer unlock()
	if !canvas.Exists(s.canvasesDir, id) {
		writeJSONError(w, http.StatusNotFound, "canvas not found")
		return
	}
	labels, changed, err := canvas.UpdateLabels(s.metaDir, id, in.Add, in.Remove)
	switch {
	case errors.Is(err, canvas.ErrInvalidLabel):
		writeJSONError(w, http.StatusBadRequest, labelNameError+"; a canvas can have at most 20 labels")
	case err != nil:
		logging.Error(logging.CategoryHTTP, fsCause(err))
		writeJSONError(w, http.StatusInternalServerError, "updating labels failed")
	default:
		if changed && s.HubMode() == HubModeAccounts {
			s.hub.notifyComments(id)
		}
		if labels == nil {
			labels = []string{}
		}
		writeJSON(w, http.StatusOK, struct {
			Labels []string `json:"labels"`
		}{Labels: labels})
	}
}
