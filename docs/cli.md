# Local reference

Everything about running scrim on your own machine: the verbs, their flags, what
a canvas URL serves, and how it is protected. New here? Start with the
[README](../README.md). For the shared, remote store, see [hub.md](hub.md), and
for the MCP server, [mcp.md](mcp.md).

- [The everyday loop](#the-everyday-loop)
- [Verbs](#verbs)
- [link vs. open](#link-vs-open)
- [What a canvas URL serves](#what-a-canvas-url-serves)
- [Gallery dashboard & canvas metadata](#gallery-dashboard--canvas-metadata)
- [Posting a file](#posting-a-file) and [file views](#file-views)
- [Markdown rendering](#markdown-rendering)
- [Snapshots](#snapshots)
- [Flags & environment variables](#flags--environment-variables)
- [Auth & privacy](#auth--privacy)
- [Version-skew restart](#version-skew-restart)

## The everyday loop

**add → edit → link**:

```bash
scrim add report --title "Sales report"   # register a canvas, prints its dir + URL
# → write index.html (or index.md) into the printed directory
scrim link report                          # print the canvas URL to open in a browser
```

`scrim add` starts the daemon if it isn't already running and prints both the
canvas's on-disk directory and its URL. Write a plain `index.html` (or
`index.md`) into that directory. Every save triggers a full-page reload in any
open browser tab over SSE, so you never re-run anything to see the next version.
`scrim link` reprints the URL any time.

To have new canvases go to a hub instead, see
[publishing to a hub by default](hub.md#publishing-to-a-hub-by-default).

## Verbs

```bash
scrim add <id> [--title T] [--desc D] [--icon I]  # Register a canvas
scrim post <file|->           # Post one markdown, code or log file as a page; prints its URL
scrim path <id>               # Print the filesystem path for a canvas
scrim list                    # List registered canvases
scrim link [<id>]             # Print a canvas's (or the dashboard's) URL; never opens a browser
scrim open [<id>]             # Print a canvas's (or the dashboard's) URL; add --browser to also open it
scrim rm <id>                 # Remove a canvas from this machine, for good
scrim snap <id> [--label L]   # Snapshot a canvas's current contents
scrim snaps <id>              # List a canvas's snapshots
scrim revert <id> [<snap>]    # Restore a canvas from a snapshot (latest by default)
scrim status                  # Show daemon status
scrim stop                    # Stop the daemon
scrim serve                   # Run the daemon in the foreground
scrim mcp [--http ADDR]       # Serve scrim's verbs as MCP tools (see mcp.md)
scrim push <id> --to URL      # Send a local canvas to a hub (see hub.md)
scrim push <id> --to URL --expected-version VERSION  # Required when shared for editing
scrim share <id> --link       # Mint a share link for a canvas on a hub (or --user, --group, --everyone)
scrim share <id> --user EMAIL --role contributor  # viewer (default), commenter, contributor, or editor; links stay read-only
scrim grants <id>             # List grants and their roles
scrim unshare <id> --link-id ID  # Revoke a share link (or --user, --group, --everyone)
scrim deleted                 # List canvases deleted from a hub that can still be restored
scrim restore <deleted-id>    # Bring one back; --id NEW-ID if its own id is taken
scrim login --hub URL         # Sign this machine in to a hub as you, replacing its earlier login
scrim whoami [--hub URL]      # Show who this machine is on a hub
scrim logout [--hub URL]      # Revoke this machine's device on a hub and forget it
scrim config set publish hub  # Send new canvases to that hub by default (see hub.md)
```

The daemon self-starts on first use of any verb that needs it (`add`, `post`,
`list`, `link`, `open`) and idles down after `--idle-timeout` of inactivity. `scrim mcp`
in local mode self-starts it too, but not at invocation — launching the MCP
server touches no daemon; the first tool call that needs one (`add`,
`post_file`, `list`, `link`) is what starts it.
`snap`/`snaps`/`revert` (and `path`/`rm`'s fallback) are pure filesystem
operations and never self-start the daemon. Run `scrim --help` (or
`scrim <verb> --help`) for the full reference.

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
a convenience. By default `open` just prints the URL plus a one-line stderr hint about how to opt in; pass
`--browser` for a one-off launch, or set `SCRIM_OPEN_BROWSER=1` to make that the
default. When mDNS is active, the URL handed to the browser is the `scrim.local`
one, so it still works when the daemon is bound to an unaddressable host like
`0.0.0.0`. If the launch is requested but fails (e.g. headless environment),
`open` prints a one-line notice on stderr and still exits `0`.

## What a canvas URL serves

The canvas URL (`/c/<id>/`) is scrim's own *canvas shell*: a slim bar with the
canvas's title and a menu (refresh, back to the gallery and, on a hub with
sign-in, the access level, [version history](hub.md#version-history) for editors
and owner-only duplicate/share), wrapping the
canvas itself in a **sandboxed iframe**. The frame runs on an opaque origin, so
canvas script can't read the shell or call scrim's API as you. The shell holds
the one live-reload connection and tells the frame to reload, so a sub-page you
navigated to inside the frame stays put across edits. The frame loads from
`/c/<id>/__raw/<frame token>/`, with the same skeleton wrapping and markdown
rendering as ever. Opening a deeper page in a browser (`/c/<id>/page2.html`)
shows it in the shell as well, at `/c/<id>/?page=page2.html`. Any other request
for a deeper path gets the file itself, with headers that sandbox it if a browser
shows it as a document. A PDF opens in the browser's own viewer on the local
daemon.

### What the sandbox changes for a canvas

Load your own files by **relative** URL (`fetch('data.json')`,
`<img src="chart.png">`), which inherit the frame token. An absolute path such as `/c/<id>/data.json` has no credential inside
the frame and fails. `localStorage`, `sessionStorage`, IndexedDB and
`document.cookie` throw on an opaque origin, so keep state in memory or in the
URL. (A hub [provides `localStorage`](hub.md#localstorage); the local daemon
does not.) Windows a canvas opens (`target="_blank"`, `window.open`) inherit the
sandbox. `alert`/`confirm`, forms, downloads, fullscreen and clipboard writes
still work.

## Gallery dashboard & canvas metadata

The dashboard at `/` is a card gallery: each canvas gets an emoji icon (explicit
via `--icon`, or a deterministic default derived from its ID when omitted), an
accent color (always derived from the ID), its title/description, how long
ago it was last updated, and a live SSE viewer count; both update in place via a short client-side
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
[version you reviewed](hub.md#concurrent-editing). scrim never fills that in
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
several files and no index it opens to a list of links to them, and with no files
at all to a waiting page. Either is replaced by an index as soon as one is
written, with no refresh. Dotfiles are never listed, and a subdirectory without
an index is still a 404.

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

These are the **local daemon's** flags and defaults. (The [hub](hub.md)
overrides several — data dir, host, port, idle timeout, mDNS — and replaces
`--no-auth` with a push-token/CIDR gate.)

| Flag             | Env var             | Default     | Description                        |
|------------------|----------------------|-------------|-------------------------------------|
| `--port`         | `SCRIM_PORT`         | `7777`      | Port the daemon listens on          |
| `--host`         | `SCRIM_HOST`         | `127.0.0.1` | Host the daemon binds to            |
| `--idle-timeout` | `SCRIM_IDLE_TIMEOUT` | `30m`       | Idle time before the daemon exits. `0` or negative disables idle exit entirely — the daemon then only stops via `scrim stop` or a signal |
| `--no-auth`      | `SCRIM_NO_AUTH`      | `false`     | Disable local auth token            |
| `--allow-host`   | `SCRIM_ALLOW_HOST`   |             | Further hostnames to answer to with `--no-auth`, comma-separated (see below) |
| `--no-mdns`      | `SCRIM_NO_MDNS`      | `false`     | Don't advertise over mDNS, even when `--host` binds beyond loopback |
| `--dir`          | `SCRIM_DIR`          | `~/.scrim`  | Directory for canvases + state. A relative value is resolved to an absolute path immediately (against the CLI's cwd), before it's ever handed to a self-started daemon |

## Auth & privacy

### The token in the URL

Every daemon mints a random token at startup and every printed URL includes it;
the first request with a valid token sets a cookie and is redirected to the same
URL with the token stripped, so it doesn't linger in your URL bar or history. If
you open a canvas URL *without* the token (e.g. you copied the address bar after
the redirect, or typed the path by hand) you'll get a **401** — that's the auth
working, not a bug. Re-run `scrim link <id>` to get a fresh tokenized URL, or
run with `--no-auth` on a trusted machine to turn tokens off entirely.

Requests with neither a valid token nor a valid cookie get 401. `SCRIM_NO_AUTH=1`
does the same as `--no-auth`.

With `--no-auth` the daemon answers only to hostnames it knows: IP addresses,
`localhost`, this machine's own name (also as `NAME.local`), the name given to
`--host`, and `scrim.local` when the daemon [advertises it](#beyond-this-machine).
Any other name gets a 403, because a web page could otherwise point its own
hostname at the daemon and read your canvases through your browser. If you reach
it by another name, pass `--allow-host NAME`. A daemon that is already running
keeps the names it started with; run `scrim stop` first.

Either way, the daemon refuses writes a browser sends for another site or another
port on the same machine. The CLI is not affected.

### Beyond this machine

When `--host` binds beyond loopback, the daemon also advertises itself as
`scrim.local` over mDNS unless `--no-mdns` (or `SCRIM_NO_MDNS=1`) is set. While it
does, printed URLs show both the `scrim.local` form and the plain `ip:port` fallback,
since mDNS can be blocked on some networks. There's no cross-network relay —
Tailscale or similar handles viewing from off-network.

### What is kept, and where

Beyond the token-stripping redirect: every response carries `Referrer-Policy:
no-referrer`, canvas content responses are marked `Cache-Control: no-store` so
browsers never retain them, and the daemon's own logging never includes a
request path, canvas ID, query string, or the raw token, at any log level.

`~/.scrim` (or whatever `--dir` points to) is tightened to owner-only access on
every startup — even if an older scrim created it looser: 0700 for the
directory, 0600 for the state and log files.

## Version-skew restart

Every self-start check (`add`, `list`, `link`, `open`, or any verb that talks to
the daemon) compares this CLI binary's own version against the version a running
daemon reports on `/api/status`. A mismatch is treated the same as a stale/dead
daemon: the old one is stopped gracefully and a fresh one is started
transparently — canvases are untouched, since they live on disk independent of
the daemon process. A release binary and `go install ...@vX.Y.Z` both report
that release's version. This check is skipped for an unversioned "dev" build (neither
of those, and no VCS revision), so a `go run`/`go test` build doesn't
restart a real daemon on every invocation. See [stability.md](stability.md).
