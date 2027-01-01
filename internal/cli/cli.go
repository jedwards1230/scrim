// Package cli implements scrim's verb parsing and dispatch: add, post, path,
// list, link, open, rm, snap, snaps, revert, status, stop, serve, hub, push, mcp,
// share, grants, unshare, deleted, restore, login, logout, whoami, and config. Each verb is a thin wrapper that either talks to a running daemon over
// its local HTTP API (self-starting it first if needed) or, for path/rm's
// fallback/snap/snaps/revert/status/stop, works directly against the
// filesystem/daemon state. hub and push are the two exceptions: hub runs
// the same serving engine in a separate, network-reachable central-store
// mode (see internal/server's hub mode), and push is a standalone client
// that tars a local canvas and POSTs it to a hub -- neither self-starts or
// talks to a local daemon at all. mcp runs the MCP server (see
// internal/mcpserver), which drives either the local daemon or a remote hub.
// login/logout/whoami manage this machine's per-hub device credentials
// (internal/credstore, internal/loginclient), and share/grants/unshare manage
// who can see a canvas on a hub (internal/grantclient), and deleted/restore bring
// back one deleted from it; like push they talk only to a hub, never to a local
// daemon.
package cli

import (
	"io"
	"os"

	"github.com/jedwards1230/scrim/internal/version"
)

const usage = `scrim — projection surface for coding agents

Usage:
  scrim <verb> [args]

Verbs:
  add <id> [--title T] [--desc D] [--icon I] [--local]
                          Register a canvas (self-starts the daemon). With
                          "scrim config set publish hub", creates it on that
                          hub instead, plus a local directory to push from;
                          --local overrides that here and in post and link
  post <file|-> [--name N] [--title T] [--id ID] [--local | --to URL
       [--token TOKEN] [--expected-version VERSION]]
                          Post one markdown, code or log file (or stdin) as a
                          canvas of its own and print its URL. The same file
                          posted again updates the same page, live. Self-starts
                          the daemon; with --to URL it goes to that hub
                          instead, with push's token rules
  path <id>               Print the filesystem path for a canvas
  list                    List registered canvases (self-starts the daemon)
  link [<id>] [--local]   Print the URL for a canvas or the dashboard (self-starts
                           the daemon). Always print-only -- never launches a
                           browser, no flag or env var can change that. This is
                           the recommended everyday verb for getting a canvas's
                           URL, especially for an agent.
  open [<id>] [--browser] Print the URL for a canvas or the dashboard (self-starts
                           the daemon). Default: prints only, plus a stderr hint
                           that launching is opt-in. Pass --browser or set
                           SCRIM_OPEN_BROWSER=1 to also launch it in your browser.
  rm <id>                 Remove a canvas
  snap <id> [--label L]   Snapshot a canvas's current contents (does not self-start)
  snaps <id>              List a canvas's snapshots (does not self-start)
  revert <id> [<snap>]    Restore a canvas from a snapshot, latest by default
                          (does not self-start; takes its own safety snapshot first)
  status                  Show daemon status (does not self-start)
  stop                    Stop the daemon (does not self-start)
  serve                   Run the daemon in the foreground
  hub                     Run a hub: the same serving engine at its own data
                          dir + port, with a push/read-token + CIDR gate in
                          place of the local daemon's auth (see "scrim hub
                          --help"). Foreground only, like serve.
  push <id> [--to URL] [--token TOKEN] [--expected-version VERSION | --watch]
                          Tar a LOCAL canvas and POST it to a hub's push
                          endpoint (see "scrim push --help"). The token
                          decides who owns the canvas: --token, else
                          SCRIM_PUSH_TOKEN, else this machine's stored
                          "scrim login" for that hub. Prints the URL on
                          stdout, then the owner and who can see it on
                          stderr. --to defaults to the hub "scrim config set
                          publish hub" chose. Never self-starts or talks to a
                          local daemon.
  share <id> (--link | --everyone | --user EMAIL | --group NAME) [--hub URL]
                          [--role viewer|commenter|contributor|editor] Give access on a hub.
                          --link is always read-only and mints a
                          share URL and prints it once on stdout, with its
                          link id on stderr
  grants <id> [--hub URL] Show a canvas's owner and who it is shared with
                          (link ids, never the links themselves)
  unshare <id> (--link-id ID | --everyone | --user EMAIL | --group NAME) [--hub URL]
                          Remove one of those grants. To rotate a share link,
                          share a new one, then unshare the old link id
  deleted [--hub URL]     List the canvases deleted from a hub that can still be
                          restored: deleted id, canvas id, title, until when
  restore <deleted-id> [--id NEW-ID] [--hub URL]
                          Bring one back and print its URL. --id restores it
                          under another canvas id when its own is taken. Its
                          share links stay off
  login --hub URL [--name NAME] [--no-browser] [--token-stdin]
                          Sign this machine in to a hub as you: a browser
                          sign-in makes it one of your devices and stores
                          its token (one per hub, owner-only file under the
                          user config dir). --token-stdin stores a device
                          token minted on the hub's /tokens page instead.
  logout [--hub URL]      Revoke this machine's device on the hub and forget
                          the stored login (removed locally even when the hub
                          is unreachable; the output says so)
  whoami [--hub URL]      Show the hub, account, device and expiry the hub
                          sees for this machine's token
  config [set publish hub [--hub URL] | set publish local]
                          Show or change where new canvases go: this machine
                          (the default) or a hub you are logged in to. Applies
                          to add, post, push, link, and to mcp on stdio
                          without --hub
  mcp [--http ADDR] [--allow-lan] [--allow-host NAMES]
      [--hub URL | --local] [--hub-public-url URL]
      [--hub-token-file PATH] [--oauth-issuer URL] [--oauth-audience AUD]
      [--oauth-resource URL]
                          Run an MCP server exposing scrim as tools (guide, add,
                          list, link, rm, snap, snaps, revert, copy_canvas, status,
                          list_files, read_file, write_file, edit_file, post_file,
                          share_canvas, list_grants, unshare_canvas, push, plus
                          path in local mode, and in hub mode canvas storage,
                          comments with comment_inbox, list_deleted and
                          restore_deleted); stdio by default, --http ADDR for
                          streamable HTTP, --hub URL to drive a remote hub instead of
                          the local daemon, --hub-public-url URL for the
                          browser-reachable base the returned links are built
                          from when --hub isn't one. --oauth-issuer plus
                          --oauth-audience turn an --http server into an OAuth
                          2.0 protected resource, with --oauth-resource
                          overriding the advertised resource URL (see "scrim
                          mcp --help").

Flags (all verbs except hub/push/share/grants/unshare/deleted/restore/mcp/login/logout/whoami/config, which have their own -- see their --help):
  --dir DIR              Directory for canvases + daemon state (env SCRIM_DIR, default ~/.scrim)
  --host HOST            Host the daemon binds to (env SCRIM_HOST, default 127.0.0.1)
  --port PORT            Port the daemon listens on (env SCRIM_PORT, default 7777)
  --idle-timeout DUR     Idle time before the daemon exits (env SCRIM_IDLE_TIMEOUT, default 30m)
                         0 or negative disables idle exit entirely (the daemon
                         only stops via "scrim stop" or a signal)
  --no-auth              Disable the local auth token (env SCRIM_NO_AUTH)
  --allow-host NAMES     Further hostnames to answer to with --no-auth,
                         comma-separated (env SCRIM_ALLOW_HOST). IP addresses,
                         localhost and this machine's own name always work
  --no-mdns              Don't advertise the daemon over mDNS, even when --host
                         binds beyond loopback (env SCRIM_NO_MDNS)

  -h, --help             Show this help
  -v, --version          Show version
`

// Run parses argv (os.Args[1:]) and dispatches to the requested verb,
// returning a process exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		outf(stderr, "%s", usage)
		return 2
	}

	verb := args[0]
	rest := args[1:]

	switch verb {
	case "add":
		return cmdAdd(rest, stdout, stderr)
	case "post":
		return cmdPost(rest, os.Stdin, stdout, stderr)
	case "path":
		return cmdPath(rest, stdout, stderr)
	case "list":
		return cmdList(rest, stdout, stderr)
	case "link":
		return cmdLink(rest, stdout, stderr)
	case "open":
		return cmdOpen(rest, stdout, stderr)
	case "rm":
		return cmdRm(rest, stdout, stderr)
	case "snap":
		return cmdSnap(rest, stdout, stderr)
	case "snaps":
		return cmdSnaps(rest, stdout, stderr)
	case "revert":
		return cmdRevert(rest, stdout, stderr)
	case "status":
		return cmdStatus(rest, stdout, stderr)
	case "stop":
		return cmdStop(rest, stdout, stderr)
	case "serve":
		return cmdServe(rest, stdout, stderr)
	case "hub":
		return cmdHub(rest, stdout, stderr)
	case "push":
		return cmdPush(rest, stdout, stderr)
	case "share":
		return cmdShare(rest, stdout, stderr)
	case "grants":
		return cmdGrants(rest, stdout, stderr)
	case "unshare":
		return cmdUnshare(rest, stdout, stderr)
	case "deleted":
		return cmdDeleted(rest, stdout, stderr)
	case "restore":
		return cmdRestore(rest, stdout, stderr)
	case "mcp":
		return cmdMcp(rest, stdout, stderr)
	case "login":
		return cmdLogin(rest, stdout, stderr)
	case "logout":
		return cmdLogout(rest, stdout, stderr)
	case "whoami":
		return cmdWhoami(rest, stdout, stderr)
	case "config":
		return cmdConfig(rest, stdout, stderr)
	case "--version", "-v", "version":
		outln(stdout, "scrim", version.Info())
		return 0
	case "--help", "-h", "help":
		outf(stdout, "%s", usage)
		return 0
	default:
		outf(stderr, "scrim: unknown verb %q\n\n", verb)
		outf(stderr, "%s", usage)
		return 2
	}
}
