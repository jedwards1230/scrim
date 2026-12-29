package server

import (
	"net/http"
	"strings"

	"github.com/jedwards1230/scrim/internal/principal"
)

// principalSuggestion is one autocomplete row returned by GET /api/principals:
// just enough for the share dialog to show and pick a grantee. It carries no
// secret (the registry has none to begin with).
type principalSuggestion struct {
	Email       string `json:"email"`
	DisplayName string `json:"display_name,omitempty"`
	// GroupsSeen is filled in only for the caller themselves.
	GroupsSeen []string `json:"groups_seen,omitempty"`
}

// maxPrincipalSuggestions caps the response so a large registry can't return
// an unbounded list into the share dialog's datalist.
const maxPrincipalSuggestions = 20

// handlePrincipals serves GET /api/principals?q=<prefix> (hub only): the
// share-dialog autocomplete source. It returns the observed principals whose
// email or display name case-insensitively starts with q (all of them, up to
// the cap, when q is empty), preserving the registry's email-sorted order and
// capped at maxPrincipalSuggestions.
//
// It lists people who have signed in, not addresses somebody typed into a share
// dialog, and tells nobody which groups another person is in.
//
// It adds no auth of its own: the read is gated exactly like any other
// non-canvas read -- an OIDC session when OIDC is configured, the CIDR
// allowlist otherwise -- so by the time it runs the caller is already
// permitted.
func (s *Server) handlePrincipals(w http.ResponseWriter, r *http.Request) {
	if s.principals == nil {
		writeJSON(w, http.StatusOK, []principalSuggestion{})
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	c := claimsFrom(r.Context())
	out := make([]principalSuggestion, 0, maxPrincipalSuggestions)
	for _, p := range s.principals.List() {
		if p.Source == principal.SourceGrantTarget {
			continue
		}
		if q != "" &&
			!strings.HasPrefix(strings.ToLower(p.Email), q) &&
			!strings.HasPrefix(strings.ToLower(p.DisplayName), q) {
			continue
		}
		sug := principalSuggestion{Email: p.Email, DisplayName: p.DisplayName}
		if c.Email != "" && c.Email == p.Email {
			sug.GroupsSeen = p.GroupsSeen
		}
		out = append(out, sug)
		if len(out) >= maxPrincipalSuggestions {
			break
		}
	}
	writeJSON(w, http.StatusOK, out)
}
