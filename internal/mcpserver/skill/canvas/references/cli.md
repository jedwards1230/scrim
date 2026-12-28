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
| `scrim push <id> --to URL` | Uploads a canvas to a hub; only when the user asks |
| `scrim post <file> --to URL` | The same for one file |
| `scrim share <id> --link`, `scrim grants <id>`, `scrim unshare <id> --link-id ID` | Hub sharing |
| `scrim whoami` | Which hub login this machine has |
| `scrim status` / `scrim stop` | The local daemon |

- `add`, `post`, `list`, `link` and `open` start the local daemon when needed. The
  others don't.
- `push` and `post --to` print the URL on stdout, and the owner and who can see it
  on stderr. Read a `warning:` line and pass it on to the user.
- Left to the human: `scrim open`, `scrim login`, `scrim hub`, `scrim serve`, and
  starting a long-running `scrim mcp --http`.
- Local URLs carry a one-time `?t=` token that becomes a cookie. `--no-auth` turns
  that off and `--host` opens the daemon to the network: suggest either only on a
  trusted network, and say so.
