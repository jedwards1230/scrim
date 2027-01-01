package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/identity"
)

const collectionsCapability = "collections.shared"

var errCanvasAppDisabled = errors.New("canvas app data is disabled")

type canvasCollections interface {
	ConfigureCollection(id, collection string, contributors bool, authorize func() error) error
	ListRecords(id, collection, prefix, after string, limit int) (canvasdata.RecordPage, error)
	GetRecord(id, collection, key string) (canvasdata.Record, bool, error)
	SetRecord(id, collection, key string, value []byte, opts canvasdata.WriteOptions, authorize func() (canvasdata.RecordAccess, error)) (string, error)
	DeleteRecord(id, collection, key string, opts canvasdata.WriteOptions, authorize func() (canvasdata.RecordAccess, error)) (bool, error)
}

func (s *Server) registerCanvasCollections(mux *http.ServeMux) {
	const path = "/api/canvases/{id}/collections/{collection}"
	mux.HandleFunc("GET "+path, s.handleListRecords)
	mux.HandleFunc("PUT "+path, s.handleConfigureCollection)
	mux.HandleFunc("GET "+path+"/{key}", s.handleGetRecord)
	mux.HandleFunc("PUT "+path+"/{key}", s.handlePutRecord)
	mux.HandleFunc("DELETE "+path+"/{key}", s.handleDeleteRecord)
}

// The hub gate has already admitted the credential, including the same-origin
// check for browser writes. These exact paths authorize their own mutations.
func isCanvasAppWrite(method, path string) bool {
	path, ok := strings.CutPrefix(path, "/api/canvases/")
	if !ok {
		return false
	}
	id, path, ok := strings.Cut(path, "/")
	if !ok || canvas.ValidateID(id) != nil {
		return false
	}
	if path == "uploads" {
		return method == http.MethodPost
	}
	if path == "uploads/policy" && method == http.MethodPut {
		return true
	}
	if upload, found := strings.CutPrefix(path, "uploads/"); found {
		return method == http.MethodDelete && upload != "" && !strings.Contains(upload, "/")
	}
	name, ok := strings.CutPrefix(path, "collections/")
	if !ok {
		return false
	}
	collection, key, record := strings.Cut(name, "/")
	return collection != "" && (!record || key != "" && !strings.Contains(key, "/")) &&
		(method == http.MethodPut || record && method == http.MethodDelete)
}

// canvasAppMember rechecks the current credential and membership. A read-only
// sharing link never grants access to named records or attachments. Call it
// again under the relevant data lock before committing, publishing or serving.
func (s *Server) canvasAppMember(r *http.Request, id string) (identity.Claims, canvas.Ref, []canvas.Grant, error) {
	var no identity.Claims
	if s.HubMode() != HubModeAccounts || !canvas.Exists(s.canvasesDir, id) {
		return no, canvas.Ref{}, nil, errStorageCanvasGone
	}
	c, live := s.credentialLive(s.requestGrant(r, id, ""))
	if !live || c.Account == "" && !c.Admin {
		return no, canvas.Ref{}, nil, errStorageCanvasGone
	}
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		return no, canvas.Ref{}, nil, err
	}
	owner = ownerOrAdmin(owner)
	if !c.Can(identity.ReadComments, owner, grants) {
		return no, canvas.Ref{}, nil, errStorageCanvasGone
	}
	return c, owner, grants, nil
}

func (s *Server) canvasAppAccess(r *http.Request, id string, action identity.Action) (identity.Claims, error) {
	c, owner, grants, err := s.canvasAppMember(r, id)
	if err != nil {
		return c, err
	}
	if !c.Can(action, owner, grants) || s.canvasAppBrowserWriteBlocked(r, id) {
		return c, errStorageForbidden
	}
	return c, nil
}

func (s *Server) canvasAppBrowserWriteBlocked(r *http.Request, id string) bool {
	return r.Method != http.MethodGet && r.Method != http.MethodHead && sessionIDFrom(r.Context()) != "" && s.blocks(id)
}

func (s *Server) canvasAppPrelude(w http.ResponseWriter, r *http.Request) (string, bool) {
	storageHeaders(w)
	id := r.PathValue("id")
	if canvas.ValidateID(id) != nil {
		storageError(w, http.StatusBadRequest, "invalid_id", "invalid canvas id")
		return "", false
	}
	if _, err := s.canvasAppAccess(r, id, identity.ReadComments); err != nil {
		s.canvasAppFailure(w, err)
		return "", false
	}
	return id, s.storageRateAllowed(w, r, id, false)
}

func (s *Server) canvasAppFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errStorageForbidden), errors.Is(err, canvasdata.ErrRecordForbidden):
		storageError(w, http.StatusForbidden, "forbidden", "you may not make this change to the canvas's data")
	case errors.Is(err, errCanvasAppDisabled):
		storageError(w, http.StatusForbidden, "capability_disabled", "this canvas data capability is disabled")
	case errors.Is(err, canvasdata.ErrCollectionNotFound):
		storageError(w, http.StatusNotFound, "collection_not_found", "collection not found")
	default:
		s.storageFailure(w, err)
	}
}

func (s *Server) collectionPrelude(w http.ResponseWriter, r *http.Request) (id, name string, store canvasCollections, ok bool) {
	id, ok = s.canvasAppPrelude(w, r)
	if !ok {
		return id, "", nil, false
	}
	if !s.enabled(id, canvas.SharedStorage) {
		s.canvasAppFailure(w, errCanvasAppDisabled)
		return id, "", nil, false
	}
	name = r.PathValue("collection")
	if err := canvasdata.ValidateKey(name); err != nil {
		s.canvasAppFailure(w, err)
		return id, name, nil, false
	}
	store, ok = s.canvasData.(canvasCollections)
	if !ok {
		storageError(w, http.StatusServiceUnavailable, "storage_unavailable", "the storage provider does not support collections")
	}
	return id, name, store, ok
}

func (s *Server) handleListRecords(w http.ResponseWriter, r *http.Request) {
	id, name, store, ok := s.collectionPrelude(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	prefix, after := q.Get("prefix"), q.Get("after")
	if prefix != "" && canvasdata.ValidateKey(prefix) != nil {
		storageError(w, http.StatusBadRequest, "invalid_key", "invalid record key prefix")
		return
	}
	if after != "" && canvasdata.ValidateKey(after) != nil {
		storageError(w, http.StatusBadRequest, "invalid_cursor", "invalid collection cursor")
		return
	}
	limit := 50
	if q.Has("limit") {
		var err error
		limit, err = strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > 100 {
			storageError(w, http.StatusBadRequest, "invalid_limit", "choose a page size from 1 to 100")
			return
		}
	}
	unlock := s.lockCanvas(id)
	if _, err := s.canvasAppAccess(r, id, identity.ReadComments); err != nil {
		unlock()
		s.canvasAppFailure(w, err)
		return
	}
	page, err := store.ListRecords(id, name, prefix, after, limit)
	unlock() // A client reading the response must not hold up writes or revocation.
	if err != nil {
		s.canvasAppFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleGetRecord(w http.ResponseWriter, r *http.Request) {
	id, name, store, ok := s.collectionPrelude(w, r)
	if !ok {
		return
	}
	unlock := s.lockCanvas(id)
	if _, err := s.canvasAppAccess(r, id, identity.ReadComments); err != nil {
		unlock()
		s.canvasAppFailure(w, err)
		return
	}
	rec, found, err := store.GetRecord(id, name, r.PathValue("key"))
	unlock()
	if err != nil {
		s.canvasAppFailure(w, err)
		return
	}
	if !found {
		storageError(w, http.StatusNotFound, "key_not_found", "record not found")
		return
	}
	setVersionHeader(w, rec.Version)
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleConfigureCollection(w http.ResponseWriter, r *http.Request) {
	id, name, store, ok := s.collectionPrelude(w, r)
	if !ok {
		return
	}
	if _, err := s.canvasAppAccess(r, id, identity.WriteShared); err != nil {
		s.canvasAppFailure(w, err)
		return
	}
	var config struct {
		Contributors *bool `json:"contributors"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	d.DisallowUnknownFields()
	if d.Decode(&config) != nil || config.Contributors == nil || d.Decode(new(json.RawMessage)) != io.EOF {
		storageError(w, http.StatusBadRequest, "invalid_policy", "supply a contributors boolean")
		return
	}
	unlock := s.lockCanvas(id)
	err := store.ConfigureCollection(id, name, *config.Contributors, func() error {
		_, err := s.canvasAppAccess(r, id, identity.WriteShared)
		return err
	})
	unlock()
	if err != nil {
		s.canvasAppFailure(w, err)
		return
	}
	s.hub.notifyCollection(id, name)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) collectionWriter(r *http.Request, id string) (canvasdata.RecordAccess, error) {
	c, owner, grants, err := s.canvasAppMember(r, id)
	if err != nil {
		return canvasdata.RecordAccess{}, err
	}
	if s.canvasAppBrowserWriteBlocked(r, id) {
		return canvasdata.RecordAccess{}, errStorageForbidden
	}
	if c.Can(identity.Edit, owner, grants) {
		return canvasdata.RecordAccess{Author: c.Account}, nil
	}
	if !c.Can(identity.Contribute, owner, grants) {
		return canvasdata.RecordAccess{}, errStorageForbidden
	}
	return canvasdata.RecordAccess{Author: c.Account, OwnOnly: true}, nil
}

func (s *Server) handlePutRecord(w http.ResponseWriter, r *http.Request) {
	s.writeRecord(w, r, false)
}

func (s *Server) handleDeleteRecord(w http.ResponseWriter, r *http.Request) {
	s.writeRecord(w, r, true)
}

func (s *Server) writeRecord(w http.ResponseWriter, r *http.Request, remove bool) {
	id, name, store, ok := s.collectionPrelude(w, r)
	if !ok {
		return
	}
	if _, err := s.collectionWriter(r, id); err != nil {
		s.canvasAppFailure(w, err)
		return
	}
	key := r.PathValue("key")
	if err := canvasdata.ValidateKey(key); err != nil {
		s.canvasAppFailure(w, err)
		return
	}
	opts, ok := parseStorageConditions(w, r)
	if !ok {
		return
	}
	if opts.IfMatch == "" && !opts.CreateOnly {
		storageError(w, http.StatusPreconditionRequired, "precondition_required", "use a record version or create-only")
		return
	}
	authorize := func() (canvasdata.RecordAccess, error) { return s.collectionWriter(r, id) }
	if remove {
		unlock := s.lockCanvas(id)
		removed, err := store.DeleteRecord(id, name, key, opts, authorize)
		unlock()
		if err != nil {
			s.canvasAppFailure(w, err)
			return
		}
		if removed {
			s.hub.notifyCollection(id, name)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, canvasdata.MaxValueBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.canvasAppFailure(w, canvasdata.ErrValueTooLarge)
		} else {
			storageError(w, http.StatusBadRequest, "invalid_value", "could not read the request body")
		}
		return
	}
	unlock := s.lockCanvas(id)
	version, err := store.SetRecord(id, name, key, body, opts, authorize)
	unlock()
	if err != nil {
		s.canvasAppFailure(w, err)
		return
	}
	s.hub.notifyCollection(id, name)
	setVersionHeader(w, version)
	writeJSON(w, http.StatusOK, struct {
		Key     string `json:"key"`
		Version string `json:"version"`
	}{key, version})
}
