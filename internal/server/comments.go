package server

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// The discussion and its deliveries live in one record. The inbox is a view
// of these records, never a second copy of a message or an access grant. All
// access (including cleanup on id reuse) is under the canvas write lock.
const (
	maxCommentBytes    = 8 << 10
	maxDiscussionBytes = 512 << 10
)

var errDiscussionFull = errors.New("canvas feedback limit reached")

type discussion struct {
	Threads []reviewThread `json:"threads"`
}

type reviewThread struct {
	ID       string          `json:"id"`
	Resolved bool            `json:"resolved"`
	Messages []reviewMessage `json:"messages"`
	Delivery *delivery       `json:"delivery,omitempty"`
	Anchor   *commentAnchor  `json:"anchor,omitempty"`
}

// These fields alone are public. Never marshal a stored discussion into an
// HTTP response: it includes stable principals and private routing keys.
type messageText struct {
	ID             string    `json:"id"`
	Body           string    `json:"body"`
	Version        string    `json:"version"`
	Author         string    `json:"author"`
	Agent          string    `json:"agent,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	SuggestedLabel string    `json:"suggested_label,omitempty"`
}

type reviewMessage struct {
	messageText
	Principal string `json:"principal"`
	Offer     string `json:"offer,omitempty"` // account subject, only by explicit opt-in
}

type delivery struct {
	ID         string     `json:"id"`
	Recipient  string     `json:"recipient"`
	Assignment assignment `json:"assignment"`
}

type assignment struct {
	Name         string `json:"name"`
	Acknowledged bool   `json:"acknowledged"`
}

func (t *reviewThread) notify(principal string) {
	if d := t.Delivery; d != nil && d.Recipient != principal {
		// A delayed acknowledgement of yesterday's message cannot mark a new
		// reply, reassignment or reopened thread as read.
		d.ID = rand.Text()
		d.Assignment.Acknowledged = false
	}
}

func (d *discussion) thread(id string) *reviewThread {
	for i := range d.Threads {
		if d.Threads[i].ID == id {
			return &d.Threads[i]
		}
	}
	return nil
}

// overShare reports whether author's messages take up more than half of a
// canvas's feedback space, which would leave none for others. It goes by the
// address shown, since each device and agent of a person is its own Principal.
func (d *discussion) overShare(author string) bool {
	size := 0
	for _, t := range d.Threads {
		for _, m := range t.Messages {
			if m.Author == author {
				b, _ := json.Marshal(m)
				size += len(b)
			}
		}
	}
	return size > maxDiscussionBytes/2
}

// A root is also the thread handle. Deleting it must not let its author
// delete somebody else's replies. Keep a timestamp/version tombstone until
// the last reply goes away, then forget the whole thread and delivery.
func (d *discussion) delete(id string, who reviewer) int {
	for i := range d.Threads {
		t := &d.Threads[i]
		for j, m := range t.Messages {
			if m.ID != id || m.Principal == "" {
				continue
			}
			if !who.canManage(m.Principal) {
				return http.StatusForbidden
			}
			if j == 0 && len(t.Messages) > 1 {
				t.Messages[0] = reviewMessage{messageText: messageText{ID: id, Author: "Deleted", Body: "[Comment deleted]", Version: m.Version, CreatedAt: m.CreatedAt}}
			} else {
				t.Messages = slices.Delete(t.Messages, j, j+1)
				if len(t.Messages) == 0 || (len(t.Messages) == 1 && t.Messages[0].Principal == "") {
					d.Threads = slices.Delete(d.Threads, i, i+1)
				}
			}
			return http.StatusNoContent
		}
	}
	return http.StatusNotFound
}

func (s *Server) commentPath(id string) string {
	return filepath.Join(s.metaDir, "comments", id+".json")
}

func (s *Server) loadComments(id string) (discussion, error) {
	b, err := os.ReadFile(s.commentPath(id)) //nolint:gosec // validated id under the hub's private metadata directory
	if errors.Is(err, os.ErrNotExist) {
		return discussion{}, nil
	}
	if err != nil {
		return discussion{}, err
	}
	var d discussion
	if len(b) > maxDiscussionBytes || json.Unmarshal(b, &d) != nil || d.Threads == nil {
		return discussion{}, errors.New("invalid discussion")
	}
	for _, t := range d.Threads {
		if len(t.Messages) == 0 || t.ID == "" || t.ID != t.Messages[0].ID || (t.Anchor != nil && !t.Anchor.valid()) {
			return discussion{}, errors.New("invalid thread")
		}
	}
	return d, nil
}

func (s *Server) saveComments(id string, d discussion) error {
	if len(d.Threads) == 0 {
		return s.removeComments(id)
	}
	buf, err := json.Marshal(d)
	if err != nil {
		return err
	}
	// JSON false takes one extra byte. Reserve it for reopening or resetting
	// an acknowledgement even when every byte of review space is taken.
	budget := len(buf)
	if budget+2*len(d.Threads) > maxDiscussionBytes {
		for _, t := range d.Threads {
			if t.Resolved {
				budget++
			}
			if t.Delivery != nil && t.Delivery.Assignment.Acknowledged {
				budget++
			}
		}
		if budget > maxDiscussionBytes {
			return errDiscussionFull
		}
	}
	return writePrivateMetadata(s.commentPath(id), buf)
}

func (s *Server) removeComments(id string) error {
	err := os.Remove(s.commentPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
