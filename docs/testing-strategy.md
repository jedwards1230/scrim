# Testing strategy

What scrim tests today, what it should test next, and how performance
regressions get caught. This is a plan, not a description of the current state
— everything under "Proposed" is unbuilt.

## Where we are

The unit and HTTP-level coverage is already good. 22 packages have tests; the
two that carry the most behavior are also the two best covered — `internal/server`
at 77% and `internal/mcpserver` at 80% — and both are *integration*-grade
already, not unit tests wearing a costume. `internal/server` drives the real
mux through `httptest`; `internal/mcpserver` stands up a real
`server.NewHub` behind `httptest` and talks to it over the real wire
(`internal/mcpserver/backend_hub_test.go:25`). There is a working fake OIDC
provider (`internal/oidc/oidctest`) that mints real RS256 ID tokens and drives a
full auth-code login, and a working fake authorization server for OAuth
(`internal/mcpserver/oauth_test.go:33`).

So the useful question is not "add integration tests" — a lot of what other
projects would call integration tests already exist here. It is: **which seams
are still untested, and which of those need something the current harnesses
can't give.**

Three things are true and worth stating plainly before any plan:

1. ~~**`scripts/e2e.sh` runs in no workflow.**~~ **DONE.** This was the largest
   risk in the repo when this document was written: the entire suite — the hub
   token/grant/ownership surface, actor attribution, and the privacy log-redaction
   regression among them — gated on someone remembering to run a script. It
   reports its own totals on every run (`passed:`/`failed:`/`skipped:`), which is
   the number to trust; counts written into prose here go stale silently. It now
   runs as its own parallel `e2e` job in `ci.yml`, present in the
   `ci` aggregate's `needs` *and* its results array, and mutation-tested to fail
   the build on a broken assertion.
2. **Three load-bearing paths sit at 0% coverage.** `server/hub.go:74 broadcast`
   (the SSE fan-out — SSE is tested for *shutdown* and for the connection *cap*,
   never for actually delivering a reload to a live client), `daemon.go:49 Ensure`
   / `:206 spawnAndWait` / `spawn.go:11 detach` (the entire self-start path,
   which the PRD itself calls "the main defect surface"), and
   `mcpserver.go:813 handleShareCanvas` / `:861 handleListGrants`.
3. `BenchmarkFrameStoreMintAtCapacity` measures steady-state eviction at
   three sizes. `FuzzNormalizeValue` checks that stored JSON stays canonical
   on reload, and `FuzzANSI` feeds the log renderer hostile text. The broader
   benchmark regime below remains a proposal.

### Fixture isolation

Never point tests at real canvases in `~/.scrim`, the default daemon on `7777`,
or a live hub. A manual run needs an isolated `--dir`/`SCRIM_DIR` (for example,
`mktemp -d`) and a non-default port. Use the same settings for every command,
including `stop`.

Go tests use `t.TempDir()` and `Port: 0`, or never listen. In
[`scripts/e2e.sh`](../scripts/e2e.sh), call `use_port` per new scenario;
`hub`/`push` use `alloc_port` and explicit `--port` because they don't take
`commonFlags`. Set `SCRIM_E2E_PORT_BASE` per invocation only if needed: exporting
one value for concurrent runs makes them share a block. PID-derived allocation
can still collide; a collision fails the test.

[Browser workers](../test/browser/lib/servers.js) start their own daemon, hub,
and fake IdP with temporary data, `HOME`, and login store. Workers reserve
separate port blocks within a run; independent runs may still collide.

## Integration testing

### The split rule

The repo already made the right call — OIDC-dependent cases went to Go rather
than shell, because an OIDC hub fails closed at startup without a live IdP and
standing one up in bash is impractical (`scripts/e2e.sh:1496-1503`). Generalize
that into a rule:

> **Go is the default. Shell e2e is only for what needs a real process, a real
> built binary, or real CLI ergonomics.**

That means shell keeps: daemon spawn/stale-pid/double-start, version-skew
restart, idle-timeout self-exit, SIGTERM handling, browser-launch opt-in, and
`--flag` surface checks. Everything protocol-level — auth matrices, grant
enforcement, SSE payloads, the machine API, MCP tool behavior — belongs in Go,
where it is faster, debuggable, and race-detected.

Do **not** duplicate what shell already covers well. `scripts/e2e.sh --help`
lists the independently runnable groups. Keep scenarios that share state in
one group: for example, storage recovery uses the hub setup. Selecting groups
is a local convenience; CI requires the whole suite and rejects skips.

### The in-process trio

Several planned tests need a hub, an MCP server, and an identity provider alive
at once. Every piece already exists and is already wired up somewhere — they are
just wired up three different ways in three different files. Consolidate into one
test-only helper (`internal/testenv`), assembling:

- `oidctest.New(t)` — the fake IdP, plus `IdP.Login(t, auth, returnTo)` which
  returns a usable session cookie (`internal/oidc/oidctest/login.go:17`).
- `server.NewHub(...)` behind `httptest.NewServer` — the pattern in
  `hubgate_oidc_test.go:24`, which already builds a parallel authenticator
  sharing the hub's session secret so tests can mint valid cookies directly.
- The MCP server pointed at that hub's URL — the pattern in
  `backend_hub_test.go:25`, driven end-to-end over streamable HTTP by
  `oauth_attribution_test.go:177 runListOverHTTP`.

That is a consolidation, not a new harness. Resist building an external
orchestration layer (docker-compose, testcontainers): nothing here needs a real
network, a real database, or a real IdP, and adding one buys flakes and CI
minutes for no fidelity gain.

### What to add, in priority order

**1. SSE delivery (Go).** `broadcast` is the mechanism the entire product rests
on, and Go covers it for one client only (`TestSSEState`: reload, state, and a
change nobody was connected for). Test: connect N `httptest` SSE clients to one
canvas, write a file, assert every client receives exactly one `event: reload`
after the 200ms debounce, and that a client on a *different* canvas receives
nothing. Also assert coalescing: ten rapid writes produce one reload, not ten
(the per-client channel is `make(chan struct{}, 1)` with a non-blocking send —
that coalescing is a designed behavior and nothing asserts it).

**2. Daemon spawn (Go, process-level).** `Ensure` and `spawnAndWait` are only
exercised by shell today. A Go test that builds the binary once (`go test` can
`exec` a fixture built by `go build` in `TestMain`) and drives `Ensure`
concurrently gives a race-detected version of e2e scenario 10, which is exactly
what issue #8 needs. This is the single highest-value Go addition: it converts
a once-observed shell flake into something `-race -count=100` can characterize
in seconds.

**3. The grant enforcement matrix (Go). DONE.** Two tables, each with every
answer written out rather than computed:

- `internal/identity/matrix_test.go` asks the access decision itself: every
  kind of caller against every action, on both kinds of hub. A new action
  without a column fails it.
- `internal/server/access_matrix_test.go` asks the hub over HTTP: every kind of
  caller, in a browser and as a device or forwarded agent, against the real
  route of each action. `TestStorageAuthzMatrix` covers the storage scopes, and
  `TestWritesRecheckAuthorizationUnderLock` and
  `TestRoleRecheckedUnderLock` the second decision under the canvas lock.

A new action needs a row in the policy table, a column in the first matrix and,
if it has a route, a column in the second.

**4. MCP grant tool handlers (Go).** `handleShareCanvas` / `handleListGrants` at
0%. The backends beneath them are tested; only the tool handlers aren't. Small,
mechanical, do it while the trio is fresh.

**5. Push/swap atomicity under concurrency (Go).** `assertNoStagingLeak`
(`handlers_push_swap_test.go:95`) and the `renameStagedSwap` fault-injection seam
already exist. What's missing is the concurrent case: two simultaneous pushes to
the same id must serialize through `pushLocks` and leave exactly one coherent
canvas; two to *different* ids must not serialize. Run under `-race`.

**6. A real browser, for what only a browser decides. DONE.** This document used
to call a browser-driven reload test not worth building, because it would be the
flakiest thing in the repo. Two things changed that. Canvases now run in a
sandboxed frame, and only a browser enforces the sandbox. And #253 was a reload
bug the other suites missed, because it depended on how the browser's
`EventSource` treats an error answer.

`test/browser` drives the built binary with Playwright. PRs run all of it in
Chromium, and the page tools and tool connections suites in Firefox and WebKit too;
the nightly run has all of it in all three. It covers the canvas sandbox, live reload,
`scrim.storage` persistence, and the main pages at desktop and phone width.
The restart, 502 and dropped-connection recovery cases run concurrently on
separate workers so none can interrupt another's server. The last two also check
that a canvas nobody edited keeps its in-page state across the reconnect that
coming back to a background tab causes. The comments suite checks role-dependent
controls, thread moderation, agent delivery and replies, literal text rendering,
and unsent drafts when the canvas changes.

The posted-files suite runs `scrim post` against a local daemon and a hub. It
checks that a markdown, code and log file display at both widths without errors
or a page that scrolls sideways, that line links and the copy button work in the
sandboxed frame, that a repost reloads the file and not the shell, that an HTML
canvas gets none of the file view's CSS or script, that HTML in a code or log
file is text, and that a file's comments stay usable and turn stale after a
repost.

The version history suite pushes over a canvas, restarts the hub and opens the
old version while the live page still shows the new one. It then restores it and
undoes that, checks that a restore stops when somebody published meanwhile, and
that a phone fits the page.

The recently deleted suite deletes canvases and restores them, also under another
address when theirs is taken. It checks that only a confirmed delete is for good, where
the focus goes when a card disappears, and that the page fits a phone.

The comments app suite frames the app that `show_comments` opens the way a
strict chat app does (scripts only, no network) and passes its tool calls to a
real `scrim mcp` and hub. It checks replying, resolving and undoing, what a
Viewer is offered, handing a comment to the chat, and what the app says when a
call fails. The card app suite does the same for `show_canvas`: sharing and
removing access, that a share link's secret stays in its own box, that a
reopened chat shows access as it is now, and that the fallback colors follow the
chat's theme. The versions app suite does it for `show_versions`: comparing,
restoring and undoing, a page that changed meanwhile, a reopened chat, a lost
answer, and that a Viewer sees no versions. What needs no browser is tested in
`views/src/**/*.test.ts` and in `internal/mcpserver`.

The page tools suites run a hub with two stand-in tool servers. One covers what
people meet: connecting, allowing, *Not now*, stopping, two people on one page, being
asked again after another person's edit, a server that is down, and a long question that
must keep its warnings and buttons on a small screen. The other opens a
hostile page that tries the known ways to send out what it read, and the same code
in an ordinary canvas as a control. `UNSHOWN` lists, by engine, the attacks that don't
get out of the control either, and so prove nothing there. The spec fails if one
joins or leaves that list. PRs run it in all three engines, because in Firefox and
WebKit only a script takes WebRTC away.

The flakiness worry still stands, so it sets the rules for that suite:

- Wait on something observable, never on a fixed sleep.
- Change files through `post` or `push`, or before the servers start. A page opened between
  a change and its reload event has its frame replaced under the test.
- `retries: 0`. A test that needs a retry has a bug; fix it.
- Each worker runs its own servers, on its own ports and data dirs.
- Test only what needs a browser. Anything a Go test can assert belongs in Go.

**Not worth building:** a mocked filesystem layer.

### Visual evidence for PRs

Show what changed, not a quota of screenshots. Render the branch with realistic
synthetic data. Choose the affected layouts, roles and states (e.g. the header
and gallery at phone width and the open title menu on an Accounts hub, as in
[PR #266](https://github.com/jedwards1230/scrim/pull/266)). For fixes, pair
base and branch at the same size and state when practical. Record a short clip
when motion matters. Label the browser, viewport and state; a phone-sized
Chromium render isn't a device test. Identify any isolated render as such.

**Example: the local header after three hours.** After the
[browser setup](../CONTRIBUTING.md#build-test--lint), save this temporary spec
as `test/browser/specs/header-proof.spec.js`. Adapt the data and assertions to
reach the changed state. Use `hubPage` and `hub` for signed-in views, not a real
account. The [fixtures](../test/browser/lib/fixtures.js) isolate ports and data.

```js
import { test, expect, VIEWPORTS, canvasHeading } from '../lib/fixtures.js';
test.use({ canvases: { roadmap: { 'index.html': '<h1>Spring roadmap</h1>' } } });
test('header age', async ({ page, daemon }, info) => {
  daemon.age('roadmap', new Date(Date.now() - 3 * 3600000));
  for (const [name, size] of Object.entries(VIEWPORTS)) {
    await page.setViewportSize(size);
    await page.goto(daemon.canvasURL('roadmap'));
    await expect(canvasHeading(page)).toHaveText('Spring roadmap');
    await expect(page.locator('#updated')).toHaveText('Updated 3h ago');
    await page.screenshot({ path: info.outputPath(`${name}.png`) });
  }
});
```

```bash
cd test/browser
out=$(mktemp -d)
env -u SCRIM_BROWSER_BIN_DIR SCRIM_BROWSER=chromium npx playwright test \
  specs/header-proof.spec.js --output "$out" --reporter list
find "$out" -name '*.png'
```

1. Open each image or play the clip (agents: use an image/video-capable tool).
   Check the change, clipping and surrounding content. Passing assertions aren't
   visual inspection. Never publish private canvas data, identities, tokens,
   capability URLs or traces. Remove the temporary spec; don't commit captures.
2. Upload the inspected files with `gh`. Reference each one in the PR body with
   descriptive alt text and a caption, e.g. `![Phone header](./phone.png)`, then
   repeat `--attach` per file. `gh` replaces each path with the uploaded URL:

   ```bash
   gh pr edit <number> --body-file body.md --attach ./desktop.png --attach ./phone.png
   ```

   `gh pr create` takes the same flags. Paths in the body file are relative to
   its directory. `--body-file` replaces the whole description, so start from the
   current one. If your `gh` has no `--attach`, update it, or drag the files into
   the description in a signed-in browser. Check the rendered body before
   requesting review and refresh it after visible revisions. Don't use
   third-party hosts.
3. If capture, inspection or attachment is unsafe or unavailable, state which
   step and why in the description, give exact setup and interaction steps
   (including viewport and expected result), and list only checks actually run.

## Performance testing

### What actually matters

scrim's workload is a handful of humans watching canvases, not a service under
load. Most of the system has no interesting performance story and should get no
tests. Five things do, ranked by actual risk:

**1. The SSE connection cap is off in the local daemon.**
`defaultMaxSSEClients` and `defaultMaxSSEClientsPerCanvas` (256 / 32,
`internal/server/hubmode.go:115-116`) are applied only in hub mode, surfacing as
`hub.maxGlobal` / `hub.maxPerCanvas`; the local daemon leaves both at 0 =
unlimited. Broadcast holds one global mutex while iterating a canvas's clients
(`hub.go:74`). With the cap on, contention is bounded by construction. With it
off, it isn't. This is a design question a benchmark should answer: measure
`broadcast` at 10 / 100 / 1000 clients and decide whether the local daemon needs
a (generous) default cap. Most likely answer: yes, and the benchmark is how you
pick the number.

**2. Push latency includes deleting the previous canvas.** The swap is
aside-rename-delete, and removing the aside copy (`canvas.RemoveTombstones`)
runs inline in the request (`handlers_push.go`) *inside* the id's write lock — so a push pays for
deleting the old canvas, and the next push to the same id waits for it. Benchmark
push of a full-size canvas (1000 entries / 50 MiB, the configured caps) over an
existing canvas of the same size. If the delete is a meaningful share of the
total, move it to a background goroutine; that is a two-line change the benchmark
justifies.

**3. Snapshots traverse the full canvas.** Pushes, posts and guarded hub edits hard-link
immutable files where possible, falling back to copies. A one-line edit
can still cost O(canvas size) in time and disk on separate mounts.
The hub prunes automatic undo points after 20 entries or 250 MiB per canvas.
Exercise those limits across restarts and verify deliberate snapshots survive;
manual snapshots are not subject to them (#45).

**4. Device and principal stores are whole-file rewrites under one global mutex.**
`tokens.json` and `principals.json` marshal the entire list on every write
(`device.Store.save`, `principal.go:139`), each behind a single
`sync.Mutex` — unlike canvas metadata, which is sharded per-canvas. Minting one
device rewrites every device (authentication itself is in memory). Benchmark create/revoke at n = 10 / 100 / 1000 to
find where it bends. This is the sleeper: it is fine now and quadratic later.

**5. The hub index at many canvases.** The gallery reads `meta/<id>.json` per
canvas. Benchmark the index handler at 10 / 100 / 1000 canvases.

**Explicitly not worth measuring:** end-to-end HTTP RPS (net/http is not the
bottleneck here and the number would only measure the runner), markdown
rendering, gzip, or anything in `internal/gzipx` / `internal/dircopy`.

### Benchmarks vs. load generation

Go benchmarks for all five. No load-generation tool. A `vegeta`/`k6` harness
would measure GitHub's shared runners more than it measures scrim, and nothing
in this system is expected to face concurrent load that `b.RunParallel` can't
represent. The one genuine concurrency question — many SSE clients on one canvas
— is better expressed as a benchmark of `broadcast` plus a `-race` stress test
of the watcher, because the risk there is a *correctness* failure under
contention, not a throughput ceiling.

That watcher stress test deserves its own note. `scheduleReload`
(`internal/server/watcher.go:144`) carries a 30-line comment documenting a real
prior crash (a `WaitGroup` driven negative by `Reset` on an already-firing
`AfterFunc`), and `Close` has a documented ordering requirement. That is the
most concurrency-delicate code in the repo and it deserves a dedicated
`-race` test hammering register/write/deregister/close concurrently. It is not a
performance test — it just lives next to one.

### Regression detection

A benchmark nobody reads is worthless, and a benchmark that gates CI on
wall-clock is worse — shared runners are noisy enough that it would train
everyone to re-run until green. So split the mechanism in two:

**Per-PR, blocking — assert what is deterministic.** Two kinds of assertion,
both stable on any runner:

- **Allocation counts.** `b.ReportAllocs()` plus a `testing.Benchmark(...)`
  wrapper in a normal `Test` function asserting `AllocsPerOp() < N`. Allocations
  don't vary with runner load. An accidental `[]byte` copy per SSE client, or a
  full re-marshal added to a hot path, moves this immediately.
- **Complexity ceilings.** A test asserting push of a 1000-entry canvas, or
  minting the 1000th token, completes under a *generous* bound (10× measured,
  not 1.2×). This catches an O(n) path going O(n²) — the failure mode that
  actually matters — and never fires on a slow runner.

**Nightly, advisory.** `go test -bench=. -benchmem -count=6`, results uploaded as
an artifact and `benchstat`-compared against the previous night's artifact, with
the delta table written to the job summary. Non-blocking, human-read. Do *not*
build an auto-issue-filing bot: for a repo this size the machinery would outlive
the signal.

Be honest that the nightly is the weaker half. The blocking allocation and
complexity assertions are what will actually catch a regression.

## Flake resistance

Scenario 10 waits for both racing adds, then polls for a single daemon process
matching the PID in the isolated state file and checks that both canvases are
served. The SSE scenarios wait for the server to register a listener before
writing or requesting shutdown. Browser tests also use the per-canvas listener
count: Firefox can withhold the stream's response until the first heartbeat.

Five rules, all derived from what's already in the tree:

1. **Never assert after a fixed sleep.** Poll an observable with a deadline. If
   there is nothing observable to poll, that is a gap in the product's
   introspection surface, not a reason to sleep.
2. **Assert the invariant, not a transient.** For #8, the thing that must be
   true is "exactly one daemon is *serving*" — one pid in `daemon.json`, both
   canvases reachable — not "the process table has one match right now".
3. **Every test that starts a daemon gets its own `--dir` *and* its own port.**
   ~~`scripts/e2e.sh` does not follow this.~~ **DONE.** When this was written only
   6 scenarios passed `--port` and the rest used the default 7777. Every scenario
   now allocates through `use_port` (or `alloc_port` for `hub`/`push`, the only
   two verbs that don't take `commonFlags`; `mcp` does take them, so the OAuth
   scenario uses both), and scenario 1 asserts against the daemon's own state
   file that it bound the allocated port and not 7777 — so the property is tested,
   not merely intended. The rule stands for anything new.
4. **No second-granularity timing assertions.** `$SECONDS`-based bounds like
   `-le 4` are one scheduling hiccup from failing. Either widen the bound
   drastically or assert ordering instead of duration.
5. **No `t.Parallel()` yet.** There is none in the repo today, and adding it
   before rule 3 is universally true would manufacture exactly the class of flake
   this section is about.

One more trap worth closing: ~~running as root silently skips four
failure-injection tests~~ **DONE.** The count was wrong — it is **three** tests,
not four (`internal/snapshot/snapshot_test.go` ×2, `internal/server/handlers_push_swap_test.go`
×1). `handlers_push_swap_test.go` has three failure-injection tests in all, and
**two** of them are uid-independent by construction (the staged-swap rollback
goes through the `renameStagedSwap` seam; the metadata-write failure occupies
the metadata dir path with a regular file).
Root bypasses the permission checks the third injects, so in a container-based CI
the rollback and staging-leak paths would quietly stop being verified with no red
signal. `requireUnprivileged` now `t.Fatal`s when `CI` is set and euid is 0, and
prints to stderr otherwise. `scripts/e2e.sh` got the same treatment: it records
skips and fails when `CI` is set and anything was skipped.

## CI budget and cadence

| Cadence | Checks |
|---|---|
| Every PR, main push, manual and scheduled run | Separate race and cross-package coverage jobs, vet/lint, CLI E2E, the browser suite in Chromium and its tools suites in Firefox and WebKit, the MCP Apps build and tests, native and static builds, OpenAPI lint, Helm and vulnerability checks |
| Manual and scheduled run | Also the whole browser suite in Firefox and WebKit |
| Main push, manual and scheduled run | `make test-stress` repeats the frame-store tests at production limits with the race detector |
| Nightly (06:23 UTC) | Also repeated watcher races, 30 seconds of JSON normalization fuzzing, and `make bench` |

For a focused investigation, dispatch CI with `repeat_page_tools` enabled to
run `page-tools.spec.js` ten times in each browser in place of the usual browser
suites. Repeats are not retries: a single failure still fails the job.

The CI gate requires success from every job except the deliberately omitted
extended checks on PRs. Build starts alongside tests. The race run is split into
two halves of `internal/server` and everything else, and each browser's suite into
two Playwright shards; together the parts run every test. Race parts and coverage have
separate caches for compiled packages; neither reuses test results. Coverage
still counts cross-package calls. The browser jobs restore the Ubuntu packages
their browser needs from a cache that main saves, since the package mirror is
sometimes too slow for the job's time limit. OpenAPI lint uses a checksum-pinned Vacuum
release, not a source build.

The eviction tests fill and overflow a 64-entry store with four slots per
principal in the normal lanes. `make test-stress` uses the same assertions
with the real 4096/256 limits. This keeps the full-store cases in the PR gate
without paying for thousands of full expiry scans in each instrumented job.
`make bench` reports allocations and time per mint into a full store; timing
is advisory, never a pass/fail threshold.

Use the Actions summary to compare the last prerequisite, slowest Go tests,
shell scenarios, browser cases and Go cache hits. Compare like-for-like warm
runs before changing worker counts. The local `make qa` shares binaries;
CI jobs build independently so neither suite waits on an artifact producer.

## Phasing

**Phase 0 — wire up what exists. MOSTLY DONE.** The e2e job is in `ci.yml` and
every scenario is port-isolated; that took ~124 existing assertions from
unenforced to enforced, which was the best value-per-hour in this document.

**Scenario 10 now uses deadline polling** and retains its failure diagnostics.

Note the original rationale for this item no longer holds: it was expected to
resolve #8 without touching `internal/daemon/lock.go`. It will not. The recovered
failure output shows this assertion **passed** (`found 1`) — the lock worked, and
#8 was never the double-start race its title claimed. The real bug is a negative
timeout margin (worst-case spawn-lock hold ~15.4s against a 15s
`spawnLockTimeout`, with `cmdAdd` calling `daemon.Ensure` before creating the
canvas). Polling for convergence does not fix that timeout margin.

**Phase 1 — close the 0% seams (1-2 days).** Build `internal/testenv` by
consolidating the three existing wire-ups, then use it for SSE delivery, the
daemon spawn path, and the MCP grant tool handlers. The `-race -count=100`
daemon test is the durable answer to #8 that Phase 0 only papers over.

**Phase 2 — the grant enforcement matrix. DONE** (item 3 above), on the server
package's own test hub rather than Phase 1's helper.

**Phase 3 — performance (1 day).** The five benchmarks, the allocation and
complexity assertions, the nightly workflow, and the watcher `-race` stress test.
Deliberately last: it is the least valuable per hour, and doing it before Phase 1
means benchmarking paths that aren't yet correctness-tested.

**Deferred.** The macOS nightly run (do it when a platform bug is
actually reported, or when #19 lands). The snapshot growth assertion (write it
with #45, not before). Load generation (probably never).

The honest summary: Phase 0 is hours and removes the largest risk in the repo.
Phase 1 is the real work. Phase 3 is worth doing but is not urgent, and
saying so is more useful than pretending otherwise.
