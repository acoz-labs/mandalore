# Plan: say when a signet.db at start is older than the last write served

## Issue

Closes [#502](https://github.com/acoz-labs/mandalore/issues/502). Merge only.

When a server starts on a `signet.db` that lacks the last write it recorded for
that signet, it says so in the log and in `signet_status` health, and otherwise
starts, serves and backs up as now. Nothing in `signet.db` changes.

"Measured" below means macOS, synthetic signets, and the unmodified binaries of
`main` (675cd43c), 4.1.0 and 4.0.2.

### Where the last write is kept

In a new table in `upkeep.db`, `served_writes`, made with `CREATE TABLE IF NOT
EXISTS` when the server starts. It is not a schema step, so `user_version` stays
5 and `server.db` isn't touched. A row holds the slug, the signet ID, the write
ID and its time; a row for a missing write also holds when it was found missing
and the time of the newest save present then.

- A schema step would break a rollback. Measured: with `upkeep.db` at schema 6,
  4.1.0 and 4.0.2 both exit with "upkeep state unavailable".
- The extra table doesn't. Measured: 4.1.0 and 4.0.2 start, save and stop with
  it there, leave its row alone, and the integrity check passes.

### How "lacks that write" is decided

By looking the write ID up in `writes`, never by comparing times. No code deletes
or changes a row there: triggers refuse both, no schema step (canvas removal
included) lifts them, and a droid revert adds writes. Measured: an export and
import keeps every row, in order.

The last write of any kind counts, housekeeping (`via` `system`) included, because
enrolling a client is one of those. If only an enrolment is lost, that client's
saves are refused with `client.unenrolled` (found in plan review; an older defect,
not fixed here), so the loss must be said.

"Newest" always means row order (`rowid`), never time: the clock can move back.
Only the "newest save" shown in the notice leaves `system` writes out. Otherwise a
restored copy with an older schema would show the time of its own upgrade.

### When it is recorded

One loop reads each signet's newest write from the database every second and
writes `upkeep.db` only when it changed, with a last pass at a clean stop. It
reads committed rows, so it can't run ahead of `signet.db`'s commit, and it
covers every path without a hook in any: tools, ingest, adoption, droid,
enrolment and a CLI command beside the server (no page writes to a signet today). A CLI write made while the server
is stopped is picked up at the next start, after the comparison. Changes that add no `writes`
row (queues, vectors, request keys) aren't saves and aren't covered.

The comparison runs first. One transaction stores a missing write's row and the new
starting point together, and recording for a signet begins only once it has
committed. So a locked or failing `upkeep.db` can't let a new write replace the
evidence. The log line comes before that transaction, so an `upkeep.db` that can't be
written doesn't hide the loss.

A pass over all signets waits 250 ms in total for another program's lock on
`upkeep.db`, and ends there; the loop tries again. So a lock delays the start by that
once, not by 5 s for each signet. What the first read of the signet found (when, and
the newest save) is kept for every later try, so the notice never shows a save made
after the start as one the file came with.

- **A kill between the two databases' commits** leaves an older write recorded. It
  is still in `signet.db`, so the next start says nothing.
- **A kill before the missing row is stored:** the next start finds the loss again.

What goes unnoticed:

- a loss made up only of writes from about the last second before a kill. If any
  earlier recorded write is lost too, the notice appears;
- any loss when the record goes too: `upkeep.db` deleted or moved aside, the whole
  `state_dir` restored, or every `-wal` in it deleted after a kill (after `kill -9`
  the reviewer found a first session's rows only in `upkeep.db`'s own WAL);
- an old WAL left beside an older copy ([below](#overlap-with-506)).

### What it costs

Measured over 800 saves at a load average of 14: a save takes 2.9 ms (median);
reading the newest write takes 0.02 ms and recording it 0.08 ms. In the loop, none
of that is in a save. Recording inside each save would add about 0.1 ms and close
the one-second gap, but a save would then wait whenever another process holds
`upkeep.db`'s lock, up to 5 s.

### How the notice ends

By itself, 7 days after it was found, or at once at a start where the missing write
is back. Until then it is a `warn` in a new health check, `last write`, and is
logged at each start. The text names the signet, the time of the last write
recorded, the time of the newest save present and the end date, and says the notice
is expected after a deliberate restore, so an agent doesn't take one for a loss. It
says "write", not "save", for what is missing, so it is also true of an enrolment.
A signet that holds only housekeeping has no newest save, and the text then says it
held no saves.

- **New saves** move the recorded last write on. The missing write keeps its own
  row, so they don't replace the evidence.
- **A second restart** before any new save shows the same notice, with the same
  dates.
- **A second restore** while a notice shows adds a row. Health gives the latest
  in full and says how many earlier ones there are; each ends on its own date.
- **The newer file put back** ends the notice. If saves were made on the older
  copy meanwhile, that file lacks them, so a new notice names the last of those.

### Where else it shows

- **`/healthz`** answers 200 with the body `warn`, as for any other warning check,
  so nothing that goes by the status restarts the server over it.
- **`memory_context` at session start** already has one line naming every check that
  warns and pointing to `signet_status` (`startNotices` in
  `internal/server/creed.go`). `last write` joins that line.
- **No "has recovered" line.** Session starts say that of a check that goes from
  `warn` to `ok` while the server runs. Here it would be false, as the notice ends
  on day 7 with the write still missing, so this check never gives one.

### When it stays silent

- **First start, or `upkeep.db` missing or new:** nothing is recorded to compare.
- **Normal upgrade, and `kill -9`:** the recorded write is still there.
- **Rollback, then upgrade:** the old version adds saves and removes none. It also
  drops the `last write` health row, so no old warning stays while it runs.
- **A renamed signet, or a new signet at an old slug:** rows are kept by slug and
  signet ID together, so neither finds one. Two slugs may serve copies of one
  signet, so the ID alone isn't enough.
- **A removed signet:** nothing looks. If it comes back later as an older copy, the
  notice is right.

### When upkeep.db can't be used

A failure to make, read or write the table never stops a start or a save. It is
logged once and tried again each second. An `upkeep.db` that can't be opened at all
refuses the start today, and still does.

### Overlap with #506

[#506](https://github.com/acoz-labs/mandalore/issues/506) can't use this. Reading
the write ID means opening `signet.db` through SQLite, and that open is what
applies and deletes the old WAL. It needs to know which file a WAL belongs to, for
`server.db` and `upkeep.db` too.

An old WAL still beside an older copy also limits this change. Three outcomes were
measured, here and in the plan review: every save came back, so silence is right;
the start was refused; or it started on a malformed mix that held the last write,
and its `database check` failed. The docs promise no notice for any of them; that
stays with #506.

## Files that change

- **The comparison, the loop and the health task**: new
  `internal/server/last_write.go`.
- **Start and stop** (`internal/server/server.go`): compare before any loop or
  request, start the recording loop, and make the last pass after the final
  upload and before the databases close.
- **Upkeep** (`internal/server/upkeep.go`): the `last write` task for each signet,
  every minute and at every start, listed in `checks()` so `dropStale` keeps its
  row.
- **Session start** (`internal/server/creed.go`): no recovered line for this check.
- **What a new `upkeep.db` rebuilds**: the advice in `internal/server/livefiles.go`,
  `internal/server/server.go` and twice in `docs/server.md` says it rebuilds what
  the old one held. Each now excepts the record of the last write. So do the same
  claim in `docs/design/3.0/10-upkeep.md` and a comment in
  `internal/server/config.go`. Tests that quote the advice change with it.
- **Tests**: new `internal/server/last_write_test.go`, with names starting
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

1. The end-to-end tests for an older copy, a deleted WAL and a lost enrolment,
   failing on `main`.
2. The table, the comparison and the recording loop.
3. The health check and the notice's end.
4. The no-notice and `upkeep.db` failure tests.
5. The docs, both parts.

## Risks

- **A false notice** would teach people to ignore it. The ID lookup, the order
  (compare, then record) and one test per silent case guard against that.
- **A notice nobody reads in 7 days** ends. The log keeps it.
- **`/healthz`'s body says `warn`** for up to 7 days after a deliberate restore. Its
  status stays 200.
- **A read every second** could hold a WAL (#446). It is one short indexed read,
  as the backup loop already makes, and the existing WAL-bound tests must pass.
- **Changed files under a running server (#451):** a read the guard refuses is
  skipped and the last recorded write stays.
- **Privacy:** the notice holds the slug and times, no content and no path.

## Proof

Through a started server, saving over MCP.

- **Notice:** an older copy put back, a WAL deleted while stopped, and a loss of only
  a client's enrolment. A clean stop leaves no WAL (measured), so the deleted-WAL
  test leaves the files as a kill does and first checks that the database file
  alone lacks the last write. Each checks the log and the health text; the first two
  also that a save and a backup still work, and that the start leaves the rows in
  `writes` as they were.
- **Where it shows:** while the notice stands, `/healthz` answers 200 with `warn`, a
  session start's `memory_context` names `last write` among the warning checks, and
  the `signet_status` text says it is expected after a deliberate restore.
- **Silent, with the record checked first.** After a kill, a schema upgrade, a
  renamed signet and a new signet at an old slug, the test reads the row and finds
  the write that was newest at the stop. Where that can't hold:
  - first start, and `upkeep.db` missing or new: no row before the start, and the
    newest write recorded after it;
  - rollback: the row names an older write that is present, not the newest;
  - removed signet: its row is unchanged after a start without it.
- **The end:** new saves, a second restart, a second restore, the newer file back
  with and without saves in between, and day 7. The day-7 test ends the notice while
  the server runs, after a session start reported it, and the next session start has
  no recovered line.
- **Every path is recorded:** a write from a tool, pushed adoption, the droid, an enrolment and a CLI command beside the server.
- **Order:** with the clock moved back an hour, a new save is still recorded.
- **Failures:** the table can't be read, can't be written, and is locked at the
  start; starts and saves succeed, and the evidence is still there afterwards.
- **Planted breaks**, one at a time: record before comparing; never record; never
  compare; no last pass at a clean stop; go on recording when storing the missing
  row fails; compare by time, row number or row count; choose the newest by time; leave `system` writes out of
  the record; drop the slug or the ID from the key; let a new save or a second
  restart end the notice; leave the check out of `checks()`; `fail` for `warn`; never
  end the notice; allow the recovered line.
- **By hand, on real binaries:** `kill -9`, then 4.1.0 and 4.0.2 on the new state
  and back. `server status` also runs on an `upkeep.db` without the table. The
  verifier repeats the older copy and the deleted WAL this way.

## Rollback

Revert the merge. Older versions ignore the table, and nothing else is stored. A
later version that wants it as a schema step must allow for the table being there
already.
