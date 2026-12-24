# scrim

**Give your coding agent a browser tab.**

Your agent writes a file. You see it as a live page that updates as it works.
It's one binary that runs locally, with no account or build step.

![Files being saved on the left while the browser page on the right goes from "Waiting for your agent" to a finished report with a chart, without a refresh](docs/assets/demo.gif)

## Install

scrim runs on Linux and macOS, on amd64 and arm64. Download the
[latest release](https://github.com/jedwards1230/scrim/releases/latest), check it
and put it on your `PATH` (if you don't have `shasum`, use `sha256sum -c`):

```bash
file=scrim-$(uname -s | tr A-Z a-z)-$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
curl -fL --remote-name-all https://github.com/jedwards1230/scrim/releases/latest/download/{$file,SHA256SUMS}
grep "$file" SHA256SUMS | shasum -a 256 -c &&
  sudo mkdir -p /usr/local/bin && sudo install "$file" /usr/local/bin/scrim
```

Or, with Go:

```bash
go install github.com/jedwards1230/scrim@latest
```

## Connect your agent

**Claude Code.** The plugin teaches Claude when and how to use scrim:

```
/plugin marketplace add jedwards1230/scrim
/plugin install scrim@jedwards1230-scrim
```

**Other MCP clients.** `scrim mcp` is a local MCP server. Most clients take a
config like this ([more on the tools](docs/mcp.md)):

```json
{ "mcpServers": { "scrim": { "command": "scrim", "args": ["mcp"] } } }
```

**Anything else** that can run a command and write a file works too. Tell it to
run `scrim --help`.

To try it by hand, run the first line, open the link it prints, then run the
second and watch the page:

```bash
scrim add hello --title "Hello"
echo '<h1>It works</h1>' > "$(scrim path hello)/index.html"
```

The `?t=…` in the link is normal: it's a token that keeps others out, and your
browser remembers it. A **401** means it is missing or out of date, so run
`scrim link hello` for a fresh link.

## Try asking for…

> Read signups.csv and show me in scrim how the quarter went, with a chart.

<img src="docs/assets/example-report.png" width="640" alt="A report page: a headline, three key numbers and a line chart of weekly signups with the one bad week labelled">

> Draw how an order moves through our checkout service, in scrim.

<img src="docs/assets/example-diagram.png" width="640" alt="A diagram of a checkout service: boxes for the browser, API, inventory, payments, queue, email and warehouse, joined by numbered arrows">

> Run the tests and post the output to scrim so I can read it.

<img src="docs/assets/example-log.png" width="640" alt="A test log shown as a dark page with line numbers and its terminal colors, one failing test in red">

The first two are canvases: folders of HTML, CSS, JavaScript or markdown. The
last is `scrim post`, which turns a single markdown, code or log file into a
readable page. All of them show up in a gallery at the address `scrim link`
prints.

## Why not a dev server, or Artifacts?

**A dev server** is the right tool for an app that has one. scrim is for the
pages that don't belong to a project: a report, a mockup, a diagram. There is no
project to set up, no port to pick and no process to look after. It starts when
it's needed and stops when idle.

**Claude's Artifacts** are hosted for you, so there is nothing to install and
they are easy to send to someone. scrim keeps the pages as ordinary files on your
machine, works with any agent, and opens in any browser. By default only your
machine can see them.

## Sharing: run a hub

When pages should outlive your laptop or reach other people, the same binary can
run as a **hub**: a server you host, which other machines push canvases to. Add a
sign-in provider and each person gets private canvases, share links and comments.
It's optional, and nothing above needs it. See [Running a hub](docs/hub.md).

## Docs

- [Local reference](docs/cli.md): every verb and flag, file views, snapshots, tokens and what a canvas's sandbox allows
- [MCP server](docs/mcp.md): tools, local and hub mode, HTTP and OAuth
- [Hub](docs/hub.md), its [identity model](docs/identity.md) and [threat model](docs/threat-model.md)
- [Stability](docs/stability.md): what may change before 1.0

## Contributing

Issues and pull requests are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) covers
building, testing and how releases work.

## License

[MIT](LICENSE)
