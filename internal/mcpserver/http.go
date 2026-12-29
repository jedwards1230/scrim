package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/hostcheck"
)

// MCP endpoint and health paths served by the streamable-HTTP transport.
const (
	mcpPath    = "/mcp"
	healthPath = "/healthz"
)

// IsLoopbackAddr reports whether an http listen address (as passed to --http,
// e.g. "127.0.0.1:9000", "[::1]:9000", "localhost:9000") binds only a loopback
// interface. A bare port (":9000") binds every interface (net/http's
// zero-value behaviour) and is therefore treated as non-loopback — the case
// the --allow-lan gate exists to catch. No DNS lookups are performed: only
// literal loopback IPs and the "localhost" literal count as loopback, so an
// arbitrary hostname is conservatively treated as non-loopback (fail closed).
//
// A malformed address (net.SplitHostPort fails — e.g. a bare host with no
// port, an operator typo of "127.0.0.1" instead of "127.0.0.1:9000") is ALSO
// treated as non-loopback, never as loopback: naively re-parsing the whole
// string as a host would misclassify exactly that typo as loopback and
// silently skip the LAN gate, the opposite of fail-closed.
func IsLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return false // bare ":9000" binds every interface, not just loopback
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// newHTTPHandler builds the scrim MCP server and returns an http.Handler
// exposing it as a streamable-HTTP MCP endpoint at /mcp plus a GET /healthz
// liveness probe. It builds the server through the same seam NewServer uses, so
// the tool set (and thus behaviour) is identical to the stdio transport.
//
// When oauth is non-nil the endpoint becomes an RFC 9728 OAuth 2.0 protected
// resource: /mcp is wrapped with bearer validation + per-tool scope enforcement
// and the protected-resource metadata is served UNAUTHENTICATED at its
// well-known path. A nil oauth leaves the transport exactly as before (no
// bearer requirement, no metadata endpoint, and no caller identity).
//
// In hub mode the OAuth gate additionally gets an agentRegistrar, so a client
// whose token validates is registered with the hub AT CONNECT rather than on
// its first tool call (agentreg.go). Local mode has no remote hub and gets none.
//
// /mcp sits behind admission control (admission.go): a body cap, a body read
// deadline, and bounds on concurrent requests, on concurrent large ones, on
// concurrent file-tool calls and, with OAuth, per subject. subscriptions/listen
// streams, which clients hold open, are bounded apart from the rest. /healthz
// and the metadata endpoint are outside it.
//
// Without oauth nothing identifies a caller, so /mcp answers only requests made
// to a name of this machine (hostcheck, plus allowHosts) and none a browser sent
// for another site. With it, every request needs a bearer that no web page has.
//
// The handler is stateless: every POST gets a temporary session, no
// Mcp-Session-Id is issued, and GET/DELETE /mcp answer 405. go-sdk serves MCP
// 2026-07-28 over HTTP only in this mode, and a stateful handler rejects any
// call carrying the `_meta` io.modelcontextprotocol/protocolVersion key with
// -32022 -- which a forwarding proxy that speaks 2026-07-28 upstream sends even
// on a legacy session. Nothing here needs a session: scrim exposes tools and the
// fixed pages of its MCP Apps (no server->client requests; a subscriptions/listen
// is accepted, but neither list changes while it runs), and identity is
// resolved per request from the bearer (oauth.go).
func newHTTPHandler(cfg config.Config, ver string, hub *HubTarget, oauth *oauthValidator) http.Handler {
	return newHTTPHandlerWith(cfg, ver, hub, oauth, nil, defaultAdmissionLimits, nil)
}

// newHTTPHandlerWith is newHTTPHandler with the admission limits and the
// writer admission refusals are logged to (nil: not logged).
func newHTTPHandlerWith(cfg config.Config, ver string, hub *HubTarget, oauth *oauthValidator, allowHosts []string, limits admissionLimits, logTo io.Writer) http.Handler {
	srv, b := newServerWithBackend(cfg, ver, hub, nil)
	if hub != nil {
		// The callers' canvases are on the hub, never on this server's disk,
		// which they have no business reading.
		srv.RemoveTools("push")
	}
	adm := newAdmission(limits, logTo)
	// File tools take a heavy slot that is held until their response is
	// written (admission.go).
	srv.AddReceivingMiddleware(adm.heavyToolMiddleware)
	mux := http.NewServeMux()
	var mcpHandler http.Handler = mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv },
		// The SDK's own body cap, pinned to the one admission enforces so
		// the two cannot drift apart.
		// ownHostOnly replaces the SDK's Host check, which knows no allowed
		// names and covers only connections that arrive on loopback.
		&mcp.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: maxRPCBodyBytes, DisableLocalhostProtection: oauth == nil},
	)
	if oauth != nil {
		oauth.logTo = logTo
		// Hub mode only: let the OAuth gate register a newly-seen agent
		// connection with the hub the moment its token validates, instead of
		// leaving it invisible (and unrevokable) until its first tool call. In
		// local mode there is no remote hub, so the registrar stays nil and the
		// gate registers nothing.
		if hb, ok := b.(*hubBackend); ok {
			oauth.registrar = newAgentRegistrar(hb)
		}
		// The authoritative scope check: every message is re-checked against
		// the method and tool the SDK decoded, after the HTTP pre-check in
		// oauth.middleware (scopegate.go explains why both exist). Installed
		// only here, so stdio and an OAuth-off server are untouched.
		srv.AddReceivingMiddleware(scopeGateMiddleware)
		// The metadata endpoint is deliberately mounted OUTSIDE the bearer gate:
		// a client fetches it precisely because it holds no token yet.
		mux.HandleFunc("GET "+protectedResourceMetadataPath, oauth.handleMetadata)
		// Order: authenticate (headers only) -> per-subject limit ->
		// admission (slots, then the body read) -> scope pre-check -> SDK.
		// A request is authenticated before it takes a slot, and one account
		// cannot hold every slot. Listen streams go through the same steps
		// with limits of their own.
		checked := oauth.scopePrecheck(mcpHandler)
		mcpHandler = oauth.authenticate(splitListens(
			newListenLimiter(limits.wait, adm.log).wrap(adm.wrapListen(checked)),
			newSubjectLimiter(maxPerSubject, limits.wait, adm.log).wrap(adm.wrap(checked))))
	} else {
		mcpHandler = ownHostOnly(hostcheck.New(allowHosts), splitListens(adm.wrapListen(mcpHandler), adm.wrap(mcpHandler)))
	}
	mux.Handle(mcpPath, mcpHandler)
	mux.HandleFunc("GET "+healthPath, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	return mux
}

// ownHostOnly refuses requests that a web page may have caused: ones made to a
// name that is not this machine's, and ones a browser marks as cross-origin.
func ownHostOnly(hosts hostcheck.Hosts, next http.Handler) http.Handler {
	sameOrigin := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hosts.Allows(r.Host) {
			hostcheck.Refused(w, "--allow-host")
			return
		}
		if err := sameOrigin.Check(r); err != nil {
			http.Error(w, "forbidden: cross-origin request", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// newHTTPServer constructs the http.Server for the streamable-HTTP transport
// with timeouts tuned for the MCP streaming contract. It is a separate
// function so the timeout policy is unit-testable without binding a listener.
//
// Timeout rationale (satisfies gosec G112/G114 and blunts Slowloris):
//   - ReadHeaderTimeout (10s): bounds slow-header (Slowloris) attacks.
//   - ReadTimeout (60s): bounds the full request read. Streamable-HTTP MCP
//     requests are small JSON-RPC POST bodies (the handler is stateless, so
//     there is no GET listen stream), so 60s is generous headroom while still
//     adding resource-exhaustion protection.
//   - IdleTimeout (120s): bounds idle keep-alive connection reuse.
//   - WriteTimeout is intentionally LEFT AT 0 (unlimited): MCP streaming
//     responses have no upper bound on duration, so any finite WriteTimeout
//     would eventually truncate a long-lived stream mid-response. Do not set
//     it — that is not a bug to "fix".
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout deliberately omitted (0 = unlimited) — see doc comment.
	}
}

// withBindHost adds the name in addr, if any: clients use the name a server binds to.
func withBindHost(allowHosts []string, addr string) []string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return allowHosts
	}
	return append(slices.Clone(allowHosts), host)
}

// ServeHTTP builds the scrim MCP server and serves it over the streamable-HTTP
// transport on addr, blocking until ctx is cancelled. The MCP endpoint is
// mounted at /mcp and a GET /healthz liveness probe at /healthz. On ctx
// cancellation it shuts the server down gracefully with a short timeout.
//
// When oauth.Enabled() the endpoint is an RFC 9728 OAuth 2.0 protected resource
// (scrim#33): OIDC discovery runs HERE, before the listener binds, so a bad
// issuer fails fast and the "serving on ..." banner never prints for a server
// that can't validate tokens. An empty OAuthConfig leaves the transport
// unauthenticated as before -- the caller (cli.cmdMcp) still gates a
// non-loopback bind behind --allow-lan via IsLoopbackAddr, unless OAuth makes
// the endpoint authenticated. allowHosts are further names an unauthenticated
// endpoint answers to.
func ServeHTTP(ctx context.Context, addr string, cfg config.Config, ver string, hub *HubTarget, oauth OAuthConfig, allowHosts []string, stderr io.Writer) error {
	var validator *oauthValidator
	if oauth.Enabled() {
		v, err := newOAuthValidator(ctx, oauth)
		if err != nil {
			return fmt.Errorf("mcp http oauth: %w", err)
		}
		validator = v
		if stderr != nil {
			// Diagnostics only: the mode and metadata path, never the token,
			// issuer secret, or any request content.
			_, _ = fmt.Fprintf(stderr, "scrim mcp: OAuth protected-resource mode enabled (issuer discovered; metadata at %s)\n", protectedResourceMetadataPath)
		}
	}

	httpSrv := newHTTPServer(addr, newHTTPHandlerWith(cfg, ver, hub, validator, withBindHost(allowHosts, addr), defaultAdmissionLimits, stderr))

	// Bind synchronously up front so a bind failure (port in use, bad addr)
	// is returned to the caller BEFORE the "serving on ..." banner prints —
	// the banner must never claim success for a listener that never came up.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("mcp http listen on %s: %w", addr, err)
	}

	if stderr != nil {
		// Diagnostics only: the (now bound) address and endpoint paths, never
		// a URL, canvas content, or token.
		_, _ = fmt.Fprintf(stderr, "scrim mcp: serving streamable-HTTP on %s (MCP at %s, health at %s)\n",
			ln.Addr(), mcpPath, healthPath)
	}

	errCh := make(chan error, 1)
	go func() {
		err := httpSrv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("mcp http shutdown: %w", err)
		}
		return <-errCh
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("mcp http serve: %w", err)
		}
		return nil
	}
}
