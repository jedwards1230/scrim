package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jedwards1230/scrim/api"
	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/agentconn"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/keylock"
	"github.com/jedwards1230/scrim/internal/logging"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/principal"
	"github.com/jedwards1230/scrim/internal/session"
	"github.com/jedwards1230/scrim/internal/telemetry"
	"github.com/jedwards1230/scrim/internal/toolconn"
	"github.com/jedwards1230/scrim/internal/version"
)

// HubOptions configures a Server constructed via NewHub -- the hub-specific
// write/read gate that replaces the default daemon's capability-token
// middleware (see withHubGate in hubgate.go). It has no default-daemon
// equivalent; server.New (the default daemon constructor) never sees it.
type HubOptions struct {
	// DisableCapabilities restricts optional hub features globally or for a canvas (name@id).
	DisableCapabilities []string
	// PushToken is the hub's admin/bootstrap bearer: it authorizes ANY
	// request, reads included, is the ONLY credential POST /api/stop
	// accepts, and is the machine-plane fallback for every write no user
	// bearer token or browser session covers (see serveWrite in
	// hubgate.go). Required -- NewHub fails closed if it's empty.
	PushToken string
	// AttestorToken, if non-empty, is the attestor credential: the bearer
	// scrim-mcp presents to say "this request is on behalf of the person in
	// these X-Scrim-Actor-* headers". It is honored ONLY together with a
	// complete actor (subject and email), acts exactly as that person, and is
	// never admin -- a bare attestor, or one with a partial actor, is refused
	// (see withHubGate). It must differ from PushToken and ReadToken; NewHub
	// refuses otherwise. Empty leaves the attestor plane off.
	AttestorToken string
	// ReadToken, if non-empty, is additionally required (after the CIDR
	// check passes) on every read request.
	ReadToken string
	// SecureCookies sets the Secure attribute on the cookie withHubGate mints
	// from a valid ReadToken -- that cookie's value IS the read token, so on a
	// hub reached over HTTPS it must never be sent in the clear. It governs
	// only that cookie; the OIDC cookies carry their own (see
	// oidc.Config.SecureCookies), and the CLI feeds both from the single
	// --oidc-secure-cookies flag so the two can't drift. Leave it true except
	// for a plain-HTTP local test hub, where a Secure cookie would never come
	// back at all. Note the hub is normally fronted by a TLS-terminating proxy,
	// so this cannot be inferred from the request (r.TLS is nil there) -- it is
	// operator configuration by necessity.
	SecureCookies bool
	// AllowCIDRs is the read allowlist, as a slice of CIDR strings (e.g.
	// "127.0.0.0/8"). Every entry must parse; a malformed one is a hard
	// startup error. When OIDC is configured, it is not consulted for reads --
	// see OIDC below.
	AllowCIDRs []string
	// OIDC, when non-nil, turns on native OIDC login for hub READS: reads then
	// require a valid OIDC session cookie (redirect-to-login for browsers, 401
	// otherwise) instead of the CIDR/read-token check, and the /auth/* login
	// routes are registered. Nil (the default) leaves the hub exactly as it
	// was -- CIDR-allowlisted reads. NewHub performs OIDC discovery here and
	// FAILS CLOSED if it errors, so a hub either enforces OIDC fully or does
	// not advertise it at all. Writes (the push token) are unaffected either
	// way.
	OIDC *oidc.Config
	// MaxSSEClients caps the total number of concurrent SSE (live-reload)
	// connections the hub will hold open across all canvases; past the cap
	// /c/<id>/__events returns 503. Each connection pins a goroutine, channel,
	// and ticker, so the cap bounds resource exhaustion from an allowed client
	// opening thousands of streams. 0 ⇒ the sensible default (256).
	MaxSSEClients int
	// MaxSSEClientsPerCanvas caps concurrent SSE connections to a single
	// canvas, so one canvas can't consume the whole global budget. 0 ⇒ the
	// sensible default (32).
	MaxSSEClientsPerCanvas int
	// CanvasData supplies the hub's per-canvas storage, including lifecycle
	// operations on delete, transfer and revocation. Nil uses the disk store.
	CanvasData canvasdata.Provider
	// Mode optionally pins the hub's mode (see HubMode). Empty derives it from
	// the config: OIDC set means Accounts, otherwise Open. A value that
	// contradicts the config makes NewHub refuse to start.
	Mode HubMode
	// OperatorEmail names the operator account: the person the operator
	// migration (POST /api/operator-migration, #192) moves every admin-owned
	// canvas to. It is an address, not an account, because the operator
	// knows it before signing in; the migration refuses to run until it is
	// bound to an enabled account. Accounts hubs only -- an Open hub has no
	// accounts, and the migration refuses there. Empty leaves the migration
	// unconfigured.
	OperatorEmail string
	// Telemetry, when non-nil, has the hub measure itself and send the result
	// to the operator's OpenTelemetry collector (see telemetry.go).
	Telemetry *telemetry.Config
	// Tools, when non-nil, lists the remote MCP servers people may connect with a
	// login of their own (toolconns.go). Accounts hubs only.
	Tools *toolconn.Config
	// PageAuthors are the email addresses of the people whose code may read tools
	// as whoever looks at it (pageauthors.go). Without them, a page reads only as
	// a viewer who is its one author. Needs Tools.
	PageAuthors []string
	// DeletedRetention is how long a deleted canvas can be restored (trash.go).
	// 0 deletes at once.
	DeletedRetention time.Duration
}

// hubConfig is HubOptions after validation: PushToken/ReadToken carried
// through unchanged, AllowCIDRs parsed into *net.IPNet for withHubGate's
// per-request checks.
type hubConfig struct {
	disabled capabilityPolicy
	// mode is the resolved HubMode. Rules that differ between Open and
	// Accounts hubs key off this value, never off oidcAuth directly.
	mode          HubMode
	pushToken     string
	attestorToken string
	readToken     string
	operatorEmail string
	pageAuthors   []string // normalized
	// oidcIssuer is the hub's own OIDC issuer, empty on an Open hub: a
	// forwarded actor is taken for an account only when its token came from
	// it (attestedAccount).
	oidcIssuer    string
	secureCookies bool
	// identityMigrationMu lets one identity migration run at a time (any
	// mode); a concurrent call is refused rather than interleaved.
	identityMigrationMu sync.Mutex
	allowedNets         []*net.IPNet
	// pushLocks serializes every mutation of the same canvas id (see
	// handlePush's swap sequence); different ids never contend. Handlers take
	// it only through lockForWrite, which re-authorizes under it.
	pushLocks keylock.Map
	// beforeWriteLock, when non-nil, runs in lockForWrite after the gate has
	// authorized the request and before the per-canvas locks are taken. Test
	// seam only -- it lets a test change ownership inside the exact window the
	// under-lock re-check closes. Always nil in production.
	beforeWriteLock func(ids []string)
	// storeLogEvery is how often Run logs a state store the hub cannot read
	// (storeLogInterval; a test shortens it).
	storeLogEvery time.Duration
	// toolSweepEvery is how often tool connections look for what expired. Zero is
	// their default; a test shortens it.
	toolSweepEvery time.Duration
	// readyz caches /readyz's store check (handlers_readyz.go).
	readyz readyzCache
}

// Default SSE connection caps applied by NewHub when the corresponding
// HubOptions field is 0. They only ever apply in hub mode; the local daemon
// leaves both caps unlimited (see newHub).
const (
	defaultMaxSSEClients          = 256
	defaultMaxSSEClientsPerCanvas = 32
)

// defaultInt returns v when it's positive, else def -- the "0 ⇒ sensible
// default" convention for the SSE cap options.
func defaultInt(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// errMissingPushToken is returned by NewHub when opts.PushToken is empty --
// the hub fails closed rather than ever running a write-accepting server
// with no push gate.
var errMissingPushToken = errors.New("hub: push token is required (--push-token or SCRIM_PUSH_TOKEN)")

// errAttestorNotDistinct is returned by NewHub when the attestor credential
// equals the push token or the read token.
var errAttestorNotDistinct = errors.New("hub: the attestor token must differ from the push token and the read token")

var errNegativeRetention = errors.New("hub: the time to keep deleted canvases can't be negative (--deleted-retention or SCRIM_HUB_DELETED_RETENTION); 0 deletes at once")

// NewHub returns a Server in hub mode: the same serving engine as New, plus
// the push route and the CIDR/token gate in place of the default daemon's
// capability-token middleware (see routes.go, hubgate.go). It fails closed
// if opts.PushToken is empty, or if any entry in opts.AllowCIDRs fails to
// parse as a CIDR.
func NewHub(cfg config.Config, opts HubOptions) (*Server, error) {
	if opts.PushToken == "" {
		return nil, errMissingPushToken
	}
	// The attestor is a credential of its own. Equal to the push token it
	// would be indistinguishable from the admin bearer (and so admin when
	// bare); equal to the read token, every browser holding the read cookie
	// could speak for anyone.
	if opts.AttestorToken != "" && (opts.AttestorToken == opts.PushToken || opts.AttestorToken == opts.ReadToken) {
		return nil, errAttestorNotDistinct
	}
	// Resolve the mode before anything else touches the network (OIDC
	// discovery), so a contradictory config is refused on its own terms.
	mode, err := opts.HubMode()
	if err != nil {
		return nil, err
	}
	if err := opts.checkTools(mode); err != nil {
		return nil, err
	}
	pageAuthors, err := parsePageAuthors(opts.PageAuthors, opts.Tools != nil)
	if err != nil {
		return nil, err
	}
	nets, err := parseCIDRs(opts.AllowCIDRs)
	if err != nil {
		return nil, err
	}

	if opts.DeletedRetention < 0 {
		return nil, errNegativeRetention
	}
	disabled, err := disabledCapabilities(opts.DisableCapabilities)
	if err != nil {
		return nil, err
	}
	s := New(cfg)
	canvas.ReserveFiles(s.metaDir, hubFiles...)
	s.hubCfg = &hubConfig{
		disabled:      disabled,
		mode:          mode,
		pushToken:     opts.PushToken,
		attestorToken: opts.AttestorToken,
		readToken:     opts.ReadToken,
		operatorEmail: strings.TrimSpace(opts.OperatorEmail),
		pageAuthors:   pageAuthors,
		oidcIssuer:    oidcIssuer(opts.OIDC),
		secureCookies: opts.SecureCookies,
		allowedNets:   nets,
		storeLogEvery: storeLogInterval,
		readyz:        readyzCache{ttl: readyzCacheTTL},
	}
	s.releaseSpec = api.OpenAPISpecForRelease(version.Short())
	if opts.Telemetry != nil {
		s.startTelemetry(*opts.Telemetry)
	}
	// Cap concurrent SSE (live-reload) connections in hub mode only: a hub
	// binds beyond loopback, so an allowed client could otherwise open
	// thousands of /c/<id>/__events streams (each a goroutine+channel+ticker)
	// and exhaust the process. The local daemon never calls NewHub, so its hub
	// keeps maxGlobal/maxPerCanvas at 0 (unlimited) -- byte-identical to before.
	s.hub.maxGlobal = defaultInt(opts.MaxSSEClients, defaultMaxSSEClients)
	s.hub.maxPerCanvas = defaultInt(opts.MaxSSEClientsPerCanvas, defaultMaxSSEClientsPerCanvas)
	// The principal registry is lazily populated and display-only (never
	// read by enforcement): GET /api/principals serves it. It lives under the hub's meta dir alongside the
	// canvas sidecars.
	s.principals = principal.New(s.metaDir)
	// The device store backs the direct (machine) plane's per-person
	// credentials: a bearer that isn't the admin push token is resolved here.
	// Like the registries below, a corrupt file is reported ONCE; the hub still
	// starts, and the gate answers 503 to every device bearer (fail closed)
	// while the bare admin push token, which never consults it, stays usable.
	s.devices = device.New(s.metaDir, device.DefaultIdleTTL, device.DefaultMaxLifetime)
	if err := s.devices.Err(); err != nil {
		logging.Error(logging.CategoryAuth, err)
	}

	// The agent-connection registry records (and enforces revocation of) the
	// OAuth-authenticated MCP clients arriving on the forwarded-actor plane.
	// Unconditional in hub mode -- unlike browser sessions, a forwarded actor
	// does not need OIDC configured to reach the hub. A corrupt registry is
	// reported ONCE here rather than per request; the hub still starts, because
	// the bare admin push token never consults it and is the recovery path.
	s.agents = agentconn.New(s.metaDir)
	if err := s.agents.Err(); err != nil {
		logging.Error(logging.CategoryAuth, err)
	}

	// Bind lifecycle operations to the same provider as the storage API.
	// The default disk store loads lazily: never infer deletion from a
	// missing canvases volume at startup. Only clean abandoned temp files.
	s.canvasData = opts.CanvasData
	if s.canvasData == nil {
		disk := canvasdata.New(s.metaDir)
		if err := disk.CleanTemp(); err != nil {
			logging.Error(logging.CategoryConfig, err)
		}
		s.canvasData = disk
	}
	s.pageTools = openPageTools(s.metaDir)
	if err := s.pageTools.Err(); err != nil {
		logging.Error(logging.CategoryAuth, err)
	}
	s.pageToolLimits = newPageToolLimits()
	s.storageLimiter = newRateLimiter(storageRateBurst, storageRatePerSec, storageLimiterKeys)
	s.storageCanvasLimiter = newRateLimiter(storageCanvasBurst, storageCanvasPerSec, storageLimiterKeys)
	s.storageBridgeKey = make([]byte, 32)
	if _, err := rand.Read(s.storageBridgeKey); err != nil {
		return nil, fmt.Errorf("generating the storage bridge key: %w", err)
	}

	// The account record is the authoritative per-person store (keyed on the
	// IdP subject) that the disable switch lives on. Unconditional in hub mode
	// for the same reason as the agent registry: a forwarded actor can reach a
	// hub with no OIDC, and its subject is checked against this store. A
	// corrupt file is reported ONCE here; the hub still starts and the gate
	// refuses every account-bearing request (fail closed), while the bare
	// admin push token -- which never consults it -- stays the recovery path.
	s.accounts = account.New(s.metaDir)
	if err := s.accounts.Err(); err != nil {
		logging.Error(logging.CategoryAuth, err)
	}

	// OIDC discovery happens here so NewHub fails closed: a hub with OIDC
	// configured but an unreachable/misconfigured issuer refuses to start
	// rather than silently falling back to the CIDR gate. The discovery call
	// is bounded internally (see oidc.New); context.Background is fine as its
	// parent -- this is one-shot startup work with no request lifetime to tie
	// it to.
	if opts.OIDC != nil {
		oc := *opts.OIDC
		// The hub's external origin, for sameOrigin's Origin-header fallback:
		// the redirect URL is the one place the operator states it (a hub
		// behind a TLS-terminating proxy sees plain HTTP itself).
		s.publicOrigin = canonicalOrigin(oc.RedirectURL)
		// Wire coarse auth-failure logging to the daemon's scrubbed logging
		// surface here (rather than in the CLI) so the server package owns its
		// own logging. The reasons oidc passes are static, PII-free strings;
		// CategoryAuth keeps them greppable.
		if oc.LogAuthFailure == nil {
			oc.LogAuthFailure = func(reason string) {
				logging.Error(logging.CategoryAuth, errors.New(reason))
			}
		}
		// Feed the principal registry on every successful login. Best-effort: a
		// registry write failure is logged (scrubbed) but never fails the login
		// -- the registry is display-only and enforcement never reads it.
		if oc.OnLogin == nil {
			registry := s.principals
			oc.OnLogin = func(email, name string, groups []string) {
				if err := registry.Observe(email, name, groups, principal.SourceLogin); err != nil {
					logging.Error(logging.CategoryAuth, fmt.Errorf("principal registry: %w", err))
				}
			}
		}
		// Create or refresh the person's account at every login, and refuse
		// the login of a disabled one. FAIL-CLOSED inside oidc: an error here
		// aborts the login before any session exists.
		if oc.UpsertAccount == nil {
			oc.UpsertAccount = func(p oidc.Profile) error {
				rec, _, err := s.accounts.Upsert(account.Profile{
					Subject:       p.Subject,
					Email:         p.Email,
					EmailVerified: p.EmailVerified,
					Name:          p.Name,
					Groups:        p.Groups,
				})
				if err != nil {
					return err
				}
				if rec.Disabled {
					return oidc.ErrAccountDisabled
				}
				s.reconcileSignIn(rec.Subject)
				return nil
			}
		}
		// The server-side session registry exists only alongside OIDC (there are
		// no browser sessions without it). It loads here so a corrupt registry
		// is reported ONCE at startup rather than on every request; the hub
		// still starts, because the admin push token -- which never consults
		// this store -- is the recovery path for exactly that situation.
		// The registry owns CreatedAt, and therefore the absolute cap, so it
		// resolves the SAME session policy the Authenticator will (one
		// resolver, one config -- see oidc.Config.SessionPolicy) rather than
		// reading the raw, possibly-zero fields itself.
		idleTTL, maxLifetime := oc.SessionPolicy()
		sessions := session.New(s.metaDir, idleTTL, maxLifetime)
		if err := sessions.Err(); err != nil {
			logging.Error(logging.CategoryAuth, err)
		}
		s.sessions = sessions

		// Record every completed login, and drop the record on logout. Both are
		// wired here rather than in the CLI so the server package owns the
		// store. Registration is FAIL-CLOSED inside oidc (an error aborts the
		// login); ending a session is best-effort, so its error is logged and
		// swallowed -- the cookie is already cleared and logout must still
		// reach the IdP.
		if oc.RegisterSession == nil {
			oc.RegisterSession = func(sess oidc.Session, userAgent string, expiry time.Time) error {
				return sessions.Create(session.Record{
					ID:        sess.ID,
					Subject:   sess.Subject,
					Email:     sess.Email,
					UserAgent: userAgent,
					ExpiresAt: expiry,
				})
			}
		}
		if oc.EndSession == nil {
			oc.EndSession = func(id string) {
				if err := sessions.End(id); err != nil {
					logging.Error(logging.CategoryAuth, fmt.Errorf("session registry: %w", err))
				}
				s.endToolSession(id, toolconn.Key{})
			}
		}

		if opts.Tools != nil {
			if err := s.startTools(*opts.Tools, oc.RedirectURL); err != nil {
				return nil, err
			}
			oc.SessionStarted = s.giveToolKey
		}

		// Minting a user token from a browser completes inside a step-up
		// callback (handlers_token_mint.go). Wired here, like the session hooks,
		// so the server package owns what a completed step-up does.
		if oc.OnStepUp == nil {
			oc.OnStepUp = s.completeTokenMint
		}

		// `scrim login` completes inside a fresh-login callback
		// (handlers_cli_login.go), wired here for the same reason.
		if oc.OnFreshLogin == nil {
			oc.OnFreshLogin = s.completeCLILogin
		}

		auth, err := oidc.New(context.Background(), oc)
		if err != nil {
			return nil, err
		}
		s.oidcAuth = auth
	}

	// One-time legacy-ownership sweep (#55): stamp owner="admin" on any canvas
	// whose meta predates ownership, so every canvas has an explicit owner
	// on disk. Idempotent -- a canvas that already has an owner is skipped -- so
	// it is safe to run on every startup. Best-effort: a write failure is logged
	// (scrubbed) but never blocks the hub from serving, since enforcement already
	// treats an empty owner as admin-owned (ownerOrAdmin).
	// Interrupted deletes and restores are finished before it, so that it finds
	// whole canvases only.
	s.trash = openTrash(filepath.Join(cfg.Dir, trashDirName), opts.DeletedRetention)
	s.settleAll()
	s.migrateLegacyOwners()
	s.checkPageAuthors()
	s.reconcileAllPageTools()

	return s, nil
}

// migrateLegacyOwners assigns owner="admin" to every canvas that has no owner
// recorded yet, creating an admin-owned meta file for a legacy canvas that has
// none. One whose metadata cannot be read is skipped, and so is one with a
// reserved name (hubFiles). Idempotent and
// best-effort (see NewHub).
func (s *Server) migrateLegacyOwners() {
	infos, err := canvas.List(s.canvasesDir, s.metaDir)
	if err != nil {
		logging.Error(logging.CategoryConfig, fmt.Errorf("legacy owner sweep: listing canvases: %w", err))
		return
	}
	for _, info := range infos {
		if canvas.CheckReserved(s.metaDir, info.ID) != nil {
			// Its metadata file is one of the hub's own (hubFiles).
			logging.Error(logging.CategoryConfig, errors.New("legacy owner sweep: a canvas directory has a name the hub uses for its own files; left as it is (see docs/hub.md, Reserved canvas names)"))
			continue
		}
		if info.MetaErr != nil {
			// Not ownerless: its owner cannot be read, so it is not the
			// admin's to stamp (and SetOwner would refuse).
			logging.Error(logging.CategoryConfig, errors.New("legacy owner sweep: a canvas's metadata cannot be read; left as it is"))
			continue
		}
		if info.Owner.Address != "" {
			continue
		}
		if err := canvas.SetOwner(s.metaDir, info.ID, canvas.Ref{Address: adminLabel}); err != nil {
			logging.Error(logging.CategoryConfig, errors.New("legacy owner sweep: recording owner failed"))
		}
	}
}

// parseCIDRs parses every entry in cidrs, returning an error on the first
// malformed one -- a hub is never started with a partially-applied
// allowlist.
func parseCIDRs(cidrs []string) ([]*net.IPNet, error) {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, raw := range cidrs {
		c := strings.TrimSpace(raw)
		if c == "" {
			continue
		}
		_, ipNet, err := net.ParseCIDR(c)
		if err != nil {
			return nil, fmt.Errorf("hub: parsing allowed CIDR %q: %w", c, err)
		}
		nets = append(nets, ipNet)
	}
	return nets, nil
}

// oidcIssuer is the issuer cfg configures, or "" when there is none.
func oidcIssuer(cfg *oidc.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.IssuerURL
}
