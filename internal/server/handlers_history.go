package server

import (
	"bytes"
	_ "embed"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/snapshot"
)

//go:embed templates/history.html.tmpl
var historyTemplateSrc string

var historyTemplate = mustPageTemplate("history", historyTemplateSrc)

const (
	// historyPathSegment marks a saved version's page: /c/{id}/__history/{name}.
	historyPathSegment = "__history"

	// historySandboxPolicy is frameSandboxPolicy for a saved version: its
	// script runs so that it looks as it did, but it opens, submits and
	// downloads nothing.
	historySandboxPolicy = "allow-scripts"
)

// historyFrameKey carries the snapshot name a frame token was minted for from
// the gate to handleCanvasFrame.
type historyFrameKey struct{}

// versionLabels says what an automatic snapshot was taken before, by the
// operation its revision records.
var versionLabels = map[string]string{
	"push":       "Before a push",
	"post":       "Before a post",
	"revert":     "Before a restore",
	"copy":       "Before a copy replaced it",
	"file.write": "Before a file write",
	"file.edit":  "Before a file edit",
	editorSave:   "Before edits in the browser",
}

type historyData struct {
	ID, Title  string
	FaviconURL string
	CanvasURL  string
	FrameURL   string
	Sandbox    string
	// Label is worded like the shell's list: "Version 3 — Before a push".
	Label string
	// By is who made the change this version was saved before.
	By                string
	SavedAt, SavedAgo string
	RestoreURL        string
	// Version is the live version this page was rendered against. A restore
	// sends it, so it never replaces files somebody published since.
	Version string

	frameToken string
}

// handleHistoryPage serves GET /c/{id}/__history/{name} (hub only): one saved
// version of a canvas, read-only, with a button that restores it. The gate has
// checked that the caller may view the canvas. An old version takes more:
// anyone who may not edit gets the same 404 as for a version that isn't there.
func (s *Server) handleHistoryPage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if canvas.ValidateID(id) != nil {
		http.NotFound(w, r)
		return
	}
	data, ok, err := s.historyPage(r, id, r.PathValue("name"))
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("canvas history: %w", fsCause(err)))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	var buf bytes.Buffer
	if err := historyTemplate.Execute(&buf, data); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", shellCSP)
	if g, live := s.frames.lookup(data.frameToken, id); g.blocked || !live {
		s.setBlockedShellPolicy(w, r, id, data.frameToken)
	}
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

// savedVersion finds one saved version and its number, the one the shell's list
// gives it. The number is 0 when there is no such version, and when the caller
// may not edit the canvas: an old version can hold what was taken out before
// the canvas was shared. The caller holds the canvas's lock.
func (s *Server) savedVersion(id, name string, c identity.Claims) (snapshot.Entry, int, error) {
	if !canvas.Exists(s.canvasesDir, id) {
		return snapshot.Entry{}, 0, nil
	}
	if may, err := s.canIfExists(id, identity.Edit, c); err != nil || !may {
		return snapshot.Entry{}, 0, err
	}
	entries, err := snapshot.List(s.cfg.VersionsDir(), id) // oldest first
	if err != nil {
		return snapshot.Entry{}, 0, err
	}
	i := slices.IndexFunc(entries, func(e snapshot.Entry) bool { return e.Name == name })
	if i < 0 {
		return snapshot.Entry{}, 0, nil
	}
	return entries[i], i + 1, nil
}

// historyPage gathers the page's data under the canvas lock. ok is false when
// there is nothing this caller may see.
func (s *Server) historyPage(r *http.Request, id, name string) (data historyData, ok bool, err error) {
	defer s.lockCanvas(id)()
	c := claimsFrom(r.Context())
	entry, n, err := s.savedVersion(id, name, c)
	if err != nil || n == 0 {
		return data, false, err
	}
	info, err := canvas.GetStrict(s.canvasesDir, s.metaDir, id)
	if err != nil {
		return data, false, err
	}
	version, err := s.canvasVersion(id)
	if err != nil {
		return data, false, err
	}

	label, by := entry.Label, ""
	if entry.Automatic() {
		rev, err := readRevision(entry)
		if err != nil {
			return data, false, err
		}
		if rev != nil {
			label, by = versionLabels[rev.Operation], rev.Actor.Author
			if rev.Actor.Agent != "" {
				by += " (" + rev.Actor.Agent + ")"
			}
		}
	}
	number := fmt.Sprintf("Version %d", n)
	if label != "" {
		number += " — " + label
	}

	g := frameGrant{canvasID: id, snapshot: name, claims: c, sessionID: sessionIDFrom(r.Context())}
	tok := deviceFrom(r.Context())
	if tok != nil {
		g.userTokenID = tok.ID
	}
	g.agent = s.agentActorOf(r, c, tok)
	frameTok, err := s.mintFrame(g, info.Owner)
	if err != nil {
		return data, false, err
	}

	title := info.Title
	if title == "" {
		title = id
	}
	base := "/c/" + id + "/"
	return historyData{
		ID: id, Title: title,
		FaviconURL: base + "favicon.ico",
		CanvasURL:  base,
		FrameURL:   canvasFrameRoot(id, frameTok),
		Sandbox:    historySandboxPolicy,
		Label:      number,
		By:         by,
		SavedAt:    entry.Timestamp.UTC().Format(time.RFC3339),
		SavedAgo:   relativeAge(time.Since(entry.Timestamp)),
		RestoreURL: "/api/canvases/" + id + "/snapshots/" + name + "/revert",
		Version:    version,
		frameToken: frameTok,
	}, true, nil
}

// serveHistoryFrame serves one path of a saved version to its frame. The gate
// has just checked the token, and that its holder may still edit the canvas.
func (s *Server) serveHistoryFrame(w http.ResponseWriter, r *http.Request, name string) {
	id := r.PathValue("id")
	w.Header().Set("Content-Security-Policy", framedCSP(r, historySandboxPolicy))
	w.Header().Set("Access-Control-Allow-Origin", "*")
	entry, err := snapshot.Resolve(s.cfg.VersionsDir(), id, name)
	if err != nil {
		http.NotFound(w, r) // dropped from the history since the page opened
		return
	}
	s.serveFiles(w, r, id, entry.Dir, serveHistory)
}
