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
keep `server status` from hiding the problem. It doesn't repair anything; the
section [Can the server recover by itself?](#can-the-server-recover-by-itself)
answers acceptance 5 as a proposal for the requester.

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
  `livefiles_linux.go` for the one call that names a descriptor's path: the
  check described below. `DB` keeps the latest confirmed finding, so the
  shipper and health read it without checking again.
- `internal/backup/shipper.go`, `failure.go`: `Source` gets a `Files func()
  error`, the database's confirmed finding. While it is set, `Start`, `Poll`
  and `Checkpoint` refuse before reading the WAL path, and the stream is
  failing with a new fixed-vocabulary failure class.
- `internal/server/livefiles.go` (new): the `database files` upkeep task, its
  messages, and the server's status file.
- `internal/server/upkeep.go`: registers the task for each signet and for
  `server` (`server.db` and `upkeep.db`), and `backupHealth` fails at once for
  a stream whose database has a finding.
- `internal/server/server.go`: passes `Files` to each shipper, and removes the
  status file at a clean stop.
- `internal/server/admin.go`: `server status` reads the status file first and
  doesn't open a database it shouldn't (below).
- Tests: `internal/sqlstore/livefiles_test.go`,
  `internal/backup/livefiles_test.go`, `internal/server/livefiles_test.go`.
- `docs/server.md`: the new check in the upkeep table, what its failure means
  and what to do, and the 4.0.1-era advice updated to say later versions
  report it.
- `docs/releases/unreleased.md` (new, as #450 did): the note for the next
  release.
- `docs/repository.md`: a lesson on finding SQLite's own descriptors.

### How the check compares the WAL it holds with the file on disk

For one database `D`, the check:

1. **Holds a connection.** It takes a connection from the reader pool and runs
   a read on it. While a connection is open, SQLite holds `D`, `D-wal` and
   `D-shm` open, and SQLite never unlinks or replaces them: it deletes the WAL
   only when the last connection closes. So nothing the server itself does can
   make the next steps fail. Holding a reader blocks no save.
2. **Lists the process's descriptors** by reading the descriptor folder:
   `/dev/fd` on macOS, `/proc/self/fd` on Linux. That opens a directory, never
   a database file.
3. **Identifies each descriptor** without opening anything: `fstat(fd)` for its
   device, inode and link count, and its path from `fcntl(fd, F_GETPATH)` on
   macOS or `readlink("/proc/self/fd/N")` on Linux, without the
   ` (deleted)` suffix. It takes `fstat` before and after the path and skips a
   descriptor whose two results differ, since another goroutine may have
   closed it and reused its number meanwhile.
4. **Reads each path on disk** with `lstat` (`D`, `D-wal`, `D-shm`), which
   opens nothing. Paths are compared after resolving the folder's symlinks
   once at open, since macOS reports `/private/var/…` for `/var/…`.
5. **Decides, per file** (database, WAL, shared memory):
   - *Deleted*: the path is missing, or a descriptor named for it has link
     count 0.
   - *Replaced*: a descriptor named for the path has another device or inode
     than the path's.
   - *Moved away*: no descriptor in the process has the path's device and
     inode, though one of ours is open. A WAL renamed away keeps its new name
     in our descriptor, so only this rule sees it.
6. **Confirms** a finding by repeating steps 2 to 5 a second later on the same
   held connection. Only a finding seen both times counts. It then stays set
   until that `DB` closes: the condition doesn't heal while the server runs.

The `-shm` and database rules join only if the build shows SQLite holds a
descriptor for them in this driver (it must, to lock them); the spike checked
the WAL. A file replaced by a hard link to itself isn't a change, and nothing
here needs one.

**Why not something simpler.**

| Option | Why not |
| --- | --- |
| Open `D-wal` and compare it with a remembered inode | Remembering is wrong after any legitimate reopen, and the path may already be the replacement |
| Ask SQLite for its descriptor (`SQLITE_FCNTL_JOURNAL_POINTER`) | The driver exposes no generic file control; reaching it means reading its C structs through `unsafe` |
| Check for a missing `D-wal` only | Misses a replacement, which is what `server status` makes today |
| Watch the folder (kqueue, inotify) | Misses changes while the watch is set up, and needs a descriptor on the folder per platform; the scan is enough at once a minute |

**Cost.** One directory listing and two `fstat` calls and one path lookup per
descriptor, twice when something is found: a few hundred system calls a minute
per database for a server with a few hundred descriptors.

**Platforms.** macOS and Linux only, as the builds are today. In a container
the check runs inside it, where the server's descriptors are.

### Where the finding goes

- **Health:** a new `database files` task, every minute, scope each signet and
  `server`. Not heavy, so it never waits behind a long check, and it runs at
  start like every task. Messages name the role, never a path, from a fixed
  vocabulary, for example: `the signet's database's write-ahead log was
  deleted while the server held it open; saves since then are only in the
  server's open file. Stop the server cleanly (SIGTERM, then wait for it to
  exit), never with SIGKILL, and open nothing against the database until it
  has restarted`. For `server`, the message names `server.db` or `upkeep.db`.
  Health then fails, and `/healthz` says `fail`. The server reads its own
  `upkeep.db` consistently even when that database is the affected one, since
  its writes and reads go through the same open file.
- **Log:** one line when a finding is confirmed.
- **Backup:** `backupHealth` fails at once for the stream, naming the check.
  The shipper also stops: it would otherwise read whatever file now sits at
  the WAL path and ship another process's frames on top of the server's
  snapshot. The deliver loop already marks a stream failing when a seal fails
  (`MarkFailing`), so `backup_state` says `failing` and nothing uploads.
- **The status file:** `state_dir/live-check.json`, written after each run of
  the task with the time and the findings (database role, file,
  kind), by writing a temporary file in `state_dir` and renaming it. It holds
  no path. A clean stop removes it. It exists because `server status` is
  another process: if `upkeep.db` is the affected database, the health rows the
  server writes are in the deleted WAL, which another process can't read.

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
   open it.** It reports a failing `database files` row for that scope with the
   same message, the second case worded as "no write-ahead log beside the
   running server's database". The second case catches a deletion in the
   minute before the server's own check.
3. Findings in the status file are shown even when `upkeep.db` is readable,
   in place of any older row for that check. If `upkeep.db` is affected,
   status shows its finding and doesn't read backup state or health from it.
4. With no running server, status opens as today: a missing `-wal` is then
   what a clean stop leaves.

The server's check doesn't depend on the path, so even a status run from an
older binary, which still makes a new `-wal`, can't hide the problem from the
server: the descriptor is still deleted or no longer the path's file.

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

## Can the server recover by itself?

**Yes, in a narrow case, and only by saving and then stopping. This PR doesn't
build it; the requester decides.**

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

**The question for the requester:** should the server, on finding its WAL
deleted or replaced, copy its saves into the database and stop itself when no
other process has the database open (steps 1 to 5)? Or should it only alarm, as
this PR does, and leave the stop to the owner?

- **Yes** shortens the time in which a forced kill, a crash or a power cut
  loses saves from "until the owner acts" to about a minute, at the price of a
  stop that only a supervisor undoes.
- **No** keeps the server up, and the owner's clean stop recovers the same
  saves if nothing else has the database open.
- Building "yes" needs its own spike first: that the `F_SETLK` test sees an
  open `sqlite3` shell, guarded and unguarded, on both platforms, and that a
  checkpoint through the deleted WAL keeps every save after a SIGKILL.

## Order of work

1. This plan, alone, reviewed before any code.
2. The check in `sqlstore`, with its lock-safety and no-false-alarm tests, on
   macOS and in the development container.
3. The shipper's refusal, the upkeep task, backup health and the status file.
4. `server status`'s gate.
5. The end-to-end runs under Proof 5 on the built binary, macOS and Linux.
6. Docs, self-review against `REVIEW.md` with its security pass, and
   `bin/ci` with each race step's time read. If `internal/server`'s halves pass
   about 450 s, its new tests go to a third step, as #407 and #433 split them.

## Risks

- **A false alarm fails health and stops a stream's backup.** This is the main
  risk. Every rule is about a file the server holds open right now, so nothing
  depends on remembered state, and a finding must be seen twice. Proof 3 runs
  every path that touches these files.
- **A descriptor number reused mid-scan** could pair one file's path with
  another's identity. The before-and-after `fstat` and the second scan both
  have to agree.
- **The check could itself drop a lock.** It opens only a directory and calls
  `fstat`, `fcntl(F_GETPATH)`, `readlink` and `lstat`. Proof 1 checks the lock
  from another process after every run, with a control that must drop it.
- **A missed move-away.** If the WAL is renamed away and a new file appears at
  the path just as the shipper briefly opens that new file, rule 5's last case
  can pass once. The next minute's run catches it.
- **The shipper's pause** leaves the backup behind until a restart, which it is
  anyway: the deleted WAL was never shipped.
- **Overlay and shared-folder filesystems** in containers report inodes
  through another layer. Proof 4 covers the container's own filesystem, a named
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

1. **The check never drops a lock** (`internal/sqlstore`). After each check,
   healthy or not, on each database kind, `locktest.Held` from another process
   finds the shared lock. The control opens and closes the database in the test
   process and the probe must then say "free".
2. **It finds each fault** (`internal/sqlstore`), for the WAL, and for `-shm`
   and the database if they join: deleted; replaced by a new file; renamed
   away with nothing in its place; renamed away and replaced. Each on a
   writer with a shipper-style setup and one self-checkpointing. A test also
   runs `locktest.UnguardedClose` after dropping the lock in-process, so a real
   SQLite deletes the WAL as in step 0.
3. **No false alarm** (acceptance 4). The check runs between and during each
   of these, and must find nothing:
   - `internal/sqlstore`: checkpoints `PASSIVE`, `FULL`, `RESTART` and
     `TRUNCATE`; a self-checkpointing writer cutting its WAL at the size limit;
     reader pool churn past its idle limit; a second open and close of the same
     path in the process (the daily check's pattern); another process opening
     read-only and read-write and closing; close and reopen (a restart); the
     writer pool replaced (`SetWriteWait`, `SelfCheckpoint`); and 200 checks
     under `-race` while saves, checkpoints and unrelated file opens run.
   - `internal/backup`: after `Start`, `Poll`, `Checkpoint`, a new generation
     after a break, a drill and a restore to a new place.
   - `internal/server`, for `signet.db`, `server.db` and `upkeep.db`, one server
     with a backup and one without (self-checkpointing): start, saves, the
     daily snapshot task, the drill task, `server status`, a restart, and a
     server started on a restored signet. Every `database files` row is `ok`.
4. **Both platforms.** The `sqlstore` and `backup` tests, and the new server
   tests, also run with `go test -race` in the development container. The
   container run covers the container's filesystem, a named volume, and a
   folder shared from the host.
5. **End to end on the built binary** (acceptance 1 to 3), macOS here and
   Linux in a container, 3 runs a case. A server with a backup takes saves;
   then `rm` of the WAL, or a new file moved over it, for each of the three
   databases. The script polls `/healthz` every second and records the seconds
   from the change to `fail` (expected at most about 60 s plus the confirming
   second), the health message, and `backup` for that stream. Then
   `server status` runs: it must show the failing row and leave no `-wal`
   behind (`ls` before and after). A run where status goes before the server's
   check must show the missing-WAL row. A clean stop then keeps every save
   (counted after restart), which also backs the recovery section.
   `#450`'s old `sqlite3` can't delete the WAL on main any more, since the
   lock now holds; the `UnguardedClose` test stands in for it.
6. `bin/ci` passes, with each race step's time recorded, and `govulncheck`
   finds nothing new.

## Rollback

Revert the merge. No schema, stored format or configuration changes. A
`live-check.json` left in `state_dir` is ignored by older versions and can be
deleted; their stale-row cleanup drops the `database files` health rows at
their first start.
