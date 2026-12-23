# Versioning, change tracking and S3 backup: plan

**Status: proposal, awaiting approval. Nothing here is built.** Phases are at the
[end](#phases). When a phase lands, move what it shipped into `PRD.md`, `hub.md` and
`mcp.md`, and delete this file after the last one.

## The design in short

- **Every accepted write to a hub canvas records a version**: push, file write, edit, copy,
  revert. Nobody has to remember to snapshot, and there is no timer that can lose an edit.
- **A version is a small manifest pointing at content-addressed blobs.** An edit to one file
  stores that one file, compressed.
- **Busy bursts are grouped when listed, not when saved.** Twenty edits in five minutes show as
  one row that expands to twenty.
- **An audit log** records who changed what, when and by which route, including sharing changes
  and deletes.
- **Local disk stays primary. S3 is optional**: an asynchronous copy to restore from. With no S3
  configured, nothing about it runs. If S3 is down, the hub keeps working.

This builds on the decision in #106 (extend snapshots; neither git nor a CRDT) and covers #107,
#108, #45 and #127. It makes #109 and #134 easier but leaves both separate.

### Decisions already made

| Question | Decision |
|---|---|
| S3's role | A copy of local disk, never the primary store |
| Retention | Thin automatic versions by default; versions a person takes are always kept |
| Who reads history and the audit log | People who can edit the canvas, plus the admin credential |
| Backup of a deleted canvas | Kept 30 days, then removed; an explicit purge removes it at once |
| Backup scope | Canvases, history, audit log, sharing, accounts, page data. No sessions or device tokens |
| S3 client | Small in-house client on the standard library |
| Off-site copy | Not in this plan |

## Where things stand

| Area | Today | Reference |
|---|---|---|
| Snapshots | Manual, plus one before a revert or an overwriting copy. Each is a full copy of the directory | `internal/snapshot/snapshot.go` (`Create`, `copyTree`) |
| Naming | `<UTC timestamp with nanoseconds>[-label]` directories under `versions/<id>/` | `snapshot.go` (`parseName`) |
| Retention | None (#45) | `PRD.md` §7.8, §12 |
| Per-file writes | Atomic temp + rename, 2 MiB cap | `internal/server/handlers_hub_files.go` |
| Push | Staged, then swapped in; 50 MiB and 1,000 entries at most | `internal/server/handlers_push.go` |
| Serialization | One in-memory lock per canvas; ownership is re-checked under it | `internal/server/writelock.go` |
| Live reload | `fsnotify` on the canvases directory, then SSE | `internal/server/watcher.go` |
| Page data | A separate store with its own lock; not versioned, and a revert leaves it alone | `internal/canvasdata`, `hub.md` |
| Who changed it | Not recorded. The request does carry it | `internal/identity` (`Claims`) |
| Who can list versions | Anyone who can view, including through a share link. They see names, labels and times, not content | `hubgate.go` (`serveOIDCRead`), `handlers_hub_snapshots.go` |
| Web UI | A version list you can't click | `templates/shell.html.tmpl` |
| Backup | None in scrim. `PRD.md` §7.8: "The hub is not a backup" | |

**The local daemon keeps its hard invariant.** Automatic versions, the audit log and S3 are
hub-only. It shares only the new storage format, through `scrim snap`. Files edited directly on a
local daemon's disk get no automatic history, because scrim never sees who edited them. A canvas
that needs history belongs on a hub.

## Data model

### On disk

```text
versions/<id>/
  20260102-150405.000000000-label/   existing full-copy snapshots, still readable
  manifests/<name>.json              one per version, never modified
  blobs/<aa>/<sha256>.gz             file contents, shared by this canvas's versions
meta/audit/<id>/2026-01.jsonl        per-canvas audit log, one file per month
meta/audit/hub/2026-01.jsonl         hub-wide events that outlive a canvas
```

**Blobs are per canvas, not shared across the hub**, which departs from #107's "shared store"
idea. Deleting a canvas then stays one directory removal, garbage collection needs only that
canvas's lock, and nobody can learn from timing or size that another canvas holds the same file.
The cost is duplicated blobs after a copy, which is negligible at these sizes.

### A version

```json
{
  "v": 1,
  "name": "20260102-150405.000000000",
  "history_id": "random, fixed when the canvas is created",
  "parent": "20260102-150112.000000000",
  "kind": "auto",
  "event": "01J...",
  "actor": {},
  "route": "file.edit",
  "title": "...", "description": "...", "icon": "...",
  "files": [{"path": "scene.html", "sha256": "...", "size": 14493, "mode": 420, "mtime": "..."}],
  "changed": {"added": [], "modified": ["scene.html"], "removed": []}
}
```

- `kind` is `auto`, `manual` (someone ran `snap`, labelled or not), `baseline` or `recovered`.
- `name` keeps today's format, so existing commands and stored names keep working. Ordinals
  ("version 12") are display only, as `PRD.md` already requires.
- `history_id` separates a canvas from a later one created under the same ID.
- Title, description and icon are recorded for display and for #134. A revert restores files only,
  as today. Sharing and page data are never reverted.

### An audit event

```json
{
  "v": 1, "id": "01J...", "at": "...", "canvas": "scenes", "history_id": "...",
  "action": "file.edit", "route": "PATCH /files", "client": "scrim-mcp/0.40.0",
  "actor": {"account": "<IdP subject>", "email": "...", "via": "agent",
            "credential": "<public id>", "name": "<device or OAuth client name>"},
  "version": "20260102-150405.000000000",
  "files": {"modified": ["scene.html"]}
}
```

| Field | Rule |
|---|---|
| `actor.account` | The account subject is the author. The email is a label captured at the time |
| `actor.via` | `session`, `device`, `agent`, `admin`, `system` or `unknown` |
| `action` | `create`, `push`, `file.write`, `file.edit`, `copy`, `copy.source`, `snap`, `revert`, `revert.file`, `share.add`, `share.remove`, `transfer`, `migrate`, `version.delete`, `history.forget`, `delete`, `restore`, `recovered` |
| `client` | Sent by the CLI and MCP server. **Self-reported, so it is a hint**; `actor` and `route` are what the hub verified |
| Never recorded | File contents, edit strings, tokens, share-link secrets, IP addresses |

- A share-link change records the link's public ID. A long file list is cut at 100 paths with a
  count; the manifest has the rest.
- A delete removes the canvas's own log with the canvas. One line stays in the hub log: canvas ID,
  who, when. This is new: `PRD.md` §7.8 says there is no tombstone, so it needs an amendment.
- Entries are kept for 400 days. Thinning a version does not remove its entry.
- This is a separate store. The process log still never carries canvas IDs or paths.
- **It is not tamper-proof.** Anyone who can write the data directory can edit it.

### Who counts as the author

The account subject, which is what ownership already uses. The auth work that could have confused
this has landed: actor headers are refused on the admin token (#215), and the HMAC identity plane is
gone (#221). Every request now carries exactly one of a browser session, a device, a verified agent
connection or the bare admin credential, so nothing here has to wait for the rest of #219.

- #213 (client registration) may change what an OAuth client ID looks like. The log treats it as an
  opaque label.
- #249 (canvases shared through a group are invisible to devices) affects viewing only. History
  needs edit access.

## Recording a version

Each writing handler already holds the canvas's write lock. Under that lock:

1. If the files on disk don't match the newest manifest, first record a `recovered` version with
   actor `unknown`. This catches a crash between steps 2 and 3, and edits made directly on disk.
   A size, mtime and inode cache keeps it from hashing everything each time.
2. Make the change, exactly as today.
3. Write any new blobs, then the manifest (temp, fsync, rename), then the audit line.

- **A write that changes nothing records nothing.**
- **Failing to record never fails the write** (#108). The response says `version: null`, the hub
  logs an error and `status` shows it. The next write's step 1 picks the content up, but the
  author of the missed change is lost.
- `lockForWrite` can't do this itself: it doesn't know whether the change succeeded. Each handler
  makes an explicit call. A test fails if any caller of it, or of the `lockAuthorized` beneath it
  (which the two migrations use), neither records nor is on a short exempt list.
- A revert needs no separate `prerevert` snapshot on the hub, because the state before it is
  already a version. The local daemon keeps taking one.

### Grouping

Listing groups consecutive automatic versions with the same account, credential and route family
when each is within 5 minutes of the previous one. A group ends when someone else writes, or at a
push, copy, revert or manual version. Each group shows its last version, and the ones inside are
still viewable and revertable.

This replaces the debounced save in #108. Saving on a timer would drop intermediate states, lose a
pending save on a crash, and need rules for two people editing at once. With blobs, saving each
edit is cheap enough to avoid all three.

## Retention and disk cost

| Age of an automatic version | Kept |
|---|---|
| Up to 7 days | All |
| 7 to 90 days | The last one of each day |
| Over 90 days | None |

- Always kept: manual versions, every snapshot that exists before the upgrade, the newest version,
  and any version a share is pinned to (#134).
- **Size limit:** automatic history over 500 MiB for one canvas is thinned early, oldest first,
  down to the newest 10. Without it, one large file edited often could fill the volume.
- Below 10% free disk, the hub stops saving automatic versions and reports it, rather than letting
  history block real writes.
- Settings: `--history-keep-all`, `--history-keep-daily`, `--history-max-bytes`, and a per-canvas
  override that can also turn thinning off. The owner's explicit prune (#45) uses the same code.
- Thinning runs daily and at startup, under each canvas's lock, removing manifests before the
  blobs nothing references.

**Measured example.** A real animated canvas: 7 files, 50 KB, 21 KB gzipped. Hashing and
compressing all of it takes 2 ms. One edit to a 14.5 KB scene file stores about 6 KB of blob,
0.7 KB of manifest and 0.4 KB of log, or roughly 12 KB in 4 KiB disk blocks.

| Case | Full copies (today's format) | This design |
|---|---|---|
| One edit | ~68 KB | ~12 KB |
| 100 edits a day, first 7 days | ~48 MB | ~8.4 MB |
| Same, steady state with 83 daily versions | ~53 MB | ~9.4 MB |
| 500 edits a day, first 7 days | ~240 MB | ~42 MB |
| 2 MiB image, incompressible, changed 100 times a day | 1.4 GB in 7 days | Stopped at 500 MiB, about 250 versions |

These are estimates from file sizes, not a benchmark. Phase 2 adds the growth test that
`testing-strategy.md` asks for.

## S3 backup

### Why not S3 as the primary store

- **Locking.** The write lock lives in one process. A second hub would need compare-and-swap in
  S3, and some servers, Garage included, don't offer it. S3 would add risk without adding
  a second replica.
- **Atomic publish.** A push swaps one directory. S3 has no multi-object rename, so readers would
  need a pointer object, and a cache to avoid serving a mix.
- **Live reload** depends on local file events, which S3 doesn't produce.
- **Page data** relies on fsync and a local lock, with many small writes.
- **Availability.** Every page view would depend on the object store.

As a copy, none of these change. The price is a window of loss: normally about a minute.

### The interface

```go
// internal/backup
type Target interface {
    Put(ctx context.Context, key string, body io.ReadSeeker, size int64, sha256 string) error
    Get(ctx context.Context, key string) (io.ReadCloser, error)
    Head(ctx context.Context, key string) (Object, error)
    List(ctx context.Context, prefix, after string) ([]Object, error)
    Delete(ctx context.Context, key string) error
}
```

Two implementations: `internal/s3` and a plain directory. The directory one serves tests, and
anyone who wants a backup on a mounted disk.

`internal/s3` signs requests with SigV4 and supports custom endpoints and path-style addressing.
It needs no multipart upload, because no object exceeds a few MiB. The alternative, `minio-go`,
measured about 2.3 MB on a 16 MB binary and roughly 15 more modules, for five operations.

### Layout

```text
<prefix>/v1/<hub-id>/
  canvases/<history_id>/blobs/<sha256>.gz
  canvases/<history_id>/manifests/<name>.json
  canvases/<history_id>/audit/2026-01.jsonl
  canvases/<history_id>/state/<sha256>.json.gz    owner, sharing, page data
  hub/accounts/<sha256>.json.gz                   accounts, agent revocations
  hub/audit/2026-01.jsonl
  generations/<timestamp>.json                    what a restore reads
```

- **The current canvas needs no separate copy**: the newest manifest describes it.
- A **generation** lists every canvas, its newest version and the state objects that go with it. It
  is written last, so every generation points only at objects already uploaded.
- **Nothing relies on S3 to arbitrate.** Every hub data directory has its own random `hub-id`, and
  a restore creates a new one. An old and a restored hub therefore never overwrite each other. Two
  hubs started from a cloned volume would share an ID, which the docs must warn about.
- Everything private to a canvas sits under one prefix, so a purge is one prefix delete.

### Uploading

- One background worker uploads changed canvases about a minute after a change, in the order blobs,
  manifests, state, generation. Page-data-only changes wait up to 5 minutes.
- There is no durable queue. The worker compares local files with a record of what it uploaded, and
  once a day with a real listing, so a crash or an outage repairs itself.
- Failures retry with backoff, and never slow or fail a write.
- Generations are kept hourly for a day, then daily for 30 days. The sweep deletes objects that no
  local version, retained generation or recently deleted canvas needs. A version thinned locally
  can therefore stay in S3 for up to 30 more days.
- `status` shows, to the admin only, the last success, pending work and last error. A stale backup
  also logs an error every hour, with no IDs or keys in it, so ordinary log alerting can catch it.

### What is left out, and why

`sessions.json` and `tokens.json` stay out: after a full restore everyone signs in again and
re-links devices, and a device revoked since the backup can't come back.

`agent-connections.json` **goes in**. It holds revocations, and a missing file reads as "none
revoked", so leaving it out would quietly re-admit a revoked agent.

### Restoring

| Need | Command | Notes |
|---|---|---|
| One file or canvas, recent mistake | `scrim revert` | Local history; no S3 |
| A deleted canvas, within 30 days | `scrim hub backup restore-canvas <id> [--as <new-id>]` | Admin only. Refuses an ID in use. Shares are not restored |
| A lost hub | `scrim hub restore --dir <empty dir> [--generation <time>]` | Offline. Refuses a directory that isn't empty. Checks every hash |
| Is the backup good? | `scrim hub backup verify [--full]` | Checks that everything exists; `--full` downloads and hashes it |

A full restore also rolls back account and sharing changes made after the generation. The command
prints the generation's age and says to re-check disabled accounts and removed shares.
`--drop-links` restores without share links.

**Restore test.** CI builds a hub with several canvases, edits, shares and page data, backs it up
to a real S3 server, restores into an empty directory, and compares content, history, owners and
shares. It also damages one blob and expects the restore to fail by naming it. The Garage phase
repeats this once against the live bucket, then `verify --full` runs monthly.

## Garage

From Garage's S3 compatibility, known-issues and configuration docs, plus a probe of v2.1.0:

| Limit | Effect here |
|---|---|
| No conditional writes. v2.1.0 **accepts `If-Match` and `If-None-Match` on PUT and ignores them** | Never use S3 for locking. The layout avoids needing it |
| No object versioning | scrim keeps its own history |
| No object lock or retention | A holder of the key can delete the backup |
| No bucket policies; read, write and owner per key and bucket | One dedicated bucket and key, without owner. Write includes delete |
| Lifecycle supports only expiration and aborting multipart uploads | scrim does its own sweep |
| Path-style and SigV4 | Supported by the client. The region must match the server's |
| Server-side encryption only with a customer key | Backups are readable by anyone with the key or the disks |
| With replication factor 1, no redundancy | See below |

Everything the client needs is supported: PUT, GET, HEAD, DELETE and ListObjectsV2.

### What a copy on Garage protects against

This assumes Garage runs on the NAS that also holds the other backups, with one copy of the data.

| Event | Covered? |
|---|---|
| A bad edit or push | Yes, by local history |
| A canvas deleted by mistake | Yes, for 30 days |
| Losing the hub's volume, or the cluster | Yes, up to the last upload |
| Losing the NAS | **No.** The backup is gone; only the live hub remains |
| Losing the NAS and the cluster together: fire, theft, power surge | **No.** Everything is gone |
| A stolen S3 key, or ransomware that reaches the hub | **No.** The key can delete everything |

**It is not an off-site backup.** If the hub's volume already has block-level backups on the same
NAS, this adds a much shorter loss window, single-canvas restore and independence from the storage
system. It does not add a second location. An off-site target would need encryption before upload,
and is better solved for all of Garage than for scrim alone.

## Security of the history

- **Reading history needs edit access.** Listing versions, opening one, diffs and the audit log all
  use `CanWrite`, which today means the owner or the admin credential. Viewers, including
  share-link visitors, stop seeing the version list. This changes #127's "exactly as private as the
  canvas", because old versions can hold what was removed before sharing. It also takes the
  shell's version list away from viewers.
- **MCP:** the same hub check applies whatever the OAuth scope says.
- **Old versions are untrusted HTML**, shown only in the sandboxed frame. The frame token is bound
  to one canvas and one version and re-checked on every request, responses are `no-store`, and old
  pages get no page-data bridge, so they can't change live data.
- **Removing something for good:** `scrim history forget <id> --file <path>` removes a file from
  every old version; `--version <name>` removes one version. Both also delete the S3 objects right
  away and report if S3 couldn't be reached. The file's name stays in the audit log. Neither
  touches the live file.
- **Deleting a canvas** removes its files, history, log, sharing and page data locally at once. S3
  keeps its prefix for 30 days, or not at all with `scrim rm --purge`. Block-level volume backups
  are outside scrim's control and keep it for their own retention.
- **Transfers keep history**, as today, so a new owner can read the old owner's versions. The
  command will say so and offer `--drop-history`.
- **A copy starts a new history.** It doesn't bring the source's versions, and names the source only
  to someone who can view it.
- **S3 credentials** come from files or environment, never flags, and are never logged. Plain HTTP
  endpoints are refused unless explicitly allowed.

## Interface changes

### Machine API (hub only)

Existing `/snapshots` routes stay, and the new ones extend them.

| Route | Purpose |
|---|---|
| `GET /snapshots?file=&before=&limit=&group=` | List with author, route and changed files. Now needs edit access |
| `GET /snapshots/{name}` | The manifest |
| `GET /snapshots/{name}/files/{path}` | One file as of a version |
| `GET /snapshots/{name}/diff/{other or "current"}` | Changed files, with a text diff up to a size limit |
| `POST /snapshots/{name}/revert` `{"file": "scene.html"}` | Whole canvas, or one file |
| `DELETE /snapshots/{name}`, `POST /history/forget` | Remove for good |
| `GET /audit?since=&actor=&action=` | The canvas's audit log |
| `GET /api/audit`, `GET /api/backup`, `POST /api/backup/restore` | Bare admin credential only |

Write responses gain `version`.

**Reverting one file** writes the old content as a new version and leaves every other file alone.
If the file didn't exist in that version, it refuses instead of deleting it. If other files changed
since, the response lists them, because a scene may depend on a shared script.

### CLI, MCP and web

| CLI | |
|---|---|
| `scrim snaps <id> [--file F] [--all]` | Grouped list with authors; `--all` expands groups |
| `scrim diff <id> <version> [<version>]` | Compare; defaults to current |
| `scrim revert <id> [<version>] [--file F]` | Adds one-file revert |
| `scrim history <id> [--since T] [--json]` | Audit log |
| `scrim history forget`, `scrim snaps prune` | Remove for good, #45 |
| `scrim hub backup status\|verify\|restore-canvas`, `scrim hub restore` | Operator commands |

`snaps`, `revert`, `diff` and `prune` also work on a local daemon's manual versions. To reach a hub
they take `--hub`, using the stored `scrim login`.

| MCP | |
|---|---|
| `snaps` | Adds author, route, changed files and a `file` filter |
| `read_file` | Adds `version` |
| `revert` | Adds `file` |
| `diff_versions`, `canvas_history` | New, read-only |

Removing history for good is deliberately not an MCP tool.

**Web:** the shell's version list becomes usable for editors. It shows grouped rows with the
author, time and changed files, opens a version read-only under a clear banner, and offers a
changed-files view and a revert for the canvas or one file.

## Migration

- **Existing canvases:** at the first hub start, each gets a `baseline` version with actor
  `system`. It is idempotent, runs in the background, and a write to a canvas not yet reached makes
  its baseline first.
- **Existing snapshots** stay where they are and stay listable and revertable. They count as
  manual, so thinning never touches them. When backup is on, the hub converts each to the new
  format, verifies every hash, and only then removes the old directory.
- **Audit:** starts at the upgrade. Earlier authors are unknown, and nothing is guessed.
- **Downgrade** isn't supported once new versions exist, as `stability.md` already says. An older
  binary still serves the canvases, but doesn't see the new versions.

`PRD.md` changes, each made by the phase that needs it: §7.8 (retention by default, the delete
line in the hub log, the 30-day backup copy, "the hub is not a backup"), §7's history wording
(edit access), §11 status, §12 risks and scale, and new entries in §13.

## Tests

| Area | What proves it |
|---|---|
| Blob store | Round trip, shared blobs, damaged blob detected, unsafe manifest paths refused, thinning racing a write |
| Recording | Every write route makes exactly one version and one event with the right actor; every `lockForWrite` caller is covered |
| Failure | Disk full, or a crash injected between each step: the write survives and the next start repairs history |
| Growth | 500 one-file edits stay under a fixed size |
| Access | Table of owner, viewer, link visitor, signed-out, device, agent and admin against every history route |
| Isolation | An old version can't reach page data, the hub's origin or another version |
| S3 client | AWS's published SigV4 vectors, odd key characters, retries, timeouts |
| S3 server | CI runs a pinned Garage container; a fake covers outages and partial uploads |
| Backup order | Stop the worker after every single request; each generation present must still restore |
| Local daemon | `hub_test.go` extended: no history, audit or backup routes or files |

## Phases

One PR each. Each leaves the hub working and useful if the work stops there.

| # | PR | Depends on |
|---|---|---|
| 1 | **Blob store and manifests** behind `snap`, `snaps` and `revert`; old snapshots still work (#107) | |
| 2 | **A version per write**, with author and route, baselines, thinning, size limit, grouping; listing moves to edit access (#108, #45) | 1 |
| 3 | **Audit log**, including sharing, transfer and delete; `scrim history`; MCP `canvas_history` | 2 |
| 4 | **Compare and one-file revert** in the API, CLI and MCP; `forget` and prune | 2 |
| 5 | **History in the web UI** (#127) | 4 |
| 6 | **Backup engine and directory target**, `verify`, `restore`, `restore-canvas`, the restore test | 3 |
| 7 | **S3 client and target**, tested against Garage in CI | 6 |
| 8 | **Helm chart**: endpoint, bucket, region, prefix, existing secret; a restore Job example; docs | 7 |
| 9 | **Connect Garage** (deployment config, not this repo) | 8 |

Phases 2 and 7 carry the most risk: 2 touches every write path, and 7 is new signing code. Phases 1
to 5 deliver versioning and tracking on their own. 6 to 9 can wait.

### Phase 9: connect Garage

Every step changes live systems, so it needs its own approval.

1. Create a dedicated bucket with a size quota (5 GiB is ample) and a dedicated key with read and
   write, not owner.
2. Store the key in the secrets manager and sync it into the hub's namespace. Do this **before**
   the config that references it, or the hub won't start.
3. Set the chart's backup values. The chart's network policy limits only ingress, so the hub can
   already reach Garage. If egress rules are added later, allow DNS, the identity provider and
   Garage. When Garage is behind an ingress controller, the rule must match the controller's pods,
   because policy applies after the service address is translated.
4. Watch the first upload finish, then run `verify --full`.
5. **Restore test:** restore into a scratch volume, start a throwaway hub on it with no public
   route, and compare with the live hub. Delete the scratch volume.
6. Alert when no backup has succeeded for 2 hours, and test that the alert fires.
7. Write down the restore steps and the "not off-site" limits where operators look.

To undo it, remove the backup values. The hub returns to local-only with no data change.

### The display canvas

A canvas that drives a wall or desk display, edited many times in a few minutes, is the case this
plan is sized for. Once it is on the hub it needs no phase of its own:

- After phase 2, every publish is a version. A `scrim push` of the whole canvas stores only the
  files that changed.
- After phase 4, one scene can be reverted without touching the others.
- A display opening a view-only share link keeps working, and can't list or read old versions.
- Values that steer the display through page data aren't versioned, so a revert never changes which
  scene is showing.
- `push` replaces the whole canvas, so publishing from a stale copy still removes someone else's
  newer file. Versions make that recoverable; #109 is what would prevent it.

## Rejected

- **Git, or a CRDT:** settled in #106.
- **S3 as the primary store:** [above](#why-not-s3-as-the-primary-store).
- **Saving on a timer** (#108's debounce): loses intermediate edits; [grouping](#grouping) solves
  the clutter.
- **SQLite for the log and manifests:** a large dependency for data that is read one canvas at a
  time.
- **Only volume backups:** no authors, no per-file history, and restoring one canvas means
  attaching a whole volume.
- **`minio-go`:** sound, but heavy for five operations. It remains the fallback if the in-house
  client proves troublesome.
