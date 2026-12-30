package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/snapshot"
)

// Page authors: whose code may read tools as whom. A page gets a viewer's data
// only if everyone whose code may be in it is that viewer or somebody the
// operator listed: everyone who can change the canvas now, and everyone who wrote
// what it holds. The hub decides it (pageToolsFor), whatever the browser does.

// writers are the accounts whose code may be in some files, sorted. nil is that
// it can't be told, which nobody can trust.
type writers []string

// with adds the account that changes the files. "" is a credential that is no
// person's: the admin token, which says nothing about who held it.
func (w writers) with(subject string) writers {
	if w == nil || subject == "" {
		return nil
	}
	w = append(slices.Clone(w), subject)
	slices.Sort(w)
	return slices.Compact(w)
}

// writersFile is who wrote a canvas's files, or a snapshot's.
type writersFile struct {
	// Version is the content version this is about, and empty for a snapshot,
	// which never changes. Every change through the hub gives a canvas a new
	// version before its files, so a record that wasn't brought along with a
	// change (the hub stopped, or an older scrim made it) is about another one,
	// and so is one that a deleted canvas left under the ID.
	Version string   `json:"version,omitempty"`
	Writers []string `json:"writers"`
}

func (s *Server) writersPath(id string) string {
	return filepath.Join(s.metaDir, "content-writers", id)
}

// snapshotWritersPath is beside the snapshot, and goes with the canvas's history.
func snapshotWritersPath(e snapshot.Entry) string { return e.Dir + ".writers" }

func readWriters(path, version string) writers {
	data, err := os.ReadFile(path) //nolint:gosec // a fixed place under the hub's own directories, for a validated canvas id
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var file writersFile
	if err == nil {
		err = json.Unmarshal(data, &file)
	}
	if err != nil {
		logging.Error(logging.CategoryConfig, fmt.Errorf("reading who wrote a canvas: %w", fsCause(err)))
		return nil
	}
	if file.Version != version || len(file.Writers) == 0 || slices.Contains(file.Writers, "") {
		return nil
	}
	return file.Writers
}

// saveWriters writes the record, unless there is nothing to tell. Without one, the
// writers are unknown, so failing to write it takes nothing back.
func saveWriters(path, version string, w writers) {
	if w == nil {
		return
	}
	data, err := json.Marshal(writersFile{Version: version, Writers: w})
	if err == nil {
		err = writePrivateMetadata(path, data)
	}
	if err != nil {
		logging.Error(logging.CategoryConfig, fmt.Errorf("recording who wrote a canvas: %w", fsCause(err)))
	}
}

// writersOf is who wrote canvas id as it is now. The caller holds its lock.
func (s *Server) writersOf(id string) writers {
	version, err := s.canvasVersion(id)
	if err != nil {
		return nil
	}
	return readWriters(s.writersPath(id), version)
}

// writersAfter is who wrote canvas id once subject's change to it is made. A push
// or a post replaces every file, so nobody else's is left. A copy and a revert
// bring in files from elsewhere: their handlers say whose (canvasChange.brings).
func writersAfter(operation string, before writers, subject string) writers {
	switch operation {
	case "push", "post":
		return writers{}.with(subject)
	case "file.write", "file.edit", editorSave:
		return before.with(subject)
	}
	return nil
}

// brings says that a change's files are from elsewhere, written by from.
func (c *canvasChange) brings(from writers) { c.writers = from.with(c.writer) }

// parsePageAuthors checks the operator's list. An entry is one address, matched
// like every other the hub is given: with the account that signed in with it,
// verified. The error counts entries rather than quoting them.
func parsePageAuthors(entries []string, tools bool) ([]string, error) {
	var out []string
	for i, entry := range entries {
		addr, err := mail.ParseAddress(entry)
		email := account.NormalizeEmail(entry)
		switch {
		case err != nil || !strings.EqualFold(addr.Address, email) || strings.Contains(email, "*"):
			return nil, fmt.Errorf("hub: trusted page author %d is not one person's email address", i+1)
		case slices.Contains(out, email):
			return nil, fmt.Errorf("hub: trusted page author %d is listed twice", i+1)
		}
		out = append(out, email)
	}
	if len(out) > 0 && !tools {
		return nil, errors.New("hub: trusted page authors are set, but there is no list of tool servers")
	}
	return out, nil
}

// pageAuthor is the account that the operator's entry email names, or "": nobody
// signed in with it verified yet, or the account is disabled.
func (s *Server) pageAuthor(email string) string {
	rec, ok, err := s.accounts.ResolveEmail(email)
	if err != nil || !ok || rec.Disabled {
		return ""
	}
	return rec.Subject
}

// checkPageAuthors logs the entries that name nobody now. That is no error: an
// operator may list someone who is yet to sign in.
func (s *Server) checkPageAuthors() {
	for i, email := range s.hubCfg.pageAuthors {
		if s.pageAuthor(email) == "" {
			logging.Error(logging.CategoryConfig, fmt.Errorf(
				"trusted page author %d names no enabled account, so nobody is trusted for it: they have to sign in once, with the identity provider reporting the address verified", i+1))
		}
	}
}

// accountOf is the account that r names, decided as access is (Claims.Is), or "".
func (s *Server) accountOf(r canvas.Ref) string {
	if isAdminOwner(r.Address) {
		return ""
	}
	if r.Subject != "" {
		return r.Subject
	}
	rec, ok, err := s.accounts.ResolveEmail(r.Address)
	if err != nil || !ok {
		return ""
	}
	return rec.Subject
}

// pageDistrust is why a page may hold code from somebody a viewer has no reason
// to trust. Only the canvas's owner is told more than that it is so.
type pageDistrust struct {
	// CanEdit names the grants to edit that are for others than the trusted.
	CanEdit []string `json:"can_edit,omitempty"`
	// Written is set when others wrote part of the page, or that can't be told.
	Written bool `json:"written_by_others,omitempty"`
}

// distrustOf is why canvas id's page may not read tools as subject, or nil if it
// may. The caller holds the canvas's lock.
//
// A grant to a group or to everyone is to people the hub can't list, and one to
// an address nobody signed in with is to whoever does. The admin token isn't
// counted among those who can edit: it can on every canvas, like whoever has the
// hub's disk. What it wrote is counted (writers.with), and so is what it owns.
func (s *Server) distrustOf(id, subject string, owner canvas.Ref, grants []canvas.Grant) *pageDistrust {
	trusted := map[string]bool{subject: true}
	for _, email := range s.hubCfg.pageAuthors {
		trusted[s.pageAuthor(email)] = true
	}
	delete(trusted, "")

	var why pageDistrust
	ownerTrusted := trusted[s.accountOf(owner)]
	for _, g := range grants {
		if g.EffectiveRole() != canvas.RoleEditor {
			continue
		}
		if g.Kind == canvas.GrantUser && trusted[s.accountOf(canvas.Ref{Subject: g.TargetSubject, Address: g.Target})] {
			continue
		}
		label := g.Target
		if g.Kind == canvas.GrantGroup {
			label = "the group " + g.Target
		} else if g.Kind != canvas.GrantUser {
			label = "everyone who is signed in"
		}
		why.CanEdit = append(why.CanEdit, label)
	}
	wrote := s.writersOf(id)
	why.Written = wrote == nil || slices.ContainsFunc(wrote, func(w string) bool { return !trusted[w] })
	if ownerTrusted && len(why.CanEdit) == 0 && !why.Written {
		return nil
	}
	return &why
}

// reconcileAllPageTools is reconcilePageTools for every canvas somebody allowed:
// at the start, since the operator may have taken somebody off the list, and when
// an account is disabled.
func (s *Server) reconcileAllPageTools() {
	if s.tools == nil || s.pageTools.Err() != nil || s.accounts.Err() != nil {
		return // nobody can call anything then
	}
	for _, id := range s.pageTools.canvases() {
		func() {
			defer s.lockCanvas(id)()
			s.reconcilePageTools(id)
		}()
	}
}

// mayReadTools reports whether canvas id's page may still read tools as c: they
// can view it, and have to trust nobody but themselves and the operator's list.
func (s *Server) mayReadTools(id string, c identity.Claims, owner canvas.Ref, grants []canvas.Grant) bool {
	return c.Can(identity.View, owner, grants) && s.distrustOf(id, c.Account, owner, grants) == nil
}

// recordCreator records who made canvas id, which holds nothing yet. The caller
// holds its lock.
func (s *Server) recordCreator(id, subject string) {
	version, err := s.canvasVersion(id)
	if err != nil {
		logging.Error(logging.CategoryConfig, fmt.Errorf("recording who made a canvas: %w", fsCause(err)))
		return // nobody knows who wrote it then, so its page reads nothing
	}
	saveWriters(s.writersPath(id), version, writers{}.with(subject))
}
