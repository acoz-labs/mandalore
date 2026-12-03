# Plan: remove to-dos from 3.0 before 3.0.0

## Issue

Refs #366. The owner decided to-dos are not part of Mandalore 3.0: a
bounty is a long-lived topic with no lifecycle, a to-do exists to reach a
finished state, and a task list without dates or reminders blurs what the
product is. Where a bounty stands stays in its project-state record and
journal. Nothing has been released with to-dos, so removing them now
breaks no user.

This PR removes every way to create, read, show or find a to-do, and adds
schema step 7, which drops the to-do tables. The requester accepted step
7 (case-mandalore-2 gets the number from the lead before code review
ends). Pre-release signets that hold to-do rows upgrade cleanly; their
other items and history don't change.

## Files that change

**Schema** (`internal/signetdb/schema.go`, `signetdb.go`, `ids.go`).

- New step 7, `schemaDropTodos`, appended to `Kind.Steps`. In one
  transaction, in this order:
  1. Retire any `todos` puck block that isn't removed: append a removal
     version (`removed = 1`, same position, the puck's next `seq`) under
     one write, exactly as an owner's removal through `puck_save` would,
     and advance `puck_sequences` once per puck. A block already removed
     gets nothing. The write is recorded only when there is a block to
     retire, with the provenance `systemRecord` uses
     (`internal/memory/sqlite.go`): device `server_device_id` from
     `signet_meta`, actor `SystemActor`, `via = 'system'`. History stays
     append-only; nothing in it is deleted or rewritten.
  2. Delete the derived to-do rows: `search_items` of class `todo` (with
     their `search_fts` entries, by FTS5's `delete` command, as
     `unindex` does), their `embeddings` and `embed_queue` rows, and
     `item_ids` rows of type `todo`. Search is rebuilt from history, so
     nothing is lost. Also `todo_save`'s stored receipts (`requests` rows
     of tool `todo`), found by the attacker pass: without the `Todo`
     receipt field they no longer decode, so a client reusing such a
     request_id within the 30-day retention would get a decode error
     instead of a save. `requests` is operational and pruned by delete.
  3. Drop the to-do tables' triggers explicitly (`todos_no_update`,
     `todos_no_delete`, `todos_no_replace` and the same three on
     `todo_versions`), then their indexes (`todos_by_scope`,
     `todo_versions_by_todo`), then `todo_versions`, then `todos`.
     Nothing else references either table.
- Steps 1–6 stay byte for byte. Step 1 reads `historyTables`, so that list
  is frozen as step 1's list (`historyTablesV1`, unchanged, still naming
  `todos` and `todo_versions`); `HistoryTables()` returns the current
  schema's history tables, without them. `guardedTables` stays step 1's.
- **The CHECK constraints stay as they are.** `puck_blocks.type` still
  admits `'todos'` and `search_items.class` still admits `'todo'`. Changing
  a CHECK in SQLite means rebuilding the table: `puck_blocks` is a history
  table with append-only triggers, a key guard and foreign keys from
  `block_versions` and `board_files`, and `search_items` is the external
  content of `search_fts`. A rebuild risks the history for no change in
  behaviour, since no write path produces either value (the code refuses
  them, and the database check refuses a live `todos` block, below). A
  retired `todos` block from a pre-release signet still needs `'todos'`
  admitted, or its history row couldn't exist.
- `ids.go` drops the `todo` and `tv` ID prefixes.

**Database check** (`internal/memory/item_checks.go`). The two to-do rules
go. A new rule: a `todos` block whose current version isn't removed. It
runs in `CheckDB`, import and `migrate verify`, so an archive or damaged
file carrying a live `todos` block is refused, not resurrected.

**Memory service** (`internal/memory`). Delete `todos.go` (save, get,
receipts). Remove `OpenTodos`, `TickTodo`, `Todo` and `StaleTodoError`
from `page.go`; `SearchTodos`, `ListTodos` and `TodoHit` from `search4.go`;
the `Todo` receipt from `idempotency.go`; `todos` from `blockTypes` and
its case in `pucks.go` (a new `todos` block is then refused with
`input.invalid` by the existing type check; the message and schema
description list html, record and board); the `todo` arm of the
`item_ids` rebuild in `sqlite.go`.

**Search index** (`internal/searchindex`). Remove `ClassTodo`, its rebuild
entry, `todoItems`, `SQLTodoItem` and `IndexTodo`.

**Server** (`internal/server`). Remove `todo_save` (registration, write
lists, description, input and receipt types, handler); the `todo` class
and `state` filter from `search`; the `todo` type from `get`; `todos` from
`bounty_prime`'s result; the `todos` block from the page model, its live
event and the page edit's `tick` op (an unknown op is refused as today).
`signet_status` has no to-do parts (checked: nothing in its output reads
to-dos); the sweep confirms it.

**Puck page** (`internal/holotable`). Remove the `Todos` field, the
template branch, `renderTodos`, the tick handler and the `todos` live
listener in `page.js`, and the `.todos` styles.

**Backup drill** (`internal/backup/drill.go`). Remove `todos` and
`todo_versions` from the history map; its test checks the map against
`HistoryTables()`.

**The Creed** (`internal/creed`). Remove `todo_save` from `Tools()` and
from `creed.md`'s text; raise `Version` to 8 and record version 8 in the
Creed test's `dutiesByVersion` (the duty list is unchanged, so its entry
equals 7's).

**Droid.** No job type, findability input or organisation-audit rule
reads to-dos (swept: `internal/droid` and the server's droid code name
none). `bounty_prime`, which droids read, loses its `todos` list above.

**Export and import** (`internal/portable`). No code change. Export
carries the schema's tables, so an export at step 7 has no to-do tables.
Import builds the new signet at step 7 and refuses an archive whose tables
aren't that schema's, so a step-6 archive (which carries `todos`) is
refused rather than resurrected. A step-7 archive carrying a live `todos`
block fails the new database-check rule.

**Tests.** Remove or rewrite every to-do test (`items4_test.go` in memory
and server, `pages_test.go`, `edits_deadline_test.go`,
`edits_reply_test.go` where they tick, `pucks_test.go`,
`query_plan_test.go`'s to-do plans, `write_scaling_test.go`'s seed,
`creed_test.go`). Tests whose subject is the page edit deadline or reply
bounds keep their subject and switch to an `html` or `board` edit.
`schema_upgrade_test.go`'s rollback helper recreates the to-do tables
(step 1's own SQL fragments, triggers and guards) when it rolls a signet
back below step 7, so the earlier steps' upgrade tests keep running.

**Docs.**

- Design notes: README (words table and areas), 01 data model, 02
  retrieval, 03 history and portability (its list of version chains), 05
  MCP surface (tool count and tables), 06 Creed, 07 pucks and holotable,
  and 13 build plan. Each removes to-dos and records the removal and why
  in one line. Notes 11 and 12 don't mention to-dos (`git grep -P`), so
  they don't change; the sweep reruns before review.
- `docs/server.md`, `docs/interface.md`, the 3.0.0 release-notes draft,
  and every tool count anywhere (swept with `git grep -P`).
- `docs/repository.md`: lessons from this job, if any.
- Historical plans under `docs/changes/` stay as records.

## Order of work

1. Step 7 and the frozen step-1 list; the upgrade test (Proof 2) and the
   backup drill test (Proof 6) against it; the rollback helper so existing
   upgrade tests pass.
2. Remove the memory, search-index, server and page code, and the Creed
   entries; fix or remove tests; add the database-check rule.
3. The acceptance tests (Proof 1 and 3) and their mutation runs.
4. Docs sweep and tool counts.
5. `bin/ci`, `migrate from-2x` and `migrate verify` on the 2.x fixtures,
   `govulncheck`.
6. Simplify, self-review against `REVIEW.md`, then a fresh-context
   attacker pass (Proof 5); fix what it finds; mark the PR ready.

## Risks

- **A dropped table still queried.** Any leftover query fails at run time,
  not at build. Mitigation: `git grep -P '\btodos?\b|todo_'` over `internal`
  must find only step 1's table SQL, its frozen list, step 3's index SQL,
  step 7, the CHECK text and the rollback helper; the attacker pass looks
  for the rest.
- **A pre-release signet with a `todos` block.** Covered by step 7's
  appended removal; the page, `puck_render` and `get` on the puck show
  live blocks only, so the retired block doesn't appear.
- **A pre-release step-6 export can't be imported.** It is refused whole,
  as an archive from any schema with different tables is, with the
  generic "the archive's tables aren't this schema's exported tables".
  The 3.0.0 draft gives pre-release users the remedy in these words: "An
  export made by a 3.0 pre-release build before schema step 7 can't be
  imported. Upgrade the signet with this release (its first start does
  it), then export it again."
- **A binary from before this PR** refuses a step-7 signet (newer
  schema), as for any step. The upgrade writes `signet.db.pre-v7-<time>`
  first.
- **Step numbering.** Another job may also take a step; the number is
  checked against main before review and again at merge.
- **Backup drill across the upgrade.** Probed on `main` with step 6 as
  the stand-in (the mechanism is the same for any step): a backup point
  shipped at schema 5, then the live signet upgraded to 6 by a writable
  open. Until the server ships again, the drill restores the old point
  and fails: `memory.CheckDB` opens the restored copy read-only, which
  refuses an older schema ("signet schema 5; this binary reads 6 only
  after upgrading it…"), so the drill's health goes to `fail`. The
  server's shipper starts after the upgrade, sees the file changed outside
  it and starts a new generation from a snapshot at the new schema. Its
  first poll and upload, with no write needed, clear it: the next drill
  restores that snapshot and passes, and stays passing after later
  writes. So the failure lasts only from the upgrade to the first upload
  after start, and only pre-release signets take it. A backup test
  (Proof 6) pins this for step 7.
- **Race-run time.** Removing tests only shortens `internal/server`'s run;
  new tests are single-goroutine and add no server where one isn't
  needed.

## Proof

1. **Nothing to-do is served.** A server test lists the served tools
   (`tools/list` on a write connection and a read-only one), reads the
   Creed (`creed_get` and `creed.Tools()`, `creed.md` as served), and
   finds no tool, class or text naming a to-do; `search` with `in:
   ["todo"]` and `get` with `type: "todo"` are refused with
   `input.invalid`; `puck_save` with a new `todos` block is refused with
   `input.invalid`. Mutation: with `todo_save`'s registration or
   `blockTypes`' `todos` entry restored (`go test -overlay`), the test
   fails; output in the PR.
2. **Upgrade from step 6.** A signet at step 6 seeded with every row kind
   `seedRecords` covers, plus to-dos with several versions, `todo` search
   rows with embeddings and queue entries, `item_ids` rows, `requests`
   rows holding stored `todo_save` receipts, and these `todos` blocks:
   two live on one puck and one on another, and one block already
   removed. Before
   the upgrade the test counts and hashes every table's rows. After
   reopening (step 7 runs): the to-do tables, indexes and triggers are
   gone from `sqlite_schema`; each live `todos` block's current version is
   removed, and that is the only new history: one write, one removal
   version per live block, none for the removed block, and one
   `puck_sequences` advance per puck. No `todo` search, embedding, queue
   `item_ids` or `todo_save` receipt row remains; every other row is
   unchanged; `CheckDB` passes. A second case upgrades a step-6
   signet with no live `todos` block and finds no new write at all.
   Mutations, each shown failing: step 7 without the block retirement;
   without the derived-row cleanup; retiring every `todos` block, removed
   or not; advancing the sequence once per block rather than per puck.
3. **No write path produces a to-do row** (requester's item). Three
   tests, by where each write path can run, each asserting at the end no
   `puck_blocks` row of type `todos` that isn't removed and no
   `search_items` row of class `todo`:
   - `TestNoWritePathMakesATodo` (server): every write tool, including a
     `puck_save` with a `todos` block (refused), then a claim and a
     `droid_report` for every job type in `droid.Types()`, then a full
     search rebuild. The write tools come from the server, not a list in
     the test: it reads `tools/list` on a write connection and on a droid
     connection, keeps each tool the server's own write list (`isWrite`)
     marks as writing, and fails unless it drove every one, so a new write
     tool fails the test until it is covered. The calls come from
     `everyToolCall`, the table `TestEveryToolAnswersWithTheEmbedderDown`
     already kept of every served tool, moved into a helper both share.
   - `TestNoPageEditMakesATodo` (server): an `html` edit is written and a
     `tick` op is refused with 400.
   - `TestNoMigrationOrImportMakesATodo` (portable): `migrate from-2x` on
     the 2.x fixture, an export of it and its import (whose search
     rebuild runs); then a signet with a live `todos` block planted
     exports, and its import is refused.

   Mutations, each shown failing: `todos` restored in `blockTypes` (the
   block save succeeds and the row assertion fails); the database-check
   rule removed (the import succeeds); one tool dropped from the driven
   set (the coverage assertion fails).
4. **Migration still passes.** `migrate from-2x` and `migrate verify` on
   the existing 2.x fixtures (their tests in `bin/ci`, and one manual run
   with output in the PR).
5. **Checks.** `bin/ci` (host form if the container lacks a TTY), `bin/sdlc
   check`, `govulncheck`, receipt runs with `GOFLAGS=-count=1`. No new
   wall-clock bound outside `bin/ci`'s plain step. A fresh-context
   attacker pass looks for a leftover query on a dropped table, an old
   signet with to-do rows, and an export or import carrying them; its
   findings and fixes go in the PR.
6. **Backup drill across step 7** (`internal/backup`). A backup point
   shipped at step 6 with to-do rows; the live signet upgraded to 7. The
   test asserts what the probe found: the drill fails with the
   older-schema error until the shipper restarts, then the first poll and
   upload start a new generation and the drill passes.

## Rollback

Revert the PR before 3.0.0 ships. A signet already upgraded to step 7
can't be opened by the reverted binary (newer schema): restore the
`signet.db.pre-v7-<time>` snapshot the upgrade wrote, which loses any
writes made since. 3.0 is unreleased, so only pre-release signets are
affected. After 3.0.0, to-dos would come back only as a new feature with a
new step.
