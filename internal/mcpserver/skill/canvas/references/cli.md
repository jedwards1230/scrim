# The scrim command

Prefer the MCP tools when you have them. The command does the same from a shell. If
`command -v scrim` finds nothing, tell the user where to get it
(`github.com/jedwards1230/scrim/releases`, or
`go install github.com/jedwards1230/scrim@latest`) and don't install it yourself.

| Command | Does |
|---|---|
| `scrim add <id> [--title T] [--desc D] [--icon I]` | Creates a canvas; prints its directory, then its URL |
| `scrim link [<id>]` | Prints a canvas's URL, or the gallery's |
| `scrim post <file>`, `cmd \| scrim post - --name build.log` | Shows one file as a page; the same file updates the same URL |
| `scrim path <id>` / `scrim list` / `scrim rm <id>` | Directory / all canvases / remove |
| `scrim snap <id>` / `scrim snaps <id>` / `scrim revert <id> [<snap>]` | Save / list / restore |
| `scrim push <id> [--to URL]` | Uploads a canvas to a hub; when the user asks, or when publishing is the default |
| `scrim config` | Shows where new canvases go: `publish: local`, or `publish: hub URL` |
| `scrim post <file> --to URL` | The same for one file |
| `scrim share <id> --link`, `scrim grants <id>`, `scrim unshare <id> --link-id ID` | Hub sharing |
| `scrim deleted`, `scrim restore <deleted-id> [--id NEW]` | Lists the canvases deleted from a hub that can still be restored / brings one back |
| `scrim whoami` | Which hub login this machine has |
| `scrim status` / `scrim stop` | The local daemon |

- `add`, `post`, `list`, `link` and `open` start the local daemon when needed. The
  others don't.
- `push` and `post --to` print the URL on stdout, and the owner and who can see it
  on stderr. Read a `warning:` line and pass it on to the user.
- With `publish: hub`, `add` prints a local directory and the hub URL. The page
  isn't on the hub until you `scrim push <id>`, and again after each change. `post`
  and `link` use the hub too; `--local` overrides, only when the user asks.
- Left to the human: `scrim open`, `scrim login`, `scrim config set`, `scrim hub`, `scrim serve`, and
  starting a long-running `scrim mcp --http`.
- `rm` removes a canvas from this machine for good; `snap` doesn't save it. Deleting
  one from a hub is for the MCP `rm` tool or the hub's page.
- Local URLs carry a one-time `?t=` token that becomes a cookie. `--no-auth` turns
  that off and `--host` opens the daemon to the network: suggest either only on a
  trusted network, and say so.
