package server

import (
	"net/http"

	"github.com/jedwards1230/scrim/api"
)

// openAPISpecPath is the single source of truth for the spec route: the mux
// registration (routes.go), the gate exemption (hubgate.go), and this handler
// all reference it, so the exempt path and the served path can never drift.
const openAPISpecPath = "/api/openapi.yaml"

// handleOpenAPISpec serves GET /api/openapi.yaml (hub mode only, see
// routes.go): the embedded hand-authored OpenAPI 3.1 document describing this
// machine API, so standard OpenAPI tooling can consume the contract straight
// from a live hub. It is gate-exempt (see withHubGate) -- the contract is public
// (committed in the repo), carries no canvas content, and must be fetchable by
// a non-browser tool with no session or token.
//
// The one thing in it the repo does not already say is which release this hub
// runs (info.version), so that is sent only to a caller who may know it
// (mayKnowRelease); anyone else gets the embedded document and its placeholder.
// A single Write lets net/http set Content-Length.
func (s *Server) handleOpenAPISpec(w http.ResponseWriter, r *http.Request) {
	spec := api.OpenAPISpecYAML
	if s.mayKnowRelease(r) {
		spec = s.releaseSpec
	}
	// application/yaml is the registered media type for YAML (RFC 9512).
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// The body depends on the caller's bearer: no cache may hand one caller's
	// copy to another. Vary covers a proxy configured to override no-store.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", pushAuthHeader)
	_, _ = w.Write(spec)
}

// mayKnowRelease reports whether the gate-exempt spec may tell r's sender the
// exact release this hub runs. A hub with OIDC already shows it to everyone on
// /logged-out. A hub without OIDC has no public page that does, so there it
// takes a credential that names someone: the admin push token, a device token,
// or the attestor with an actor. The read token and the CIDR allowlist name
// nobody and do not count; those readers see the release in the gallery footer.
//
// The route skips the gate, so the gate's off switches are asked here: a
// disabled account, a revoked agent connection, or a store that cannot say is a
// no. As at the gate, asking records the use of a device or agent connection.
func (s *Server) mayKnowRelease(r *http.Request) bool {
	if s.oidcAuth != nil {
		return true
	}
	c, tok, _ := s.resolveClaims(r)
	if !c.Authenticated() {
		return false
	}
	if off, err := s.accountDisabled(c, tok, false, s.hasValidAttestor(r)); err != nil || off {
		return false
	}
	if a := s.agentActorOf(r, c, tok); a != nil {
		ok, err := s.admitAgent(*a)
		return err == nil && ok
	}
	return true
}
