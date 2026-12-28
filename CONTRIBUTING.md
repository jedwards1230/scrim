# Contributing to scrim

scrim is a self-starting daemon that serves agent-authored HTML canvases with
live reload, viewed by a human in a browser.

## Prerequisites

- [Go](https://go.dev/) (version from `go.mod`)
- [golangci-lint](https://golangci-lint.run/)
- [Node.js](https://nodejs.org/) (optional: 18+ for the page-script tests in `go test`, which are skipped without it except in CI; 22+ for the browser suite and the MCP Apps)
- [pre-commit](https://pre-commit.com/) (`pip install pre-commit` or `brew install pre-commit`)

## Build, test & lint

```bash
# Build
make build

# Run
make run

# Install globally
make install

# Go: cached short loop, uncached full suite, or race detector
make test-fast
make test
make test-race

# Real CLI and daemon. Run everything, or select groups locally.
make test-e2e
./scripts/e2e.sh --help
./scripts/e2e.sh --serial lifecycle sse

# Browser setup (Node 22+): first run and after a Playwright bump
cd test/browser
npm ci
npx playwright install --only-shell chromium
cd ../..
make test-browser

# Parallel vet, lint, race, CLI and Chromium; builds the two shared binaries once
make qa

# Production-size frame eviction tests and a standalone benchmark
make test-stress
make bench

# MCP Apps: rebuild the embedded pages after a change in views/
make views

# Vet
go vet ./...

# Lint
golangci-lint run ./...

# Format
gofmt -l -w .
```

The shell suite runs independent groups in parallel: `core`, `idle`,
`lifecycle`, `sse`, `canvas`, `hub`, `login` and `post`. Use `--serial` for ordered
output. CI always runs all groups. The suites use temporary directories and
isolated ports, not your running daemon. For prepared builds, set
`SCRIM_E2E_BIN` and `SCRIM_E2E_FAKEIDP` to absolute executable paths or
`SCRIM_BROWSER_BIN_DIR` to an absolute directory containing `scrim` and
`fakeidp`. Otherwise each suite builds what it needs.

For other engines, install `firefox` or `webkit` with `npx playwright install`
in `test/browser` and run e.g. `SCRIM_BROWSER=firefox make test-browser` at
the root. Use `npx playwright show-report` in `test/browser` after a failure.
[Testing strategy](docs/testing-strategy.md#ci-budget-and-cadence) lists what
runs on PRs, on main and nightly.

The pages in `internal/mcpserver/views/` are built from [`views/`](views/README.md)
and committed, so building scrim needs no Node. CI fails if they are out of date.

## Documentation

Keep documentation current as part of the change, not as a follow-up — update
the README and any affected docs in the same PR.

## Before you open a PR

- Make sure all CI checks pass locally first — run the formatter, vet, linter,
  and tests.
- Run `pre-commit run --all-files` (this repo uses pre-commit hooks).

## Branching & commits

- Branch off `main`; never commit directly to `main`.
- Use [Conventional Commits](https://www.conventionalcommits.org/) prefixes (`feat:`, `fix:`, `docs:`, `chore:`, `refactor:`, `test:`, …).
- Sign your commits where possible (`git commit -S`).
- Keep each PR focused; delete dead code rather than commenting it out.

## Pull requests

- Open the PR against `main`.
- For visible changes, put [inspected screenshots or a short recording](docs/testing-strategy.md#visual-evidence-for-prs)
  of the changed UI in the PR description before requesting review. Show the
  affected states and widths; refresh stale captures. If you can't safely capture,
  inspect or attach them, explain why, how to reproduce and what you checked.
  This is a review aid, not a merge gate. Skip it for nonvisual changes.
- Every PR runs CI. Resolve **all** review threads before the PR is merged.
- **A PR carries at most one `semver:*` label** — see [Releases](#releases). The
  `Semver label` check enforces that and re-runs when you change labels. With no
  label, the changed files decide whether the merge releases.
- A PR can be merged once CI is green and all review threads are resolved.

## Releases

A PR may declare what it does to the version with one label:

| Label | Effect on merge |
|---|---|
| `semver:major` | Cut `vX.0.0` |
| `semver:minor` | Cut `v0.Y.0` |
| `semver:patch` | Cut `v0.0.Z` |
| `semver:none` | **No release** — even if the diff touches product code |
| *(no label)* | Decided by the diff: **no release** if every changed file is dev-only, otherwise **patch** |

An explicit label always wins. Without one, `release.yml` lists the merged PR's
changed files (including the old path of a rename) and skips the release only
when every one matches [`.github/.releaseignore`](.github/.releaseignore). That
file is the single dev-only list, in gitignore syntax, matched by git's own
engine (`git check-ignore`) in `release.yml` and `semver-label.yml`. Anything it
doesn't match is product, including Go source, `go.mod` / `go.sum`, the
`Dockerfile`, `deploy/` (the Helm chart), `api/`, `README.md`, and `plugins/`
(the published Claude plugin). Mind git's rule that a file can't be re-included
once a parent *directory* is excluded (`docs/` + `!docs/x.md` does not work).
A missing or empty file means nothing is dev-only. If the diff can't be
classified (no associated merged PR, e.g. a direct push; the changed-files list
fails or is empty; or the matcher errors), the merge releases as patch with a
`::warning::` -- a missed release is invisible, an extra one is harmless. A
`semver:none` label is still honored whenever the PR's labels were read.

The `Semver label` check never requires a label; it fails only on more than one
`semver:*` label, and warns (without failing) when a `semver:major|minor|patch`
label sits on a dev-only diff.

A release publishes a single immutable `vX.Y.Z` tag, cross-built binaries, a
multi-arch image, and the Helm chart at
`oci://ghcr.io/jedwards1230/charts/scrim`.

If a release is missed anyway, recover it with a manual dispatch rather than a
second merge:

```bash
gh workflow run release.yml -f bump_type=minor
```

## Plugin version convention

This repo hosts its own Claude Code plugin marketplace (`.claude-plugin/marketplace.json`,
`plugins/scrim/`) so `scrim` can be installed via
`/plugin marketplace add jedwards1230/scrim`. `plugins/scrim`'s
`.claude-plugin/plugin.json` version is the **plugin's own** semver and
deliberately does not track the scrim tool's release version — the two drift
apart on purpose (the plugin is at `0.4.1` while the tool is at `v0.9.0`). It
doesn't bump on every commit, only when the tool's functionality changes in a
way that changes the plugin-relevant surface (new verbs, changed behavior the
skill documents).

When that happens:

1. Bump `plugins/scrim/.claude-plugin/plugin.json`'s `version`.
2. Bump the matching `scrim` entry's `version` in `.claude-plugin/marketplace.json`
   to the same value.
3. Bump `.claude-plugin/marketplace.json`'s own `metadata.version`, sized by
   what changed: major for a plugin added/removed, minor for core marketplace
   metadata changes, patch for a plugin version change.

`.github/workflows/plugin-version-check.yml` (via `scripts/check-plugin-versions.sh`)
enforces steps 1 and 2 in CI on any PR touching `plugins/**` or
`.claude-plugin/marketplace.json`, and enforces that step 3's `metadata.version`
was bumped *at all* — an unchanged one fails the job. What it does **not**
enforce is step 3's major/minor/patch *sizing*: that convention is printed as
advisory prose in the job summary and is never checked.

### Skill evals

Every skill needs evals in `plugins/scrim/evals/`: at least one case that should load the skill and one near-miss that shouldn't. Aim for four and one. The Skill Evals CI job fails without them, but doesn't run them; [`check-skill-evals`](https://github.com/jedwards1230/claude-plugin-actions#check-skill-evals) documents the grader format and how to run the check locally. Run the evals yourself (each run calls a model) when you add a skill, change its `description`, or edit its cases:

```bash
claude plugin eval plugins/scrim --ablation none --runs 2 --no-publish --case '<glob>'
```
