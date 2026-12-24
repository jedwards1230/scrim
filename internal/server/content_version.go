package server

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
)

// The validator belongs to the live canvas, not a file, snapshot or copy of
// its metadata. A fresh random value also distinguishes two incarnations of
// the same id, even when the files are identical. Callers hold the canvas lock
// and have validated the id.
func (s *Server) canvasVersionPath(id string) string {
	return filepath.Join(s.metaDir, "content-versions", id)
}

// canvasVersion returns the unquoted token. Canvases predating validators
// acquire one on first use, under the same lock as a write.
func (s *Server) canvasVersion(id string) (string, error) {
	b, err := os.ReadFile(s.canvasVersionPath(id)) //nolint:gosec // validated canvas id under the hub's metadata directory
	if errors.Is(err, os.ErrNotExist) {
		return s.newCanvasVersion(id)
	}
	if err != nil {
		return "", err
	}
	// Never emit untrusted file contents as a response header.
	version := string(b)
	if len(version) < 26 || strings.Trim(version, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" {
		return "", errors.New("invalid canvas version")
	}
	return version, nil
}

func (s *Server) newCanvasVersion(id string) (string, error) {
	version := rand.Text()
	return version, s.storeCanvasVersion(id, version)
}

func (s *Server) storeCanvasVersion(id, version string) error {
	return writePrivateMetadata(s.canvasVersionPath(id), []byte(version))
}

// writePrivateMetadata publishes a complete owner-only metadata file. The
// caller holds the canvas lock across the read, decision and replacement.
func writePrivateMetadata(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".metadata-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	// Best effort, as in canvasdata: not all platforms can sync a directory.
	if d, err := os.Open(dir); err == nil { //nolint:gosec // fixed directory within the hub's metadata directory
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func (s *Server) removeCanvasVersion(id string) error {
	err := os.Remove(s.canvasVersionPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func setVersionHeader(w http.ResponseWriter, version string) {
	w.Header().Set("ETag", `"`+version+`"`)
}

func versionFailed(w http.ResponseWriter, err error) {
	logging.Error(logging.CategoryHTTP, fmt.Errorf("canvas version: %w", fsCause(err)))
	writeJSONError(w, http.StatusInternalServerError, "accessing canvas version failed")
}

func (s *Server) setCanvasETag(w http.ResponseWriter, id string) bool {
	version, err := s.canvasVersion(id)
	if err != nil {
		versionFailed(w, err)
		return false
	}
	setVersionHeader(w, version)
	return true
}

// advanceCanvasVersion starts a new incarnation, ignoring any version left
// behind under the id by an interrupted delete.
func (s *Server) advanceCanvasVersion(w http.ResponseWriter, id string) bool {
	version, ok := s.beginCanvasChange(w, id)
	if ok {
		setVersionHeader(w, version)
	}
	return ok
}

// The explicit grant, not the caller's own role, opts a canvas into guarded
// writes. Count pending grants too: eligibility can change without a grant
// write. Owners and recovery credentials must not race a collaborator either.
func hasEditorGrant(grants []canvas.Grant) bool {
	for _, g := range grants {
		if g.EffectiveRole() == canvas.RoleEditor {
			return true
		}
	}
	return false
}

// checkCanvasVersion runs after reauthorization and before any side effects,
// including prerevert/precopy snapshots. For a copy id is the DESTINATION.
// A conditional push or copy must not recreate a deleted canvas.
func (s *Server) checkCanvasVersion(w http.ResponseWriter, r *http.Request, id string, exists bool) (string, bool) {
	match := r.Header.Values("If-Match")
	if len(match) == 0 {
		// Grants can survive a missing directory. Check even a proposed
		// creation before a push or copy can restore or replace anything.
		_, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
		if err != nil {
			// A damaged record cannot prove the canvas is solo. An admin
			// can still recover files with the version they actually read.
			writeJSONError(w, http.StatusInternalServerError, "cannot read canvas grants; admin file or snapshot recovery requires If-Match from the reviewed files")
			return "", false
		}
		if hasEditorGrant(grants) {
			w.Header().Set("Cache-Control", "no-store")
			msg := "canvas has Editor access: review the destination files and send the ETag you read in If-Match"
			if !exists {
				msg = "canvas has Editor access but no live files: the owner must recover it with create before reviewing and sending If-Match"
			}
			writeJSONError(w, http.StatusPreconditionRequired, msg)
			return "", false
		}
	}
	var current string
	if exists {
		var err error
		current, err = s.canvasVersion(id)
		if err != nil {
			versionFailed(w, err)
			return "", false
		}
	}
	if len(match) == 0 || (exists && len(match) == 1 && match[0] == `"`+current+`"`) {
		return current, true
	}
	path := r.PathValue("path")
	if path == "" {
		path = id
	}
	msg := "canvas version changed; re-read and reconcile the destination before submitting a new change"
	if exists {
		setVersionHeader(w, current)
	} else {
		msg = "canvas no longer exists; check the canvas id before retrying"
	}
	writeJSON(w, http.StatusConflict, map[string]string{"error": msg, "version": current, "path": path})
	return "", false
}

// beginCanvasChange durably invalidates the old token BEFORE publishing new
// bytes. Even a crash between the two cannot leave changed content matching
// an old If-Match. Only advertise the returned version once the write lands.
func (s *Server) beginCanvasChange(w http.ResponseWriter, id string) (string, bool) {
	next, err := s.newCanvasVersion(id)
	if err != nil {
		versionFailed(w, err)
		return "", false
	}
	return next, true
}

// Restore only when no changed content was published. If even this fails,
// readers see unchanged files under a fresh version, never the reverse.
func (s *Server) restoreCanvasVersion(id, previous string) {
	var err error
	if previous == "" {
		err = s.removeCanvasVersion(id)
	} else {
		err = s.storeCanvasVersion(id, previous)
	}
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("restoring canvas version: %w", fsCause(err)))
	}
}

// lockContentRead repeats the gate's visibility check after waiting for any
// writer (including a transfer or grant revocation). The caller validates id.
func (s *Server) lockContentRead(w http.ResponseWriter, r *http.Request, id string) (func(), bool) {
	unlock := s.lockCanvas(id)
	c := claimsFrom(r.Context())
	if s.visibilityEnforced() && !c.Admin {
		owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
		if err != nil || !identity.CanView(ownerOrAdmin(owner), grants, c, linkSecretFrom(r)) {
			unlock()
			s.denyRead(w, r, c)
			return nil, false
		}
	}
	return unlock, true
}
