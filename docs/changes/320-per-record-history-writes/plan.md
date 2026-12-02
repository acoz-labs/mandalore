# Plan: withdraw, restore, move and foundling promotion stop validating the whole graph

## Issue

Refs #320. On a SQLite signet, withdraw, restore, move and foundling
promotion validate only the records they touch, plus the cross-record
invariants each can break. Their cost then stays flat, under 50 ms at
10,000 synthetic records, where today it is about 0.6 s. The whole-graph
check stays where #301 put it: at every server start, in daily upkeep,
before export, at import and in `migrate verify`.

This reuses #301's per-record pattern (`docs/changes/301-write-scaling/plan.md`):
one record's history loaded by indexed `record_id` queries
(`sqliteStore.history`), validated by the whole-graph pass's own functions
(`historyStates`), and new IDs checked against `item_ids` (`unusedIDs`).
File signets (2.x format) keep today's whole-graph path.

### Where the time goes today

Each of the four writes loads every revision and runs `validateGraphState`
over them before writing:
- withdraw and restore in `changeVisibility`
  (`internal/memory/visibility_service.go`), which then loads every
  visibility event and resolves them all again with the new one;
- move in `prepareMove` (`internal/memory/moves.go`), which then loads every
  move and resolves them all again with the new one;
- foundling promotion in `checkFoundlingVisibility`
  (`internal/memory/visibility_foundling.go`), which then reads the sources of
  every withheld record to compare their external origins.

The derive after the write is already per record (#301).

## Files that change

- **Withdraw and restore** (`internal/memory/visibility_service.go`). On a
  SQLite signet, `changeVisibility` loads the target record's history
  (`s.db.history(oneRecord(id))`), derives its state with `historyStates`,
  checks the expected heads against it, checks the new event's ID with
  `unusedIDs`, and resolves the record's events with the new one. The
  idempotency intent, the receipt and the Batch path don't change.
- **Move** (`internal/memory/moves.go`). `prepareMove` does the same for a
  move: the record's history and state, the guards it has today
  (conflicting revisions, withheld record, stale heads, no-op), `unusedIDs`
  for the move ID, and `historyStates` with the new move. Scope existence
  stays with the database (`putMove`'s `ensureScope`, and the
  `record_moves.to_scope` foreign key).
- **Foundling promotion** (`internal/memory/visibility_foundling.go`,
  `internal/memory/sqlite.go`). On SQLite, `checkFoundlingVisibility` no
  longer walks every withheld record. Instead:
  - one indexed query finds the records citing any source whose stored
    external origin has the promoted `content_sha256`;
  - it loads those records' histories, plus the target record's for a
    correction, in one read, and derives their states with
    `historyStates`;
  - it refuses if the target record is withheld, or if any withheld
    candidate cites a source whose origin matches on source identity,
    relative locator and content hash, exactly the comparison it makes today.
  The cost then grows with the records citing that same file content, not
  with the signet.
- **Schema step 4** (`internal/signetdb/schema.go`, `signetdb.go`), two
  indexes for that query and nothing else:
  - `evidence_sources_by_origin_content`, a partial expression index on
    `json_extract(external_origin, '$.content_sha256')` where
    `json_valid(external_origin)`. The `json_valid` condition means a
    malformed stored origin can't fail the index build or an insert; such a
    row is still refused by `CheckDB` as today.
  - `revision_sources_by_source` on `revision_sources(source_ref)`: its
    primary key starts with `revision_id`, so a lookup by source scans
    today.
  A schema 3 signet.db upgrades in place at its first writable open, after
  the usual snapshot beside it, as steps 2 and 3 did.
- **Work counters** (`internal/memory/record_write.go`). One new counter,
  `origins`: the source rows the promotion lookup matches. The existing
  counters already cover revisions, events, moves, sources, registrations,
  `record_state` rows and derived records.
- **Tests.** (As built, the new tests are in
  `internal/memory/history_write_test.go`; the step 4 upgrade test is in
  `internal/memory/schema_upgrade_test.go` beside steps 2 and 3.)
  - `internal/memory/history_write_test.go`: the work-count guard and the
    ratio guard for the four writes (Proof), the cross-record refusals, and
    the query-plan test for the promotion lookup.
  - `internal/memory/write_scaling_test.go`: `seedRecords` gains the row
    kinds it lacks (below); the measurement test
    (`TestWholeGraphWriteTimes`, renamed `TestHistoryWriteTimes`) adds
    restore and runs at several sizes.
  - `internal/memory/record_write_test.go`: refusal tests for the cross-record
    invariants, and the row tests' expectations for the changed behaviour
    (What is weakened).
  - `internal/memory/schema_upgrade_test.go`: the step 4 upgrade test.
- **Stored origins** (`scanSource`, `internal/memory/sqlite.go`), added in
  code review: a stored external origin must be exactly the JSON the store
  writes. The lookup reads origins with SQLite's JSON functions, which read
  key case and duplicate keys differently from Go, so another form (only
  possible from an imported archive or a hand edit) could hide a withheld
  record from it. Import and the database check now refuse such a row.
- **`bin/ci`.** The plain-build step's pattern gains the two new guards.
- **Docs.**
  - The data model's schema section (`docs/design/3.0/01-data-model.md`):
    step 4 and why.
  - The upkeep design note and server docs (`docs/design/3.0/10-upkeep.md`,
    `docs/server.md`): "a save validates only its own record" becomes "a
    write validates only the records it touches".
  - Repository facts (`docs/repository.md`): the #301 Known-mistakes line
    widens to these four writes, plus any lesson from this work.

### Where each check goes

In the "Per write" column, **record** means the touched record's whole
history plus the new item, through `historyStates`; **DB** means a database
constraint; **check** means `CheckDB`, the scheduled check, import and
`migrate verify`, which are unchanged.

| # | Check made today | Per write after the change | Whole graph |
| --- | --- | --- | --- |
| 1 | Expected content and visibility (or move) heads equal the record's current heads | record | n/a, per write |
| 2 | The record exists | record (an empty history is "not found", as today) | check |
| 3 | The record's revisions, sources and devices are valid | record | check |
| 4 | New event: valid fields and device; parents and observed revisions in the same record; no cycle | record | check |
| 5 | New move: valid fields, device and scope; parents and observed revisions in the same record; no cycle | record | check |
| 6 | Move guards: no conflicting revisions, record not withheld, no-op when already there | record | n/a, per write |
| 7 | The new event or move ID is unused | record, by `unusedIDs` against every item type: stricter than today, which compared it only with revision IDs (`ResolveVisibility`) or with revision and move IDs (`ResolvePlacements`). DB holds same-type duplicates (primary key). | check |
| 8 | Destination scope exists | DB (`ensureScope`, foreign key) | check |
| 9 | Promotion: the target record isn't withheld | record | n/a, per write |
| 10 | Promotion: no withheld record anywhere cites a source with the same origin | the indexed lookup, then record for each candidate | n/a, per write |
| 11 | Every other record's history is valid | no longer per write (below) | check |
| 12 | Promotion: the registration is active and its head is the cited registration revision (`s.Foundling`), and the origin matches a registration (`validateOrigin`) | unchanged; reads every registration, so it grows with registrations, not records | the origin match only; the registration's state and head are checked only at promotion |

Rows 7, 8 and 10 are the cross-record invariants these writes can break;
each keeps a save-time refusal and a test (Proof). Row 8 is the database's:
a move creates its destination scope in the same write.

### What is weakened

Only row 11, and only on SQLite. Today a withdraw, restore, move or
promotion refuses when any record anywhere has invalid history. Afterwards
it refuses only when a record it touches does. This is the weakening #301
made for saves, extended to these writes, and it is caught the same way:
- reads still validate the whole graph when the read cache fills;
- the database check runs at every server start and daily, and its failure
  reaches the user through `signet_status` and the next session's start
  context;
- import and `migrate verify` refuse an invalid graph, and export reports it.

#301's row test (`TestRecordSaveRefusesARecordWithInvalidHistory`, its
"Whole-graph writes still refuse" assertions) holds the old behaviour. It changes to
require, for each of the four writes, that it is refused with nothing written
when a record it touches is faulty, and accepted when the fault is in an
unrelated record:
- withdraw and move into the faulty record, refused; into another record,
  accepted;
- restore of the faulty record (withdrawn through SQL first), refused;
  restore of another withdrawn record, accepted;
- promotion whose withheld candidate record (citing the promoted origin) has
  invalid history, refused; this is new code, since only the candidate
  lookup can reach that record now. Promotion with the fault in an unrelated
  record, accepted.
This is the intended change, not a test weakened to pass.

### Seed data for the guards

`seedRecords` today has revisions, sources, withdraw-then-restore events and
moves. It gains the kinds the four writes read:
- records left withdrawn, and one left in a visibility conflict;
- foundling registrations, and sources with external origins cited by
  visible and withheld records;
- records with several revisions.

The promotion guards need the same candidates at every size. So the
external-origin sources are a fixed set, not a share of the seed: 5
registrations, and 6 records citing origins, of which 2 cite the content
hash the guards promote (one visible, one withdrawn and since restored, so
the promotion passes). Every other seeded record cites no origin. The
50-records-sharing-one-hash case belongs to `TestHistoryWriteTimes` only.

The guards count and time `Service.RememberFromFoundling` with a no-op
`verify`. The foundling packages' own callbacks read the external source,
which isn't this change's cost. Each promotion in the guards uses a fresh
relative locator and content hash, except the one that hits the 2 seeded
candidates; so a round's promotion never becomes a candidate for a later
round, and the work-count run promotes the same origins at both sizes.

The number of foundling registrations is fixed (5) at every size: a
promotion's registration lookup (`s.Foundling`, `validateOrigin`) loads all
registrations, which grows with registrations, not records. That is #301's
stated bound, and it retires with the 2.x foundling tools in 3.0 build 5.

### Size of the foundling part

Foundling promotion adds the schema step, the lookup and its tests: roughly
a third of this change. The acceptance criteria name promotion, so this plan
covers it; leaving its withheld-origin check whole-graph (about 0.6 s at
10,000 records) would fail the first two criteria, and would need the
requester's agreement to change them.

Step 4 is permanent: a schema step never changes once merged. The two
indexes stay after 3.0 build 5 retires the foundling tools, unless a later
step drops them; this plan leaves that to build 5. They are small: the
origin index is partial and covers only sources that cite a foundling, and
`revision_sources_by_source` serves any lookup of a source's citing
revisions.

## Order of work

1. **Seed and before figures.** Extend `seedRecords` and write the
   work-count and ratio guards, one subtest per write. Run them on main
   without adding them to `bin/ci`, and record main's counts, ratios and the
   times at 1,000, 5,000 and 10,000 for the PR.
2. **Withdraw and restore** per record, with the row-7 test and their part
   of the inverted row test. Their guard subtests join `bin/ci`'s plain step.
3. **Move** per record, with the row-7 and row-8 tests and its part of the
   inverted row test. Its subtests join `bin/ci`.
4. **Schema step 4 and promotion.** The indexes, the upgrade and query-plan
   tests, the lookup, the row-9 and row-10 tests and its part of the
   inverted row test. Its subtests join `bin/ci`, which then runs all four.
5. **Docs and checks.** Update the docs, run `bin/ci` and `bin/sdlc check`,
   and fill in the after table for the PR.

Each step leaves `bin/ci` green.

## Risks

- **A cross-record check silently dropped.** The table is the contract.
  Rows 7, 8 and 10 each get a refusal test that fails with that check
  removed and passes with it back; the PR lists both results.
- **Promotion misses a withheld record.** The lookup matches on the content
  hash only, then compares the full origin in Go as today. It reads every
  revision's sources (`revision_sources`), not only heads, as today's loop
  does. Tests cover a withheld record citing the origin in an older
  revision, a visibility-conflict record, and a record whose restore makes
  it visible again (promotion then succeeds).
- **The expression index isn't used.** SQLite uses an expression index only
  when the query repeats the expression and the partial-index condition
  exactly. A test reads `EXPLAIN QUERY PLAN` for the lookup and fails on a
  table scan; the ratio guard backs it (`docs/repository.md`: only a cost
  ratio catches an unindexed scan inside SQLite).
- **Concurrency.** Unchanged from #301: the history is read after
  `BEGIN IMMEDIATE` and before the first insert, so it is exactly the state
  the write builds on. A save racing a withdrawal or move on the same record
  still gets stale heads on one side. A Batch's writes still read the
  history as it stood before the batch, as `Batch` documents.
- **Corruption elsewhere goes unnoticed for a while.** As above; the daily
  and start-time check reports it.
- **The schema upgrade.** A schema 3 signet.db upgrades at its first
  writable open, writing `signet.db.pre-v4-<time>` beside it first. Until
  then a read-only open refuses it, as for any step. A binary from before
  this PR refuses a schema 4 signet. 3.0 is unreleased, so only pre-release
  signet.db files take it. The step number is checked against main before
  review and at merge.
- **Many records citing the same file content.** Promotion's cost grows with
  them. That is the stated bound; the measurement includes 50 records
  sharing one hash.

## Proof

All figures come from synthetic signets: one-line synthetic facts over 50
synthetic project scopes, seeded in bulk.

- **Before and after table** (in the PR), with `GOFLAGS=-count=1`: the
  median of five of each write at 1,000, 5,000 and 10,000 records, made by
  `TestHistoryWriteTimes`. The target is under 50 ms at 10,000 and flat.
  This is wall clock and not in `bin/ci`.
- **Work-count guard in `bin/ci`'s plain step**
  (`TestHistoryWriteWorkDoesNotGrowWithSignet`). For each of withdraw,
  restore, move and promotion (`RememberFromFoundling` with a no-op
  `verify`), at 500 and 5,000 records, it counts every row
  kind the write reads: revisions, events, moves, sources, registrations,
  origin matches, `record_state` rows and derived records. Each count must
  be equal at both sizes. Each counter must be nonzero for at least one of
  the four writes, so a counter for a row kind the seed lacks fails instead
  of passing at zero. Deterministic and independent of load.
- **Ratio guard in `bin/ci`'s plain step**
  (`TestHistoryWriteCostDoesNotGrowWithSignet`). Interleaved rounds at 500
  and 5,000 records; the median cost of each write at 5,000 must be within
  2× its cost at 500. Step 1 records main's ratio in the PR. Both guards skip under the race
  detector.
- **Cross-record refusals, each with nothing written:**
  - row 7: with `idSource` fixed so the new event or move ID equals an ID
    already in `item_ids` under another type, withdraw and move are refused;
  - row 8: `TestDatabaseRefusesWhatItHolds` gains a move naming a missing
    scope, refused by the `record_moves.to_scope` foreign key;
  - row 10: promoting an origin cited by a withdrawn record, by a
    visibility-conflict record, or by an older revision of a withdrawn
    record is refused with `ErrVisibilityWithheld`; after a restore it
    succeeds;
  - row 9: promoting into a withdrawn record is refused.
- **Stored faults.** The row tests from #301 cover withdraw, restore and
  move across every fault row. Promotion's test
  (`TestPromotionValidatesOnlyItsCandidates`) covers a withheld candidate
  with a schema fault, a second root or a move cycle. Each is refused when a
  touched record (for promotion, a withheld candidate) is faulty, and
  accepted when the fault is elsewhere; `CheckDB` still reports the fault.
- **Equivalence.** After mixed saves, withdrawals, restores, moves and
  promotions, `CheckDB` reports no mismatch and the advanced read cache
  equals a fresh whole-graph validation (`TestAdvancedCacheMatchesFreshValidation`
  gains restore and promotion).
- **Schema.** The step 4 upgrade test opens a schema 3 signet.db, upgrades
  it, and requires the snapshot, the indexes and every row unchanged.
- **For the verifier.** Run `bin/ci` and `bin/sdlc check`, and rerun
  `TestHistoryWriteTimes` at 10,000 on the candidate.

## Rollback

Revert the PR. A binary without step 4 refuses a schema 4 signet.db, so for
any signet this build opened, stop the server (and any other process with
the signet.db open) first, then drop the two indexes and set
`PRAGMA user_version = 3`. A running build would not notice the change and
would reapply step 4 at its next writable open; step 4 adds nothing else, so every write since is
kept. Restoring the `signet.db.pre-v4-<time>` snapshot also works but loses
those writes. No stored row changes shape, and every write made under the
change passes the old whole-graph rules. Nothing is released by this change.
