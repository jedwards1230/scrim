# Stability & versioning (pre-1.0)

scrim is pre-1.0. Releases are label- or diff-driven (dev-only merges skip them) and each publishes a single immutable
`vX.Y.Z` tag (see [CONTRIBUTING.md](../CONTRIBUTING.md#releases)). Until 1.0,
treat the surface as still-settling: verbs, flags, and on-disk layout can change
between minor versions. This page says what "breaking" means and how upgrades
are handled.

## What "breaking" covers

Two pieces of persistent state matter across an upgrade:

- **Local on-disk state** (`~/.scrim`): canvas directories, per-canvas metadata
  (`meta/<id>.json`), snapshots (`versions/<id>/...`), and the daemon state file
  (`daemon.json`). Canvas *content* is just files you authored — always yours,
  never rewritten by an upgrade. The metadata/snapshot/state **layout** is what a
  release may change.
- **Hub `/data` state**: the same canvas + metadata + snapshot layout, with
  ownership and grants in each `meta/<id>.json`, plus the hub's own stores under
  `meta/`: `accounts.json`, `tokens.json` (devices), `sessions.json`,
  `agent-connections.json`, `tool-connections.json`, `page.tools.json`, `principals.json`, and per-canvas storage in
  `canvas-data/<id>.json`, `canvas-data/local/<id>/` and `canvas-data/<id>.app/`, and
  deleted canvases under `trash/`. The full list, with what each file holds, is in
  [hub.md](hub.md#what-a-hub-keeps-on-disk).

A change to either layout is the kind of "breaking" this policy is about — not a
change to a flag name (annoying, but re-runnable).

## Metadata migrations happen on startup

Layout changes are handled by forward migrations that run when a hub starts, so
an upgrade is a restart, not a manual data step. There is exactly one today: a
hub stamps `owner: admin` on any canvas whose metadata predates ownership, on
every startup (see [identity.md](identity.md#ownership-sharing--tokens)). It is
additive and idempotent — a canvas's authored content is never touched, so it
can't lose your work. The local daemon runs no migrations at all.

Moving those admin-owned canvases to a person is **not** a startup migration:
it changes who can see them, so the operator runs it deliberately, once, with a
dry run first (`POST /api/operator-migration`, see
[hub.md](hub.md#operator-migration)).

Recording the account behind each address is not a startup migration either.
A hub's metadata gained optional fields: `owner_subject` and
`previous_owner_subject` in `meta/<id>.json`, `target_subject` on each user
grant there, and `pinned_subject` and `pinned_at` on a device in
`meta/tokens.json` (a device's `owner_subject` already existed and is not
touched). New writes fill them in. For records written
earlier, the operator runs `POST /api/identity-migration`, which has a dry run
and a revert (see [hub.md](hub.md#identity-migration)). Every field is omitted
when empty, so an older binary reads the files and ignores them (and drops
them when it rewrites a file; re-run the migration after upgrading again), and
a revert restores the files byte for byte when nothing else wrote in between. The migration
never rewrites a canvas whose metadata has a field this version does not know; it lists it as
failed instead. An apply also writes `meta/identity-migration.pins.json`, the
pins it made, so a re-run after a rollback never pins a record to a different
account (a revert removes the file once it is empty).

Since the release that moved access onto these fields
([#208](https://github.com/jedwards1230/scrim/issues/208)), an Accounts hub
decides ownership, user grants and devices by account. That is a breaking
change for credentials that act as no account (a device owned by `admin` or
minted for an address nobody holds, an agent whose token names no OAuth client,
and a person who has never signed in), which get `403`
where they used to work; run the identity migration before or right after
upgrading. A rollback to an older binary still reads the files.

Since [#215](https://github.com/jedwards1230/scrim/issues/215) there is one way
for scrim mcp to act for other people: OAuth plus the attestor. Both hub modes refuse the admin push token with an `X-Scrim-Actor-*` header, and
`scrim mcp --http` with OAuth refuses to start on any other hub token. The
signed gateway identity headers and the setting that enabled them are gone. A
shared server needs `--attestor-token-file` on the hub and `--hub-attestor-file`
on scrim mcp **before** the upgrade; a server for one person needs no change.
See [mcp.md](mcp.md#the-attestor-shared-servers).

Not everything that changed layout got a migration. The v0.1 `.scrim.json`
sidecar was **replaced** by external `meta/<id>.json` files, not migrated: a
v0.1 canvas upgraded in place keeps all of its content but silently loses its
title, description, and icon, which have to be re-set with `scrim add --title`
/`--desc`/`--icon`.

An older version ignores `trash/`, where a hub keeps
[recently deleted](hub.md#recently-deleted) canvases: they take space and can't be restored
until the hub is upgraded again. `DELETE /api/canvases/{id}` used to answer `204` always; it
now answers `200` with a body when the canvas can be restored.

Because migrations run **forward** on startup, downgrading to an older binary
after a newer one has migrated the on-disk state is not supported — the older
binary may not understand the newer layout. Snapshot a hub's `/data` before a
major upgrade if you need a rollback path.

The shared key-value store migrates each canvas on first access. It commits
existing shared keys to the transactional store before serving them from there.
The older file layout can still hold private viewer settings, but an older
binary won't see new shared writes, named records or uploads. Restoring a
pre-upgrade backup, not just starting an older binary, is the rollback path.

## Version-skew auto-restart is a stability feature

The self-starting daemon guards against a stale process serving under a
just-upgraded CLI. Every self-start check compares the CLI binary's own version
against the version a running daemon reports on `/api/status`; a mismatch is
treated the same as a stale/dead daemon — the old one is stopped gracefully and
a fresh one is started transparently. Canvases are untouched (they live on disk,
independent of the daemon process).

This is deliberate: after `go install`-ing a new scrim, the very next verb
transparently retires the old daemon, so you never silently keep talking to a
process built from last week's code. The check is skipped for an unversioned
"dev" build (no `-ldflags` version, no VCS revision, and not installed at a
release tag), so a `go run`/`go test` build doesn't restart a real daemon on
every invocation. Up to v0.45.1, `go install` builds counted as "dev" too, so
they left an older daemon running.

## OpenAPI document version

A released hub serves `GET /api/openapi.yaml` with `info.version` set to the
release the binary or container was built from, without the tag's leading `v`.

The checked-in [`api/openapi.yaml`](../api/openapi.yaml) always says
`0.0.0-dev`, a placeholder that names no release (a test fails if a real version
is put there). A hub serves that placeholder when:

- the build is not a release: it has no version stamp (`go build`, or
  `go install` at a branch or commit rather than `@vX.Y.Z`), or its stamp is not a plain `vX.Y.Z` (`make build` between tags
  or with local changes, which stamps `git describe` output; a prerelease tag; a
  container image built without `VERSION`).
- the hub has no OIDC and the request carries no valid bearer (the read token is
  not one). The route needs no sign-in, and such a hub shows its exact release on
  no other public page, so it isn't given away here. Send the admin push token
  or a device token to get the release. A hub with OIDC already shows it on
  `/logged-out`, so it serves the release to everyone.
