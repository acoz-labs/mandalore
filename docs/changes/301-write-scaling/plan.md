# Plan: record saves on a SQLite signet stop growing with its size

## Issue

Refs #301. On a SQLite signet, a record save validates only what that save can
break: the new revision against its own record's history, plus the
database's constraints. The whole-graph check moves off the save path. It
runs daily and at every server start, before `signet export`, at
`signet import` and in `migrate verify`. Save time then stays flat to at least
10,000 synthetic records.

### Where the time goes today

Measured on a synthetic signet: 1,000 one-line facts over 50 project scopes,
built by the package's own test helper, averaged over 10 calls on one
development machine. A whole `Service.Remember` takes about 97 ms:

| Step | Cost | Grows with |
| --- | --- | --- |
| The whole-graph validation (`validateGraphState`), run twice per save: once on the stored graph, once with the new revision | about 44 ms each, 88 ms in all | every revision |
| ...of which: JSON-schema check, with a marshal and unmarshal, of every revision | about 24 ms per pass | every revision |
| ...of which: one SQLite lookup per revision for its source | about 14 ms per pass | every revision |
| Loading every revision (`revisions()`) | about 4 ms | every revision |
| Refreshing `record_state` (`refreshDerived`): derives every record's state through `ResolveVisibility` and `ResolvePlacements`, and reads every stored row | about 7.5 ms | every record |

Neither the search index nor `CacheReads` is the cause. A save never reads
the cache, and every write drops it. Dropping the cache costs a second time:
on the server, the first `memory_context`, recall or prime after any write
validates the whole graph again before it can answer. So the same O(signet)
cost lands on the per-prompt path once per write.

This fix changes an invariant ("a save validates the whole proposed graph"),
so it is a design change and follows plan-first.

**Course change during the build: schema step 2.** The plan first said "no
schema change". Once saves read only their own record, the time left grew
with the signet only through SQL table scans: `revisions`,
`visibility_events` and `record_moves` had no index on `record_id` or
`write_id`, nor `search_items` on `owner_id`. Saves were about 21 ms at
10,000 records but still grew about 2 ms per 1,000. The lead ruled for
indexes (flat, rather than a stated bound), as the next signetdb schema step,
following the build 3 plan's rule that an index takes the next schema
version. Step 2 adds those seven indexes and nothing else.

## Files that change

- **The new per-record validation** (`internal/memory/record_write.go`, new).
  - It loads one record's revisions, visibility events and moves with
    indexed `WHERE record_id = ?` queries, through the reader pool while the
    write holds the write lock and before its first insert.
  - It validates that record's history together with the new revision. It
    uses the functions the whole-graph pass uses: `validateRevisionGraph`,
    `ResolveVisibility` and `ResolvePlacements`, run on one record's rows.
  - It checks that the new revision and source IDs are unused by any item in
    `item_ids`.
  - It returns the record's state, which `prepareContentWrite` and
    `placeCorrection` need.
- **The save path.** On a SQLite signet, `putSourcedLocked`
  (`internal/memory/sourced.go`) and `Store.Put` (`internal/memory/memory.go`)
  call the per-record validation in place of `revisions()` and both
  whole-graph passes. File signets (2.x format) keep today's path.
- **Foundling promotion** (`checkFoundlingVisibility`,
  `internal/memory/visibility_foundling.go`) keeps its whole-graph pass. It
  is the one save-path check that has to see every withheld record (Risks).
- **Schema step 2** (`internal/signetdb/schema.go`, `signetdb.go`): seven
  indexes, above. A schema 1 signet.db upgrades in place at its first
  writable open, after the usual snapshot beside it.
- **Per-record loaders** (`internal/memory/sqlite.go`).
  - `loadRevisions`, `loadVisibilityEvents` and `loadMoves` gain a record
    filter.
  - `refreshDerived` re-derives `record_state` and the search index only for
    the records the write touched. It finds them from the rows stored under
    the write's own `write_id`: `revisions`, `visibility_events` and
    `record_moves` joined to their record. So no `put*` has to remember to
    register its record.
  - `RebuildDerived` and `CheckDB` still derive everything.
- **The read cache** (`internal/memory/cache.go`, `internal/memory/store.go`,
  `internal/memory/sqlite.go`).
  - **When it advances.** After a committed SQLite write, the sole writer's
    validated graph (`CacheReads`) is advanced, not dropped, but only if it
    was current at the write's start. "Current" means the cache's version
    equals `max(rowid)` of `writes`, read inside the write transaction after
    `BEGIN IMMEDIATE` and before the first insert.
  - **The new version.** It is the rowid of the write's own `writes` row,
    captured in the transaction. It is never a `max(rowid)` read after
    commit, which could take in another process's write.
  - **How it advances.** It builds new slices and maps: the touched records'
    revisions and states are replaced, and every other record's entries and
    terms are copied over. Nothing `graph()` already handed out is mutated.
  - **A write that touches no record** (journal, label, foundling
    registration, device), when the cache was current, re-stamps it with the
    write's rowid and keeps its contents. This is new behaviour: today every
    write drops the cache (`withExclusiveLock` in `store.go`). It is safe
    because the cached graph holds only revisions and their states, which
    such a write doesn't change.
  - **A failed or rolled-back write, or a lock that stored nothing**, keeps
    the cache as it is: nothing changed, and had a failed commit landed
    after all, the next read's version check reloads. (As built: the plan
    first said these dropped it, but then a refused save would cost the next
    prompt a full reload.)
  - **Otherwise** (a cache that wasn't current, or a migration) the cache
    is dropped, as today.
- **Session start** (`internal/server/tools.go`, `memory_context`).
  - Today the start notices are added only to a successful answer. When the
    start answer fails (for example, a read refuses an invalid graph), the
    start event now gets a delivered answer anyway: the start notices,
    including any "failing since … Tell the user." line, and one line saying
    the memory context couldn't be read and `signet_status` has details.
  - The error text, which can quote content, is not included.
  - Nothing is marked delivered to the session, so the next start tries
    again.
  - The fallback covers a failed read only. Invalid input (a bad budget, an
    unknown event) and a cancelled call stay errors, as today.
- **Upkeep** (`internal/server/upkeep.go`, `internal/server/server.go`).
  - The per-signet `database check` (`memory.CheckDB`, which already runs the
    whole-graph `Validate`) goes from weekly to daily.
  - Server start schedules it due now for every signet, so it runs at every
    start, not only the first.
  - Its health message gains a content-free count of graph-validation
    failures, so a failure in validation alone no longer reads "0, 0, 0".
  - It stays a heavy task: it runs alone, and tool calls don't wait for it
    (Risks).
- **Export and import** (`internal/portable/portable.go`,
  `cmd/mandalore/signetdb.go`), following the reviewer's ruling.
  - Export runs the whole-graph check first and always writes the archive.
    Its CLI JSON result gains a validation field that reports any failure and
    points to `mandalore signet check`. The manifest format doesn't change.
  - Import validates the whole graph after `RebuildDerived`, inside its
    transaction, and refuses an invalid one. Today a revision-graph fault such
    as a cross-record parent imports cleanly.
  - A new `memory` function validates a whole graph through a `querier`, so
    import can call it before commit.
- **Migration verify** (`internal/memory/import2x.go`, `Verify2x`). It
  validates the migrated signet.db's whole graph as well as the 2.x source,
  records it as `graph_valid`, and a failure fails the receipt. (As built:
  verify's later reads already stopped on such a fault with an error; the
  receipt field makes the check explicit.)
- **Tests.**
  - `internal/memory/write_scaling_test.go` (new): the ratio guard and the
    work-count guard.
  - `internal/memory/record_write_test.go` (new): one refusal test per check.
  - Additions to `internal/memory` cache tests and `internal/portable` tests.
  - Additions to the `internal/server` upkeep, status and start-context tests.
- **Docs.**
  - The upkeep design note (`docs/design/3.0/10-upkeep.md`) and the server
    docs' upkeep table (`docs/server.md`): database checks are daily and run
    at start, and they name the graph validation.
  - The export-format doc's import checks (`docs/signet-export-format.md`,
    "What import checks") and the design note on export and import
    (`docs/design/3.0/03-history-and-portability.md`).
  - The interface reference (`docs/interface.md`, `signet export` and
    `signet import`): export's validation field and import's new refusal.
  - Repository facts (`docs/repository.md`): a Known-mistakes line. A SQLite
    save validates per record, so a whole-graph rule belongs in `CheckDB`,
    import and `migrate verify`.
  - This plan, if the work departs from it.

### Where each check goes

There are three whole-graph passes on today's write path:
- `validateGraphState` in the save, which runs `validateRevisionGraph` and
  then `visibilityStates`;
- `deriveStates` in `refreshDerived`, which runs after every write of any
  kind;
- `checkFoundlingVisibility` in foundling promotion.

The table lists every check they make and where each is enforced per save
afterwards. In the "Per save" column:
- **record**: the new per-record validation, over the target record's whole
  history plus the new revision;
- **DB**: a database constraint (primary key, foreign key, on in every
  connection, CHECK, or key guard);
- **check**: `CheckDB` and the scheduled check, import and `migrate verify`.

| # | Check made today | Per save after the change | Whole graph |
| --- | --- | --- | --- |
| 1 | Revision JSON schema: required fields, ID patterns, enums, date-time formats, `minLength` | record (the new revision and its record's history) | check |
| 2 | Revision ID unique among revisions | DB (`revisions` primary key, key guard) | check |
| 3 | ID collisions between item types. Today's pass compares revision IDs with event IDs (`ResolveVisibility`), and move IDs with revision and move IDs (`ResolvePlacements`). It never compares event IDs with move IDs, or revisions with sources. | record, by a new indexed lookup: the new revision ID and source ID must not appear in `item_ids` under any type. This is stricter than today. A new record ID that collides with an existing record is refused by row 7 (it would add a second root, because `putRevision`'s `INSERT … WHERE NOT EXISTS` attaches it to the existing record). | check |
| 4 | Each revision's device exists and has valid metadata | record (the new revision and its record's history); DB (`writes` → `devices`) | check |
| 5 | Signet-wide scope names this signet | record | check |
| 6 | Each cited source exists, matches its ID, has valid metadata and device, and a valid foundling origin | record (the new source and every source its record's history cites); DB (`revision_sources` → `evidence_sources`) | check |
| 7 | Exactly one root per record | record | check |
| 8 | Supersession targets exist, are in the same record, and keep kind and scope | record. DB backs existence (`revision_parents.parent_id` → `revisions`) and kind and saved scope: they are held once in `records`, and `putRevision` refuses a mismatch. A target in another record is refused because it isn't among the record's revisions. | check |
| 9 | A successor isn't effective before its predecessor | record | check |
| 10 | No supersession cycle | record. No save can close a cycle, because a new revision's parents must already exist (foreign key) and it has no children. Only a record whose stored history is already corrupt has one, and the per-record pass then refuses saves to it. | check |
| 11 | Content heads equal `supersedes`, and visibility refs equal the visibility heads (`prepareContentWrite`, stale heads) | record (state derived from that record's revisions and events) | n/a, per write |
| 12 | Visibility events: valid fields and device; parents and observed revisions in the same record; no cycle; every reference resolves | record (that record's events) | check |
| 13 | Moves: valid fields, device and scope; parents and observed revisions in the same record; no cycle | record (that record's moves) | check |
| 14 | A correction in a moved record is placed in the moved scope, and a move conflict is refused (`placeCorrection`) | record (that record's moves) | n/a, per write |
| 15 | Scope existence | DB (`records.saved_scope` and `record_moves.to_scope` → `scopes`; `ensureScope` creates the scope in the same write) | check |
| 16 | Upgrade state (`validateUpgradeState`) | Already a no-op on SQLite (the 2.x history is kept in `import_files`). Unchanged. | unchanged |
| 17 | `refreshDerived`'s `deriveStates` runs `ResolveVisibility` and `ResolvePlacements` over every record after every write, including journal, label, foundling-registration and device writes. Rows 12–13 are rechecked there, and an invalid visibility or move graph anywhere fails any write. | record, for the records the write touched (re-derived the same way). Writes that touch no record don't derive. This is the second weakening below. | check |
| 18 | Foundling promotion (`checkFoundlingVisibility`): the target record isn't withheld, and the promoted external origin isn't already cited by a withheld record anywhere | Kept whole-graph, unchanged. It runs in the promotion's verify callback, under the writer lock. | check |

Every invariant a single save can break across records is still checked at
save time, against the records the save touches:
- supersession targets in the same record (row 8);
- conflict heads (row 11);
- visibility refs (rows 11 and 12);
- the move graph and cycles (rows 13 and 14);
- scope existence (row 15);
- ID uniqueness across item types (row 3);
- a promoted origin already withdrawn elsewhere (row 18).

Withdraw, restore and move keep their own whole-graph validation
(`visibility_service.go`, `moves.go`). Scoping `refreshDerived` doesn't
change that, and a test holds it (Proof).

### What is weakened

There are two weakenings, both explicit.

1. **A save** now refuses only if its own record's history, or the database,
   is invalid. Today it refuses if any record anywhere has invalid history.
2. **A write that touches no record** (journal, label, foundling
   registration, device) no longer fails on an invalid visibility or move
   graph elsewhere. Today `refreshDerived` re-derives every record after it,
   which fails.

#### What could now get in

The writes themselves add nothing invalid: every check above still runs on
what each write stores. What changes is that corruption already present
elsewhere is no longer found by the next unrelated write. That corruption
could come from, for example:
- a row edited by hand with `sqlite3` outside Mandalore;
- a restore of a bad copy;
- a bug in another write path.

#### How it is still caught

- **Reads.** A read still validates the whole graph when the read cache
  fills: at server start, after another process writes, and for every read
  without `CacheReads` (the CLI). A corrupt graph keeps refusing reads with
  the same error as today.
- **Session start.** Even when the start context's own read fails, the start
  delivers the failing-check lines and a line saying the context couldn't
  be read.
- **The scheduled check.** It runs at every server start and then daily.
  Import and `migrate verify` run the same validation, and export reports it.
- **Where a failure shows.**
  - The `database check` health row turns `fail` in `signet_status`.
  - The next session's start context carries "Mandalore: database check
    failing since … Tell the user."
  - `/healthz` reports it.
- **No self-repair.** Restoring is the owner's decision.

#### A signet already invalid before this change

This covers, for example, a hand-edited signet, or a migrated one with a
defect `migrate verify` missed.
- **A save into an invalid record still refuses**, with the same error
  class as today, because the per-record validation covers that record's
  full history.
- **A save into a valid record of that signet now succeeds.** The whole-graph
  check fails at the next server start and daily after that. It reports
  through `signet_status` and the start context, and
  `mandalore signet check` reports it as today. Reads keep refusing until
  the owner repairs or restores.

## Order of work

1. **Before figures and guards.** Add a benchmark helper that seeds N
   synthetic records in bulk: one write transaction through the store's own
   `put*` functions, then `RebuildDerived` (seeding through `Remember` takes
   O(N²) time). Record the before figures at 0, 1,000, 2,500, 5,000 and
   10,000. Add the ratio guard and the work-count guard, which fail on main
   as it stands.
2. **Per-record validation.** Add the per-record loaders and the per-record
   validation, with a refusal test for each row. Switch `putSourcedLocked`
   and `Store.Put` on SQLite to them. The guards pass, apart from the
   derive counts.
3. **Scoped derive.** Scope `refreshDerived` to the records with rows under
   the write's `write_id`. Add the mixed-write test (Proof). The guards pass
   in full.
4. **Cache advance.** Advance the read cache under the rules above, with the
   cache tests (Proof). Measure read latency at 10,000.
5. **Start notices on failure.** Deliver the start notices when the start
   answer fails.
6. **Upkeep.** Make the check daily and run it at every start, with the
   message fix. Add the fault-injection test.
7. **Export, import and migration.** Export reports the check, import
   refuses an invalid graph, and `migrate verify` validates the target.
8. **Docs and checks.** Update the docs, run `bin/ci` and `bin/sdlc check`,
   and fill in the after table for the PR.

Each step leaves `bin/ci` green.

## Risks

- **A check silently dropped from the save path.** The table is the
  contract. Each row marked "record" gets a refusal test, and each test is
  shown to fail without that row's check and pass with it (Proof).
- **Corruption elsewhere goes unnoticed for a while.** These are the
  weakenings above. Reads still refuse when the cache fills. The check runs
  at every start and daily, and its failure reaches the user at the next
  session start, including when the start context's own read fails.
- **The cache disagrees with history after an advance.** Three rules guard
  this:
  - the before-version is read inside the write transaction;
  - the new version is the write's own rowid;
  - the advance builds new slices and maps.
  A test compares the advanced cache with a fresh whole-graph validation
  after mixed writes. Another test has a second store on the same file
  write between this process's writes, and requires the next read to reload.
- **Concurrent writers.**
  - **One process.** `sqliteStore.mu` allows one write at a time.
  - **Several processes.** The write transaction takes SQLite's write lock
    at `BEGIN IMMEDIATE`. The per-record loads read through the reader
    pool, not the transaction, after `BEGIN IMMEDIATE` and before the
    write's first insert. No other writer can commit in between, so they see
    exactly the committed state the write builds on (as the 2.x write path
    always read).
  - **A save racing a withdrawal, restore or move on the same record.** One
    of them runs first. Each side's compare-and-swap is checked against
    state derived inside its own transaction: the save's `supersedes` and
    visibility refs, and the other's expected heads. The second one gets
    `ErrStaleHeads` (or the move or visibility equivalent), as today.
  - **Different records.** They don't conflict.
  - **Tests.** A save after a withdrawal (the refs follow the new heads); a
    withdrawal after a save (the old expected heads are refused); a
    correction after a move (placed in the moved scope).
- **Withdraw, restore, move and foundling promotion stay whole-graph.**
  - They aren't on the per-prompt path, and promotion is retired with the
    2.x foundling tools in 3.0 build 5.
  - The PR reports their time at 10,000.
  - If any exceeds the per-write bound, I'll open a follow-up issue rather
    than widen this change.
- **The cache advance's copy.** Building new slices and maps copies the
  cached list and states once per write: linear in the signet, but cheap
  (about 2 ms of a 6 ms save at 10,000 records, measured). It is the stated
  bound on a save's growth. The ratio guard allows 2× from 500 to 5,000
  records; measured ratios were 1.05–1.5.
- **A record with a long history.** Its saves cost grows with that record's
  revisions, events and moves, not with the signet. That is the stated
  bound. Corrections cap `supersedes` at 32 per write, but a record's history
  isn't capped, so the measurement includes a record with 200 revisions.
- **Foundling citations.** A save citing a foundling source loads every
  foundling registration (`validateOrigin`). That grows with the number of
  registrations, not with records, and goes with the 2.x foundling tools in
  3.0 build 5. The work-count guard counts it, and a plain save loads none.
- **Start-time and daily checks.**
  - The PR reports `CheckDB`'s time at 10,000 records.
  - The check is a heavy upkeep task. It runs alone, beside the start
    snapshot and the search-index task, and yields to tool calls. Tool calls
    don't wait for it, so a session that starts before it finishes gets no
    line from it yet. If the graph is invalid, that session's start still
    reports that the context couldn't be read.
- **The schema upgrade.**
  - A schema 1 signet.db upgrades at its first writable open (server
    start, or any write), writing `signet.db.pre-v2-<time>` beside it first.
  - Until then, a read-only open (`signet check`, `signet export`, and the
    restore drill's check of a restored copy) refuses it with "only after
    upgrading it", as for any schema change. The drill restores the latest
    shipped point, and the start snapshot that follows the upgrade is
    schema 2, so it fails only if nothing shipped after the upgrade.
  - A binary from before this PR refuses a schema 2 signet: the writable
    open with `ErrNewerSchema`, a read-only one with "this binary reads 1".
  - 3.0 is unreleased, so only pre-release signet.db files take the
    upgrade. `#312` may also take a schema step: the step number is checked
    against main before review and again at merge.
- **Export of an invalid signet.** Export always writes the archive, so the
  owner keeps a way out. Its result reports the failure. Import then refuses
  that archive, so the defect doesn't spread into a new live signet.

## Proof

All measurements use synthetic signets: one-line synthetic facts over 50
synthetic project scopes, seeded in bulk. The plan and PR contain no figures
from real signets.

- **The before and after table** (in the PR), measured with
  `GOFLAGS=-count=1` on one machine:
  - the mean and p95 per write of `Remember`, and of the server's idempotent
    save (`RememberIdempotent` with `CacheReads`), at 0, 1,000, 2,500, 5,000
    and 10,000 records, plus a save into a record with 200 revisions;
  - the time of withdraw, move, foundling promotion and `CheckDB` at 10,000;
  - keyword and hybrid `memory_context` read latency at 10,000, cold and on
    the first read after a write, before and after. Hybrid uses the test
    suite's fake embedding endpoint (`newFakeEndpoint` in
    `internal/server`), the same in both columns.

  The target is well under 300 ms per write at every size, with no read
  regression.
- **Ratio guard in `bin/ci`.**
  - It saves into bulk-seeded signets of 500 and 5,000 records, interleaving
    the sizes and taking the median of several rounds.
  - It fails if the cost per write at 5,000 is more than 2× the cost at 500.
    Main is about 10×; flat is about 1×.
  - There is no wall-clock limit. Both guards skip under the race detector
    (about 140 s there) and run in their own plain-build step in `bin/ci`.
- **Work-count guard in `bin/ci`.** Test-only counters record each row a save
  reads or derives:
  - revisions loaded and schema-validated;
  - visibility events and moves loaded;
  - sources validated;
  - foundling registrations loaded (`validateOrigin` loads them all for a
    source with an external origin; a plain save loads none);
  - `record_state` rows read;
  - records re-derived and re-indexed.

  At both sizes, each count must equal the target record's own figure. The
  guard is deterministic and independent of load.
- **A refusal test per row.**
  - **Rows a save can break** (1, 3–9, 11, 13's scope, 14). Each test makes
    a save that breaks the row and requires it to be refused with nothing
    written.
  - **Rows no save can break** (the cycle in rows 10, 12 and 13, a second
    root in row 7, a stored history fault in rows 1, 4 and 6). Each test
    first corrupts the target record's stored history with SQL, then
    requires a save into that record to be refused with nothing written, and
    a save into another record to succeed.
  - **Each test fails first.** It is shown to fail with that row's
    per-record check commented out (and the whole-graph pass already
    removed), and to pass with the check back. The PR lists every row with
    both results.
  - **DB-held rows** (2, the existence part of 8, and 15). A test requires
    the database to refuse the row.
  - **Row 18.** A test requires promoting an origin already cited by a
    withdrawn record in another record to still be refused.
  - **Row 17.** A test requires withdraw, restore and move to still refuse on
    an invalid graph elsewhere, as today.
- **Fault injection: the order things really happen.**
  1. With the server stopped, a test writes an invalid graph into signet.db
     with SQL. The fault is a revision whose parent is in another record:
     the foreign keys hold, so only graph validation sees it.
  2. It starts the server and waits for the start-time `database check`,
     which must report `fail` with a content-free message.
  3. It opens a session. The real `memory_context` start output must carry
     "database check failing since … Tell the user." and the
     "couldn't be read" line, and no content from the error. A start with
     an invalid budget must still return its input error.
  4. `signet_status` must show the failing row.
  5. A save into an unrelated record must succeed, and a save into the
     faulty record must be refused.
  6. `signet export` must write the archive and report the failure.
     Importing that archive must be refused.
  7. `mandalore signet check` must report the validation failure.

  A second test requires the check to run at a restart without waiting a
  day.
- **Mixed-write equivalence.** It covers every table `deriveStates` reads:
  saves, corrections, withdraw, restore, a move, a concurrent-heads
  conflict, and journal and label writes. After them:
  - `CheckDB` must report no `record_state`, `item_ids` or search mismatch;
  - the advanced cache must equal a fresh whole-graph validation
    (`reflect.DeepEqual` of revisions and states);
  - a journal or label write must re-stamp the cache without reloading it,
    and the next read must still equal a fresh validation.
- **For the verifier.** Run `bin/ci` and `bin/sdlc check`, and rerun the
  measurement test (named in the PR) at 10,000 on the candidate.

## Rollback

Revert the PR. A binary without step 2 refuses a schema 2 signet.db, so
for any signet this build opened, drop the seven indexes and set
`PRAGMA user_version = 1`. Step 2 adds nothing else, so this keeps every
write made since. Restoring the `signet.db.pre-v2-<time>` snapshot also
works, but loses those writes. No stored row changes. Signets
written under the change are valid under the old code: every write still
passes the same rules, now checked per record. A revert restores the
whole-graph check on every write. Export's result field and import's extra
check go with the revert, and no archive format changes. Upkeep's schedule
rows are keyed by task and signet, so a revert leaves at most one row
scheduled early, which the old weekly interval absorbs. Nothing is released
by this change.
