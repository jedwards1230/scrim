package server

import (
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
)

const inboxPageSize = 50

type inboxPage struct {
	Partial bool        `json:"partial,omitempty"`
	Items   []inboxItem `json:"items"`
	Next    string      `json:"next,omitempty"`
}

type inboxItem struct {
	CanvasID        string `json:"canvas_id"`
	ThreadID        string `json:"thread_id"`
	Version         string `json:"version"`
	ReviewedVersion string `json:"reviewed_version"`
	DeliveryID      string `json:"delivery_id"`
	Acknowledged    bool   `json:"acknowledged"`
	Resolved        bool   `json:"resolved"`
	Author          string `json:"author"`
	Preview         string `json:"preview"`
}

// Scan only canvases with feedback, one lock at a time. In particular, no
// ACL or recipient result is cached across requests, and deleting a canvas
// removes its inbox items in the very same operation. Order by filename
// (ReadDir order), then thread id. A cursor is only a comparison key.
func (s *Server) handleCommentInbox(w http.ResponseWriter, r *http.Request) {
	a, ok := s.reviewer(r)
	if !ok || a.agent == "" || a.claims.Account == "" {
		writeJSONError(w, http.StatusForbidden, "a device or OAuth connection on an Accounts hub is required")
		return
	}
	after, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("after"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid inbox cursor")
		return
	}
	file, thread, _ := strings.Cut(string(after), "/")
	entries, err := os.ReadDir(filepath.Join(s.metaDir, "comments"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		writeJSONError(w, http.StatusInternalServerError, "inbox unavailable")
		return
	}
	page := inboxPage{Items: []inboxItem{}}
	for _, entry := range entries {
		if r.Context().Err() != nil {
			return
		}
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || canvas.ValidateID(id) != nil || entry.Name() < file || !s.enabled(id, canvas.Comments) {
			continue
		}
		if entry.Name() != file {
			thread = ""
		}
		if err := s.collectInbox(id, thread, a, &page); err != nil {
			// A discussion or revision error concerns just this canvas.
			// Never log the underlying path or identify a skipped canvas.
			if !page.Partial {
				logging.Error(logging.CategoryConfig, errors.New("comment inbox: skipped unavailable feedback"))
			}
			page.Partial = true
			continue
		}
		if len(page.Items) > inboxPageSize {
			page.Items = page.Items[:inboxPageSize]
			last := page.Items[inboxPageSize-1]
			page.Next = base64.RawURLEncoding.EncodeToString([]byte(last.CanvasID + ".json/" + last.ThreadID))
			break
		}
	}
	// Scanning can wait behind several writers. If the credential changed
	// while we waited, release none of the buffered deliveries.
	current, ok := s.reviewer(r)
	if !ok || current.principal != a.principal || !slices.Equal(current.claims.Groups, a.claims.Groups) {
		writeJSONError(w, http.StatusForbidden, "agent access changed")
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) collectInbox(id, after string, a reviewer, p *inboxPage) error {
	defer s.lockCanvas(id)()
	if !canvas.Exists(s.canvasesDir, id) {
		return nil
	}
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil || identity.Role(ownerOrAdmin(owner), grants, a.claims) != canvas.RoleEditor {
		return nil
	}
	d, err := s.loadComments(id)
	if err != nil {
		return err
	}
	slices.SortFunc(d.Threads, func(x, y reviewThread) int { return strings.Compare(x.ID, y.ID) })
	var version string
	for _, t := range d.Threads {
		item := t.Delivery
		if item == nil || item.Recipient != a.principal || t.ID <= after {
			continue
		}
		if version == "" {
			version, err = s.canvasVersion(id)
			if err != nil {
				return err
			}
		}
		latest := t.Messages[len(t.Messages)-1]
		text := latest.Body
		if len(text) > 240 {
			n := 240
			for !utf8.RuneStart(text[n]) {
				n--
			}
			text = text[:n] + "…"
		}
		p.Items = append(p.Items, inboxItem{CanvasID: id, ThreadID: t.ID, DeliveryID: item.ID, Version: version, ReviewedVersion: t.Messages[0].Version, Acknowledged: item.Assignment.Acknowledged, Resolved: t.Resolved, Author: latest.Author, Preview: text})
		if len(p.Items) > inboxPageSize {
			break
		}
	}
	return nil
}
