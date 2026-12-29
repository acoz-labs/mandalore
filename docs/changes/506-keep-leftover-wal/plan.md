# Plan: keep a copy of a leftover write-ahead log before a start opens the database

## Issue

Closes [#506](https://github.com/acoz-labs/mandalore/issues/506), following the
rulings in its comments (2026-12-29). Merge only.

Before a start opens `signet.db`, `server.db` or `upkeep.db`, it copies a leftover
`-wal` beside it. The old file plus that copy then gives every save back, whatever
the start does next. The backup's connections also open through the guard, so a file
replaced during a start refuses that start.

**To confirm:**

1. **The goal's wording isn't fully met.** The old `-wal` is no longer lost, but the
   start still applies it to the new file and deletes the original. See
   [What happens to the new file](#what-happens-to-the-new-file).
2. **The limits on copies:** the newest 3 for 7 days after ordinary crashes, and up to
   5 for 30 days when the file was, or may have been, replaced.

"Measured" means macOS, synthetic data, and `main` (d3996d46) or a throwaway build of
this plan's copy, empty-file check and guarded connections. The record, notice and age
limits below are not built yet. Nothing ran on Linux.

### 1. The backup's connections

Both of them, checkpoint and pin, open through the guard (`NewShipper`). It works:

- **Replaced while another signet upgrades.** `main` serves; at a clean stop the new
  file has changed and the `-wal` is gone. With the guard the start is refused and
  the old file plus its `-wal` gives 11 of 11, for `signet.db` and `server.db`, with
  an unrelated file, an older copy, an empty file and a text file.
- **After that refusal, three automatic starts:** the old file plus the newest copy
  gives 11 of 11 in all eight cases.
- **Newly refused:** the signet's file replaced (by a database or an empty file), its
  `-wal` deleted or replaced, or its `-shm` deleted. On `main` all five start, but that
  signet gets no backup.
- **Still checkpoints:** the `internal/backup` and `internal/sqlstore` tests pass.

The refusal now reads "cannot prepare the spool"; it gets the #501 wording.

### 2. The copy

- **When:** once, for all three kinds of database, before the start's first open.
- **What:** the whole `-wal`, if it holds more than its 32-byte header. Mode 0600,
  written under a temporary name, synced, then linked to its final name, never over
  an existing file. A `-wal` identical to a copy already there isn't copied again.
- **Name:** `signet.db.leftover-wal.20261229T095526.799Z.file-329134725`: the database,
  the start's time, and the inode of the database file it goes with, as `ls -i` shows
  it: the recorded file's when the one at the path has replaced it (section 3). SQLite
  never picks up such a name.
- **An empty database file** is refused before SQLite opens it. It is refused today too,
  but opening it deletes the `-wal`.
- **In use:** SQLite's own lock on the `-shm` shows whether another process has the
  database open. Then nothing is copied. Measured: it also works after the database
  file was replaced or deleted under a live server; it can't when the `-shm` is gone,
  and then the copy is made, which only reads the `-wal`.

**Cost.** A plain copy with sync took 9 ms for 4 MB and about 0.1 s for 64 and 512 MB.
A `-wal` is normally 4 to 8 MB. It needs that much disk space again.

**When it fails,** the start goes on, as ruled, and **that start can still lose the
saves**. No copy is tried unless twice its size is free, so it can't fill the disk. The
partial file is removed and older copies stay. The log says no copy was kept, and why
in fixed words. `signet_status` says so only when the file was replaced (section 3).

### 3. Telling a replaced file from an ordinary crash

The copy alone leaves two things unsolved. After a crash loop, no rule based on age or
number can tell which copy matters. And a start after a refusal is a new process that
knows nothing of it. So the server keeps a small record, used **only to choose which
copies to keep and when to show a notice, never to withhold a `-wal`**.

**The record** is one JSON file per database in `state_dir`, replaced atomically. It
holds the inode and birth time of the database file and its `-wal`, never the device
number, which changes when a volume is attached again. A start writes it
once the change detection is armed: from then until the close SQLite doesn't delete the
`-wal`, so both stay true. If there is none, a start writes one before the first open.
A refusal because the database file changed adds a mark to it.

**The file counts as replaced** when the one at the path isn't the recorded one, and
either the refusal mark is there or the leftover `-wal` is the recorded one. It also
does when the file changes between the check and arming.

| What the start finds | Copy | Notice |
|---|---|---|
| The recorded file (an ordinary crash) | Newest 3, up to 7 days | None; one log line |
| Can't tell: no record, no birth time, or both files new (a folder copied or restored with its `-wal`) | Kept 30 days | None; one log line |
| Replaced | Kept 30 days, with the recorded file's earlier copies | Yes |

- **The limit never removes the copy that matters.** Ordinary copies push out only
  ordinary ones. The other two kinds stop at 5: a sixth isn't made, and the first ones
  stay. Measured with a plain limit of 10 that keeps the first: after 13 starts that
  served, saved and were killed, the first copy still gave 9 of 9 and the newest 0.
- **How reliable:** 0 false alarms in the reviewer's 520 crash-left `-wal` files and 0 in
  439 of mine. It recognised 383 of 425 older copies; in the other 42 the `-wal`
  wasn't the recorded one, which counts as "can't tell".
- **The one known false alarm** is a database rewritten with the same content as a new
  file. It costs a needless notice and a copy kept longer. No save is hidden.
- **Not recognised:** a file written over in place (`cp` over it). It counts as an
  ordinary crash, so later crashes can push its copy out. The old file is gone then, so
  the copy helps only someone who has another copy of that file.
- **Replaced before this version's first start:** can't tell, so the copy is kept but
  nobody is told. The docs say so.

**Other ways to detect it, not used.** Nothing inside the files ties a `-wal` to its
database. Comparing the database's first page with a recorded one gave no false alarm,
but recognised 0 of 142 `server.db` files one crash old. The last write served (#502)
can't help: it is in `upkeep.db`, one of the three, and reading it means opening it.

### What the person sees

- **`signet_status`**, a session start and the log, while a copy marked "replaced"
  exists: whose database was replaced, when the copy was made, the file number it goes
  with, that it goes **only with the replaced file and never with the one in use**, when
  it will be deleted, and `docs/server.md`. The state is `warn`. No path.
- **If starts keep being refused** there is no `signet_status`, so each logs it.
- **The notice ends** when the copy is moved away or deleted, when the old file is back,
  or when the copy expires.
- **After an ordinary crash:** one log line, nothing to do.

**Recovery steps** (`docs/server.md`): stop the service and copy every file first, before
running `upkeep changes`, `server status`, `adopt list`, `signet check` or
`signet export` (#514). Move the file at the path aside, with its `-shm`, and put the old
file back with one log, trying it on copies first:

- the `-wal` that moved with it, if one did;
- else, if no start followed the refusal, the `-wal` at the path;
- else the newest copy with the old file's number, renamed to `-wal`. Measured: after a
  refusal, the first copy lacked the one save made during that start (10 of 11), and
  the next start's copy had it.

An outdated copy is dangerous: put back beside the file in use it showed 20 of 220 saves,
and the integrity check said ok (reviewer).

### What happens to the new file

It is as on `main`: SQLite writes the old `-wal` into it. An unrelated file then failed
its integrity check for all three databases. An older copy passed it, but can be a mix of
two files. The person has to put that file in place again from its source; the notice and
the steps say so.

Setting the `-wal` aside instead would protect the new file. I recommend against it: the
false alarm above would then hide real saves. Measured, the start served 3 of 9, and
putting the `-wal` back afterwards left `upkeep.db` corrupt.

### Which instants are covered

For saves in the `-wal` **when the start began**, all of them, since the copy exists before
any open: the identity check on an empty file, the pre-upgrade copy, the backup's
connections, `watch.arm`, and the instant between the guard's comparison and SQLite's
open. The guard doesn't change.

Saves made **after** the start began are not in the copy. For the backup's connections
the guard protects them. `watch.arm` and the guard's own instant stay open for them.

### Not covered

- Any command run on a stopped server. #514 has the ones that only report; the empty-file
  check also helps those, as they share that code.
- Adoption's staging database, which isn't one of the three.

## Files that change

- **The copy, its limits and the record**: new `internal/sqlstore/leftover.go`; the
  empty-file check in `internal/sqlstore/sqlstore.go`.
- **The backup's connections**: `internal/backup/shipper.go`, with a method on
  `sqlstore.DB` that opens a pool through the guard.
- **Start** (`internal/server/server.go`, `internal/server/livefiles.go`): copy before
  `openServerDB`, record after arming, mark a refusal, and the backup refusal's wording.
- **Notice** (`internal/server/upkeep.go`, `internal/server/creed.go`): a `leftover log`
  check per signet and for the server, with no "recovered" line.
- **Race steps**: `bin/ci` and the pattern its guard test checks.
- **Docs**: `docs/server.md` (recovery steps, the older-copy section, health table,
  `state_dir`), `docs/privacy.md` (a copy can hold saves deleted since; how to find and
  delete every one), `docs/releases/unreleased.md`, `docs/repository.md`.

## Order of work

1. Split `internal/server`'s slowest race step, from measured per-test times.
2. The backup's connections, with the refusal's wording and the sequence test.
3. The copy and the empty-file check, with the restart tests failing first.
4. The record, the limits and the notice.
5. Docs, then a self-review with the risky-change security pass.

## Risks

- **An ordinary start after a crash breaks.** Nothing new can refuse it: every failure of
  the copy or the record is logged and passed over.
- **Saves deleted since stay on disk** in a copy, for up to 30 days. `docs/privacy.md` says
  so. Copies have the database's own protection: same folder, mode 0600.
- **Someone puts an outdated copy back.** The name, the notice and the steps all say which
  file it goes with.
- **Descriptors (#450).** The check opens and closes the `-shm` before the process has
  opened that database, so it can't drop a lock SQLite holds. A test keeps that order.
- **Disk use:** at most 8 copies per database, and none when space is short.

## Proof

Saves are counted by content, first shown to be only in the `-wal`, and files compared byte
for byte. The reviewer's list (25 things that must hold, 21 breaks to plant) is the
contract; I agree with it and won't run the same breaks.

- **After a #501 refusal:** three databases, by unrelated file, older copy and empty file,
  then three starts: the old file plus the copy gives every save. The issue's own case
  gives 6 of 6.
- **The backup sequence:** replaced during the start, refused with the #501 wording,
  automatic starts, old file back, 11 of 11 served.
- **Restart loops** longer than every limit, refused each time, and served, saved and
  killed each time: the first copy is still there and complete.
- **Ordinary crashes:** many crash-left `-wal` files, none called replaced, no save missing,
  no notice. A clean stop leaves no copy.
- **A folder copied, moved or restored with its `-wal`** serves every save, without a
  notice.
- **The documented restore** starts as today, without a notice.
- **A failed copy:** folder not writable, too little space, the name taken by a folder. The
  start serves every save, no partial file stays and older copies are untouched.
- **The instants:** the file replaced with an empty one through the existing hooks for the
  guard's open and for `watch.arm`; the copy has every save.
- **A second server** beside a live one leaves the live `-wal` alone (measured).
- **The record:** missing, damaged, from another folder, no birth time, `lstat` failing.
- **The notice:** shown after a refusal, though the next start serves; ends in each of the
  three ways; never says that saves made since the start are in the copy.
- **The steps in `docs/server.md`**, followed literally, on the 20 of 220 case too.
- **Upgrade from 4.1.0 and rollback to it**, with copies and records left in place.

## Rollback

Revert the merge. Older versions ignore the copies and the record, but nothing deletes the
copies then: remove `*.leftover-wal.*` by hand. No schema or stored data changes.
