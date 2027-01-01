package server

import (
	"net/http"

	"github.com/jedwards1230/scrim/internal/oidc"
)

// routes builds the daemon's full HTTP handler: the index page, per-canvas
// static serving + SSE, and the /api/* control surface, wrapped with
// activity tracking.
func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", s.handleIndex)

	// The bare canvas prefix, with no id to serve, goes to the gallery (#30).
	// Both forms are exact-literal patterns ("/c" and, via {$}, "/c/"), so
	// ServeMux's most-specific-wins matching leaves every /c/{id} route below
	// -- the view, __events, and favicon alike -- untouched. Registering /c
	// itself also pre-empts the implicit 301 ServeMux would otherwise issue
	// from /c to /c/ once /c/ exists, keeping it a single hop.
	mux.HandleFunc("GET /c", s.handleCanvasIndexRedirect)
	mux.HandleFunc("GET /c/{$}", s.handleCanvasIndexRedirect)

	mux.HandleFunc("GET /c/{id}", s.handleCanvasRedirect)
	mux.HandleFunc("GET /c/{id}/__events", s.handleSSE)
	mux.HandleFunc("GET /c/{id}/favicon.ico", s.handleCanvasFavicon)

	// The canvas shell (#126) and the framed canvas beneath it. Exactly the
	// canvas ROOT ("/c/{id}/", the {$} exact-match pattern) renders scrim's own
	// chrome -- title bar + menu -- around a sandboxed iframe pointing at
	// "/c/{id}/__raw/{token}/" (#138: the token authorizes the opaque-origin
	// frame's cookie-less requests; see frames.go). Every deeper path outside
	// __raw is handleCanvas: served only under a CSP sandbox, with a browser's
	// page navigation redirected back into the shell (see handleCanvas).
	//
	// These patterns are more specific than the "/c/{id}/{rest...}" wildcard
	// below, so ServeMux picks them without any registration-order dependency,
	// and none collides with the exact "/c/{$}" gallery redirect above.
	//
	// __raw stays UNDER /c/ deliberately: the gates derive the canvas id from the
	// first segment after /c/ and check the frame token against exactly that
	// canvas, so a token can never be replayed against another canvas.
	//
	// "/c/{id}/__raw/" with no token is the pre-token form of the frame URL; it
	// redirects to the shell, which mints one.
	//
	// Known wrinkle: a canvas shipping a file or directory literally named
	// "__raw" at its root becomes unreachable, since "/c/{id}/__raw/..." is
	// claimed here. Harmless in practice (nothing scrim creates is named that),
	// recorded so a future reader isn't surprised by it.
	mux.HandleFunc("GET /c/{id}/{$}", s.handleCanvasShell)
	mux.HandleFunc("GET /c/{id}/"+framePathSegment+"/{$}", s.handleRawRootRedirect)
	mux.HandleFunc("GET /c/{id}/"+framePathSegment+"/{frame}/{rest...}", s.handleCanvasFrame)

	mux.HandleFunc("GET /c/{id}/{rest...}", s.handleCanvas)

	mux.HandleFunc("GET /api/status", s.handleAPIStatus)
	mux.HandleFunc("POST /api/canvases", s.handleCreateCanvas)
	mux.HandleFunc("GET /api/canvases", s.handleListCanvases)
	mux.HandleFunc("DELETE /api/canvases/{id}", s.handleDeleteCanvas)
	mux.HandleFunc("POST /api/stop", s.handleStop)

	// The push route only exists in hub mode -- registering it
	// unconditionally would give the default daemon a write surface it
	// never asked for and has no gate for.
	gate := s.withAuth
	if s.isHub() {
		mux.HandleFunc("POST /api/push/{id}", s.handlePush)
		mux.HandleFunc("PUT /api/push/{id}", s.handlePost)

		// Machine-API surface for a remote MCP client (see mcpserver's
		// hubBackend): per-file read/write and per-canvas snapshot control,
		// so a client with no shared disk can author canvas content over the
		// wire. All bearer-gated via withHubGate (reads included -- the push
		// token authorizes any method). Registered ONLY in hub mode so the
		// default daemon gets zero new surface (hub_test.go invariant).
		// Per-canvas machine-API reads are private-by-default enforced at the
		// gate (withHubGate resolves claims and checks identity.View for any
		// /api/canvases/{id}/… read under OIDC); writes are authorized there too
		// (admin push token, or a user token whose person may do that to the
		// canvas -- see serveWrite/userTokenMayWrite), so these handlers need no per-route
		// auth.
		mux.HandleFunc("GET /api/canvases/{id}/files", s.handleListCanvasFiles)
		mux.HandleFunc("GET /api/canvases/{id}/files/{path...}", s.handleReadCanvasFile)
		mux.HandleFunc("PUT /api/canvases/{id}/files/{path...}", s.handleWriteCanvasFile)
		// PATCH is non-GET/HEAD, so withHubGate already bearer-gates it like
		// every other machine-API write -- no extra gate code.
		mux.HandleFunc("PATCH /api/canvases/{id}/files/{path...}", s.handleEditCanvasFile)
		mux.HandleFunc("POST /api/canvases/{id}/copy", s.handleCopyCanvas)
		mux.HandleFunc("PATCH /api/canvases/{id}/labels", s.handleUpdateCanvasLabels)

		// Canvas storage (#200): the data a sandboxed canvas keeps through the
		// shell's scrim.storage bridge, and the machine API to a canvas's shared
		// data. Reads are gated like any per-canvas read; writes are authorized
		// in serveWrite (a browser session in its storage branch, the machine
		// plane by the usual write rule). See handlers_storage.go.
		mux.HandleFunc("GET /api/canvases/{id}/capabilities", s.handleCapabilities)
		mux.HandleFunc("GET /api/canvases/{id}/data/{scope}", s.storageRoute(s.handleListStorage))
		mux.HandleFunc("GET /api/canvases/{id}/data/{scope}/{key}", s.storageRoute(s.handleGetStorage))
		mux.HandleFunc("PUT /api/canvases/{id}/data/{scope}/{key}", s.storageRoute(s.handlePutStorage))
		mux.HandleFunc("DELETE /api/canvases/{id}/data/{scope}/{key}", s.storageRoute(s.handleDeleteStorage))
		// A framed canvas's localStorage: see handlers_local.go.
		mux.HandleFunc("POST /api/canvases/{id}/data/"+localScope, s.handleSaveLocalStorage)
		mux.HandleFunc("GET /c/{id}/"+framePathSegment+"/{frame}/"+frameLocalPath, s.handleFrameLocalStorage)
		// An operator restriction must not prevent removal of private data.
		mux.HandleFunc("DELETE /api/canvases/{id}/data/viewers", s.handlePurgeViewerStorage)
		if s.HubMode() == HubModeAccounts {
			s.registerCanvasCollections(mux)
			s.registerCanvasUploads(mux)
		}

		// Per-canvas sharing grants (#52). GET is a read (visibility-gated like
		// any other per-canvas read); POST/DELETE are writes authorized in
		// withHubGate (owner/admin/forwarded actor/owning session or device).
		s.registerFeedback(mux)

		mux.HandleFunc("GET /api/canvases/{id}/grants", s.handleListGrants)
		mux.HandleFunc("POST /api/canvases/{id}/grants", s.handleCreateGrant)
		mux.HandleFunc("DELETE /api/canvases/{id}/grants/{grantRef}", s.handleDeleteGrant)

		// Recently deleted (handlers_trash.go). The gate leaves who may see an
		// item to the handlers, and keeps agents from removing one for good.
		mux.HandleFunc("GET "+deletedPath, s.handleListDeleted)
		mux.HandleFunc("POST "+deletedPath+"/{item}/restore", s.handleRestoreDeleted)
		mux.HandleFunc("DELETE "+deletedPath+"/{item}", s.handlePurgeDeleted)

		// Ownership recovery (#192): the admin moves one canvas to an account
		// (transfer), or every admin-owned canvas to the configured operator
		// account (the operator migration). Bare admin push token only: the
		// gate refuses every other credential (serveWrite) and the handlers
		// check again.
		mux.HandleFunc("POST /api/canvases/{id}/transfer", s.handleTransferCanvas)
		mux.HandleFunc("POST "+operatorMigrationPath, s.handleOperatorMigration)
		// The identity migration (#208): records the account subject behind
		// every address on disk. Same credential rule as the two above.
		mux.HandleFunc("POST "+identityMigrationPath, s.handleIdentityMigration)

		// User-token management (#50). Hub-only. DELETE is authorized in
		// withHubGate for a browser session (or admin); POST is the admin's
		// mint, refused on an Accounts hub (#192: devices come from the person);
		// GET lists the caller's own tokens. Raw secrets are returned only
		// once, by POST.
		mux.HandleFunc("POST /api/tokens", s.handleCreateToken)
		mux.HandleFunc("GET /api/tokens", s.handleListTokens)
		mux.HandleFunc("DELETE /api/tokens/{id}", s.handleRevokeToken)

		// Browser-session management (#145). Same plane as /api/tokens: GET
		// lists the caller's own sign-ins, DELETE ends one of them (authorized
		// in withHubGate for a browser session only -- a user token or the
		// machine plane gets 403). Registered unconditionally in hub mode like
		// the token routes; with no OIDC configured there are simply no
		// sessions to list.
		mux.HandleFunc("GET /api/sessions", s.handleListSessions)
		mux.HandleFunc("DELETE /api/sessions/{id}", s.handleRevokeSession)

		// Agent-connection management: the third thing that can reach a
		// principal's canvases (after a browser session and a user token) -- an
		// OAuth-authenticated MCP client arriving on the forwarded-actor plane.
		// Same session-only plane as the two routes above; revoking one blocks
		// that client at the hub gate on its very next request.
		mux.HandleFunc("GET "+agentConnsPath, s.handleListAgentConns)
		mux.HandleFunc("DELETE "+agentConnsPath+"/{id}", s.handleRevokeAgentConn)
		mux.HandleFunc("POST "+agentConnsPath+"/{id}/restore", s.handleRestoreAgentConn)

		// Principal autocomplete (#53): the share dialog's grantee suggestions,
		// from the principal registry. A session-gated read (general non-canvas
		// read at the gate).
		mux.HandleFunc("GET /api/principals", s.handlePrincipals)

		// The presenting bearer, described (GET whoami) or revoked by itself
		// (POST logout) -- `scrim whoami` / `scrim logout` (#189). Bearer plane
		// only: the gate admits a device token (and the admin push token, which
		// whoami names and logout refuses) on Open and Accounts hubs alike.
		mux.HandleFunc("GET "+whoamiPath, s.handleWhoami)
		mux.HandleFunc("POST "+deviceLogoutPath, s.handleDeviceLogout)

		// The account record's admin surface: list accounts and flip the
		// hub-side disable switch. Admin push token only (the handlers check);
		// every other credential is refused.
		mux.HandleFunc("GET "+accountsPath, s.handleListAccounts)
		mux.HandleFunc("PATCH "+accountsPath+"/{sub}", s.handlePatchAccount)

		// The my-tokens management page (#53): a server-rendered HTML page that
		// drives the /api/tokens JSON endpoints from the browser. A read like the
		// index, so the gate lets an authenticated session (or a CIDR-allowed
		// non-OIDC reader) reach it; it is NOT part of the machine API (an HTML
		// page, like the index, so it stays out of api/openapi.yaml).
		mux.HandleFunc("GET /tokens", s.handleTokensPage)
		if s.oidcAuth != nil { // without sign-in, nobody owns anything in a browser
			mux.HandleFunc("GET /deleted", s.handleDeletedPage)
		}
		// One saved version of a canvas, for its editors. Like __raw, the
		// segment shadows a canvas file of that name.
		mux.HandleFunc("GET /c/{id}/"+historyPathSegment+"/{name}", s.handleHistoryPage)
		mux.HandleFunc("GET /api/canvases/{id}/snapshots", s.handleListSnapshots)
		mux.HandleFunc("GET /api/canvases/{id}/snapshots/{name}/files/{path...}", s.handleReadSnapshotFile)
		mux.HandleFunc("POST /api/canvases/{id}/snapshots", s.handleCreateSnapshot)
		mux.HandleFunc("POST /api/canvases/{id}/snapshots/{name}/revert", s.handleRevertSnapshot)

		// The machine API's own contract, served so standard OpenAPI tooling can
		// consume it from a live hub. Hub-only like the routes it documents; the
		// default daemon never serves it (hub_test.go invariant). Gate-exempt in
		// withHubGate -- the spec is public and must be fetchable without a token.
		mux.HandleFunc("GET "+openAPISpecPath, s.handleOpenAPISpec)

		// A dependency-free liveness/readiness probe for orchestrators (e.g.
		// kubelet). Hub-only like the machine API it fronts, and gate-exempt in
		// withHubGate (exact match) so a cookie-less probe gets a 200 rather than
		// the 401 an OIDC read gate would otherwise return (#47).
		mux.HandleFunc("GET "+healthzPath, s.handleHealthz)
		// The readiness probe: 503 while a state store the hub fails closed on
		// cannot be read (handlers_readyz.go). Hub-only and gate-exempt like
		// /healthz.
		mux.HandleFunc("GET "+readyzPath, s.handleReadyz)

		// What the hub's pages measured (telemetry.go), only where the operator
		// asked for it.
		if s.telemetry.Browser() {
			mux.HandleFunc("POST "+telemetryPath, s.handleBrowserTelemetry)
		}

		gate = s.withHubGate

		// The OIDC login routes exist only when a hub was started with OIDC
		// configured. They must be reachable WITHOUT a session (that is how a
		// user logs in), so withHubGate exempts exactly these three paths (see
		// isAuthPath -- an exact match, deliberately not an "/auth/" prefix);
		// registering them only here keeps that exemption inert for a non-OIDC
		// hub, where the paths simply 404.
		if s.oidcAuth != nil {
			login := s.oidcAuth.HandleLogin
			if s.tools != nil {
				login = s.handleToolLogin
			}
			mux.HandleFunc("GET "+oidc.LoginPath, login)
			mux.HandleFunc("GET "+oidc.CallbackPath, s.oidcAuth.HandleCallback)
			// Logout is POST-only: a plain GET logout is CSRF-able (any page
			// could force a logout via an <img>/link), so the mux answers a GET
			// with 405. isAuthPath still exempts the path (it matches by path,
			// method-agnostic), so the POST reaches the handler.
			logout := s.oidcAuth.HandleLogout
			if s.tools != nil {
				s.registerToolConns(mux)
				s.registerPageTools(mux)
				mux.HandleFunc("GET "+connectedServersPath, s.handleConnectedServers)
				logout = s.handleToolLogout
			}
			mux.HandleFunc("POST "+oidc.LogoutPath, logout)

			// The post-logout landing page. Registered only alongside the OIDC
			// routes because it exists to be the IdP's post_logout_redirect_uri
			// -- on a non-OIDC hub there is no logout round-trip to land from,
			// so the path simply 404s and its gate exemption stays inert.
			// Gate-exempt in withHubGate (exact match): a visitor arriving here
			// has just had their session destroyed, so gating it would redirect
			// them back into the login flow and defeat the purpose.
			mux.HandleFunc("GET "+loggedOutPath, s.handleLoggedOut)

			// The markdown editor. Editing takes a signed-in person, so a hub
			// without accounts doesn't have it.
			mux.HandleFunc("GET "+editorPathPrefix+"{hash}", s.handleEditorPage)

			// Minting a user token from the browser. Not a JSON endpoint: the
			// Devices & access page's mint form posts here, and the handler
			// answers with a redirect to the IdP for a step-up re-login; the
			// token is minted in the callback that completes it (see
			// handlers_token_mint.go). OIDC-only, since a step-up needs an IdP.
			// Authorized in withHubGate for a browser session only.
			mux.HandleFunc("POST "+tokenMintPath, s.handleBeginTokenMint)

			// `scrim login` (#189): the confirmation page and its Continue (which
			// starts a fresh IdP login), and the CLI's code-for-token exchange.
			// OIDC-only -- there is no person to sign in without an IdP -- and
			// gate-exempt by exact match (isCLILoginPath): the browser arriving
			// here may have no session, and the CLI has no credential yet.
			mux.HandleFunc("GET "+cliLoginPath, s.handleCLILoginPage)
			mux.HandleFunc("POST "+cliLoginPath, s.handleCLILoginStart)
			mux.HandleFunc("POST "+cliTokenPath, s.handleCLIToken)
		}
	}

	handler := s.withTelemetry(mux, gate(s.withActivity(mux)))
	if s.isHub() {
		handler = withWebKitHold(handler) // outside the telemetry, which times the hub's own work
	}
	return withSecurityHeaders(handler)
}

// withSecurityHeaders sets response headers that apply to every request
// regardless of outcome -- including a 401 from withAuth or a 302 from its
// token-redirect, neither of which reach the mux's own handlers -- so it
// wraps outermost. Referrer-Policy: no-referrer keeps the current URL (and,
// before a redirect strips it, the capability token riding in its query
// string) from ever being sent to a destination this page might link out
// to.
func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// withActivity marks the server as active on every request. SSE
// connections additionally mark activity again on disconnect (see
// handleSSE) so the idle clock restarts from the moment the connection
// actually closes, not from when it was opened.
func (s *Server) withActivity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.activity.touch()
		next.ServeHTTP(w, r)
	})
}
