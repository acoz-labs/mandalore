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
     one `system` write, exactly as an owner's removal through
     `puck_save` would, and advance `puck_sequences`. History stays
     append-only; nothing in it is deleted or rewritten.
  2. Delete the derived to-do rows: `search_items` of class `todo` (with
     their `search_fts` entries, by FTS5's `delete` command, as
     `unindex` does), their `embeddings` and `embed_queue` rows, and
     `item_ids` rows of type `todo`. Search is rebuilt from history, so
     nothing is lost.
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

- Design notes: README (words table and areas), 01 data model, 05 MCP
  surface (tool count and tables), 07 pucks and holotable, 11, 12, 13 build
  plan, and 02 and 06 where they mention to-dos. Each removes to-dos and
  records the removal and why in one line.
- `docs/server.md`, `docs/interface.md`, the 3.0.0 release-notes draft,
  and every tool count anywhere (swept with `git grep -P`).
- `docs/repository.md`: lessons from this job, if any.
- Historical plans under `docs/changes/` stay as records.

## Order of work

1. Step 7 and the frozen step-1 list; the upgrade test (Proof 2) against
   it; the rollback helper so existing upgrade tests pass.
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
  appended removal; the page and `puck_render` already skip removed
  blocks. `get` on the puck still lists the removed block with type
  `todos`, as it lists any removed block.
- **A pre-release step-6 export can't be imported.** It is refused whole,
  as an archive from any schema with different tables is. The owner
  upgrades the signet first, then exports again. Recorded in the 3.0.0
  draft for pre-release users.
- **A binary from before this PR** refuses a step-7 signet (newer
  schema), as for any step. The upgrade writes `signet.db.pre-v7-<time>`
  first.
- **Step numbering.** Another job may also take a step; the number is
  checked against main before review and again at merge.
- **Backup drill across the upgrade.** A restored point from before the
  upgrade still has the to-do tables; the drill compares only the tables in
  its map, so they're ignored. Checked by the backup tests.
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
   `seedRecords` covers, plus to-dos with several versions, a live `todos`
   block, `todo` search rows with embeddings and queue entries, and
   `item_ids` rows. Before the upgrade the test counts and hashes every
   table's rows. After reopening (step 7 runs): the to-do tables, indexes
   and triggers are gone from `sqlite_schema`; the `todos` block's current
   version is removed and that is the only new history (one write, one
   block version, its `puck_sequences` advance); no `todo` search, embedding,
   queue or `item_ids` row remains; every other table is unchanged, row
   for row; `CheckDB` passes. Mutation: step 7 without the block
   retirement, or without the derived-row cleanup, fails it.
3. **No write path produces a to-do row** (requester's item). One test
   drives every write path on a fresh signet: every write tool including
   `puck_save` (a `todos` block attempt refused), page edits (`html`,
   `elements` and a `tick` op, refused), `droid_report` for each job type,
   `migrate from-2x` on the 2.x fixture, import of an export, and a full
   search rebuild. It then asserts no `puck_blocks` row of type `todos`
   and no `search_items` row of class `todo` exists. A second case imports
   a step-7 archive with a live `todos` block and is refused. Mutation:
   `todos` restored in `blockTypes` (the block save succeeds and the
   assertion fails), and the database-check rule removed (the import
   succeeds), each shown failing.
4. **Migration still passes.** `migrate from-2x` and `migrate verify` on
   the existing 2.x fixtures (their tests in `bin/ci`, and one manual run
   with output in the PR).
5. **Checks.** `bin/ci` (host form if the container lacks a TTY), `bin/sdlc
   check`, `govulncheck`, receipt runs with `GOFLAGS=-count=1`. No new
   wall-clock bound outside `bin/ci`'s plain step. A fresh-context
   attacker pass looks for a leftover query on a dropped table, an old
   signet with to-do rows, and an export or import carrying them; its
   findings and fixes go in the PR.

## Rollback

Revert the PR before 3.0.0 ships. A signet already upgraded to step 7
can't be opened by the reverted binary (newer schema): restore the
`signet.db.pre-v7-<time>` snapshot the upgrade wrote, which loses any
writes made since. 3.0 is unreleased, so only pre-release signets are
affected. After 3.0.0, to-dos would come back only as a new feature with a
new step.
