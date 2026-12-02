# Plan: record saves on a SQLite signet stop growing with its size

## Issue

Refs #301. On a SQLite signet, a record save validates only what that save can
break: the new revision against its own record's history, and the database's
constraints. The whole-graph check moves off the save path onto a schedule
that runs at least daily, at server start, before `signet export`, and in
`migrate verify`. Save time then stays flat to at least 10,000 synthetic
records.

### Where the time goes today

The figures come from a synthetic signet with 1,000 one-line facts over 50
project scopes, built by the package's own test helper. Each is the average of
10 calls on one development machine. A whole `Service.Remember` takes about
97 ms:

| Step | Cost | Grows with |
| --- | --- | --- |
| The whole-graph validation (`validateGraphState`), run twice per save: once on the stored graph, once with the new revision | about 44 ms each, 88 ms in all | every revision |
| ...of which: JSON-schema check, with a marshal and unmarshal, of every revision | about 24 ms per pass | every revision |
| ...of which: one SQLite lookup per revision for its source | about 14 ms per pass | every revision |
| Loading every revision (`revisions()`) | about 4 ms | every revision |
| Refreshing `record_state` (`refreshDerived`): derives every record's state, reads every stored row | about 7.5 ms | every record |

The search index is not a cause, and nor is `CacheReads`: a save never reads
the cache, and every write drops it. Dropping the cache has a second cost.
On the server, the first `memory_context`, recall or prime after any write
validates the whole graph again before it can answer. That puts the same
O(signet) cost on the per-prompt path once per write.

The fix changes an invariant ("a save validates the whole proposed graph"),
so it is a design change and follows plan-first. It needs no schema change.

## Files that change

- **The new per-record validation** (`internal/memory/record_write.go`, new).
  It loads one record's revisions, visibility events and moves through
  indexed `WHERE record_id = ?` queries inside the write's transaction. It
  validates that record's history together with the new revision, using the
  same functions the whole-graph pass uses (`validateRevisionGraph`,
  `ResolveVisibility`, `ResolvePlacements` on one record's rows). It also
  checks that the new revision and source IDs are unused by any item
  (`item_ids`). It returns the record's state, which `prepareContentWrite` and
  `placeCorrection` need.
- **The save path** (`internal/memory/sourced.go`, `putSourcedLocked`, and
  `internal/memory/memory.go`, `Store.Put`). On a SQLite signet they call the
  per-record validation in place of `revisions()` and both whole-graph passes.
  File signets (2.x format) keep today's path unchanged.
- **Per-record loaders** (`internal/memory/sqlite.go`). `loadRevisions`,
  `loadVisibilityEvents` and `loadMoves` gain a record filter. `refreshDerived`
  re-derives `record_state` and the search index only for records the write
  touched. Every `put*` that writes a revision, a visibility event or a move
  adds its record ID to a set kept on `sqliteStore` for the transaction.
  `RebuildDerived` and `CheckDB` keep deriving everything.
- **The read cache** (`internal/memory/cache.go`, `internal/memory/store.go`).
  The cache is a sole writer's validated graph (`CacheReads`). After a
  committed SQLite write it is advanced, not dropped, but only when it was
  current at the write's start (its version equals the version before the
  write). Advancing means:
  - replacing the touched records' revisions and states with the ones the
    write validated;
  - keeping every other record's terms;
  - setting the version to the new write.
  In every other case, including a failed or rolled-back write, it is dropped
  as today.
- **Upkeep** (`internal/server/upkeep.go`, `internal/server/server.go`).
  - The per-signet `database check` (`memory.CheckDB`, which already runs the
    whole-graph `Validate`) goes from weekly to daily.
  - Server start schedules it due immediately for every signet, so it runs
    at every start, not only the first.
  - Its health message gains a content-free graph-validation count, so a
    validation-only failure no longer reads "0, 0, 0". The validation error
    text stays out, because it can quote record content.
- **Export** (`internal/portable/portable.go`, `Export`). Before writing
  anything, export runs the whole-graph validation and refuses a signet that
  fails it, pointing to `mandalore signet check`.
- **Migration verify** (`internal/memory/import2x.go`, `Verify2x`). It
  validates the migrated signet.db's whole graph as well as the 2.x source, and
  a failure fails the receipt.
- **Tests:**
  - `internal/memory/write_scaling_test.go` (new): the ratio guard and the
    work-count guard.
  - `internal/memory/record_write_test.go` (new): one refusal test per check,
    listed under Proof.
  - Additions to `internal/server` upkeep and status tests for the injected
    fault.
- **Docs:**
  - The upkeep design note (`docs/design/3.0/10-upkeep.md`): database checks
    become daily and at start, and name the graph validation.
  - The repository facts (`docs/repository.md`): a Known-mistakes line saying
    a SQLite save validates per record, so a whole-graph rule belongs in
    `CheckDB`.
  - This plan, if the work departs from it.

### Where each check goes

The whole-graph pass is `validateGraphState`, which runs
`validateRevisionGraph`, then `visibilityStates`, which runs
`ResolveVisibility` and `ResolvePlacements`. Here is every check it makes,
and where each is enforced per save after the change.

In the "Per save" column:
- **record** means the new per-record validation, run over the target
  record's whole history plus the new revision.
- **DB** means a database constraint: a primary key, a foreign key (on in
  every connection), a CHECK, or a key guard.
- **check** means `CheckDB` and the scheduled whole-graph check.

| # | Check made today | Per save after the change | Whole graph |
| --- | --- | --- | --- |
| 1 | Revision JSON schema: required fields, ID patterns, enums, date-time formats, `minLength` | record (new revision and its record's history) | check |
| 2 | Revision ID unique among revisions | DB (primary key on `revisions`, key guard) | check |
| 3 | IDs unique across revisions, visibility events and moves (in `ResolveVisibility` and `ResolvePlacements`) | record, plus a new indexed lookup: the new revision and source IDs must not appear in `item_ids` under any type. This is the one cross-record check, and it stays at save time. | check |
| 4 | Each revision's device exists and has valid metadata | record (new revision and its record's history); DB (foreign key from `writes` to `devices`) | check |
| 5 | Signet-wide scope names this signet | record | check |
| 6 | Each cited source exists, matches its ID, has valid metadata and device, and a valid foundling origin | record (the new source and every source its record's history cites); DB (foreign key from `revision_sources` to `evidence_sources`) | check |
| 7 | Exactly one root per record | record | check |
| 8 | Supersession targets exist, are in the same record, and keep kind and scope | record. DB backs existence (foreign key on `revision_parents.parent_id`) and kind and saved scope (held once in `records`; `putRevision` refuses a mismatch). A target in another record is refused: it isn't among the record's revisions. | check |
| 9 | A successor isn't effective before its predecessor | record | check |
| 10 | No supersession cycle | record. History is append-only and a parent must already exist (foreign key), so a save can only close a cycle within its own record. | check |
| 11 | Content heads equal `supersedes`, and visibility refs equal the visibility heads (`prepareContentWrite`, the stale-heads check) | record (the state is derived from that record's revisions and events) | n/a: per write |
| 12 | Visibility events: valid fields, device, parents and observed revisions in the same record, no cycle, and every reference resolves | record (that record's events) | check |
| 13 | Moves: valid fields, device and scope, parents in the same record, observed revisions in the same record, no cycle (`ResolvePlacements`) | record (that record's moves) | check |
| 14 | Placement of a correction in a moved record, and a move conflict refused (`placeCorrection`) | record (that record's moves) | n/a: per write |
| 15 | Scope existence | DB (foreign keys from `records.saved_scope` and `record_moves.to_scope` to `scopes`; `ensureScope` creates the scope in the same write) | check |
| 16 | Upgrade state (`validateUpgradeState`) | Already a no-op on SQLite (2.x history kept in `import_files`); unchanged | unchanged |

Every invariant a single save can break across records stays checked at save
time, against the records the save touches:
- supersession targets in the same record (row 8);
- conflict heads (row 11);
- visibility refs (rows 11 and 12);
- the move graph and cycles (rows 13 and 14);
- scope existence (row 15);
- ID uniqueness across item types (row 3).

### What is weakened

One thing, explicitly. Today a save refuses if any record anywhere in the
signet has invalid history: the whole signet fails closed. After the change, a
save refuses only if its own record's history, or the database, is invalid. An
invalid history elsewhere no longer blocks unrelated saves.

#### What could now get in

A save can now succeed on a signet whose other records are already invalid,
for example:
- a row edited by hand with `sqlite3` outside Mandalore;
- a restore of a bad copy;
- a bug in another write path.

The save adds no invalid data itself: every check above still runs on the
record it writes. What changes is that existing corruption elsewhere is no
longer found by the next save.

#### How it is still caught

- **Reads.** A read still validates the whole graph when the read cache
  fills: at server start, after another process writes, and for every read
  without `CacheReads` (the CLI). A corrupt graph keeps refusing reads with
  the same error as today.
- **The daily scheduled check.** It also runs at every server start, before
  `signet export`, and in `migrate verify`.
- **Where a failure shows.**
  - The check's health row (`fail`) appears in `signet_status`.
  - The next session's start context carries a "database check failing
    since … Tell the user." line, which already exists for any failing
    check (design note 10-upkeep.md).
  - `/healthz` reports it.
- **No self-repair.** The design note rejects self-repair, so restoring is the
  owner's decision.

#### A signet already invalid before this change

Two cases, for example a hand-edited signet, or a migrated one with a defect
`migrate verify` missed:
- **A save into an invalid record still refuses**, with the same error class
  as today. The per-record validation covers that record's full history.
- **A save into a valid record of that signet now succeeds.** The whole-graph
  check still fails: at the next server start, then daily. It reports through
  `signet_status` and the start context, and `mandalore signet check` reports
  it as today.

## Order of work

1. Add a profiling benchmark helper that bulk-seeds N synthetic records. It
   writes them in a single write transaction through the store's own `put*`
   functions, then runs `RebuildDerived`; `Remember` would take O(N²) time to
   seed. Record the before figures at 0, 1,000, 2,500, 5,000 and 10,000. Add
   the ratio guard and the work-count guard; they fail on main as it stands.
2. Add the per-record loaders and the per-record validation, with one refusal
   test per row of the table. Switch `putSourcedLocked` and `Store.Put` on
   SQLite to them. The two guards now pass.
3. Scope `refreshDerived` to touched records. Add a test that runs mixed
   writes (save, correction, withdraw, restore, move, concurrent heads) and
   then requires `CheckDB` to report no `record_state`, `item_ids` or search
   mismatch.
4. Advance the read cache after a write. Add a test that, after the same mixed
   writes, the cached graph equals a fresh whole-graph validation
   (`reflect.DeepEqual` of revisions and states). Measure keyword and hybrid
   read latency at 10,000.
5. Upkeep: the check becomes daily and runs at every start, with the message
   fix. Add the fault-injection test (Proof).
6. Export refuses an invalid graph. `migrate verify` validates the target's
   graph.
7. Docs: the upkeep design note and `docs/repository.md`. Run `bin/ci` and
   `bin/sdlc check`, and fill in the after table for the PR.

Each step leaves `bin/ci` green.

## Risks

- **A check silently dropped from the save path.** The table above is the
  contract. Each row marked "record" gets a refusal test, and each test is
  shown to fail with that row's check removed and pass with it back (Proof).
- **Corruption elsewhere goes unnoticed for up to a day.** This is the
  weakening stated above. Reads still refuse when the cache fills. The check
  runs at every start and daily, and its failure reaches the user at the
  next session start.
- **The cache disagrees with history after an advance.** It advances only when
  it was current at the write's start, and drops in every other case. A test
  compares the advanced cache with a fresh validation after mixed writes.
  Another process's write changes `writes`' max rowid, so the next read
  reloads, as today.
- **Concurrent writers.**
  - Inside one process, `sqliteStore.mu` allows one write at a time.
  - Across processes, the write transaction takes SQLite's write lock at
    `BEGIN IMMEDIATE`.
  - The per-record loads run inside that transaction, before its first
    insert, so they see exactly the committed state the write builds on.
  - A save racing a withdrawal, restore or move on the same record runs
    either before it or after it. Each side's compare-and-swap is checked
    against state derived inside its own transaction: the save's supersedes
    and visibility refs, and the other's expected heads. The second one gets
    `ErrStaleHeads` (or the move or visibility equivalent), as today.
  - A race on different records doesn't conflict.
  - Tests cover a save after a withdrawal (the refs follow the new heads),
    a withdrawal after a save (the old expected heads are refused), and a
    correction after a move (it is placed in the moved scope).
- **Withdraw, restore and move stay whole-graph.** They aren't saves, and
  they don't run per prompt; they still validate the whole graph, so their
  cost still grows with the signet. The PR reports their time at 10,000. If it
  exceeds the per-write bound, I'll open a follow-up issue rather than widen
  this change.
- **A record with a very long history.** A save's cost then grows with that
  record's revisions, events and moves, not with the signet. That is the
  stated bound. Corrections are capped at 32 supersedes per write, but a
  record's history isn't capped; the measurement includes a record with 200
  revisions.
- **Daily checks cost upkeep time.** `CheckDB` at 10,000 records is measured
  in the PR. It is a heavy task, so it runs alone and yields to tool calls,
  as today.
- **Export refuses an invalid signet.** That is deliberate: a copy of an
  invalid graph would move the defect somewhere else. Backup restore and
  `signet check` remain the recovery tools. I'll name this in the PR so the
  reviewer can rule on it.

## Proof

All measurements use synthetic signets: one-line synthetic facts over 50
synthetic project scopes, seeded in bulk. The plan and PR contain no figures
from real signets.

- **Before and after table** (in the PR), measured with
  `GOFLAGS=-count=1` on one machine:
  - the mean and p95 per write of `Remember`, and of the server's
    idempotent save (`RememberIdempotent` with `CacheReads`), at 0, 1,000,
    2,500, 5,000 and 10,000 records;
  - the time of withdraw, move and `CheckDB` at 10,000;
  - keyword and hybrid `memory_context` read latency at 10,000, cold and on
    the first read after a write, before and after the change.
  The target is well under 300 ms per write at every size, and no read
  regression.
- **Ratio guard in `bin/ci`.** Saves into bulk-seeded signets of 500 and
  5,000 records, with sizes interleaved and the median of several rounds
  taken. The guard fails if the 5,000-record cost per write is more than 2×
  the 500-record cost. Main as it stands is about 10×; flat is about 1×. The
  guard has no wall-clock limit. If it needs the plain build to stay fast, it
  joins `bin/ci`'s plain-build step (`plainBuildOnly`).
- **Work-count guard in `bin/ci`.** A test-only counter of revisions loaded
  and schema-validated per save must equal the target record's history plus
  one, at both sizes. This is deterministic and independent of load.
- **One refusal test per check.** For each row marked "record" (rows 1, 3–14),
  a test makes a save that breaks the row and requires the save to be refused
  with nothing written. Each test is shown to fail first: run with that
  row's per-record check commented out (and the whole-graph pass already
  removed), it fails; with the check back, it passes. The PR lists every row
  with both results. The DB-held rows (2, 8's existence, 15) get a test that
  the database refuses the row.
- **Fault injection.**
  - A test writes an invalid graph straight into signet.db with SQL. The
    fault is a revision whose parent is in another record; it keeps the
    foreign keys intact, so only graph validation sees it.
  - It then requires:
    - a save into an unrelated record succeeds;
    - a save into the faulty record is refused;
    - the scheduled `database check` reports `fail` with a content-free
      message;
    - `signet_status` shows the failing row;
    - the next session's start context carries the "failing since" line;
    - `signet export` refuses;
    - `mandalore signet check` reports the validation failure.
  - A second test requires the check to run at server start without waiting
    a day.
- **Mixed-write equivalence.** After a mixed sequence of writes:
  - `CheckDB` reports no `record_state`, `item_ids` or search mismatch;
  - the advanced cache equals a fresh whole-graph validation.
- **For the verifier.** Run `bin/ci` and `bin/sdlc check`, and rerun the
  measurement test (named in the PR) at 10,000 on the candidate.

## Rollback

Revert the PR. There is no schema change and no new stored field. Signets
written under the change are valid under the old code: every save still
passes the same rules, now checked per record, and a revert puts back the
whole-graph check on save. Upkeep's schedule rows are keyed by task name and
signet, so a revert leaves at most one schedule row early, which the old
weekly interval absorbs. Nothing is released by this change.
