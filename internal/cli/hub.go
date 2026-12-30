package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"time"

	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/server"
	"github.com/jedwards1230/scrim/internal/telemetry"
	"github.com/jedwards1230/scrim/internal/toolconn"
)

// Hub-specific defaults, deliberately distinct from the default daemon's
// (config.Default*) so both can run on the same box: a separate data
// directory (never the default daemon's ~/.scrim) and a separate port.
//
// Only the data directory is separated at the ENV layer too, via
// SCRIM_HUB_DATA. --host/--port fall back to the same SCRIM_HOST/SCRIM_PORT
// the local daemon reads, so an ambient SCRIM_PORT in the environment drags
// the hub onto the daemon's port -- pass --port explicitly (or unset it) when
// both run on one box.
const (
	defaultHubDirName = ".scrim-hub"
	defaultHubHost    = "0.0.0.0"
	defaultHubPort    = 7788
)

// defaultDeletedRetention is how long a hub keeps a deleted canvas.
const defaultDeletedRetention = 30 * 24 * time.Hour

// defaultHubAllowCSV is the read allowlist used when --allow/SCRIM_HUB_ALLOW
// is unset: loopback only, on both address families -- a hub started with
// no explicit CIDR configuration is no more reachable than the default
// daemon is, until an operator deliberately widens it.
const defaultHubAllowCSV = "127.0.0.0/8,::1/128"

// cmdHub implements `scrim hub`: a scrim daemon in hub mode -- the same
// serving engine `scrim serve` runs, at its own data directory and port,
// with a push/read-token + CIDR gate (server.HubOptions) in place of the
// default daemon's capability-token auth (see internal/server/hubgate.go).
// It has no self-start logic of its own, same as cmdServe: an operator (or
// a container entrypoint) runs it directly and it blocks in the foreground
// until stopped.
//
// It deliberately does NOT use registerCommonFlags/commonFlags: the hub's
// defaults (data directory, host, port, mDNS, idle timeout) differ from the
// default daemon's on purpose, and reusing that flagset would either force
// the daemon's defaults onto the hub or vice versa.
func cmdHub(args []string, _, stderr io.Writer) int {
	fs := newFlagSet("hub", stderr)
	// Whether deleted canvases are kept is no place for a silent default.
	if v := os.Getenv("SCRIM_HUB_DELETED_RETENTION"); v != "" {
		if _, err := time.ParseDuration(v); err != nil {
			errOut(stderr, errors.New("SCRIM_HUB_DELETED_RETENTION must be a time in hours, such as 168h for a week, or 0"))
			return 2
		}
	}
	disabled := fs.String("disable-capabilities", os.Getenv("SCRIM_HUB_DISABLE_CAPABILITIES"), "comma-separated storage.viewer, storage.shared or comments; suffix @canvas-id to restrict only that canvas (env SCRIM_HUB_DISABLE_CAPABILITIES)")

	dataDir := fs.String("data", envOr("SCRIM_HUB_DATA", "~/"+defaultHubDirName), "directory for hub-served canvases + daemon state (env SCRIM_HUB_DATA)")
	host := fs.String("host", envOr("SCRIM_HOST", defaultHubHost), "host the hub binds to -- 0.0.0.0 by design; the CIDR allowlist is the read security (env SCRIM_HOST)")
	port := fs.Int("port", envIntOr("SCRIM_PORT", defaultHubPort), "port the hub listens on (env SCRIM_PORT)")
	pushToken := secretFlag(fs, "push-token", "SCRIM_PUSH_TOKEN", "REQUIRED: bearer token a push client must present (env SCRIM_PUSH_TOKEN)")
	attestorToken := secretFlag(fs, "attestor-token", attestorTokenEnv, "optional attestor credential for scrim mcp: honored ONLY with complete X-Scrim-Actor-* headers, acting as that person and never as admin; prefer --attestor-token-file (env "+attestorTokenEnv+")")
	attestorTokenFile := fs.String("attestor-token-file", os.Getenv(attestorTokenFileEnv), "read the attestor credential from this file (overrides --attestor-token) (env "+attestorTokenFileEnv+")")
	readToken := secretFlag(fs, "read-token", "SCRIM_READ_TOKEN", "optional token additionally required to read, once the CIDR check passes (env SCRIM_READ_TOKEN)")
	allow := fs.String("allow", envOr("SCRIM_HUB_ALLOW", defaultHubAllowCSV), "comma-separated CIDR allowlist for reads, ignored when --oidc-issuer is set (env SCRIM_HUB_ALLOW, default loopback-only)")
	idleTimeout := fs.Duration("idle-timeout", 0, "idle time before the hub exits; 0 or negative (the default) disables idle exit -- a hub is long-lived by design")
	mode := fs.String("mode", os.Getenv("SCRIM_HUB_MODE"), "optional: pin the hub mode, open or accounts; unset, it follows the config (--oidc-issuer set means accounts), and a value that contradicts the config refuses to start (env SCRIM_HUB_MODE)")
	operatorEmail := fs.String("operator-email", os.Getenv("SCRIM_OPERATOR_EMAIL"), "Accounts hubs: the operator's account email; POST /api/operator-migration moves every admin-owned canvas to that account, which must have signed in once with the address verified (env SCRIM_OPERATOR_EMAIL)")
	signals := fs.String("telemetry", os.Getenv("SCRIM_HUB_TELEMETRY"), "off unless set: what to send to an OpenTelemetry collector, a comma-separated list of metrics, traces, and browser or every-browser, which also measures browsers that ask not to be tracked; the collector's address is OTEL_EXPORTER_OTLP_ENDPOINT, as OTLP over HTTP (env SCRIM_HUB_TELEMETRY)")
	deletedRetention := fs.Duration("deleted-retention", envDurationOr("SCRIM_HUB_DELETED_RETENTION", defaultDeletedRetention), "how long a deleted canvas can be restored before it is gone for good, in hours, such as 168h for a week; it takes disk space until then; 0 deletes at once (env SCRIM_HUB_DELETED_RETENTION)")
	noMDNS := fs.Bool("no-mdns", true, "don't advertise the hub over mDNS (default: no mDNS -- a hub isn't meant to be casually discovered)")

	// OIDC (all optional): setting --oidc-issuer turns on native OIDC login
	// for hub READS, replacing the CIDR/read-token read gate. When it's set,
	// the client id/secret and redirect URL are required too (server.NewHub
	// fails closed otherwise). Unset, the hub behaves exactly as before.
	oidcIssuer := fs.String("oidc-issuer", os.Getenv("SCRIM_OIDC_ISSUER"), "OIDC issuer URL; setting it turns on OIDC login for reads (env SCRIM_OIDC_ISSUER)")
	oidcClientID := fs.String("oidc-client-id", os.Getenv("SCRIM_OIDC_CLIENT_ID"), "OIDC client ID (env SCRIM_OIDC_CLIENT_ID)")
	oidcClientSecret := secretFlag(fs, "oidc-client-secret", "SCRIM_OIDC_CLIENT_SECRET", "OIDC client secret (env SCRIM_OIDC_CLIENT_SECRET)")
	oidcRedirectURL := fs.String("oidc-redirect-url", os.Getenv("SCRIM_OIDC_REDIRECT_URL"), "full external URL of the /auth/callback endpoint, must match the IdP registration (env SCRIM_OIDC_REDIRECT_URL)")
	oidcPostLogoutURL := fs.String("oidc-post-logout-redirect-url", os.Getenv("SCRIM_OIDC_POST_LOGOUT_REDIRECT_URL"), "optional URL the IdP returns to after logout; leave unset unless it is registered with the IdP as a valid post-logout redirect, otherwise the IdP shows its own logged-out page (env SCRIM_OIDC_POST_LOGOUT_REDIRECT_URL)")
	oidcScopes := fs.String("oidc-scopes", envOr("SCRIM_OIDC_SCOPES", "openid,profile,email"), "comma-separated OIDC scopes (env SCRIM_OIDC_SCOPES)")
	sessionSecret := secretFlag(fs, "oidc-session-secret", "SCRIM_OIDC_SESSION_SECRET", "HMAC secret for session cookies; if empty a random one is generated (sessions then reset on restart) (env SCRIM_OIDC_SESSION_SECRET)")
	sessionTTL := fs.Duration("oidc-session-ttl", envDurationOr("SCRIM_OIDC_SESSION_TTL", oidc.DefaultSessionTTL), "IDLE window for an OIDC session: it expires once unused for this long, and every request slides it forward (env SCRIM_OIDC_SESSION_TTL)")
	sessionMaxLifetime := fs.Duration("oidc-session-max-lifetime", envDurationOr("SCRIM_OIDC_SESSION_MAX_LIFETIME", oidc.DefaultSessionMaxLifetime), "absolute cap on an OIDC session measured from login; renewal never pushes past it, so a session in continuous use still ends here (env SCRIM_OIDC_SESSION_MAX_LIFETIME)")
	secureCookies := fs.Bool("oidc-secure-cookies", envBoolOr("SCRIM_OIDC_SECURE_COOKIES", true), "set the Secure attribute on every cookie the hub sets (the OIDC cookies and the read-token cookie alike); leave true in production, pass =false only for a plain-HTTP local test hub (env SCRIM_OIDC_SECURE_COOKIES)")

	// Tool connections (Accounts hubs only): both files or neither.
	toolServersFile := fs.String("tool-servers-file", os.Getenv("SCRIM_TOOL_SERVERS_FILE"), "off unless set: JSON list of the remote MCP servers people may connect to with their own login, see docs/hub.md; needs --tool-secret-file and OIDC (env SCRIM_TOOL_SERVERS_FILE)")
	toolSecretFile := fs.String("tool-secret-file", os.Getenv("SCRIM_TOOL_SECRET_FILE"), "file with the hub's half of the key those logins are encrypted under: at least 32 random characters, used for nothing else (env SCRIM_TOOL_SECRET_FILE)")

	toolPageAuthors := fs.String("tool-page-authors", os.Getenv("SCRIM_TOOL_PAGE_AUTHORS"), "comma-separated account emails of the people whose pages may read tools as whoever looks at them; without it, a page reads only as a viewer who is its one author; needs --tool-servers-file (env SCRIM_TOOL_PAGE_AUTHORS)")

	if err := parseArgs(fs, args); err != nil {
		return exitForParseErr(err)
	}
	if fs.NArg() > 0 {
		return usageError(stderr, "usage: scrim hub [--data DIR] [--host HOST] [--port PORT] --push-token TOKEN [--read-token TOKEN] [--allow CIDR,...]")
	}

	if *pushToken == "" {
		errOut(stderr, errors.New("--push-token (or SCRIM_PUSH_TOKEN) is required -- a hub never runs write-accepting with no push gate"))
		return 1
	}

	attestor, err := secretFromFileOr(*attestorTokenFile, *attestorToken, "--attestor-token-file")
	if err == nil && attestor == "" && *attestorToken != "" {
		// Set, but only whitespace: starting with the attestor off would leave
		// every scrim mcp call a 403 with no startup signal. scrim mcp refuses
		// the same value on its side (resolveMcpAttestor).
		err = errors.New("--attestor-token (or " + attestorTokenEnv + ") is set but blank")
	}
	if err != nil {
		errOut(stderr, err)
		return 1
	}

	cfg := config.Config{
		Dir:         config.ResolveDir(*dataDir),
		Host:        *host,
		Port:        *port,
		IdleTimeout: *idleTimeout,
		// The hub gate (server.HubOptions) replaces capability-token auth
		// entirely -- NoAuth: true bypasses withAuth's token minting so
		// canvasResponse/index URLs are emitted clean (no "?t=").
		NoAuth: true,
		NoMDNS: *noMDNS,
	}

	hubMode, err := server.ParseHubMode(*mode)
	if err != nil {
		errOut(stderr, err)
		return 1
	}

	measure, err := telemetry.FromEnv(*signals, os.Getenv)
	if err != nil {
		errOut(stderr, err)
		return 1
	}

	opts := server.HubOptions{
		Telemetry:           measure,
		DisableCapabilities: splitCSV(*disabled),
		Mode:                hubMode,
		PushToken:           *pushToken,
		AttestorToken:       attestor,
		ReadToken:           *readToken,
		AllowCIDRs:          splitCSV(*allow),
		OperatorEmail:       *operatorEmail,
		PageAuthors:         splitCSV(*toolPageAuthors),
		DeletedRetention:    *deletedRetention,
		// One flag governs every cookie the hub sets -- the read-token cookie
		// here and the OIDC cookies below both read *secureCookies -- so the
		// two can never drift into a state where one credential rides HTTPS-only
		// and the other doesn't.
		SecureCookies: *secureCookies,
	}
	if *toolServersFile != "" || *toolSecretFile != "" {
		if opts.Tools, err = toolconn.Load(*toolServersFile, *toolSecretFile); err != nil {
			errOut(stderr, err)
			return 1
		}
	}
	// Only build an OIDC config when an issuer is set -- that single flag is
	// what opts the hub into OIDC login. The remaining required fields
	// (client id/secret, redirect URL) are validated by server.NewHub, which
	// fails closed if any is missing, so there is exactly one code path and no
	// partial "OIDC half-configured" state.
	if *oidcIssuer != "" {
		opts.OIDC = &oidc.Config{
			IssuerURL:    *oidcIssuer,
			ClientID:     *oidcClientID,
			ClientSecret: *oidcClientSecret,
			RedirectURL:  *oidcRedirectURL,
			// Optional and off by default: an unregistered post-logout redirect
			// is rejected by the IdP, so scrim omits the parameter unless an
			// operator has registered one (see oidc.Config).
			PostLogoutRedirectURL: *oidcPostLogoutURL,
			Scopes:                splitCSV(*oidcScopes),
			SessionSecret:         []byte(*sessionSecret),
			SessionTTL:            *sessionTTL,
			SessionMaxLifetime:    *sessionMaxLifetime,
			SecureCookies:         *secureCookies,
		}
	}

	// When OIDC is on it is the whole read gate; a leftover --read-token or a
	// widened --allow is then dead config that no longer restricts reads. Warn
	// loudly (to stderr) so an operator doesn't believe a stale read-token/
	// allowlist is still protecting anything (#49 hardening).
	if *oidcIssuer != "" {
		if *readToken != "" {
			warn(stderr, "--read-token (SCRIM_READ_TOKEN) is ignored when OIDC is configured: OIDC is the entire read gate")
		}
		if strings.TrimSpace(*allow) != "" && strings.TrimSpace(*allow) != defaultHubAllowCSV {
			warn(stderr, "--allow (SCRIM_HUB_ALLOW) is ignored when OIDC is configured: OIDC replaces the CIDR read gate")
		}
	}

	srv, err := server.NewHub(cfg, opts)
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	if srv.HubMode() != server.HubModeAccounts && strings.TrimSpace(*operatorEmail) != "" {
		warn(stderr, "--operator-email (SCRIM_OPERATOR_EMAIL) is ignored on an Open hub: it has no accounts to migrate canvases to")
	}
	// Name the mode on startup, so an operator reading the logs knows which
	// trust model is in force without reverse-engineering it from the flags.
	_, _ = fmt.Fprintln(stderr, "scrim hub:", srv.HubMode().Summary())
	_, _ = fmt.Fprintln(stderr, "scrim hub:", server.RetentionSummary(opts.DeletedRetention))
	if measure != nil {
		_, _ = fmt.Fprintln(stderr, "scrim hub:", measure.Summary())
	}
	if opts.Tools != nil {
		_, _ = fmt.Fprintln(stderr, "scrim hub:", opts.Tools.Summary())
		_, _ = fmt.Fprintf(stderr, "scrim hub: Pages that read tools: %d trusted authors.\n", len(opts.PageAuthors))
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := srv.Run(ctx); err != nil {
		errOut(stderr, err)
		return 1
	}
	return 0
}

// envOr returns the value of the named environment variable, or fallback if
// it's unset or empty.
func envOr(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

// envIntOr is envOr for an integer-valued environment variable; a malformed
// value falls back the same way an unset one does.
func envIntOr(key string, fallback int) int {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

// envBoolOr is envOr for a boolean-valued environment variable; a malformed
// value falls back the same way an unset one does.
func envBoolOr(key string, fallback bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return fallback
	}
	return b
}

// envDurationOr is envOr for a duration-valued environment variable; a
// malformed value falls back the same way an unset one does.
func envDurationOr(key string, fallback time.Duration) time.Duration {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fallback
	}
	return d
}

// splitCSV splits a comma-separated flag value into its trimmed,
// non-empty entries.
func splitCSV(csv string) []string {
	var out []string
	for _, part := range strings.Split(csv, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}
