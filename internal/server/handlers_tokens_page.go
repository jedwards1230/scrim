package server

import (
	_ "embed"
	"net/http"

	"github.com/jedwards1230/scrim/internal/version"
)

//go:embed templates/tokens.html.tmpl
var tokensTemplateSrc string

//go:embed templates/toolconns.html.tmpl
var toolConnsTemplateSrc string

var tokensTemplate = mustPageTemplate("tokens", toolConnsTemplateSrc+tokensTemplateSrc)

// tokensPageData is the devices-and-access page's render context. All three
// lists -- browser sign-ins (GET /api/sessions), agent connections
// (GET /api/agent-connections), and tokens (GET /api/tokens) -- are fetched
// client-side so sign-out/revoke/mint update in place without a full reload,
// the same fetch-driven pattern the gallery uses.
type tokensPageData struct {
	Version string
	// Account carries the header account menu (identity + Devices & access /
	// Log out), the same control the gallery and the canvas shell render.
	Account accountData
	// CanMint says whether this hub can mint from the browser at all: minting
	// is a step-up re-login, so it needs OIDC (see handlers_token_mint.go).
	CanMint bool
	// ToolConnections says whether the operator listed any tool servers.
	ToolConnections bool
}

// handleTokensPage serves GET /tokens (hub only): the server-rendered "devices
// & access" page -- an audit view of what currently has access, ordered by
// recency, with minting kept below it. It is a read like the index -- the gate
// already required an authenticated session (under OIDC) or a CIDR-allowed
// reader (otherwise) -- so it adds no auth of its own. Its inline JS drives the
// /api/sessions and /api/tokens JSON endpoints (list/sign-out, list/revoke);
// minting is a plain form POST to /tokens/mint, which re-authenticates the
// person at the IdP and shows the new secret once on the callback's own page
// (handlers_token_mint.go).
//
// The route keeps its /tokens path (existing links and bookmarks are
// unchanged). Browser sign-ins lead the page and are individually revocable
// (#145): they are server-side records now, so listing them promises a sign-out
// the server can actually honor -- which is the reverse of what this page said
// before the session registry existed. Agent connections (OAuth-authenticated
// MCP clients) sit between the sign-ins and the tokens, completing the set:
// every way something can reach these canvases is now on one page, and each is
// revocable there. What the agent section deliberately does NOT claim is
// IdP-side revocation -- see handleRevokeAgentConn.
func (s *Server) handleTokensPage(w http.ResponseWriter, r *http.Request) {
	data := tokensPageData{
		Version: version.Short(),
		Account: accountFrom(claimsFrom(r.Context())),
		CanMint: s.oidcAuth != nil,

		ToolConnections: s.tools != nil,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", shellCSP)
	w.Header().Set("Cache-Control", "no-store")
	if err := tokensTemplate.Execute(w, data); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}
