# Plan: keep a copy of a leftover write-ahead log before a start opens the database

## Issue

Closes [#506](https://github.com/acoz-labs/mandalore/issues/506), following the
rulings in its comments (2026-12-29). Merge only.

Before a start opens `signet.db`, `server.db` or `upkeep.db`, it copies a leftover
`-wal` beside it. The old file plus that copy then gives back every save that was in them
when the start began. The exceptions are a failed copy, a reached limit and a file written
over in place. The backup's connections also open through the guard, so a file
replaced during a start refuses that start.

**Accepted by case-mandalore:** the start still applies the old `-wal` to the new file and
deletes the original, so the goal's wording isn't fully met. In return, a start that finds
the file replaced first keeps a copy of the new file too. See
[What happens to the new file](#what-happens-to-the-new-file).

"Measured" means macOS, synthetic data, and `main` (d3996d46) or a throwaway build of
this plan's `-wal` copy, empty-file check and guarded connections. The record, the notice,
the limits and the copy of the new file are not built yet. Nothing ran on Linux.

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
  an existing file. A `-wal` identical to a copy already there isn't copied again. If the
  file now counts as replaced, that copy is renamed to `replaced` with this start's time:
  the start that made it may have been refused over another database (reviewer: 0 of 9
  without it, 9 of 9 with it).
- **Name:** `signet.db.KIND-wal.START.file-INODE-BIRTH`. KIND is `crash`, `unsure` or
  `replaced` (section 3), START the start's time to the millisecond, and INODE and BIRTH
  the database file it goes with: the recorded file, if the one at the path has replaced
  it. `ls -i` shows the inode. The birth time is there because Linux reuses inodes.
  SQLite never picks up such a name. Kind, age and owner are all read from the name, so
  the copies still explain themselves if the record is lost.
- **An empty database file** is refused before SQLite opens it. It is refused today too,
  but opening it deletes the `-wal`.
- **In use:** SQLite's own lock on the `-shm` shows whether another process has the
  database open, even after its file was replaced or deleted (measured). If the recorded
  file is at the path, as with a second server, nothing is copied. **Otherwise the copy is
  made all the same**, as it only reads the `-wal`: a program that merely had the old file
  open cost every save in the review's run (0 of 9). Without a `-shm` the database counts
  as not in use.
- **If the `-wal` changes during the copy:** the start reads its header, copies up to the size
  it had then, and reads the header again. The same header means the copy is kept, however
  much the `-wal` grew; every earlier save was there in 134 of 134 copies (reviewer). A
  changed header means SQLite began the `-wal` anew, after moving its saves into whichever
  file that program has open; the start copies again, three times at most. If it never
  settles, none is kept. The log says that another program was writing and that the old
  saves may be lost.

**Cost.** A copy with a full disk sync took about 10 ms for 4 and 8 MB, 50 ms for 64 MB and
0.2 s for 512 MB. A `-wal` is normally 4 to 8 MB. It needs that much disk space again.

**The lock.** While copying, the start holds the `-shm` lock if it can, so other openers wait.
After about 10 seconds, `server status` and a second server fail (reviewer: at 15 seconds
held, not at 8). The disk measured here would need well over 10 GB of `-wal` and database for
that. At 100 MB/s, about 300 MB would do it, as the new file is read twice and written once.
Both sizes are worked out from speeds, not measured. The docs give them.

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
number, which changes when a volume is attached again. It is written:

- once the change detection is armed: from then until the close SQLite doesn't delete the
  `-wal`, so both stay true;
- before the first open, if there is none;
- when a start is refused because the database file changed: the old file, and the `-wal`
  the server held;
- when a start finds the file replaced: the new file, **just before that database's own first
  open**. If the start is refused over another database before that, the next one still sees
  the replacement and retries a copy that failed. SQLite can go on using the same `-wal`
  file for the new database, so a later start must not take that for the old file's.

**The file counts as replaced** when another database file is at the path and the recorded
`-wal` is beside it, unless that file has a copy made after the record was last written (see
[What happens to the new file](#what-happens-to-the-new-file)): then an earlier start found
it and couldn't write the record. An older copy doesn't count, so the same backup moved in
a second time, after the old file was back, is seen again. The file also counts as replaced
when it changes between a start's check and arming, whether or not that start is refused.

| What the start finds | Copies kept | Notice |
|---|---|---|
| The recorded file (an ordinary crash) | `crash`: newest 3, up to 7 days | None; one log line |
| Can't tell: no record, no birth time, or both files new (a folder copied or restored with its `-wal`) | `unsure`: the first for each database file, for up to 5 files, and the newest 3, up to 30 days | None; one log line |
| Replaced | `replaced`: the first 5, up to 30 days, and the new file | Yes |

- **Each kind has its own limit**, so none can block or push out another's.
- **The `unsure` rule** keeps the copy that matters through a crash loop. The ruling's first 2 and
  newest 3 would lose it: five crashes, a replacement and six crashes leave copies 1, 2, 10,
  11 and 12, and number 6 held the old saves. **At the cap of 5 files,** a sixth file's copy
  is still made, but it is only one of the newest 3, so three more crashes push it out. The
  log says so. Files are told apart by inode alone where there is no birth time.
- **An ordinary crash's copy is never offered as the old file's**, unless the `-wal` at the path
  is still identical to it. It may be outdated: in the
  review, 20 saves, a crash, 200 more, a clean stop and a refusal ended at 20 of 220 that
  way. A copy is `replaced` only if the start that found the replacement made it, or the
  start during which it happened; that start renames its own copy.
- **At 5 `replaced` copies** no further one is made, and the notice says so.
- **Why not a plain limit:** after 13 starts that served, saved and were killed, the first
  copy still gave 9 of 9 and the newest 0 (measured, with a limit that keeps the first).
- **Once a replaced file is back and served,** its `replaced` copies become `unsure`: they fall
  behind it, and offered at a later replacement they would hide saves (9 of 29 in a test).
- **A file replaced after the copies and before that database's own first open** counts as
  replaced too, also when the start then fails for a reason of the new file's own.
- **Expiry** runs at every start and in an hourly upkeep task, so a server that runs for months
  removes its copies too.
- **How reliable:** 0 false alarms in the reviewer's 520 crash-left `-wal` files and 0 in
  439 of mine. It recognised 383 of 425 older copies; in the other 42 the `-wal`
  wasn't the recorded one, which counts as "can't tell".
- **The one known false alarm** is a database rewritten with the same content as a new
  file. It costs a needless notice and a copy kept longer. No save is hidden.
- **Not recognised:** a file written over in place (`cp` over it). It counts as an
  ordinary crash, so later crashes can push its copy out, and the new file isn't copied.
  The old file is gone then, so the copy helps only someone who has another copy of it.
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
- **When the new file was copied,** the notice also says that this copy is the replacing
  file as it was before the start, and that putting it back alone, without any `-wal`,
  gives exactly that file.
- **If starts keep being refused** there is no `signet_status`, so each logs it.
- **The notice ends** when the copies are moved away or deleted, when the old file is back,
  or when they expire. It is read from the files on disk, so a restart doesn't end it.
- **Replaced with an empty `-wal`** beside it, as after a refusal that followed a clean stop:
  there is nothing to copy. The record then holds the notice: the date and the old file's
  number. It says that no log was left, and ends when the old file is back or after 7 days.
  This only shows a notice; it never makes a file count as replaced.
- **After an ordinary crash:** one log line, nothing to do.

**Recovery steps** (`docs/server.md`): stop the service and copy every file first, before
running `upkeep changes`, `server status`, `adopt list`, `signet check` or
`signet export` (#514). Move the file at the path aside with its `-wal` and `-shm`, then:

- **To use the old file,** find its log: the `-wal` that moved with it; else the newest
  `replaced` copy with its number; else, only if no start followed the refusal, the
  `-wal` that was at the path: after a start it is the new file's, and can bring back a
  revoked client (reviewer). If the notice says the log held nothing, there is none. On copies, compare
  the old file alone with the old file plus that log. Use the one that passes the integrity
  check and has the later saves; if both show the same, the old file alone.
  For `server.db`, the pair whenever it passes the check, as a revoked client is a deleted
  row. If there is no such log, the old file goes back alone.
- **To use the new file,** copy its copy to the path, alone. Copied, not moved, so the good
  one stays.

After a refusal with a backup, the refused start's copy lacked the one save made during that
start (10 of 11); the next start's had it (measured). So the newest is the right one.

An outdated copy is dangerous: put back beside the file in use it showed 20 of 220 saves,
and the integrity check said ok (reviewer).

### What happens to the new file

It is as on `main`: SQLite writes the old `-wal` into it. An unrelated file then failed
its integrity check for all three databases. An older copy passed it, but can be a mix of
two files. If the new file was the only backup, that start would damage the last good one.

So when the file counts as replaced and a non-empty `-wal` is beside it, the start copies
the database file as well, before opening it: `signet.db.new-file.START.file-INODE-BIRTH`.
Mode, space check, 30 days and "a failed copy doesn't stop the start" are as for the `-wal`.

- **One copy per replacement**, made after the `-wal`'s so that it can't use up its space.
  Its own inode and birth time are in the name, and applying a `-wal` changes neither. A
  start that finds such a copy, made after the record was last written, makes no other. So
  a damaged file is never copied after the good one, and the first copy is never
  overwritten. The record names the new file from then on, so later crashes are ordinary;
  the notice still stands.
- **If the record can't be written,** that copy still shows the next start that the file isn't
  newly replaced. Only if it failed as well can a later `-wal` get the old file's number;
  comparing, as the steps say, shows that it doesn't fit.
- **Without birth times** a replaced file is always "can't tell", also after a refusal: its
  `-wal` is copied, but the new file isn't and there is no notice.
- **A refused start in between:** a file replaced during a start is copied by the next
  start, before that one opens it.
- **How ruling 3 is read:** its "one copy per replacing file" means one per replacement. Its
  reason was that restarts after a refusal must not make a second copy or overwrite the
  first, and that holds. The same backup moved in again later is a new replacement.
- **At most 5** in 30 days.
- **Not copied:** a file that replaces another between a start's check and its open, if
  that same start then changes it. The old saves are still in the `-wal` copy.
- **Safe for locks (#450).** Closing a file drops only this process's locks on it. The
  copies are made in one step before the server's first open of any database, so there are
  none; a test fails if a connection is opened earlier. Another process's locks aren't
  affected.
- **If another program has the new file open:** size and time can miss a change, so the start
  reads the file again and compares it with the copy. If they match, the copy is the file
  exactly as it stood between the two readings. If not, it tries three times at most, then
  keeps none, and the log and the notice say so. Comparing 1 GB took 0.2 s.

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
  `openServerDB`, write the record, and the backup refusal's wording.
- **Notice and expiry** (`internal/server/upkeep.go`, `internal/server/creed.go`): a `leftover log`
  check per signet and for the server, with no "recovered" line.
- **Race steps**: `bin/ci` and the pattern its guard test checks.
- **Docs**: `docs/server.md` (recovery steps, the older-copy section, health table,
  `state_dir`), `docs/privacy.md` (either kind of copy can hold saves deleted since; how to
  find and delete every one), `docs/releases/unreleased.md`, `docs/repository.md`.

## Order of work

1. Split `internal/server`'s slowest race step, from measured per-test times.
2. The backup's connections, with the refusal's wording and the sequence test.
3. The copy and the empty-file check, with the restart tests failing first.
4. The record, the limits, the copy of the new file and the notice.
5. Docs, then a self-review with the risky-change security pass.

## Risks

- **An ordinary start after a crash breaks.** Nothing new can refuse it: every failure of
  the copy or the record is logged and passed over.
- **Saves deleted since stay on disk** in a copy, for up to 30 days. `docs/privacy.md` says
  so. Copies have the database's own protection: same folder, mode 0600.
- **Someone puts an outdated copy back.** The name, the notice and the steps all say which
  file it goes with.
- **Descriptors (#450).** The step opens and closes the `-shm` and the database file
  before the process has opened any database, so it can't drop a lock SQLite holds. A test
  keeps that order.
- **Disk use, per database.** Nothing is copied unless twice its size is free.
  - *A server that only crashes:* 3 `-wal` copies, about 24 MB at 8 MB each. Without birth
    times 4, about 32 MB.
  - *Worst case:* 16 `-wal` copies (3 `crash`, 8 `unsure`, 5 `replaced`), about 130 MB, and 5
    copies of a database file. That takes five replacements within 30 days.

## Proof

Saves are counted by content, first shown to be only in the `-wal`, and files compared byte
for byte. The reviewer's list (31 things that must hold, 29 breaks to plant) is the
contract; I agree with it and won't run the same breaks.

- **After a #501 refusal:** three databases, by unrelated file, older copy and empty file,
  then three starts: the old file plus the copy gives every save. The issue's own case
  gives 6 of 6.
- **The backup sequence:** replaced during the start, refused with the #501 wording,
  automatic starts, old file back, 11 of 11 served.
- **Restart loops** longer than every limit, refused each time, and served, saved and
  killed each time: the first copy is still there and complete.
- **Separate limits:** a crash loop that can't write its record, then a replacement, which
  still gets its copy; a sixth replacement, which leaves the first five and says so; and
  a loop without birth times with a replacement in the middle, which keeps its copy.
- **An old file that already holds every save** (crash, 200 more saves, clean stop, then
  replaced during a start): the steps end at 220 of 220.
- **The old file open in another program that only reads:** its saves are still copied.
- **A record that can't be written** after a refusal: no later `-wal` gets the old file's
  number, and a changed file is never kept as the untouched new one.
- **A refusal with an empty `-wal`,** for `server.db`: the next start still shows a notice.
- **An identical copy from an earlier start,** refused over another database: it becomes
  `replaced`, and the steps give every save back.
- **The same backup moved in twice,** with the old file served in between: found both times.
- **Expiry** without a restart.
- **A `-wal` written during the copy:** grown, begun anew once, and never settling. The new file
  written during its copy.
- **The only backup moved in** beside the leftover `-wal`, with the old file deleted, for all
  three databases: after a start, and after several, the documented steps give the
  backup byte for byte, and there is one copy of it.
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
copies then: remove `*.db.*-wal.*.file-*` and `*.db.new-file.*` by hand. No schema or stored data changes.
