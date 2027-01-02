package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/canvasuploads"
	"github.com/jedwards1230/scrim/internal/identity"
)

// Reserved uploads may be larger than other hub requests. The shell leaves
// extra time for scanning after this deadline on receiving the body.
const canvasUploadTimeout = 2 * time.Minute

// uploadAppStore is the provider capability that keeps attachments inside the
// canvas's data lifecycle and serializes access with purge and trash restore.
type uploadAppStore interface {
	App(id string, fn func(dir string) error) error
}

type uploadInventoryStore interface {
	LockUploadInventory() func()
}

func (s *Server) registerCanvasUploads(mux *http.ServeMux) {
	if s.HubMode() != HubModeAccounts {
		return
	}
	s.canvasUploadsOnce.Do(func() {
		lockMoves := func() func() {
			var unlockTrash, unlockData func()
			if trash := s.trash; trash != nil {
				trash.mu.Lock()
				unlockTrash = trash.mu.Unlock
			}
			if store, ok := s.canvasData.(uploadInventoryStore); ok {
				unlockData = store.LockUploadInventory()
			}
			return func() {
				if unlockData != nil {
					unlockData()
				}
				if unlockTrash != nil {
					unlockTrash()
				}
			}
		}
		trashDir := ""
		if s.trash != nil {
			trashDir = s.trash.dir
		}
		s.canvasUploads = canvasuploads.New(canvasdata.RootDir(s.metaDir), trashDir, lockMoves)
	})
	const base = "/api/canvases/{id}/uploads"
	mux.HandleFunc("GET "+base, s.handleListCanvasUploads)
	mux.HandleFunc("POST "+base, s.handlePostCanvasUpload)
	mux.HandleFunc("PUT "+base+"/policy", s.handleCanvasUploadPolicy)
	mux.HandleFunc("GET "+base+"/{upload}", s.handleDownloadCanvasUpload)
	mux.HandleFunc("DELETE "+base+"/{upload}", s.handleDeleteCanvasUpload)
}

type publicCanvasUpload struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	Type      string `json:"type"`
	CanDelete bool   `json:"can_delete"`
}

func canvasUploadView(f canvasuploads.File, canDelete bool) publicCanvasUpload {
	return publicCanvasUpload{ID: f.ID, Name: f.Name, Size: f.Size, Type: f.Type, CanDelete: canDelete}
}

type canvasUploadList struct {
	Files        []publicCanvasUpload `json:"files"`
	CanUpload    bool                 `json:"can_upload"`
	CanManage    bool                 `json:"can_manage"` // owner-only policy, not per-file removal
	Contributors bool                 `json:"contributors"`
	ScannerReady bool                 `json:"scanner_ready"`
}

func (s *Server) withCanvasUploads(r *http.Request, id string, action identity.Action, fn func(string, identity.Claims) error) error {
	store, ok := s.canvasData.(uploadAppStore)
	if !ok {
		return canvasuploads.ErrUnavailable
	}
	// Canvas permissions/ownership and data lifecycle both serialize here. In
	// particular never hold either lock while reading the body or executing its
	// scanner, and recheck the current credential inside App before publishing.
	defer s.lockCanvas(id)()
	return store.App(id, func(dir string) error {
		c, err := s.canvasAppAccess(r, id, action)
		if err != nil {
			return err
		}
		return fn(dir, c)
	})
}

func (s *Server) uploadMay(r *http.Request, id string, action identity.Action) (bool, error) {
	_, err := s.canvasAppAccess(r, id, action)
	if errors.Is(err, errStorageForbidden) || errors.Is(err, errCanvasAppDisabled) {
		return false, nil
	}
	return err == nil, err
}

func (s *Server) uploadWriter(r *http.Request, id, dir string) error {
	edit, err := s.uploadMay(r, id, identity.Edit)
	if err != nil || edit {
		return err
	}
	if _, err := s.canvasAppAccess(r, id, identity.Contribute); err != nil {
		return err
	}
	p, err := canvasuploads.ReadPolicy(dir)
	if err != nil {
		return err
	}
	if !p.Contributors {
		return errStorageForbidden
	}
	return nil
}

func (s *Server) handleListCanvasUploads(w http.ResponseWriter, r *http.Request) {
	id, ok := s.canvasAppPrelude(w, r)
	if !ok {
		return
	}
	out := canvasUploadList{ScannerReady: s.canvasUploads.ScannerReady()}
	err := s.withCanvasUploads(r, id, identity.ReadComments, func(dir string, c identity.Claims) error {
		p, err := canvasuploads.ReadPolicy(dir)
		if err != nil {
			return err
		}
		out.Contributors = p.Contributors
		edit, contribute := false, false
		if sessionIDFrom(r.Context()) == "" || !s.blocks(id) {
			out.CanManage, err = s.uploadMay(r, id, identity.WriteShared)
			if err != nil {
				return err
			}
			edit, err = s.uploadMay(r, id, identity.Edit)
			if err != nil {
				return err
			}
			if !edit {
				contribute, err = s.uploadMay(r, id, identity.Contribute)
				if err != nil {
					return err
				}
			}
		}
		out.CanUpload = s.canvasUploads.Enabled() && (edit || contribute && p.Contributors)
		files, err := canvasuploads.List(dir)
		if err != nil {
			return err
		}
		out.Files = make([]publicCanvasUpload, 0, len(files))
		for _, f := range files {
			out.Files = append(out.Files, canvasUploadView(f, edit || contribute && ownUpload(c, f)))
		}
		return nil
	})
	if err != nil {
		s.canvasUploadFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePostCanvasUpload(w http.ResponseWriter, r *http.Request) {
	id, ok := s.canvasAppPrelude(w, r)
	if !ok {
		return
	}
	name := r.URL.Query().Get("name")
	typ, err := canvasuploads.NameType(name, r.Header.Get("Content-Type"))
	if err != nil {
		s.canvasUploadFailure(w, err)
		return
	}
	limit := r.ContentLength
	if limit < 0 {
		limit = canvasuploads.MaxFileBytes
	}
	if limit == 0 || limit > canvasuploads.MaxFileBytes {
		s.canvasUploadFailure(w, canvasuploads.ErrSize)
		return
	}
	var dirToken *os.File
	var before os.FileInfo
	var principal identity.Claims
	err = s.withCanvasUploads(r, id, identity.ReadComments, func(dir string, c identity.Claims) error {
		if err := s.uploadWriter(r, id, dir); err != nil {
			return err
		}
		if !s.canvasUploads.Enabled() {
			return canvasuploads.ErrUnavailable
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		principal = c
		// Keep the directory inode from being recycled during the scan.
		dirToken, err = os.Open(dir) //nolint:gosec // private provider directory for a validated canvas id
		if err != nil {
			return err
		}
		before, err = dirToken.Stat()
		return err
	})
	if dirToken != nil {
		defer func() { _ = dirToken.Close() }()
	}
	if err != nil {
		s.canvasUploadFailure(w, err)
		return
	}
	actor := principal.Account
	if principal.Admin {
		actor = "" // admin is its own principal, separate from every account
	}
	stage, err := s.canvasUploads.Reserve(id, actor, limit)
	if err != nil {
		s.canvasUploadFailure(w, err)
		return
	}
	defer stage.Close()
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(canvasUploadTimeout))
	body := &uploadReader{r: http.MaxBytesReader(w, r.Body, limit)}
	if err := stage.Scan(r.Context(), body, name, typ, actor); err != nil {
		var large *http.MaxBytesError
		if body.failed && !errors.As(err, &large) {
			storageError(w, http.StatusRequestTimeout, "upload_interrupted", "upload was interrupted; nothing was saved")
		} else {
			s.canvasUploadFailure(w, err)
		}
		return
	}
	var file canvasuploads.File
	err = s.withCanvasUploads(r, id, identity.ReadComments, func(dir string, current identity.Claims) error {
		if err := r.Context().Err(); err != nil {
			return err
		}
		if current.Account != principal.Account || current.Admin != principal.Admin {
			return errStorageForbidden
		}
		if err := s.uploadWriter(r, id, dir); err != nil {
			return err
		}
		// A deleted/recreated, transferred, or overwritten canvas may have the
		// same ID and even the same editor. Never put the old upload in its data.
		now, err := os.Stat(dir)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !os.SameFile(before, now) {
			return errCanvasUploadChanged
		}
		if err != nil {
			return err
		}
		file, err = stage.Publish(r.Context(), dir)
		return err
	})
	if err != nil {
		s.canvasUploadFailure(w, err)
		return
	}
	s.hub.notifyCanvasData(id, true)
	writeJSON(w, http.StatusCreated, canvasUploadView(file, true))
}

func (s *Server) handleCanvasUploadPolicy(w http.ResponseWriter, r *http.Request) {
	id, ok := s.canvasAppPrelude(w, r)
	if !ok {
		return
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	d.DisallowUnknownFields()
	var in struct {
		Contributors *bool `json:"contributors"`
	}
	err := d.Decode(&in)
	valid := false
	if err == nil {
		err = d.Decode(&struct{}{})
		valid = errors.Is(err, io.EOF) && in.Contributors != nil
	}
	if !valid {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			storageError(w, http.StatusRequestEntityTooLarge, "body_too_large", "upload policy request is too large")
		} else {
			storageError(w, http.StatusBadRequest, "invalid_policy", "expected only a contributors boolean")
		}
		return
	}
	policy := canvasuploads.Policy{Contributors: *in.Contributors}
	changed := false
	err = s.withCanvasUploads(r, id, identity.WriteShared, func(dir string, _ identity.Claims) error {
		p, err := canvasuploads.ReadPolicy(dir)
		if err != nil || p == policy {
			return err
		}
		changed = true
		return canvasuploads.WritePolicy(dir, policy)
	})
	if err != nil {
		s.canvasUploadFailure(w, err)
		return
	}
	if changed {
		s.hub.notifyCanvasData(id, true)
	}
	writeJSON(w, http.StatusOK, policy)
}

func (s *Server) handleDownloadCanvasUpload(w http.ResponseWriter, r *http.Request) {
	id, ok := s.canvasAppPrelude(w, r)
	if !ok {
		return
	}
	var file canvasuploads.File
	var body *os.File
	details := r.URL.Query().Get("details") == "1"
	err := s.withCanvasUploads(r, id, identity.ReadComments, func(dir string, _ identity.Claims) error {
		var err error
		file, err = canvasuploads.Lookup(dir, r.PathValue("upload"))
		if err != nil || details {
			return err
		}
		body, err = canvasuploads.Open(dir, file)
		return err
	})
	if err != nil {
		s.canvasUploadFailure(w, err)
		return
	}
	if details {
		writeJSON(w, http.StatusOK, struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		}{file.Name, file.Size})
		return
	}
	defer func() { _ = body.Close() }()
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": file.Name}))
	w.Header().Set("Content-Type", file.Type)
	w.Header().Set("Content-Length", strconv.FormatInt(file.Size, 10))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, body)
	}
}

func ownUpload(c identity.Claims, f canvasuploads.File) bool {
	return c.Account != "" && f.Owner == c.Account
}

func (s *Server) handleDeleteCanvasUpload(w http.ResponseWriter, r *http.Request) {
	id, ok := s.canvasAppPrelude(w, r)
	if !ok {
		return
	}
	err := s.withCanvasUploads(r, id, identity.ReadComments, func(dir string, c identity.Claims) error {
		edit, err := s.uploadMay(r, id, identity.Edit)
		if err != nil {
			return err
		}
		if !edit {
			if _, err := s.canvasAppAccess(r, id, identity.Contribute); err != nil {
				return err
			}
		}
		f, err := canvasuploads.Lookup(dir, r.PathValue("upload"))
		if err != nil {
			return err
		}
		if !edit && !ownUpload(c, f) {
			return errStorageForbidden
		}
		return s.canvasUploads.Delete(dir, f)
	})
	if err != nil {
		s.canvasUploadFailure(w, err)
		return
	}
	s.hub.notifyCanvasData(id, true)
	w.WriteHeader(http.StatusNoContent)
}

var errCanvasUploadChanged = errors.New("canvas changed while uploading; nothing was saved")

func (s *Server) canvasUploadFailure(w http.ResponseWriter, err error) {
	var large *http.MaxBytesError
	switch {
	case errors.Is(err, canvasuploads.ErrName):
		storageError(w, http.StatusBadRequest, "invalid_name", err.Error())
	case errors.Is(err, canvasuploads.ErrSize), errors.As(err, &large):
		storageError(w, http.StatusRequestEntityTooLarge, "file_too_large", canvasuploads.ErrSize.Error())
	case errors.Is(err, canvasuploads.ErrType):
		storageError(w, http.StatusUnsupportedMediaType, "unsupported_media", err.Error())
	case errors.Is(err, canvasuploads.ErrMalware):
		storageError(w, http.StatusUnprocessableEntity, "scan_rejected", err.Error())
	case errors.Is(err, canvasuploads.ErrUnavailable):
		storageError(w, http.StatusServiceUnavailable, "uploads_unavailable", err.Error())
	case errors.Is(err, canvasuploads.ErrBusy):
		w.Header().Set("Retry-After", "1")
		storageError(w, http.StatusTooManyRequests, "rate_limited", err.Error())
	case errors.Is(err, canvasuploads.ErrCanvasQuota), errors.Is(err, canvasuploads.ErrHubQuota), errors.Is(err, canvasuploads.ErrDisk):
		storageError(w, http.StatusInsufficientStorage, "quota_exceeded", err.Error())
	case errors.Is(err, errCanvasUploadChanged):
		storageError(w, http.StatusConflict, "canvas_changed", err.Error())
	case errors.Is(err, fs.ErrNotExist):
		storageError(w, http.StatusNotFound, "upload_not_found", "upload not found")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		storageError(w, http.StatusRequestTimeout, "upload_interrupted", "upload was interrupted; nothing was saved")
	default:
		s.canvasAppFailure(w, err)
	}
}
