# scrim

**See what your coding agent is building, one save at a time.**

Ask for a chart instead of a table in chat. Your agent writes HTML and CSS
into a folder. scrim serves it locally and updates the same browser tab on
every save. One binary, no account, no build step.

![Files being saved on the left while the browser page on the right goes from "Waiting for your agent" to a finished report with a chart, without a refresh](docs/assets/demo.gif)

*Watch a bakery report take shape. A script simulates the agent’s edits on the
left; the browser on the right is running scrim. [Get the report files](docs/examples/bakery).*

## Install

[Download a binary](https://github.com/jedwards1230/scrim/releases/latest) for
Linux or macOS (amd64 or arm64) and put it on your `PATH`. Or, with Go:

```bash
go install github.com/jedwards1230/scrim@latest
```

<details>
<summary>Download, verify and install the binary with Bash</summary>

Run in a fresh directory. If you don't have `shasum`, use `sha256sum -c`.

```bash
file=scrim-$(uname -s | tr A-Z a-z)-$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
curl -fL --remote-name-all https://github.com/jedwards1230/scrim/releases/latest/download/{$file,SHA256SUMS}
grep "$file" SHA256SUMS | shasum -a 256 -c &&
  sudo mkdir -p /usr/local/bin && sudo install "$file" /usr/local/bin/scrim
```

</details>

## Try it without an agent

Run `scrim add hello` and open the URL it prints. Leave that tab open and run:

```bash
printf '# First draft\n' > "$(scrim path hello)/index.md"
```

The waiting page becomes a Markdown preview. Edit the file and save again.
That folder is a **canvas**. To try the demo from a clone of this repo:

```bash
scrim add bakery --title "Bakery week"
cp docs/examples/bakery/{index.html,style.css} "$(scrim path bakery)/"
```

Keep the `?t=…` link private. If you see **401**, run `scrim link bakery`
(or `scrim link hello`) for a fresh link.

## Connect your agent

**Claude Code.** Add scrim's MCP server. Recent versions also load a skill from it that
teaches Claude when and how to use scrim:

```bash
claude mcp add -s user scrim -- scrim mcp
```

[When this works, and what happens when it doesn't](docs/mcp.md#the-agent-skill).

If you installed the old scrim plugin, remove it:

```bash
claude plugin uninstall scrim@jedwards1230-scrim
claude plugin marketplace remove jedwards1230-scrim
```

**Other MCP clients.** `scrim mcp` is a local MCP server. Most clients take a
config like this ([more on the tools](docs/mcp.md)):

```json
{ "mcpServers": { "scrim": { "command": "scrim", "args": ["mcp"] } } }
```

**Want a link other people can open?** Agents use this machine by default, so their
links work only here. If you have a [hub](docs/hub.md), log in and make it the default:

```bash
scrim login --hub https://your-hub.example
scrim config set publish hub
```

Then reconnect your agent. [How it works](docs/hub.md#publishing-to-a-hub-by-default).

**Anything else** that can run a command and write a file works too. Tell it to
run `scrim --help`.

## Try asking for…

These examples use sample data. The agent designs the report and diagram;
scrim formats the log itself.

> Plot the 12 weeks in signups.csv in scrim. Compare the first and last weeks
> and mark the two-day outage in week 9.

<img src="docs/assets/example-report.png" width="640" alt="A report page: a headline, three key numbers and a line chart of weekly signups with the one bad week labelled">

> Draw how an order moves through our checkout service, in scrim.

<img src="docs/assets/example-diagram.png" width="640" alt="A diagram of a checkout service: boxes for the browser, API, inventory, payments, queue, email and warehouse, joined by numbered arrows">

> Run the tests and post the output to scrim so I can read it.

<img src="docs/assets/example-log.png" width="640" alt="A test log shown as a dark page with line numbers and its terminal colors, one failing test in red">

For an existing file, skip the agent: `scrim post test.log` prints a URL.
Post the same file again to update that tab. This also works with Markdown
and source code. Run `scrim link` without a name to find everything in the gallery.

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
sign-in provider to invite someone to view, comment or edit. The hub gallery
shows passive previews and labels, with search, filters and sorting. Editors
and their agents can label canvases; reviewers can suggest labels in comments
or point to an element on an HTML canvas. Your agent can pick up a thread from
its inbox. See [Running a hub](docs/hub.md).

On a hub, a push saves the version it replaces, and anyone who can edit the
canvas can [open and restore it](docs/hub.md#version-history) from the browser.
[Check available capabilities](docs/hub.md#canvas-capabilities) before
using optional features. [Conditional storage writes](docs/hub.md#canvas-storage)
protect a single saved value without rolling back anyone’s data when you
restore the page. A sign-in hub can host [live shared records and uploads](docs/hub.md#shared-collections):
invite Contributors to add data without giving them page-editing access.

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
