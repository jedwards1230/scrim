# scrim

A projection surface for coding agents.

`scrim` is a single Go binary: a shared, self-starting daemon serves
agent-authored HTML canvases with live reload over SSE, and a human views them
in a browser. An agent writes (or updates) an HTML file; `scrim` makes it
reachable at a stable URL and pushes reload events when the file changes. The
same goes for a single markdown, code or log file: [post it](#posting-a-file)
and it opens as a rendered page.

The default experience is entirely local — a loopback daemon on your own
machine, zero setup. An optional [hub](docs/hub.md) adds a shared, remote store
when you want it; a localhost-only user never touches it.

## Install

```bash
go install github.com/jedwards1230/scrim@latest
```

scrim runs on Linux and macOS.

## Quickstart

The everyday loop is **add → edit → link**:

```bash
scrim add report --title "Sales report"   # register a canvas, prints its dir + URL
# → write index.html (or index.md) into the printed directory
scrim link report                          # print the canvas URL to open in a browser
```

`scrim add` starts the daemon if it isn't already running and prints both the
canvas's on-disk directory and its URL. Write a plain `index.html` (or
`index.md`) into that directory — every save triggers a full-page reload in any
open browser tab over SSE, so you never re-run anything to see the next version.
`scrim link` reprints the URL any time.

**What that URL serves.** The canvas URL (`/c/<id>/`) is scrim's own *canvas
shell*: a slim bar with the canvas's title and a menu (version history, refresh,
access level and owner-only duplicate/share where identity is configured, back to the gallery), wrapping the
canvas itself in a **sandboxed iframe**. The frame runs on an opaque origin, so
canvas script can't read the shell or call scrim's API as you. The shell holds
the one live-reload connection and tells the frame to reload, so a sub-page you
navigated to inside the frame stays put across edits. The frame loads from
`/c/<id>/__raw/<frame token>/`, with the same skeleton wrapping and markdown
rendering as ever; on the local daemon any deeper path (`/c/<id>/report.pdf`,
`/c/<id>/page2.html`) still serves the file directly, with no chrome and no
sandbox. (A [hub](docs/hub.md#canvas-pages-on-a-hub) frames or sandboxes deep
paths too.)

**What the sandbox changes for a canvas.** Load your own files by **relative**
URL (`fetch('data.json')`, `<img src="chart.png">`), which inherit the frame
token. An absolute path such as `/c/<id>/data.json` has no credential inside
the frame and fails. `localStorage`, `sessionStorage`, IndexedDB and
`document.cookie` throw on an opaque origin, so keep state in memory or in the
URL. Windows a canvas opens (`target="_blank"`, `window.open`) inherit the
sandbox. `alert`/`confirm`, forms, downloads, fullscreen and clipboard writes
still work.

**The URL carries a `?t=<token>` capability token** — that's expected. Every
daemon mints a random token at startup and every printed URL includes it; the
first request with a valid token sets a cookie and is redirected to the same URL
with the token stripped, so it doesn't linger in your URL bar or history. If you
open a canvas URL *without* the token (e.g. you copied the address bar after the
redirect, or typed the path by hand) you'll get a **401** — that's the auth
working, not a bug. Re-run `scrim link <id>` to get a fresh tokenized URL, or run
with `--no-auth` on a trusted machine to turn tokens off entirely.

`link` is the recommended everyday verb for getting a URL — especially for an
agent, since it can *never* trigger a browser launch on the user's machine. Use
[`open`](#link-vs-open) only when you actually want the URL opened in a browser.

## Verbs

```bash
scrim add <id> [--title T] [--desc D] [--icon I]  # Register a canvas
scrim post <file|->           # Post one markdown, code or log file as a page; prints its URL
scrim path <id>               # Print the filesystem path for a canvas
scrim list                    # List registered canvases
scrim link [<id>]             # Print a canvas's (or the dashboard's) URL; never opens a browser
scrim open [<id>]             # Print a canvas's (or the dashboard's) URL; add --browser to also open it
scrim rm <id>                 # Remove a canvas
scrim snap <id> [--label L]   # Snapshot a canvas's current contents
scrim snaps <id>              # List a canvas's snapshots
scrim revert <id> [<snap>]    # Restore a canvas from a snapshot (latest by default)
scrim status                  # Show daemon status
scrim stop                    # Stop the daemon
scrim serve                   # Run the daemon in the foreground
scrim mcp [--http ADDR]       # Serve scrim's verbs as MCP tools (see docs/mcp.md)
scrim push <id> --to URL      # Send a local canvas to a hub (see docs/hub.md)
scrim push <id> --to URL --expected-version VERSION  # Required when shared for editing
scrim share <id> --link       # Mint a share link for a canvas on a hub (or --user, --group, --everyone)
scrim share <id> --user EMAIL --role editor  # viewer (default), commenter or editor; links stay read-only
scrim grants <id>             # List grants and their roles
scrim unshare <id> --link-id ID  # Revoke a share link (or --user, --group, --everyone)
scrim login --hub URL         # Sign this machine in to a hub as you
scrim whoami [--hub URL]      # Show who this machine is on a hub
scrim logout [--hub URL]      # Revoke this machine's device on a hub and forget it
```

The daemon self-starts on first use of any verb that needs it (`add`, `post`,
`list`, `link`, `open`) and idles down after `--idle-timeout` of inactivity. `scrim mcp`
in local mode self-starts it too, but not at invocation — launching the MCP
server touches no daemon; the first tool call that needs one (`add`,
`post_file`, `list`, `link`) is what starts it.
`snap`/`snaps`/`revert` (and `path`/`rm`'s fallback) are pure filesystem
operations and never self-start the daemon. Run `scrim --help` (or
`scrim <verb> --help`) for the full reference.

## Gallery dashboard & canvas metadata

The dashboard at `/` is a card gallery: each canvas gets an emoji icon (explicit
via `--icon`, or a deterministic default derived from its ID when omitted), an
accent color (always derived from the ID), its title/description, last-modified
time, and a live SSE viewer count that updates in place via a short client-side
poll of `GET /api/canvases` — no page reload. A canvas's served pages also get a
matching favicon generated from that same icon, unless the canvas itself ships
its own `favicon.ico`.

Canvas metadata (title, description, icon) is stored **outside** the canvas
directory, under `~/.scrim/meta/<id>.json` — not as a sidecar file inside the
canvas directory — since anything under the canvas directory is servable and
filesystem-watched, and metadata must be neither.

## Posting a file

Canvases are for pages you design. When you just want someone to read a file,
post it:

```bash
scrim post notes.md                          # rendered markdown
scrim post internal/server/server.go         # highlighted code, line numbers
make 2>&1 | scrim post - --name build.log    # a log, with its terminal colors
scrim post notes.md --to https://scrim.example   # the same, on a hub
```

It prints the page's URL and never opens a browser. A posted file is a small
canvas holding that one file, so sharing, live reload, snapshots and the gallery
work as they do for any other.

**Posting again updates the same page.** The canvas id comes from the file's
name plus a hash of this machine's name and the file's full path, so the same
file always goes to the same URL and open tabs reload. `--id` picks the id
yourself. Piped content with no `--name` gets a new id every time.

**A post never overwrites something else.** An existing canvas is updated only
if it is empty or holds exactly one file with the same name. Otherwise the post
is refused and nothing changes; choose another `--id`, or remove that canvas
first. `index.html`, `index.md` and dotfiles can't be posted.

`--title` sets the title (the file name by default); a repost without it keeps
the title the canvas has.

**On a hub, the canvas's roles apply.** Only its owner and Editors can update a
posted file. Once anyone has Editor access, every update, the owner's included,
needs `--expected-version` with the
[version you reviewed](docs/hub.md#concurrent-editing). scrim never fills that in
for you. The hub has to be new enough to take posts; an older one is left alone.

### File views

Any file in any canvas has a rendered view: add `?view` to its URL. The plain
URL still returns the raw file, unchanged.

| File | View |
|---|---|
| Markdown (`.md`) | GitHub-flavored: tables, task lists, strikethrough, autolinks, highlighted code blocks with copy buttons. Relative links to other `.md` files open their rendered view |
| Code and other text | Syntax highlighting, line numbers that stay out of copied text, linkable lines (`#L40`), a wrap toggle |
| Logs (`.log`, or text with ANSI colors) | Terminal colors, other escape sequences removed, line numbers, wrapped by default |
| Images | The image |
| Anything else | A download link |

`?view` does nothing on an HTML file, which already is a page. A canvas with no
`index.html` or `index.md` and exactly one file opens to that file's view. With
several files and no index it stays a 404 until you add one.

Rendering happens on the server, in light and dark, with no framework, fonts or
outside requests, and each page carries only what it uses: an HTML canvas gets
none of this. Files over 512 KiB are shown without highlighting, and only the
first 2 MiB of a file is shown, with a notice and a link to the raw file. A post
can be up to 50 MiB.

## Markdown rendering

An `index.md` is rendered the same way as a markdown [file view](#file-views);
raw HTML embedded in it is passed through unsanitized, the same trust model as a
`.html` canvas.

## Snapshots

`scrim snap <id> [--label L]` copies a canvas's current contents into
`~/.scrim/versions/<id>/<timestamp>[-<label>]/`. `scrim snaps <id>` lists them,
newest first. `scrim revert <id> [<snapshot>]` replaces the canvas's current
contents with a snapshot's — entirely, not merged — defaulting to the latest
snapshot when none is named; it takes its own `prerevert` snapshot of whatever
was there first, so a revert is itself undoable via another revert.

## Flags & environment variables

These are the **local daemon's** flags and defaults. (The [hub](docs/hub.md)
overrides several — data dir, host, port, idle timeout, mDNS — and replaces
`--no-auth` with a push-token/CIDR gate.)

| Flag             | Env var             | Default     | Description                        |
|------------------|----------------------|-------------|-------------------------------------|
| `--port`         | `SCRIM_PORT`         | `7777`      | Port the daemon listens on          |
| `--host`         | `SCRIM_HOST`         | `127.0.0.1` | Host the daemon binds to            |
| `--idle-timeout` | `SCRIM_IDLE_TIMEOUT` | `30m`       | Idle time before the daemon exits. `0` or negative disables idle exit entirely — the daemon then only stops via `scrim stop` or a signal |
| `--no-auth`      | `SCRIM_NO_AUTH`      | `false`     | Disable local auth token            |
| `--no-mdns`      | `SCRIM_NO_MDNS`      | `false`     | Don't advertise over mDNS, even when `--host` binds beyond loopback |
| `--dir`          | `SCRIM_DIR`          | `~/.scrim`  | Directory for canvases + state. A relative value is resolved to an absolute path immediately (against the CLI's cwd), before it's ever handed to a self-started daemon |

## Auth & privacy

Every daemon mints a random capability token at startup and every printed URL
carries it as `?t=<token>` (see [Quickstart](#quickstart) for the token→cookie
redirect and the first-run 401). Requests with neither a valid token nor a valid
cookie get 401. Pass `--no-auth` (or set `SCRIM_NO_AUTH=1`) to disable this
entirely.

When `--host` binds beyond loopback, the daemon also advertises itself as
`scrim.local` over mDNS unless `--no-mdns` (or `SCRIM_NO_MDNS=1`) is set; printed
URLs then show both the `scrim.local` form and the plain `ip:port` fallback,
since mDNS can be blocked on some networks. There's no cross-network relay —
Tailscale or similar handles viewing from off-network.

Beyond the token-stripping redirect: every response carries `Referrer-Policy:
no-referrer`, canvas content responses are marked `Cache-Control: no-store` so
browsers never retain them, and the daemon's own logging never includes a
request path, canvas ID, query string, or the raw token, at any log level.

`~/.scrim` (or whatever `--dir` points to) is tightened to owner-only access on
every startup — even if an older scrim created it looser: 0700 for the
directory, 0600 for the state and log files.

## link vs. open

Both verbs resolve and print the same URL for a canvas (or the dashboard, with
no id) — they only differ in what happens after.

`scrim link [<id>]` is permanently print-only: no flag or environment variable
can make it launch a browser. It's the verb to reach for by default, and the one
an agent should always use.

`scrim open [<id>]` prints the same URL, and can *also* launch it in your
platform's default browser (`open` on macOS, `xdg-open` on Linux) — but that
launch is **opt-in**, since scrim's daemon is commonly self-started by an agent
on the user's behalf and a browser tab popping up unprompted is a surprise, not
a convenience. By default
`open` just prints the URL plus a one-line stderr hint about how to opt in; pass
`--browser` for a one-off launch, or set `SCRIM_OPEN_BROWSER=1` to make that the
default. When mDNS is active, the URL handed to the browser is the `scrim.local`
one, so it still works when the daemon is bound to an unaddressable host like
`0.0.0.0`. If the launch is requested but fails (e.g. headless environment),
`open` prints a one-line notice on stderr and still exits `0`.

## Version-skew restart

Every self-start check (`add`, `list`, `link`, `open`, or any verb that talks to
the daemon) compares this CLI binary's own version against the version a running
daemon reports on `/api/status`. A mismatch is treated the same as a stale/dead
daemon: the old one is stopped gracefully and a fresh one is started
transparently — canvases are untouched, since they live on disk independent of
the daemon process. This check is skipped for an unversioned "dev" build (no
`-ldflags` version and no VCS revision), so a `go run`/`go test` build doesn't
restart a real daemon on every invocation. See [docs/stability.md](docs/stability.md).

## Hub & remote access

Everything above is the local product. When you want a durable, shared store
that many machines push to and others browse — with OIDC login, a device token
per agent or CLI, and canvas ownership/sharing — run a **hub**. It's an optional, additive layer;
the local daemon path gets no new behavior or HTTP surface from it.

A hub runs in one of two [modes](docs/hub.md#hub-modes). **Open** has no
accounts: a network allowlist (plus an optional read token) decides who can
read, and one admin push token writes. **Accounts** adds OIDC sign-in: each
person owns their canvases, which stay private until shared, and the admin push
token is recovery-only (it fixes and moves canvases but creates none, so a
machine creates canvases as a person after `scrim login`). Configuring
`--oidc-issuer` is what makes a hub Accounts. Upgrading a hub whose admin token
created canvases before that? See the
[operator migration](docs/hub.md#operator-migration).

Open **Comments** in the Accounts hub’s canvas bar to [review a canvas](docs/hub.md#canvas-feedback).
Viewers can read discussion, Commenters can join it, and Editors can also
send a thread to an authorized agent. A share link alone never shows feedback.
Sending queues a review; it does not run the agent.

On a hub, [guarded edits](docs/hub.md#concurrent-editing) keep named undo
points. [Check available capabilities](docs/hub.md#canvas-capabilities) before
using optional features. [Conditional storage writes](docs/hub.md#canvas-storage)
protect a single saved value without rolling back anyone’s data when you
restore the page. No new services or local daemon configuration are required.

Signing a machine in to an Accounts hub, then pushing as yourself:

```bash
scrim login --hub https://scrim.example   # opens the hub in your browser; sign in there
scrim whoami                              # hub, account, device, expiry
scrim push report --to https://scrim.example
```

`scrim login` makes this machine one of your devices on that hub: the browser
sign-in is fresh (the identity provider asks you to log in again), and the
device token it gets back is kept in one owner-only file under your user config
directory, one entry per hub. Over SSH, add `--no-browser` and open the printed
URL on the same machine, or mint a device on the hub's Devices & access page and
pipe it in with `scrim login --hub URL --token-stdin`. An explicit `--token` or
`SCRIM_PUSH_TOKEN` still wins over the stored login (with a warning). `scrim
logout` revokes the device on the hub and removes it locally. See
[docs/hub.md](docs/hub.md#signing-in-scrim-login).

See:

- **[docs/hub.md](docs/hub.md)** — running a hub, `scrim push`, the CIDR/read-token gate, the container image, and the machine API.
- **[docs/mcp.md](docs/mcp.md)** — the `scrim mcp` server: tools, local vs hub mode, streamable HTTP, OAuth resource mode.
- **[docs/identity.md](docs/identity.md)** — people, devices and agents; every credential; OIDC login, ownership and sharing.
- **[docs/threat-model.md](docs/threat-model.md)** — the hub's five documented security trade-offs and their mitigations, plus the write-path invariant.
- **[docs/stability.md](docs/stability.md)** — the pre-1.0 stability policy and on-disk/`/data` upgrade story.

## Contributing

Use `make test-fast` for the cached Go loop and `make qa` for the parallel
pre-PR checks, including the CLI and real browser suites. See
[CONTRIBUTING.md](CONTRIBUTING.md) for browser setup and focused runs.

## License

MIT
