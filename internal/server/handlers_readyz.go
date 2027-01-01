package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/toolconn"
)

// readyzPath is the readiness probe (hub mode only). Like healthzPath it is the
// one constant the mux registration (routes.go) and the gate exemption
// (hubgate.go) both reference.
const readyzPath = "/readyz"

// storeLogInterval is how often a hub logs each state store it still cannot
// read. NewHub logs a broken store once at startup; without a reminder, an
// operator who missed that line sees only 503s afterwards.
const storeLogInterval = 5 * time.Minute

// readyzCacheTTL is how long /readyz reuses its last store check. The route is
// unauthenticated, and while tokens.json is broken each check re-reads and
// re-parses it under the device store's lock, which every device bearer's
// authentication waits on. Caching bounds that to one check per TTL however
// often /readyz is called, and a restored store still reads as ready within it.
const readyzCacheTTL = 2 * time.Second

// readyzCache holds the last /readyz store check.
type readyzCache struct {
	ttl    time.Duration
	mu     sync.Mutex
	at     time.Time
	broken []storeFailure
}

// get returns the cached check while it is younger than ttl, else runs check
// and caches its result. Concurrent callers wait on one check rather than
// each running their own.
func (c *readyzCache) get(check func() []storeFailure) []storeFailure {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.at.IsZero() || time.Since(c.at) >= c.ttl {
		c.broken = check()
		c.at = time.Now()
	}
	return c.broken
}

// storeCheck is one fail-closed state store the hub depends on: its file name
// under the meta dir, which is what an operator restores, and its current
// load error (nil when readable).
type storeCheck struct {
	name string
	err  func() error
}

// storeChecks lists the hub's fail-closed stores. Each one, when its file
// exists but cannot be read or parsed, errors every operation, and the gate
// answers 503 to every request that needs it. The browser-session registry
// exists only on an OIDC hub. Canvas storage (canvasdata) is not listed: it
// fails closed per canvas, never for the hub as a whole.
func (s *Server) storeChecks() []storeCheck {
	checks := []storeCheck{
		{"accounts.json", s.accounts.Err},
		{"tokens.json", s.devices.Err},
		{"agent-connections.json", s.agents.Err},
		{pageToolsFile, s.pageTools.Err},
	}
	if s.sessions != nil {
		checks = append(checks, storeCheck{"sessions.json", s.sessions.Err})
	}
	if s.tools != nil {
		checks = append(checks,
			storeCheck{toolconn.FileName, s.tools.GrantErr},
			storeCheck{toolconn.RegistryFileName, s.tools.RegistryErr},
		)
	}
	return checks
}

// brokenStores returns the stores that cannot be read, each with its error.
// The device store retries its load on every call, so a restored tokens.json
// reads as healthy again without a restart; the others keep their startup
// error until the hub restarts.
func (s *Server) brokenStores() []storeFailure {
	var out []storeFailure
	for _, c := range s.storeChecks() {
		if err := c.err(); err != nil {
			out = append(out, storeFailure{name: c.name, err: err})
		}
	}
	return out
}

type storeFailure struct {
	name string
	err  error
}

// readyzResponse is the /readyz body. FailedStores names the unreadable stores
// by file name and nothing else: no error text, path or contents, since the
// route is unauthenticated.
type readyzResponse struct {
	Status       string   `json:"status"`
	FailedStores []string `json:"failed_stores,omitempty"`
}

// handleReadyz serves GET /readyz (hub mode only): 200 when every state store
// the hub depends on is readable, else 503 naming the stores that are not.
// /healthz stays the liveness probe and stays 200: restarting the pod does not
// repair a corrupt file, and the bare admin push token still works on a hub
// with a broken store, which is how an operator recovers it (docs/hub.md).
// Gate-exempt like /healthz, so a probe needs no credential; the store check
// is cached for readyzCacheTTL, since anyone who can reach the hub can call it.
func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	resp := readyzResponse{Status: "ready"}
	status := http.StatusOK
	if broken := s.hubCfg.readyz.get(s.brokenStores); len(broken) > 0 {
		resp.Status = "unavailable"
		for _, b := range broken {
			resp.FailedStores = append(resp.FailedStores, b.name)
		}
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

// logBrokenStores logs every unreadable store once per interval until ctx
// ends, so a hub failing closed keeps saying why in its log.
func (s *Server) logBrokenStores(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			for _, b := range s.brokenStores() {
				logging.Error(logging.CategoryAuth, fmt.Errorf("state store %s is still unreadable; the hub refuses every request that needs it (see docs/hub.md, Recovering a corrupt store): %w", b.name, b.err))
			}
		}
	}
}
