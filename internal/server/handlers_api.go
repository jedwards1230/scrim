package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/snapshot"
	"github.com/jedwards1230/scrim/internal/version"
)

// handleAPIStatus serves GET /api/status: the daemon health-check endpoint
// used both by the CLI (to decide whether to self-start) and as a general
// status query.
func (s *Server) handleAPIStatus(w http.ResponseWriter, r *http.Request) {
	infos, err := canvas.List(s.canvasesDir, s.metaDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	now := time.Now()
	idleSeconds := now.Sub(s.activity.last()).Seconds()
	sseClients := s.hub.clientCount()

	// Under OIDC the count reflects only canvases this request may see (private
	// by default); on a non-OIDC hub / the default daemon visibleTo is a no-op.
	visibleCount := len(s.visibleTo(infos, r))

	resp := apiclient.StatusResponse{
		PID:                os.Getpid(),
		Host:               s.cfg.Host,
		Port:               s.port,
		Version:            version.Short(),
		StartedAt:          s.startedAt,
		UptimeSeconds:      now.Sub(s.startedAt).Seconds(),
		CanvasCount:        visibleCount,
		IdleTimeoutSeconds: s.cfg.IdleTimeout.Seconds(),
		IdleSeconds:        idleSeconds,
		SSEClients:         sseClients,
		// Empty (and so omitted) on the local daemon, which is not a hub.
		HubMode: string(s.HubMode()),
		// With reaping disabled (idleTimeout <= 0) the daemon is always
		// considered active — idleSeconds is otherwise always >= 0, which
		// would make "idleSeconds < IdleTimeoutSeconds" spuriously false
		// once IdleTimeoutSeconds is itself <= 0.
		Active: sseClients > 0 || s.cfg.IdleTimeout <= 0 || idleSeconds < s.cfg.IdleTimeout.Seconds(),
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleCreateCanvas serves POST /api/canvases.
func (s *Server) handleCreateCanvas(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Icon        string `json:"icon"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if err := canvas.ValidateID(body.ID); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Ownership is a hub concept: only a hub resolves request identity (the
	// default daemon has no gate, no OIDC, and its canvases are never
	// visibility-filtered), so it alone stamps an owner -- keeping the default
	// daemon's on-disk behavior byte-for-byte unchanged (hub_test.go invariant).
	var owner canvas.Ref
	if s.isHub() {
		// Serialize with push, copy, and revert on the same id, and re-check
		// under the lock: the gate authorized this create before the lock, so a
		// canvas another principal created in between must not be written over
		// (a create on an existing id is a write to it).
		unlock, ok := s.lockForWrite(w, r, identity.Manage, body.ID)
		if !ok {
			return
		}
		defer unlock()
		owner = s.ownerRef(claimsFrom(r.Context()))
	}
	created := false
	if !canvas.Exists(s.canvasesDir, body.ID) {
		// The admin token creates nothing on an Accounts hub, decided here
		// under the lock as well as at the gate; and a new canvas must not
		// inherit stored data or snapshots a deleted canvas left under its id.
		if s.refuseRecoveryCreate(w, r) || !s.clearForCreate(w, body.ID) {
			return
		}
		if s.isHub() && !s.advanceCanvasVersion(w, body.ID) {
			return
		}
		created = true
	} else if s.isHub() && !s.setCanvasETag(w, body.ID) {
		return
	}
	// A hub reads the existing record strictly (CreateStrict): a corrupt one
	// fails the create rather than reading as "no owner yet". The default
	// daemon keeps its lenient read.
	create := canvas.Create
	if s.isHub() {
		create = canvas.CreateStrict
	}
	if _, err := create(s.canvasesDir, s.metaDir, body.ID, body.Title, body.Description, body.Icon, owner); err != nil {
		logging.Error(logging.CategoryHTTP, errors.New("create canvas: writing canvas failed"))
		writeJSONError(w, http.StatusInternalServerError, "failed to create canvas")
		return
	}
	if s.isHub() && created {
		s.recordCreator(body.ID, claimsFrom(r.Context()).Account)
	}
	// Lenient on both: canvasResponse claims no owner or visibility for
	// metadata it could not read.
	info, err := canvas.Get(s.canvasesDir, s.metaDir, body.ID)
	if err != nil {
		logging.Error(logging.CategoryHTTP, errors.New("create canvas: reading canvas back failed"))
		writeJSONError(w, http.StatusInternalServerError, "failed to read canvas")
		return
	}
	writeJSON(w, http.StatusCreated, s.canvasResponse(info, claimsFrom(r.Context())))
}

// handleListCanvases serves GET /api/canvases.
func (s *Server) handleListCanvases(w http.ResponseWriter, r *http.Request) {
	infos, err := canvas.List(s.canvasesDir, s.metaDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	infos = s.visibleTo(infos, r)
	c := claimsFrom(r.Context())
	resp := make([]apiclient.CanvasResponse, 0, len(infos))
	for _, info := range infos {
		item := s.canvasResponse(info, c)
		item.CanEdit = s.isHub() && info.MetaErr == nil && c.Can(identity.Edit, ownerOrAdmin(info.Owner), info.Grants)
		resp = append(resp, item)
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleDeleteCanvas serves DELETE /api/canvases/<id>.
func (s *Server) handleDeleteCanvas(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.isHub() && !canvas.Exists(s.canvasesDir, id) {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		return
	}
	if s.isHub() {
		// Serialize with every other mutation of this canvas and re-check the
		// gate's decision under the lock: it may have changed hands since.
		unlock, ok := s.lockForWrite(w, r, identity.Delete, id)
		if !ok {
			return
		}
		defer unlock()
		gone, err := canvas.Gone(s.canvasesDir, id)
		if err != nil {
			logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: %w", fsCause(err)))
			writeJSONError(w, http.StatusInternalServerError, "deleting the canvas failed")
			return
		}
		keep := s.trash.retention > 0
		if gone && keep {
			recovered, ok := s.recoverStranded(w, id)
			if !ok {
				return
			}
			gone = !recovered
		}
		if gone {
			s.deleteLeftovers(w, r, id)
			return
		}
		if !canvas.Exists(s.canvasesDir, id) {
			// Something that is not a directory sits under the id: not a
			// canvas, so nothing here deletes it.
			writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
			return
		}
		if keep {
			s.deleteToTrash(w, id)
			return
		}
	}
	s.finishDelete(w, id)
}

// finishDelete deletes canvas id for good and answers the DELETE: 204, or a 500
// naming what could not be removed. A hub that keeps deleted canvases only comes
// here for what is left of a delete that didn't (deleteLeftovers).
//
// On a hub the canvas's history and stored data go with it, in this order:
// the record is first marked as deleting, which drops its shares; then the
// files, so a failure never leaves a live canvas stripped of its
// history or data; then the snapshots and stored data; and the metadata
// record last, only once both are gone. Until then the record keeps the
// owner's claim on the id (canIfExists), so only the owner's retry
// (deleteLeftovers) finishes the job, and no one else's create can take the
// id and its leftovers. The stored data (#200) going after the files means a
// storage write racing this delete either lands before the purge (and is
// purged) or re-checks after the canvas is gone (and is refused) -- see
// handlers_storage.go.
//
// The default daemon is single-user and keeps its snapshots, so `scrim rm`
// then `scrim revert` still recovers a canvas there, and it has no store.
func (s *Server) finishDelete(w http.ResponseWriter, id string) {
	if !s.isHub() {
		if err := canvas.Delete(s.canvasesDir, s.metaDir, id); err != nil {
			logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: %w", fsCause(err)))
			writeJSONError(w, http.StatusInternalServerError, "deleting the canvas failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// All or nothing for the live canvas, as snapshot.DeleteAll is for its
	// history: the directory is first moved aside to a tombstone, so the
	// canvas stops being live in one step with nothing removed yet. Only then
	// is the record marked, which drops its shares; if that fails, the
	// directory is moved back and nothing has changed. Past the mark the
	// canvas is no longer live, so any later failure -- the tombstone, the
	// snapshots, the stored data or the record -- leaves a deleted canvas
	// with no shares, which the owner's retry (deleteLeftovers) or next
	// create (clearForCreate) finishes. A retry finds no directory to move.
	tomb, err := canvas.MoveAside(s.canvasesDir, id)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: moving the canvas aside: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "deleting the canvas failed")
		return
	}
	s.endPageTools(ofCanvas(id))
	// The mark guards what the delete leaves until it is finished, so it is
	// written whenever the id has something of a canvas to guard: a record,
	// or the canvas's files -- the directory just moved aside, or a tombstone
	// an earlier attempt left. A canvas with no record is the admin's, and
	// the mark, written as a record holding only itself, keeps what is left
	// the admin's. An id with neither holds only snapshots or stored data,
	// which anyone who may write the id may clear (canIfExists lets
	// anyone write an id with no record and no files); a mark there would
	// write a record handing the id to the admin and refuse the very caller
	// whose retry this is.
	mark := tomb != ""
	if !mark {
		if mark, err = s.hasCanvasLeft(id); err != nil {
			logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: %w", fsCause(err)))
			writeJSONError(w, http.StatusInternalServerError, "deleting the canvas failed")
			return
		}
	}
	if err := markIf(mark, s.metaDir, id); err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: marking the record: %w", fsCause(err)))
		if tomb != "" {
			if err := putCanvasBack(tomb, canvas.Dir(s.canvasesDir, id)); err != nil {
				// The record still names its owner and keeps its shares,
				// unmarked, so the canvas reads as stranded: its owner's
				// retry (deleteLeftovers) marks it and removes the
				// tombstone with the rest.
				logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: moving the canvas back: %w", fsCause(err)))
				writeJSONError(w, http.StatusInternalServerError, "deleting the canvas failed; its files were moved aside and could not be put back; retry the delete to finish it")
				return
			}
		}
		writeJSONError(w, http.StatusInternalServerError, "deleting the canvas failed")
		return
	}
	s.retireFrames(id)
	var left []string
	if err := s.removeComments(id); err != nil {
		left = append(left, "comments")
	}
	if err := s.removeCanvasVersion(id); err != nil {
		left = append(left, "content version")
	}
	if err := canvas.RemoveTombstones(s.canvasesDir, id); err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: removing the files: %w", fsCause(err)))
		left = append(left, "files")
	}
	// Left behind, the snapshots would be listed and revertable by whoever
	// next creates a canvas under this id.
	if err := snapshot.DeleteAll(s.cfg.VersionsDir(), id, logTombstoneError); err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: removing snapshots: %w", fsCause(err)))
		left = append(left, "snapshots")
	}
	if s.canvasData != nil {
		if err := s.canvasData.Purge(id); err != nil {
			logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: removing stored data: %w", fsCause(err)))
			left = append(left, "stored data")
		}
	}
	if len(left) > 0 {
		// The marked record stays for the owner's retry.
		writeJSONError(w, http.StatusInternalServerError, "canvas deleted and its shares removed, but its "+strings.Join(left, " and ")+" could not be removed; retry the delete")
		return
	}
	if err := removeRecord(s.canvasesDir, s.metaDir, id); err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, errDeleteSharesRemoved)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// errDeleteSharesRemoved answers a hub delete that failed after its record
// was marked, so the shares are already gone.
const errDeleteSharesRemoved = "deleting the canvas failed; its shares were removed; retry the delete"

// hasCanvasLeft reports whether canvas id, whose directory is gone, still has
// a metadata record or files a delete or swap moved aside (canvas.MoveAside).
func (s *Server) hasCanvasLeft(id string) (bool, error) {
	rec, err := canvas.HasRecord(s.metaDir, id)
	if err != nil || rec {
		return rec, err
	}
	return canvas.HasTombstone(s.canvasesDir, id)
}

// markIf is canvas.MarkDeleting when mark is set, and a no-op otherwise.
func markIf(mark bool, metaDir, id string) error {
	if !mark {
		return nil
	}
	return canvas.MarkDeleting(metaDir, id)
}

// moveCanvasBack is os.Rename, moving a canvas directory a hub delete or swap
// moved aside (canvas.MoveAside) back into place (putCanvasBack), as a
// variable solely so a test can make it fail: the move aside and the move
// back are renames within the same directory, so no permission setup fails
// one without the other.
var moveCanvasBack = os.Rename

// putCanvasBack moves the canvas directory tomb back to dir, trying once more
// when the first rename fails. A failure leaves tomb in place, where it keeps
// the id its owner's (canIfExists) until the owner's next push or create
// puts it back (putBackSetAside).
func putCanvasBack(tomb, dir string) error {
	err := moveCanvasBack(tomb, dir)
	if err != nil {
		err = moveCanvasBack(tomb, dir)
	}
	return err
}

// removeRecord is canvas.Delete, the hub delete's last step, as a variable
// solely so a test can make it fail after the record has been marked: marking
// and removing the record both need the same metadata directory to be
// writable, so no permission setup fails one without the other.
var removeRecord = canvas.Delete

// deleteLeftovers answers a hub DELETE of an id with no canvas directory. A
// delete that removed the directory but then failed on the metadata, the
// snapshots or the stored data said so with a 500; retrying it lands here and
// finishes the job, so the record is not left to hand its owner and grants to
// the next canvas created under the id, nor the history to anyone listing it.
// While a record is left, only someone who may write the canvas it records --
// its owner, or the admin when it names none -- gets this far (the gate and
// lockForWrite decide that, canIfExists). Once no record is left, anyone
// who may write gets here and may finish clearing the leftovers -- as any
// create under the id would. When nothing is left at all the id is a plain
// 404. The caller holds id's write lock.
func (s *Server) deleteLeftovers(w http.ResponseWriter, r *http.Request, id string) {
	rec, err := canvas.HasRecord(s.metaDir, id)
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: %w: %w", canvas.ErrMetaUnreadable, fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "failed to read canvas owner")
		return
	}
	snaps, err := snapshot.List(s.cfg.VersionsDir(), id)
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: listing snapshots: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "deleting the canvas failed")
		return
	}
	// A deleted history a failed delete could not finish removing is
	// leftover work too.
	tomb, err := snapshot.HasTombstone(s.cfg.VersionsDir(), id)
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: listing snapshots: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "deleting the canvas failed")
		return
	}
	// So are the files of a canvas moved aside but not yet removed.
	files, err := canvas.HasTombstone(s.canvasesDir, id)
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("delete canvas: listing canvases: %w", fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "deleting the canvas failed")
		return
	}
	_, discussionErr := os.Stat(s.commentPath(id))
	if !rec && len(snaps) == 0 && !tomb && !files && errors.Is(discussionErr, fs.ErrNotExist) && (s.canvasData == nil || !s.canvasData.Holds(id)) {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		return
	}
	s.finishDelete(w, id)
}

// handleStop serves POST /api/stop: it acknowledges the request, then
// triggers a graceful shutdown of the daemon.
func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	s.initiateShutdown()
}

// canvasResponse describes a canvas to the caller holding claims c. On a hub,
// who owns it and who it is shared with is told only to a caller who may read
// that from /grants too: somebody who reached the canvas through a link or an
// everyone grant may open it, not learn who else can.
func (s *Server) canvasResponse(info canvas.Info, c identity.Claims) apiclient.CanvasResponse {
	url := fmt.Sprintf("http://%s:%d/c/%s/", s.cfg.Host, s.port, info.ID)
	if !s.cfg.NoAuth {
		url += "?t=" + s.token
	}
	resp := apiclient.CanvasResponse{
		ID:          info.ID,
		Title:       info.Title,
		Description: info.Description,
		Icon:        info.Icon,
		Color:       info.Color,
		Dir:         info.Dir,
		URL:         url,
		ModifiedAt:  info.ModTime,
		SSEClients:  s.hub.canvasClientCount(info.ID),
		Owner:       info.Owner.Address,
		Grants:      s.publicGrants(info.Grants),
	}
	// Visibility is a hub concept: the default daemon's response stays
	// byte-for-byte what it was (hub_test.go invariant). It is omitted for a
	// canvas whose metadata cannot be read, which has no owner to summarize and
	// is not the admin's; Owner and Grants above are already empty for one.
	if !s.isHub() || info.MetaErr != nil {
		return resp
	}
	resp.Labels = info.Labels
	if !c.Can(identity.ListGrants, ownerOrAdmin(info.Owner), info.Grants) {
		resp.Owner, resp.Grants = "", nil
		v := apiclient.HiddenVisibility(s.visibilityEnforced())
		resp.Visibility = &v
	} else {
		v := s.canvasVisibility(info.Owner, info.Grants)
		resp.Visibility = &v
	}
	return resp
}

// visibilityEnforced reports whether this hub enforces private-by-default
// canvas visibility, which it does exactly when OIDC sign-in is configured
// (serveOIDCRead). Without OIDC the CIDR/read-token gate is the whole read
// security and every canvas is visible to anyone who passes it.
func (s *Server) visibilityEnforced() bool {
	return s.isHub() && s.oidcAuth != nil
}

// canvasVisibility summarizes who can see a canvas with the given stored owner
// and grants, for the create/push/copy responses. Descriptive only: no
// authorization decision reads it.
func (s *Server) canvasVisibility(owner canvas.Ref, grants []canvas.Grant) apiclient.Visibility {
	return apiclient.NewVisibility(s.visibilityEnforced(), ownerOrAdmin(owner).Address, s.publicGrants(grants))
}

// ownershipResponse is the owner + visibility pair the push and copy
// responses carry (the canvas CRUD routes carry the same two fields on
// apiclient.CanvasResponse). Additive to each route's existing JSON.
type ownershipResponse struct {
	Owner      string               `json:"owner"`
	Visibility apiclient.Visibility `json:"visibility"`
}

// ownershipOf reads canvas id's stored owner and grants back and summarizes
// them for the caller holding claims c. Best-effort: metadata that cannot be
// read yields ok=false for every caller -- there is no owner to report, and it
// is not the admin's -- and the caller simply omits the fields, since the write
// it is reporting on already succeeded.
//
// The fields are also withheld (ok=false) unless c may share the canvas as it
// now stands. The gate authorized this request before the handler took its
// per-id lock, so in a race another principal can own the canvas by the time
// it is read back; reporting it then would hand this caller an owner email and
// grant targets it could not otherwise read. This only narrows what the
// response says -- the authorization decision itself is untouched.
func (s *Server) ownershipOf(id string, c identity.Claims) (ownershipResponse, bool) {
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil || !c.Can(identity.Share, ownerOrAdmin(owner), grants) {
		return ownershipResponse{}, false
	}
	return ownershipResponse{Owner: ownerOrAdmin(owner).Address, Visibility: s.canvasVisibility(owner, grants)}, true
}

// publicGrants projects a canvas's stored grants into the secret-free shape
// exposed on the API (kind/target/link id, and whether a user grant is still
// pending) -- a link grant's secret hash is never serialized. Returns nil for
// no grants so the field omits cleanly.
func (s *Server) publicGrants(grants []canvas.Grant) []apiclient.CanvasGrant {
	if len(grants) == 0 {
		return nil
	}
	out := make([]apiclient.CanvasGrant, 0, len(grants))
	for _, g := range grants {
		out = append(out, apiclient.CanvasGrant{Kind: g.Kind, Role: g.Role, Target: g.Target, LinkID: g.LinkID, Pending: s.grantPending(g)})
	}
	return out
}

// grantPending reports whether g is a pending grant (#208): on an Accounts
// hub, a user grant that records no account and whose address is bound to
// none, so it matches nobody yet. An account store that cannot be read
// reports nothing pending; the flag is descriptive, never a decision.
func (s *Server) grantPending(g canvas.Grant) bool {
	if g.Kind != canvas.GrantUser || g.TargetSubject != "" || s.HubMode() != HubModeAccounts || s.accounts == nil {
		return false
	}
	_, bound, err := s.accounts.ResolveEmail(g.Target)
	return err == nil && !bound
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
