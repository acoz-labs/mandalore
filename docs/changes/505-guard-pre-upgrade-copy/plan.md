# Plan: the pre-upgrade copy opens through the guard, so a replaced database is refused

## Issue

Closes #505, following the rulings in its comments (2026-12-28). When a database
is replaced just before its pre-upgrade copy opens it, the start is refused, the
old file with its WAL keeps every save, and the new file is unchanged. That covers
the realistic case, a file replaced during the 5-second wait for another program's
write lock. One instant stays open, and an outside process can hit it: see "Not
covered".

**Cause** (traced in the issue). The copy opens its own connection by path, outside
the guard every pool connection passes. After a replacement it is the only
connection on the new file, so its close counts as the last: SQLite writes the
old WAL into the new file and deletes the WAL. `signet.db`, `server.db` and
`upkeep.db` share this code.

## Files that change

- **The copy** (`snapshot` in `internal/sqlstore/sqlstore.go`): open its connection
  with `d.pool(...)` instead of `sql.Open(...)`. This is the only change in
  behaviour.
- **A comment** (`openUpkeep` in `internal/server/server.go`): it says a change to
  `upkeep.db` never refuses a start. That stays true only after the copy opens.
- **Tests**: `internal/sqlstore/sqlstore_test.go` and
  `internal/server/startup_change_test.go`.
- **Docs**: the closing paragraph of the recovery steps in `docs/server.md`, which
  says a copy may lack the newest saves because of #505; a note in
  `docs/releases/unreleased.md`; the lesson in `docs/repository.md`. None of them
  promises that the old WAL always survives a replacement.
- **The guard's comments** (`conns` and `conns.open` in `internal/sqlstore/conns.go`):
  they name the instant the guard doesn't cover, and the loss.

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
- **Changed between the guard's comparison and SQLite's open:** not covered,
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
  replaced before the shipper is made, which is after every signet has opened. The
  reviewer reached it with an ordinary start: a backup, two signets, and the first
  one's file replaced while the second upgraded. The one write made since was lost.

The last two aren't the pre-upgrade copy and aren't changed here: the ruling gives
them to #506.

## Order of work

1. The tests below, failing on `main` with 0 of 5.
2. The one-line change and the comment.
3. Docs, release note, lesson, then a self-review with the risky-change security pass.

## Risks

- **A start that works today is refused.** Four `upkeep.db` changes just before its
  copy, accepted in the ruling: file replaced; WAL deleted or replaced when it
  held no saves; `-shm` deleted. One more follows from using the guard the same way,
  accepted in a second ruling: the WAL replaced by a copy of itself while it holds
  saves, which `main` serves. No code is added for any of them. The reviewer ran the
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
`server.db` and `upkeep.db` share one kind, so an upgrade seen running can be
`server.db`'s. The test therefore waits for the database's own first connection
(`sqlstore.SetBeforeConnect`, matched on its path), then for its upgrade, and fails if
it is about to make the change before that connection. New server tests are named
`TestStart…`: with them, the race step for `TestRefusal…` and `TestRecovers…` took
361 s, too near its limit under load, and `^TestS` took 218 s.

- **Replaced, all three databases:** 5 of 5 saves by content in the old file with its
  WAL, after showing that the old file alone has none of them; the new file
  identical byte for byte; the exact #501 message; no copy left.
- **`upkeep.db` WAL deleted, WAL replaced and `-shm` deleted, and its WAL replaced by a
  copy of itself while it holds saves:** refused, then the next start succeeds with
  nothing done in between, and every row is there.
- **Ordinary start after a crash, all three:** succeeds, and both the database and the
  pre-upgrade copy hold every save.
- **`upkeep.db` moved aside while stopped:** the start makes a new one.
- **Each moment** (`internal/sqlstore`): replaced before the copy opens, during its open
  (a readable database of the same kind), while it is open, and at its close. The
  existing `driverOpen` test variable returns a connection that makes the change
  just before or just after its `VACUUM INTO`.
- **No false change** (`internal/sqlstore`): a path that can't be checked doesn't stop
  the upgrade, and a copy that fails for another reason keeps its plain error and
  leaves no file.
- **A stale allowance** in `TestRefusalNamesAChangeJustBeforeThePreUpgradeCopy`: it
  accepts "replaced" for a deleted WAL, because the copy's own connection made a new
  one. That connection no longer opens, so only "deleted" is accepted, if repeated
  runs hold for both databases.
- **Existing tests:** the #501 refusal and recovery tests passed with the change in a trial.
- **Planted breaks:** the eleven in the plan review on the PR; each must fail a named
  test.
- **Independent check:** the outside-process replacement against the built binary.

## Not covered

- **Replaced in the instant between the guard's comparison and SQLite's open.** An
  outside process on an unmodified build can still lose every save in the old WAL
  this way. The reviewer's program waited for the pre-upgrade copy to appear, then
  renamed an empty file over `server.db` within 0.25 ms (macOS, synthetic data). All
  5 saves were lost in 115 of 1,164 starts with this fix, and in 68 of 874 on
  `main`. With the two builds alternating under the same delays and load, it was 91
  of 1,198 with the fix and 92 of 1,198 on `main`: the fix neither widens nor narrows
  this race. What happens depends on the new file:
  - *Empty:* SQLite reports no error and deletes the old WAL as it reads. Keeping the
    connection open doesn't help.
  - *One SQLite fails on,* such as a database of another shape: the driver closes the
    connection itself, and the WAL is lost (0 of 5, with a test hook).
  - *A readable database of the same kind:* the guard keeps the connection open and
    nothing is lost (5 of 5, with a test hook).

  Every guarded connection has this instant. The ruling accepts it here rather than
  rewrite how the copy is made, and #506 takes it.
- The detection and checkpoint connections above (#506).
- #506: a later start that pairs the new file with the old WAL.

## Rollback

Revert the merge. No schema or stored data changes, and there is no release step.
