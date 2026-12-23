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

How the design meets the first point: its evidence is a comparison of the
files at the three paths with what each live pool connection opened (Design),
which catches every case the requester listed (an unlinked file named for a
path is a file no longer at its path) plus a WAL moved away. A short read
while arming stays evidence too; the descriptor listing only words the
finding.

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
serve. Each step that can fail, from main's code (`watch.arm`,
`internal/sqlstore/livefiles.go`) and a spike. Under this design an arming
failure only stops the minute check's descriptor comparison and the backup;
the guard's evidence (Design) needs none of these steps.

| Step | Failure | On a healthy server? |
| --- | --- | --- |
| Resolve the folder's symlinks | I/O or permission error | No: the same folder was just opened. |
| Open the detection connection | descriptor limit (EMFILE/ENFILE); the database file missing (`mode=rw` never creates); start context cancelled | Descriptors: only with a limit near the process's count. Spike: lowering `RLIMIT_NOFILE` to the open count plus 0 to 6 failed every arming ("unable to open database file", "open /dev/fd: too many open files"). The default soft limit here is 122,880, and a server holds about 2 descriptors per connection. A cancelled context: a SIGTERM during start, harmless. |
| Read on it | SQLITE_BUSY past the 5 s busy timeout; a disk I/O error; a short read (522) | Busy: no. Spike: another process holding the write lock for 8 s didn't delay arming (2 ms; WAL readers don't wait for a writer), though it failed a save meanwhile. Another process can't take an exclusive lock while the server holds the database (the CLI's `locking_mode=EXCLUSIVE` was refused). A short read means the WAL at the path isn't the one the shared index describes: evidence. |
| List descriptors (`/dev/fd`, `/proc/self/fd`) | EMFILE; the folder missing | EMFILE as above. The folder is always there on macOS and in Linux containers (Docker mounts `/proc`). |
| Find each file's descriptor by identity | a filesystem where `lstat` and `fstat` disagree on device and inode, or report link count 0 for a linked file | Persistent on such a filesystem (old overlayfs, some FUSE, sshfs, NFS). The reviewer found APFS, overlayfs and Colima's FUSE bind mount healthy; sshfs, NFS and 9p are unchecked. |
| Compare (a descriptor named for a path whose file is unlinked) | a file deleted or replaced before arming | A real change, never a healthy server; under this design the record comparison has found it first. |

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
can't turn a real change into "armed" once every attempt first compares the
files at the paths with what the live connections opened (Design): on main
alone it can (a WAL renamed before arming arms onto a new, empty WAL,
review 1's H1). Today a failed
arming fails health and stops the backup until a restart; a retry that
succeeds ends both.

## Design

The pools' guard (`sqlstore`'s connector) already sees every pool connection
open. This change has it also see each one close, and remember what each
opened. Evidence that a file changed then comes from comparing the files at
the paths with what the live connections opened, with `lstat` alone: no
descriptor listing, no folder test, nothing that can't run on a healthy
server. Arming keeps its job (the detection connection that closes last, and
the minute check's descriptor comparison), and its failure means only that
the minute check can't run.

### What each connection opened

- **The guard wraps each driver connection** it opens. The wrapper forwards
  every optional interface the driver's connection implements (`Pinger`,
  `Execer`, `ExecerContext`, `Queryer`, `QueryerContext`,
  `ConnPrepareContext`, `ConnBeginTx`, `SessionResetter`, `Validator`;
  spike) and tells the guard when the connection closes.
- **Opening** runs under the database's connection lock: `lstat` the
  database, WAL and shared-memory paths; refuse if the database is closed or
  *changed*; refuse and latch *changed* if any live connection's record, or
  the armed identities, differ from what is at the paths; otherwise open,
  `lstat` again, and record the three identities as the new connection's.
  If the second look differs from the first while a pool connection or the
  armed detection connection was live across the open, a file changed during
  the open: *changed* latches, and `Connect` returns the files-changed error
  and keeps the new connection aside, never handed to database/sql (closing
  it could make it the last; serving it would write into the new WAL, and a
  later checkpoint of the old WAL writes old pages over saves already
  checkpointed: the attacker's probe ended with 4 rows of 9). With no live
  connection, the first open creates the WAL and shared-memory file, and
  another process's last close may delete them meanwhile: both are normal,
  and there is no record to protect, so the two looks don't count then.
  While one of ours is live, no other connection can delete them: it holds
  the shared lock, and our own closes are serialised by the lock. A connection opens its WAL during its own open (spike: a
  never-used connection held the WAL), so its record is the WAL it holds.
- **Closing** runs under the same lock and removes the record. With no live
  connection there is nothing to compare, and SQLite's last close has
  deleted the WAL legitimately; the next open records afresh.
- **The minute check and every arming attempt** run the same comparison
  under the lock, whether or not the database is armed: it needs no
  descriptor listing. So a WAL deleted while the server can't check shows
  in health within a minute, labelled, and turns the database *changed*.
  `DB.Close` runs no comparison of its own: every pool connection compares
  as database/sql returns it, while it still counts as live (A returned
  connection compares first), so the pools' closes inside `DB.Close` find a
  change since the last look, and it closes in the *changed* order (Keeping
  the saves once changed), not in database/sql's. A separate comparison in
  `DB.Close`, planned here, would then have found nothing those closes
  hadn't and no test could exercise it, so it was removed (#462).

Holding the lock across opens, closes and comparisons means no comparison
sees a first open half done or a last close half done, which is where a
descriptor listing found false evidence (the attacker's probe: 35,450 of
81,076 looks beside a connection that opened and closed in a loop). SQLite's
own lifecycle never changes a file a live connection opened: it deletes the
WAL and shared-memory file only at the last close, and a WAL restart or a
`journal_size_limit` cut keeps the inode.

Evidence, any of which latches *changed*:

- a live connection's (or the armed) database, WAL or shared-memory file is
  not the file at its path, or nothing is there;
- the two looks around an open differ;
- a short read on the detection read while arming.

This catches review 1's H1 (a WAL renamed before arming: nothing at the WAL
path), its M1 cases (a database file replaced with its WAL and
shared-memory file deleted: another file at the database path; all three
deleted), the attacker's move between a look and an open (the old
connections' WAL is no longer at the path), and a move while a connection
opened during a failed arming, so no "blind" state is needed. It compares
`lstat` with `lstat`, as the armed guard on main does, so a filesystem whose
`fstat` and `lstat` disagree doesn't matter. A filesystem whose inode
numbers aren't stable would give false evidence, as main's armed guard
already would.

**Labels.** Advice depends on which file and how it changed. A WAL or
shared-memory file missing reads *deleted*, another file there *replaced*;
their advice is the same either way. For the database file, another file
there is *replaced*. Nothing there is *deleted* or *moved away*, told apart
by the descriptor listing (an unlinked descriptor named for the path) when
it can run, else *missing*, whose advice covers both.

### Outcomes of an arming attempt

- **Armed**: the comparison passes, the detection connection opens and reads,
  and the descriptor listing records its identities, which must be the
  live connections' records. The detection connection is kept and closes
  last. `Arm` at start then warms the pools outside the lock, as today; a
  warm-up failure leaves the database armed and is logged (the guard checks
  every later open). A later arming doesn't warm.
- **Changed**: the evidence above. The findings latch with the existing
  messages and advice for that file and change. When the comparison found
  it, the detection connection was never opened; when the read or the
  listing found it after the open, the connection is closed before the
  attempt returns. No retry follows.
- **Couldn't check**: the detection connection couldn't open or read, the
  listing failed, or a file's descriptor couldn't be found by identity (a
  filesystem the listing doesn't work on, descriptor exhaustion, an I/O
  error, a cancelled context). The detection connection, if opened, is
  closed before the attempt returns. The guard is unaffected: it keeps
  comparing records, which needs no listing.

### The guard per state

- **Not changed** (before arming, armed, couldn't check): opens a connection
  when the comparison passes, as above; armed identities count as one more
  record. While couldn't-check, an open also makes one arming attempt first
  (skipped while the last attempt was under a second ago). The attempt takes
  the connection lock itself, before the open takes it, never nested, so its
  detection connection opens and closes serialised with the pools' (an
  unserialised last close of it would look like a change to an overlapping
  open).
- **Changed**: refuses every new connection with the files-changed error.
  Connections already open keep serving.
- **Closed**: refuses.

### Keeping the saves once changed

Refusing new connections isn't enough when a connection on another WAL
already exists: a WAL deleted between two of `New`'s opens leaves the writer
on the old WAL and a reader on a new one; once the writer is dropped, the
reader closes last and the saves are lost, though the evidence was there at
`Start` (the attacker's probe: 0 of 7). So once *changed*:

- **A pool connection being closed is kept open** by the wrapper instead
  (database/sql has dropped it; SQLite hasn't), until `DB.Close`.
- **`DB.Close` decides the order** of every pool connection's close and the
  detection connection's, by which WAL holds the saves (below).

**Which WAL holds the saves: an invariant, not a record.** Every
connection the guard hands to database/sql passed its comparison (the
files at the paths before its open equal every live connection's record and
the armed identities) and found the same files after its open. So, by
induction over opens:

- while any served connection or the armed detection connection is live, a
  new connection is served only if it opened exactly their files;
- a served connection can record other files than an earlier one only when
  no served connection and no armed detection connection is live, so no two
  served connections that are live at the same time, or kept, are on
  different WALs; and the armed detection connection is on theirs;
- a connection that opened other files (a change during its open) is kept
  aside and never served, so it never ran a statement and holds no save.

Every acknowledged save is therefore in the one WAL the served connections
(live or kept) and the armed detection connection share. No record of which
connection last wrote is needed, so a future save by `INSERT … RETURNING`
outside a transaction can't be missed (review 2's L1, dropped in favour of
this; the lead's ruling). `TestAChangeDuringAnOpenIsNeverServed` pins it:
changes inside the guard's window (the R7 and R8 shapes) keep the
connection aside, every later reopen is refused, and the live connections'
records stay equal.

**The order.** Once *changed*, `DB.Close` closes, in turn:

1. the connections kept aside (opened during a change, never served) on
   the server's own database file; one kept aside on another database
   file (a valid database put at the path during its open) is never
   closed: SQLite tracks its locks apart from the server's connections, so
   its close would count as the last and copy the server's WAL, opened by
   path, into that other file, then delete the WAL (the second code
   attacker review: 8 rows written into the other file;
   `TestADatabaseReplacedDuringAnOpenIsNotWritten`). Left open it blocks no
   close of the server's, and a process exit runs no checkpoint;
2. the served connections, kept or live, each after a `SELECT 1`;
3. the detection connection, if armed.

SQLite copies a WAL into the database only at the last close, and only that
connection's WAL; every connection in groups 2 and 3 holds the saves' WAL,
so whichever closes last copies it in. Not changed, the order is main's:
pools, then the detection connection.

Closing group 1 before group 2 is a precaution, not shown necessary by a
test: a connection kept aside never ran a statement and holds no save, and
with the two groups reversed every save was kept in all of #462's tests and
the reviewer's probes, on macOS and Linux (#462 code review, #464). It costs
nothing, so it stays.

With three WALs (the lead's question): the detection connection on A from
arming, a writer opened while A was deleted inside its open (B), and
another opened during a second change (C). Both B and C connections are
kept aside; the second is in fact never opened, since the first change
latched and every later open is refused. So the order is B (and C), then
the served connections on A, then the detection connection on A: every save
acknowledged on A is kept. The reviewer's R7 runs exactly this and keeps 8
of 8.

**Saves in two WALs can't happen through the guard**: a save is acknowledged
only by a served connection, and served connections share one WAL. What
remains is a connection outside the pools (Close; What is still lost).

**The bound on kept connections.** Once *changed*, the guard refuses every
new connection, so a dropped connection is never replaced: the connections
live and kept together never exceed what the pools held at the change, at
most their limits (1 writer and 4 readers per database), each with about 2
descriptors. Repeated interrupted statements after a change (client
disconnects) each drop one connection into the kept set until the pools are
empty; from then every use of that database is refused with the
files-changed error the client sees, and nothing more is kept. Memory and
descriptors stay at most what the pools held while healthy. A test
interrupts statements on every pool connection after a change, then more,
and counts the kept connections and the process's descriptors.

**An interrupted connection closes clean.** SQLite stops a close's
checkpoint with `SQLITE_INTERRUPT` while the connection's interrupt flag is
set, and the flag clears only when that connection's next statement starts;
a connection database/sql dropped after an interrupted statement never runs
one, so closing it last would copy nothing (the attacker's probe: 0 of 8,
and 8 of 8 after a `SELECT 1` on it). So before closing any kept
connection, and before any close of a connection returned after `DB.Close`
finished, the guard runs `SELECT 1` on it (no read transaction, so it works
whatever the WAL).

### Close

`DB.Close` sets the closed flag under the connection lock (so no open
starts after it) and releases the lock, closes the pools, and waits for the
live pool connections to finish closing (database/sql closes a connection in
use only when it is returned), until a deadline its caller gives;
`Server.Close` gives every database one shared deadline, 10 s from its
start. Once *changed*, the wrapper keeps each of those closes, so `DB.Close`
then closes them and the detection connection in the order above. Not changed, the pools' connections close as they go
and the detection connection, if it armed, closes last. No other detection
connection is ever kept.

A pool connection still in use at the deadline is closed by database/sql
when it is returned, after `DB.Close` has finished; the wrapper then closes
it at once, never keeps it, after the same `SELECT 1`. It is a served
connection, so by the invariant it holds the saves' WAL, and closing last
it copies them in. Without the `SELECT 1`, one whose statement was
interrupted copied none (the code attacker review: 0 of 8;
`TestALateInterruptedCloseKeepsTheSaves`).

**A returned connection compares first.** Every pool connection's close
(database/sql returning it) compares the files before the connection stops
counting as live. Without that, with arming failed there is no detection
connection, and after a WAL deletion nothing had looked at, each
interrupted connection closed at once: the last copied nothing in and later
saves went, unreported, into a new WAL (the code attacker review: 0 of 8,
with every pool connection's request cancelled together;
`TestAReturnedConnectionComparesFirst`). Comparing at the return finds the
deletion while the connection still holds the WAL, so it is kept.

**The stop's time.** `serveOn` allows 10 s for the HTTP shutdown and 10 s for
the last upload; `Server.Close` then closes every database within one shared
10 s deadline, plus a detection read already running (at most the 5 s busy
timeout): about 35 s, within launchd's 60.

**Lock discipline.** The connection lock is held only around an open with
its two looks, a close with its record, a comparison, and an arming attempt.
It is never held while `DB.Close` closes the pools (a pool's close re-enters
the wrapper's close, which takes the lock) or while it waits for in-use
connections (a condition variable on the live count). The wrapper's close
runs under database/sql's per-connection mutex and then takes the lock;
nothing takes them in the other order. Opens (up to the 5 s busy timeout)
and a last close's checkpoint run under the lock, so other opens and the
minute check wait behind them; that is rare and accepted.

### Retries

A database that couldn't be checked is retried at a new pool connection
(above) and by each minute's database files check, which runs in upkeep. No
retry runs in `Start` or the stop path, and none sleeps. The stop cancels
upkeep's context; an attempt already running finishes its read (the
detection read ignores cancellation, as today, bounded by the 5 s busy
timeout) and closes or keeps its connection before `Close` takes the lock.

### Health and the backup

- **Couldn't check** gets its own change kind (`couldn't be checked`) and
  advice, apart from the "unchecked" a running check reports: nothing is
  known to be wrong; the server still compares its files each minute and
  refuses connections onto changed files, but it can't run the descriptor
  check that confirms which file it holds, and the backup has stopped. Restart the
  server; if it still can't check, the filesystem may not support the check
  (some FUSE, sshfs, NFS). It doesn't latch: a later attempt that arms
  clears it. The backup stays stopped meanwhile (Verify refuses, as today),
  and starts again once armed through its existing route: the snapshot
  task's failure retries within the hour (`upkeep.RetryFailed`) and begins a
  new generation.
- **Changed** uses the existing messages and advice for the file and
  change. When arming never succeeded, Verify refuses (there are no armed
  identities to verify against), so the backup has stopped whatever changed:
  a database file deleted or missing then gets the "backup has stopped too"
  advice, not "wait for the backup check".

### What is still lost

- **A change in place**: a WAL truncated, or another file's bytes copied
  over the database file or the WAL, keeps the inode and isn't seen. A
  truncated WAL's saves are gone whatever the server does.
- **A database file deleted or moved away** can't be opened again, as the
  docs already say: SQLite's limit.
- **A connection on another WAL outside the pools**: the backup shipper's
  connections and the detection connection open by path outside the guard.
  The shipper's close before their database, so they never close last; the
  detection connection opens only after the comparison passes.
- **A deletion during `New`'s opens** refuses the start (the guard refuses
  the open that would make a new WAL beside a connection holding the old
  one): the error names the file and the change, says the saves made before
  are kept, and says to keep other programs off the files and start again;
  the failed start closes in the *changed* order, so the next start, with
  nothing else changing, succeeds with every save present (the requester's
  two conditions). `TestStartRefusesAWALChangedDuringStartup` proves both
  from five saves left in a crash-left WAL, checked by content (#464). As
  built, the upgrade probe's check connection closes last when
  `signetdb.Open` replaces the writer pool, and copies that WAL in before
  the deletion, so the WAL deleted there is empty; the test's second case
  holds a connection of its own across that close, so the deleted WAL holds
  the saves and only the refused start's close copies them in. That case's
  refusal fails inside SQLite (a short read) before the guard's, and the
  error is the plain "cannot open its database for serving", without the
  wording above: a known gap, left to a follow-up. A deletion
  between two handles' opens (one closed before the next opens) is no
  change: the last close removed the WAL itself.
- **When arming never succeeds**, the guard still protects the saves,
  through the comparisons at every open, every return of a connection
  (`DB.Close`'s closes of the pools included) and the minute check; what is
  lost is
  the descriptor check and the backup, as health says.

### How the earlier holes are closed

The first attacker pass on this plan's previous revision found three high
holes; each is closed by the records and has its test (Proof):

- **A WAL moved between a passing check and a pool connection's open, armed
  over later.** The new connection records the WAL it opened; the old
  connections' records still name the moved WAL, which is no longer at the
  path, so the next comparison (the next open, the minute check, an arming
  attempt) is evidence, and no attempt arms. If the move lands inside the
  open itself, the two looks differ and *changed* latches at once. Test: a
  move during a pool connection's open (hook), then saves counted at the
  clean stop, and no later arming.
- **False evidence from a listing racing SQLite's first open and last
  close.** Evidence no longer comes from a listing, and the comparison runs
  under the lock every pool open and close takes, so it never sees either
  half done. Test: the last pool connection opening and closing in a loop
  beside the minute check and arming attempts, with no finding.
- **A WAL deleted between two of `New`'s opens, saves lost despite the
  evidence.** The comparison at `Start` finds the two records disagree
  (*changed*); the dropped writer is kept, and `Close` closes the saves'
  WAL's connections last. Test: a deletion between `New`'s opens, a
  cancelled writer statement, saves counted at the clean stop.

A second attacker pass on this design found three more, closed above: an
interrupted kept connection closing last copies nothing (the `SELECT 1`
before each kept close); the connection changed during its own open must
never serve (`Connect` refuses and keeps it aside); and the two looks fired
on every first open (they count only while a connection of ours was live,
and the arming attempt's detection connection opens and closes under the
lock). Each has its test under Proof.

## Files that change

- `internal/sqlstore/sqlstore.go`: the guard's connection wrapper, records,
  connection lock, closed flag, kept connections and `Close` order.
- `internal/sqlstore/livefiles.go`: arming's outcomes using the comparison,
  short-read evidence, the attempt shared by `Arm`, the guard and
  `CheckFiles`, labels, the new change kind, Verify for a changed database
  that never armed.
- `internal/server/livefiles.go`: the couldn't-check subject and advice,
  the advice for a changed database that never armed, `armFiles`' log line
  per outcome.
- `internal/sqlstore/livefiles_test.go`, `internal/server/livefiles_test.go`:
  the tests under Proof. A small exported test hook in `sqlstore` makes the
  descriptor listing fail, for the server's tests.
- `docs/server.md`: what holds when armed, when a change was found, and
  when the server couldn't check.
- `docs/repository.md`: lessons: at arming server.db and upkeep.db hold no
  pool connection, so a guard that refuses every new connection refuses all
  their writes; a WAL renamed away passes a read and an "is it held"
  descriptor check, and a descriptor listing races SQLite's first open and
  last close, so evidence compares what each connection opened, under a
  lock its opens and closes take.
- `docs/releases/unreleased.md`: a line beside #451's (no `VERSION` bump).

## Order of work

1. The failing tests in `internal/sqlstore` for the reported case, the moved
   WAL and the deletion between `New`'s opens, counting acknowledged saves
   before and after the cancel separately; all fail on main.
2. The wrapper, records and lock; the comparison as evidence; the guard per
   state; kept connections and `Close`. Step 1 passes; the existing sqlstore
   tests stay green.
3. Arming's outcomes; retries at connect and in `CheckFiles`; the
   couldn't-check kind; the untouched-files and later-arming tests.
4. Server: subjects, advice, log line; server tests, including the SIGTERM
   during retries and the backup's restart.
5. Docs and the repository lessons; full `bin/ci`; Linux runs in the
   container; guard mutations.

## Risks

- **A false "changed" refuses a healthy server's new connections until a
  restart.** The comparison runs only under the lock that opens and closes
  take, so it never sees a half-done first open or last close, and SQLite
  never replaces a file a live connection opened. Connections outside the
  pools (the shipper's, a read-only `server status` in another process) can
  close last only when no pool connection is live, and then there's no
  record to compare. `TestNoFindingInNormalRunning`, `TestNoFindingUnderLoad`
  and a new test that opens and closes the last pool connection in a loop
  beside the minute check, plus the trixie container, cover it.
- **The wrapper hides a driver interface** (the driver's connection has no
  `NamedValueChecker`, and nothing here calls `Conn.Raw`). database/sql picks behaviour by
  type assertion; the wrapper forwards exactly the interfaces the driver's
  connection implements, and a test asserts the set matches, so a driver
  upgrade that adds one fails the test rather than silently losing it.
- **The lock slows connections.** Opens and closes are rare after warm-up.
  A last close can checkpoint a long WAL while holding the lock; opens wait
  meanwhile, which happens only when a pool has emptied.
- **Kept connections.** Only once *changed*, and never more than the pools
  held at the change (Keeping the saves once changed).
- **`Close` waits** up to 10 s for in-use pool connections; the server's
  stop has ended its requests and loops by then, well within launchd's 60 s.
- **Must stay true** (the reviewer's list): connections already open keep
  serving after a failed arming; a refusal is an error the client sees,
  never a hang; a failed arming still reports the database, stops the
  backup, logs its line, gives its message and writes the status file; the
  detection connection closes last when armed; the guard covers a writer
  pool `SetWriteWait` or `SelfCheckpoint` replaced; read-only opens and the
  shipper's connections never arm; nothing opens a database file outside
  SQLite (#450).
- **Race step times.** New server tests are short and sit in the
  `^Test[A-K]` part; I read each step's time after `bin/ci` and report one
  passing about 540 s.

## Proof

All with `GOFLAGS=-count=1`, on macOS and in the Linux development container
(colima), as #451 did. Each test marked "fails on main" is run on main's code
on both systems and the result recorded in the PR.

`internal/sqlstore`:

- **The reported case**: warm, saves, WAL deleted, arming *changed*, more
  saves, a cancelled writer statement, more writes (refused with the
  files-changed error), clean stop: every save acknowledged before the
  cancel is kept, counted apart from those after. Fails on main (0 kept).
  The reviewer's probe passes too.
- **A moved WAL** (review 1's H1) before arming, and **a move during a pool
  connection's open** while couldn't-check (a test hook in the open):
  *changed*, new connections refused, every acknowledged save kept at the
  clean stop, and no later attempt arms. Fails on main (0 of 11).
- **A deletion between `New`'s opens** (the writer before, a reader after):
  *changed* at arming; a cancelled writer statement; clean stop keeps every
  acknowledged save (the kept writer closes last). Fails on main (0 of 7).
- **Each kind of evidence** gives its finding and label: WAL deleted;
  database file replaced with its WAL and shared-memory file deleted
  (*replaced*, refused); all three deleted; the database file moved away
  (*moved away* with the listing, *missing* without); a short read after the
  comparison (a test hook).
- **No false evidence**: the last pool connection opening and closing in a
  loop beside the minute check and arming attempts, a few thousand rounds.
- **Untouched files, arming failed** (the reviewer's b1, a cancelled start
  context, and b2, a failing listing): reads and saves on open connections
  serve; a cancelled writer statement, then later saves succeed; clean stop
  keeps every acknowledged save.
- **A later attempt arms**: listing fails at start, then works; the next new
  connection's attempt arms, the couldn't-check finding clears, and a WAL
  deletion after that is refused and keeps the saves. Under the race
  detector, with several connections opening meanwhile.
- **Warm-up failing** at start leaves the database armed and guarded.
- **Close**: an open after `Close` is refused; a connection in use at
  `Close` closes before the detection connection (saves counted); a kept
  connection that was interrupted and is the only one on the saves' WAL
  closes last and keeps every save (the `SELECT 1`; fails without it, 0
  kept); the connection that changed during its open is never served (a
  write through the pool then fails with the files-changed error).
- **No false "changed" from first opens**: the pool emptied and reopened in a
  loop, beside another process's connection closing last and a
  couldn't-check attempt's detection connection, with no finding.
- **The wrapper's interfaces** match the driver connection's.
- **A connection's open alone creates the WAL it records**: with no
  connection open (the WAL and shared-memory file gone), one fresh writer
  connection and one fresh reader connection, with no statement run, each
  leave both files at their paths, held by them (review 2's L3; a driver or
  settings change that delays the WAL's open fails here, not as a false
  *changed* on a healthy server).
- **The comparison runs while couldn't-check**: listing failing, a WAL
  deleted: the minute check reports it *deleted* within one run and the
  database turns *changed*; and **at `DB.Close`**: a WAL deleted while
  couldn't-check with no look since, a pool connection interrupted and
  returned during the stop: the close keeps every acknowledged save. The
  comparison is the one every returned connection makes (review 2's M1
  asked for one in `DB.Close` before the pools close; the pools' closes
  make it, while each connection still counts as live, so `DB.Close` needs
  none of its own); `TestCloseWaitsForAConnectionInUse` checks the saves
  are in the database file when `Close` returns.
- **The bound on kept connections**: after a change, statements interrupted
  on every pool connection and then more: the kept set never exceeds what
  the pools held, later uses are refused with the files-changed error, and
  the process's descriptor count stays at most its count before the change.
- **The invariant**: changes inside the guard's window (hook), armed and
  unchecked, keep exactly one connection aside, refuse every later reopen,
  and leave the live connections' records equal; the clean stop keeps every
  acknowledged save (`TestAChangeDuringAnOpenIsNeverServed`; R7 and R8).
- **The reviewer's review-2 probes** (R1 to R8) pass on the code head:
  a WAL moved before arming (every save kept); moved after arming with a
  cancelled writer; the false-evidence controls (a hard link beside the WAL,
  one renamed back over its own path: same inode, no finding); a WAL replaced
  by a byte copy (*replaced*); 200 cancelled statements per pool after a
  deletion (descriptors bounded as above); healthy load with cancelled reads
  and every idle connection closed and reopened (no finding); three WALs
  (above); a WAL deleted around a pool open (*deleted*).
- The existing tests the reviewer listed stay green.

`internal/server`:

- A failed arming (listing hook) at start: the database files check fails
  with the couldn't-check message and advice, distinct from the deleted-WAL
  message; the backup check fails; the status file is written; saves serve;
  a save interrupted mid-statement, then later saves succeed.
- **The backup starts again** after a later arming: listing restored, the
  minute's check arms, the database files check passes, the snapshot task's
  retry begins a new generation and the backup check passes.
- **The reported case for a signet, server.db and upkeep.db** through the
  real stop path (`serveOn`), as #451's clean-stop tests: the test holds a
  pool connection open on each from before `Start` (upkeep.db holds none at
  arming otherwise, so its WAL would be gone already), saves, WAL deleted,
  `Start`, more saves, an interrupted writer statement, a refused write,
  clean stop: every save acknowledged before the interruption is kept; the
  check shows the WAL deleted, not "couldn't check".
- **A SIGTERM during retries**: with the listing failing, the stop (context
  cancel through `serveOn`) returns well within 60 s and keeps every
  acknowledged save.
- The existing tests the reviewer listed stay green.

**Guards**, each removed in turn, one at a time in a worktree of its own,
and its test must fail; the PR records which: the comparison at open; the
second look around an open; the lock around closes; the refusal on
*changed*; keeping a dropped connection once changed, and closing the
connections kept aside first; the detection connection never opened when the
comparison found evidence, and closed when evidence came after; `Close`
closing a detection connection last only when it armed; the closed flag;
`Close`'s wait for in-use connections; the `SELECT 1` before a kept
connection's close; the files-changed error for a connection changed during
its open; the two looks counting only with a live connection; Verify
refusing for a database that never armed.

`bin/ci` through the slot wrapper, reading each race step's time.

## Rollback

Revert the PR. No schema, state file field or stored data changes: the new
change kind appears only in the live status file, which a server rewrites
each minute and removes at its stop, and in health messages.
