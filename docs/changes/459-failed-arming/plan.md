# Plan: A failed arming of the file-loss alarm keeps the saves

## Issue

Closes [#459](https://github.com/acoz-labs/mandalore/issues/459). Merge only;
the next release carries it with #451.

When arming the file-loss alarm fails because the write-ahead log (WAL) was
deleted, a cancelled writer statement and a clean stop lose every save
acknowledged before the cancel. This change keeps them: after a failed
arming, the pools refuse a new connection whenever the server has evidence
that a file changed, and only then. A failure that is only "couldn't check"
never refuses anything; arming is retried instead, without delaying start or
stop. Health tells the two apart, with advice for each.

The requester set the contract on the issue's thread (relayed by the lead)
and it replaces the issue's acceptance where they differ:

- Retry arming; refuse new connections only on evidence that a file changed
  (a short read, the changed-before-arming comparison, an unlinked
  descriptor named for the database, WAL or shared-memory path). Never
  refuse on a can't-check failure alone.
- Done means every save acknowledged before the cancel survives a clean stop
  whenever the server had evidence that a file changed, even with arming
  failed.
- Say what is still lost when arming never succeeds, in health and the docs.
- Health tells "couldn't check" apart from "deleted or replaced".
- With arming failed and every file untouched, a client disconnecting
  mid-save doesn't stop later saves.
- Retries delay neither start nor a stop; a SIGTERM during them still stops
  cleanly, within launchd's 60 s.

### What the loss needs (reproduced on main ce55ac9)

The loss needs a deleted WAL. The reviewer's probe, 3 runs each on macOS (and
the deleted-WAL case also in the Linux container): WAL deleted after the
pools warmed, so arming fails, then a cancelled writer statement, more writes,
a clean stop: 0 of the 5 saves acknowledged before the cancel are kept, and
the 6 later writes are refused with "disk I/O error (522)". With the files
untouched and arming failed by a cancelled start context, or by a failing
descriptor listing, 11 of 11 are kept; armed normally, 11 of 11. My own spike
matches (0 of 8 kept).

The mechanism: the failed arming leaves the pools' reopen guard off. The
failed detection connection, opened by path, already left a new, empty WAL
at the path. The pool's next connection after the cancel opens by path onto
that WAL; its writes fail with a short read, and at the stop it closes last
and checkpoints the empty WAL instead of the deleted one the other
connections hold.

So the later writes are already refused on main; the bug is the earlier
saves.

### What can make arming fail on a healthy server

Arming runs once, first thing in `Server.Start`, on a context that is never
cancelled except by the stop (`serveOn`'s `delivery`), before the listeners
serve. Each step that can fail, from the code (`watch.arm`,
`internal/sqlstore/livefiles.go`) and a spike:

| Step | Failure | On a healthy server? |
| --- | --- | --- |
| Resolve the folder's symlinks | I/O or permission error | No: the same folder was just opened. |
| Open the detection connection | descriptor limit (EMFILE/ENFILE); the database file missing (`mode=rw` never creates); start context cancelled | Descriptors: only with a limit near the process's count. Spike: lowering `RLIMIT_NOFILE` to the open count plus 0 to 6 failed every arming ("unable to open database file", "open /dev/fd: too many open files"). The default soft limit here is 122,880, and a server holds about 2 descriptors per connection. A cancelled context: a SIGTERM during start, harmless. |
| Read on it | SQLITE_BUSY past the 5 s busy timeout; a disk I/O error; a short read (522) | Busy: no. Spike: another process holding the write lock for 8 s didn't delay arming (2 ms; WAL readers don't wait for a writer), though it failed a save meanwhile. Another process can't take an exclusive lock while the server holds the database (the CLI's `locking_mode=EXCLUSIVE` was refused). A short read means the WAL at the path isn't the one the shared index describes: evidence. |
| List descriptors (`/dev/fd`, `/proc/self/fd`) | EMFILE; the folder missing | EMFILE as above. The folder is always there on macOS and in Linux containers (Docker mounts `/proc`). |
| Find each file's descriptor by identity | a filesystem where `lstat` and `fstat` disagree on device and inode, or report link count 0 for a linked file | Persistent on such a filesystem (old overlayfs, some FUSE, sshfs, NFS). The reviewer found APFS, overlayfs and Colima's FUSE bind mount healthy; sshfs, NFS and 9p are unchecked. |
| Compare (a descriptor named for a path whose file is unlinked) | a file deleted or replaced before arming | Evidence, never a healthy server. |

A slow or busy disk delays arming but doesn't fail it: the context has no
deadline. Not causes: a descriptor number reused mid-listing (skipped by the
before-and-after `fstat`), the macOS `/private/var` path form (resolved
once).

So on a healthy server the transient causes are descriptor exhaustion and a
disk I/O error; the persistent one is a filesystem the identity check doesn't
work on.

### Why not refuse every new connection

The issue's suggested fix would take a healthy server down after a harmless
failure. At arming, server.db's writer pool and both of upkeep.db's pools
hold no connection (spike: signet writer 1 and reader 1, server.db writer 0
and reader 1, upkeep.db 0 and 0), so every write to those two would be
refused from the start. And database/sql drops a connection whose statement
its context interrupted; request contexts reach the database directly, so
one client disconnecting mid-save would end every later save to its signet.

### Is a retry worth it

Yes, cheaply. It fixes the transient causes (descriptors, a disk error), not
a cancelled start (the server is stopping) or an unsuitable filesystem. It
can't turn a real change into "armed": each attempt repeats the whole check,
and a deleted or replaced file still fails the read with a short read or
trips the comparison through the pools' unlinked descriptors. Today a failed
arming fails health and stops the backup until a restart; a retry that
succeeds ends both.

## Design

**Arming's outcome.** Each attempt ends one of three ways:

- *Armed*: as today. The guard compares identities from then on and the
  detection connection closes last.
- *Changed*: evidence that a file changed. The evidence is found before the
  detection connection opens (it would make a new WAL at the path and blur
  deleted into replaced): the process's descriptors are listed, and a
  descriptor named for the database, WAL or shared-memory path whose file is
  unlinked is that file *deleted* (nothing at the path) or *replaced*
  (another file there), once the filesystem has proved its link counts and
  identities on another of the three files (Risks). After the open, a short read on the detection read,
  or the existing comparison, is evidence too; a short read with no unlinked
  descriptor found means the WAL the pools hold is still linked elsewhere,
  and is reported as the WAL *moved away*. These findings latch at once, as
  confirmed findings do (a later look can't clear them: the server still
  writes into the old file), with the existing messages and advice for that
  file and change. No retry follows.
- *Couldn't check*: anything else (descriptor exhaustion, an I/O error, a
  file whose descriptor can't be found by identity, a cancelled context).
  The detection connection closes at once, as the round-2 fix does, so it
  never holds a new WAL and closes last.

**The guard after a failed arming.**

- *Changed*: it refuses every new connection with the files-changed error,
  as an armed guard does once the files change. Connections already open
  keep serving.
- *Couldn't check*: before opening a new connection it makes one arming
  attempt (under the database's arming lock). Armed: it continues as an
  armed guard. Changed: it refuses from then on. Couldn't check again: it
  opens the connection, as main does today.

**Retries.** A database not yet armed is retried at each new pool connection
(above) and by each minute's database files check, which runs in upkeep: no
retry runs in `Start` or the stop path, and none sleeps. An attempt opens one
connection and reads one page; the stop cancels upkeep's context, and an
attempt already running finishes its read (the detection read ignores
cancellation, as today) and closes its connection. `Close` takes the arming
lock, so no attempt opens a connection after it.

**Health and the backup.**

- *Couldn't check* gets its own change kind (`couldn't be checked`) and its
  own advice, apart from the "unchecked" a running check reports: nothing is
  known to be wrong, the server can't notice a deleted or replaced file until
  it can check, and if one is deleted meanwhile a clean stop may lose the
  saves since; restart the server, and if the check still fails the
  filesystem may not support it (some FUSE, sshfs, NFS), in which case keep
  other programs away from the database files. It doesn't latch: a later
  attempt that arms clears it, and the check is then a normal one. The
  backup stays stopped while it can't check (Verify refuses, as today), and
  starts again by its existing route once armed: the daily snapshot task's
  failure retries within the hour with a new generation.
- *Changed* uses the existing messages for the file and change found, and
  stops the backup as those findings do.

**What is still lost when arming never succeeds.** The guard can't tell a
reopen onto another file from a normal one, so a WAL deleted while the
server can't check, followed by an interrupted statement and a clean stop,
can lose the saves since (the reported case, without evidence). Health
says so in the couldn't-check advice, and the docs say it beside what holds
when armed.

## Files that change

- `internal/sqlstore/livefiles.go`: arming's three outcomes, the
  pre-open evidence scan, short-read detection, the attempt function shared
  by `Arm`, the guard and `CheckFiles`, and the new change kind.
- `internal/sqlstore/sqlstore.go`: the guard's behaviour per outcome; the
  arming lock; `Close` closing whichever detection connection armed last,
  after the pools.
- `internal/server/livefiles.go`: the couldn't-check subject and advice;
  `armFiles`' log line per outcome.
- `internal/sqlstore/livefiles_test.go`, `internal/server/livefiles_test.go`:
  the tests under Proof. A small exported test hook in `sqlstore` makes the
  descriptor listing fail, for the server's tests.
- `docs/server.md`: what holds when armed, when arming found a change, and
  when it couldn't check.
- `docs/repository.md`: the lesson that at arming server.db and upkeep.db
  hold no pool connection, so a guard that refuses every new connection
  refuses all their writes.
- `docs/releases/unreleased.md`: a line beside #451's (no `VERSION` bump).

## Order of work

1. The failing test in `internal/sqlstore` for the reported case, counting
   acknowledged saves before and after the cancel separately; it fails on
   main (0 kept).
2. Arming's outcomes and the evidence scan; the guard's behaviour per
   outcome; `Close` order. Step 1 passes; the existing sqlstore tests stay
   green.
3. Retry at connect and in `CheckFiles`; the couldn't-check kind not
   latching; tests for the untouched-files cases and a later successful
   arming.
4. Server: subject, advice, log line; server tests, including the SIGTERM
   during retries.
5. Docs and the repository lesson; full `bin/ci`; Linux runs in the
   container; guard mutations.

## Risks

- **A false "changed" refuses a healthy server's new connections.** Evidence
  is only an unlinked file named for one of the three paths, a short read,
  or the comparison. A filesystem whose link counts or identities are wrong
  (link count 0 for a linked file, `lstat` and `fstat` disagreeing) could
  look like a deletion or a replacement. So the pre-open scan counts an
  unlinked descriptor as evidence only once the filesystem proves itself on
  another of the three files: a held descriptor of it that is linked, with
  the identity `lstat` finds at its path. In the reported case the database
  file proves it; on such a filesystem none does, and the outcome is
  couldn't-check. (All three files changed at once is then couldn't-check
  too; the short read still catches a changed WAL.)
  `TestNoFindingInNormalRunning` and the trixie container cover the normal
  filesystems.
- **An attempt's connection closing last onto a new WAL.** Every attempt that
  doesn't arm closes its connection before returning; `Close` holds the
  arming lock, so none opens after the pools close.
- **A retry at connect slowing requests.** It runs only while a database
  can't be checked and the pool needs a new connection, which after warm-up
  is rare; it costs one open, one read and a descriptor listing (well under
  a millisecond to a few milliseconds).
- **Concurrency.** The guard, the check, Verify and Close read the armed
  state through atomics; attempts serialise on the arming lock. Race runs
  cover it.
- **Must stay true** (the reviewer's list): connections already open keep
  serving after a failed arming; a refusal is an error the client sees,
  never a hang, and the stop finishes within 60 s; a failed arming still
  reports the database, stops the backup, logs its line, gives its message
  and writes the status file; the detection connection closes last when
  armed; the guard covers a writer pool `SetWriteWait` or `SelfCheckpoint`
  replaced; read-only opens and the shipper's connections never arm;
  nothing opens a database file outside SQLite (#450).
- **Race step times.** New server tests are short and sit in the
  `^Test[A-K]` part; I read each step's time after `bin/ci` and report one
  passing about 540 s.

## Proof

All with `GOFLAGS=-count=1`, on macOS and in the Linux development container
(colima), as #451 did.

`internal/sqlstore`:

- **The reported case**: warm, saves, WAL deleted, arming fails as
  *changed*, more saves, a cancelled writer statement, more writes (refused
  with the files-changed error), clean stop: every save acknowledged before
  the cancel is kept, counted apart from those after. Fails on main (0
  kept). The reviewer's probe passes too.
- **Untouched files, arming failed** two ways (a cancelled start context, a
  failing descriptor listing): reads and saves on open connections serve; a
  cancelled writer statement, then later saves succeed; clean stop keeps
  every acknowledged save.
- **A later attempt arms**: listing fails at start, then works; the next new
  connection arms, the couldn't-check finding clears, and a WAL deletion
  after that is refused and keeps the saves, as an armed database does.
- **Each kind of evidence** gives its outcome and finding: an unlinked WAL,
  an unlinked database file (replaced and deleted), a short read with the WAL
  moved away.
- **Close order**: after a later arming, the detection connection closes
  last (save counting, as `TestCloseKeepsTheSavesOfADeletedWAL`).
- The existing tests the reviewer listed stay green.

`internal/server`:

- A failed arming (listing failure hook) at start: the database files check
  fails with the couldn't-check message and its advice, distinct from the
  deleted-WAL message; the backup check fails; the status file is written;
  saves serve; a client's save interrupted mid-statement, then later saves
  succeed.
- The reported case on a signet through the real stop path (`serveOn`): WAL
  deleted before `Start`, saves, an interrupted writer statement, then a
  clean stop keeps every save acknowledged before the interruption; the
  check shows the WAL deleted, not "couldn't check".
- A SIGTERM during retries: with the listing failing, the stop (context
  cancel through `serveOn`) returns within a bound well under 60 s and
  keeps every acknowledged save.
- The existing tests the reviewer listed stay green.

Guards: each guard (the guard's refusal on *changed*, the attempt at
connect, the attempt's connection closing on failure, `Close`'s lock, the
pre-open scan, the short-read classification) is removed in turn, one at a
time in a worktree of its own, and its test must fail; the PR records which.

`bin/ci` through the slot wrapper, reading each race step's time.

## Rollback

Revert the PR. No schema, state file field or stored data changes: the new
change kind appears only in the live status file, which a server rewrites
each minute and removes at its stop, and in health messages.
