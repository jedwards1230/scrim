package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/principal"
)

// maxGrantTargetBytes bounds a grant's address or group name. An address can't be
// longer than 254 bytes.
const maxGrantTargetBytes = 256

// grantsResponse is the secret-free view GET /api/canvases/{id}/grants returns:
// the canvas's owner plus its grants, including each grant's role. A
// share-link grant's secret hash is NEVER serialized here. IsOwner and CanShare
// describe the caller, so a client can offer what the hub would allow. They
// decide nothing.
type grantsResponse struct {
	Owner    string                  `json:"owner"`
	Grants   []apiclient.CanvasGrant `json:"grants"`
	IsOwner  bool                    `json:"is_owner"`
	CanShare bool                    `json:"can_share"`
}

// createGrantResponse is the one-time result of POST /api/canvases/{id}/grants.
// link_secret is the raw share-link secret, present ONLY for a link grant and
// shown ONCE (only its hash is stored). Every other kind omits it.
type createGrantResponse struct {
	Kind       string `json:"kind"`
	Role       string `json:"role"`
	Target     string `json:"target,omitempty"`
	LinkID     string `json:"link_id,omitempty"`
	LinkSecret string `json:"link_secret,omitempty"`
}

// handleListGrants serves GET /api/canvases/{id}/grants (hub only): the canvas's
// owner and grants, secret-free. The GATE only proved the caller may VIEW the
// canvas -- and a share-link secret conveys exactly that, a view of the canvas,
// NOT of its access-control list. So a link-secret-only (anonymous) viewer, or
// any caller who reached the view via an "everyone" grant rather than being an
// explicit grantee, must not learn the owner's email or the other grantees:
// only the owner, an admin, or a principal that is itself an explicit
// user/group grantee may enumerate the ACL. Everyone else gets 403.
func (s *Server) handleListGrants(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !canvas.Exists(s.canvasesDir, id) {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		return
	}
	// Strict: an ACL that cannot be read is an error for everyone, the bare
	// admin token included, not "the admin's, shared with nobody".
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("list grants: %w: %w", canvas.ErrMetaUnreadable, fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "failed to read canvas grants")
		return
	}
	owner = ownerOrAdmin(owner)
	c := claimsFrom(r.Context())
	if !c.Can(identity.ListGrants, owner, grants) {
		writeJSONError(w, http.StatusForbidden, "not permitted to view this canvas's sharing list")
		return
	}
	pub := s.publicGrants(grants)
	if pub == nil {
		pub = []apiclient.CanvasGrant{}
	}
	writeJSON(w, http.StatusOK, grantsResponse{
		Owner:    owner.Address,
		Grants:   pub,
		IsOwner:  c.Is(owner),
		CanShare: c.Can(identity.Share, owner, grants),
	})
}

// grantUserKey follows Claims.Is: an Open hub identifies users by exact
// label, while an Accounts hub binds trimmed, lowercased addresses.
func (s *Server) grantUserKey() func(string) string {
	if s.HubMode() == HubModeAccounts {
		return account.NormalizeEmail
	}
	return nil
}

// handleCreateGrant serves POST /api/canvases/{id}/grants (hub only): the
// owner or admin may create a grant or change its role. A link always gets a
// fresh id and secret; only its hash is stored and the secret returned ONCE.
func (s *Server) handleCreateGrant(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
	var body struct {
		Kind   string `json:"kind"`
		Role   string `json:"role"`
		Target string `json:"target"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}

	userKey := s.grantUserKey()
	if body.Kind == canvas.GrantUser && userKey != nil {
		body.Target = userKey(body.Target)
	}
	switch body.Kind {
	case canvas.GrantUser, canvas.GrantGroup:
		if body.Target == "" {
			writeJSONError(w, http.StatusBadRequest, "target is required for a "+body.Kind+" grant")
			return
		}
	case canvas.GrantEveryone, canvas.GrantLink:
		body.Target = "" // everyone/link carry no target
	default:
		writeJSONError(w, http.StatusBadRequest, "invalid grant kind: "+body.Kind)
		return
	}

	if !canvas.ValidGrantRole(body.Kind, body.Role) {
		writeJSONError(w, http.StatusBadRequest, canvas.ErrInvalidGrantRole.Error())
		return
	}

	if len(body.Target) > maxGrantTargetBytes {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("target is longer than %d bytes", maxGrantTargetBytes))
		return
	}

	c := claimsFrom(r.Context())

	// Re-check the gate's decision under the canvas's lock: a canvas that
	// changed hands since the gate must not gain a share from its former owner.
	unlock, ok := s.lockForWrite(w, r, identity.Share, id)
	if !ok {
		return
	}
	defer unlock()

	// A concurrent delete can free the id while the request is in flight.
	// Never leave a grant behind for the next canvas to use it.
	if !canvas.Exists(s.canvasesDir, id) {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		return
	}

	g := canvas.Grant{
		Kind:          body.Kind,
		Role:          body.Role,
		Target:        body.Target,
		TargetSubject: s.boundSubject(body.Kind, body.Target),
		CreatedBy:     grantCreator(c),
		CreatedAt:     time.Now(),
	}
	resp := createGrantResponse{Kind: body.Kind, Target: body.Target}
	if body.Kind == canvas.GrantLink {
		linkID, secret, err := canvas.NewLink()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "minting share link failed")
			return
		}
		g.LinkID = linkID
		g.LinkSecretHash = canvas.HashLinkSecret(secret)
		resp.LinkID = linkID
		resp.LinkSecret = secret
	}
	// Unreadable metadata fails SetGrant below, so the error is not lost.
	_, before, _ := canvas.LoadOwnerGrants(s.metaDir, id)
	role, created, err := canvas.SetGrant(s.metaDir, id, g, userKey)
	if errors.Is(err, canvas.ErrMetaUnreadable) {
		logging.Error(logging.CategoryHTTP, fmt.Errorf("create grant: %w: %w", canvas.ErrMetaUnreadable, fsCause(err)))
		writeJSONError(w, http.StatusInternalServerError, "failed to read canvas grants")
		return
	} else if errors.Is(err, canvas.ErrTooManyLinks) || errors.Is(err, canvas.ErrTooManyGrants) {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	} else if err != nil {
		logging.Error(logging.CategoryHTTP, errors.New("create grant: writing canvas metadata failed"))
		writeJSONError(w, http.StatusInternalServerError, "failed to record grant")
		return
	}
	resp.Role = role
	s.reconcilePageTools(id) // whoever may edit it now may be nobody to trust
	if role != canvas.RoleEditor && slices.ContainsFunc(before, func(old canvas.Grant) bool {
		return old.EffectiveRole() == canvas.RoleEditor && old.MatchesRef(body.Kind, cmp.Or(body.Target, body.Kind), userKey)
	}) {
		s.retireFrames(id)
	}
	if !created {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	// Record a new user grant target in the display-only registry (best-effort).
	if s.principals != nil && body.Kind == canvas.GrantUser && body.Target != "" {
		_ = s.principals.Observe(body.Target, "", nil, principal.SourceGrantTarget)
	}
	writeJSON(w, http.StatusCreated, resp)
}

// boundSubject is the subject to record on a new grant (#208): for a user
// grant on an Accounts hub, the account its target address is bound to, if
// any, so the grant keeps naming that account whatever its address does
// later. An address bound to nobody records none -- it is a pending grant,
// matching only the account a verified sign-in later binds the address to --
// and so does the admin label, and an account store that cannot be read (the
// grant then matches through the binding; the identity migration records it).
func (s *Server) boundSubject(kind, target string) string {
	if kind != canvas.GrantUser || s.HubMode() != HubModeAccounts || s.accounts == nil || isAdminOwner(target) {
		return ""
	}
	rec, ok, err := s.accounts.ResolveEmail(target)
	if err != nil || !ok {
		return ""
	}
	return rec.Subject
}

// handleDeleteGrant serves DELETE /api/canvases/{id}/grants/{grantRef} (hub
// only): it removes matching grants. grantRef matches a link grant by its public
// link id, a user/group grant by its target, and the everyone grant by the
// literal "everyone". A ref can name grants of several kinds (a group may be
// called "everyone"), so ?kind= limits the removal to one.
func (s *Server) handleDeleteGrant(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := canvas.ValidateID(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	ref := r.PathValue("grantRef")
	if ref == "" {
		writeJSONError(w, http.StatusBadRequest, "grant reference is required")
		return
	}
	kind := r.URL.Query().Get("kind")
	if kind != "" && !canvas.ValidGrantKind(kind) {
		writeJSONError(w, http.StatusBadRequest, "invalid grant kind: "+kind)
		return
	}
	// Same under-lock owner/admin check as handleCreateGrant.
	unlock, ok := s.lockForWrite(w, r, identity.Share, id)
	if !ok {
		return
	}
	defer unlock()
	if !canvas.Exists(s.canvasesDir, id) {
		writeJSONError(w, http.StatusNotFound, "canvas not found: "+id)
		return
	}
	userKey := s.grantUserKey()
	lostEditor := false
	removed, err := canvas.RemoveGrant(s.metaDir, id, func(g canvas.Grant) bool {
		match := g.MatchesRef(kind, ref, userKey)
		lostEditor = lostEditor || match && g.EffectiveRole() == canvas.RoleEditor
		return match
	})
	if err != nil {
		logging.Error(logging.CategoryHTTP, errors.New("delete grant: writing canvas metadata failed"))
		writeJSONError(w, http.StatusInternalServerError, "failed to remove grant")
		return
	}
	if lostEditor {
		s.retireFrames(id)
	}
	s.reconcilePageTools(id)
	// Viewers the removal leaves unable to view the canvas lose what they
	// stored in it (#200). Run on every request, a 404 included, so a retry
	// after a failed cleanup finishes it.
	if err := s.reconcileViewerStorage(id); err != nil {
		logging.Error(logging.CategoryHTTP, errors.New("delete grant: clearing revoked viewers' canvas storage failed"))
		writeJSONError(w, http.StatusInternalServerError, "grant removed, but clearing the stored data of viewers who lost access failed; retry the request")
		return
	}
	if removed == 0 {
		writeJSONError(w, http.StatusNotFound, "no matching grant")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// grantCreator names the principal a new grant is attributed to: the actor's
// email, or "admin" when the admin push token created it.
func grantCreator(c identity.Claims) string {
	if c.Email != "" {
		return c.Email
	}
	return "admin"
}
