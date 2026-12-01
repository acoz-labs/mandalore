# Plan: Mandalore 3.0 build 1 — SQLite storage, migration and backup

## Issue

Refs #283 (https://github.com/acoz-labs/mandalore/issues/283). Outcome: each
signet lives in one SQLite database, `signet.db`, and the server's own state
in `server.db`, as `docs/design/3.0/` specifies; a synthetic 2.x signet
migrates and verifies; an encrypted backup restores in the drill; an export
imports into an empty signet; and all 22 2.x MCP tools keep working on the
new store with 2.x keyword ranking. Nothing is tagged, released or deployed.

The contract is the issue plus the design note on `main`
(`docs/design/3.0/`, mainly areas 1, 3, 4, 9 and 10). Where they differ the
note wins. Every deviation below is written into the PR that makes it and
into the note; open questions the build settles are recorded back in the
note (acceptance item 5).

The issue is XL, so it ships as **eight PRs**, each `Refs #283`, each
reviewable alone. After every merge `main` builds, `bin/ci` passes, and the
22 2.x tools keep working: until PR 5 the server keeps serving 2.x Git
signets and the new code is reachable only through new CLI commands and
tests; from PR 5 on the server serves SQLite. This PR (PR 1) carries the
plan; later PRs update this file when course changes.

| PR | Contains | Proves |
| --- | --- | --- |
| 1 | This plan; the `signet.db` and `server.db` schemas; opening, settings and schema upgrades; provenance rows; blobs and the blob sweep | Schema rules (history triggers, strict types, foreign keys, refusing a newer schema); part of the "blobs" scope |
| 2 | The engine's records, revisions, visibility, moves, labels, journal, sources, devices, foundling registrations and request keys on SQLite, behind the existing engine; `mandalore signet create` and `signet check` | The 2.x rules and keyword ranking give identical results on both stores (differential tests) |
| 3 | `migrate from-2x` and `migrate verify`, including `server.db` from 2.x server state | Acceptance 1 |
| 4 | Encrypted backup (WAL segments and daily snapshots, age encryption, directory destination, retention), `backup restore` and the restore drill | Acceptance 3 |
| 5 | The server serves `signet.db` and `server.db`; OAuth, installations and client devices on `server.db`; receipts report backup state; every 2.x tool test runs on SQLite | Acceptance 2 |
| 6 | The upkeep scheduler and the `health` table | Upkeep scope (`10-upkeep.md`) |
| 7 | `signet export` and `signet import` | Acceptance 4 |
| 8 | S3-compatible and SFTP backup destinations; the note's open questions this build settled | Destinations scope; acceptance 5 closes |

Acceptance 6 (merged after review, no tag, release or deploy) holds for every
PR. The lead cuts the `2.x` branch from v2.5.1 before PR 1 merges; this plan
doesn't.

## Files that change

### PR 1: foundation

- **New package `internal/signetdb`**: the `signet.db` DDL exactly as
  `01-data-model.md` gives it, every table including those later issues
  fill (attachments, to-dos, pucks, chain codes, adoption, droid jobs,
  proposals, search), because the note binds their types, keys and
  constraints now and the migration mapping needs the adoption tables.
  `search_fts` is created too (FTS5 is in the driver); issue 2 fills it.
  Also: `Open` (WAL, `synchronous=FULL`, `foreign_keys=ON`,
  `busy_timeout`, one writer connection taking `BEGIN IMMEDIATE`, a reader
  pool), `Create`, `PRAGMA user_version` with a forward-only upgrade that
  first takes a `VACUUM INTO` snapshot beside the database and refuses a
  newer version; a trigger on each history table that raises on `UPDATE`
  and `DELETE`; IDs (`<prefix>-<lowercase ULID>`, checked against 2.x's
  pattern) and the `item_ids` table; a `Write` helper that inserts the
  `writes` row first in every write transaction; blobs (`PutBlob` with the
  25 MiB default and 100 MiB ceiling, `Blob` reading "content removed" for a
  swept hash, and `SweepBlobs`, the only `DELETE` on `blobs`, removing blobs
  not live for 30 days).
- **Blob liveness.** The note defines a live blob through attachment
  versions, chain codes and board files. Those tables exist now and are
  empty until issues 3 and 4, so the sweep's liveness query covers all
  three from the start. "Not live for 30 days" needs to know when a blob
  stopped being live; the note has no column for that. Plan: a derived
  table `blob_unreferenced (sha256, since)` that the sweep maintains (set
  when it first finds a blob dead, cleared when live again); deleting it
  only delays sweeps. This is a deviation (a new derived table) written
  into the note.
- **New package `internal/serverdb`**: the `server.db` DDL from
  `04-server-state.md`, with the same open and upgrade rules. No secrets at
  rest: tokens, session cookies, enrollment links and ingest tokens are
  stored as SHA-256 hashes only, enforced by the store's API (it accepts
  hashes, never raw values).
- **Dependency**: `modernc.org/sqlite` (BSD-3-Clause, pure Go). Builds stay
  `CGO_ENABLED=0` on all four targets (`bin/ci`,
  `internal/distribution/build.go`, the server Dockerfile), which rules out
  cgo drivers. It includes FTS5 and the online backup API, and Litestream
  0.5 uses the same driver.
- **Docs**: the note's data-model area gets a "Build decisions" list (the
  driver, `blob_unreferenced`); `docs/architecture.md` gains a 3.0 storage
  section marked "in progress on `main`, not released".

### PR 2: engine on SQLite

The 2.x engine (`internal/memory`) keeps its rules as pure functions over
slices (`validateRevisionGraph`, `ResolveVisibility`, `ResolvePlacements`,
`EffectiveHeads`, label heads, `rank`/`bm25`/`recallHeads`), but every load
and publish is a method on the concrete `Store` with hard-coded paths. PR 2
puts a small storage seam under `Store`:

- **`internal/memory/backend.go` (new)**: an unexported `backend` interface
  with the loaders the rules need (revisions, sources, devices, visibility
  events, moves, labels, journal entries, foundling registrations, signet
  metadata), one publish method per object, request-key lookup and store,
  and `write(fn)` that runs `fn` as one atomic unit: the file backend takes
  the existing `flock`; the SQLite backend takes `BEGIN IMMEDIATE` and
  commits once.
- **`internal/memory/file_backend.go` (new)**: today's file code, moved, not
  changed. The file backend stays the 2.x reader (migration, canon
  foundling snapshots, the 2.x checkout CLI commands).
- **`internal/memory/sqlite_backend.go` (new)**: the same loaders and
  publishers over `signetdb`. Every publish in one operation shares the
  operation's transaction and its one `writes` row (device, actor, harness,
  model, agent session, `via`). `record_state` is updated in the same
  transaction; stale heads are checked inside it, so the existing
  `ErrStaleHeads`/`memory.stale_heads` refusals hold under the single
  writer. Write intents become rows in `requests`, keyed by
  `sha256(client, installation, request_id)` as the note says, with the
  digest and the original receipt.
- **Callers inside `internal/memory`** (`store.go`, `memory.go`,
  `journal.go`, `scope_labels.go`, `visibility_*.go`, `moves.go`,
  `sourced.go`, `idempotency.go`, `foundlings.go`, `cache.go`,
  `service.go`): replace direct file calls with backend calls. Rules and
  ranking are untouched, so 2.x keyword ranking is the same code on both
  stores.
- **`Service.Root()`** is used outside `memory` as a directory (foundling
  caches under `.mandalore/`). PR 2 adds `Service.CacheDir()`; for a SQLite
  signet it is a directory beside `signet.db` that the server's state
  directory owns, never inside the database. Canon snapshot checkouts stay
  2.x file signets opened read-only.
- **`mandalore signet create --to DIR`** and **`mandalore signet check
  DIR`** (rebuild `record_state` and `item_ids` from history and compare;
  `PRAGMA integrity_check` and `foreign_key_check`), in `cmd/mandalore`.
- **Tests**: `internal/memory` gains a backend matrix: the existing engine
  tests that don't inspect files run on both backends. A differential test
  runs one scripted sequence (saves, corrections, conflicts from two
  "clones" injected as rows, withdraw and restore, moves and move
  conflicts, labels, scoped and unscoped journal, foundling registrations
  and promotions, idempotent retries) on both and compares every read
  (recall, prime, scopes, history pages, visibility history, journal
  pages, context selection) after normalising generated IDs and times.

### PR 3: migration

- **New package `internal/migrate2x`** (`migrate` is taken by 1.x→2.0
  code): `from-2x` and `verify` as `09-migration.md` specifies.
  - Preflight, read-only: 2.x writer lock free (non-blocking `flock`
    probe, released at once); clean worktree on `main`; format 2 (format 1
    refused); no pending intents; backup state pushed; `git ls-remote` equals
    `HEAD`, or `--no-remote-check REASON` recorded in the receipt; the 2.x
    reader validates the signet.
  - Pin: read every file from the `HEAD` tree with `git ls-tree -r -z` and
    `git cat-file --batch`, never the worktree, into memory (2.x signets
    are small; a cap refuses an implausibly large tree) and open it with
    the 2.x reader over an in-memory file system. If the 2.x reader can't
    take an `fs.FS` cleanly, the tree is extracted into a fresh temporary
    directory instead; either way nothing is written in 2.x.
  - Archive into `import_files`; map in one transaction as the note's
    mapping table says; derive `record_state` and `item_ids` (embedding
    queue entries wait for issue 2, which owns the embedder: deviation).
  - Server state: `oauth.json` read with 2.x's own state reader (so 2.0.2's
    in-memory conversion applies), each signet's `devices.json` key for key,
    into `server.db`; the first migrated signet creates `server.db`, later
    ones add to it.
  - Verify: counts per object type, every record's state and every
    bounty's names against the 2.x reader, a 200 + 200 content sample
    rebuilt as 2.x JSON and compared field by field (lists as sets,
    timestamps as instants), search parity using 2.x keyword recall in the
    record's scope (FTS5 search arrives in issue 2). The receipt goes into
    `migrations`; a failure sets `failed`.
- **`cmd/mandalore`**: `migrate from-2x --config FILE --slug SLUG --to DIR
  [--no-remote-check REASON]` and `migrate verify DIR`. In 2.x, unknown
  subcommands under `migration` return `input.invalid`; the new `migrate`
  group follows the same rule.
- **`internal/testfixture`**: a synthetic 2.x signet builder that covers
  every mapped object, including content, visibility and move conflicts
  from two clones, schema-1 and schema-2 revisions, both journal kinds,
  canon and legacy (Git and local) registrations with several heads, a
  2.0 cutover receipt and a synthetic `oauth.json` with passkeys,
  installations, grants and tokens.

### PR 4: encrypted backup and restore

- **Build or embed** (the note's open question): write the needed subset,
  not embed Litestream. Litestream 0.5 (checked at v0.5.18) has no
  client-side encryption, reads its LTX files with ranged reads that
  whole-object encryption breaks, and its module brings about a hundred
  further packages (cloud SDKs among them). The PR writes the full
  comparison into `03-history-and-portability.md`.
- **New package `internal/backup`**:
  - Snapshot: the online backup API into a temporary file, encrypted with
    `filippo.io/age` (BSD-3-Clause) to the configured X25519 recipients,
    shipped as `<stream>/snapshots/<seq>.age`.
  - Segments: the server holds a read transaction that pins the WAL so no
    checkpoint can pass unshipped frames; after each commit it reads the
    new committed frames (WAL header and frame checksums verified), ships
    them as `<stream>/segments/<seq>.age`, then checkpoints itself
    (`wal_autocheckpoint=0` on its connections). Object names carry only a
    stream ID and sequence numbers.
  - Restore: newest snapshot at or before the target, then segments in
    order up to `--at`, into a fresh directory; `integrity_check` before
    returning.
  - Drill: restore the latest backup of each stream into a temporary
    directory, check integrity, compare row counts per table and the
    newest write ID with the live database, record result and timings,
    delete the copy.
  - Retention: 30 daily snapshots and the segments since the oldest kept
    one (operator config).
  - `backup_state` in `server.db` per stream and destination;
    `shipped|pending|failing`.
  - Destination interface with the **directory** destination here.
- **Config**: backup destinations, recipients and the server identity's
  environment variable name in server config. The identity itself and any
  destination credentials come only from the environment (`batvault exec`
  in the owner's deployment); docs name the variables, never values.
- **`cmd/mandalore`**: `backup restore --to DIR [--at TIME]` and `backup
  drill`.

### PR 5: the server on SQLite

- **`internal/server`**: `openSignet` opens `signet.db` through the
  SQLite backend; the Git synchronizer, debounce-and-push loop, remote
  checks, `backup.json` and `writesPaused` give way to the backup stream
  from PR 4. `devices.json` becomes `client_devices`; `oauth.json` and its
  lock become `server.db` (`oauth_store.go` and admin commands), and owner
  sessions persist there. The server refuses a signet whose latest
  migration isn't `verified`. Receipts keep their fields: `durable: true`
  after commit, `backup` now `shipped|pending|failing` (2.x said
  `pushed|pending|failed`; the note's mapping). `server status` reports
  the backup stream instead of Git.
- **Config**: a signet names its `signet.db` path; `remote` goes. Old 2.x
  config is refused with a message pointing at `migrate from-2x`.
- **Commands**: `server migrate init` and `verify` set up a Git-backed 2.x
  server and `server reconcile` fixes a diverged checkout; with no checkout
  they have nothing to do on 3.0, so they are removed from `main` and stay
  on the `2.x` branch. The local 2.x checkout commands (`init`, `sync`,
  the menu, export preview, retention, format upgrade, 1.x cutover) still
  act only on 2.x checkouts and stay as they are; their removal belongs to
  the 3.0.0 release PR, not this build. `mandalore call` works on either
  store by path.
- **Tests**: `testfixture.NewServerSignet` creates a migrated or newly
  created `signet.db` instead of a Git checkout, so every existing server
  tool test (about 77 call sites) runs on SQLite unchanged in what it
  asserts. The few tests that read signet files directly
  (`writeConcurrentMove`, `signetFiles`, `journalAuthor`, `grepRepo`,
  `writeNoMoveFixture`) read rows instead; each such change is listed in
  the PR with why it keeps the assertion. The no-move goldens
  (`internal/server/testdata/nomove-golden/`) are compared, never
  regenerated: the 2.2.0 compat fixture is migrated to SQLite and its
  recall, context, prime and scopes output must match byte for byte. The
  `memory_context` latency asserts in `bin/ci` stay as they are.
- The plugin (`plugins/claude/`) and `.claude-plugin/marketplace.json` are
  not touched by this or any PR in the build.

### PR 6: upkeep and health

- **New package `internal/upkeep`**: a scheduler driven by `jobs_schedule`
  in `server.db`; a task that overlaps itself is skipped; heavy tasks
  (snapshot, drill, integrity check) run one at a time and yield while
  tool calls wait. Tasks in this build: backup snapshot (daily), restore
  drill (weekly), database checks (weekly), blob sweep (weekly), request
  keys (daily, 30 days), OAuth sweep (hourly), observations prune (daily;
  the table is empty until issue 2), disk space (hourly). Embedding,
  embedder supervision, FTS upkeep, adoption syncs and droid jobs belong
  to issues 2 and 5.
- **`health`**: one row per check, thresholds from operator config with
  the note's defaults, messages that never contain signet content.
  Surfaced through `server status` and loopback-only `/healthz`.
  Surfacing in `signet_status` and `memory_context` comes with those
  tools in issue 2 (deviation: `memory_context` output must stay 2.x's
  here).

### PR 7: export and import

- **New package `internal/portable`**: `signet export --out FILE`
  (`.tar.zst`; `manifest.json` with format version, signet ID and name,
  source schema version, per-file SHA-256 and row counts; one JSON Lines
  file per history table; adopted items and sources without credentials
  or local paths; `blobs/<sha256>`), and `signet import FILE --into DIR`
  (new, empty signet only; every hash and count checked; derived tables
  rebuilt). The archive format is documented in
  `docs/signet-export-format.md`, versioned apart from the schema.
  `import_files` (verbatim 2.x files) is a history table and is exported.
- **Dependency** for zstd: `github.com/klauspost/compress` (BSD-3-Clause
  and Apache-2.0 parts), unless the review prefers the standard library's
  gzip, which the note would then record.

### PR 8: remote destinations and the note

- S3-compatible destination with request signing written here (no cloud
  SDK) and an SFTP destination (`golang.org/x/crypto/ssh` and
  `github.com/pkg/sftp`). Tests use in-process fakes. Credentials come only
  from the environment.
- The note: every open question this build settled, recorded in its area
  (build or embed, point-in-time granularity measured, blob growth measure
  from the drill's timings, slugs sharing installations).

### Every PR

`docs/design/3.0/` for deviations and settled questions; `NOTICE` for each
new dependency's licence; `docs/development.md` and `docs/repository.md`
for new commands and lessons. No `VERSION` or `plugin.json` change: a bump
means an artifact release, and 3.0.0 releases once after issue 5. Release
notes are written for 3.0.0 then.

## Order of work

1. PR 1 (this one): plan commit alone, draft PR, plan review. Then the
   schemas, open and upgrade, provenance and blobs, with tests.
2. PR 2: backend seam with the file backend first (no behaviour change,
   existing tests pass untouched), then the SQLite backend and the
   differential tests.
3. PR 3: fixture builder first, then preflight, pin, map, verify, server
   state; failure injection last.
4. PR 4: snapshot and restore first, then segments, then the drill and
   retention.
5. PR 5: server switch, after PRs 2–4 are on `main`.
6. PR 6, PR 7 and PR 8 in that order; 7 doesn't depend on 6 and may go
   first if review capacity suits.

Each PR branches from current `main`, has its own code review (budget 3),
and `main` is merged in rather than rebased.

## Risks

- **Silent data loss in migration.** Contained by archiving every file
  verbatim, checking every record's state and every bounty's names (not a
  sample), the field-by-field sample, and refusing to serve an unverified
  migration. The 2.x source is hashed (worktree, `.git` and state
  directory) before and after in tests and must be byte-identical.
- **Porting the graph rules wrong.** Contained by keeping one copy of the
  rules and ranking, and by the differential tests in PR 2.
- **Backup that looks fine but can't restore.** WAL shipping has sharp
  edges: a checkpoint racing the shipper, WAL restarts with new salts,
  frames of an uncommitted transaction, the admin CLI writing in parallel.
  Contained by the pinning read transaction, shipping only up to commit
  frames, checksum checks, and tests that write while shipping, kill the
  shipper mid-segment, restart the WAL, then restore to several points and
  compare every table. The drill runs in CI.
- **Secrets at rest or in backups.** Backup identity and credentials only
  from the environment; tokens hashed; destinations see only ciphertext
  and numbered names; export leaves out `server.db`. Tests scan the
  databases, segments and archives for planted token values.
- **Privacy in a public repository.** Synthetic fixtures only; health
  messages and receipts carry no content or local paths.
- **Live 2.x installs.** The plugin and marketplace on `main` are not
  touched (#229); a CI-side `git diff` check over `plugins/` and
  `.claude-plugin/` goes in each PR's validation. No live signet, server or
  backup destination is touched.
- **Performance.** Pure-Go SQLite is slower than cgo SQLite. The
  `memory_context` warm-path p95 (300 ms) on 1,000 records stays asserted
  in `bin/ci` from PR 5; reads keep the in-memory graph cache keyed on the
  database's `data_version`, so warm reads don't reload.
- **Size.** Eight PRs over weeks. Each is mergeable alone; if the build
  must stop, `main` is consistent at any merge point because the server
  switch (PR 5) only lands with migration and backup already merged.

## Proof

- **PR 1**: unit tests for every history trigger (update and delete
  refused), strict types, foreign keys, newer-schema refusal, upgrade with
  snapshot, ID shapes, and the blob sweep (live through each referencing
  table, dead under 30 days kept, dead over 30 days deleted, "content
  removed" read).
- **PR 2**: the backend matrix and differential tests; stale-head refusals
  for remember, withdraw, restore, move and name scope on SQLite; a forced
  failure mid-operation leaves no row and no `writes` row.
- **PR 3 (acceptance 1)**: migrate a copy of the synthetic 2.x signet and
  verify; source byte-identical after; preflight refusals (format 1, dirty
  worktree, pending intent, remote ahead, lock held); late failure
  injected after mapping leaves the migration `failed` and the server
  refuses it; `migrate verify` detects a row altered after the fact;
  `bin/check-old-reader` still passes (the 2.x reader code moved).
- **PR 4 (acceptance 3)**: encrypted backup to a directory, the drill
  restores and compares, in `go test` under `bin/ci`; point-in-time
  restore; wrong identity refused; destination holds no plaintext (scan).
- **PR 5 (acceptance 2)**: every existing 2.x tool test passes with
  SQLite fixtures; the no-move goldens match; latency asserts pass.
- **PR 6**: scheduler tests with an injected clock (no sleeps); each
  threshold's warn and fail; overlap skipped.
- **PR 7 (acceptance 4)**: export, import into an empty signet, equal
  counts per table and equal content; import into a non-empty signet
  refused; tampered archive refused.
- **PR 8**: fake S3 and SFTP round trips through the drill.
- **Every PR**: `bin/ci` with `CLAUDE_CONFIG_DIR` unset, `bin/sdlc check`,
  `govulncheck`, `GOFLAGS=-count=1` on receipt commands, and the
  `REVIEW.md` passes including the risky-change security pass (storage
  replacement, data migration, backup and restore).
- **Independent verifier** on the real artifact: build the binary, create
  a synthetic 2.x signet, run `migrate from-2x` and `verify`, serve it,
  call all 22 tools, run a backup and `backup restore`, export and import.

## Rollback

Nothing is released, so rollback is a revert on `main`. Each PR is
revertable alone in reverse order; reverting PR 5 returns the server to Git
signets with no data step, because no live data ever moves in this build.
The migration never writes 2.x, so a 2.x signet stays usable by 2.x
throughout. Live 2.x fixes ship from the `2.x` branch. The one step that
makes undoing harder comes later: the 3.0.0 cutover, which this build
doesn't run.
