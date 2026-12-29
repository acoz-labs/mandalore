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

Each gives the cause and the next step only, and ends "See docs/server.md." The
texts, for `signet.db`:

- **WAL or -shm deleted or replaced, database file untouched** (a moved WAL reads
  as deleted): "signet a's database: its write-ahead log was deleted while the
  server was starting, so it didn't start. The saves made before are kept, unless
  another program had the database open. Keep other programs off its files, then
  start again."
- **Database deleted:** "signet a's database was deleted
  while the server was starting, so it didn't start. Its records went with the
  file. Don't start again yet. If the file was only moved to another disk, put it
  back with its -wal, which may still be at the original path. Otherwise move any
  leftover -wal and -shm aside, then restore a backup if you have one."
- **Database moved:** "signet a's database was moved while
  the server was starting, so it didn't start. Before you start again, put it back
  with its -wal, which may still be at the original path."
- **Database replaced:** "signet a's database was replaced while the server was
  starting, so it didn't start. Stop the server first. The saves made before may be
  in the replaced file, if it still exists. Don't start again until that file is
  back with its -wal, or a backup is restored if you have one." "May be", because
  of #505.
- **Database replaced and its WAL changed too:** "Stop the server first. Don't start
  again until that file is back, with its -wal if that moved with it, but not with
  one now at the original path, or a backup is restored if you have one." A -wal
  there came with the new file.
- **Database deleted or moved and its WAL changed too:** the same texts, but with
  "put it back, with its -wal if that moved with it, but not with one now at the
  original path". A -wal that moved with its database is reported as deleted.

The other databases and cases:

- **More than one change:** the first sentence names them all, as in "signet a's
  database was moved, and its write-ahead log was deleted, while the server was
  starting". The database file's change decides the rest.
- **`server.db`:** the same texts, starting "server.db was deleted" or "server.db:
  its write-ahead log was deleted". Deleted and moved also say "Stop the server
  first.", since a restart can make an empty one (next section).
- **`server.db` unreadable with no change recorded** (moved or deleted before the
  first device query, when no connection is live): "server.db: its client device
  registry can't be read, so the server didn't start. If the file was moved or
  deleted, stop the server, then put it back, or restore a backup if you have one,
  before you start again."
- **`upkeep.db` deleted, moved or replaced:** "upkeep.db was deleted while the
  server was starting, so it didn't start. It holds only the server's own
  bookkeeping, which a new one rebuilds. Move what is left of it aside, with its
  -wal and -shm, then start again." It isn't backed up, so no backup is mentioned.
- **`mandalore adopt`:** the cause, then one next step for every change, as a
  server may be running: "signet a's database was deleted while this command was
  opening it, so it stopped. Don't run it again yet. If the server is running,
  don't stop it or move any file: wait two minutes, then run mandalore server
  status and follow its advice. If the server is stopped, don't start it until you
  have followed docs/server.md." It makes no claim about saves, and doesn't say
  that nothing changed, as its open may have upgraded the database.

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

The section starts by saying that these steps are for a refused start. Beside a
server that was already running when the files changed, `mandalore server status`
gives the advice instead. A server started after the refusal must be stopped: it
opened the changed files, so its status can say ok.

1. Stop the service, so nothing restarts the server. For the installed agent:
   `launchctl bootout gui/$(id -u)/dev.acoz.mandalore.server`, or its own label;
   for Docker, `docker stop --timeout 60`. Close every program using the database.
   Copy every file first: the database, -wal, -shm, any moved or replaced file, and
   any pre-upgrade copy (`*.pre-v*`).
2. **Compare before you choose.** The backup holds only what had shipped, and an
   old file without its -wal lacks the saves that were only there. Work on copies:
   restore the backup to a new folder (`--at` just before the incident's first refusal if the server
   may have started since, as the latest point may be of the new file), then compare the newest save in the old file
   (with its -wal, if you have it; step 3 says which one is its own), the restored
   file and any pre-upgrade copy made during that start. Use the one with the newest saves that passes the integrity
   check: step 3 for the old file, step 4 for either of the others. A file with a
   newer save but fewer saves in all has been saved to since the refusal: use the one
   with more. That rule is for `signet.db` only: in `server.db` a revoked client is a
   deleted row, so the old file with its own -wal comes first. The file now at the
   path may hold saves that are nowhere else, or be a mix of two files (#506): keep a
   copy, but don't use it unless nothing else is left. Keep the rest.
3. **Old or moved file.** If a start has made a new `server.db` since the refusal,
   or served the file now at the path, move that file aside together with the -wal
   and -shm at the path: they belong to it. Then put the old file back with the -wal that moved with it, if any.
   Otherwise, move the new file aside, if there is one, and put the old file back
   **with** its -wal: the one that moved with it, or else the one still at the path.
   If the error also says the write-ahead log was deleted or replaced, a -wal at the
   path isn't the old file's: move it aside too. Move the -shm aside; SQLite rebuilds
   it. For `signet.db`, compare the old file alone with the chosen pair first: if the
   file alone shows more, that -wal isn't its own.
4. **Backup or pre-upgrade copy.** Move the file at the path and any leftover -wal
   and -shm aside, never deleting them, then put the restored file or the copy at
   the path.
5. For `server.db`, check clients, their grants and roles, and passkeys.
6. Start the service.

The comparison uses `sqlite3` read-only, on copies in a folder you can write to. A
copy that
has no -wal gets an empty one first, as macOS's `sqlite3 -readonly` can't open it
otherwise; `touch` leaves an existing -wal as it is. For `signet.db`, it prints the
integrity check, then how many saves there are and when the newest was made (UTC):

```sh
touch COPY-wal
sqlite3 -readonly COPY "PRAGMA integrity_check;
  SELECT count(*), datetime(max(at)/1000000000,'unixepoch')
  FROM writes WHERE via IN ('mcp','page','cli')"
```

`server.db` has no saves. Compare how many passkeys, clients, installations and
client devices each copy holds, then when an installation was last used. The last
is empty when there are no installations, as under `loopback-trust`:

```sh
touch COPY-wal
sqlite3 -readonly COPY "PRAGMA integrity_check;
  SELECT (SELECT count(*) FROM passkeys), (SELECT count(*) FROM oauth_clients),
    (SELECT count(*) FROM installations), (SELECT count(*) FROM client_devices),
    (SELECT datetime(max(last_used)/1000000000,'unixepoch') FROM installations)"
```

Also run it on the old file without a -wal. If that shows more, find out whose
-wal it is before you choose. If a start has made a new server.db since the
refusal, or served the file now at the path, or the error says the write-ahead log
was deleted or replaced, the -wal at the path isn't the old file's: use the old file
without it.
Otherwise keep the -wal with the old file: it may hold a client you revoked.

An older `server.db` can bring back a client
or passkey revoked later, or access narrowed later, so the docs say to check for them
before the server starts again.

- **Has the server started since?** With no file at the path, no: a -wal there is the
  old file's. Otherwise, under a service that restarts it, assume so unless its log shows otherwise: the refusal is the last line, with no earlier
  copy of it from the same incident. A server that is running, or a -wal that is
  no longer at the path though nobody moved it, also means yes.
- **Why the check alone isn't enough:** after such a start the -wal is gone, and
  the old file alone passes the check with saves missing (measured: 3 of 6).
- **The server has started since on a replaced file:** the old file still has what
  was in it before the crash, which is every save after a clean stop. The docs
  promise only that, and the comparison shows whether the backup holds more.
- After a deletion, a move or a replacement during an upgrade, the pre-upgrade copy
  may hold the records, unless the file was replaced just before that copy was made
  (#505).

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
  succeed; `server.db` replaced after its upgrade; and a crash-left WAL deleted
  before the first open.
- **A change claimed without evidence.** A failed `lstat` or an ordinary open
  error stays a plain error.
- **Hiding a schema step's error.** Only a recorded file change outranks it.
- **Leaking a path or SQLite's text.** Messages are fixed words, and tests look
  for both.

## Proof

- **Refusals.** Each end-to-end test checks the exact sentence, where the saved
  rows are, by content, and that no file is left at a vacated path. Changes
  after the pre-upgrade copy are made inside a wrapped last schema step, so they
  need no new production hook.
- **Just before the copy** (`TestRefusalNamesAChangeJustBeforeThePreUpgradeCopy`).
  Another process holds the database's write lock, so the upgrade waits; the test
  changes the file, then releases the lock. Run for `server.db` and `signet.db`:
  WAL deleted, and database deleted and moved. It catches the reviewer's break 4,
  the plain "server state unavailable" returning. A file replaced at that point is
  #505's.
- **No change, no claim** (`TestAnOpenErrorWithoutAChangeStaysPlain`). Replacing
  the writer, and an open that fails, each run with an `lstat` that fails other than
  "not found", and with an ordinary SQLite error and untouched files. Each keeps its
  plain error and records nothing. It catches break 18, a failed `lstat` or an
  ordinary error reported as a change.
- **After `server.db`'s WAL is deleted,** the next start succeeds with every row.
- **Recovery, `signet.db`,** following the written steps with saves only in the
  -wal, for both routes:
  - moved, with the -wal left at the path and with it moved along;
  - replaced, with no start since the refusal: old file back, all saves;
  - replaced, with one start since: the old file has only the saves that were in
    it, as the docs promise, and the backup route has every save in the backup;
  - replaced after a clean stop, with a backup older than the last save: following
    the steps leads to the old file, with every save;
  - moved and its -wal deleted during an upgrade: following the steps leads to the
    pre-upgrade copy, with every save;
  - replaced together with its -wal, for `signet.db` and `server.db`: old file back
    without the -wal at the path, every save and client;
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
- **`server.db` moved with no -wal left,** one start and one write since, then
  killed: following step 3 brings back every client.
- **The comparison commands** run as written in `docs/server.md`, against each copy
  in the recovery tests that compare, when `sqlite3` is installed.
- **Wording.** A test covers every mix of file and change, the exception at start
  and in the running server's advice, and that `adopt` never says "while the
  server was starting"; and that for every change `adopt` tells the reader to check
  the running server first, and never says that saves are kept or to move, restore
  or put back a file.
- **Planted breaks.** The reviewer's 20 are the target. I remove each fix in turn
  to show its test fails.
- **Independent check:** the outside-process WAL deletion against the built
  binary.

## Not covered

- #505: when a database is replaced just before the pre-upgrade copy opens, the
  copy's own connection applies the old WAL to the new file and deletes it, so saves
  only in that WAL are lost. An outside process can cause this on the real binary
  while something holds the write lock. No message here promises those saves.
- #506: a start on a replaced database applies the old -wal to the new file and
  deletes it. Here the message and docs only say to stop the server first.
- #505 and #506 cover all three databases: `signet.db`, `server.db` and
  `upkeep.db`.
- A crash-left WAL that vanishes before the server opens it, followed by a second
  WAL deleted later in the same start: the message says "kept", which is true only
  of the second. The first was never opened, so nothing recorded it, and a missing
  WAL looks the same as a clean stop. This needs two deletions in one start.
- A start after `server.db` was deleted or moved, with no -wal or -shm at the path,
  creates an empty one without passkeys or clients. The message warns; that start
  isn't refused.
- `signet.db` deleted or moved between two of startup's opens, with no connection
  live, keeps its plain error. It claims nothing about saves. So does one changed as
  the first of those opens closes its last connection; an older copy put there then
  is served, as in #502.
- `mandalore server status` can say ok for up to a minute after a replaced
  database, a replaced WAL or a deleted -shm, because only the server's own check,
  once a minute, notices those. Hence the two-minute wait in `adopt`'s message.
- A `server.db` or `upkeep.db` swapped before the server opens it goes unnoticed
  (declined in #480). An older copy of the same `signet.db` is #502.

## Rollback

Revert the merge. No schema or stored data changes, and there is no release step.
