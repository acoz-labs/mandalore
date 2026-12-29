# Plan: the pre-upgrade copy never applies an old WAL to a replaced database

## Issue

Closes #505, following the ruling in its comments (2026-12-28). When a database
is replaced just before its pre-upgrade copy opens it, the start is refused, the
old file with its WAL keeps every save, and the new file is unchanged.

**Cause** (traced in the issue). The copy opens its own connection by path, outside
the guard every pool connection passes. After a replacement it is the only
connection on the new file, so its close counts as the last: SQLite writes the
old WAL into the new file and deletes the WAL. `signet.db`, `server.db` and
`upkeep.db` share this code.

## Files that change

- **The copy** (`snapshot` in `internal/sqlstore/sqlstore.go`): open its connection
  with `d.pool(...)` instead of `sql.Open(...)`. This is the only product change.
- **A comment** (`openUpkeep` in `internal/server/server.go`): it says a change to
  `upkeep.db` never refuses a start. That stays true only after the copy opens.
- **Tests**: `internal/sqlstore/sqlstore_test.go` and
  `internal/server/startup_change_test.go`.
- **Docs**: the closing paragraph of the recovery steps in `docs/server.md`, which
  says a copy may lack the newest saves because of #505; a note in
  `docs/releases/unreleased.md`; the lesson in `docs/repository.md`.

### What the guard does to the copy

The upgrade's writer is open on the old file throughout, holding the write lock.

- **Changed before the copy's connection opens:** the guard compares the paths with
  the writer's files and refuses. Nothing opens, the empty copy is removed, and
  the start is refused with the #501 message.
- **Changed while it is open:** the connection already holds the old file and WAL,
  so the copy is complete.
- **At its close:** the guard compares again. With no change it closes, and the
  writer is still open, so it is never the last. After a change it is kept open
  until the database closes, and the change is recorded. As today, `signet.db` and
  `server.db` are then refused and `upkeep.db` starts.
- **Changed between the guard's comparison and SQLite's open:** not fully covered,
  see "Not covered".

### Other unguarded opens on the start path

Measured on `main` with 5 saves only in the WAL and another database put at the path:

- **The identity check** (`identify`, `mode=ro`): its close writes nothing and deletes
  nothing (5 of 5, new file unchanged). Its *read* deletes the WAL when the file at the
  path is empty (0 bytes). It is the first open, so that is a start on a file already
  replaced: #506.
- **The detection connection** (`watch.arm` in `livefiles.go`, read-write): its close
  **can** do the damage: 0 of 5, new file changed, WAL gone. The file must be
  replaced between arming's comparison and this open. No lock wait falls between
  them; a test hook was needed.
- **The backup's checkpoint connection** (`NewShipper` in `internal/backup/shipper.go`,
  read-write): its close **can** too: new file changed, WAL gone. The file must be
  replaced before the shipper is made, which is after every signet has opened, so
  this gap is longer.

The last two aren't the pre-upgrade copy and aren't changed here unless the lead
widens the scope.

## Order of work

1. The tests below, failing on `main` with 0 of 5.
2. The one-line change and the comment.
3. Docs, release note, lesson, then a self-review with the risky-change security pass.

## Risks

- **A start that works today is refused.** Four `upkeep.db` changes just before its
  copy, accepted in the ruling: file replaced; WAL deleted or replaced when it
  held no saves; `-shm` deleted. One more follows from using the guard the same way,
  and isn't in the ruling's list: the WAL replaced by a copy of itself while it
  holds saves, which `main` serves. No code is added for it. The reviewer ran the
  real binary with this change while an outside process held `upkeep.db`'s write
  lock (macOS). It covered the WAL deleted, replaced by an empty file and replaced
  by a copy of itself, `-shm` deleted, and both deleted: 30 of 30 starts refused by
  name, all 5 rows kept, no stray copy, and the next two plain starts served.
  Changes made before the start aren't affected.
- **An ordinary upgrade fails or its copy is incomplete.** The guard refuses only when
  a file differs from the writer's. A path it can't check isn't a change.
- **A refusal leaves a stray copy.** The existing cleanup removes it; tests look.

## Proof

In the server tests another process holds the write lock, so the start waits; the test
changes the file within the 5 seconds, then releases the lock. No product hook.

- **Replaced, all three databases:** 5 of 5 saves by content in the old file with its
  WAL, after showing that the old file alone has none of them; the new file
  identical byte for byte; the exact #501 message; no copy left.
- **`upkeep.db` WAL deleted, WAL replaced and `-shm` deleted:** refused, then the next
  start succeeds with nothing done in between, and every row is there.
- **Ordinary start after a crash, all three:** succeeds, and both the database and the
  pre-upgrade copy hold every save.
- **`upkeep.db` moved aside while stopped:** the start makes a new one.
- **Each moment** (`internal/sqlstore`): replaced before the copy opens, while it is
  open, and at its close.
- **Existing tests:** the #501 refusal and recovery tests passed with the change in a trial.
- **Planted breaks:** the unguarded open put back, and the copy's cleanup removed;
  each must fail a test.
- **Independent check:** the outside-process replacement against the built binary.

## Not covered

- **Replaced in the instant between the guard's comparison and SQLite's open.** If
  SQLite opens the new file, the guard keeps that connection open and nothing is
  lost (5 of 5). If SQLite fails on it, as with a database of another shape, the
  driver closes the connection itself and the WAL is lost (0 of 5). A test hook was
  needed: no lock wait falls in between. Every guarded connection already
  has this gap; closing it means changing the guard's open, not the copy.
- The detection and checkpoint connections above.
- #506: a later start that pairs the new file with the old WAL.

## Rollback

Revert the merge. No schema or stored data changes, and there is no release step.
