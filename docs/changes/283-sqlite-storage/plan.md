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
| 5 | The server serves `signet.db` and `server.db`; OAuth, installations and client devices on `server.db`; receipts report backup state; every 2.x tool test runs on SQLite. Its gate (software-repo-template#45) is met: #287 merged the maintenance-branch release path | Acceptance 2 |
| 6 | The upkeep scheduler and the `health` table | Upkeep scope (`10-upkeep.md`) |
| 7 | `signet export` and `signet import` | Acceptance 4 |
| 8 | S3-compatible and SFTP backup destinations; the note's open questions this build settled | Destinations scope; acceptance 5 closes |

Acceptance 6 (merged after review, no tag, release or deploy) holds for every
PR.

Deviations from the note, each written into the note by the PR that makes
it:

- **A derived `blob_unreferenced` table** (PR 1), so the blob sweep can
  tell how long a blob has been unused.
- **A `state_imports` table in `server.db`** (PR 3), recording which
  `oauth.json` was imported. 2.x rewrites `oauth.json` while it runs, so
  all slugs must migrate within one 2.x server stop; the note says so.
- **Search rows and the embedding queue move to issue 2** (PR 3). Issue 2
  backfills them for migrated signets.
- **Health shows only in `server status` and `/healthz`** (PR 6).
  `signet_status` and `memory_context` surface it from issue 2.
- **`server migrate init`, `server migrate verify` and `server reconcile`
  are removed from `main`** (PR 5). Removing the local 2.x checkout
  commands waits for the 3.0.0 release PR.
- **Exports leave out `import_files`' `state_dir/…` rows** (PR 7).
- **A signed, hash-chained object format for backups** (PR 4). This
  extends the note's encryption so that restore also checks integrity. The lead cuts the `2.x` branch from v2.5.1 before PR 1 merges; this plan
doesn't.

## Deviations from the note, as built (PRs 1–8)

Every place the build departs from the note, or decides what the note left
open, with the PR that made it. Each is also in the note: in its area's
build decisions, or marked inline where the Decision text said otherwise.

- **PR 1 (storage foundation)**
  - A derived `blob_unreferenced` table records since when a blob is
    unused; triggers clear the mark on reuse, and a swept blob keeps its
    mark (the plan's PR 1 text had the sweep clear it).
  - Insert key guards (`<table>_no_replace`) and `recursive_triggers`, so
    no stored row is ever replaced; `application_id` marks each kind of
    database.
  - Append-only exceptions: `probe_questions` may set `retired_write`
    once; `requests` may be deleted (pruned) but never updated.
  - `adoption_runs` is a state table, not history.
  - New signet IDs are `signet-<ULID>`; migrated signets keep their 2.x
    ID.
  - `server.db`'s hash columns carry a `CHECK` for 64 hex digits.
  - The SQLite driver is `modernc.org/sqlite` (no cgo).
- **PR 2 (engine on SQLite)**
  - New writes by the 2.x tools keep 2.x ID shapes and record the
    transport session until issue 2 replaces the tools.
  - Times are stored in UTC and a non-exact time is refused; ID lists read
    back sorted.
  - `record_state.visibility` is `withdrawn` for every state 2.x withholds
    but a visibility conflict.
  - A second writer waits for the write lock (5 s for the admin CLI, 1 s
    for the server's tool writes, from PR 5) and then gets `store.busy`;
    2.x refused at once.
  - Machine-local state lives in `signet.db.local` beside the database.
- **PR 3 (migration)**
  - A `state_imports` table in `server.db` records the imported
    `oauth.json`; all slugs migrate within one 2.x server stop.
  - Search rows and the embedding queue move to issue 2, which backfills
    them for migrated signets.
  - Foundling local paths and credentials get their 3.0 configuration in
    issue 5, not at migration.
  - Server state is written after `signet.db` verifies, and the migration
    is marked verified only after that (the note's step 7 before step 8).
  - Search parity means a record is found on both stores or on neither,
    with 2.x recall.
  - Preflight also refuses while 2.x's OAuth lock is held or anything
    answers on its `listen` address.
  - Verification compares every source, device, label, visibility event,
    move and registration field by field, besides the counts and sample.
  - Empty model and session strings stay `''`.
  - `signet_meta.origin`, migration IDs prefixed `mig`, and the creating
    write makes the signet-wide scope.
  - Layout: `DIR/signets/<slug>/signet.db` and `DIR/server.db`.
- **PR 4 (encrypted backup)**
  - Written here rather than embedding Litestream (the open question).
  - A signed, hash-chained object format extends the note's encryption so
    restore also checks integrity; names carry a generation ID.
  - A snapshot is the database file copied under the write lock (about
    5.5 ms per MiB of lock); streaming it out of the lock waits for issue
    3.
  - Segments are sealed under the lock; a pin and a file stamp guard
    continuity.
  - The spool is synced before any checkpoint; its cap excludes the
    current snapshot; a new or dropped-backlog destination starts at a
    generation's snapshot; a missing destination root is refused.
  - Retention keeps 30 whole generations, not 30 daily snapshots.
  - The drill compares every history row's content and the rebuilt
    derived tables, not counts and the newest write.
  - Restore takes the newest generation whose snapshot verifies and
    reports skipped ones; `--at` stops at the last object sealed by then.
  - The server's identity must be a recipient; health warns while no
    offline recipient can decrypt (the setup step waits for 3.0 setup).
  - Restore and drill take `--config FILE --stream NAME` (the server
    configuration from PR 5).
- **PR 5 (server on SQLite)**
  - `server migrate init`, `server migrate verify` and `server reconcile`
    are removed from `main` (they stay on `2.x`); removing the local 2.x
    checkout commands waits for the 3.0.0 release PR.
  - Receipts say `backup: "off"` with no backup configured.
  - Backup bookkeeping, and from PR 6 the schedule and health, live in
    `upkeep.db` beside `server.db`, not backed up.
  - A stream that can't seal is `failing`.
  - `server.db` schema step 4, `oauth_meta`, counts OAuth saves.
  - Owner sessions persist, with a CSRF token derived from the cookie.
  - A passkey enrolled on 3.0 records its time; a migrated one has none.
  - A legacy foundling root may not overlap the folder holding
    `signet.db`.
- **PR 6 (upkeep and health)**
  - Health shows in `server status` and `/healthz`; `signet_status` and
    `memory_context` surface it from issue 2.
  - Not built here: embedding, embedder supervision, index upkeep,
    adoption syncs and droid jobs, and their checks (issues 2 and 5).
  - Heavy tasks wait for tool calls before they start (at most 5 min),
    rather than pausing mid-task.
  - Every task runs at the first start, the drill an hour later; the start
    snapshot counts as the day's; a failed task retries within the hour.
  - Backup thresholds are timed in memory from when a destination is
    first seen behind.
  - `/healthz` answers 200 with the worst state as its body.
- **PR 7 (export and import)**
  - Exports leave out `requests`, `adoption_runs`, `import_files`'
    `state_dir/…` rows and a migration receipt's `slug`, `remote_check`,
    `server_state` and `error`; every other non-derived table is
    exported, not only history tables.
  - Import queues no embeddings (they arrive with issue 2).
  - The manifest comes first and declares every entry; import builds the
    new file in one step.
  - The CLI is `signet export DATABASE --out ARCHIVE`.
  - zstd via `github.com/klauspost/compress`.
- **PR 8 (remote destinations)**
  - S3 (path-style, Signature Version 4, https or loopback http) and SFTP
    (pinned host key) are written here, tested against local fakes only.
  - Remote stores connect on first use, are kept open between uploads, and
    a destination that can't open is failing on its own.
  - `Store` operations take a context; each remote operation has a
    deadline (a minute plus a second per MiB, a download's from its
    declared length), and destinations upload in parallel, so a stalled
    one holds up no other.
  - `Get` takes a size limit: restore and the drill refuse an object over
    twice the live database plus 64 MiB (8 GiB with no live database)
    before reading it (#293 review round 1).
  - Remote credentials are read once at start with the backup keys and
    removed from the environment; a session token lasts until it expires.
  - Pruning runs after the next upload, not inside the snapshot; a
    destination that refuses deletes keeps old generations and fails no
    snapshot.
  - SFTP needs `posix-rename@openssh.com` and asks for the pinned host
    key's type.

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
  versions, chain codes without a removal, and board files used by a
  non-tombstone element. Those tables exist now and are empty until issues
  3 and 4, so the liveness query covers all three from the start. "Not
  live for 30 days" needs to know when a blob stopped being live, and the
  note has no column for that. Plan: a derived table `blob_unreferenced
  (sha256, since)` that the sweep maintains: set when it first finds a blob
  dead, cleared when it finds it live, and cleared by `PutBlob` of an
  existing hash. Deleting the table only delays sweeps. This is a
  deviation (a new derived table), written into the note.
- **The database enforces the sweep rule.** `blobs` doesn't get the
  generic history delete trigger. It gets two triggers of its own:
  - `UPDATE` always raises.
  - `DELETE` raises unless the blob is not live (the same three-table
    check) and its `blob_unreferenced.since` is more than 30 days before
    SQLite's own clock.

  There is no switch to turn either trigger off. `SweepBlobs` runs the
  liveness query, the `blob_unreferenced` update and the deletes in one
  `BEGIN IMMEDIATE` on the writer connection, so no write can re-reference
  a blob between the check and the delete.
- **Chain-code text** (the note's one other exception) is handled the same
  way. Its `DELETE` trigger allows a row only when a `chaincode_removals`
  row for that chain code already exists, which the removal transaction
  inserts first. Issue 4 writes removals; the trigger exists from PR 1.
- **New package `internal/serverdb`**: the `server.db` DDL from
  `04-server-state.md`, with the same open and upgrade rules. No secrets at
  rest: tokens, session cookies, enrollment links and ingest tokens are
  stored as SHA-256 hashes only. A `CHECK` on each hash column (64
  lowercase hex digits) makes the database itself refuse a raw value; this
  is stronger than the API-only check first planned, and PR 1 builds it.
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
and publish is a method on the concrete `Store` with hard-coded paths.

**Departure, as built:** the plan moved the file code into a
`file_backend.go` behind a `backend` interface. PR 2 leaves the file code
where it is instead. Each storage function gains a short branch to a
SQLite backend when the store is a `signet.db`. The 2.x reader's own code
is then unchanged (a far smaller diff to review, and no risk of changing
file behaviour), and `bin/check-old-reader` still passes.

- **`internal/memory/sqlite.go` (new)**: the SQLite backend.
  - It stores each 2.x object in the note's tables and rebuilds the same
    Go objects from rows: revisions, sources, devices, journal entries,
    labels, visibility events, moves, foundling registrations, and request
    receipts.
  - **Provenance.** A write's `writes` row comes from the object's own
    2.x authorship and time, so a revision and its evidence share one row.
  - **Derived tables.** `record_state` and `item_ids` are updated in the
    same transaction. Stale heads are checked inside it, so the existing
    `ErrStaleHeads` refusals hold.
  - **`CheckDB`** is `signet check`: SQLite's integrity and foreign-key
    checks, the 2.x validation of every object, and the derived tables
    rebuilt and compared.
- **`internal/memory/sqlite_engine.go` (new)**: the helpers that route the
  engine's few path-addressed reads and writes to the backend: intents,
  `publishOnce` and a resumed save. Also `OpenServiceDB`, `LocalDir` and
  `Store`.
- **Reads inside a write** go through the reader pool. The write's
  transaction holds SQLite's write lock from its start, so the committed
  state it reads is exactly its own view until its first insert, and
  every 2.x write path reads before it writes.
- **Read cache.** A sole writer's read cache (`CacheReads`) is keyed on
  the newest `writes` row, so it sees another process's write.
- **Idempotency.** An intent and what it publishes commit in one
  transaction, so a resumed save can't arise on SQLite and none is ever
  pending. `requests.request_key` is the SHA-256 of the key the server
  passes, as the 2.x intent file name is. `signetdb.RequestKey` (parts
  length-prefixed, 4-byte big-endian, tested) is added for PR 5, which
  changes the server's key to client, installation and request ID.
- **Callers inside `internal/memory`** (`store.go`, `memory.go`,
  `journal.go`, `scope_labels.go`, `visibility_*.go`, `moves.go`,
  `sourced.go`, `idempotency.go`, `foundlings.go`, `cache.go`,
  `upgrade_storage.go`) gain the branches. Rules and ranking are
  untouched, so 2.x keyword ranking is the same code on both stores.
- **Local state.** `Service.Root()` was used outside `memory` as a
  directory for foundling connections and canon snapshots under
  `.mandalore/`. `Service.LocalDir()` replaces it there. For a file
  signet it is the checkout, so nothing changes. For a SQLite signet it
  is `FILE.local` beside the database, created when a service opens it.
  (The plan called this `CacheDir`.)
- **`Service.Store()`** replaces the foundlings' `memory.Open(Root())`.
  Canon snapshot checkouts stay 2.x file signets opened read-only.
- **CLI.** `mandalore signet create-db --to FILE --name NAME
  --device-label LABEL` and `mandalore signet check FILE`, in
  `cmd/mandalore`. The plan said `signet create --to DIR`, but `signet
  create` is the 2.x command that makes a Git checkout. The 3.0.0
  release renames these.
- **`signetdb`**: `Transact` and `Tx.Record` let a transaction insert its
  one `writes` row from its first object; `CreateInput.SignetID` keeps a
  migrated signet's ID; `OpenReadOnly` (no upgrade, no writes) serves
  `signet check`; `IsBusy` maps another process's write lock to
  `ErrWriterBusy`, as a second 2.x writer gets.
- **Write path.** `OpenServiceDB` requires an explicit `Via`: PR 5's server
  passes `ViaMCP`, so its writes keep the 2.x transport session, which
  other paths refuse.
- **`record_state.visibility`** is `withdrawn` for every state 2.x
  withholds other than a visibility conflict (`conflict`). That includes
  content corrected after a restore without seeing it (2.x's
  `unreviewed-content`), so a later reader that filters on it can't
  surface withheld content.
- **Tests**:
  - **Fixture differential.** Both format 2 compatibility fixtures are
    copied object by object into `signet.db`. Every read the 2.x tools
    serve gives the same result on both: scopes and scope pages, recall
    in every scope, recall across scopes, prime, history and visibility
    pages, record scopes, journal pages, withheld records, foundlings,
    move conflicts, and validation.
  - **Scripted differential.** One sequence of writes runs on a file
    signet and on `signet.db` with the same IDs (a seeded ID source). It
    covers saves, a correction, labels and a rename, scoped and unscoped
    journal entries, withdraw and restore, a move, idempotent retries
    and mismatches, a foundling registration, a promotion, device
    enrolment, and stale-head refusals. Each step gives the same receipt
    or refusal, and every read matches. The test also checks that each
    step succeeded or was refused as named.
  - **Existing tests on SQLite.** The existing `bothFormats` move tests and
    the input-error matrix gain a SQLite case. The four that inspect files
    read the same rows on SQLite.
  - **SQLite-only.** A failed write leaves no rows and no `writes` row. A
    second writer is busy. A cached read sees another process's write.
    `signet check` finds tampered derived tables. Non-UTC times are
    refused, not rewritten.
  - **Departure:** `TestMemoryDependencyBoundary` now allows the two
    storage packages, and holds them to the same no-process, no-network
    rule.

Two more decisions are recorded in the note. While the 2.x tools are
served (until issue 2), writes through them keep 2.x's IDs (`revision-…`)
and record the MCP transport session in `writes.transport_session`, which
the note reserved for migrated rows. Their tests and outputs depend on
both.

### PR 3: migration

- **New package `internal/migrate2x`** (`migrate` is taken by 1.x→2.0
  code): `from-2x` and `verify` as `09-migration.md` specifies.
  - Preflight, read-only. The checks:
    - The 2.x writer lock is free. The probe opens `.mandalore/write.lock`
      read-only without `O_CREAT` (and `O_NOFOLLOW`, `O_CLOEXEC`), takes a
      non-blocking `flock` and releases it at once. A missing file or
      missing `.mandalore/` means "free". The 2.x lock code
      (`store.go`'s `withExclusiveLock`, which creates both) is never
      called.
    - A clean worktree on `main`, in format 2 (format 1 is refused).
    - No pending write intents.
    - Backup state says pushed.
    - `git ls-remote` equals `HEAD`, or `--no-remote-check REASON` is
      recorded in the receipt.
    - The 2.x reader validates the signet.

    Every `git` call runs with `internal/sync`'s clean environment
    (`cleanEnvironment`, which sets `GIT_OPTIONAL_LOCKS=0`), so `git
    status` can't rewrite `.git/index`.
  - Pin: read every file from the `HEAD` tree with `git ls-tree -r -z` and
    `git cat-file --batch`, never the worktree, into memory (2.x signets
    are small; a cap refuses an implausibly large tree) and open it with
    the 2.x reader over an in-memory file system. If the 2.x reader can't
    take an `fs.FS` cleanly, the tree is extracted into a fresh temporary
    directory instead; either way nothing is written in 2.x.
  - Archive the pinned tree into `import_files`, recording the tree's
    commit in the receipt. Per the note, the only server-state file
    archived is the 2.0 cutover receipt (`state_dir/signets/<slug>/migration.json`).
    `oauth.json`, `devices.json` and `backup.json` are never archived.
  - Map in one transaction as the note's mapping table says. Derive
    `record_state` and `item_ids`. Search rows and embedding queue entries
    wait for issue 2, which owns full-text search and the embedder
    (deviation). The note will say that issue 2 backfills `search_items`
    and `embed_queue` for signets migrated by build 1.
  - Verify: counts per object type, every record's state and every
    bounty's names against the 2.x reader, a 200 + 200 content sample
    rebuilt as 2.x JSON and compared field by field (lists as sets,
    timestamps as instants), search parity using 2.x keyword recall in the
    record's scope (FTS5 search arrives in issue 2). The receipt goes into
    `migrations`. Verification always reads the 2.x side from
    `import_files`, through the 2.x reader over an in-memory file system:
    `from-2x` first checks that the archive holds exactly the pinned
    tree's files. So `migrate verify DIR` needs no 2.x checkout, and the
    rerun compares against the same bytes the first run did.
  - Server state. The steps for one slug, in this order:
    1. Map and verify `signet.db`, with its migration still `running`.
    2. One `server.db` transaction. On the server's first migrated slug it
       imports `oauth.json` (read with 2.x's own state reader, so 2.0.2's
       in-memory conversion applies) and records the file's SHA-256 in a
       new table, `state_imports (source, sha256, at)` (deviation, written
       into the note). A later slug imports nothing; it refuses if
       `oauth.json`'s hash differs from the recorded one. The transaction
       then replaces this slug's `client_devices` rows with its
       `devices.json`, key for key.
    3. Set the migration `verified`.

    Failure at each point:
    - `signet.db` fails to verify: the migration is `failed`, and
      `server.db` is neither created nor changed.
    - The `server.db` step fails: the migration is `failed`.
    - A crash between steps 2 and 3: the migration stays `running`.

    The server refuses a signet in either state.
  - Reruns: an existing `signet.db` for the slug is refused. A verified one
    reads "already migrated". A failed or running one reads "remove it and
    rerun", naming the file. Step 2 is idempotent, so a rerun after
    removing that file finishes cleanly.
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

**PR 3 as built.** Departures and details settled while building:

- **Layout.** `migrate from-2x` writes `DIR/signets/<slug>/signet.db` and
  `DIR/server.db`.
- **Opening the 2.x tree.** The 2.x reader opens the pinned tree from a
  fresh private temporary directory: the plan's fallback, since the
  reader works on paths. `git ls-tree` and `git cat-file --batch` read
  the commit's objects, never the worktree. Symlinks, submodules and
  unsafe paths are refused, and sizes are capped.
- **Preflight** also probes the 2.x server's `oauth.lock` without
  creating it, so a migration can't overlap an admin command.
- **The mapping** lives in `internal/memory` (`import2x.go`). It reuses
  PR 2's SQLite backend in a migration mode:
  - one `writes` row per distinct 2.x authorship and time, all in one
    transaction, each naming the migration (`signetdb.Tx.MigrationWrite`);
  - source evidence with a null actor and devices with no enrolment time,
    as the note says;
  - 2.x's original time strings kept as instants;
  - foreign keys deferred to commit, because clone-made graphs need not
    follow clock order.

  The server device comes from `signetdb.Create` with `Migrated` set
  (no enrolment time). That creating write also creates the signet-wide
  scope, so that one scope's `created_write` is the creation, not the
  earliest 2.x object.
- **New migration IDs** take the prefix `mig`.
- **Server state.** `state_imports` arrives in `server.db` as schema
  step 2, because PR 1's step 1 is merged and steps never change. 2.x's
  OAuth state is read by `server.ReadMigrated2xState`, which runs 2.x's
  own decoding and in-memory conversion from the very bytes it hashes.
- **Verification.**
  - Search parity is "found on both stores or on neither" for each
    sampled record in its current scope. A record 2.x's ranking can't
    find by its own summary isn't a migration fault.
  - `migrate verify DIR` is read-only. It reports and never changes a
    migration's state.
  - Verification rebuilds the 2.x side from `import_files`, so it passes
    with the checkout deleted.
- **Serving.** The serving open (`memory.OpenServiceDB`) refuses a
  signet whose latest migration isn't verified. That arrives here rather
  than in PR 5, so the rule is tested where migrations are made.

- **From PR 3's self-review:**
  - **Git config.** Every Git call passes `-c core.fsmonitor=false`
    (and turns off the untracked cache, hooks, the ext transport, the
    split index and automatic maintenance). A user's global
    `core.fsmonitor=true` otherwise starts a daemon that writes under
    `.git`.
  - **Running server.** Preflight refuses when anything answers on the
    2.x server's `listen` address, because 2.x holds its locks only
    while it writes.
  - **Reruns.** A rerun refuses leftover `-wal` and `-shm` files, and
    the message names all three files, so a stale WAL is never replayed
    into a new file.
  - **`migrate verify`** passes only verified migrations.
  - **Origin mark.** A migrated signet records `origin` in
    `signet_meta` in its creating write, so a crash before its
    migration is recorded still leaves a signet nothing serves.
  - **Empty strings.** 2.x's empty-string model and session stay empty
    strings, not NULL (`Provenance.Model` and `TransportSession` are
    pointers).
  - **Verification** compares every source, device, label, visibility
    event, move and registration revision field by field, and checks
    each adoption source against its 2.x heads with a mapping separate
    from the import's.
  - **The fixture** gains a legacy local source that was promoted from
    and then disconnected, a correction carrying visibility references,
    and a write with an empty model and session.
  - **Import order** is time, then ID, as the note says.

**PR 2's review low (b):** a second writer in another process waits up to
the busy timeout (5 s) before `ErrWriterBusy`, where 2.x refuses at once.
That follows the note: the admin CLI waits on `busy_timeout` instead of
taking a separate lock. It is a deviation from 2.x, recorded in the note.
PR 5 decides the server's own write wait, so that a tool call can't stall
behind a long admin command; a shorter wait for MCP writes is the likely
answer.

### PR 4: encrypted backup and restore

- **Build or embed** (the note's open question): write the needed subset,
  not embed Litestream. Litestream's config reference says age encryption
  is v0.3-only and unsupported in v0.5.x. The PR's written comparison in
  `03-history-and-portability.md` cites sources for the two further
  reasons, measured at v0.5.18: its LTX reads use byte ranges, which
  whole-object encryption breaks, and its module graph is large (cloud
  SDKs among it).
- **New package `internal/backup`.** Its rules:
- **Stream and generations.** Each database is one stream. A stream is a
  sequence of *generations*. A generation is one snapshot followed by
  segments, each continuing exactly from the one before. Nothing is ever
  shipped across a gap: any break in continuity ends the generation, and
  the next object is a new generation's snapshot.
- **Snapshot.** The online backup API copies the database into a temporary
  file (`0700` directory), which is encrypted and shipped as the
  generation's object 0. The snapshot is copied in one read transaction,
  and its header records the WAL salts and last frame of that read
  transaction's snapshot. The generation's first segment continues
  exactly from that point.
- **Finding commits.** The shipper polls the WAL file: its header, and
  frames past the last sealed one. It polls every second, and at once
  when the in-process writer signals a commit. Polling is required:
  commits from another process, such as the admin CLI, fire no hook in
  the server. Only frames up to the last commit frame (one with a nonzero
  database-size field) are sealed, and only after each frame's checksum
  chain verifies from the WAL header's salts.
- **Checkpoint rule.** No connection checkpoints automatically: every
  connection Mandalore opens sets `wal_autocheckpoint=0`, the CLI's
  included. The server alone checkpoints, and only while holding the
  database's write lock (`BEGIN IMMEDIATE` on its writer connection, so no
  process can commit). Under that lock it:
  1. seals every committed frame not yet sealed into a signed, encrypted
     segment in the local spool (below);
  2. on a dedicated checkpoint connection, with no transaction open, runs
     `PRAGMA wal_checkpoint(PASSIVE)` while the writer connection still
     holds `BEGIN IMMEDIATE`. The checkpoint counts as complete only when
     it returns busy 0 and the checkpointed frame count equals the WAL
     frame count. `RESTART` and `TRUNCATE` are never used: they wait on
     the writer the server itself holds. SQLite restarts the WAL at the
     next write after a complete checkpoint;
  3. if the checkpoint was complete, records the WAL's salts and last
     frame as "fully sealed and checkpointed";
  4. releases the lock.

  A checkpoint that can't copy every frame, because a reader still needs
  some, records nothing. SQLite restarts a WAL only after every frame has
  been copied, so the WAL keeps growing until a later checkpoint
  completes.

  The server checkpoints when the WAL passes a size threshold (default
  4 MiB) or after an idle interval. No read transaction pins the WAL (as built, PR 4 adds a pin after its
  self-review: see "PR 4 as built"). The
  write lock alone ensures that nothing is checkpointed before it is
  sealed.
- **Local spool.** Sealed objects wait in a `0700` spool directory under
  the server's state directory, which never sees plaintext. Each
  destination uploads from the spool in sequence order. An object leaves
  the spool once every destination has it. So a failing destination
  never blocks checkpoints or saves. It only grows the spool, and health
  reports that as the destination's backup failing. "Shipped" in
  `backup_state` means uploaded to that destination.

  The spool is capped per destination (operator config, default 1 GiB or
  10% of the free space when the server starts, whichever is smaller).
  When a destination's backlog passes its cap, that backlog is dropped and
  the destination is marked `failing`. Its continuity record is cleared,
  so once it recovers it starts with a new generation's snapshot. Objects
  other destinations still need stay. Disk-space health counts the spool.
  The spool never stops a save.
- **Continuity record**, kept in `server.db` per stream and destination:
  the generation ID, the next sequence number, the WAL's two salts, the
  last sealed frame number and its running checksum, and the database's
  page count. It is checked on every poll. Two things count as
  continuous:
  - the same salts with frames continuing from the recorded checksum;
  - a WAL restart (new salts, frames from 1) when the record says the
    previous WAL was fully sealed and checkpointed. The mark is cleared
    as soon as a poll sees any frame after the marked one.

  Anything else is a break and starts a new generation: different salts
  without that mark, a shorter WAL, a checksum mismatch, or a page count
  that doesn't follow.

  A tool outside Mandalore that writes with automatic checkpoints on (an
  operator's `sqlite3` shell, say) can still lose frames inside one poll
  interval. The operator docs therefore say that only Mandalore may open
  a live signet for writing.
- **At server start, always a new generation.** While the server is down,
  its last close checkpoints and deletes the WAL, and the migration, a
  restore or a schema upgrade may have written the file. None of those
  frames can be shipped. A fresh snapshot at start covers all of them
  without trying to detect them.
- **Objects and their authentication** (finding 2). Each object's
  plaintext is a header, then the payload, then a signature:
  - The header holds the format version, stream ID, generation ID,
    sequence number, kind (snapshot or segment), the SHA-256 of the
    previous object's plaintext (all zeros for object 0), and the point
    the object ends at (WAL salts and frame, newest write ID and its
    time).
  - The signature is Ed25519 over the SHA-256 of header and payload. Its
    private key comes from the server's environment, like the age
    identity. The public verification keys are in config and with the
    owner's offline copy.
  - Rotation: config holds a list of verification keys. Rotating the
    signing key or the age identity starts a new generation, and old keys
    stay listed until no kept generation uses them.
  - Encryption: the whole plaintext is encrypted with `filippo.io/age`
    (BSD-3-Clause) to the configured X25519 recipients.

  age recipients are public, so anyone who can write to the destination
  can make valid ciphertext, but not a valid signature. Object names are
  `<stream>/<generation>/<sequence>.age`; restore checks each name
  against its header.
- **Restore** picks the newest generation whose snapshot verifies and that
  has objects at or before `--at`. It applies segments in sequence order
  into a fresh `0700` directory, then runs `integrity_check`. What
  restore does with a damaged or tampered object:
  - **Forged** (bad signature): refused.
  - **Truncated:** age's authenticated stream fails to decrypt, so it is
    refused.
  - **Dropped or reordered:** a sequence gap, or a previous-hash
    mismatch, is refused.
  - **From another stream or generation:** the header doesn't match, so
    it is refused.

  A refusal names the last verified point (write ID and time), and the
  operator may rerun with `--at` at or before it. Restore never skips an
  object. Every restore reports the exact point it reached.

  Restore alone can't tell when the destination hides the newest objects
  of a stream. The drill can: it checks the restored point against the
  newest sequence the server shipped (`backup_state`), and a shortfall
  fails. Without the server, restore also can't tell when the destination
  hides whole newer generations, not just a tail. Each restore's reported
  point is the operator's check.
- **Drill.** Restore the latest point of each stream into a temporary
  `0700` directory and verify signatures, the chain and
  `integrity_check` and `foreign_key_check`. Then compare content, not
  just counts:
  - For every history table, hash the rows whose write is at or before
    the restored newest write. The hash covers rows in primary-key order,
    canonically encoded, and must equal the same hash over the live
    database: history rows never change, so the live rows up to that
    write are exactly what the backup must hold. "At or before" uses the
    `writes` insertion order.
  - A table without `write_id` takes its parent row's write. `devices`
    and `signet_meta` compare whole. A `blobs` or `chaincode_text` row
    restored but missing live counts as a match only when a sweep or
    removal after the restored write explains it.
  - Rebuild the derived tables (`record_state`, `item_ids`) from the
    restored history and compare them with the restored copies.
  - State and mirror tables, which change in place and are empty or
    near-empty in build 1, are compared by row count and a content hash
    when the live database's newest write equals the restored one.
    Otherwise they are recorded as not comparable.

  The result and timings go into health, and the copy is deleted.
- **Retention.** 30 daily snapshots and the segments since the oldest kept
  one (operator config). Pruning deletes whole older generations or
  objects older than the oldest kept snapshot, never the middle of a
  chain.
- **`backup_state`** in `server.db` per stream and destination:
  `shipped|pending|failing`, the newest shipped sequence and the
  continuity record above.
- **Destinations**: an interface, with the **directory** destination in
  this PR.
- **Config**: backup destinations, recipients, the verification public
  key, and the names of the environment variables that hold the age
  identity and the signing key. The secret values themselves, and any
  destination credentials, come only from the process environment, given
  from a secret store. Docs name the variables, never values.
- **The owner's offline key** (the note's open question): health warns
  while the recipients include no identity other than the server's own,
  because a restore after losing the server needs one. A setup step that
  makes the owner re-enter the offline key's fingerprint is left to the
  release's setup work; PR 8 records this in the note.
- **`cmd/mandalore`**: `backup restore --to DIR [--at TIME]` and `backup
  drill`.

**PR 4 as built.** The rules above, with these details and departures,
also recorded in `03-history-and-portability.md` ("Build decisions"):

- **Snapshot.** It is the database file copied under the write lock right
  after a complete checkpoint, not the online backup API. That copy is page
  for page the database at the recorded WAL point, which segments must
  replay onto, and SQL doesn't expose a read transaction's WAL position.
- **Segments are sealed under the write lock**, so the frames read and the
  newest write recorded agree exactly. Polling still finds other
  processes' commits.
- **The continuity mark also records the database file's size and
  modification time.** A foreign checkpoint followed by a WAL restart
  inside one poll looked like our own restart, and would have dropped an
  unsealed commit from the backup; this PR's continuity test found
  it.
- **Retention** keeps the newest 30 generations whole, which is 30 daily
  snapshots once the scheduler starts one a day.
- **From PR 4's self-review** (2 high, 4 medium, 9 low; all fixed):
  - **Large databases.** The cap no longer counts the current
    generation's snapshot. A database larger than the cap still ships,
    and uploads don't churn generations; the spool holds at most the cap
    plus one snapshot.
  - **Unverifiable snapshots.** A restore passes over a newest generation
    whose snapshot doesn't verify, and reports it.
  - **`--at`.** It stops before a missing object past the time, and the
    error prints the nanosecond.
  - **A pin, as Litestream holds.** It keeps another process's checkpoint
    from dropping unsealed frames; the file stamp alone depended on
    modification-time resolution. The stamp is now checked on an emptied
    or deleted WAL too.
  - **The drill** no longer fails on a live server's later writes in
    whole-compared tables, or on an upload during the drill. Its health
    message carries timings and no error text, and its plaintext copy
    lives beside the spool.
  - **Smaller fixes.** A directory destination's root must exist; the
    server's identity must be a recipient; a failed restore removes
    SQLite's sidecars; uploads are serialised.
  - **Tests** were added for every surviving mutant the review listed. The
    oracle gains a server restart with a last-close checkpoint, foreign
    checkpoints, a crash after the spool write, and a check that the point
    recorded as shipped restores.
- **The driving loop** (poll every second, checkpoint on size or
  idleness, upload, daily generation) is PR 6's scheduler; PR 4 provides
  the operations.
- **The backup configuration** is its own file until PR 5 folds it into
  the server's. The CLI is `mandalore backup restore --config FILE
  --stream NAME --to DIR [--at TIME]` and `mandalore backup drill --config
  FILE --server-db FILE --stream NAME --database FILE`.
- **`server.db` schema step 3** adds `backup_streams` and
  `backup_progress`.
- **Also from PR 3's review:** a verification failure writes no server
  state (tested); the 2.x working copy lives beside `signet.db` and an
  interrupted run's copy is swept; verification compares the signet's ID
  and name with the archived `signet.json`.

### PR 5: the server on SQLite

- **`internal/server`**: `openSignet` opens `signet.db` through the
  SQLite backend; the Git synchronizer, debounce-and-push loop, remote
  checks, `backup.json` and `writesPaused` give way to the backup stream
  from PR 4. `devices.json` becomes `client_devices`; `oauth.json` and its
  lock become `server.db` (`oauth_store.go` and admin commands), and owner
  sessions persist there. The server refuses a signet whose latest
  migration isn't `verified`. A newly created signet, which has no
  `migrations` row, is served. Receipts keep their fields:
  - `durable: true` after commit.
  - `backup` becomes `shipped|pending|failing`, mapped from 2.x's
    `pushed|pending|failed` as the note says.
  - A move that writes nothing keeps `backup: "not-needed"`.
  - The `backup.remote_ahead` refusal goes, because there is no remote
    to be ahead. A failing backup never refuses or fails a save, as the
    note says.

  `server status` reports the backup stream instead of Git.
- **Before the upkeep scheduler (PR 6)**: each server start already takes
  a fresh snapshot (a new generation, from PR 4). The OAuth store keeps
  2.x's prune before every save (`oauthState.prune`). Request keys older
  than 30 days are pruned at start. So nothing grows without bound on
  `main` between PR 5 and PR 6, except segments within one server run.
- **Config**: a signet names its `signet.db` path; `remote` goes. Old 2.x
  config is refused with a message pointing at `migrate from-2x`.
- **Commands**: `server migrate init` and `verify` set up a Git-backed 2.x
  server and `server reconcile` fixes a diverged checkout; with no checkout
  they have nothing to do on 3.0, so they are removed from `main` and stay
  on the `2.x` branch. A bogus-subcommand probe on the built binary shows
  each removed command returns `input.invalid`. The local 2.x checkout
  commands (`init`, `sync`, the menu, export preview, retention, format
  upgrade, 1.x cutover) still act only on 2.x checkouts and stay as they
  are; their docs gain one line saying a 3.0 server refuses what they
  create until it is migrated. Their removal belongs to the 3.0.0 release
  PR, not this build. `mandalore call` stays on 2.x checkouts (see "PR 5
  as built").
- **Docs sweep** for the removed commands and Git backup:
  `docs/server.md`, `docs/deploy/local.md`, `docs/architecture.md`,
  `docs/runbook.md` and `docs/repository.md`. A `git grep -P` for
  `server (migrate|reconcile)` and Git-backup wording goes in the PR,
  excluding dated evidence records by explicit path.
- **`bin/check-old-reader`** serves this tree's server on a Git-remote
  config (`cmd/mandalore/old_reader_moves_test.go`) and probes `server
  reconcile` and `server migrate`. PR 5 refuses that config and removes
  those commands, so the check retires on `main`: the script and both
  old-reader tests are removed, and `docs/repository.md`'s entry says it
  runs on the `2.x` branch, where 2.x storage changes now happen. Its
  purpose on 3.0 passes to `migrate verify`, which reads every 2.x object
  with the 2.x reader.
- **Tests**: `testfixture.NewServerSignet` creates a migrated or newly
  created `signet.db` instead of a Git checkout, so every existing server
  tool test (about 77 call sites) runs on SQLite unchanged in what it
  asserts. These tests change, and the PR lists each with why it keeps its
  assertion or why the behaviour is gone:
  - The tests that read signet files directly read rows instead:
    `writeConcurrentMove`, `signetFiles`, `journalAuthor`, `grepRepo`
    and `writeNoMoveFixture`.
  - The two `server_test.go` checks of `"pushed"` backup state become
    `"shipped"`, waiting on the stream.
  - The two `backup.remote_ahead` tests and the other Git-divergence
    tests are removed with the behaviour.

  New tests:
  - A migrated client keeps working. The synthetic `oauth.json` and
    `devices.json` are migrated. That fixture's access token, its refresh
    token, its installation and its grant then call the SQLite server
    without approving again. Its writes record the 2.x device ID it had.
  - A newly created signet is served.

  The no-move goldens
  (`internal/server/testdata/nomove-golden/`) are compared, never
  regenerated: the 2.2.0 compat fixture is migrated to SQLite and its
  recall, context, prime and scopes output must match byte for byte. The
  `memory_context` latency asserts in `bin/ci` stay as they are.
- The plugin (`plugins/claude/`) and `.claude-plugin/marketplace.json` are
  not touched by this or any PR in the build.

**PR 5 as built.**

- **Server.** `openSignet` opens `signet.db` with `ViaMCP`, reads the
  server device from `signet_meta`, prunes request keys older than 30 days
  and reads `client_devices`. Each signet and `server.db` get a backup
  shipper when the configuration has a `backup` section; `Start` takes each
  stream's snapshot, then one loop per stream seals within about a second
  of a commit, checkpoints past 4 MiB of WAL or every minute, and uploads.
  `Run` ends with one bounded seal and upload. A tool's save waits 1 s for
  another process's write lock, then `store.busy` (the note records it).
- **State.** OAuth state is `server.db` (`oauth_db.go`), reloaded through
  `oauth_meta`'s version (schema step 4). Owner sessions are rows with a
  CSRF token derived from the cookie, so they outlast a restart; replacing
  the passkeys ends them in the same transaction. The 2.x import is one
  function, `server.ImportMigrated2x`, shared by `migrate from-2x` and the
  tests, and saves through the server's own `saveOAuth`.
- **Configuration.** `database` replaces `root`, `device_id` and `remote`;
  the backup section moved into the server configuration, and the backup
  CLI reads it there (`backup drill` finds `server.db` and the database
  from it). `migrate from-2x` reads the 2.x configuration with its own
  strict reader.
- **Self-review fixes.** Backup bookkeeping moved to `backup-state.db`
  (an idle server shipped `server.db`'s own bookkeeping every poll); a
  failed seal marks the stream `failing` instead of letting the next upload
  report it shipped; an OAuth reload is one read transaction; a save keeps
  an installation's role; the backup secrets leave the process environment
  once loaded, so canon refresh's `git` and `ssh` never inherit them;
  `server status` checks each database's `signet_id`. Tests:
  `TestIdleServerShipsNothing`, `TestSealFailureIsFailing`,
  `TestOAuthSaveKeepsInstallationRoles`,
  `TestBackupSecretsLeaveTheEnvironment`, `TestStatusChangesNothing`.
- **Review round 1.** A path in a database error no longer reaches the
  client (the strict-configuration test now asserts each case's own
  message, which found it). `server.db` writes in a request wait 1 s, as a
  tool's save does. A sign-in racing a passkey replacement gets no session:
  the session checks its passkey in its own transaction. `signetRows`
  counts `writes`. The server's move test covers the withdrawn-record
  refusal. `docs/server.md` shows how to make the backup keys. README's
  2.5.1 steps and a line atop the server and deploy guides point 2.5.1
  users at the `2.x` branch.
- **Known limits.**
  - `mandalore call` opens 2.x checkouts only, not `signet.db`: an
    accepted deferral. It lands with the 3.0.0 release PR, which replaces
    the checkout commands.
  - The launchd plist passes no environment, so a server with a `backup`
    section can't start under `install-launchd`. The lead's ruling: PR 6,
    the scheduler that drives the backup, fixes it. The secrets stay out of
    the plist.
  - A 3.0 signet can't yet be another's canon reference: canon sources are
    2.x Git signets. `docs/deploy/local.md` points at note 08's open
    question.
  - `internal/sync`'s push code now has no production caller; it goes with
    the 2.x checkout code in the 3.0.0 release PR.
- **Deviations.** Receipts say `backup: "off"` with no backup configured
  (note, build decisions). A served signet's local state is
  `signet.db.local`, as the note says, not under `state_dir`. The
  foundling root check protects the folder holding `signet.db`, since the
  signet's root is now a file. The PR 4 review low is in: a generation's
  first object syncs its folder and the stream's in their parents.
- **Tests changed**, each keeping its assertion unless named:
  - `server_test.go`: isolation and authorship read rows;
    `TestBackupPushesAndRetries` became `TestBackupShipsAndRetries`
    (shipped, then failing with the destination gone, a `failing`
    receipt, recovery, and a restore holding the writes). Removed with
    their behaviour: `TestServerHelpersOutlastBackgroundPush`, the two
    remote-ahead tests and `TestDivergedSignetStaysRefused`.
  - `authorship_test.go`: `journalAuthor` and labels read rows;
    `TestEarlierAuthorshipIsUnchanged` compares the `writes` rows.
  - `remember_input_test.go`: `signetFiles` became `signetRows`.
    `TestRememberMidWriteFailureStaysIncomplete` became
    `TestSecondWriterMakesASaveBusyThenRetries`: a save is one
    transaction, so a partial save can't happen.
  - Forks and move conflicts (`TestMemoryContextEitherOrAddsConflicts`,
    `TestMemoryContextNamesMoveConflicts`) are written as a second clone's
    files on a 2.x format 2 checkout and migrated: `signet.db` refuses a
    stale `supersedes`, as 2.x format 2 does.
  - Canon sources stay 2.x Git signets (`testfixture.NewGitSignet`):
    canon refresh fetches them over Git.
  - OAuth tests seed 2.x state through the import, and inject read and
    save failures through a test hook instead of file modes.
    `TestUpdateSavedButUnreadable` and the 2.0.1 rollback checks are
    removed: 3.0 never rereads after a save or writes `oauth.json`.
  - `cmd/mandalore`: the compiled test creates a `signet.db` with
    `signet create-db`, serves it with a backup, and restores the write
    with `backup restore`. The `server migrate` tests keep preflight and
    retire; the init and verify tests and both old-reader tests are
    removed.
  - No-move goldens: the format 2 fixture is also migrated and read from
    `signet.db`, matching the 2.2.0 goldens byte for byte; the goldens
    are unchanged.
  - New: `TestMigratedClientKeepsWorking`,
    `TestNewSignetIsServedAndAnUnverifiedMigrationIsNot`,
    `TestOwnerSessionOutlastsRestart`,
    `TestLoadConfigRefusesA2xConfiguration`,
    `TestRemovedServerCommandsAreUnknown`,
    `TestPruneRequestsKeepsRecentKeys`,
    `TestNewGenerationFoldersAreSynced`.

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

**PR 6 as built.**

- **`internal/upkeep`**: a `Scheduler` of `Task`s (name, scope, interval,
  heavy) driven by `jobs_schedule`. A task with no row runs at once; a task
  still running when due again is skipped; heavy tasks share one lock and
  first wait, at most 5 minutes, until no tool call is in flight (the
  server counts POSTs). A task stopped by shutdown isn't rescheduled, so it
  runs at the next start.
- **Tasks** (`internal/server/upkeep.go`): per stream `backup` (every
  minute), `backup snapshot` (daily, heavy; the start snapshot counts as
  the first day's) and `restore drill` (weekly, heavy; first an hour after
  the first start); per signet `request keys` (daily; it replaces PR 5's
  prune at start), `blob sweep` (weekly) and `database check` (weekly,
  heavy, `memory.CheckDB`); for the server `database check`,
  `observations` (daily), `oauth sweep` (hourly, with OAuth) and `disk
  space` (hourly).
- **The driving backup loop** deferred from PR 4: PR 5's loop polls and
  checkpoints; this PR adds the daily generation (retention prunes as each
  starts) and the weekly drill.
- **Health**: `serverdb.SetHealth`, `Health` and `Overall` are shared with
  the backup package. Thresholds come from an optional `upkeep` section
  with the note's defaults. `server status` lists each entry's checks;
  `/healthz` (loopback only) answers 200 with the worst state.
- **`upkeep.db`** replaces PR 5's `backup-state.db` (unreleased, so no
  migration): the schedule and health join the backup's bookkeeping there
  rather than in `server.db` (the note's build decisions).
- **launchd** (the lead's ruling on the PR 5 gap): `server install-launchd
  --secrets-wrapper PATH`, required with a `backup` section. The wrapper,
  owned by the user and writable by nobody else, puts the secrets in the
  environment and execs its arguments; the plist names only the wrapper.
  The compiled-binary test starts its server through such a wrapper.
- **PR 5's review low:** the key commands in `docs/server.md` use
  `age-keygen -pq=false` and need OpenSSL 3 or later.
  `TestDocumentedBackupKeysAreAccepted` runs the documented block as written
  (with `age-keygen` built from this module's age) and loads its output as
  a backup configuration; it also shows a default post-quantum recipient is
  refused.
- **Tests:** `internal/upkeep` (due, persisted schedule, overlap skipped,
  heavy one at a time after tool calls, bounded yield, stopped task);
  `TestUpkeepRunsAtStartAndRecordsHealth`,
  `TestDailySnapshotStartsAGeneration`, `TestBackupHealthThresholds`,
  `TestDiskHealth`, threshold validation,
  `TestLaunchdBackupSecretsComeThroughAWrapper`. `TestIdleServerShipsNothing`
  found the start-day double snapshot, fixed by recording the start
  snapshot in the schedule.
- **Self-review fixes.**
  - Backup health judges only configured destinations, and at each start
    health and schedule rows that no current task, destination or check
    produces are dropped, so a configuration change can't leave a warning
    nothing clears.
  - A failed task retries within the hour (`upkeep.RetryFailed`) instead
    of waiting its day or week.
  - The secrets wrapper is refused if it is a symlink or sits in a folder
    anyone but its user or root can change; the plist names its resolved
    path.
  - A clean stop's final seal and upload come before waiting for upkeep,
    so a long database check can't push them past a service manager's
    kill.
  - The OAuth sweep saves only when something expired (an idle server
    writes nothing to `server.db`); a task's panic becomes a failure; a
    drill sweeps only a leftover directory older than a day, since the
    server's and an operator's drills may run at once.
  - Tests added: the snapshot threshold with every destination current,
    a destination never reached and one removed, stale rows dropped, the
    first drill's hour, failing database checks on a signet and
    `server.db`, `/healthz` at warn and fail, a real request counted in
    flight, the quiet OAuth sweep, retries and panics, and the drill's
    leftover sweep. The scheduler and daily-snapshot tests no longer sleep.
  - `client_observations.day` is taken to be an ISO date; nothing writes
    the table until issue 2, which must keep that format.
- **Review round 1.** At start, backup bookkeeping for a stream or
  destination no longer configured is deleted, and until then receipts and
  status ignore unconfigured destinations
  (`TestRemovedDestinationIsForgottenAtStart`, which fails without the
  start's cleanup). Threshold overrides have upper bounds; the drill task
  reports a failure, so it retries within the hour
  (`TestFailedDrillRetriesWithinTheHour`); yielding uses the scheduler's
  clock; the wrapper check's ACL limit is documented (no cgo); and the
  interface, note 04 and the note's index name `upkeep.db`.

### PR 7: export and import

- **New package `internal/portable`**: `signet export --out FILE`
  (`.tar.zst`; `manifest.json` with format version, signet ID and name,
  source schema version, per-file SHA-256 and row counts; one JSON Lines
  file per history table; adopted items and sources without credentials
  or local paths; `blobs/<sha256>`), and `signet import FILE --into DIR`
  (new, empty signet only; every hash and count checked; derived tables
  rebuilt). The archive format is documented in
  `docs/signet-export-format.md`, versioned apart from the schema.
- **`import_files`** (verbatim 2.x files) is exported, except its
  `state_dir/…` rows. The only such row is the 2.0 cutover receipt, which
  is server state: it holds the slug, the server device and the operator's
  free-text reasons for lost devices. Leaving it out of exports is a
  deviation, written into the note. The signet's own 2.x files are signet
  data and are exported. `oauth.json`, `devices.json` and `backup.json`
  were never archived (PR 3), and nothing from `server.db` is exported.
- **`migrations` rows** are exported, because `import_files` has a foreign
  key to them.
- **The counts check.** Import's equal-counts check, and PR 7's Proof,
  compare `import_files` without the left-out `state_dir/…` rows.
- **Dependency** for zstd: `github.com/klauspost/compress` (BSD-3-Clause
  and Apache-2.0 parts), unless the review prefers the standard library's
  gzip, which the note would then record.

**PR 7 as built.**

- **`internal/portable`**: `Export` reads one read transaction and writes
  `manifest.json` (first), `tables/<table>.jsonl` for every table not in
  `LeftOut`, and `blobs/<sha256>`, as a zstd tar. `Import` unpacks into a
  private folder beside the target, checks every entry, hash and count,
  then builds the new `signet.db` with `sqlstore.Create`: schema, rows
  (foreign keys deferred to commit), `memory.RebuildDerived`, each table's
  count against the manifest and a foreign-key check, before the file is
  linked into place. CLI: `mandalore signet export FILE --out ARCHIVE` and
  `mandalore signet import ARCHIVE --into DIR`.
- **Left out** (the note's build decisions, and
  `docs/signet-export-format.md`): derived tables, `requests`,
  `adoption_runs`, `import_files`' `state_dir/…` rows, and a migration
  receipt's `slug`, `remote_check` and `server_state`. `migrations` rows are
  exported, as the plan says.
- **The counts check** covers every exported table, `writes` included,
  and the proof compares each with the source (`import_files` without its
  `state_dir/…` row), content row by row, the rebuilt derived tables, and a
  re-export byte for byte.
- **Dependency:** `github.com/klauspost/compress` v1.20.5 (BSD-3-Clause
  with Apache-2.0 parts), in NOTICE.
- **Tests:** the round trip on a migrated 2.x signet with a blob and a 3.0
  write; no server state in the archive (token hashes, passkey,
  installations, device keys, the cutover receipt, the receipt's server
  fields); import refused over an existing signet; eleven tampered archives
  refused with nothing left behind; every schema table exported or left out
  on purpose; and the CLI commands.
- **Self-review fixes.** The manifest now declares every entry's size and
  hash and comes first; import refuses anything undeclared before writing
  it, caps the zstd window and each row, and checks free space. The
  archive's tables and columns must be exactly the schema's exported ones
  (a missing column had panicked; an FTS shadow table was accepted).
  `sqlstore.Create` refuses a stale `-wal` or `-shm` beside the target,
  which SQLite would have replayed, and cleans up after a panic. Export
  refuses non-UTF-8 text, drops the receipt's `error`, and stages beside
  the archive. Tests compare `import_files` and `migrations` row by row,
  alter a blob without changing its length, cover each refusal and the
  value encodings.
- **Review round 1.** Import holds a blob to the 100 MiB blob ceiling in
  the manifest and in its row, and checks the staged file's size before
  reading it; a row line with anything after its object is refused (both
  in the tamper test). The server-state test has a positive control: each
  value it looks for is first found in the migrated `server.db` or the
  signet's archived receipts.

### PR 8: remote destinations and the note

- S3-compatible destination with request signing written here (no cloud
  SDK) and an SFTP destination (`golang.org/x/crypto/ssh` and
  `github.com/pkg/sftp`). Tests use in-process fakes. Credentials come only
  from the environment.
- The note: every open question this build settled, recorded in its area
  (build or embed, point-in-time granularity measured, blob growth measure
  from the drill's timings, slugs sharing installations).

**PR 8 as built.**

- **Destinations** (`internal/backup/remote.go`): `s3` (endpoint,
  bucket, region, optional prefix, and the variables naming the access key,
  secret and optional session token) and `sftp` (address, user, remote
  path, pinned host key, and the variable naming the private key).
  Signature Version 4 is written here and checked against AWS's published
  example; SFTP uses `golang.org/x/crypto/ssh` and `github.com/pkg/sftp`
  (BSD-2-Clause; `github.com/kr/fs` BSD-3-Clause), in NOTICE. `Store`
  gains `Close` and a context on every operation; the shipper keeps one
  store per destination, uploads to them in parallel, and one that can't
  open or stalls is failing while the others ship. Remote operations have
  deadlines; SFTP asks for the pinned host key's type and drops its
  connection on a deadline or cancellation. Credentials are read once at
  start and removed from the environment. Pruning moved from the snapshot
  to after the next upload and skips a destination that refuses deletes.
- **Tests:** an in-process S3 fake that checks every request's signature
  and payload hash and pages listings, and an in-process SSH server
  serving SFTP; the drill and every tampering case run on both
  (`TestRemoteDestinationsDrillAndTampering`), with a store contract, wrong
  credentials and host keys, a missing remote root, and validation. Also:
  AWS's S3 signature examples (GET with a range, PUT, ListObjects), a
  session token, a server with several host keys, an SFTP root of `/`, a
  stalled and an unopenable destination beside a healthy one, a
  destination that refuses deletes, inherited ACL entries, and the
  credentials leaving the server's environment.
- **The ACL check** (the lead's ruling): `checkWrapper` runs `/bin/ls
  -led` on the wrapper and each folder above it and refuses any `allow`
  entry with a write-class right; deny entries, such as a home folder's
  `group:everyone deny delete`, pass, and an entry it can't read fails
  closed. Tested with real ACLs on macOS.
- **The note** records the questions this build settled (below) and every
  deviation (the list above); stale Decision text is marked inline.
- **Settled open questions:** build or embed (PR 4); slugs sharing
  installations (PR 3); point-in-time granularity, measured (about a
  second: the 1 s poll plus 10–15 ms to seal and ship); blob growth,
  measured (drill restore about 3.2 ms and compare about 1.9 ms per MiB;
  the snapshot's lock, 5.5 ms per MiB, is the first limit, near 1 GiB),
  with the decision left to issue 3; the offline key and quiet hours,
  partly.

### Every PR

`docs/design/3.0/` for deviations and settled questions; `NOTICE` for each
new dependency's licence; `docs/development.md` and `docs/repository.md`
for new commands and lessons. No `VERSION` or `plugin.json` change: a bump
means an artifact release, and 3.0.0 releases once after issue 5. Release
notes are written for 3.0.0 then.

## Order of work

1. PR 1 (this one): plan commit alone, draft PR, plan review. Then the
   schemas, open and upgrade, provenance and blobs, with tests.
2. PR 2: the SQLite branches in the engine (file behaviour unchanged,
   existing tests pass untouched), then the differential tests.
3. PR 3: fixture builder first, then preflight, pin, map, verify, server
   state; failure injection last.
4. PR 4: snapshot and restore first, then segments, then the drill and
   retention.
5. PR 5: server switch, after PRs 2–4 are on `main`. **Hard gate, met:**
   PR 5 doesn't merge until the maintenance-branch release path
   (software-repo-template#45) has landed in this repository, so a 2.5.x
   security fix stays shippable from the `2.x` branch until 3.0.0 (the
   requester's ruling; no waiver). It landed as #287 (merge `001f836`,
   SDLC 2026.11.05.9, with `2.x` declared as a maintenance branch).
6. PR 6, PR 7 and PR 8 in that order; 7 doesn't depend on 6 and may go
   first if review capacity suits.

Each PR branches from current `main`, has its own code review (budget 3),
and `main` is merged in rather than rebased.

## Risks

- **Silent data loss in migration.** Contained by archiving every file
  verbatim, checking every record's state and every bounty's names (not a
  sample), the field-by-field sample, and refusing to serve an unverified
  migration.
- **The migration writing into the 2.x source.** Contained by the
  lock-probe and `git` environment rules in PR 3, and by the
  byte-identical check in Proof.
- **Porting the graph rules wrong.** Contained by keeping one copy of the
  rules and ranking, and by the differential tests in PR 2.
- **Backup that looks fine but can't restore.** WAL shipping has sharp
  edges:
  - a checkpoint racing the shipper;
  - WAL restarts with new salts;
  - frames of an uncommitted transaction;
  - another process writing;
  - writes while the server is down.

  Contained by PR 4's rules: checkpoints only under the write lock after
  shipping, the continuity record with a new generation on any break, a
  new generation at every start, shipping only up to commit frames with
  verified checksums, and a drill that compares content hashes. PR 4's
  Proof holds the fault tests and the oracle.
- **A destination that forges, drops or reorders objects.** Contained by
  signed objects chained by hash and bound to stream, generation and
  sequence, and by restore refusing any gap (PR 4).
- **Secrets at rest, in backups or in exports.** The backup identity, the
  signing key and destination credentials come only from the environment.
  Tokens are hashed. Destinations see only ciphertext and numbered names.
  Exports leave out `server.db` and the archived server-state file. Tests
  plant the age identity, the signing key and token values, then scan the
  databases, segments, archives, logs and receipts for them.
- **Privacy in a public repository.** Synthetic fixtures only; health
  messages and receipts carry no content or local paths.
- **Live 2.x installs.** The plugin and marketplace on `main` are not
  touched (#229). Each PR's validation shows `git diff --stat
  origin/main -- plugins .claude-plugin` is empty. No live signet, server
  or backup destination is touched.
- **2.x fixes after the switch.** A 2.5.x release from the `2.x` branch
  needed software-repo-template#45; it landed as #287, so 2.5.x releases
  now ship from `2.x`.
- **Performance.** Pure-Go SQLite is slower than cgo SQLite. The
  `memory_context` warm-path p95 (300 ms) on 1,000 records stays asserted
  in `bin/ci` from PR 5. Reads keep the in-memory graph cache, keyed on
  the newest `writes` row (it changes with every committed write, from any
  process), so warm reads don't reload.
- **Size.** Eight PRs over weeks. Each is mergeable alone, and the server
  switch (PR 5) lands only with migration and backup already merged. If
  the build stops after PR 5 but before PR 6, the server takes a snapshot
  at each start and prunes OAuth state and request keys itself (PR 5),
  but nothing takes daily snapshots or runs the drill until PR 6 merges.

## Proof

- **PR 1**:
  - unit tests for every history trigger (update and delete refused),
    strict types, foreign keys, the newer-schema refusal, the upgrade
    with its snapshot, and ID shapes;
  - the blob rules: live through each referencing table; dead under 30
    days kept; dead over 30 days deleted; `UPDATE` refused; a direct
    `DELETE` of a live or recently dead blob refused by the trigger; a
    blob dead for 31 days, then re-referenced through `PutBlob`, then
    swept, kept; "content removed" read;
  - the chain-code text trigger: `DELETE` refused without a removal row,
    allowed with one.
- **PR 2**:
  - the differential tests, and the existing move and input-error tests
    run with a SQLite case;
  - `record_state` agrees with the 2.x rules for every visibility state
    (visible, content conflict, withdrawn, visibility conflict, unreviewed
    content) and for a move conflict;
  - a second writer process gets `ErrWriterBusy`, and a visibility
    decision whose transaction fails isn't reported as saved;
  - stale-head refusals for remember, withdraw, restore, move and name
    scope on SQLite;
  - a forced failure mid-operation leaves no row and no `writes` row;
  - request keys: two splits of the same bytes give different keys;
  - `bin/check-old-reader` passes, because this PR touches the 2.x file
    code's functions (each gains a SQLite branch).
- **PR 3 (acceptance 1)**:
  - Migrate a copy of the synthetic 2.x signet and verify it.
  - The source is byte-identical afterwards. Before and after the run,
    the test lists every path under the checkout (`.git` included) and
    the state directory, with type, mode and SHA-256, and the two lists
    must be equal. A new file fails the check. It runs on a source with
    no `.mandalore/` directory, to prove the lock probe creates none, and
    on one with it.
  - Preflight refusals: format 1, a dirty worktree, a pending intent, the
    remote ahead, the lock held.
  - Failure handling and reruns:
    - a failure injected after mapping leaves the migration `failed` and
      `server.db` untouched, and the server refuses the signet;
    - a failure after the `server.db` step leaves the migration
      `failed`;
    - a second slug adds its devices without re-importing `oauth.json`;
    - a second slug after `oauth.json` changed is refused;
    - a rerun into an existing directory is refused, and after removing
      the failed `signet.db` it succeeds.
  - `migrate verify` detects a row altered after the fact, and passes
    with the 2.x checkout deleted.
- **PR 4 (acceptance 3)**:
  - **Round trip.** An encrypted backup to a directory, which the drill
    restores and compares, runs in `go test` under `bin/ci`.
  - **Checkpoint placement.** A test fails if the checkpoint runs on the
    writer connection or outside the write lock, and if an incomplete
    `PASSIVE` result (busy, or fewer frames checkpointed than the WAL
    holds) is recorded as complete.
  - **Spool cap.** One destination always fails and has a small cap.
    Saves keep succeeding, and the spool stays under the cap. When the
    destination recovers, it starts on a new generation, which restores.
  - **The oracle test.** Write randomly from two connections, the
    server's writer and a second process standing in for the admin CLI.
    Along the way, force checkpoints, restart the shipper, and restart
    the server. Kill the shipper mid-segment. At each commit, record the
    database's hash, taken through the backup API. Then restore to every
    shipped point and compare each restored hash with the one recorded
    for that point. Every point must match, and a point the backup can't
    reach must be one that was never reported as shipped.
  - **Continuity breaks.** Each of these starts a new generation and
    never ships across the gap:
    - a checkpoint from another connection with automatic checkpoints
      on;
    - a WAL truncated or replaced;
    - a write while the server is down;
    - a schema upgrade at start.
  - **Tampering.** Restore refuses each case below and names the last
    verified point:
    - a forged object signed by another key;
    - an object encrypted to the right recipient but unsigned;
    - a dropped segment;
    - two segments swapped;
    - a truncated object;
    - an object copied from another stream;
    - an object copied from another generation.

    The drill fails when the newest objects are hidden.
  - **Other checks:**
    - a wrong identity is refused;
    - the destination holds no plaintext, checked with the planted-value
      scan;
    - health warns when only the server's own identity can decrypt;
    - the drill's directory is `0700` and removed afterwards.
- **PR 5 (acceptance 2)**: every existing 2.x tool test passes with
  SQLite fixtures. The no-move goldens match, and the latency asserts
  pass. A migrated client keeps working and keeps its device. A newly
  created signet is served. Removed commands return `input.invalid`
  from a built binary.
- **PR 6**: scheduler tests with an injected clock (no sleeps); each
  threshold's warn and fail; overlap skipped.
- **PR 7 (acceptance 4)**: export, then import into an empty signet,
  gives equal counts per table and equal content. Import into a
  non-empty signet is refused, and so is a tampered archive. Exporting a
  migrated signet whose fixture plants token hashes, passkeys,
  installations and device keys yields an archive that contains none of
  them and no `state_dir/…` file.
- **PR 8**: fake S3 and SFTP round trips through the drill and the
  tampering tests.
- **Every PR**: `bin/ci` with `CLAUDE_CONFIG_DIR` unset, `bin/sdlc
  check`, `govulncheck` (it must run on each PR that adds a dependency),
  `GOFLAGS=-count=1` on receipt commands, and the `REVIEW.md` passes,
  including the risky-change security pass (storage replacement, data
  migration, backup and restore). `NOTICE` lists each new dependency's
  licence, transitive `modernc.org/*` modules included.
- **Independent verifier** on the real artifact: build the binary, create
  a synthetic 2.x signet, run `migrate from-2x` and `verify`, serve it,
  call all 22 tools, run a backup and `backup restore`, export and import.

## Rollback

Nothing is released, so rollback is a revert on `main`. Each PR can be
reverted alone, in reverse order. Reverting PR 5 returns the server to Git
signets with no data step, because no live data moves in this build. The
migration never writes 2.x, so a 2.x signet stays usable by 2.x
throughout.

2.x fixes are where rollback gets harder. The lead cut the `2.x` branch
from v2.5.1 before PR 1 merged. 2.5.x patch releases from that branch
needed a maintenance-branch release path in the software repository
template (software-repo-template#45). It landed in this repository as
#287 (SDLC 2026.11.05.9, `2.x` declared as a maintenance branch), so
2.5.x releases now ship from `2.x`, and PR 5's gate is met.

The 3.0.0 cutover makes undoing harder still, and this build doesn't run
it.
