# Plan: Notice when a live database's WAL is deleted or replaced under the server

## Issue

Closes [#451](https://github.com/acoz-labs/mandalore/issues/451). Merge only;
a later release carries it.

If another process deletes or replaces the write-ahead log (WAL) a running
server holds open, the server keeps saving into a file nobody else can see.
Today nothing reports it: health says every backup destination is current, a
forced kill loses every save since, and the integrity check still says `ok`
(#450's step 0). This change makes the server notice within about a minute,
fail health with the remedy, stop calling that database's backup current, and
keep `server status` from hiding the problem. The alarm latches until the
server restarts. It doesn't repair anything: the requester declined
self-recovery (acceptance 5), and the design they considered is kept under
[Self-recovery: considered, not adopted](#self-recovery-considered-not-adopted).

**The trap.** POSIX locks belong to the process and the file, and closing any
descriptor of a file drops every lock the process holds on it. SQLite locks the
database file and its `-shm` file. So the detection must never open (and so
later close) `signet.db`, `server.db`, `upkeep.db` or their `-shm` files in the
server process. That was #450's bug.

**Spike** (synthetic data, the pinned driver, `$RETAINED/spike`). A database in
WAL mode through `modernc.org/sqlite`, one save, then the WAL deleted, then a
new file put at its path:

| | macOS 27 arm64 (APFS) | Linux arm64 (container filesystem) |
| --- | --- | --- |
| How SQLite's WAL descriptor was found | `F_GETPATH` on each descriptor | `readlink /proc/self/fd/N` |
| Path reported after the delete | the old path, unchanged | the old path plus ` (deleted)` |
| `fstat` after the delete | same inode, link count 0 | same inode, link count 0 |
| After a new file at the path | descriptor's inode differs from the path's | same |

So the server can see, without opening anything, that the WAL SQLite writes to
is not the file at the WAL's path.

## Files that change

- `internal/sqlstore/livefiles.go` (new), with `livefiles_darwin.go` and
  `livefiles_linux.go` for the one call that names a descriptor's path: arming
  (the detection connection and the recorded identities) and the check
  described below. `DB` keeps the latched findings, so the shipper and health
  read them without checking again, and gives the shipper the recorded
  identities to compare.
- `internal/backup/shipper.go`, `failure.go`: `Source` gets a `Files`
  value from the database: its latched finding and the recorded identities.
  `Start`, `Poll` and `Checkpoint` compare before reading the WAL and refuse on
  a WAL or shared-memory file mismatch or finding, and the stream is failing
  with a new fixed-vocabulary failure class. A database file change alone
  doesn't stop it, and the shipper reads the database file's size and time
  from the server's open descriptor (code review round 1, H1, below).
- `internal/server/livefiles.go` (new): the `database files` upkeep task, its
  messages, and the server's status file.
- `internal/server/upkeep.go`: registers the task for each signet and for
  `server` (`server.db` and `upkeep.db`), and `backupHealth` fails at once for
  a stream whose shipper refuses its database, asking the shipper's own
  question rather than reading the latched findings.
- `internal/server/server.go`: arms detection at the top of `Start`, passes
  `Files` to each shipper, and removes the status file at a clean stop.
- `cmd/mandalore/server_launchd.go` and its test: `ExitTimeOut` 60 in the
  agent's plist ([below](#a-60-second-stop-under-launchd-adopted)).
- `docs/deploy/local.md`: the key, and how an existing install gets it.
- `docs/releases/4.0.1.md`: a dated correction of launchd's default stop
  timeout, 5 seconds, not 20.
- `internal/server/creed.go`: a start-notice rank for `database files` lines
  above other failing lines, so the size cap drops them last.
- `internal/server/admin.go`: `server status` reads the status file first and
  doesn't open a database it shouldn't (below).
- Tests: `internal/sqlstore/livefiles_test.go`,
  `internal/backup/livefiles_test.go`, `internal/server/livefiles_test.go`.
- `docs/server.md`: the new check in the upkeep table, and the section the
  message names, "A deleted or replaced write-ahead log": the existing "If
  the server holds a deleted WAL" text, renamed and made version-neutral, with
  the stop under each supervisor (below). The 3.0.0 to 4.0.0 advice links to
  it.
- `docs/releases/unreleased.md` (new, as #450 did): the note for the next
  release, with the steps for existing launchd installs.
- `docs/repository.md`: a lesson on finding SQLite's own descriptors: list
  the descriptor folder and use `readlink`, `fstat(N)` and `F_GETPATH` only,
  never open `/dev/fd/N` or `/proc/self/fd/N`, which reopens the file and
  drops its locks when closed; and never take a pool connection to inspect a
  database whose files may be gone, since a new connection recreates them.

### How the check compares the WAL it holds with the file on disk

**Arming.** Every start deletes and recreates each database's WAL while it
opens: closing a database's last connection makes SQLite delete its WAL, and
startup does that once for `server.db` (`SetWriteWait` replaces the writer
pool), once for `upkeep.db` (`SelfCheckpoint` does) and three times for each
signet (`openSignet`'s probe open and its close, then `OpenServiceDB`'s
writer replacement). Detection therefore arms in `Server.Start`, before
anything else there runs, once every database is open; nothing reopens a
database after that until the stop.

**The detection connection (one per database).** Arming opens one dedicated
connection per database, through SQLite, outside the pools, runs one read on
it so SQLite has `D`, `D-wal` and `D-shm` open for it, and holds it for the
server's life. It is never taken from or given back to a pool and never
reopened; it closes, through SQLite, only at the stop. It is opened as the
reader pool's connections are, read-write with `query_only(1)`, not with
`mode=ro`: a connection opened read-only can't checkpoint, so if it closed
last it would drop a deleted WAL's frames (see "Close order" below). Because
of it:

- SQLite never deletes the WAL while the server runs (it deletes it only when
  the process's last connection closes), so the identity of each of the three
  files is fixed from arming to the stop. Arming records them (device and
  inode), read from that connection's own descriptors.
- The old WAL's descriptor, and with it the evidence and the saves, stays open
  whatever the pools do: `database/sql` closes extra idle connections, and the
  driver drops a connection whose statement was interrupted.
- The check never needs a new connection. A new connection after a deletion
  fails its first read (`disk I/O error`, 522) and leaves a new, empty `-wal`
  at the path, which would hide the deletion.

**No read transaction between scans.** Each run's read is one statement in
autocommit mode, its rows read to the end and closed, so the connection holds
no read transaction when the run ends. A held read would pin the WAL at its
point and stop it from restarting, which would undo #446's bound on the WAL.
No `BEGIN` is ever issued on it.

**Close order.** SQLite copies a WAL into its database, a deleted WAL
included, only when the process's last connection to that database closes,
and only if that connection can write. The plan review measured it with the
pinned driver on macOS and Linux: a writer and a `mode=ro` connection, 5
saves, the WAL deleted, 5 more saves, then a clean close of both. With the
read-only connection last, nothing was kept, not even the table made before
the deletion; with it first, 10 of 10. So `sqlstore.DB.Close` first closed the
detection connection, then the pools; since code review round 2 it closes the
pools first and the detection connection last (below, "A pool connection
reopened by path"). Every stop
path closes a database through that method, so no caller can get the order
wrong: a clean stop after a signal, a failed start after `Start` (the
listener can't bind, `serve` then calls `Server.Close`), and a failed open
inside `New`, which has no detection connection yet since arming comes later.
Opening it read-write, as above, is what lets it close last. The other `mode=ro`
connection the server keeps on a live database, the shipper's pin, already
closes before the pools: `Server.Close` closes each shipper before its
database.

Opening it is the only open the detection makes, once, at arming, through
SQLite: the unix VFS defers closing a database descriptor while the process
holds locks on that file, so it can't drop a lock. If arming fails (the read
errors, or the descriptors can't be found), that counts as a finding to
confirm, never as "checked, ok": a deletion during startup, after the last
open and before arming, lands here.

**Each run, for one database `D`:**

1. **Uses the detection connection**: one read on it. An error is a finding to
   confirm.
2. **Lists the process's descriptors** by reading the descriptor folder:
   `/dev/fd` on macOS, `/proc/self/fd` on Linux. That opens a directory, never
   a database file. The entries are only read as names: the check never opens
   `/dev/fd/N` or `/proc/self/fd/N`, since that reopens the file behind it and
   closing it drops every POSIX lock the process holds on that file.
3. **Identifies each descriptor** without opening anything: `fstat(N)` for its
   device, inode and link count, and its path from `fcntl(N, F_GETPATH)` on
   macOS or `readlink("/proc/self/fd/N")` on Linux, without the
   ` (deleted)` suffix. It takes `fstat` before and after the path and skips a
   descriptor whose two results differ, since another goroutine may have
   closed it and reused its number meanwhile.
4. **Reads each path on disk** with `lstat` (`D`, `D-wal`, `D-shm`), which
   opens nothing. Paths are compared after resolving the folder's symlinks
   once at arming, since macOS reports `/private/var/…` for `/var/…`.
5. **Decides, per file** (database, WAL, shared memory), each a plain rule,
   by the identity recorded at arming:
   - *Unchecked*: no descriptor has the recorded identity any more.
   - *Deleted*: the recorded file has link count 0 and nothing is at the path.
   - *Replaced*: the recorded file has link count 0 and another file is at the
     path.
   - *Moved away*: the recorded file is still linked, but the path holds
     another file or nothing (a WAL renamed away keeps its new name in our
     descriptor).
   - Otherwise, a descriptor named for the path with link count 0 is *deleted*
     or *replaced* by the same test, which covers a file SQLite reopened after
     arming.
   A deleted `-shm` is as dangerous as a deleted WAL: the next process makes
   a new one with its own write lock. All three are found, since SQLite locks
   the database and `-shm` files and so keeps their descriptors for a
   connection's life; a spike found all three on macOS and on Linux.
6. **Confirms** a finding by repeating steps 1 to 5 a second later. Only a
   file found changed both times counts, whatever the kind (a deleted WAL
   another program replaces in between is still confirmed). A read or a
   descriptor listing that fails fails that run as "unchecked" without
   latching, since it says nothing about the files.
7. **Latches.** A confirmed finding stays set until the server stops. Later
   runs can add findings but never clear one, whatever the path shows: a WAL
   that reappears (one an older `server status`, `sqlite3` or another tool
   creates) doesn't make the server's saves safe, since the server still
   writes into the deleted file. So `/healthz`, the health check, `server
   status`, the status file and session-start notices all stay at fail until
   the server restarts.

**Why not something simpler.**

| Option | Why not |
| --- | --- |
| Compare the path with remembered inodes only | Enough only because the detection connection fixes the identities; the descriptor scan adds the link-count and named-descriptor rules, which also hold when the recording itself was taken after a change |
| Ask SQLite for its descriptor (`SQLITE_FCNTL_JOURNAL_POINTER`) | The driver exposes no generic file control; reaching it means reading its C structs through `unsafe` |
| Check for a missing `D-wal` only | Misses a replacement, which is what `server status` makes today |
| Watch the folder (kqueue, inotify) | Misses changes while the watch is set up, and needs a descriptor on the folder per platform; the scan is enough at once a minute |

**Cost.** One directory listing and two `fstat` calls and one path lookup per
descriptor, twice when something is found: a few hundred system calls a minute
per database for a server with a few hundred descriptors. One idle connection
per database.

**Platforms.** macOS and Linux only, as the builds are today. In a container
the check runs inside it, where the server's descriptors are.

### Where the finding goes

- **Health:** a new `database files` task, every minute, scope each signet and
  `server`. Not heavy, so it never waits behind a long check. It runs at every
  start, after arming, and so does the `backup` check, so a restart clears
  both at once rather than up to a minute later (the end-to-end run found the
  old rows outlived a restart). A new server also removes the previous one's
  status file before it opens anything. While a finding is latched, every run writes
  `fail` again with the same message, so nothing but a restart clears it.
  `/healthz` says `fail`. The server reads its own `upkeep.db` consistently
  even when that database is the affected one, since its writes and reads go
  through the same open file.
- **The message** names the role, never a path, and is fixed text with the
  database's role, the file and the kind filled in. The signet case reads:

  > Recent saves to this signet's database are at risk: its write-ahead log
  > was deleted while the server held it open. Don't SIGKILL the server or
  > reboot the machine. Close every other program using the database, then
  > stop the server cleanly: send it SIGTERM (kill -TERM PID) and allow 60
  > seconds for it to exit, since a service manager's own stop may kill it
  > sooner. See "A deleted or replaced write-ahead log" in docs/server.md.

  For `server`, it names `server.db` or `upkeep.db`; "replaced" and "moved
  away" replace "deleted" for those kinds, and the shared-memory file or the
  database file replaces the write-ahead log.

  It says "recent saves", not "saves since then", because the loss reaches
  back past the change: a server without a backup checkpoints only once its
  WAL holds 1,000 pages, so a SIGKILL after the deletion lost every save since
  the last checkpoint, those before the deletion included (the plan review's
  runs: 0 of 18 present without a backup, 7 of 18 with one, macOS and Linux).

  Why `kill -TERM` and not each supervisor's stop: agents that
  `mandalore server install-launchd` wrote before this change have no
  `ExitTimeOut`, so launchd's own stop sends SIGKILL after its default 5
  seconds (see [the launchd section](#a-60-second-stop-under-launchd-adopted)).
  A SIGTERM sent to the process isn't timed by anyone; launchd's `KeepAlive`, or a container's or
  systemd's restart policy, then starts the server again, which is the
  restart that clears the alarm. The docs section gives each supervisor's form
  with 60 seconds (`docker stop --timeout 60`, `TimeoutStopSec=60`) and says
  `launchctl bootout` and `launchctl kill` without it can kill sooner. The
  section is the existing "If the server holds a deleted WAL" text in
  `docs/server.md`, renamed, made version-neutral, and linked from the
  3.0.0 to 4.0.0 advice.
- **Session-start notices:** every failing check already becomes a start
  notice for each MCP session (`startNotices` in `internal/server/creed.go`:
  "Mandalore: database files failing since … (message). Tell the user."), for
  the signet's own checks and the `server` ones, read from the server's own
  `upkeep.db`, so an `upkeep.db` finding reaches it too. It repeats at each
  session start while the check fails, so it lasts until the restart. One
  code change: the size cap (`fitNotices`) drops failing lines from the last
  when the notices don't fit, so `database files` lines get a rank of their own
  above other failing lines and are the last a cap would drop. At about 470
  bytes a line, two of them (a signet and `server`) fit beside the other
  notices; Proof 4 measures it.
- **Log:** one line when a finding is confirmed.
- **Backup:** a WAL or shared-memory file change on a signet's database or
  `server.db` fails that stream's `backup` check at once, naming the
  `database files` check. The check asks what the shipper asks (`StopsBackup`),
  so it fails in the tick the shipper first refuses, not a tick after the
  `database files` task latches (code review round 1, L1). An
  `upkeep.db` finding doesn't touch the `server` stream's backup health, since
  `upkeep.db` isn't backed up; its own `database files` row is the alarm.
- **The shipper** refuses to seal, before any finding is confirmed. Today
  `sealNew` reads whatever file is at the WAL path. When the stream is marked
  (after the shipper's own complete checkpoint, which an idle server is in
  after each minute's checkpoint) and the database file's size and time are
  unchanged, it takes a WAL with new salts as a restart and seals its frames
  from frame 0 as the generation's next segment. So another process's WAL at
  the path, with its own commits, would go into the backup though the
  server's database doesn't hold them. Each `Poll`, `Checkpoint` and `Start`
  therefore compares, under the write lock and before reading the WAL, the
  path's identity (`lstat`) and the identity of the file it opened (`fstat` on
  its own descriptor of the `-wal`) with the identities recorded at arming. A
  mismatch, or a missing WAL, refuses that call before it seals, takes it as a
  restart, or snapshots, with an error the deliver loop already handles: it
  marks the stream failing (`MarkFailing`), so `backup_state` says `failing`
  and nothing uploads. That costs one `lstat` and one `fstat` a poll, and
  needs no confirmation, since refusing one poll is harmless; a later poll
  goes ahead if the identities match again. Once a WAL or shared-memory file
  finding is confirmed, the shipper refuses every call until the stop.
- **A database file change (code review round 1, H1).** The shipper doesn't
  refuse for a database file deleted or moved away: nothing is then at the
  path for another program to pair with the server's WAL, so its seals read
  only the server's frames. A deleted file leaves the server writing into a
  file freed at the stop, so the backup is then the only other copy of those
  saves, and stopping it (as the first version of this plan did) lost them:
  a measured 5 of 25 restored, against 25 of 25 on main. A file put at the
  path is different: SQLite pairs whatever database file is at the path with
  the `-wal` and `-shm` there, so another program that opens and writes it
  writes into the server's WAL, and the shipper would seal those frames
  (main's shipper does, in a test). The shipper refuses from the moment it
  sees another file at the path, and until the stop, since frames may have
  come in meanwhile; the backup then holds the saves up to the change. Its
  checkpoint and pin connections open at setup, before arming, so neither
  can open a later file at the path. The shipper's "unchanged since our
  checkpoint" test reads the database file's size and time with `fstat` on
  the detection connection's descriptor (`DatabaseStamp`), not by path, so
  it holds once the path no longer names the file. Every SQLite connection
  `sqlstore` opens is `mode=rw`, never create: a connection opened after the
  change would otherwise make an empty database at the path, which SQLite
  pairs with the server's WAL there and checkpoints into at its close. The
  `database check` and `restore drill` tasks, which open the database by path
  inside the server, skip a database whose files changed. A file put at the
  path after a deletion or a move, seen by the shipper or the check, makes the
  latched finding "replaced", so the advice matches the stopped backup. The
  status file lists the databases the server holds (scope and role), and
  `server status` reports a missing database file only for those.
- **Pool connections stay open from arming (found while fixing H1).** A
  reader connection the pool opened after a WAL deletion made a new WAL at the
  path and read it by the deleted one's index; SQLite refused those reads
  (a short read, 522), so saves failed until the stop, in about one run in
  five of the clean-stop test on 3664837, and in some runs every save after
  the deletion. `Arm` now opens the writer and all four reader connections
  and reads through each, and the reader pool keeps four idle, so none opens
  the WAL by path later. The clean-stop test requires every save to succeed,
  as it did.
- **A pool connection reopened by path (code review round 2, M1).** Arming's
  connections stay only while they work: a statement interrupted by its
  context's end (a stop cancels the context upkeep, the observation flush and
  the backup poll run with) leaves the connection unusable, database/sql
  drops it, and the pool's next use opens a new one by path. After a WAL
  deletion that new connection makes a new WAL at the path; a reopened writer
  fails every write and, closing last at the stop, checkpoints the new, empty
  WAL: the reviewer's probe kept 0 of 11 saves. Both fixes the reviewer
  offered are taken, as each covers what the other can't:
  - The pools open their connections through a guard (`sqlstore`'s
    connector): once the database is armed, it opens a new connection only
    while `lstat` finds the recorded database file, WAL and shared-memory
    file at their paths, and otherwise refuses with the files-changed error.
    This covers every reopen path, not only the stop's, and turns the short
    reads into a clear refusal. It can't see a change between its look and
    SQLite's open.
  - `DB.Close` closes the detection connection last. It holds the deleted WAL
    from arming, is writable, and is never reopened: its read ignores the
    context's end (`context.WithoutCancel`), so no interruption can break it.
    So whatever connection the guard's window let through, the last close
    copies the deleted WAL in. Round 1's run showed the clean-stop tests pass
    in this order too.

  Proof: in `internal/sqlstore`, a cancelled writer or reader statement after
  a WAL deletion is followed by a refusal (no WAL appears at the path) and the
  close keeps 11 of 11 rows; a writer reopened inside the guard's window (a
  test hook deletes the WAL after the look) is not the last to close, and the
  close keeps 11 of 11 (0 of 11 with the old order). In `internal/server`,
  for `server.db`, `upkeep.db` and a signet: saves, a WAL deletion, an
  interrupted writer statement, a refused write, then a clean stop keeps all
  8 saves. The shipper's two connections need no guard: they close before
  their database, and every use follows a passing verify under the write
  lock.
  The implementer's fresh review of this fix found that when arming fails
  (a WAL deleted after the last open and before arming), the detection
  connection, opened by path, holds a new WAL; closing it last would lose
  every save. Arming now closes it at once when the files can't be recorded,
  so the pools' connections, which hold the deleted WAL, close last
  (`TestArmingAfterADeletionIsAFinding` counts the saves). The guard looks
  through the path as the pools open it, symlinked folders unresolved, so a
  repointed folder link refuses a reopen
  (`TestTheGuardLooksThroughTheFoldersLink`). A database file deleted or
  moved can't be opened again at all (`mode=rw`), so a writer connection
  interrupted after that leaves saves and the backup failing until the stop;
  this is SQLite's limit, not the guard's, and the docs say so.
- **The backup check names the file (code review round 2, L1).** Its failing
  message says which file stopped the shipper: the write-ahead log, the
  shared-memory file, another file at the database's path, or that the server
  can't check.
- **The advice follows the file.** For the WAL or shared-memory file, a clean
  stop keeps the saves (the requester's message). For a deleted database
  file, no stop does: the message says not to stop yet, to wait for the backup
  check to show every destination current, then to stop cleanly and restore;
  if the WAL changed too, the backup has stopped and the restore returns the
  database as it was. For a replaced one: open it with nothing, stop cleanly,
  move the file aside and restore to the change. For a moved one, SQLite
  skips its close checkpoint into a file that has moved, so the message says
  to move the file back while the server runs, then stop cleanly. For
  `upkeep.db`'s file, which holds only bookkeeping: stop, move it and its
  sidecars aside, start. Whether a deleted file's backup stopped too is
  decided from that database's own findings, never another database's in the
  same scope. `server status` beside a running server reports a
  missing database file as it does a missing WAL. The docs get a section for
  the database file.
- **The status file:** `state_dir/live-check.json`, written after each run of
  the task with the time and the latched findings (database role, file,
  kind), by writing a temporary file in `state_dir` and renaming it. It holds
  no path. A clean stop removes it, so a restart is what clears the alarm
  there too. A starting server removes a previous server's file in `Start`,
  once it holds its listeners, not in `New`: a second `serve` that fails beside
  a running one leaves that server's file (code review round 1, L2). It exists because `server status` is another process: if
  `upkeep.db` is the affected database, the health rows the server writes are
  in the deleted WAL, which another process can't read.

### `server status` beside the server (acceptance 3)

Today `server status` opens each signet's database and `upkeep.db` read-only,
which still makes a new `-wal` file when none is there. The step 0 found that
this hides the only visible sign. The change:

1. It reads the status file. The server counts as running when the file was
   written in the last 3 minutes. Freshness alone decides, since a process ID
   can't be checked from another PID namespace (a host beside a container).
   After a forced kill the file stays fresh for up to 3 minutes, but a kill
   leaves the WAL in place, so the rule below has nothing to report then.
2. For each database it would open, if the server is running and either the
   status file lists a finding for it or its `-wal` is missing, it **doesn't
   open it.** It reports a failing `database files` row for that scope. The
   row is worded so it is true even if the server has since died, since the
   file can outlive a crash by 3 minutes: "the server reported at TIME: …"
   with the message, or, for a missing `-wal`, "Recent saves to its database
   are at risk: at TIME, when the server last reported, it was running, and
   no write-ahead log is beside the database now." with the same advice. The second case catches a deletion in the
   minute before the server's own check. A finding in the status file counts
   whether or not a `-wal` is at the path now: the alarm latches here as in
   the server.
3. Findings in the status file are shown even when `upkeep.db` is readable,
   in place of any older row for that check. If `upkeep.db` is affected,
   status shows its finding and doesn't read backup state or health from it.
4. With no running server, status opens as today: a missing `-wal` is then
   what a clean stop leaves.

The server's check doesn't depend on the path, so even a status run from an
older binary, which still makes a new `-wal`, can't hide the problem from the
server: its detection connection still holds the deleted file, whose identity
was recorded at arming. A stale status file falls back safely for the same
reason.

Other commands that open a live database beside the server (`signet export`,
`signet check`, `backup drill`) keep their behaviour; the same can't-hide
argument covers them. Guarding them too is a follow-up if the reviewer wants
it.

### What isn't covered

- `adoption-staging.db`: not backed up and not named in the issue; the same
  check can join it later.
- A network filesystem, where inode numbers may not be stable.
- Data already lost before this version: nothing here finds a loss after a
  forced kill and restart.

## A 60-second stop under launchd (adopted)

**The requester said yes: this PR adds `ExitTimeOut` 60 to the launchd agent
that `mandalore server install-launchd` writes.**

**Why.** Without the key, launchd gives a job 5 seconds between SIGTERM and
SIGKILL, not 20 as the 4.0.1 notes say: `launchctl print` reports
`exit timeout = 5` on the requester's macOS 26.6.2 install and, for a
throwaway agent with no key, on macOS 27.0.1 here. With
`<key>ExitTimeOut</key><integer>60</integer>` it reports `exit timeout = 60`.
A clean stop can take about 20 seconds, more if a last snapshot starts, so
every launchd-initiated stop of a busy server (`bootout`, `kickstart -k`, a
logout) can end in SIGKILL today. Outside this issue's fault that loses no
acknowledged save (SQLite's WAL is durable; #450's step 0 controls kept every
save after SIGKILL) but skips the last backup upload. Under the fault it loses
recent saves.

**The change.**
- `launchdPlist` (`cmd/mandalore/server_launchd.go`) writes the key, and its
  test checks the rendered plist holds `ExitTimeOut` with 60.
- A check on this Mac: install with a throwaway `--label` and a synthetic
  configuration, `launchctl print` must show `exit timeout = 60`, then
  `uninstall-launchd` removes it. The real service is never touched.

**Existing installs** keep the old agent until they replace it, since launchd
reads a job's settings only when it loads it. The docs (`docs/deploy/local.md`,
`docs/server.md`'s launchd section) and the next release's notes say how. The
steps come after upgrading to the version that carries this change: only that
version's health check can see this fault, and only its `install-launchd`
writes the key.

1. Check the server is healthy: `/healthz` isn't `fail`, and `server status`
   shows no failing `database files` row. If it does, follow "A deleted or
   replaced write-ahead log" instead, and do this afterwards.
2. Note the agent's current options before removing it: they are its
   `ProgramArguments`, shown by `plutil -p
   ~/Library/LaunchAgents/LABEL.plist` or `launchctl print
   gui/$(id -u)/LABEL` (`--config`, and `--secrets-wrapper` if it has one).
3. Replace the agent: `mandalore server uninstall-launchd`, then
   `mandalore server install-launchd` with those options (install refuses
   while an agent exists). Or add the key in place with
   `plutil -insert ExitTimeOut -integer 60 ~/Library/LaunchAgents/LABEL.plist`,
   then `launchctl bootout gui/$(id -u)/LABEL`, a wait until `launchctl
   print` no longer finds it (a `bootstrap` before then fails with `5:
   Input/output error`), and
   `launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/LABEL.plist`.
4. Check: `launchctl print gui/$(id -u)/LABEL | grep "exit timeout"` shows 60.

The stop in step 3 still runs under the old 5-second limit. Sending SIGTERM
first and waiting doesn't avoid that: `KeepAlive` starts the server again at
once (a throwaway agent had a new process within 3 seconds, and
`launchctl disable` didn't stop the restart), so the `bootout` would stop the
new process under the same limit. On a healthy server, which step 1 checks,
SIGKILL at that stop loses no acknowledged save, only the last backup upload,
and the next start takes a fresh snapshot. The docs say so. The PR records the
time an idle server takes to stop cleanly, to show how often that limit bites.

**What else changes with it.**
- `docs/releases/4.0.1.md` says launchd's default "20 s"; it gets a dated
  correction to 5 seconds with the `launchctl print` evidence. #450's plan
  says "about 20 s" for how long a clean stop takes, not for launchd, and
  stays as recorded.
- The alarm message's advice (SIGTERM to the process, allow 60 seconds) is
  right for both old and new agents: a SIGTERM to the process isn't timed by
  launchd, and `KeepAlive` then starts the server again, which is the restart
  that clears the alarm.

## Self-recovery: considered, not adopted

**The requester declined self-recovery (acceptance 5): this PR builds the alarm
only, with no follow-up issue.** Their reasons: 4.0.1 removed the known cause,
so what remains is rare; the recovery takes locks and checkpoints on a database
already in an abnormal state; and the owner's clean stop recovers the same
saves. The design below stays here to revisit if the alarm ever fires on a real
server. It was put to them as follows.

**Can the server recover by itself?** Yes, in a narrow case, and only by saving
and then stopping.

**What's known.** The step 0 saw a clean stop keep every save, on both
databases, macOS and Linux, 3 runs each: the server's close copies the deleted
WAL into the database through its own descriptors. It also showed why that
needs the server to be the database's last user: SQLite checkpoints on close
only if it can take an exclusive lock, so another process with the database
open makes the close skip the copy, and the saves go with the descriptor.

**Why it can't simply carry on.** After the WAL is gone, another process that
opens the database makes a new WAL and a new shared-memory file. The server and
that process then have separate write locks (SQLite's write lock lives in the
shared-memory file), so a write from each corrupts the database. Repairing in
place, by reopening the server's connections, would also run SQLite's
delete-by-name on close, which could delete the other process's new WAL.

**Proposal: secure the saves, then stop cleanly.** On a confirmed finding:

1. **Prove it's alone.** Through SQLite's own database descriptor (found as
   above, so nothing is opened or closed), ask for a write lock on SQLite's
   shared byte range with `F_SETLK`. A WAL-mode connection holds a read lock
   there for its whole life, so this succeeds only if no other process has the
   database open. If it fails, do nothing further: alarm only, as built here.
2. **Take the lock back.** Downgrade that range to the read lock SQLite
   believes it holds. That restores what #450's bug lost, so no other SQLite,
   old or new, can then delete anything on close.
3. **Refuse a split database.** If a file now at the WAL path holds committed
   frames, another process wrote meanwhile; stop here, alarm only.
4. **Copy the saves in.** End the shipper's pinned read and run
   `PRAGMA wal_checkpoint(FULL)` on the writer: SQLite copies every frame from
   the deleted WAL into the database through its own descriptor, and syncs it.
   No path is deleted. From here a forced kill loses nothing saved so far.
5. **Stop cleanly** and exit non-zero with a message saying why. The next start
   takes a fresh snapshot, so the backup is whole again. Whether the server
   comes back by itself depends on its supervisor (`launchd`'s keep-alive,
   a container restart policy, systemd).

Saves made between step 4 and the stop are copied in by the clean stop's
close, which now holds its lock.

**The question put to the requester:** should the server, on finding its WAL
deleted or replaced, copy its saves into the database and stop itself when no
other process has the database open (steps 1 to 5)? Or should it only alarm,
and leave the stop to the owner? They chose the alarm only.

- **Yes** shortens the time in which a forced kill, a crash or a power cut
  loses saves from "until the owner acts" to about a minute, at the price of a
  stop that only a supervisor undoes.
- **No** keeps the server up, and the owner's clean stop recovers the same
  saves if nothing else has the database open.
- Building "yes" would need its own spike first: that the `F_SETLK` test sees an
  open `sqlite3` shell, guarded and unguarded, on both platforms, and that a
  checkpoint through the deleted WAL keeps every save after a SIGKILL.

**Flaws the plan review found in this design**, to settle before any revisit:

1. **Step 3 checks only the WAL path, not the database file.** In the #450
   case, with the server's lock dropped, another process can checkpoint its
   own new WAL into the database file and delete it. A FULL checkpoint of the
   server's frames would then write over those pages. Step 1 proves the
   process is alone now, not that it was alone meanwhile.
2. **The clean stop's close deletes the WAL by name too**, the same thing
   this section holds against repairing in place, so that reason doesn't
   separate the two. With steps 1 and 3 passed, both are equally safe, or
   equally not.
3. **An `F_SETLK` taken behind SQLite's back races the lock calls SQLite
   makes from the server's other connections.** A spike would need those
   stopped (the signet's lock held, the shippers paused) while it runs.

## Order of work

1. This plan, alone, reviewed before any code.
2. Arming and the check in `sqlstore`, with their lock-safety and
   no-false-alarm tests, on macOS and in the development container.
3. The shipper's comparison and refusal, the upkeep task, backup health, the
   start-notice rank and the status file.
4. `server status`'s gate.
5. The launchd key and its docs.
6. The end-to-end runs under Proof 9 on the built binary, macOS and Linux.
7. Docs, self-review against `REVIEW.md` with its security pass, and
   `bin/ci` with each race step's time read. If `internal/server`'s halves pass
   about 450 s, its new tests go to a third step, as #407 and #433 split them.

## Risks

- **A false alarm fails health and stops a stream's backup.** This is the main
  risk, and the latch makes one last until a restart. The identities recorded
  at arming stay right because the detection connection keeps SQLite from
  ever deleting the WAL while the server runs, and arming comes after the
  startup opens that do delete it. Every other rule is about a file the
  process holds open right now, and a finding must be seen twice before it
  latches. Proof 6 runs every path that touches these files.
- **A descriptor number reused mid-scan** could pair one file's path with
  another's identity. The before-and-after `fstat` and the second scan both
  have to agree.
- **The check could itself drop a lock.** After arming it opens only the
  descriptor folder, and calls `fstat`, `fcntl(F_GETPATH)`, `readlink` and
  `lstat`. Proof 1 checks the lock from another process after every run, with
  a control that must drop it.
- **The detection connection could pin the WAL or lose saves at the stop.**
  It holds no read transaction between runs (Proof 5 checks the WAL still
  restarts), and it closes last at every clean stop, after the pools, so a
  pool connection reopened by path can't close last (Proof 2's close-order
  tests, and code review round 2's tests).
- **The shipper's comparison could refuse a healthy poll.** It compares fixed
  identities, so it refuses only if a file really changed; a refused poll is
  retried by the next one.
- **The shipper's pause** leaves the backup behind until a restart, which it is
  anyway: the deleted WAL was never shipped.
- **Overlay and shared-folder filesystems** in containers report inodes
  through another layer. Proof 8 covers the container's own filesystem, a named
  volume, and a folder shared from the host.
- **Security (risky: stored data).** No network path, secret or permission
  changes. The status file holds a time and fixed words, no path
  or content; it is written with mode 0600 in `state_dir`, and status reads at
  most 64 KiB of it and trusts only its fixed fields. A forged file can make
  status report a problem or skip opening a database, never change data. Health
  messages and the failure class are fixed text.
- **Rollback note.** The status file is new state outside the databases;
  older versions ignore it, and the old row of the new health check is dropped
  by their stale-row cleanup at start.

## Proof

All runs `GOFLAGS=-count=1`; long runs' scripts, logs and results under
`$RETAINED`, written as they go.

1. **The check never drops a lock** (`internal/sqlstore`). After arming and
   after each check, healthy or not, on each database kind, `locktest.Held`
   from another process finds the shared lock. Each such check must first have
   seen descriptors of all three kinds (database, `-wal`, `-shm`), so a
   regression that opened any of them would show. The control opens and closes
   the database in the test process and the probe must then say "free".
2. **It finds each fault** (`internal/sqlstore`), for the WAL, the `-shm` file
   and the database file: deleted; replaced by a new file; renamed away with
   nothing in its place; renamed away and replaced. Each on a writer with a
   shipper-style setup and one self-checkpointing. Also:
   - every pool connection closed after the change (the reader pool's extras,
     an interrupted statement's): the detection connection still holds the old
     file and the check still fires;
   - a deletion after the last open and before arming: arming reports a
     finding;
   - `locktest.UnguardedClose` after the lock is dropped in-process, so a real
     SQLite deletes the WAL as in step 0.
   - **The close order keeps the saves.** In `internal/sqlstore`: arm, save, delete
     the WAL, save more, then `DB.Close`; reopening must count every save. A
     `mode=ro` connection made to close last must lose them, so the test can
     tell a writable last close from a read-only one. In `internal/server`, the same count
     through each clean-stop path the server has: a stop after `Start` (what a
     SIGTERM leads to), a failed start after `Start` (the listener's address
     already taken), and a failed `New` after some databases opened. Each
     with a backup section and without.
3. **The alarm latches** (`internal/server`), on a signet, `server.db` and
   `upkeep.db`:
   - after confirmation, a new `-wal` made at the path (by another process, as
     `sqlite3` or an older `server status` would) and further runs of the task
     leave every surface at fail;
   - before confirmation, the same within the minute before the first check:
     the server still finds the old file (link count 0, or another inode) and
     fails;
   - only a new server on the same folders clears it.
4. **It reaches every reader** (`internal/server`). While it fails, `/healthz`
   says `fail`, `Status` shows the row, and a session start (`memory_context`,
   `session-start`) shows the line, for a signet finding and a `server` one,
   `upkeep.db` included. The session start's text stays under its cap with
   the message at its real length beside the other notices, and a `database
   files` line is the last a full cap drops. A signet or `server.db` finding
   fails that stream's `backup` check; an `upkeep.db` finding doesn't. A test
   pins the message's parts: recent saves at risk, no SIGKILL or reboot,
   close other programs, SIGTERM and 60 seconds, and the docs section's name.
   `Status` with a status file that names a finding, written as a crashed
   server would leave it, says "the server reported at TIME".
5. **The WAL still resets with detection running** (#446), with a backup
   section and without: under steady saves for several checkpoint rounds,
   with the task's interval shortened, the WAL's header salts change (a
   restart) and its frames in use (`sqlstore.FramesInUse`) stay under the
   bound #446's tests use. Directly after a run, `PRAGMA
   wal_checkpoint(TRUNCATE)` on the writer completes (busy 0, every frame
   copied), which a read transaction left open on the detection connection
   would prevent.
6. **No false alarm** (acceptance 4). The check runs between and during each
   of these, and must find nothing:
   - `internal/sqlstore`: checkpoints `PASSIVE`, `FULL`, `RESTART` and
     `TRUNCATE`; a self-checkpointing writer cutting its WAL at the size limit;
     reader pool churn past its idle limit; a second open and close of the same
     path in the process (the daily check's pattern); another process opening
     read-only and read-write and closing; close, reopen and arm again (a
     restart); and 200 checks under `-race` while saves, checkpoints and
     unrelated file opens run.
   - `internal/backup`: the shipper's comparison after `Start`, `Poll`,
     `Checkpoint`, a new generation after a break, a drill and a restore to a
     new place.
   - `internal/server`, for `signet.db`, `server.db` and `upkeep.db`, one server
     with a backup and one without (self-checkpointing): the run at start,
     saves, the daily snapshot task, the drill task, `server status`, a
     restart, and a server started on a restored signet. Every `database files`
     row is `ok`.
7. **The shipper keeps another process's commits out** (`internal/backup`).
   With the stream marked after its own checkpoint, a new WAL holding valid
   commits from another process is put at the path; the shipper refuses, and
   the restored stream doesn't hold those commits. It must fail on main's
   shipper.
8. **Both platforms.** The `sqlstore` and `backup` tests, and the new server
   tests, also run with `go test -race` in the development container. The
   container run covers the container's filesystem, a named volume, and a
   folder shared from the host.
9. **End to end on the built binary** (acceptance 1 to 3), macOS here and
   Linux in a container, 3 runs a case, on servers with and without a backup.
   The server takes saves; then `rm` of the WAL, or a new file moved over it,
   for each of the three databases. The script polls `/healthz` every second
   and records the seconds from the change to `fail` (expected at most about
   60 s plus the confirming second), the health message, a session start's
   notice, and `backup` for that stream. Then `server status` runs: it must
   show the failing row and leave no `-wal` behind (`ls` before and after).
   A run where status goes before the server's check must show the
   missing-WAL row. A clean stop by SIGTERM then keeps every save (counted
   after restart), and the restarted server's check is `ok`: the remedy the
   message gives works. #450's old `sqlite3` can't delete the WAL on main any
   more, since the lock now holds; the `UnguardedClose` test stands in for it.
10. **The launchd agent waits 60 seconds.** The plist test covers the key.
   On this Mac, `server install-launchd --label` with a throwaway label shows
   `exit timeout = 60` in `launchctl print`, and `uninstall-launchd` removes
   it; the real service is never touched. The existing-install steps run on a
   throwaway agent first written without the key, and an idle server's clean
   stop time is recorded.
11. `bin/ci` passes, with each race step's time recorded, and `govulncheck`
   finds nothing new.

## Rollback

Revert the merge. No schema, stored format or configuration changes. A
`live-check.json` left in `state_dir` is ignored by older versions and can be
deleted; their stale-row cleanup drops the `database files` health rows at
their first start.
