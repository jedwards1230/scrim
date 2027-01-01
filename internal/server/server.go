// Package server implements the scrim daemon's HTTP server: static canvas
// serving with SSE live-reload injection, the per-canvas SSE endpoint, the
// index page, the /api/* control surface, and the idle reaper. It also
// implements hub mode on the same engine: the push endpoint and its tar
// extraction, the bearer/CIDR/OIDC gate, the machine API, the whole identity
// plane (ownership, sharing grants, canvas transfer and the operator migration, device tokens, the principal
// directory), the served OpenAPI spec, and healthz -- all registered only for
// a Server built via NewHub.
package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/agentconn"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/canvasuploads"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/mdns"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/principal"
	"github.com/jedwards1230/scrim/internal/session"
	"github.com/jedwards1230/scrim/internal/state"
	"github.com/jedwards1230/scrim/internal/telemetry"
	"github.com/jedwards1230/scrim/internal/toolconn"
	"github.com/jedwards1230/scrim/internal/version"
)

// Server is the scrim daemon's HTTP server plus its supporting lifecycle
// state (SSE hub, filesystem watcher, activity tracking, idle reaper).
type Server struct {
	cfg         config.Config
	canvasesDir string
	metaDir     string
	startedAt   time.Time

	hub      *hub
	activity *activityTracker

	// frames holds the live frame tokens the canvas shell mints for its
	// sandboxed iframe (see frames.go). Present in every mode: the local daemon
	// frames canvases exactly like a hub does.
	frames *frameStore

	// render bounds the work rendered file and markdown pages may take.
	render *renderLimits

	stopCh   chan struct{}
	stopOnce sync.Once

	port  int    // actual bound port, set once in Run before any handler starts
	token string // capability token; empty when cfg.NoAuth is set, set once in Run

	// hubCfg is non-nil only for a server constructed via NewHub: it carries
	// the push/read tokens and the parsed read-CIDR allowlist that
	// distinguish hub mode (see routes.go and hubgate.go). It is nil for the
	// default daemon (server.New), which is what routes() and withHubGate's
	// callers use as the hub-mode discriminator instead of a separate bool.
	hubCfg *hubConfig

	// releaseSpec is the OpenAPI document labeled with this build's release (the
	// embedded document itself when the build is not a release). Built once, in
	// NewHub; the default daemon does not serve the spec and leaves it nil.
	releaseSpec []byte

	// oidcAuth is non-nil only for a hub started with OIDC configured (see
	// NewHub). When set, it becomes the hub read gate -- reads require a valid
	// OIDC session cookie instead of the CIDR/read-token check -- and the
	// /auth/* login routes are registered. Always nil for the default daemon
	// and for a hub with no OIDC config, so the fail-closed/opt-in contract is
	// a simple nil check.
	oidcAuth *oidc.Authenticator

	// principals is the hub's lazily-populated principal registry, fed on
	// login, from verified forwarded actors, and from grant targets.
	// Display/autocomplete only -- enforcement NEVER reads it. Non-nil only for
	// a hub (set in NewHub); the default daemon leaves it nil.
	principals *principal.Registry

	// devices is the hub's device store (internal/device): a bearer that isn't
	// the admin push token is authenticated here and, when it names a live
	// device, acts AS that device's owner (owner attribution + owner-only
	// writes). Non-nil only for a hub (set in NewHub); the default daemon
	// leaves it nil.
	devices *device.Store

	// sessions is the hub's server-side registry of browser sign-ins: what
	// makes an OIDC session listable on the devices page and revocable before
	// its cookie expires. Non-nil only for a hub started WITH OIDC (set in
	// NewHub, alongside oidcAuth) -- without OIDC there are no sessions to
	// record. The admin push-token path deliberately never consults it, so a
	// broken registry leaves the machine plane (and hub recovery) untouched.
	sessions *session.Store

	// tools holds people's logins to remote MCP servers (toolconns.go). Non-nil
	// only for an Accounts hub whose operator listed such servers.
	tools *toolconn.Manager
	// pageTools holds who allowed which canvas to use them, and which canvases
	// are blocked (pagetools.go). Non-nil on every hub: a canvas stays blocked
	// also once the operator lists no tool servers any more.
	pageTools      *pageToolStore
	pageToolLimits pageToolLimits

	// agents is the hub's registry of agent connections: the OAuth-authenticated
	// MCP clients that reach a principal's canvases through scrim mcp's
	// forwarded-actor plane. It is what makes such a connection listable on the
	// devices page and blockable at the gate, since those requests carry no
	// session and no user token. Non-nil only for a hub (set in NewHub) -- the
	// default daemon has no forwarded actors at all. The BARE admin push token
	// (no actor headers) never consults it, so it stays the recovery path.
	agents *agentconn.Store

	// canvasData is the per-canvas key/value store behind the shell's
	// scrim.storage bridge and the /api/canvases/{id}/data machine API (#200).
	// Non-nil only for a hub (set in NewHub): the default daemon has no storage
	// routes and frames canvases without the storage client.
	canvasData        canvasdata.Provider
	canvasUploadsOnce sync.Once
	canvasUploads     *canvasuploads.Store
	// storageLimiter rate-limits storage requests per (caller, canvas), and
	// storageCanvasLimiter per canvas across all callers. Hub-only, like
	// canvasData.
	storageLimiter *rateLimiter
	// publicOrigin is the hub's external origin (scheme://host:port), taken
	// from the OIDC redirect URL; "" without OIDC. See sameOrigin.
	publicOrigin         string
	storageCanvasLimiter *rateLimiter
	// localSaves counts the localStorage saves each viewer has under way.
	localSaves saveSlots
	// storageBridgeKey keys the per-frame storage bridge nonce (see
	// storageBridgeNonce). Random per process, hub-only, never persisted.
	storageBridgeKey []byte

	// trash is Recently deleted (trash.go). Non-nil only for a hub: the default
	// daemon deletes at once.
	trash *trashStore

	// accounts is the hub's AUTHORITATIVE per-person account record, keyed on
	// the IdP subject: created and refreshed at each OIDC login, and carrying
	// the admin-set disabled flag the gate refuses on (admitAccount). Non-nil
	// only for a hub (set in NewHub); the default daemon leaves it nil and so
	// gains no behavior from it. The bare admin push token never consults it,
	// which keeps that token the recovery path when the file is corrupt.
	accounts *account.Store

	// cliCodes holds the pending `scrim login` authorization codes
	// (handlers_cli_login.go): in memory, single-use, a minute each. Used only
	// on a hub with OIDC; its zero value is ready, and the default daemon never
	// touches it.
	cliCodes cliCodeStore

	// telemetry sends metrics and traces to the operator's collector
	// (telemetry.go). Nil, which does nothing, unless HubOptions asks for it;
	// always nil for the default daemon.
	telemetry        *telemetry.Telemetry
	telemetryLimiter *rateLimiter
}

// New returns a Server configured from cfg. Call Run to start it.
func New(cfg config.Config) *Server {
	return &Server{
		cfg:         cfg,
		canvasesDir: cfg.CanvasesDir(),
		metaDir:     cfg.MetaDir(),
		startedAt:   time.Now(),
		hub:         newHub(),
		frames:      newFrameStore(),
		render:      newRenderLimits(),
		activity:    newActivityTracker(),
		stopCh:      make(chan struct{}),
		port:        cfg.Port,
	}
}

// isHub reports whether this Server was constructed via NewHub.
func (s *Server) isHub() bool { return s.hubCfg != nil }

// Handler returns the server's fully-wrapped HTTP handler (routes plus the
// auth/hub gate and security headers) -- the identical handler Run builds and
// serves. It is exposed for in-process use (tests, embedding a hub behind
// another server) and does NOT start the filesystem watcher, idle reaper, or
// permission hardening: callers that want the full daemon lifecycle use Run
// instead. It does not widen the hub-mode surface -- a default-mode server's
// Handler registers no hub routes, exactly as routes() always has.
func (s *Server) Handler() http.Handler { return s.routes() }

// Run starts the HTTP server, filesystem watcher, and idle reaper, and
// blocks until the daemon is asked to stop: via ctx being canceled (e.g. a
// signal), the /api/stop handler, or the idle reaper. It always cleans up
// the state file before returning.
func (s *Server) Run(ctx context.Context) error {
	if s.sessions != nil {
		// Runs after the HTTP server has stopped, however Run ends.
		defer func() {
			if err := s.sessions.Close(); err != nil {
				logging.Error(logging.CategoryAuth, err)
			}
		}()
	}
	// HardenPermissions tightens s.cfg.Dir (and any preexisting state/log
	// file under it) to owner-only before anything else touches the
	// filesystem, so a directory created by an older scrim version -- or by
	// hand -- doesn't stay world-readable just because this daemon didn't
	// create it itself.
	if err := s.cfg.HardenPermissions(); err != nil {
		return fmt.Errorf("hardening scrim dir permissions: %w", err)
	}
	if err := os.MkdirAll(s.canvasesDir, 0o755); err != nil { //nolint:gosec // canvases dir is a user-owned working directory; its parent (s.cfg.Dir) is already owner-only
		return fmt.Errorf("creating canvases dir: %w", err)
	}

	listener, err := net.Listen("tcp", net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port)))
	if err != nil {
		return fmt.Errorf("binding %s:%d: %w", s.cfg.Host, s.cfg.Port, err)
	}
	if tcpAddr, ok := listener.Addr().(*net.TCPAddr); ok {
		s.port = tcpAddr.Port
	}

	var token string
	if !s.cfg.NoAuth {
		var err error
		token, err = state.NewToken()
		if err != nil {
			_ = listener.Close()
			return err
		}
	}
	s.token = token

	st := &state.State{
		PID:       os.Getpid(),
		Host:      s.cfg.Host,
		Port:      s.port,
		Token:     token,
		NoAuth:    s.cfg.NoAuth,
		NoMDNS:    s.cfg.NoMDNS,
		Version:   version.Short(),
		StartedAt: s.startedAt,
	}
	if err := state.Save(s.cfg.StateFilePath(), st); err != nil {
		_ = listener.Close()
		return err
	}

	watcher, err := newCanvasWatcher(s.canvasesDir, defaultDebounce, s.hub.broadcast)
	if err != nil {
		_ = listener.Close()
		_ = state.Remove(s.cfg.StateFilePath())
		return err
	}
	defer watcher.Close() //nolint:errcheck // best-effort cleanup on shutdown

	// mDNS advertisement is a discovery aid, not a functional requirement,
	// and it's only meaningful when something on the LAN could actually
	// reach this daemon (see mdns.IsLoopbackHost) and the daemon hasn't
	// opted out of it entirely (--no-mdns / s.cfg.NoMDNS). A bind failure
	// (e.g. no multicast support in this environment) is logged and
	// otherwise ignored rather than treated as fatal to the daemon.
	// mdnsAdv.Stop is nil-safe, so it's deferred unconditionally and
	// withdraws the advertisement on every exit path below -- graceful
	// stop, idle reap, and the http-server-error path alike.
	mdnsAdv, mdnsErr := mdns.MaybeStart(s.cfg.Host, s.port, s.cfg.NoMDNS)
	if mdnsErr != nil {
		logging.Error(logging.CategoryMDNS, fmt.Errorf("not advertising %s: %w", mdns.ServiceHost, mdnsErr))
	}
	defer func() { _ = mdnsAdv.Stop() }()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go s.reap(runCtx)
	if s.isHub() {
		// A hub keeps logging a state store it cannot read (handlers_readyz.go).
		// Run waits for the logger to stop, so no line lands after it returns.
		logDone := make(chan struct{})
		go func() {
			defer close(logDone)
			s.logBrokenStores(runCtx, s.hubCfg.storeLogEvery)
		}()
		defer func() {
			cancel()
			<-logDone
		}()
	}
	if s.trash != nil {
		trashDone := make(chan struct{})
		go func() {
			defer close(trashDone)
			s.runTrash(runCtx, trashSweepInterval)
		}()
		defer func() {
			cancel()
			<-trashDone
		}()
	}
	if s.pageTools != nil {
		// Stopped after the HTTP server, whose last requests may change them.
		saved := make(chan struct{})
		saveCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
		go func() {
			defer close(saved)
			s.pageTools.run(saveCtx)
		}()
		defer func() {
			stop()
			<-saved
		}()
	}
	if s.tools != nil {
		defer logging.CaptureStd(logging.CategoryHTTP)()
		// Stopped after the HTTP server, so what the last requests began can end.
		toolsDone := make(chan struct{})
		toolsCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
		go func() {
			defer close(toolsDone)
			s.tools.Run(toolsCtx)
		}()
		defer func() {
			stop()
			<-toolsDone
		}()
	}
	if s.telemetry != nil {
		// Stopped after the HTTP server, so the last requests are in it.
		sent := make(chan struct{})
		telemetryCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
		go func() {
			defer close(sent)
			s.telemetry.Run(telemetryCtx)
		}()
		defer func() {
			stop()
			<-sent
		}()
	}

	httpServer := s.newHTTPServer(s.routes())
	serveErrCh := make(chan error, 1)
	go func() { serveErrCh <- httpServer.Serve(listener) }()

	select {
	case <-ctx.Done():
	case <-s.stopCh:
	case serveErr := <-serveErrCh:
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			_ = state.Remove(s.cfg.StateFilePath())
			return fmt.Errorf("http server: %w", serveErr)
		}
	}

	// Whichever case unblocked the select above, every open SSE connection
	// must be told to return before http.Server.Shutdown below waits on
	// in-flight handlers -- otherwise a browser tab left open on a canvas
	// blocks shutdown for up to the timeout, exactly like issue #11. The
	// stopCh path already calls this via initiateShutdown, but ctx.Done()
	// (an OS signal via signal.NotifyContext in cli/serve.go) and the
	// serveErrCh path do not, so it's called unconditionally here;
	// hub.closeAll is sync.Once-guarded, so a repeat call is a no-op.
	s.hub.closeAll()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	_ = httpServer.Shutdown(shutdownCtx)

	return state.Remove(s.cfg.StateFilePath())
}

// newHTTPServer builds the http.Server Run serves, with a timeout policy that
// differs by mode. It is a separate method so that policy is unit-testable
// without binding a listener (mirrors mcpserver.newHTTPServer).
//
// Both modes set ReadHeaderTimeout (10s, bounds slow-header Slowloris) and
// route net/http's internal errors through scrim's scrubbed logging surface
// (never a raw request path/query/token).
//
// Hub mode ADDS ReadTimeout (60s) and IdleTimeout (120s), matching
// mcpserver's streamable-HTTP server. A hub binds 0.0.0.0, so without a full
// ReadTimeout a slow-trickle request body under the 50 MiB push cap would pin
// a connection+goroutine indefinitely. ReadTimeout is confirmed SAFE for the
// /c/<id>/__events SSE endpoint on the go.mod Go version: nothing reads the
// connection while the handler streams the response, so the read deadline
// never fires mid-stream (empirically, an SSE stream under ReadTimeout=2s kept
// delivering for 6s+). This is the same rationale mcpserver relies on to run
// ReadTimeout alongside its server→client SSE listen stream.
//
// WriteTimeout is intentionally left at 0 (unlimited) in BOTH modes: an SSE
// response has no upper bound on duration, so any finite WriteTimeout would
// eventually truncate a live-reload stream mid-response. Do not set it -- that
// is not a bug to "fix".
//
// The local daemon (server.New) is deliberately left with ReadHeaderTimeout
// only -- no ReadTimeout, no IdleTimeout -- so hub mode adds zero behavior to
// it, preserving the hub_test.go hard invariant.
func (s *Server) newHTTPServer(handler http.Handler) *http.Server {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// Left nil, net/http falls back to its own package-level logger
		// (straight to os.Stderr) for things like malformed requests or a
		// panic recovered inside a handler -- bypassing scrim's logging
		// policy (never a raw request path/query/token) entirely. Routing
		// it through logging.StdLogger applies the same scrubbing as every
		// other log call site in this package.
		ErrorLog: logging.StdLogger(logging.CategoryHTTP),
	}
	if s.isHub() {
		srv.ReadTimeout = 60 * time.Second
		srv.IdleTimeout = 120 * time.Second
	}
	return srv
}

// initiateShutdown asks Run to stop, exactly once. Safe to call from
// multiple goroutines (the /api/stop handler and the idle reaper both call
// it). It also tells every open SSE connection to return promptly, so
// http.Server.Shutdown in Run doesn't sit blocked waiting on a long-lived
// handler that has no reason to return on its own (e.g. a browser tab left
// open on a canvas) -- see hub.closeAll.
func (s *Server) initiateShutdown() {
	s.stopOnce.Do(func() {
		s.hub.closeAll()
		close(s.stopCh)
	})
}

func (s *Server) reap(ctx context.Context) {
	if s.cfg.IdleTimeout <= 0 {
		// Reaping is disabled entirely; never start a ticker that can only
		// ever wake up to find shouldReap false.
		return
	}
	ticker := time.NewTicker(reapCheckInterval(s.cfg.IdleTimeout))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if shouldReap(time.Now(), s.activity.last(), s.cfg.IdleTimeout, s.hub.clientCount()) {
				s.initiateShutdown()
				return
			}
		}
	}
}

// activityTracker records the last time any HTTP request (including an SSE
// connection's open and close) touched the server.
type activityTracker struct {
	mu     sync.Mutex
	lastAt time.Time
}

func newActivityTracker() *activityTracker {
	return &activityTracker{lastAt: time.Now()}
}

func (a *activityTracker) touch() {
	a.mu.Lock()
	a.lastAt = time.Now()
	a.mu.Unlock()
}

func (a *activityTracker) last() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastAt
}
