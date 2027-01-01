# scrim — Product Requirements Document

> **Status:** as-realized, plus collaboration intent · 2026-09-05 · owner: jedwards1230 · repo: [jedwards1230/scrim](https://github.com/jedwards1230/scrim)
> **Supersedes and replaces** a private pre-build plan
> (2026-07-02), written before this repo existed. That document has been **deleted** — everything
> worth keeping from it, including the 2026-07 alternatives survey (§2.1) and the reasoning that
> rejected the relay model (§8.1), is absorbed here. §14 records where the built product diverged
> from that plan.
>
> This describes the product **fully realized** — the contract scrim is meant to honor, not a
> task list. Open work lives in GitHub issues; §11 is a thin index into them.
>
> **How to read a claim here.** Except in §11 and §12, this document describes the *intended* end
> state. Where intent and reality differ the text says so inline and §11 carries the tracking
> issue; anything marked **(not built)** does not exist in the binary today. A sentence with no
> such marker describes shipped behavior.
>
> **Amended 2026-09-05.** The 2026-08-22 document described a product with two users — an agent
> that writes and a human that looks — and treated identity as plumbing for attribution. That
> under-served a third role the hub already creates the moment anything is shared: a
> **collaborator** who did not author the canvas, arrives from a link, and needs to respond. §3
> now names that role, §7.9 specifies the surface it needs, and §13.6–§13.13 record the eight
> decisions taken to close the gap. Of that surface only the canvas shell has shipped; the rest is
> **(not built)**.
>
> **Amended 2026-12-22.** §6 and §7.6 now record the device model
> ([#184](https://github.com/jedwards1230/scrim/issues/184)): access belongs to people, and their
> browsers, CLIs and agents are revocable things acting for them.

### Where this sits among scrim's docs

This is the top of the tree: the product contract, and the only document that states intent for
surfaces that do not exist yet. It does not restate the reference docs, and where it disagrees
with one of them, the disagreement is a bug in one of the two — not a layering rule.

| Doc | Holds |
|---|---|
| `docs/PRD.md` (this) | Product contract, end state, locked decisions, intent vs. today |
| [`docs/cli.md`](cli.md) | The local tool: verbs, flags, file views, auth |
| [`docs/hub.md`](hub.md) | Operating the hub: deployment, flags, storage, upgrade |
| [`docs/identity.md`](identity.md) | The device model, every credential, OIDC login, ownership and grants |
| [`docs/mcp.md`](mcp.md) | The MCP server: transports, tools, OAuth resource mode |
| [`docs/stability.md`](stability.md) | Pre-1.0 compatibility, migrations, what a release may change |
| [`docs/testing-strategy.md`](testing-strategy.md) | Test doctrine, coverage gaps, the *proposed* benchmark regime (§10) |
| [`docs/threat-model.md`](threat-model.md) | Assets, adversaries, trust boundaries (§12.1) |

## 1. What it is

`scrim` is a single Go binary that gives a coding agent a **projection surface**: the agent
writes plain HTML (or CSS/JS/assets) into a canvas directory, scrim serves it at a stable URL
with instant live-reload over SSE, and a human watches from a browser. No build step, no
framework, no chat window. Named for the theater fabric you project onto.

The default experience is entirely local: a self-starting loopback daemon on your own machine
with zero setup. An optional **hub** — the same binary in `scrim hub` mode — is a durable,
network-reachable store that canvases are *pushed* to, so work survives the machine that made
it and can be shared with other people. A localhost-only user never touches the hub and sees no
trace of it.

The hub is also where scrim stops being a single-player tool. Once a canvas can be handed to
someone else, the person receiving it needs more than bytes over HTTP — they need to know what
they are looking at, how it got there, and how to say something back. That surface is specified
in §7.9; beyond the canvas shell it is **(not built)**.

Lineage: scrim distills OpenClaw's canvas plugin (static serve + file-watch + reload-over-socket)
into a standalone tool, dropping the gateway/paired-node machinery it was entangled with.

## 2. Problem

A coding agent can produce a report, a dashboard, a diagram, or a working UI in seconds — and
then has nowhere to put it. The output lands as a wall of markdown in a terminal, or as a file
the human must find and open by hand, re-opening it after every edit. The feedback loop that
makes visual work worth doing is missing.

scrim's wager is that the primitive is smaller than anything on offer: **a directory, a URL, and
a reload event**. The agent already knows how to write files. Everything else is plumbing that
should be invisible to it.

That solves the outbound half. The inbound half is still missing: a person looking at the canvas
has nowhere to put a reaction. "The third chart is wrong" travels back through whatever chat
window the link arrived in, gets retyped by hand, and reaches the agent stripped of the context
that made it obvious — the same out-of-band shuffling the outbound half exists to remove. A
projection surface that only projects leaves the human a spectator. The loop closes when the
response travels the same path as the artifact (§7.9).

### 2.1 Alternatives considered and rejected

A survey in 2026-07, before any code was written, found nothing that fit. Recorded here because
the gaps it identified are the requirements scrim exists to meet — a future reader asking "why
not just use X?" should find the answer without archaeology.

**Every verdict below is as surveyed in 2026-07 and is not maintained.** These are third-party
projects that move; the star counts and capability claims were true then and may not be now. They
are kept for the *shape* of the gap each one left, not as current competitive intelligence. The
paragraph after the table is the durable part — re-derive a verdict before relying on one.

| Alternative | Verdict as surveyed 2026-07 |
|---|---|
| [`dvdsgl/claude-canvas`](https://github.com/dvdsgl/claude-canvas) | tmux/TUI-bound. Renders in a terminal, so it cannot show a real web page — the exact thing agents are good at producing. |
| [`yujiosaka/mcp-html-sync-server`](https://github.com/yujiosaka/mcp-html-sync-server) | Unproven (1★, no track record). Wrong risk profile for something in the path of every agent's output. |
| MCP Apps (MCP-ecosystem UI extension; no single repo surveyed) | Renders only inside chat-window hosts. Requires the human to be looking at the chat client, which defeats the "leave a browser tab open on a second screen" workflow. |
| Claude Desktop Preview (Anthropic product) | Desktop-only. Cannot serve a phone, a tablet, a TV, or another machine on the LAN. |
| Artifacts (Anthropic product) | Cloud- and plan-gated. Content leaves the machine, and availability depends on a subscription tier rather than on a binary being on `PATH`. |

The common failure runs through all five: each either **owned the rendering surface** (so the
agent writes into someone else's format), **required a specific host to be watching** (so the
human must be in a particular app), or **lived somewhere the agent's files were not** (so the
files must be uploaded rather than simply written). scrim inverts all three — the agent writes
ordinary files to an ordinary directory, and any browser on any device can watch.

## 3. Users & core workflows

Three user classes, all first-class. The product succeeds only if it serves them at once.

### The coding agent (writer)

The agent must be able to project without thinking about serving. The loop is three steps and
never grows:

```
scrim add report --title "Sales report"   # register canvas → prints its directory + URL
# ...agent writes index.html into the printed directory...
scrim link report                          # print the URL to surface to the human
```

The daemon self-starts on the first verb that needs it. Every file save reloads the browser.
The agent never restarts anything, never picks a port, never manages a process.

Agents that speak MCP skip the shell entirely — `scrim mcp` exposes the same operations as
MCP tools against the same code paths (§7.5). An agent running against a remote hub authors with
`write_file`/`edit_file` and never touches a local disk at all.

Two safety rules bound agent behavior, enforced by the surface itself rather than by
convention:

- **An agent must never launch a browser.** `link` prints a URL and *cannot* open anything;
  there is no MCP `open` tool and no flag that changes this. `open --browser` exists for a
  human at their own keyboard. Popping a tab on someone's machine unprompted is a surprise,
  not a convenience.
- **An agent must surface the URL in its own reply** after every `add` and after any major
  update. Verifying the render with the agent's own headless tooling is not a substitute —
  the human cannot see what the agent saw.

### The human (watcher)

The human's job is to *look*. They open one URL and leave the tab there; the page reloads
itself as the agent works. They never run a build, never refresh, never hunt for a file path.

On a hub they get more: a gallery at `/` with passive browser previews of the canvases
they can see. The browser renders the canvas's index or single posted file directly,
with the normal waiting or unsupported-file fallback. The hub doesn't make screenshots,
and the previews don't run scripts, load external assets, or count as viewers. Open a
canvas for interactivity and live reload. Canvases are private by default, with the
owner's identity attached. Owners can share a canvas with a person, a group, everyone,
or an unguessable link. People can sign in a CLI or agent as a device of theirs, so what
it makes belongs to them rather than to a shared admin credential.

The moment they use any of that they create the third role below — and every capability in this
paragraph is reached from the *gallery*, which is exactly the page a person arriving from a
shared link has never seen.

### The collaborator (recipient)

The role this document under-served until 2026-09-05, and the one every grant creates. A
collaborator did not author the canvas and may not know what scrim is. They arrive from a link
someone sent them, so **that one URL is the entire product to them**: they will not run the CLI,
will not see the gallery first, and will not read this document.

Their loop mirrors the agent's, and is also three steps:

```
open the link → look → say something back
```

Only the first two work today. **(Not built: the third.)**

Three things this role needs that the 2026-08 design did not provide:

- **Proof of what they are looking at.** Shipped: the canvas shell (§7.9) frames the canvas under
  its title, owner and last update.
- **A way in when they are not signed in.** A grant is silent, so their first contact is often a
  URL that bounces them to an IdP login form with no explanation of what they were reaching for.
- **A way to respond in place.** See §7.9. Without it the round trip leaves the product.

A fourth need is a *property* rather than a feature: **their lower privilege must be legible.**
The gallery and shell show one role: Owner, Editor, Commenter or Viewer. Share, Duplicate and Delete stay
with the owner; the gallery offers Share and Delete on each of the owner's cards.

### The operator (hub only)

Someone has to run the hub. That person deploys one container against one volume, sets a push
token, and points an IdP at it. A Helm chart in this repo packages that for Kubernetes (§9); the
cluster-*specific* topology around it is deliberately not scrim's concern — the hub must remain
fully usable as a standalone binary, chart or no chart.

## 4. Goals

1. **The agent loop is three steps and never grows.** `add` → write files → `link`. Any feature
   that adds a step to the common path has failed.
2. **Zero setup for the local case.** One binary, no config file, no daemon to install, no port
   to choose. First verb self-starts; idle daemon self-stops.
3. **Secure by default, everywhere.** Loopback bind, capability token always minted, owner-only
   file permissions. Every widening of exposure is an explicit opt-in flag, and every one of
   them fails closed when misconfigured.
4. **Raw web, no framework.** HTML/CSS/JS as authored. No build step, no bundler, no HMR, no
   declarative UI layer. A full `location.reload()` is the whole reload model.
5. **The hub is additive.** The local path gets zero new behavior, dependencies, or HTTP surface
   from hub mode — a hard invariant with a test that enforces it.
6. **Agent-native, not agent-adapted.** The MCP surface is a first-class transport for the same
   operations, not a wrapper bolted onto a CLI.
7. **Small and cross-compilable.** Seven direct dependencies, no CGO, four release platforms (linux and darwin, amd64 and arm64).
8. **The human's reply is as cheap as the agent's push. (Not built.)** A person who opens a shared
   canvas can respond to it — in place, on the page, in a form the agent that made it can read —
   without leaving the canvas or opening another tool. A feedback surface the human must exit the
   canvas to reach has already lost the round trip goal 1 protects on the writing side.

## 5. Non-goals

| Non-goal | Standing |
|---|---|
| Build steps, bundling, HMR, framework integration | **Firm.** Full-page reload is the model. |
| A declarative UI / A2UI layer | **Firm.** Agents write HTML; that is the point. |
| Rendering verification (screenshot/DOM assert) | **Firm.** The agent's own tooling (Playwright MCP, `curl`) does this. scrim serves; it does not inspect. |
| A reverse-tunnel relay to live local daemons | **Firm — and reaffirmed by construction.** The hub is a *central store* clients push to, not a proxy. This dissolved the URL-rewriting, token-vault, and node-spoofing problems a relay carried. |
| Public-internet exposure by default | **Firm, reaffirmed 2026-09-05** (§13.8). LAN/Tailscale + IdP. Anything wider is the environment's job. |
| An anonymous `public` grant kind | **Firm** (§13.8). `everyone` means every *authenticated* principal; `link` is the widest anonymous reach and stays a bearer secret rather than an open door. A canvas readable with no credential at all makes the hub a publishing platform, which is a different product with a different threat model. |
| Outbound notification (email/SMTP/webhook) when a canvas is shared | **Deferred by decision** (§13.10). Sharing stays silent and the sharer sends the link. A new outbound dependency in a seven-dependency binary needs a stronger case than the one that exists today; revisit once the collaborator flow is real enough to have a complaint. |
| Deployment manifests (K8s, ingress) in this repo | **Reversed, narrowly.** A Helm chart ships at `deploy/charts/scrim` — two workloads (`hub`, `mcp`), their ingresses, and a NetworkPolicy, with Secrets referenced by name — CI-gated by `chart-lint` (§10) and published to `oci://ghcr.io/jedwards1230/charts` on every release (§9). What stays out is the cluster-*specific* wiring. The chart is optional packaging: the hub is still fully usable standalone. |
| A Windows build | **Dropped 2026-12-22** (§13.1). It shipped without ever being run in CI. Linux and macOS are the supported platforms. |
| Generated OpenAPI / client codegen | **Firm.** The spec is hand-authored and CI-linted. |
| Browser-driven tests of the reload script | **Firm.** Four statements of JS, already exercised end-to-end (`scripts/e2e.sh` scenarios 3 and 15 assert a real `event: reload` reaches a real client; 17 and the hub scenario assert the injection itself); a real browser would be the flakiest thing in the repo. |
| Load-generation harness (`k6`/`vegeta`) | **Firm.** It would measure GitHub's runners, not scrim. |
| Auto-issue-filing from benchmark results | **Firm.** Conditional on the benchmark regime in §10 ever being built — **it is not today**. If it is, it reports to a human and never opens issues: the machinery would outlive the signal. |
| Markdown and file rendering | **Reversed.** `index.md` renders as a directory index, and any file has a rendered view at `?view` (§7.10). The plain URL still returns the raw file (`jedwards1230/scrim#101`). On a hub, a canvas that is one markdown file can be edited in the browser (§7.11). Editing other kinds of file, search, and paging through very large files stay out. |
| Snapshot/versioning | **Reversed.** `snap`/`snaps`/`revert` shipped as filesystem versioning. |
| Cross-network sharing | **Reversed.** The hub shipped and is deployed. |
| A trusted-proxy layer consuming validated forwarded addresses | **Deferred**, not refused. Today CIDR is checked on `RemoteAddr` only (§12). |
| Canvas archive tier and opt-in TTL | **Deferred by decision** (§13.4). List filtering (`#102`) ships alone; archive and TTL only earn their complexity once the collection is genuinely large. |

## 6. Locked product decisions

| Decision | Choice | Why |
|---|---|---|
| Language | Go, stdlib `net/http` + `embed`, no CGO | Must cross-compile without a C toolchain; single static binary is the whole distribution story. |
| Dependencies | 7 direct, and adding one needs a real justification | Every dependency is supply-chain surface on a tool that serves agent-authored content. |
| Process model | Shared self-starting daemon per machine, fixed default port `7777`, canvases at `/c/<id>/` | The agent must never pick a port or manage a process. |
| Lifecycle | Idle spindown is a hard requirement; canvas files persist | No week-old orphan daemons holding ports. An open kiosk tab (live SSE) counts as in-use and prevents reaping. |
| Reload | fsnotify → SSE → full `location.reload()` | No WebSocket, no HMR, no build step. Debounced 200ms, coalesced. |
| Content | Raw HTML/CSS/JS; bare fragments auto-wrapped in a themed skeleton; `index.md` renders; one posted file renders as its own page (§7.10) | An agent should be able to write a `<div>` and get a readable page. |
| Bind | `127.0.0.1` default; `--host` opts into LAN | Secure by default. |
| Auth (local) | Capability token always minted, embedded in printed URLs (`?t=` → cookie), constant-time compared; `--no-auth` opts out | Trusted-LAN kiosk use is real, but must be the exception you asked for. |
| Auth (hub) | Push token required — the hub refuses to start without one | Write access places content on a trusted domain. Fail closed. |
| Hub modes | **Open** (no accounts: network gate plus admin push token) and **Accounts** (OIDC). The mode follows the OIDC config; `--mode` only pins it | The two trust models need different rules, so they get names and one value to key off. Config that contradicts a pinned mode refuses to start. Rejected: one set of rules for both, since a recovery-only admin token would leave an Open hub unable to create a canvas. |
| Identity (hub) | OIDC discovery-driven and IdP-neutral; canvases private by default with an owner + grants. On an Accounts hub owners, user grants, devices and the disable switch go by the account's `sub`; an address stands for a person only once they sign in with it verified. An Open hub has no accounts and matches the email string | Never special-case an IdP's URL shape. Audience pinned by value, scope names neutral. Rejected: matching on email everywhere, since an address can change, be reassigned, or be asserted unverified. |
| Agents and CLIs | Each is a **device of a person**, acting as them with no allowance of its own; what it creates is owner-only until shared. The control is revocation | A canvas an agent makes is its person's canvas. Rejected, and removed: a per-device allowance (`allowed_grant_targets`, `auto_share`), which is complexity a single person does not need. |
| Device credential | One opaque token, `scrim_dev_…`, stored as a hash, ending after 90 days unused and 365 days regardless | The prefix lets secret scanners catch a leak, and the two expiries bound one nobody notices. Rejected: short-lived access tokens with a rotating refresh secret, which break a static token in a plugin config or a Kubernetes Secret, and make parallel `scrim mcp` processes race on rotation. |
| CLI sign-in | `scrim login`: a loopback redirect with PKCE, after which the hub issues its own device token. `--token-stdin` covers headless machines. The token is stored in a `0600` file | The hub lists and revokes every device itself, and the IdP's token never reaches the device. Rejected: a device-code flow run by the hub (device-code phishing: a person can be talked into approving someone else's code), the IdP's own device grant (revocation split across two systems), and an OS keyring (the dependency rule). |
| Shared `scrim mcp` → hub | A narrow **attestor** credential, good only for "on behalf of this person" and never admin | A compromised MCP server is then not an admin compromise. Rejected: passing the client's own token through (forbidden by the MCP spec), and, for now, OAuth token exchange (`#214`), which is heavy and IdP-specific. It replaced the admin push token in that role. |
| Admin push token | Recovery-only on an Accounts hub: it reads, fixes, transfers and migrates, and creates no canvas or device. Root write credential on an Open hub. Refused with a forwarded actor on both | A canvas belongs to the person who made it, so a credential that is nobody makes none. It consults no identity store to get in, so reading and fixing still work when one is broken. Rejected: recovery-only everywhere, because on an Open hub it is the only root write credential. |
| Admin-owned canvases | An operator migration moves them all to one configured account; any other move is the operator's transfer | Ownership moves only by a deliberate operator act. Rejected, and removed: **Claim**, a stopgap that let a signed-in viewer take over an admin-owned canvas. |
| Browser launch | `link` (print-only, cannot launch) split from `open` (opt-in `--browser`) | The agent-safe path must be structurally incapable of the unsafe thing. |
| Discovery | mDNS `scrim.local` advertised only when bound beyond loopback | Zero broadcast footprint in the default case. |
| Distribution | `go install`, signed release binaries (4 platforms: linux and darwin, amd64 and arm64), GHCR multi-arch image | The binary is the source of truth, and it carries the agent skill. |
| Skill home | Built into the binary and served by `scrim mcp` | The skill always matches the tool it documents, with nothing else to install or version. |
| Versioning | Pre-1.0; on-disk layout may change between minors; migrations forward-only | Honest about the surface still settling. |
| Permission hardening failure | Hard-fail, unless `--allow-weak-permissions` **(not built)** is passed explicitly | Fail closed by default; never silently downgrade to a world-readable directory, but never strand a user with no recourse either. |
| Write-level sharing | Per-canvas Viewer, Commenter and Editor grants; an Editor grant requires `If-Match` for everyone | Independent of IdP tiers. Links are always read-only; callers can guard against stale writes. |
| Canvas chrome | A scrim-owned wrapper page at `/c/<id>/`, the canvas shell, holding the canvas in an iframe sandboxed onto an opaque origin (§7.9) | Share, history, and comment controls must not run inside agent-authored JS. §12.1 commits to never protecting the viewer from the canvas, so chrome injected into the document would be readable, tamperable, and hideable by the very content it describes. |
| Roles **(not built)** | Three principal roles — `admin`, `member`, `guest` — derived from an IdP claim, never a user list scrim stores itself | Ownership plus a shared admin *token* is an ACL, not a user model: no principal can reassign an orphaned canvas or be de-privileged. Deriving from a claim preserves "any user the IdP authenticates is accepted, no list to pre-seed". |
| Public sharing | No anonymous `public` grant; `link` is the widest anonymous reach | See §5 and §13.8. Reversing it would put canvas bytes on the open internet, which the threat model does not cover and a private-network IdP cannot serve (§12). |
| Comments | Multiple threads per canvas, each comment stamped with the version it reviews; optional HTML element anchors fixed to the thread's root version; readable, writable and assignable to agents with an MCP inbox | The version stamp keeps "this looks wrong" meaningful after the next push. An anchor helps locate the feedback on the reviewed version; a rewrite must never silently retarget it. Agent-readable feedback is what makes this scrim's loop rather than a comment widget. |
| Grantee directory | None; autocomplete is the hub's own observed-principal registry, display-only | A provider-specific client dies with the provider: the one that existed named an IdP scrim had already migrated off (§13.11). Any future source must be IdP-neutral, per the "never special-case an IdP" decision above. |

### 6.1 What 1.0 means

Everything above is stated pre-1.0, which is a real caveat and not a hedge: §6 says the on-disk
layout may change between minors, and §10 says migrations are forward-only. That licence has to
end somewhere, and this is where. **(Not built — this is the target, not a shipped promise.)**

1.0 is the release at which these freeze under semver, and a break in any of them requires 2.0:

| Surface | Frozen at 1.0 | Still free to change |
|---|---|---|
| CLI | Verb names, their positional arguments, exit-code meanings (§7.7), and the fact that stdout carries only the verb's output | Help text, warning wording, new optional flags, new verbs |
| Flags & env | Every flag and `SCRIM_*` name in §7.2, and its default | Additional flags; a default may change only in a major |
| HTTP | Every path, method, and status in §7.3; the JSON error envelope; the documented caps as *minimums* | Response fields may be added, never removed or retyped; caps may rise |
| SSE | The `reload`, `state` and `updated` event names, `state` opening every connection, the heartbeat form, and reconnect being client-driven | Heartbeat interval, debounce window |
| MCP | Tool names, their required arguments, and their read/write scopes | Descriptions, annotations, optional arguments, new tools |
| On disk | The data-dir shape in §7.6, and that a canvas directory holds exactly what was written into it | Metadata *contents* within a migrated schema |

Two commitments outlive the version number and are **not** waiting on 1.0, because breaking them
is a data-loss bug at any version: **canvas content is never rewritten by scrim**, and **an
upgrade never requires a manual migration step**.

What 1.0 does *not* require: feature completeness. Every **(not built)** item in this document may
still be unbuilt at 1.0. The gate is that the surface has stopped moving, not that it has stopped
growing — plus the merge protection in §13.3 *enforcing*, not merely existing. That part is met:
the ruleset requires the `CI` check, and that check fails unless every job succeeded (§10).

## 7. Product surface

The complete intended contract. This is the lookup section.

### 7.1 CLI verbs

| Verb | Purpose | Self-starts daemon |
|---|---|---|
| `add <id> [--title T] [--desc D] [--icon I]` | Register a canvas; print its directory + URL | yes |
| `post <file\|-> [--name N] [--title T] [--id ID] [--to URL [--token T] [--expected-version VERSION]]` | Put one file in a canvas of its own, which opens as its rendered page (§7.10); print the URL. Never launches a browser | yes (no with `--to`) |
| `path <id>` | Print a canvas's on-disk directory | no (pure filesystem) |
| `list` | List canvases and their URLs | yes |
| `link [<id>]` | Print a canvas URL, or the gallery URL. **Never launches a browser** | yes |
| `open [<id>] [--browser]` | Print the URL; launch a browser only with `--browser` or `SCRIM_OPEN_BROWSER` | yes |
| `rm <id>` | Delete a local canvas for good (via daemon if healthy, else directly) | no |
| `snap <id> [--label L]` | Snapshot the canvas's current contents | no |
| `snaps <id>` | List snapshots, newest first | no |
| `revert <id> [<snap>]` | Restore from a snapshot (latest by default), safety-snapshotting first | no |
| `status` | Daemon health, port, token state | no |
| `stop` | Stop the daemon (waits ≤5s for exit); canvases persist | no |
| `serve` | Run the daemon in the foreground — what self-start re-execs | n/a |
| `hub` | Run the durable shared store (§7.6) | n/a |
| `share <id> (--link \| --everyone \| --user E \| --group G) [--hub URL]`, `grants <id>`, `unshare <id> (--link-id ID \| …)` | Add, list and remove role grants (`viewer`, `commenter`, `contributor`, `editor`). `share --link` prints the one-time share URL on stdout, its link id on stderr | no (never touches the local daemon) |
| `deleted [--hub URL]`, `restore <deleted-id> [--id NEW-ID] [--hub URL]` | List the canvases deleted from a hub that can still be restored; bring one back and print its URL (§7.8) | no (never touches the local daemon) |
| `login --hub URL [--name N] [--no-browser] [--token-stdin] [--keep-old]` | Sign this machine in to a hub as a device of yours, revoking the one its earlier browser login made (§7.6) | no |
| `logout [--hub URL]`, `whoami [--hub URL]` | Revoke this machine's own device; show who its token acts as | no |
| `push <id> --to URL [--token T] [--expected-version VERSION \| --watch]` | Tar a local canvas and push it to a hub. The token (`--token`, else `SCRIM_PUSH_TOKEN` unless the publish setting picked the hub, else the stored login) decides the owner; stdout is the URL, stderr the owner and who can see it | no (never touches the local daemon) |
| `mcp [--http ADDR]` | Run the MCP server (§7.5) | lazily, in local mode |

### 7.2 Flags & environment

Common to every local verb:

| Flag | Env | Default |
|---|---|---|
| `--dir DIR` | `SCRIM_DIR` | `~/.scrim` |
| `--host HOST` | `SCRIM_HOST` | `127.0.0.1` |
| `--port PORT` | `SCRIM_PORT` | `7777` |
| `--idle-timeout DUR` | `SCRIM_IDLE_TIMEOUT` | `30m` (≤0 disables idle exit) |
| `--no-auth` | `SCRIM_NO_AUTH` | `false` |
| `--allow-host` | `SCRIM_ALLOW_HOST` | none |
| `--no-mdns` | `SCRIM_NO_MDNS` | `false` |
| — | `SCRIM_OPEN_BROWSER` | unset (`open` only) |

`scrim hub` carries its own flagset: `--data`/`SCRIM_HUB_DATA` (`~/.scrim-hub`), `--host`
(`0.0.0.0`), `--port`/`SCRIM_PORT` (`7788`), `--push-token`/`SCRIM_PUSH_TOKEN` (**required**),
`--attestor-token-file`/`SCRIM_ATTESTOR_TOKEN_FILE` or `--attestor-token`/`SCRIM_ATTESTOR_TOKEN`,
`--mode`/`SCRIM_HUB_MODE`, `--operator-email`/`SCRIM_OPERATOR_EMAIL`,
`--read-token`/`SCRIM_READ_TOKEN`, `--allow`/`SCRIM_HUB_ALLOW` (`127.0.0.0/8,::1/128`),
`--deleted-retention`/`SCRIM_HUB_DELETED_RETENTION` (`720h`; `0` deletes at once),
`--idle-timeout` (disabled), `--no-mdns` (on), the `--oidc-*` family (`issuer`, `client-id`,
`client-secret`, `redirect-url`, `post-logout-redirect-url`, `scopes`, `session-secret`,
`session-ttl`, `session-max-lifetime`, `secure-cookies`), and `--tool-servers-file`/
`SCRIM_TOOL_SERVERS_FILE` with `--tool-secret-file`/`SCRIM_TOOL_SECRET_FILE` and
`--tool-page-authors`/`SCRIM_TOOL_PAGE_AUTHORS` (off).

`--oidc-session-ttl` (default `168h`) is an **idle** window, not an absolute lifetime: using a
session slides its deadline forward, so an active user is never signed out mid-use.
`--oidc-session-max-lifetime` (default `720h`) is the absolute cap from login that renewal can
never cross.

`--oidc-post-logout-redirect-url` is optional and off by default. Set it only to a URL the IdP
has registered as a valid post-logout redirect — an unregistered value is rejected by the
provider — and with it unset the IdP simply shows its own signed-out page. Pointing it at
scrim's own `/logged-out` (§7.3) lands the user on a signed-out page instead of the IdP's.

**Grantee autocomplete runs on the observed-principal registry alone.** You get people the hub has
already seen, and type a full email address for anyone else. There is no directory source to
configure (§13.11).

`scrim mcp` adds `--http ADDR`, `--allow-lan`, `--allow-host NAMES`, `--hub URL`, `--hub-public-url` (`SCRIM_HUB_PUBLIC_URL`),
`--hub-token-file` (falls back to `SCRIM_PUSH_TOKEN`) or `--hub-attestor-file`
(`SCRIM_ATTESTOR_TOKEN`), and `--oauth-{issuer,audience,resource}`
(`SCRIM_MCP_OAUTH_ISSUER` / `_AUDIENCE` / `_RESOURCE`).

### 7.3 HTTP surface

Registered on every daemon, local and hub:

| Method | Path | Purpose |
|---|---|---|
| GET | `/` | Gallery dashboard |
| GET | `/c`, `/c/` | 302 → `/` |
| GET | `/c/{id}` | 301 → `/c/{id}/` |
| GET | `/c/{id}/__events` | SSE live-reload stream |
| GET | `/c/{id}/favicon.ico` | Static or generated favicon |
| GET | `/c/{id}/` | The canvas shell (§7.9) |
| GET | `/c/{id}/__raw/{token}/{rest...}` | The framed canvas, authorized by a frame token |
| GET | `/c/{id}/{rest...}` | Static canvas serving + reload injection; `?view` returns the file's rendered page (§7.10) |
| GET | `/api/status` | Health/status JSON |
| GET/POST | `/api/canvases` | List / create |
| DELETE | `/api/canvases/{id}` | Delete |
| POST | `/api/stop` | Graceful shutdown (on a hub, the admin push token is the only accepted credential) |

Hub-only additions — the **machine API**, documented as a hand-authored OpenAPI 3.1 spec at
`api/openapi.yaml` and served at `GET /api/openapi.yaml`:

| Group | Routes |
|---|---|
| files | `GET .../files`, `GET`/`PUT`/`PATCH .../files/{path...}` |
| push/post/copy | `POST /api/push/{id}`, `PUT /api/push/{id}`, `POST /api/canvases/{id}/copy` |
| snapshots | `GET`/`POST .../snapshots`, `GET .../snapshots/{name}/files/{path...}`, `POST .../snapshots/{name}/revert` |
| grants | `GET`/`POST .../grants`, `DELETE .../grants/{grantRef}` |
| canvas storage | `GET .../data/{scope}`, `GET`/`PUT`/`DELETE .../data/{scope}/{key}`, `DELETE .../data/viewers`, `POST .../data/local` |
| ownership | `POST /api/canvases/{id}/transfer`, `POST /api/operator-migration`, `POST /api/identity-migration` (admin push token only, Accounts hubs) |
| accounts | `GET /api/accounts`, `PATCH /api/accounts/{sub}` (admin push token only) |
| device self | `GET /api/whoami`, `POST /api/logout` |
| CLI login | `GET`/`POST /cli/login`, `POST /cli/token` (OIDC only) |
| devices | `GET`/`POST /api/tokens` (`POST` is the admin push token's, on an Open hub only), `DELETE /api/tokens/{id}`, `GET /tokens` (HTML †), `POST /tokens/mint` (form → OIDC step-up; OIDC only) |
| sessions | `GET /api/sessions`, `DELETE /api/sessions/{id}` (session-only) |
| agent connections | `GET /api/agent-connections`, `DELETE /api/agent-connections/{id}`, `POST /api/agent-connections/{id}/restore` (session-only) |
| comments | `GET`/`POST /api/canvases/{id}/comments`, `POST .../comments/{commentID}/{resolve,reopen,assign,ack}`, `DELETE .../comments/{commentID}`, `GET /api/comment-inbox` |
| editor | `GET /__editor/{hash}` (HTML †; gate-exempt, the same page for everyone; OIDC only) (§7.11) |
| principals | `GET /api/principals?q=` (autocomplete; display-only, never an authorization source) |
| ops | `GET /healthz` (gate-exempt), `GET /readyz` (gate-exempt; hub only), `GET /api/openapi.yaml` (gate-exempt) |
| auth | `GET /auth/login`, `GET /auth/callback`, `POST /auth/logout` (RP-initiated: clears local cookies, then redirects to the IdP's discovered `end_session_endpoint`), `GET /logged-out` (HTML †) — present only under OIDC. `/logged-out` is gate-exempt by exact match and renders no identity, and it is currently the **only** page an anonymous visitor can reach at all, which is exactly §13.9's problem statement. |

† **Outside the spec by design.** `/tokens`, `/logged-out` and `/__editor/{hash}` are HTML pages, not
machine API, so `api/openapi.yaml` does not describe them — and §7.7's "`api/openapi.yaml` is
normative" is bounded to the machine surface accordingly. Every other route in the table is in the
spec, `/healthz` and the `/auth/*` trio included.

Documented caps: push archive ≤50 MiB uncompressed / ≤1000 entries / regular files and
directories only; per-file write ≤2 MiB decoded; PATCH body ≤6 MiB; edit conflicts return `409`.

An Editor grant on a destination requires the revision actually reviewed for every content
or snapshot write (`428` missing, `409` stale). The opaque ETag is a live content revision,
not a snapshot name or a promise that earlier bytes are retrievable. A future history store
(#237) must preserve these anchors or map them to its manifests, including across rollback.

A saved version has its own read-only page on a hub, `GET /c/{id}/__history/{name}`, for people who
can edit the canvas (§7.9).

**Intended and (not built)** — the collaboration surface of §7.9. The path *shape* below is
illustrative; what is decided is that the capability needs an addressable route, not the spelling:

| Group | Routes |
|---|---|
| landing | `GET /` for an unauthenticated visitor — gate-exempt, identity-free, the same disclosure posture as `/logged-out` |

Roles add no route: a role is a claim on the session, surfaced as a field on `GET /api/principals`
and on the gallery's own render context.

### 7.4 SSE contract

`GET /c/{id}/__events`, `Content-Type: text/event-stream`, `Cache-Control: no-cache`.

- **Reload:** `event: reload\ndata: reload\n\n`, emitted after the per-canvas 200ms debounce fires.
- **State:** `event: state\ndata: <value>\n\n`, always the first event on a connection and sent again
  after every `reload`. The value is opaque and random: it is the same until the canvas changes or
  the server restarts, and says nothing else. The server remembers the states of up to 4096 changed
  canvases, then starts over with new values for all of them, which costs a reconnecting viewer one
  extra reload. A client that does not know the event can ignore it.
- **Updated:** `event: updated\ndata: <RFC 3339 time>\n\n`, when the canvas's files last changed, sent
  after every `state`. The shell ages the label while the tab is open and updates it when the tab
  becomes visible again.
- **Comments (Accounts browsers with discussion access):** `event: comments\ndata: changed\n\n`
  signals a saved discussion change without changing the canvas's state. The open drawer fetches
  the latest discussion under its own authorization and catches up on reconnect. The event carries
  no discussion data; other clients can ignore it.
- **Heartbeat:** comment-only `: heartbeat` every 15s.
- **Reconnect:** client-driven. The browser's `EventSource` retries a dropped connection; the canvas
  shell also reopens one that an error answer closed (a proxy's `502` during a hub restart, a cap
  `503`), waiting 1–2s at first and at most 30s. The server keeps nothing per client.
- **After a reconnect the shell reloads the frame only if it has to.** A browser drops the stream of
  a page in the background, so coming back to a tab is a reconnect, and a reload there would throw
  away whatever the viewer had open in the canvas. The shell compares the new `state` with the last
  one it saw. If it changed, an edit or a restart was missed, and the frame reloads. If not, the
  shell sends a `HEAD` for the frame's own URL and reloads only if the server refuses it, meaning the
  frame token died (§7.9). No answer, or a `5xx`, is not a refusal: it asks again, after 2s at first
  and at most every 30s. A server that sends no `state` gets a reload on every reconnect.
- **Caps (hub only):** 256 connections global, 32 per canvas; over-cap returns `503` before any
  200 header is written. On an Accounts hub each person may hold half of either cap, over all
  their sessions, devices and agents, and all viewers who aren't signed in count as one person.
  The local daemon is uncapped.
- The connection is registered with the hub *before* response headers are written, so a
  connection count is never observably behind the socket.

### 7.5 MCP tools

19 tools in local mode and 32 in hub mode: `path` is local only; `show_canvas`, `show_versions`, the four storage and the eight feedback tools
are hub only. Every tool carries
annotations, with `ReadOnlyHint` derived from the same scope map that enforces OAuth, so the two
cannot drift. Two rules bound that map rather than appearing in it: a tool absent from it requires
`scrim:write` (fail closed — a newly added tool is never accidentally callable with a read-only
token), and a `scrim:write` grant satisfies a `scrim:read` requirement, write strictly dominating
read. §6.1 freezes tool scopes at 1.0; these two defaults freeze with them.

| Tool | Scope | Purpose |
|---|---|---|
| `add` | write | Register a canvas; returns its view URL |
| `list` | read | List canvases |
| `link` | read | Return a canvas or gallery URL. **Never launches a browser** |
| `path` | read | On-disk directory (local mode only) |
| `rm` | write | Remove a canvas (destructive). On a hub with Recently deleted the result says until when it can be restored |
| `list_deleted` | read | The deleted canvases that can still be restored (hub only) |
| `restore_deleted` | write | Bring one back, under another id if its own is taken (hub only). No tool deletes one for good |
| `status` | read | Daemon/hub status |
| `snap` / `snaps` / `revert` | write / read / write | Snapshot, list, restore (revert is destructive, safety-snapshots first) |
| `show_versions` | read | A canvas's snapshots, compared with now and restorable, shown to the person as an [MCP App](mcp.md#mcp-apps) in the chat if they can edit it (hub only) |
| `copy_canvas` | write | Server-side duplication; `409` unless `overwrite` |
| `list_files` | read | Paths, sizes, mtimes — no content |
| `read_file` | read | One file inline (≤2 MiB UTF-8), or `gzip+base64`; on a hub also as it was in a snapshot, for people who can edit |
| `write_file` | write | Write one file (plain or `gzip+base64`) |
| `edit_file` | write | Exact-string replacement; single or transactional `edits` batch |
| `post_file` | write | One text file (≤2 MiB) into a canvas of its own; returns the URL of its rendered page (§7.10) |
| `share_canvas` | write | Grant `user`/`group`/`everyone`/`link`; link returns a one-time secret. In local mode a user/group/everyone grant is recorded but not enforced and the result says so; a link grant is refused and nothing is recorded |
| `list_grants` | read | Owner + current grants, no secrets |
| `show_canvas` | read | A canvas and who can open it, shown to the person as an [MCP App](mcp.md#mcp-apps) in the chat (hub only) |
| `unshare_canvas` | write | Remove one grant by link id, email, group name or `everyone` (destructive) |
| `list_canvas_data` / `get_canvas_data` | read | Keys, or one value, of a canvas's `shared` storage (hub mode only) |
| `set_canvas_data` / `delete_canvas_data` | write | Write or remove one `shared` value (hub mode only) |
| `push` | write | Pack from the MCP process's own disk and push once to a hub (not on a shared server: `--http` with `--hub`) |
| `list_comments`, `comment_inbox` | read | Version-stamped threads and the presenting connection’s paged inbox (hub only) |
| `show_comments` | read | The same open threads, shown to the person as an [MCP App](mcp.md#mcp-apps) in the chat (hub only) |
| `post_comment`, `resolve_comment`, `reopen_comment`, `delete_comment`, `acknowledge_comment` | write | Start or reply, change thread state, remove a message or acknowledge one delivery (hub only) |

Transports: stdio by default; `--http ADDR` for stateless streamable HTTP at `/mcp` (health at
`/healthz`; POST only, no `Mcp-Session-Id`, serves MCP `2026-07-28` and the legacy handshake).
HTTP binds loopback unless `--allow-lan` or OAuth is configured — it fails closed rather than
silently exposing. Without OAuth it answers only to known hostnames (`--allow-host` adds more). There is deliberately **no `open` tool**.

### 7.6 Hub, identity & sharing

The hub runs the identical serving engine at its own data dir and port, with its own gate replacing
the local capability token. It runs in one of two modes ([`docs/hub.md`](hub.md#hub-modes)):

- **Open** has no accounts. A CIDR allowlist, plus an optional read token, decides who can read;
  the admin push token is the root write credential.
- **Accounts** adds OIDC sign-in. People own their canvases, which are private until shared.

**The device model.** Access belongs to a person, and their browser sessions, devices and agent
connections act for them. [`docs/identity.md`](identity.md) describes it, with one
[table of every credential](identity.md#credentials).

- **Push:** `scrim push` tars a local canvas directory and POSTs it. The hub extracts into a
  staging dir *outside* the servable tree, then atomically swaps it in (move-aside → rename-in →
  delete-aside, with rollback) — one filesystem event, one SSE reload, never a partial serve.
  `--watch` re-pushes on change with a 200ms debounce.
- **Ownership:** every canvas has an owner (on an Accounts hub the account that created it, keyed
  on the IdP `sub` with an address as its label; on an Open hub an email; `admin` for
  bootstrap/legacy canvases). Private by default. Governance stays owner-or-admin. Editors may push, write files and manage snapshots. On an Accounts hub the admin push token
  is recovery-only: it reads, fixes, transfers and migrates, and creates no canvas or device.
  Ownership moves only by the operator's transfer or the one-time operator migration of
  admin-owned canvases; there is no self-service claim.
- **Grants:** `user` (one email; on an Accounts hub it matches the account the address is bound
  to by a verified sign-in, and nobody while it is bound to none), `group`, `everyone` (any authenticated viewer), `link` (an
  unguessable secret stored only as a hash, shown once, redeemed as `?k=<secret>`). The strongest matching role wins; links are always Viewer.
- **Devices:** a CLI, agent or MCP client holding a token of a person's, acting as them on the
  machine API. `scrim login` makes one from the terminal, `scrim whoami` says who it acts as, and
  `scrim logout` revokes it; the Devices & access page makes one in the browser, after a fresh
  sign-in, because a session alone must not mint a lasting credential (§12). A device has no
  allowance of its own. It expires after 90 days unused and a year after minting.
- **Agent connections:** an OAuth MCP client reaches the hub through a shared `scrim mcp`, which
  verifies its token and names the person in `X-Scrim-Actor-*` headers. The hub trusts those only on
  the narrow **attestor** credential, never on the admin push token. An Accounts hub also requires a
  named OAuth client, its own issuer, and a person who has signed in to it. `scrim mcp` stays
  stateless: the hub owns the records and the enforcement.
- **Revocation:** on an Accounts hub the Devices & access page lists a person's sessions, devices
  and agent connections together, and revoking one takes effect on its next request. Revoking an
  agent connection blocks that OAuth client at scrim until the owner restores it; it does not end
  the grant at the IdP, and the page says so. Disabling the account cuts a person off entirely.
- **Roles (not built).** Three roles — `admin`, `member`, `guest` — derived from an IdP claim on
  each request, never stored as a scrim-side user list (§6). `member` is today's behavior and the
  default for anyone the IdP authenticates. `admin` is a *principal* who can reassign
  an orphaned canvas and revoke another principal's devices, which today takes the shared admin
  push token, with nobody's name on it. An admin person sees only what they own or what is shared
  with them: to reassign an orphan they see its id and recorded owner, not its content. Reading
  every canvas stays with the push token (§12). `guest` may view what is shared with it and
  nothing else: no canvas creation, no devices, no sharing onward. The role bounds what a
  principal may do; ownership and grants still decide which canvas it may do it to, so this adds a
  ceiling rather than a second ACL.
- **Storage layout** under the data dir: `canvases/<id>/`, `meta/<id>.json` (0600), `meta/tokens.json`
  (0600), `meta/sessions.json` (0600), `meta/agent-connections.json` (0600),
  `meta/tool-connections.json` (0600), `meta/page.tools.json` (0600), `meta/accounts.json`
  (0600), `meta/principals.json`, `meta/canvas-data/<id>.json`, `meta/canvas-data/local/<id>/`, `meta/identity-migration.pins.json`,
  `versions/<id>/<timestamp>[-label]/`, `push-staging/`, `meta/content-versions/<id>`,
  `meta/content-writers/<id>`, `meta/comments/<id>.json` (§7.9). On a hub, a canvas id can't be the name of one of the hub's own
  files in `meta/` ([hub.md](hub.md#reserved-canvas-names)).

**Collaboration end state.** Sharing is finished when a canvas can be handed to another person
without the owner thinking about mechanism, *and the person receiving it can act on it*. The
second clause is the 2026-09-05 amendment: the 2026-08 text treated delivery as the whole problem,
so it called sharing nearly done while the recipient still had no way to respond.

Two properties must hold: `group` membership comes only from verified identity (the groups a session was signed in with, or those in an agent's verified
token; devices use the groups from their account’s last sign-in), never from a directory — any grantee directory is display-only
autocomplete and must stay that way; and an `everyone` grant requires a genuinely authenticated
principal, so a link secret never escalates into one.

What is still missing, all **(not built)** and indexed in §11:

- The collaborator-facing surface of §7.9 beyond the canvas shell and version history — landing page,
  shared-version pinning.
- IdP tiers, separate from the per-canvas roles already enforced.
- Any handling of a principal's departure from the IdP. Today an owner who no longer exists leaves
  a canvas writable by nobody but `admin`, and nothing detects or reassigns it. **Roles are the
  prerequisite** — reassignment needs a named principal entitled to perform it, which is precisely
  what the shared admin token is not.

### 7.7 Error contract

The failure surface is product surface: an agent that cannot tell "you asked for the wrong thing"
from "try again in a second" will either retry a permanent error forever or surface a transient
one to the human. Both are defects.

| Plane | Contract |
|---|---|
| CLI | `0` success · `1` runtime failure (daemon unreachable, I/O, remote rejected) · `2` usage error (unknown verb, bad flag, missing argument) · `3` reserved for a credential that is present but rejected. `--help` is `0`, never `2`. Errors go to stderr prefixed `error: `; warnings `warning: `; stdout carries only the verb's output, so `$(scrim path x)` is always safe to substitute. |
| HTTP / machine API | The status carries the meaning: `400` malformed · `401` no/invalid credential · `403` valid credential, not permitted · `404` no such canvas or path · `409` conflict (canvas exists, already owned, stale edit) · `413` over a documented cap · `503` over an SSE connection cap. Handler-level errors use the JSON envelope `{"error": "..."}`; **gate-level denials are `text/plain` by design**, so a client must not assume JSON on a `401`/`403`. `api/openapi.yaml` is normative for which is which, and for the deliberate cases where a read the caller may not see answers `404` rather than `403`. |
| MCP | A user-facing failure returns `IsError` with a readable message (`errorResult`, `mcpserver.go:937`) and a **nil** Go error; a non-nil Go error is reserved for genuine internal faults the SDK surfaces as a protocol error. That split is the contract: an agent can tell "your call was wrong" from "the server broke", and its next move differs. |

**Retry guidance is part of the contract**: `5xx` and connection failures are retryable with
backoff; `4xx` never is, except `409` after a re-read. The HTTP and MCP rows describe shipped
behavior. On the CLI, only exit code `3` is **(not built)** — today a rejected credential exits
`1`, indistinguishable from an unreachable daemon.

### 7.8 Canvas data lifecycle

What the hub owes a canvas over time, independent of the archive/TTL features deferred in §13.4:

- **Nothing is deleted without an explicit act.** No implicit expiry, no LRU eviction, no
  reaping on disk pressure, neither of live canvases nor of deleted ones. A canvas that stops being pushed to stays served, verbatim, forever.
- **Deletion is owner-or-admin, and it is complete** — canvas bytes, metadata, grants, and
  snapshots go together, for everyone at once, and the id is free.
- **On a hub, a delete can be undone for 30 days** (owner decision, 2026-12-30, replacing "no
  undelete"). The canvas waits in [Recently deleted](hub.md#recently-deleted), where only its
  owner and the admin see it, and is then removed for good. A restore brings back everything
  but share links and tool approvals, and never loses who wrote the page. The operator sets the
  time (`--deleted-retention`; `0` turns it off). Agents may restore but not delete for good.
  This is not the archive tier of §13.4, which stays deferred: nothing goes there that nobody
  deleted. The local daemon has no such thing: its `rm` is final.
- **A push replaces content, never identity.** Owner, grants, and snapshot history survive a
  re-push; the atomic swap means a reader sees the old canvas or the new one, never neither.
  *Descriptive* metadata is the exception and does not inherit that guarantee: title, description,
  and icon are read from the push's own query parameters and written unconditionally, so a re-push
  that omits them clears them.
- **Manual snapshots belong to the user.** The hub never prunes them to make room for
  automatic undo points. The [undo window](hub.md#version-history) is separate: up to 20 recent
  pre-change copies per canvas (at most 250 MiB, but always the newest) for editors, owners and
  administrators.
- **On a hub, an overwrite can be undone.** A push or post saves the files it replaces first, and is
  refused if it cannot.
- **The hub is not a backup.** It holds what was pushed. Durability of the *source* is the
  authoring machine's problem, and `/data` is the operator's to back up (§9).

### 7.9 The collaboration surface

The **canvas shell**, **version history** and version-stamped **comments** are built. The
landing page and shared-version pinning remain proposals (§11). An opaque
content version is not a retrievable snapshot.

**The problem in one line.** A collaborator's entire contact with scrim is one canvas URL. The
shell now says what it is and whose, takes replies and shows editors earlier versions; there is
still no explanation before sign-in.

#### Canvas shell

`/c/<id>/` is a scrim-owned wrapper page carrying the canvas in a **sandboxed iframe**, on a hub and
on the local daemon alike. It holds the title, how long ago the canvas last changed (kept
current as it is edited) and a menu with a read-only list of versions; on an
Accounts hub also the owner, the exact time of the last change, the viewer's account menu, and Share, Duplicate and
Delete for owners, and the viewer’s access level. Opening historical versions is **(not built)**.

The iframe is the security argument, not a layout preference. §12.1 commits to never protecting
the viewer from the canvas, so any chrome injected into the agent's document would be readable and
tamperable by that document — a canvas could hide the comment button, misreport its owner, or read
a comment draft. A separate browsing context is what makes the chrome's claims trustworthy.

**The sandbox (`jedwards1230/scrim#138`).** The iframe carries
`sandbox="allow-scripts allow-forms allow-popups allow-modals allow-downloads"` — no
`allow-same-origin`, no top navigation, no popup escape — so the canvas runs on an opaque origin.
A sandbox *with* `allow-same-origin` was rejected: it buys nothing, since the framed document could
still reach `parent.document`. An opaque origin shapes three things:

- **Reload goes through the shell.** An opaque-origin `EventSource` carries no cookie, so the shell
  holds the canvas's one SSE connection and relays each reload by `postMessage`. The framed
  document reloads itself on that message, so a viewer who navigated to a sub-page stays there.
- **The frame URL carries a frame token.** A browser sends no `SameSite=Lax` cookie with an
  opaque origin's requests, so the frame loads from `/c/{id}/__raw/{token}/`, and every relative
  URL the canvas resolves (images, scripts, `fetch('data.json')`) inherits the token. It is a
  read-only, one-canvas, in-memory capability. The gate re-checks the credential that loaded the
  shell on every request (session liveness, device and agent-connection revocation, current
  grants), so it is never broader than the shell. Framed responses carry `Access-Control-Allow-Origin: *` (never with
  credentials) so the canvas's own `fetch()` can read them, and `Content-Security-Policy: sandbox`
  so the frame URL opened in its own tab is opaque too.
- **The shell recovers a dead frame.** After a reconnect it checks that the token still works (§7.4).
  Each framed load answers with a `ready` message. A reload that gets no answer, such as a restart
  forgetting the token, reloads the shell, which mints a new one.

What the sandbox takes from a canvas: `localStorage`, `sessionStorage`, IndexedDB and
`document.cookie` throw (on a hub, `scrim.storage` and a hub-saved `localStorage` replace them); a fetch by **absolute** path
(`/c/<id>/data.json`) or to any other hub URL carries no session and fails (relative URLs work); a
CORS-preflighted fetch of its own files is refused; and a window it opens stays sandboxed, so an
external site opened from a canvas link runs without its own cookies or storage.

Deep paths are closed too, on a hub and on the local daemon. A browser's page navigation to a deeper HTML path
(`/c/<id>/page2.html`, a link someone was sent) is redirected into the shell as
`/c/<id>/?page=page2.html`, which frames that page; every other deep-path response carries the
same CSP sandbox plus `nosniff`, and the shell sends `frame-src 'self'` so the frame only ever holds
the hub's own pages. The local daemon serves a PDF without the sandbox, which Chrome's viewer needs. What remains is the shared origin itself: a separate content origin
(`jedwards1230/scrim#184`) would make the isolation structural rather than per-route.

Three constraints it keeps:

- **Live reload keeps working inside the frame.** The SSE contract of §7.4 is unchanged; the shell
  holds the stream and the frame reloads itself on the shell's message.
- **The raw content stays addressable.** An agent verifying its own output, a `curl`, and any
  deep link into a sub-page must still reach the bytes without the shell.
- **The local daemon gains no hub surface.** Its shell has no identity, no sharing and no storage
  bridge. Hub-additivity (§4 goal 5, §10) binds
  here like everywhere, and `internal/server/hub_test.go` enforces it.

#### Landing page (not built)

An unauthenticated visitor gets an identity-free page at `/` explaining what scrim is, why they
are seeing it, and offering a Log in control — instead of today's immediate redirect into the IdP.
A denied canvas read does the same rather than bouncing: *this canvas was shared with you; sign in
to view it.*

The precedent already exists. `/logged-out` (§7.3) is gate-exempt by exact match, renders no
identity, and reads no session, and its own implementation note states the problem plainly: scrim
has no other page an anonymous visitor can reach. The landing page generalizes that route's
posture rather than inventing one.

**Disclosure rule:** the landing page and any denied-read explainer reveal nothing about whether a
given canvas exists, who owns it, or who it was shared with. "Sign in to continue" is the whole
message. §7.7's deliberate `404`-over-`403` behavior for reads the caller may not see is not
weakened by a friendlier page.

#### Version history

On a hub, the shell's menu lists a canvas's versions, and each opens **read-only at its own URL**
without reverting to it, in a sandboxed frame with that version's own assets and no live reload or
stored data. Restore is the existing `revert` primitive, reached from that page and confirmed
against the live version it was opened beside, so it never discards a newer publish unseen.

**It takes edit access**, for the list's menu item and for every byte of an old version: a version
can hold what was taken out before the canvas was shared.

**History is browsing, not sharing.** The page changes what *the person looking at it* sees, and
nothing else: opening a past version is a private act with no effect on any other viewer, and
`revert` remains the only control that moves the canvas itself. Deciding what a *recipient* sees
is the separate control specified next. The two read the same version list and must agree on how
it is numbered and labelled, but they are not the same affordance and neither implies the other.

#### Shared-version pinning (not built)

A share is bound to a **version**, not only to a canvas. The share panel carries a **Shared
version** control: its default is `Latest`, and its alternatives are the canvas's own numbered
versions, each shown with the canvas title as of that version and a relative age — *Version 5 ·
HTPC Stream Postmortem · 17m ago*. Every grant kind of §7.6 is bound the same way; the pin is a
property of the canvas's sharing, not of any one grantee.

**Why this exists.** §7.8 guarantees that a push replaces content, never identity — the URL is
stable and what it serves is whatever the agent pushed most recently. That is exactly right for
the watcher, who wants the newest thing the moment it lands, and exactly wrong for the
collaborator, who opens the link whenever they get to it and can therefore land mid-edit,
mid-refactor, or mid-breakage. Today the owner's only defence is to stop the agent before sharing,
which is a workflow instruction rather than a feature. Pinning is what lets an owner hand over a
stable artifact while the agent keeps working on the same canvas.

**`Latest` is a tracking mode, not a version number.** This is the part most likely to be built
wrong, so it is stated as a requirement rather than left to the implementation: `Latest` must not
be resolved to the newest version at share time and stored as that number. It re-resolves on every
read, so each push changes what a recipient's next load shows, with no act by the owner — that is
what the tooltip means by *everyone with access sees new versions as soon as you publish them*. A
numbered pin is the opposite: frozen through any number of pushes until the owner moves it. The
control has two states, tracking and pinned; it is not one state with a distinguished value.

**Moving the pin is an explicit act, and it is the owner's.** Nobody else can move it, nothing
moves it implicitly, and a `revert` — which changes the canvas rather than the share — does not
silently repoint a pinned share. A recipient sees which version they are on; they cannot change it.
Consistently with §13.10, moving the pin notifies nobody.

**This depends on `jedwards1230/scrim#108`.** `snap` is a deliberate act, and the automatic
snapshots are undo points: each holds what a push, post, copy, revert or guarded edit was about to
replace, and only the last 20 are kept. A pin needs the opposite on both counts: the version being
shared is the *current* one, which has no snapshot until something replaces it, and a pinned
version must never age out. `jedwards1230/scrim#108` (*versioning 2/3: auto-snapshot on write, debounced*) is what
makes a push produce a lasting version, and without it this control would list a rolling window
plus the handful of moments someone happened to run `snap` — a list that is worse than no list,
because it looks authoritative. Shipping the pin ahead of `#108` is therefore not a smaller first step; it is the
feature with its content removed. This is the one part of §7.9 that *is* gated on the versioning
epic — the history above is not.

**It also shifts what a version is, and §7.8 should be read accordingly.** §7.8 says snapshots are
the user's, not the system's. Auto-snapshot on write makes that only half true: after `#108` the
version list is mostly system-created, with deliberate `snap` entries mixed in. The retention half
of that guarantee is unchanged and still binding — nothing prunes automatically, and any future
retention is opt-in per canvas, because silently discarding a snapshot someone took deliberately
remains the one unacceptable outcome. What changes is authorship, not durability, and the PRD
records the shift rather than leaving §7.8 quietly contradicted.

**Sequential numbering is a display concern that does not exist today.** Snapshots are directories
named by timestamp (`versions/<id>/<timestamp>[-label]/`, §7.6), so *Version 5* is a rank derived
from that ordering at render time, not an identity stored on disk. Numbers must therefore be
treated as unstable labels — a stored pin references the snapshot, never its ordinal — and the
title shown beside a version is the canvas title as of that version, which means the per-canvas
metadata of §7.6 has to be captured into the snapshot rather than read live.

#### Comments and agent inbox

The trusted shell supports multiple threads per canvas. Every message records its author,
agent attribution if applicable, body, timestamp and reviewed content version. Changed content
marks older messages stale. Posting against an outdated version or to a closed thread fails.
Discussion is outside canvas files and snapshots, retained across overwrite and transfer,
not copied with the source and deleted with the canvas. See [hub.md](hub.md#canvas-feedback).

A reviewer can use **Comments → Pick element** to attach an optional anchor to a new
HTML canvas thread or remove the selection before posting a general comment. The anchor is
metadata only: a canvas-relative HTML route and a bounded structural selector, with no
element text, query, fragment or token collected. It belongs to the root message's reviewed
version, not to later replies. **Show element** highlights it on the matching version only;
this is best effort if the live DOM changes even without a new published version. A new
version must never silently retarget an old anchor.

A share link alone cannot read or post. Independently authorized Viewers read; Commenters
also post, delete their own messages and resolve or reopen threads they started. Editors
moderate all threads and can explicitly send one to an authorized device or OAuth connection.
Only that recipient sees the delivery in its cross-canvas inbox and can acknowledge it.
Assignment grants no access, and comments never trigger execution or publication. Agents
can start threads or reply independently of assignment (§7.5).

**Trust boundary.** Comment bodies are user-authored text and are rendered as text, never as
markup — the same rule the existing share dialog already follows for grant targets and owner
labels. A comment is not a second way to inject script into a page.

### 7.10 File posting and rendered views

Canvases stay the product. A posted file is a small canvas, not a second kind of object, so
ownership, sharing, live reload, snapshots and the gallery apply to it with no extra system.

- **URLs.** A file's URL returns the raw file; `?view` returns its rendered page. A canvas with no
  index and exactly one file opens to that file's view. On a hub both go through the shell and the
  sandboxed frame (§7.9), so a share-link viewer sees them too.
- **Kinds.** Markdown (GFM), code, logs (ANSI colors), images, and a download link for the rest.
- **Collision rule.** A post updates an existing canvas only if it is empty or holds exactly one
  file with the same name; anything else is refused with nothing changed. The derived id is the
  name plus a hash of host and path, so a repost finds its own canvas.
- **Roles and versions.** On a hub a post is an ordinary write: updating takes the owner or an
  Editor, and with any Editor grant the reviewed version (§7.3). The hub applies the collision
  rule itself, under the canvas lock, so the client reads nothing first and never supplies a
  version nobody reviewed. The request is a method of its own (`PUT /api/push/{id}`): an older
  hub refuses it, where it would have ignored an option on the push. A rendered view is readable by exactly those who can read the raw file.
- **Page weight is a contract.** An HTML canvas gains no bytes from any of this. A rendered page
  carries only the CSS and script its content uses, with no framework, fonts or outside requests.
  Tests enforce both, the second as a size budget per page kind.
- **Limits.** Highlighting up to 512 KiB; the first 2 MiB is rendered, with a notice and a raw
  link; 50 MiB per CLI post and 2 MiB per MCP post. Each render has a time budget and a small
  shared pool, and falls back to plain text ([threat model](threat-model.md)).
- **Why chroma.** Highlighting on the server is what lets a page arrive finished, with no
  highlighter script in it. chroma is the pure-Go one (no CGO) and covers the languages agents
  produce. It costs about 4 MB of binary. A client-side highlighter would put that weight on every
  viewer instead.

Not planned here: search, or paging through very large files. Editing is §7.11.

### 7.11 Editing markdown in the browser

A person fixes a posted document where they read it, instead of asking an agent to. On an
Accounts hub, a canvas that is exactly one markdown file of up to 1 MiB has an **Edit** button
for a signed-in viewer who can edit the canvas. Changes save by themselves.

- **The file stays markdown.** The editor shows formatting and writes the same `.md` file, so
  agents and version history see an ordinary file. Parts nobody touched keep
  their exact text.
- **No canvas gets larger.** The editor is one page of its own, about 280 KB compressed, fetched
  when somebody presses Edit. A canvas without the button gains no bytes, and tests hold that.
- **Canvas script never meets the editor.** It runs in a second sandboxed frame. The shell reads
  and saves the one file with the viewer's session ([threat
  model](threat-model.md#the-markdown-editor-has-a-frame-of-its-own)).
- **Nobody's change is lost silently.** Every save names the version it started from (§7.3). If
  the file changed meanwhile, changes to different lines are merged; when both changed the same
  lines, the person sees both and picks one, and nothing is saved until they do. A write that names
  no version still replaces the file, but never without an undo point holding the person's text.
- **History stays readable.** One person's saves to a file share a single undo point for up to ten
  minutes, as long as nobody else changes the canvas in between.

The local daemon has no Edit button: its files are already open to any editor on that machine. An
Open hub has none either, because its browsers are anonymous.

## 8. Architecture

```
scrim add report ──(state ~/.scrim/daemon.json: pid, host, port, token, version)──┐
                   health-check pid + /api/status; dead/stale/version-skew → spawn ┤
                                                                                   ▼
                                    scrim daemon (same binary, detached, spawn-locked)
                                    ├─ HTTP :7777  /c/<id>/*   static + injected reload script
                                    │              /c/<id>/__events   SSE per canvas
                                    │              /                 gallery
                                    │              /api/*            CLI control plane
                                    ├─ fsnotify on ~/.scrim/canvases/** → 200ms debounce → SSE
                                    ├─ mDNS "scrim.local" (only when host ≠ loopback)
                                    └─ idle reaper: no SSE clients AND no HTTP/CLI activity
                                       for --idle-timeout → clean exit, state file removed
```

- **Self-start** is spawn-lock-coordinated (`daemon.lock`, `O_CREATE|O_EXCL`, stale after 60s)
  so concurrent `scrim add` calls produce exactly one daemon. The winner re-execs the binary as
  `serve`; losers wait and reuse it.
- **Version skew** is treated as staleness: a CLI whose version differs from the running
  daemon's `/api/status` stops it and starts a fresh one. Canvases are untouched. Unversioned
  dev builds skip this so `go run` never disturbs a real daemon.
- **Idle reaping** ticks at `idle-timeout/10` clamped to [250ms, 5s]. Any HTTP request is
  activity; SSE touches on both connect and disconnect, so the clock restarts from actual close.
  A connected SSE client blocks reaping outright.
- **Reload injection**: `.html`/`.htm` responses get a `<link rel="icon">` and the embedded
  four-statement reload script inserted before `</body>`. A bare fragment with no doctype is first
  wrapped in a themed skeleton (CSS reset, `prefers-color-scheme`, viewport). **Canvas content**
  is served `Cache-Control: no-store` — it is agent-authored and may be sensitive. (The generated
  favicon and the SSE stream use `no-cache`; SSE's headers are specified in §7.4.)
- **Serving safety**: symlink-aware path resolution confines every request to the canvas root;
  escapes are rejected, not followed.
- **Permission hardening** runs on every daemon start: `0700` on the data directory, `0600`
  on the state and log files.
- **Logging never records a path, canvas ID, or token** — category and error only.
- **Shared primitives, not parallel implementations.** `internal/fileedit`, `internal/snapshot`,
  and `internal/gzipx` back the CLI, the HTTP handlers, and the MCP tools alike, so the three
  protocols cannot drift in semantics.

### 8.1 Why the hub is a store, not a relay

The first design for cross-machine viewing (2026-07) was a **relay**: a central reverse-tunnel
proxy that would forward browser requests through to whichever local daemon was actually holding
the canvas. It was rejected in review and replaced with the central-store model that shipped.
The reasoning is recorded here because "just proxy to the live daemon" is the obvious idea, and
a future contributor will propose it again.

A relay fails on four counts at once:

1. **URL rewriting is unbounded.** Proxying someone else's document root means rewriting every
   URL it emits — the SSE reload endpoint, the favicon, the token-strip redirect, and every
   relative asset link in agent-authored HTML. Agents write arbitrary markup; there is no
   finite set of URLs to rewrite, so the proxy is wrong in a way that only shows up on real
   content.
2. **It needs a token vault.** Each local daemon mints its own capability token. To reach them,
   the relay must hold every one of them — turning a convenience feature into the highest-value
   credential store in the system.
3. **Node identity is spoofable.** Tunnel-based designs need a way for a daemon to claim "I am
   machine X." That is an authentication problem the tool would have to solve from scratch,
   with a content-injection payoff for anyone who beats it.
4. **Durability is not delivered.** The canvas is only viewable while the machine that made it
   is awake and connected — which is precisely the problem cross-machine viewing was meant to
   solve.

The central store dissolves all four **by construction, not by mitigation**. The hub serves its
*own* files from its *own* root at `/c/<id>/`, so every URL it generates is correct with no
rewriting; it holds one push credential rather than a vault of borrowed ones; there is no node
identity to spoof because nothing is proxied; and a canvas stays viewable after the machine that
made it is off. The cost — the hub holds what was *pushed*, so local edits diverge until pushed —
is real and accepted, mitigated by `--watch` and by surfacing last-pushed time in the gallery.

This is why §5 lists a reverse-tunnel relay as a **firm** non-goal while cross-network sharing
shipped: the goal was met, the mechanism was not the one originally sketched.

## 9. Deployment & operations

- **Install:** `go install github.com/jedwards1230/scrim@latest`, or a signed release binary.
- **Releases:** an explicit `semver:patch|minor|major` label releases that bump and `semver:none` never releases; with no label, a merged PR releases as patch unless every changed file is dev-only (CI, tests, docs, linter config).
  Each release publishes an immutable tag, cross-built binaries for linux/amd64, linux/arm64,
  darwin/amd64, darwin/arm64, a `SHA256SUMS` manifest keyless-signed with cosign
  (Sigstore/Fulcio, logged to Rekor), a multi-arch GHCR image, and the Helm chart at
  `oci://ghcr.io/jedwards1230/charts/scrim` — its `version`/`appVersion` stamped from the tag, so
  the chart is never versioned by hand.
- **Container:** distroless-nonroot, `/data` volume, `EXPOSE 7788`, entrypoint `scrim hub`, so
  `docker run <image> --push-token ... --allow ...` appends flags naturally.
- **Local operations:** none. The daemon starts itself and stops itself. `scrim status` reports
  health; `scrim stop` ends it early; canvas files always persist.
- **Hub operations:** long-lived (idle exit disabled), `GET /healthz` for probes — never `/`,
  which correctly 401s a cookie-less prober. Metadata migrations run forward on startup, so an
  upgrade is a restart, not a manual step. Downgrade after a migration is unsupported; snapshot
  `/data` before a major upgrade.
- **Agent skill:** `scrim mcp` serves it, as an MCP skill and through the `guide` tool
  ([mcp.md](mcp.md#the-agent-skill)). It's released with the binary.
- **The deployment surface is a chart here; the cluster wiring is elsewhere.**
  [`deploy/charts/scrim`](../deploy/charts/scrim/README.md) is one chart with two workloads — `hub`
  (stateful, browser-facing) and `mcp` (stateless, agent-facing) — plus their ingresses, a
  NetworkPolicy. Secrets are referenced by name and never created; `extraObjects` lets a consumer
  ship its secrets-manager resource with the release. What deliberately does *not* live here is
  anything true of one cluster and not of the product: GitOps wiring, per-cluster values, and any
  auxiliary services a deployment runs alongside these two workloads.
- **What an operator can see:** opt-in metrics and traces, sent as OTLP over HTTP to a collector the
  operator names ([hub.md](hub.md#telemetry)). Pushing needs no second port, and nothing about it is
  served. It covers requests by route, canvases, open pages, and what canvas pages measure in the
  browser: how long people are active, and how long opening and saving take. There is **no per-canvas
  label and no path or ID in any name or value**. The §8 logging rule ("never a path, canvas ID, or
  token") binds telemetry too, and series keyed on user data would break both privacy and the store
  they go to. The exporter is about 800 lines on the standard library: OpenTelemetry's Go SDK
  adds about 7 MB to a 22 MB binary. With telemetry off, no page or answer changes by a byte.
  Not measured yet: gate rejections by reason, snapshot count, and bytes on disk.

## 10. Quality bar

A change is complete when all of the following hold. CI enforces every row, aggregated by a `ci`
gate job — though the mapping is not one row to one job: the eleven rows below run as nine jobs
(`test`, `e2e`, `browser`, `views`, `lint`, `spec-lint`, `govulncheck`, `build`, `chart-lint`), with vet
as a step of `test` and module hygiene as a step of `lint`.

| Gate | Command |
|---|---|
| Vet | `go vet ./...` |
| Tests, race-detected, cross-package coverage | `go test -race -coverprofile -covermode=atomic -coverpkg=./internal/...` |
| End-to-end | `./scripts/e2e.sh` (own parallel job, port-isolated, loud skips) |
| Real browser | `npx playwright test` in `test/browser` (own parallel job, no retries): canvas sandbox, live reload, canvas storage, comments, posted files, main pages without errors |
| MCP Apps | `npm run build` and `npm test` in `views`; the committed pages must match their source |
| Lint | `golangci-lint` (standard set + `gosec`) |
| Module hygiene | `go mod tidy` + `git diff --exit-code` |
| API spec validity | `vacuum lint --fail-severity error api/openapi.yaml` |
| Vulnerabilities | `govulncheck ./...` |
| Build | `make build` + `./scrim --version` |
| Helm chart | `helm lint deploy/charts/scrim`, then `helm template` against both the default values and `ci/example-values.yaml`; plus two guard assertions — a `dataDir` outside the mounted volume must fail to render, and so must an `/mcp` ingress with no OAuth issuer |

Coverage is **computed and reported, not gated**: the `test` job prints a total to the job summary
and no threshold fails the build. The number is a signal for a human, and §11 tracks the seams
where it matters.

**Merge protection — configured (§13.3, `jedwards1230/scrim#92`).** The `ci` aggregate is the
**sole required status check** on `main`: it exists to be exactly that, so adding a CI job never
becomes a two-place change.

> **The ruleset is active.** `main` carries an active ruleset with `deletion`, `non_fast_forward`,
> `pull_request`, and `required_status_checks`, and that last rule requires exactly one context —
> `CI`, the `ci` aggregate job in `.github/workflows/ci.yml`. Decision §13.3 is
> implemented as specified: a PR whose `ci` job *fails* cannot be merged.
>
> **The aggregate fails closed (`jedwards1230/scrim#113`).** Any need whose result is not `success`
> fails it, a `skipped` one included, and it prints which job had which result.

**Testing doctrine.** Go is the default; shell e2e is only for what needs a real process, a real
built binary, or real CLI ergonomics — daemon spawn, stale pid, double-start, version-skew
restart, idle self-exit, SIGTERM, browser-launch opt-in. The browser suite is only for what a
browser decides, such as the canvas sandbox and `EventSource` reconnection. Everything protocol-level (auth
matrices, grant enforcement, SSE payloads, machine API, MCP behavior) belongs in Go.

**Flake resistance is a standing rule, not a cleanup task.** Never assert after a fixed sleep —
poll an observable with a deadline. Assert the invariant, not a transient. Every daemon-starting
test gets its own `--dir` and its own port. No second-granularity timing assertions.

**Regression detection should be deterministic — and today none of it exists. (Not built.)**
The repo currently contains **zero benchmarks and no scheduled workflow**; nothing detects a
performance regression, and this paragraph describes the target design, not a gate you can rely
on. [`docs/testing-strategy.md`](testing-strategy.md) works the design through in full and is
explicit that it is a proposal; the two documents must not drift on that point. Tracked by
`jedwards1230/scrim#80`.

The intended shape, when it is built: allocation-count and complexity-ceiling assertions
(bounded at 10× measured, to catch O(n)→O(n²), not noise) block per-PR — those are the half that
actually catches regressions, because they are deterministic; wall-clock benchmarks run nightly
and advisory, read by a human and never auto-filed (§5).

**Stability commitments.** Pre-1.0: verbs, flags, and on-disk layout may change between minors.
Canvas *content* is always the user's own and is never rewritten — the metadata, snapshot, and
state *layout* is what a release may change. Migrations are additive, idempotent, and
forward-only. Version skew is handled transparently by restarting the daemon.

**The hub-additivity invariant is a test, not a promise.** `server.New`'s hub config is always
nil on the default path; the push route only ever registers under `NewHub`; `withAuth` — not
`withHubGate`, and no CIDR check — still gates the default daemon. Enforced by
`internal/server/hub_test.go`.

## 11. End state vs today

This table lists only where intent and reality differ.

The **agent-facing** product is shipped nearly whole. The **collaborator-facing** product added in
the 2026-09-05 amendment (§7.9) has its canvas shell, comments and version history, and the rows for it are
grouped at the bottom under `#124`. Read the two halves separately: "shipped is the large majority"
was true of the product as scoped on 2026-08-22 and is not true of the product as scoped now.

| Capability | End-state intent | Status | Tracking |
|---|---|---|---|
| Local daemon, SSE reload, auth, mDNS, snapshots | Complete | shipped | — |
| Hub, push, ownership, grants, devices, agent connections, OIDC, MCP + OAuth | Complete | shipped | — |
| Write-level sharing (multi-editor) | Per-grant roles; self-removal remains separate | partial | `jedwards1230/scrim#105` |
| Concurrent-write safety | Canvas-wide version + `If-Match` (required with any Editor grant, optional otherwise) | shipped | `jedwards1230/scrim#109` |
| Efficient versioning | Content-addressed blobs; debounced auto-snapshot | not started | `jedwards1230/scrim#106`, `#107`, `#108` |
| Snapshot retention | `--prune keep=N`, `snap diff` — today snapshots grow unbounded | not started | `jedwards1230/scrim#45` |
| Canvas discovery | Query/filter/paginate on `list` and `GET /api/canvases` | not started | `jedwards1230/scrim#102` |
| Archive tier / opt-in TTL | **Deferred by decision** (§13.4) — not part of the end state until the collection is large | deferred | `jedwards1230/scrim#104`, `#103` |
| File rendering and posting | Markdown, code and log files get a rendered URL, and `scrim post` / `post_file` publish one (§7.10) | shipped | `jedwards1230/scrim#101` |
| Diagrams | Native mermaid in the goldmark pipeline | not started | `jedwards1230/scrim#100` |
| Observability | Opt-in OpenTelemetry metrics and traces from the hub and its pages, pushed to a collector (§9) | shipped | `jedwards1230/scrim#44` |
| Test coverage of load-bearing seams | Cover the five functions still at 0%: `server.hub.broadcast` (SSE fan-out), `daemon.spawnAndWait` + `daemon.detach` (self-start), and the `handleShareCanvas`/`handleListGrants` MCP handlers. Their surrounding code is well covered — `handleSSE` 84%, `withSpawnLock` 86%, the grant backends 86-89%, 79% overall — so this is five specific holes, not an untested subsystem (§12) | not started | `jedwards1230/scrim#78`, `#80` |
| Merge protection | `ci` aggregate required as the sole status check on `main` (§13.3). The ruleset is **active** and requires exactly the `CI` context, and the aggregate fails on any need that did not succeed (§10) | shipped | `jedwards1230/scrim#92`, `#113` |
| Spawn-lock race | `spawnLockTimeout` (15s) below worst-case hold (~15.4s) | **bug** | `jedwards1230/scrim#8` |
| e2e tempfile hygiene | Two stderr temp files escape `$WORKDIR` | **bug** | `jedwards1230/scrim#93` |
| Gateway-neutral naming | No identifier names a specific gateway. The one stored value, `cf-header` in `principals.json`, keeps its spelling so existing files load | shipped | `jedwards1230/scrim#72` |
| MCP spec currency | Serve MCP `2026-07-28` | shipped | `jedwards1230/scrim#71` |
| **Collaboration surface** (umbrella) | The recipient half of the product: a collaborator can tell what they are looking at, get in, see how it got here, and respond (§7.9) | partial: no landing page or pinning | `jedwards1230/scrim#124` |
| Landing page | An identity-free page an unauthenticated visitor can read, instead of an immediate IdP bounce. Today `/logged-out` is the *only* page they can reach | not started | `jedwards1230/scrim#125` |
| Canvas shell | `/c/<id>/` becomes a scrim-owned wrapper with the canvas in an iframe, sandboxed onto an opaque origin since `#138` (§7.9; on a hub, deeper paths are framed or CSP-sandboxed too). **Structural dependency** for comments, history, and a legible access level | shipped | `jedwards1230/scrim#126` |
| Version history UI | On a hub, a read-only URL per version, browsable and restorable from the shell by anyone who can edit; pushes and posts save what they replace | shipped | `jedwards1230/scrim#127` |
| Shared-version pinning | A share is bound to a version, `Latest` (a tracking mode) by default; the owner may freeze it to a numbered one (§13.13). **Depends on `jedwards1230/scrim#108`** — a push saves only what it replaces, in a rolling window, so the current version has no lasting snapshot to pin to | not started | `jedwards1230/scrim#134` |
| Roles | `admin`/`member`/`guest` from an IdP claim. Today ownership + a shared admin *token* is an ACL, not a user model | not started | `jedwards1230/scrim#130` |
| Owner departure | Detect and reassign canvases whose owner left the IdP. **Blocked on `#130`** — reassignment needs a named principal entitled to do it | not started | `jedwards1230/scrim#131` |

## 12. Risks & accepted limits

**Deliberate trade-offs, each with a mitigation.**

- **The push token is admin — read *and* write.** A holder can read every canvas's bytes, not
  just push. Size its trust accordingly, distribute it narrowly, and rotate it as a
  read-capable secret. A person uses a device token of their own instead (§7.6).
  Browser reads stay separately gated so the push token is not the only thing between the
  network and canvas content.
- **CIDR is checked on `RemoteAddr`, never `X-Forwarded-For`.** The allowlist is meaningful only
  about the directly connected peer. Behind a reverse proxy every request arrives from the
  proxy, so the CIDR gate cannot distinguish clients — gate reads with OIDC instead. A
  trusted-proxy layer is a later phase.
- **OIDC sessions are server-side and individually revocable** — *reversed 2026-09-08; this bullet
  previously read "stateless and non-revocable", with secret rotation as the only kill switch.*
  Each login is recorded in a registry under the hub's meta dir (`internal/session`), the request
  gate consults it, and `/tokens` lists every browser a principal is signed in from with a sign-out
  control per entry. Signing one out takes effect on that browser's next request, so a copied
  cookie dies with the session rather than living out its TTL. What is recorded is the User-Agent
  string and the timestamps — never an IP address. The costs, accepted deliberately: a fifth piece
  of hub state to keep consistent; an unreadable-or-corrupt registry fails **closed**, refusing
  every session-authenticated request until an operator repairs or removes the file (a *missing*
  file is an empty registry, not a failure — that is a hub's first boot); and the upgrade
  invalidated every pre-existing cookie, so everyone logged in once more. Rotating
  `--oidc-session-secret` still works as the all-at-once lever, and `--oidc-session-ttl` still
  bounds a session that is never signed out — as an **idle** window, with
  `--oidc-session-max-lifetime` as the absolute cap on one that is used continuously. The
  registry is also what makes that sliding window possible: it owns the `created_at` the cap is
  measured from. The admin push token deliberately never consults the
  registry, so it remains the recovery path when the registry itself is broken.
- **Canvases are sandboxed on the hub's own origin, not given one of their own.** The shell's
  iframe is sandboxed onto an opaque origin (`jedwards1230/scrim#138`, §7.9), a browser's
  navigation to a deeper canvas page is redirected into that shell, and every other deep-path
  response carries the same CSP sandbox, so canvas script never holds the viewer's session. The
  isolation is per-route: any new route serving canvas bytes must carry the sandbox too, and a
  separate content origin (`jedwards1230/scrim#184`) would make it structural. Minting a
  persistent credential stays gated on an OIDC step-up (`prompt=login`, checked against
  `auth_time`) completed inside its callback, as a second line. See `docs/threat-model.md`.
- **An OAuth agent connection is revocable at scrim, and only at scrim.** The MCP clients that
  reach a hub through a shared `scrim mcp` are recorded per (principal, OAuth client) and
  listed on `/tokens` with a Revoke control, which blocks that client on its very next request.
  What it deliberately does not do is touch the IdP: the client keeps its refresh token, which
  scrim keeps refusing, as it refuses a token from authorizing again under the same client id,
  until the owner restores the connection there. A client that registers again gets a new id
  and is listed as a new connection. The page says so in as many words rather than implying an IdP-side
  kill. The same fail-closed rules
  as the session registry apply (corrupt registry refuses the plane, missing registry is empty),
  and the admin push token — which speaks for no person — is untouched by every
  revocation, keeping it the recovery path here too.

**Accepted operational limits.**

- **Pre-1.0 layout churn.** On-disk metadata layout may change between minors; downgrade after
  a migration is unsupported. Not every change gets a migration — the v0.1 `.scrim.json` sidecar
  was replaced, not migrated, so upgraded canvases kept content but silently lost title/desc/icon.
- **Snapshots grow without bound.** Full recursive copies, no retention (`#45`). Agent iteration
  accumulates them quickly.
- **Five load-bearing functions are untested.** `server.hub.broadcast`, `daemon.spawnAndWait`,
  `daemon.detach`, and the `handleShareCanvas`/`handleListGrants` MCP handlers sit at exactly 0%.
  Note the scope: their neighbours are covered (`handleSSE` 84%, `withSpawnLock` 86%, the grant
  backends 86-89%, 79% overall), so what is missing is fan-out delivery, the fork/exec itself, and
  two tool wrappers — not SSE, spawn, or grants as subsystems. Known and phased (`#78`-`#80`).
- **Known performance ceilings**: the local daemon's SSE connections are uncapped; push latency
  includes an inline delete of the previous canvas under the push lock; token and principal
  stores are whole-file rewrites under one global mutex.
- **Hub cold-boot coupling.** OIDC discovery fails closed at startup, so a hub will not start
  until its IdP is reachable. Correct, but it makes IdP availability a hard dependency.
- **mDNS is blocked on some networks.** The printed `ip:port` always works.
- **A hub-mode MCP server returns the hub's own address as the link base** unless
  `--hub-public-url` is set — an in-cluster URL is dead to a human.
- **No cross-network viewing without a hub.** Tailscale and friends solve this at the
  environment layer, as designed.
- **A publicly reachable canvas cannot be logged into.** The MCP door is Cloudflare-proxied and
  reachable from the internet, but the IdP it points at is LAN-only, so an OIDC login can only be
  completed from the LAN or Tailscale. Anyone off-network reaching a shared canvas gets a login
  they cannot finish. A `link` grant is the only sharing path that works for them today, and this
  is the concrete reason §13.8 declines an anonymous `public` grant: widening the *grant* without
  widening the *login* would produce a canvas people can be pointed at but not admitted to.
- **A grant is silent.** Nothing tells the grantee they were given access (§13.10). The sharer
  sends the link out of band, and if they forget, the grant exists and is never used.

### 12.1 Trust boundaries

The full analysis is [`docs/threat-model.md`](threat-model.md); this is the shape the end state
commits to, so a change that moves one of these lines is a product decision and not an
implementation detail.

| Boundary | Trusted side | Untrusted side | Enforced by |
|---|---|---|---|
| Local daemon | The user's own account on that machine | Anything else on the LAN | Loopback bind + capability token; `--host` is the explicit widening |
| Canvas content | Nobody — **agent-authored HTML is never trusted** | The content itself | Served `no-store` from its own path prefix; scrim renders it, never interprets it |
| Hub reads | An authenticated principal, or a CIDR-allowed peer | The internet | OIDC session or CIDR + read token (§12: CIDR sees only the directly connected peer) |
| Hub writes | Admin push token, device token, attestor with a named person, or browser session | Everything else | `withHubGate`, fail-closed |
| Forwarded identity | `scrim mcp` holding the attestor, behind OAuth | The headers on any other credential; an attestor without a complete actor | `X-Scrim-Actor-*` from a validated OAuth token, honored on the attestor alone |
| The push token | The operator | Every canvas's bytes | Nothing — it is read-and-write admin by design (§12) |
| Canvas chrome | scrim's own wrapper page | The canvas it wraps | An iframe sandboxed without `allow-same-origin` (§7.9, `#138`): the shell's claims about owner and access level are not forgeable by the document they describe, and the framed canvas cannot act as the viewer against the hub. On a hub, deeper canvas paths are framed or CSP-sandboxed too |

The load-bearing asymmetry: **scrim protects the canvas from the network, and the network from
the daemon — it never protects the viewer from the canvas.** A canvas can contain any script its
author wrote, so sharing one is a decision to run someone's code in your browser. Grants widen
visibility on that understanding, and per-canvas isolation is path-based, not origin-based.

That asymmetry is exactly why the collaboration surface of §7.9 cannot be injected into the
canvas. Every control it adds — who owns this, what may I do here, what did I just comment —
makes a claim the viewer is being asked to believe. A claim rendered inside untrusted content is
a claim the content can rewrite. The iframe does not protect the viewer from the canvas, which
remains a non-goal; it protects **scrim's own statements** from it, which is a different and
narrower promise the product can actually keep.

The sandbox also keeps a framed canvas's script from using the viewer's hub session (`#138`):
on an opaque origin its requests to `/api/*` carry no cookie. On a hub that covers deeper paths
too: a page navigation to one is framed by the shell, and
every other deep-path response is CSP-sandboxed.

### 12.2 Scale envelope

What the product is *meant* to serve. Beyond these numbers the design is not wrong, it is simply
untested — and §13.4's judgement that the collection "is not genuinely large" needs a number to
be falsifiable at all.

| Dimension | Design target | Where it bends first |
|---|---|---|
| Canvases per hub | ~1,000 | The gallery renders every canvas unpaginated (`#102`); metadata is one file per canvas |
| Canvases per local daemon | ~100 | Same gallery; one fsnotify watch per canvas directory |
| Concurrent SSE viewers | 256 hub-wide / 32 per canvas (enforced) | The caps themselves — deliberate, and a `503` is the correct answer |
| Canvas size | ≤50 MiB, ≤1,000 entries per push (enforced) | The push cap; an inline delete of the previous canvas holds the push lock |
| Single file | ≤2 MiB (enforced) | The per-file cap |
| Snapshots per canvas | ~100 before it is a problem | Full recursive copies with no retention (`#45`) |
| Principals / devices | ~1,000 | Whole-file rewrites under one global mutex (§12) |

These are targets, **not** measured limits — there are no benchmarks (§10), so nothing has
confirmed where the knees actually are. Treat a number here as the point past which someone should
measure before assuming it holds.

## 13. Decisions resolved

Decisions 1–5 were settled 2026-08-22; decisions 6–13 on 2026-09-05, when §3 gained the
collaborator role. Decision 11 was revised on 2026-12-22. No open forks remain in this document; each choice below is binding and is
reflected in the sections it touches.

| # | Question | Choice | Consequence |
|---|---|---|---|
| 1 | Windows ACL failure posture (`jedwards1230/scrim#90`) | **Moot: scrim no longer targets Windows** (revised 2026-12-22; the 2026-08-22 choice was a hard-fail with an `--allow-weak-permissions` opt-out) | The Windows build, its ACL hardening, and its release binary were removed (`#221`): CI compiled that code but never ran it, and there was no Windows host to test on. The opt-out flag was never built and is not planned. |
| 2 | Write-sharing model (`#105`) — extending grants past view-only | **Per-grant Viewer, Commenter or Editor alongside optimistic concurrency (`#109`)** — not a fifth grant kind | Multi-editor without `If-Match` is silent data loss, so ordering is load-bearing, not preference. Link grants are always Viewer. |
| 3 | Merge protection (`#92`) — the `ci` aggregate is advisory, so a red PR can merge | **Require the `ci` aggregate as the sole required status check** | The aggregate job exists precisely to be the single required check. Requiring each job individually would make adding a CI job a two-place change and drift silently. |
| 4 | Scope of the lifecycle trio (`#102`–`#104`) | **Ship `#102` (query/filter/paginate) alone; archive and TTL stay unbuilt** | List filtering pays off at any canvas count. Archive and TTL only earn their complexity once the collection is genuinely large, which it is not. Revisit when it is. |
| 5 | Fate of the private pre-build PRD | **Delete it** | This document supersedes it as the product contract — the top of scrim's doc tree, above the six reference docs mapped in the header, not a replacement for them. Its irreplaceable content — the 2026-07 alternatives survey and the relay rejection — is absorbed into §2.1 and §8.1, so the deletion loses nothing. |
| 6 | Does the hub need a role model? (`#130`) | **Yes — `admin`/`member`/`guest`, derived from an IdP claim, never a scrim-side user list** | Ownership plus a shared admin *token* is an ACL, not a user model: nobody can reassign an orphan or be de-privileged. An admin person does not read other people's canvases (§7.6). Claim-derived keeps "no user list to pre-seed" and keeps the IdP the source of truth. Rejected: an admin role alone (leaves no lesser tier for a recipient who should not create canvases) and keeping ownership-only (leaves `#131` unbuildable, since reassignment needs a named principal entitled to do it). |
| 7 | Where does human-facing chrome live? (`#126`) | **A scrim-owned wrapper page at `/c/<id>/` with the canvas in a sandboxed iframe** | §12.1 commits to never protecting the viewer from the canvas, so chrome injected into the agent's document would be readable, tamperable, and hideable by that document — a canvas could misreport its own owner. The iframe protects *scrim's statements*, not the viewer. Rejected: injecting a toolbar like the reload script (untrustworthy for exactly that reason) and gallery-only controls (invisible to a recipient arriving from a link, who has never seen the gallery). |
| 8 | Should there be an anonymous `public` grant? (§5) | **No — `link` is the widest anonymous reach** | A canvas readable with no credential makes the hub a publishing platform, with a threat model scrim has not written. It is also unbuildable behind an IdP reachable only on a private network, since widening the grant without widening the login yields a canvas people can be pointed at but not admitted to (§12). The §5 non-goal is reaffirmed rather than reversed. |
| 9 | What does an unauthenticated visitor see? (`#125`) | **A hub landing page — identity-free, with a Log in control** | Today every human-facing route bounces an anonymous browser into the IdP, so a silently-granted recipient meets a login form with no idea what they were reaching for. `/logged-out` already proves the pattern is safe: gate-exempt by exact match, no session read, nothing disclosed. Rejected: keeping the bare redirect (the recipient's first impression is an unexplained login) and an explainer only on a denied canvas (leaves `/` still unreachable). |
| 10 | Is a grantee notified when a canvas is shared? (§5) | **No, for now** | Sharing stays silent and the sharer sends the link. SMTP is an outbound dependency and a new failure mode in a seven-dependency binary, and an in-app inbox is visible only to someone who already logs in — which is the person who least needs telling. Revisit when the collaborator flow is real enough to generate the complaint. |
| 11 | Fate of the Authentik grantee directory (`#132`) | **Delete it, with no replacement** (revised 2026-12-22; the 2026-09-05 choice was an IdP-neutral replacement) | It named the IdP scrim migrated off and nothing configured it, so it was removed (`#221`). Autocomplete stays on the observed-principal registry, and a first share to someone the hub has never seen takes a full email address. That cost, the reason deletion was first rejected, is accepted: no IdP-neutral source was ever built. One can still be proposed, display-only and never read by enforcement. |
| 12 | What is a comment anchored to, and who can read it? (`#128`, `#129`) | **Canvas threads stamped per message with the reviewed version; optional HTML element anchors fixed to the root version. An independent Viewer grant or stronger is required.** | Later revisions cannot silently retarget an anchor. Links disclose no feedback; agents participate through the same role checks. |
| 13 | What version does a recipient see? (`#134`) | **A share is pinned to a version, defaulting to `Latest` — a tracking mode that re-resolves on every read, not a stored pointer to the newest snapshot.** Gated on `jedwards1230/scrim#108` | §7.8 makes a push replace content under a stable URL, so a shared link shows whatever the agent pushed most recently and a recipient can open a canvas mid-edit; the pin is how an owner hands over a stable artifact while the agent keeps working. `Latest` must stay a mode rather than a resolved number, or the default silently becomes a freeze. It is gated because auto-snapshot on write (`#108`) is what makes a push produce a version at all — without it the list shows only the moments someone ran `snap`, which is arbitrary rather than useful. Auto-created versions mean §7.8's "snapshots are the user's" now covers a mostly system-created list; its retention guarantee is untouched. Rejected: latest-only with history as a view-only panel (leaves the owner no way to stabilise what a recipient sees, which is the actual complaint) and a publish/draft model where pushes land on a draft the owner promotes (turns every push into a two-step for the agent-only case that is the overwhelming majority, and gives the watcher of §3 a stale canvas by default). |

## 14. Divergences from the 2026-07 plan
Recorded deliberately: the built product wins, but the reversals should be visible.

| 2026-07 decision | What shipped | Read |
|---|---|---|
| "Relay / cross-network: out of scope **forever**" | The hub shipped and is deployed | **Partial reversal.** A *relay* — a reverse tunnel proxying live local daemons — remains firmly out of scope and was rejected on its merits. The hub is a central store clients push to, which is a different design that avoids the problems the relay had. The "forever" applied to the mechanism; the goal was met another way. |
| "Snapshot/verify: out of scope" | `snap`/`snaps`/`revert` shipped | **Split.** Snapshotting shipped as filesystem versioning. *Verification* stayed out of scope exactly as planned — agents still use their own headless tooling. |
| "Raw HTML/CSS/JS only. No markdown" | `index.md` renders via goldmark | **Narrow reversal.** Only as a directory-index fallback; a direct `.md` request still returns raw source. Broader rendering came later, as an explicit `?view` (§7.10, `#101`). |
| "Plugin is a thin skill wrapper. No MCP" | An MCP server ships in the binary (§7.5); the skill tells agents to prefer it | **Reversal, and the most consequential one.** MCP turned out to be the better agent transport than shelling out. The plugin was later removed: the server now serves the skill itself. |
| Plugin home: `repos/claude-plugins/plugins/scrim/` | No plugin; the skill ships in the binary | **Changed twice.** First the scrim repo hosted its own marketplace, to version the skill with the tool. Then the MCP server began serving the skill, which left the plugin with nothing to do. |
| "deps ≈ fsnotify + mDNS lib only" | 7 direct dependencies | **Grew as scope grew** — the planned two (fsnotify, mdns) plus five that are each load-bearing for a feature the plan did not have: go-oidc and oauth2 (identity), the MCP go-sdk (§7.5), goldmark (markdown), and chroma (syntax highlighting, §7.10). The minimalism *policy* held. |
| `scrim open` as the URL verb | `link` (print-only) split from `open` (opt-in `--browser`) | **Refined.** The agent-safe path became structurally incapable of launching a browser rather than merely discouraged from it. |
| No identity model | OIDC login, ownership, grants, devices, agent connections, OAuth resource mode | **Additive.** Entirely absent from the plan; the largest single body of work in the repo. |
