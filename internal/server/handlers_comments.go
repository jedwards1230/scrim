package server

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
)

const inboxPath = "/api/comment-inbox"

// The gate allows sessions past the machine-write rule for these routes.
// The mux still binds the action, and the handler checks the caller under lock.
func isCommentPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/canvases/")
	if !ok {
		return false
	}
	id, tail, ok := strings.Cut(rest, "/")
	return ok && (tail == "comments" || strings.HasPrefix(tail, "comments/")) && canvas.ValidateID(id) == nil
}

func (s *Server) registerFeedback(mux *http.ServeMux) {
	const base = "/api/canvases/{id}/comments"
	mux.HandleFunc("GET "+base, s.commentsHandler("list"))
	mux.HandleFunc("POST "+base, s.commentsHandler("post"))
	mux.HandleFunc("DELETE "+base+"/{commentID}", s.commentsHandler("delete"))
	for _, action := range []string{"resolve", "reopen", "assign", "ack"} {
		mux.HandleFunc("POST "+base+"/{commentID}/"+action, s.commentsHandler(action))
	}
	mux.HandleFunc("GET "+inboxPath, s.handleCommentInbox)
}

type commentInput struct {
	Body            string         `json:"body"`
	Version         string         `json:"version"`
	ThreadID        string         `json:"thread_id"`
	AgentID         string         `json:"agent_id"`
	DeliveryID      string         `json:"delivery_id"`
	OfferAssignment bool           `json:"offer_assignment"`
	Anchor          *commentAnchor `json:"anchor"`
	SuggestedLabel  string         `json:"suggested_label"`
}

type commentPage struct {
	Version       string         `json:"version"`
	CanComment    bool           `json:"can_comment"`
	CanManage     bool           `json:"can_manage"`
	CanEditLabels bool           `json:"can_edit_labels,omitempty"`
	Labels        []string       `json:"labels,omitempty"`
	Threads       []publicThread `json:"threads"`
	Agents        []commentAgent `json:"agents"`
}

type publicThread struct {
	ID         string          `json:"id"`
	Resolved   bool            `json:"resolved"`
	CanResolve bool            `json:"can_resolve"`
	Assignment *assignment     `json:"assignment,omitempty"`
	Messages   []publicMessage `json:"messages"`
	Anchor     *commentAnchor  `json:"anchor,omitempty"`
}

type publicMessage struct {
	messageText
	CanDelete bool `json:"can_delete"`
}

func (d discussion) page(a reviewer, version string, agents []commentAgent) commentPage {
	p := commentPage{Version: version, CanComment: a.participant, CanManage: a.moderator, Agents: agents, Threads: make([]publicThread, 0, len(d.Threads))}
	for _, t := range d.Threads {
		pt := publicThread{ID: t.ID, Resolved: t.Resolved, CanResolve: a.canManage(t.Messages[0].Principal), Anchor: t.Anchor, Messages: make([]publicMessage, 0, len(t.Messages))}
		if t.Delivery != nil {
			pt.Assignment = &t.Delivery.Assignment
		}
		for _, m := range t.Messages {
			pt.Messages = append(pt.Messages, publicMessage{m.messageText, m.Principal != "" && a.canManage(m.Principal)})
		}
		p.Threads = append(p.Threads, pt)
	}
	return p
}

func (s *Server) commentsHandler(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if canvas.ValidateID(id) != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid canvas id")
			return
		}
		// Never wait on a client's upload with the canvas locked. Never echo a
		// decoder error (it can contain the review text).
		var in commentInput
		if action == "post" || action == "assign" || action == "ack" {
			b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
			if err != nil {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "request too large")
				return
			}
			if !utf8.Valid(b) || json.Unmarshal(b, &in) != nil ||
				(action == "assign" && in.AgentID == "") || (action == "ack" && in.DeliveryID == "") {
				writeJSONError(w, http.StatusBadRequest, "invalid feedback request")
				return
			}
			if action == "post" && in.SuggestedLabel != "" {
				label, err := canvas.NormalizeLabel(in.SuggestedLabel)
				if err != nil {
					writeJSONError(w, http.StatusBadRequest, labelNameError)
					return
				}
				in.SuggestedLabel = label
			}
		}
		status, out := s.commentsLocked(r, id, action, in)
		switch {
		case status == http.StatusNoContent:
			w.WriteHeader(status)
		case status >= http.StatusBadRequest:
			msg := http.StatusText(status)
			if status == http.StatusConflict {
				msg = "version, thread or delivery changed; re-read before retrying"
			}
			if status == http.StatusRequestEntityTooLarge {
				msg = "feedback limit exceeded"
			}
			writeJSONError(w, status, msg)
		default:
			writeJSON(w, status, out)
		}
	}
}

func (s *Server) commentsLocked(r *http.Request, id, action string, in commentInput) (int, any) {
	defer s.lockCanvas(id)()
	a, ok := s.reviewer(r)
	if !ok {
		return http.StatusForbidden, nil
	}
	if !canvas.Exists(s.canvasesDir, id) {
		return http.StatusNotFound, nil
	}
	owner, grants, labels, err := canvas.LoadOwnerGrantsAndLabels(s.metaDir, id)
	if err != nil {
		return http.StatusInternalServerError, nil
	}
	owner = ownerOrAdmin(owner)
	if !a.claims.Can(identity.ReadComments, owner, grants) {
		return http.StatusNotFound, nil
	}
	a.participant = a.claims.Can(identity.Comment, owner, grants)
	a.moderator = a.claims.Can(identity.ManageComments, owner, grants)
	if !s.enabled(id, canvas.Comments) {
		return http.StatusForbidden, nil
	}
	if action != "list" && !a.participant {
		return http.StatusForbidden, nil
	}
	if action == "assign" && (!a.moderator || !a.browser) {
		return http.StatusForbidden, nil
	}
	d, err := s.loadComments(id)
	if err != nil {
		return http.StatusInternalServerError, nil
	}
	var agents []commentAgent
	if action == "list" || action == "assign" {
		agents, err = s.commentAgents(a, owner, grants, d)
		if err != nil {
			return http.StatusServiceUnavailable, nil
		}
	}
	var version string
	if action == "list" || action == "post" {
		version, err = s.canvasVersion(id)
		if err != nil {
			return http.StatusInternalServerError, nil
		}
	}
	if action == "list" {
		page := d.page(a, version, agents)
		page.CanEditLabels = a.claims.Can(identity.Edit, owner, grants)
		page.Labels = labels
		if s.recoveryOnly(r, a.claims, deviceFrom(r.Context())) {
			page.CanComment = false
		}
		return http.StatusOK, page
	}
	var result any
	var status int
	switch action {
	case "post":
		if s.recoveryOnly(r, a.claims, deviceFrom(r.Context())) {
			return http.StatusForbidden, nil
		}
		if len(in.Body) > maxCommentBytes {
			return http.StatusRequestEntityTooLarge, nil
		}
		if strings.TrimSpace(in.Body) == "" || in.Version == "" || (in.Anchor != nil && (in.ThreadID != "" || !in.Anchor.valid())) {
			return http.StatusBadRequest, nil
		}
		if in.Version != version {
			return http.StatusConflict, nil
		}
		m := reviewMessage{
			Principal: a.principal,
			messageText: messageText{
				ID: rand.Text(), Body: in.Body, Version: version,
				Author: a.author, Agent: a.agent, CreatedAt: time.Now().UTC(),
				SuggestedLabel: in.SuggestedLabel,
			},
		}
		if in.OfferAssignment {
			if a.agent == "" || !a.moderator || a.claims.Account == "" {
				return http.StatusForbidden, nil
			}
			m.Offer = a.claims.Account
		}
		if in.ThreadID == "" {
			in.ThreadID = m.ID
			d.Threads = append(d.Threads, reviewThread{ID: m.ID, Messages: []reviewMessage{m}, Anchor: in.Anchor})
		} else {
			t := d.thread(in.ThreadID)
			if t == nil {
				return http.StatusNotFound, nil
			}
			if t.Resolved {
				return http.StatusConflict, nil
			}
			t.Messages = append(t.Messages, m)
			t.notify(a.principal)
		}
		// The canvas is its owner's, so everybody else has a share. An Editor too,
		// though they can delete anything here.
		if !a.claims.Can(identity.Manage, owner, grants) && d.overShare(a.author) {
			return http.StatusRequestEntityTooLarge, nil
		}
		status, result = http.StatusCreated, map[string]string{"id": m.ID, "thread_id": in.ThreadID}
	case "delete":
		status = d.delete(r.PathValue("commentID"), a)
	default:
		t := d.thread(r.PathValue("commentID"))
		if t == nil {
			return http.StatusNotFound, nil
		}
		status = t.change(a, action, in, agents)
	}
	if status >= http.StatusBadRequest {
		return status, nil
	}
	if err := s.saveComments(id, d); errors.Is(err, errDiscussionFull) {
		return http.StatusRequestEntityTooLarge, nil
	} else if err != nil {
		return http.StatusInternalServerError, nil
	}
	if s.HubMode() == HubModeAccounts {
		s.hub.notifyComments(id)
	}
	return status, result
}

func (t *reviewThread) change(a reviewer, action string, in commentInput, agents []commentAgent) int {
	switch action {
	case "resolve", "reopen":
		if !a.canManage(t.Messages[0].Principal) {
			return http.StatusForbidden
		}
		if t.Resolved && action == "reopen" {
			t.notify(a.principal)
		}
		t.Resolved = action == "resolve"
	case "assign":
		if t.Resolved {
			return http.StatusConflict
		}
		for _, agent := range agents {
			if agent.ID == in.AgentID {
				t.Delivery = &delivery{ID: rand.Text(), Recipient: agent.ID, Assignment: assignment{Name: agent.Name}}
				return http.StatusNoContent
			}
		}
		return http.StatusNotFound
	case "ack":
		if !a.moderator || a.agent == "" {
			return http.StatusForbidden
		}
		if t.Delivery == nil || t.Delivery.Recipient != a.principal {
			return http.StatusNotFound
		}
		if t.Delivery.ID != in.DeliveryID {
			return http.StatusConflict
		}
		t.Delivery.Assignment.Acknowledged = true
	default:
		return http.StatusNotFound
	}
	return http.StatusNoContent
}
