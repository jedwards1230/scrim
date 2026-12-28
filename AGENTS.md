# scrim

A projection surface for coding agents: a shared self-starting daemon serves
agent-authored HTML canvases with SSE live-reload; a human views them in a
browser.

## Task map

| Changing… | Start here |
|---|---|
| Product behavior or scope | [PRD](docs/PRD.md), including [what differs today](docs/PRD.md#11-end-state-vs-today); [compatibility policy](docs/stability.md) |
| Local CLI, file views, or daemon lifecycle | [Local reference](docs/cli.md) and [request flow](docs/PRD.md#8-architecture) |
| Hub serving, push, or a machine API route | [Hub guide](docs/hub.md), [local/hub route boundary](docs/hub.md#local-vs-hub), [OpenAPI](api/openapi.yaml) |
| Sign-in, ownership, grants, or credentials | [Identity](docs/identity.md) and [threat model](docs/threat-model.md) |
| MCP tools, local/hub transport, or OAuth | [MCP reference](docs/mcp.md) |
| MCP Apps (pages a chat shows for a tool), or the browser's markdown editor | [views/README](views/README.md); edit `views/`, never the built `internal/mcpserver/views/*.html` or `internal/server/assets/editor.html.gz` |
| Hub or MCP deployment | [Chart guide](deploy/charts/scrim/README.md): stateful browser-facing hub and stateless agent-facing MCP |
| Verification or PR preparation | [Testing strategy](docs/testing-strategy.md) and [CONTRIBUTING](CONTRIBUTING.md) |

## Invariants

1. **The local daemon must not gain hub behavior, dependencies, or routes.**
   `server.New` leaves `hubCfg` nil and keeps capability-token `withAuth`, not
   `withHubGate` or a CIDR gate. Hub-only routes must be absent (404), not
   merely unauthorized. See [the regression test](internal/server/hub_test.go).
2. **Hub mode is decided once.** Use `Server.HubMode()` for mode-specific rules;
   don't re-derive it from `oidcAuth`. Open and Accounts modes have distinct
   authorization models; see [Hub modes](docs/hub.md#hub-modes).
3. **Logs must not expose paths, canvas IDs, or tokens.** Use `internal/logging`
   for server logging, including startup housekeeping and `http.Server.ErrorLog`.
4. **Keep the binary cross-compilable without CGO.** `main.go` dispatches to
   `internal/cli`; business logic lives under `internal/`. Add direct
   dependencies only when needed.

## Gotchas

- Don't test against `~/.scrim` or port `7777`: even `scrim stop` can kill
  a real session. Use a fresh `--dir`/`SCRIM_DIR` and a non-default port.
  See [test isolation](docs/testing-strategy.md#fixture-isolation) for suite-specific setup.
- Building from a checkout can trigger a version-skew restart of a real
  daemon if you forget isolation. The version comes from ldflags or build
  info; use `version.Short()` / `version.Info()`, not a hardcoded string.
  See [Version-skew restart](docs/cli.md#version-skew-restart).
- Never point fixture commands at a live hub, credential store or IdP. Use
  the isolated test harnesses linked above.

## Visible changes

Without waiting for a prompt, [capture and inspect the changed UI](docs/testing-strategy.md#visual-evidence-for-prs)
and embed the result in the PR description before requesting review. Refresh it
when the UI changes. If any step is unsafe or unavailable, give the limitation,
exact reproduction steps and checks actually run instead. Skip nonvisual changes.
