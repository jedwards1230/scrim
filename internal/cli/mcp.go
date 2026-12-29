package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jedwards1230/scrim/internal/mcpserver"
	"github.com/jedwards1230/scrim/internal/version"
)

// hubTokenEnv is the environment variable the hub push token is read from when
// --hub-token-file isn't given. It's the same token `scrim push` and the hub
// itself use.
const hubTokenEnv = "SCRIM_PUSH_TOKEN" //nolint:gosec // G101: env var name, not a hardcoded credential

// hubPublicURLEnv is the environment fallback for --hub-public-url (the flag
// wins when both are set). It is link-building only — it never changes which
// endpoint the machine API is called against.
const hubPublicURLEnv = "SCRIM_HUB_PUBLIC_URL"

// OAuth resource-mode env vars, each a fallback for the matching --oauth-*
// flag (the flag wins when both are set). Setting the issuer turns OAuth on;
// the audience is then required (see mcpserver.OAuthConfig.Validate).
const (
	oauthIssuerEnv   = "SCRIM_MCP_OAUTH_ISSUER"
	oauthAudienceEnv = "SCRIM_MCP_OAUTH_AUDIENCE"
	oauthResourceEnv = "SCRIM_MCP_OAUTH_RESOURCE"
)

// cmdMcp implements `scrim mcp [--http ADDR] [--allow-lan] [--allow-host NAMES] [--hub URL]
// [--hub-public-url URL] [--hub-token-file PATH | --hub-attestor-file PATH]
// [--oauth-issuer URL] [--oauth-audience AUD] [--oauth-resource URL]`. It runs an MCP server
// exposing scrim's verbs as tools. The default transport is stdio (stdout is
// the MCP protocol channel); --http switches to streamable HTTP. The default
// mode is local (drive the local daemon + on-disk canvases); --hub drives a
// remote hub's machine API over HTTP instead, with --hub-public-url optionally
// overriding the base the returned canvas links are built from (links only —
// the API is always called at --hub). Transport (--http) and mode (--hub) are
// orthogonal — all four combinations are valid.
//
// The HTTP transport is unauthenticated by default (it binds loopback and
// refuses a non-loopback bind unless --allow-lan opts in), UNLESS OAuth is
// configured (--oauth-issuer / SCRIM_MCP_OAUTH_ISSUER): OAuth turns /mcp into
// an RFC 9728 protected resource that validates a bearer JWT per request, so a
// non-loopback bind no longer needs --allow-lan (the endpoint is authenticated).
// Hub mode requires a hub credential and fails closed without one. Which one
// follows from whether the server knows its callers (checkHubCredential): with
// OAuth it acts for each call's user through the hub's attestor credential
// (--hub-attestor-file, else SCRIM_ATTESTOR_TOKEN); without OAuth every call
// acts as the owner of one hub token (--hub-token-file, else SCRIM_PUSH_TOKEN,
// else -- on stdio only -- the login `scrim login` stored for that hub).
//
// On stdio without --hub, `scrim config set publish hub` selects that hub, unless
// --local. If its login is gone, the server still starts, but every tool except
// guide answers with what to do about it: an agent can pass that on to the
// person, while a server that refuses to start is only a line in a log.
func cmdMcp(args []string, _, stderr io.Writer) int {
	fs := newFlagSet("mcp", stderr)
	cf := registerCommonFlags(fs)
	httpAddr := fs.String("http", "", "serve streamable-HTTP MCP on this addr (e.g. 127.0.0.1:7799); default empty = stdio")
	allowLAN := fs.Bool("allow-lan", false, "allow a non-loopback --http bind despite the endpoint being unauthenticated (not needed when OAuth is configured)")
	allowHost := fs.String("allow-host", "", "further hostnames the unauthenticated --http endpoint answers to, comma-separated (e.g. scrim.example); it always answers to IP addresses, localhost and this machine's own name")
	hubURL := fs.String("hub", "", "drive a remote scrim hub's machine API over HTTP instead of the local daemon (e.g. https://scrim-hub.example); default empty = local mode. "+
		"The hub token (--hub-token-file, else SCRIM_PUSH_TOKEN, else on stdio the stored `scrim login` for that hub) decides who OWNS every canvas this server creates")
	local := fs.Bool("local", false, "use the local daemon, whatever scrim config says; exclusive with --hub")
	hubPublicURL := fs.String("hub-public-url", "", "browser-reachable base URL used to build the canvas links returned to callers, when --hub is not itself reachable from a browser (e.g. an in-cluster address); only meaningful with --hub (or set "+hubPublicURLEnv+")")
	hubTokenFile := fs.String("hub-token-file", "", "read the hub bearer token from this file (overrides SCRIM_PUSH_TOKEN); only meaningful with --hub, and refused with --http plus OAuth (use --hub-attestor-file there). "+
		"The token decides who owns the canvases this server creates: a user token minted on the hub's Devices & access page (<hub>/tokens) makes them that person's; "+
		"the hub's admin push token makes them owned by \"admin\", which on a hub with sign-in no signed-in person can see")
	hubAttestorFile := fs.String("hub-attestor-file", "", "read the hub's ATTESTOR credential from this file (overrides "+attestorTokenEnv+"); only meaningful with --hub, and exclusive with --hub-token-file. "+
		"The attestor can only act for the OAuth-authenticated user of each call, never as admin, so it needs --http with OAuth, and that combination needs it")
	oauthIssuer := fs.String("oauth-issuer", "", "OIDC/OAuth authorization server issuer URL; setting it makes --http an RFC 9728 protected resource (or set "+oauthIssuerEnv+")")
	oauthAudience := fs.String("oauth-audience", "", "accepted token audience (the scrim MCP resource id), or several comma-separated; required with --oauth-issuer (or set "+oauthAudienceEnv+")")
	oauthResource := fs.String("oauth-resource", "", "canonical resource URL advertised in protected-resource metadata; default derived from the request (or set "+oauthResourceEnv+")")
	if err := parseArgs(fs, args); err != nil {
		return exitForParseErr(err)
	}
	if fs.NArg() != 0 {
		return usageError(stderr, "usage: scrim mcp [--http ADDR] [--allow-lan] [--allow-host NAMES] [--hub URL | --local] [--hub-public-url URL] [--hub-token-file PATH | --hub-attestor-file PATH] [--oauth-issuer URL] [--oauth-audience AUD] [--oauth-resource URL]")
	}
	if *local && *hubURL != "" {
		return usageError(stderr, "scrim mcp: --local and --hub exclude each other")
	}

	// Resolve OAuth config (flag wins over env) and fail closed on a
	// misconfiguration (issuer without audience) before anything binds.
	oauthCfg := mcpserver.OAuthConfig{
		Issuer:    orEnv(*oauthIssuer, oauthIssuerEnv),
		Audiences: splitCSV(orEnv(*oauthAudience, oauthAudienceEnv)),
		Resource:  orEnv(*oauthResource, oauthResourceEnv),
	}
	if err := oauthCfg.Validate(); err != nil {
		return usageError(stderr, "scrim mcp: %s", err.Error())
	}

	plan, err := planMcp(*httpAddr, *allowLAN, oauthCfg.Enabled())
	if err != nil {
		return usageError(stderr, "%s", err.Error())
	}
	if plan.warnAllowLAN {
		outf(stderr, "scrim mcp: warning: --allow-lan has no effect without --http (stdio has no network bind to gate)\n")
	}
	// OAuth only guards the HTTP transport; on stdio it's inert (no inbound
	// request to carry a bearer), a no-op worth a one-line warning.
	if oauthCfg.Enabled() && !plan.http {
		outf(stderr, "scrim mcp: warning: --oauth-issuer has no effect without --http (stdio carries no bearer to validate)\n")
	}

	if plan.http && oauthCfg.Enabled() && *hubURL == "" {
		// Everybody would share this machine's canvases, whoever they signed in
		// as: local mode has no owners.
		return usageError(stderr, "scrim mcp: OAuth needs --hub: local canvases have no owners, so signing in would keep nobody apart")
	}
	if *allowHost != "" && (!plan.http || oauthCfg.Enabled()) {
		outf(stderr, "scrim mcp: warning: --allow-host has no effect without an unauthenticated --http endpoint\n")
	}

	stdio := mcpserver.StdioOptions{Login: storedLogin}
	attestorVal := os.Getenv(attestorTokenEnv)
	fromSetting := false
	if !plan.http && *hubURL == "" {
		// The attestor needs --http with OAuth. An ambient one is meant for some
		// other server and must not stop this one from using the stored login.
		attestorVal = ""
		target, err := publishTarget(*hubURL, *local)
		if err != nil {
			errOut(stderr, err)
			stdio.Unavailable = err.Error() + ". Then reconnect this MCP server."
		}
		*hubURL = target
		fromSetting = target != ""
	}

	attestor, attestorWarns, err := resolveMcpAttestor(*hubURL, *hubAttestorFile, attestorVal, *hubTokenFile, os.Getenv(hubTokenEnv))
	if err != nil {
		return usageError(stderr, "scrim mcp: %s", err.Error())
	}
	for _, w := range attestorWarns {
		outf(stderr, "scrim mcp: warning: %s\n", w)
	}
	var hub *mcpserver.HubTarget
	warnTokenFileNoHub, storeConsulted := false, false
	if *hubURL != "" {
		if err := checkHubCredential(attestor != "", plan.http && oauthCfg.Enabled()); err != nil {
			return usageError(stderr, "scrim mcp: %s", err.Error())
		}
	}
	if attestor != "" {
		hub = &mcpserver.HubTarget{BaseURL: *hubURL, PublicBaseURL: orEnv(*hubPublicURL, hubPublicURLEnv), Token: attestor, Attestor: true}
	} else {
		envToken := ambientToken(*hubURL, fromSetting && *hubTokenFile == "", stderr)
		// On stdio (a person's own agent on their own machine) the hub token may
		// also come from this machine's stored `scrim login` for that hub, after
		// --hub-token-file and SCRIM_PUSH_TOKEN. The --http transport is a shared
		// server and keeps its explicit-credential-only resolution.
		if !plan.http && *hubURL != "" && *hubTokenFile == "" {
			tok, terr := resolveHubToken(*hubURL, "", false, envToken, stderr)
			if terr != nil {
				return usageError(stderr, "scrim mcp: %s", terr.Error())
			}
			envToken = tok.token
			storeConsulted = true
		}
		hub, warnTokenFileNoHub, err = resolveHubTarget(*hubURL, orEnv(*hubPublicURL, hubPublicURLEnv), *hubTokenFile, envToken)
		if err != nil {
			if storeConsulted {
				return usageError(stderr, "%s (or run `scrim login --hub %s` to use your own login)", err.Error(), *hubURL)
			}
			return usageError(stderr, "%s", err.Error())
		}
	}
	if warnTokenFileNoHub {
		outf(stderr, "scrim mcp: warning: --hub-token-file has no effect without --hub (local mode uses no hub token)\n")
	}
	// Same no-op-flag treatment --hub-token-file and --allow-lan get: a warning,
	// not a hard error, and keyed off the FLAG only — an ambient
	// SCRIM_HUB_PUBLIC_URL is silently unused in local mode, exactly as an
	// ambient SCRIM_PUSH_TOKEN already is.
	if hub == nil && *hubPublicURL != "" {
		outf(stderr, "scrim mcp: warning: --hub-public-url has no effect without --hub (local mode builds links from the local daemon's own address)\n")
	}
	if hub != nil && !storeConsulted && hubBearerInsecure(hub.BaseURL) {
		outf(stderr, "scrim mcp: warning: --hub uses plain http to a non-loopback host — the hub credential is sent unencrypted; prefer https\n")
	}
	// Without OAuth an HTTP server cannot tell its callers apart, so everyone
	// who can reach it acts as the hub token's owner: worth a one-line note.
	if plan.http && hub != nil && !hub.Attestor {
		outf(stderr, "scrim mcp: note: OAuth is off, so every caller acts as whoever the hub token belongs to (\"admin\" for the hub admin push token)\n")
	}

	cfg := cf.toConfig()

	// A signal-cancellable context so Ctrl-C (SIGINT) or SIGTERM stops the
	// server cleanly, mirroring cli.cmdPush.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if plan.http {
		return serveResult(mcpserver.ServeHTTP(ctx, *httpAddr, cfg, version.Short(), hub, oauthCfg, splitCSV(*allowHost), stderr), stderr)
	}
	return serveResult(mcpserver.Serve(ctx, cfg, version.Short(), hub, stdio), stderr)
}

// checkHubCredential refuses a hub-mode credential that cannot work with how
// this server learns who is calling. authenticates is whether it does at all:
// --http with OAuth.
//
//   - The attestor speaks only for a call's authenticated user, so a server
//     that authenticates nobody could never use it.
//   - A push or device token speaks for its own owner, and the hub takes no
//     other person's name beside it (#215). A server that authenticates its
//     users needs the attestor, whatever other token it was given.
//
// Either way every call would fail, so the server does not start.
func checkHubCredential(attestor, authenticates bool) error {
	switch {
	case attestor && !authenticates:
		return errors.New("the hub attestor credential acts only for an authenticated user, " +
			"so it needs --http with OAuth (--oauth-issuer); " +
			"use a device token (--hub-token-file, or on stdio your stored `scrim login`) otherwise")
	case !attestor && authenticates:
		return errors.New("with OAuth, scrim mcp acts for each authenticated user, which takes the hub's attestor credential: " +
			"set --hub-attestor-file (or " + attestorTokenEnv + ") and drop --hub-token-file and " + hubTokenEnv + ", " +
			"whose token speaks only for its own owner")
	}
	return nil
}

// orEnv returns the flag value when non-empty, else the named env var. It is
// the flag-wins-over-env resolution the OAuth flags share.
func orEnv(flagVal, envKey string) string {
	if flagVal != "" {
		return flagVal
	}
	return os.Getenv(envKey)
}

// resolveHubTarget derives the hub-mode selection from the --hub URL, the
// already-resolved --hub-public-url/SCRIM_HUB_PUBLIC_URL value, the
// --hub-token-file path, and the ambient SCRIM_PUSH_TOKEN value. It returns:
//   - a nil target for local mode (no --hub), plus warnTokenFileNoHub=true when
//     --hub-token-file was pointlessly given without --hub (a no-op worth a
//     warning, not a hard error — mirroring --allow-lan-without-http);
//   - a populated target for hub mode, with the token resolved from the file
//     (which overrides the env) or else the env, and publicURL carried through
//     as the link-only public base (empty ⇒ links are built from --hub itself);
//   - a fail-closed error when --hub is set but no token resolves.
//
// publicURL never affects which endpoint is called — only the URLs handed back
// to callers (see mcpserver.HubTarget).
//
// The only I/O is reading --hub-token-file when set, so tests exercise every
// branch with a temp file (or none).
func resolveHubTarget(hubURL, publicURL, tokenFile, envToken string) (*mcpserver.HubTarget, bool, error) {
	if hubURL == "" {
		return nil, tokenFile != "", nil
	}

	token := strings.TrimSpace(envToken)
	if tokenFile != "" {
		data, err := os.ReadFile(tokenFile) //nolint:gosec // G304: tokenFile is an operator-supplied --hub-token-file path, not untrusted input
		if err != nil {
			return nil, false, fmt.Errorf("reading --hub-token-file: %w", err)
		}
		token = strings.TrimSpace(string(data))
	}
	if token == "" {
		return nil, false, fmt.Errorf(
			"scrim mcp --hub requires a push token, but none was found "+
				"(set %s or pass --hub-token-file PATH); refusing to start hub mode without one", hubTokenEnv)
	}
	return &mcpserver.HubTarget{BaseURL: hubURL, PublicBaseURL: publicURL, Token: token}, false, nil
}

// hubBearerInsecure reports whether the hub base URL would send the bearer
// token in cleartext to a non-loopback host (plain http off-machine). Loopback
// http is fine — it never leaves the host.
//
// It deliberately inspects only --hub, never --hub-public-url: the public base
// is used solely to print view URLs and no request (and therefore no bearer
// token) is ever sent to it, so a plain-http public base leaks nothing.
func hubBearerInsecure(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "http" {
		return false // https (or unparseable, which fails later anyway)
	}
	host := u.Hostname()
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return false
	}
	return true
}

// mcpPlan is the decision planMcp derives from the mcp verb's transport flags,
// separated out so the flag/gate logic is unit-testable without starting a
// blocking server.
type mcpPlan struct {
	// http is true when the streamable-HTTP transport was requested (--http).
	http bool
	// warnAllowLAN is true when --allow-lan was passed without --http (a no-op
	// worth a stderr warning, not a hard error).
	warnAllowLAN bool
}

// planMcp validates the transport flags and returns the resulting plan, or a
// usage error when a non-loopback --http bind is requested without --allow-lan
// AND without OAuth. The LAN gate exists only because an unauthenticated
// endpoint should not silently become LAN-reachable; when oauthEnabled is true
// the endpoint validates a bearer per request, so the gate no longer applies
// and a non-loopback bind is accepted. It performs no I/O, so tests can
// exercise every branch without binding a listener.
func planMcp(httpAddr string, allowLAN, oauthEnabled bool) (mcpPlan, error) {
	if httpAddr == "" {
		return mcpPlan{http: false, warnAllowLAN: allowLAN}, nil
	}
	if !mcpserver.IsLoopbackAddr(httpAddr) && !allowLAN && !oauthEnabled {
		return mcpPlan{}, fmt.Errorf(
			"scrim mcp --http %s binds a non-loopback address (a bare :PORT binds every interface), "+
				"but the HTTP MCP endpoint is UNAUTHENTICATED. "+
				"Pass --allow-lan to accept an unauthenticated LAN-reachable server, "+
				"configure OAuth (--oauth-issuer) to authenticate it, "+
				"or bind loopback instead (e.g. 127.0.0.1%s)",
			httpAddr, portSuffix(httpAddr))
	}
	return mcpPlan{http: true}, nil
}

// serveResult maps a server's exit to a process exit code: 0 for a clean stop
// (nil, or a ctx-cancelled shutdown that surfaces as nil or context.Canceled),
// 1 for a genuine serve error — which it prints to stderr first, like every
// other verb, so a failed bind or serve isn't silently swallowed behind a bare
// exit code.
func serveResult(err error, stderr io.Writer) int {
	if err == nil || errors.Is(err, context.Canceled) {
		return 0
	}
	errOut(stderr, err)
	return 1
}

// portSuffix returns the ":PORT" tail of addr for the loopback suggestion in
// the refusal message, or ":"+addr when addr has no ':'. Cosmetic — a
// best-effort hint, never load-bearing.
func portSuffix(addr string) string {
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			return addr[i:]
		}
	}
	return ":" + addr
}
