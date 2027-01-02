package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
)

// Operator restrictions are immutable until restart. A canvas can request
// an operation, never turn on a capability or supply an identity itself.
type restriction struct{ name, id string }
type capabilityPolicy map[restriction]bool

func disabledCapabilities(entries []string) (capabilityPolicy, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	p := make(capabilityPolicy, len(entries))
	for _, entry := range entries {
		name, id, scoped := strings.Cut(entry, "@")
		switch name {
		case canvas.ViewerStorage, canvas.SharedStorage, canvas.Comments:
		default:
			return nil, errors.New("unknown disabled capability: use storage.viewer, storage.shared or comments")
		}
		if scoped && canvas.ValidateID(id) != nil {
			return nil, errors.New("invalid canvas ID in disabled capability")
		}
		p[restriction{name, id}] = true
	}
	return p, nil
}

func (s *Server) enabled(id, name string) bool {
	if !s.isHub() {
		return false
	}
	p := s.hubCfg.disabled
	return !p[restriction{name, ""}] && !p[restriction{name, id}]
}

func (s *Server) storageRoute(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope := r.PathValue("scope")
		if (scope == "viewer" || scope == "shared") && !s.enabled(r.PathValue("id"), "storage."+scope) {
			storageError(w, http.StatusForbidden, "capability_disabled", "this storage scope is disabled")
			return
		}
		next(w, r)
	}
}

func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	storageHeaders(w)
	id := r.PathValue("id")
	if canvas.ValidateID(id) != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid canvas id")
		return
	}
	defer s.lockCanvas(id)()
	if !canvas.Exists(s.canvasesDir, id) {
		writeJSONError(w, http.StatusNotFound, "canvas not found")
		return
	}
	owner, grants, err := canvas.LoadOwnerGrants(s.metaDir, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "cannot read canvas grants")
		return
	}
	owner = ownerOrAdmin(owner)
	c := claimsFrom(r.Context())
	if s.visibilityEnforced() && !c.WithLink(linkSecretFrom(r)).Can(identity.View, owner, grants) {
		s.denyRead(w, r, c)
		return
	}
	available := make(map[string]canvas.Access, 3)
	if s.enabled(id, canvas.SharedStorage) {
		available[canvas.SharedStorage] = canvas.Access{
			// A page that reads tools can't: see serveStorageSessionWrite.
			Write: c.Can(identity.WriteShared, owner, grants) && (sessionIDFrom(r.Context()) == "" || !s.blocks(id)),
		}
	}
	if s.HubMode() == HubModeAccounts && s.enabled(id, canvas.SharedStorage) && c.Can(identity.ReadComments, owner, grants) {
		if _, ok := s.canvasData.(canvasCollections); ok {
			available[collectionsCapability] = canvas.Access{
				Write: (c.Can(identity.Edit, owner, grants) || c.Can(identity.Contribute, owner, grants)) &&
					(sessionIDFrom(r.Context()) == "" || !s.blocks(id)),
			}
		}
	}
	if s.enabled(id, canvas.ViewerStorage) && sessionIDFrom(r.Context()) != "" && c.Subject != "" {
		available[canvas.ViewerStorage] = canvas.Access{Write: true}
	}
	if s.enabled(id, canvas.Comments) {
		if a, ok := s.reviewer(r); ok {
			if a.claims.Can(identity.ReadComments, owner, grants) {
				available[canvas.Comments] = canvas.Access{Write: a.claims.Can(identity.Comment, owner, grants) && !s.recoveryOnly(r, a.claims, deviceFrom(r.Context()))}
			}
		}
	}
	writeJSON(w, http.StatusOK, canvas.Capabilities{Available: available})
}
