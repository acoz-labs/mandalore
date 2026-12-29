# Plan: a refused start names the right database and says where the saves are

## Issue

Closes #501, following the rulings in its comments (2026-12-28). A start
refused because a database's files changed names that database, says saves are
kept only when they are, and gives the next step.

Reproduced on `main` (e8a62fdd) with the unmodified binary and a separate
process deleting the file: `server.db`'s WAL deleted during its upgrade gives
"signet a: client device registry unreadable". A deleted, moved or replaced
`signet.db` says "the saves made before are kept".

**Cause of the first.** The upgrade's writer notices the change when it closes
(`SetWriteWait`), but nothing returns it. The next new connection to
`server.db`, the device query in `openSignet`, is refused, and that refusal is
replaced by the registry text.

## Files that change

- **Database opening** (`internal/sqlstore/sqlstore.go`): replacing the writer,
  and an open that fails, return the file change already recorded instead of
  dropping it. SQLite's error stays as the cause, never in the text.
- **Refusal wording** (`internal/server/server.go`): the sentences below. The
  `startupError` comment, which says a start can't give them for `server.db` or
  `upkeep.db`, is corrected. `openUpkeep` lets a change reported by replacing
  the writer through.
- **Signet opening** (`internal/server/signet.go`): a recorded file change
  outranks a schema step's error. The three registry errors name `server.db`.
- **`mandalore adopt`** (`internal/server/adopt.go`): its own words. It is the
  only command that shares the start's wording.
- **Running server's advice** (`internal/server/livefiles.go`): the advice for a
  changed WAL or -shm gains the exception about another program.
- **Tests**: `internal/server/livefiles_unarmed_test.go` and
  `internal/sqlstore/conns_test.go`. Existing assertions of "kept" change only
  where the rulings make them wrong.
- **Docs**: `docs/server.md` (wording and recovery steps),
  `docs/releases/unreleased.md`, and the lessons in `docs/repository.md`. The
  4.0.2 and 4.1.0 notes are history and stay.

### What each message says

Each names the database and every change, gives the next step, and points to
`docs/server.md`. Where a restart does harm (next section), it says to stop the
server first, as a service may be restarting it: a replaced `signet.db` or
`server.db`, and a deleted or moved `server.db`.

- **WAL or -shm deleted or replaced, in any mix, database file untouched** (a
  moved WAL reads as deleted): the saves made before are kept, unless another
  program had the database open. Keep other programs off the files, then start
  again.
- **Database deleted, whatever else changed:** its records went with the file.
  Don't start again yet: move any leftover -wal and -shm aside, then restore a
  backup if you have one. If the file was moved to another disk, put it back.
- **Database moved:** put it back together with its -wal, which may still be at
  the original path, before you start again.
- **Database moved and its WAL changed too:** the same step, but no claim that
  saves are kept or are in the moved file. Any that were only in the -wal may be
  lost.
- **Database replaced:** the saves made before may be in the file that was
  replaced, if it still exists. Don't start again until that file is back with
  its -wal, or a backup is restored. "May be", because of #505.
- **Database replaced and its WAL changed too:** the same step, with no
  statement of where the saves are.
- **`upkeep.db` deleted, moved or replaced:** it holds only the server's
  bookkeeping, which a new file rebuilds. Move what is left of it aside and
  start. It isn't backed up, so no backup is mentioned.
- **`server.db` can't be read, with no change recorded:** if it is moved or
  deleted before the first device query, no connection is live and there is no
  evidence of a change. The message says that `server.db`'s client device
  registry can't be read, and claims no change. It adds: if the file was moved
  or deleted, stop the server first, then put it back or restore a backup if you
  have one, as a start without it can make a new, empty one.

`mandalore backup restore` takes a signet's slug or `server`, so a backup can be
restored for `signet.db` and `server.db`.

### What the next start does

The agent `mandalore server install-launchd` writes has `KeepAlive` set to true,
with no condition on the exit status, so launchd starts a refused server again,
by default within about 10 seconds. The Docker example's `--restart
unless-stopped` does the same. Measured on `main` with saves only in the -wal:

- **`signet.db` deleted or moved:** refuses ("cannot open its database"), creates
  nothing and leaves the -wal alone. No harm.
- **`signet.db` replaced by another signet's file:** applies the old -wal to the
  new file, deletes that -wal, then refuses ("identity does not match").
- **`signet.db` replaced by an older copy of itself:** applies and deletes the
  old -wal, then serves.
- **`server.db` deleted or moved, its -wal or -shm still at the path:** refuses
  ("server state unavailable"), creates nothing and leaves the -wal alone. A
  moved `server.db` with saves only in its -wal is therefore still recoverable.
- **`server.db` deleted or moved, no -wal or -shm at the path:** creates an empty
  `server.db` and serves.
- **`server.db` replaced:** applies and deletes the old -wal, then serves.

### A crash-left WAL: two cases

- **Deleted before the server's first guarded open of that database** (while
  stopped, during the read-only identity check, or as that open begins): its
  saves are gone. There is no refusal: the server starts without them, as today.
- **Deleted while one of the server's connections holds it**, the upgrade and
  its pre-upgrade copy included: the saves are kept and the start is refused.
  Deleted just before the copy opens, the refusal today is the plain "server
  state unavailable" or "cannot open its database"; it will carry the change.
- **The code can tell them apart for a refusal.** The guard reports a WAL only
  if a live connection recorded it, so "kept" never appears for the first case
  alone. One combination of both is under "Not covered".

### Recovery steps for `docs/server.md`

1. Stop the service, so nothing restarts the server. For the installed agent:
   `launchctl bootout gui/$(id -u)/dev.acoz.mandalore.server`, or its own label;
   for Docker, `docker stop`. Close every program using the database. Copy every
   file first: the database, -wal, -shm, any moved or replaced file, and any
   pre-upgrade copy (`*.pre-v*`).
2. **Choose.** Use the backup (step 4) if the old file is gone, if the server has
   started since the refusal on a replaced file, or if step 3's check fails.
   Otherwise use step 3.
3. **Old or moved file.** Move the new file aside, if there is one. Put the old
   file back **with** its -wal: the one that moved with it, or else the one still
   at the path. Move the -shm aside; SQLite rebuilds it. Run an integrity check
   on a copy of the pair.
4. **Backup.** Move the file at the path and any leftover -wal and -shm aside,
   never deleting them, then put the restored file at the path.
5. Start the service.

- **Has the server started since?** Under a service that restarts it, assume so
  unless its log shows otherwise: the refusal is the last line, with no earlier
  copy of it from the same incident. A server that is running, or a -wal that is
  no longer at the path though nobody moved it, also means yes.
- **Why the check alone isn't enough:** after such a start the -wal is gone, and
  the old file alone passes the check with saves missing (measured: 3 of 6).
- **No backup, and the server has started since:** the old file still has what
  was in it before the crash. The docs promise only that.
- A start after `server.db` was deleted or moved may have made an empty one.
  That one is moved aside with its own -wal and -shm.
- After a deletion during an upgrade, the pre-upgrade copy may hold the records.

### Who receives the new error

No caller restores a copy, removes a database or retries an upgrade. Each closes
and returns.

- **Replacing the writer, `server.db`:** the start is refused today at the device
  query, as every configuration has a signet and the guard refuses each new
  connection after a change. It is now refused earlier, by name.
- **Replacing the writer, signets** (the server's two opens, `OpenCLISignet`):
  refused today at the next read.
- **Replacing the writer, `upkeep.db`:** the server starts today and takes saves,
  with its `database files` check failing. That stays.
- **A failed open** (server start, `adopt`, bookmark import, upkeep revert, OAuth
  and owner admin, `backup drill`, create, import, 2.x migration): it already
  failed. Only the error's text changes.
- **Shutdown:** `Close` and its order of closes aren't changed.

## Order of work

1. Failing end-to-end tests for `server.db`'s WAL deleted during its upgrade and
   just before the pre-upgrade copy, for `server.db` moved before the device
   query, and for `signet.db` deleted, moved and replaced.
2. The storage change, then the wording, then `adopt` and the running message.
3. The recovery steps in `docs/server.md`, with the tests that follow them.
4. Release note, lessons, simplify, and a self-review with the risky-change
   security pass.

## Risks

- **An error returned after the upgrade has committed** must not cause a
  rollback, a restore or a second upgrade. Nothing above reacts that way. A test
  checks that the refused start leaves the new schema and exactly one
  pre-upgrade copy, and that the next start adds none.
- **A start that works today failing.** Tests keep these starting: `upkeep.db`
  changed in its own upgrade, with and without a backup, where a save must also
  succeed; `server.db` replaced after its upgrade; and a crash-left WAL deleted before the first open.
- **A change claimed without evidence.** A failed `lstat` or an ordinary open
  error stays a plain error.
- **Hiding a schema step's error.** Only a recorded file change outranks it.
- **Leaking a path or SQLite's text.** Messages are fixed words, and tests look
  for both.

## Proof

- **Refusals.** Each end-to-end test checks the exact sentence, where the saved
  rows are, by content, and that no file is left at a vacated path. Changes
  during an upgrade are made inside a wrapped last schema step, so they need no
  new production hook.
- **After `server.db`'s WAL is deleted,** the next start succeeds with every row.
- **Recovery, `signet.db`,** following the written steps with saves only in the
  -wal, for both routes:
  - moved, with the -wal left at the path and with it moved along;
  - replaced, with no start since the refusal: old file back, all saves;
  - replaced, with one start since: the old file has only the saves that were in
    it, as the docs promise, and the backup route has every save in the backup;
  - deleted, with a backup restored.

  Each counts the saves by content and runs SQLite's integrity check and the
  signet check: all of them after the file is put back with its -wal, except as
  above, and all those in the backup after a restore. The restore tests first wait
  until every destination is current. If a restore still falls short, that is a
  backup problem: work stops and it is reported.
- **Next start.** Tests cover the harmless cases above: a deleted or moved
  `signet.db`, and a `server.db` deleted or moved with its -wal left behind,
  refuse and leave the -wal as it was.
- **Recovery, `server.db`:** `mandalore backup restore` for `server` with a
  leftover -wal and -shm present, then its clients are back.
- **Wording.** A test covers every mix of file and change, the exception at start
  and in the running server's advice, and that `adopt` never says "while the
  server was starting".
- **Planted breaks.** The reviewer's 20 are the target. I remove each fix in turn
  to show its test fails.
- **Independent check:** the outside-process WAL deletion against the built
  binary.

## Not covered

- #505: saves only in a crash-left WAL can be lost when `signet.db` is replaced
  just before the pre-upgrade copy opens. No message here promises them.
- #506: a start on a replaced `signet.db` applies the old -wal to the new file
  and deletes it. Here the message and docs only say to stop the server first.
- A crash-left WAL that vanishes before the server opens it, followed by a second
  WAL deleted later in the same start: the message says "kept", which is true only
  of the second. The first was never opened, so nothing recorded it, and a missing
  WAL looks the same as a clean stop. This needs two deletions in one start.
- A start after `server.db` was deleted or moved, with no -wal or -shm at the path,
  creates an empty one without passkeys or clients. The message warns; that start
  isn't refused.
- `signet.db` deleted or moved between two of startup's opens, with no connection
  live, keeps its plain error. It claims nothing about saves.
- A `server.db` or `upkeep.db` swapped before the server opens it goes unnoticed
  (declined in #480). An older copy of the same `signet.db` is #502.

## Rollback

Revert the merge. No schema or stored data changes, and there is no release step.
