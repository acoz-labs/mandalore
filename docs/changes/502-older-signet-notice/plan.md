# Plan: say when a signet.db at start is older than the last save served

## Issue

Closes [#502](https://github.com/acoz-labs/mandalore/issues/502). Merge only.

When a server starts on a `signet.db` that lacks the last save it recorded for
that signet, it says so in the log and in `signet_status` health, and otherwise
starts, serves and backs up as now. Nothing in `signet.db` changes.

"Measured" below means macOS, synthetic signets, and the unmodified binaries of
`main` (675cd43c), 4.1.0 and 4.0.2.

### Where the last save is kept

In a new table in `upkeep.db`, `served_saves`, made with `CREATE TABLE IF NOT
EXISTS` when the server starts. It is not a schema step, so `user_version` stays
5 and `server.db` isn't touched. A row holds the slug, the signet ID, the write
ID and its time; a row for a missing save also holds when it was found missing
and the time of the newest save present then.

- A schema step would break a rollback. Measured: with `upkeep.db` at schema 6,
  4.1.0 and 4.0.2 both exit with "upkeep state unavailable".
- The extra table doesn't. Measured: 4.1.0 and 4.0.2 start, save and stop with
  it there, leave its row alone, and the integrity check passes.

### How "lacks that save" is decided

By looking the write ID up in `writes`, never by comparing times. No code deletes
or changes a row there: triggers refuse both, no schema step (canvas removal
included) lifts them, and a droid revert adds writes. Measured: an export and
import keeps every row, in order.

Writes made `via` `system` (a signet's creation, device enrolment, the blob
sweep, schema steps) don't count, neither as the last save nor as the newest
present. Otherwise restoring a copy with an older schema would show the time of
its own upgrade as the newest save.

### When it is recorded

One loop reads each signet's newest save from the database every second and
writes `upkeep.db` only when it changed, with a last pass at a clean stop. It
reads committed rows, so it can't run ahead of `signet.db`'s commit, and it
covers every path without a hook in any: tools, pages, ingest, adoption, droid,
and a CLI command beside the server. A CLI write made while the server is stopped
is picked up at the next start, after the comparison. Changes that add no `writes`
row (queues, vectors, request keys) aren't saves and aren't covered.

- **A kill between the two** leaves an older save recorded. It is still in the
  database, so the next start says nothing.
- **What goes unnoticed:** a loss made up only of saves from about the last second
  before a kill. If any earlier recorded save is lost too, the notice appears.

### What it costs

Measured over 800 saves at a load average of 14: a save takes 2.9 ms (median);
reading the newest write takes 0.02 ms and recording it 0.08 ms. In the loop, none
of that is in a save. Recording inside each save would add about 0.1 ms and close
the one-second gap, but a save would then wait whenever another process holds
`upkeep.db`'s lock, up to 5 s.

### How the notice ends

By itself, 7 days after it was found, or at once at a start where the missing save
is back. Until then it is a `warn` in a new health check, `last save`, and is
logged at each start. The text gives its end date.

- **New saves** move the recorded last save on. The missing save keeps its own
  row, so they don't replace the evidence.
- **A second restart** before any new save shows the same notice, with the same
  dates.
- **A second restore** while a notice shows adds a row. Health gives the latest
  in full and says how many earlier ones there are; each ends on its own date.
- **The newer file put back** ends the notice. If saves were made on the older
  copy meanwhile, that file lacks them, so a new notice names the last of those.

### When it stays silent

- **First start, or `upkeep.db` missing or new:** nothing is recorded to compare.
- **Normal upgrade, and `kill -9`:** the recorded save is still there.
- **Rollback, then upgrade:** the old version adds saves and removes none. It also
  drops the `last save` health row, so no old warning stays while it runs.
- **A renamed signet, or a new signet at an old slug:** rows are kept by slug and
  signet ID together, so neither finds one. Two slugs may serve copies of one
  signet, so the ID alone isn't enough.
- **A removed signet:** nothing looks. If it comes back later as an older copy, the
  notice is right.

### When upkeep.db can't be used

A failure to make, read or write the table never stops a start or a save. It is
logged once and tried again each second. Nothing is recorded for a signet until
its comparison has succeeded, so a failed read can't overwrite the evidence. An
`upkeep.db` that can't be opened at all refuses the start today, and still does.

### Overlap with #506

[#506](https://github.com/acoz-labs/mandalore/issues/506) can't use this. Reading
the write ID means opening `signet.db` through SQLite, and that open is what
applies and deletes the old WAL. It needs to know which file a WAL belongs to, for
`server.db` and `upkeep.db` too.

It also limits this change. Measured: with a killed server's WAL still beside an
older copy, the start mixed the two files. The result held the last save, so this
notice would stay silent, but it was malformed, and the `database check` at that
start failed.

## Files that change

- **The comparison, the loop and the health task**: new
  `internal/server/last_save.go`.
- **Start and stop** (`internal/server/server.go`): compare before any loop or
  request, start the recording loop, and make the last pass after the final
  upload and before the databases close.
- **Upkeep** (`internal/server/upkeep.go`): the `last save` task for each signet,
  every minute and at every start.
- **Tests**: new `internal/server/last_save_test.go`, with names starting
  `TestLast` so they run in the `^Test[LM]` race step.
- **Docs**: `docs/server.md` (the health table, `state_dir`, what to do about the
  notice, and that it is expected after a restore), `docs/design/3.0/10-upkeep.md`,
  `docs/releases/unreleased.md`, and a lesson in `docs/repository.md`.
- **Docs, from the issue's second comment**: the Qwen3 bullet in `docs/server.md`
  and `docs/releases/4.1.0.md`, with the same words in both: the first start drops
  the tagged rows, keeps the untagged ones, and queues every item that has no Qwen3
  vector and isn't already waiting; Qwen3 then embeds what is queued, after which
  every item has a Qwen3 vector.

That wording differs a little from the comment's. Measured on 4.0.2: an item with
both kinds of row isn't queued again, as its untagged row still waits. An item that
already has a Qwen3 vector isn't queued either. The queue emptied with a Qwen3
vector for 9 of 9 items.

## Order of work

1. The end-to-end tests for an older copy and a deleted WAL, failing on `main`.
2. The table, the comparison and the recording loop.
3. The health check and the notice's end.
4. The no-notice and `upkeep.db` failure tests.
5. The docs, both parts.

## Risks

- **A false notice** would teach people to ignore it. The ID lookup, the order
  (compare, then record) and one test per silent case guard against that.
- **A notice nobody reads in 7 days** ends. The log keeps it.
- **`/healthz` says `warn`** for up to 7 days after a deliberate restore.
- **A read every second** could hold a WAL (#446). It is one short indexed read,
  as the backup loop already makes, and the existing WAL-bound tests must pass.
- **Changed files under a running server (#451):** a read the guard refuses is
  skipped and the last recorded save stays.
- **Privacy:** the notice holds the slug and times, no content and no path.

## Proof

Through a started server, saving over MCP. Every test that expects silence first
reads the recorded save from `upkeep.db` and checks it is the newest one.

- **Notice:** an older copy put back, and a WAL deleted while stopped. A clean stop
  leaves no WAL (measured), so the second test leaves the files as a kill does and
  first checks that the database file alone lacks the last save. Both check the
  log, the health text, that a save and a backup still work, and that the start
  leaves the rows in `writes` as they were.
- **Silent:** first start, `upkeep.db` missing, `upkeep.db` new, a schema upgrade, a
  kill, saves the loop never recorded (a rollback), a renamed signet, a removed
  signet, and a new signet at an old slug.
- **The end:** new saves, a second restart, a second restore, the newer file back
  with and without saves in between, and day 7.
- **Failures:** the table can't be read, and can't be written; starts and saves
  succeed, and the evidence is still there afterwards.
- **Planted breaks**, one at a time: record before comparing, compare by time, drop
  the slug or the ID from the key, let a new save replace the missing row.
- **By hand, on real binaries:** `kill -9`, then 4.1.0 and 4.0.2 on the new state
  and back. The verifier repeats the older copy and the deleted WAL this way.

## Rollback

Revert the merge. Older versions ignore the table, and nothing else is stored. A
later version that wants it as a schema step must allow for the table being there
already.
