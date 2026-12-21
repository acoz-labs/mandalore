# Plan: Take backup snapshots without dropping the server's database locks

## Issue

Closes [#450](https://github.com/acoz-labs/mandalore/issues/450). On a server
with a backup, taking a snapshot must no longer let another program delete the
live write-ahead log (WAL) and lose acknowledged saves. Merge only; a later
release carries the fix.

**Cause.** `Shipper.Start` reads the live database with `os.ReadFile`. SQLite
marks a database as in use with POSIX locks, and the system drops all of a
process's locks on a file when that process closes any descriptor for it. So
the read's close drops the server's lock, though its connections stay open.
SQLite before 3.51.0 trusts that lock alone: closing its last read-write
connection, it finds the lock free and deletes the WAL. The server keeps saving
into the deleted file.

**Step 0** (synthetic data, server built from main at `5c60842`, 3 runs a case,
all alike). A `sqlite3` shell opened the live database read-write, ran one
`SELECT` and closed; more saves followed, then a SIGKILL.

| `sqlite3` | Platform | WAL | `signet.db` present / acknowledged | `server.db` |
| --- | --- | --- | --- | --- |
| Debian 13 and Ubuntu 26.04 packages (3.46.1), Ubuntu 24.04 (3.45.1) | Linux arm64 | Deleted | 7 / 16 | 3 / 9 |
| Upstream 3.50.4 | Linux and macOS 27.0.1, arm64 | Deleted | 7 / 16 | 3 / 9 |
| Upstream 3.51.0, the first release with SQLite's own guard | Linux and macOS 27.0.1, arm64 | Kept | 16 / 16 | 9 / 9 |
| Apple 3.54.0 | macOS 27.0.1 arm64 | Kept | 16 / 16 | 9 / 9 |

- Nothing was lost with `-readonly`, or on a server without a backup.
- `integrity_check` said `ok` after every loss, and the `signet.db` backup
  lacked the same saves.
- The lock is lost on Linux too: the driver uses POSIX locks there.
- Supporting evidence only, for macOS 26: the requester ran Apple's 3.51.0 on
  26.6.2 arm64, and the WAL was kept in 3 of 3 runs in each mode. That run had
  no unguarded SQLite as a positive control, and didn't check that the lock had
  really been dropped.

**Out of scope.** Detecting a loss that already happened, and health calling
such a backup current, get their own issue. This PR only names them.

## Files that change

- `internal/backup/snapshot.go` (new): reads the database's pages through
  SQLite, in the shipper's pinned read transaction.
- `internal/backup/shipper.go`: in `Start`, the `os.ReadFile` call becomes a
  call to that function, and the comments that say "the file is read" follow.
  Nothing else, so #446 (PR #449), which edits `NewShipper`, rebases easily.
- `internal/sqlstore/locktest/` (new, imported only by tests): asks from a
  separate process whether a database's shared lock is held, runs the
  unguarded closer described under Proof, and copies files from that process.
  Since it holds a closer that deletes a WAL, a test fails if
  `go list -deps ./cmd/mandalore` lists it.
- `internal/backup/snapshot_test.go` and
  `internal/server/snapshot_locks_test.go` (new): the tests under Proof.
- `docs/server.md`, Backup section: the owner advice below.
- `docs/releases/unreleased.md` (new): the fix and the same advice, for the
  next release's notes. The repository has no such file yet; that release's PR
  moves the text into its own notes and deletes the file.
- `docs/architecture.md`: the backup row, which says snapshots are "copied".
- `docs/repository.md`: a lesson. The server never opens a live database file
  except through SQLite.

### How the snapshot gets its bytes

**Chosen: SQLite's own page table.** `SELECT pgno, data FROM
sqlite_dbpage('main') ORDER BY pgno` runs on the pin, the read transaction the
shipper already holds at the snapshot's point. No descriptor of ours exists, so
none can be closed.

It returns each page as stored. A spike used the pinned driver, on a read-only
connection like the pin's (`mode=ro`, `query_only(1)`), on macOS and Linux
(arm64). The bytes equalled the file's for a 1,050 MiB database, and the lock
stayed held. The driver compiles the table in for darwin and linux, on
amd64 and arm64.

| Option | Why not |
| --- | --- |
| Keep one descriptor open for the process's life | Any later close, including on an error path or in the shutdown order, brings the bug back. It could also be a different file from the one SQLite has open |
| `sqlite3_serialize` | The same bytes, but it holds a second full copy in memory |
| SQLite's backup API, or `VACUUM INTO` | They don't promise the same bytes, and WAL segments replay onto exact pages |
| Read the file in a child process | Safe for locks, but adds a process, its failures and its environment to every snapshot |

**What the function checks.** Pages are numbered 1 to `PRAGMA page_count` with
no gap, each is `PRAGMA page_size` long, and that size matches the WAL's when
there is one. Anything else is an error, never a short snapshot. A test checks
with `EXPLAIN QUERY PLAN` that the table returns pages in order, with no
temporary sort.

**When something goes wrong:**

| Case | What happens |
| --- | --- |
| The read fails or is cancelled halfway | `Start` returns the error before anything is spooled. The generation and position stay as they were, as for a failed `os.ReadFile` today. The daily task retries within the hour. A failed start snapshot is retried by the next poll, about every second, as today: each try runs a checkpoint and a full read. This PR keeps that and adds no backoff |
| The spool write fails | Unchanged (`TestFailedSnapshotKeepsTheGeneration`) |
| Shutdown | No new rule. The rows close before `Start` returns, and `Shipper.Close` already ends the pin and then its connections |
| Another process checkpoints during the read | It can't write past the pin, as today |
| Restore | It refuses an existing target, so it never replaces a live file |
| Schema upgrade | It runs in place, when the database is opened and before its shipper exists |
| The file is swapped by hand under a running server | Still unsupported. The snapshot now comes from the database SQLite has open; today it would read the new file |

### The sweep

Every place in the server process that opens a file without SQLite, checked
against `signet.db`, `server.db`, `upkeep.db` and `adoption-staging.db`. The PR
carries this list, rechecked against its final head.

| Place | Can it open a live database file? | Result |
| --- | --- | --- |
| `Shipper.Start`, `os.ReadFile` | **Yes**: `signet.db`, `server.db` | **Fixed here** |
| `walEnd` (`shipper.go:347`), `sealNew` (`shipper.go:453`), `readCommitted` (`wal.go:93`) | The live `-wal` only | Kept. Locks belong to one file, and SQLite's locks are on the database and `-shm`, never the `-wal` (`wal.c`: `sqlite3OsLock` and `sqlite3OsShmLock` take the database's handle). The tests poll and checkpoint, then check the lock |
| The `-shm` file | No code opens it outside SQLite | None |
| `stamp`, WAL size, disk space, `regularFile` | They use `stat`, `lstat` or `statfs`, which open nothing | None |
| Restore drill | The live side is read through SQLite. The raw writes go to a new file in a private temporary folder | None |
| Backup spool and `directory` destination | Their own object files and folders | None |
| Schema upgrade (`sqlstore`) | Opens the new `.pre-v…` copy to create and sync it, not the live file | None |
| Creating a database (`sqlstore`) | Its staging file, before any connection | None |
| Folder and legacy adoption sources, foundlings | Only `.md`, `.markdown`, `.txt` and `.json` files, never through a symlink. Configured roots may not overlap the server's folders. **Exception:** a hard link to a database, given such a name, is opened and read before the walk refuses hard links (`foundlings/source.go`) | Accepted, not fixed. Making one takes write access to the folder and to the database's volume, and is a deliberate act |
| Git and SSH adoption | Child processes and their own staging folders. SSH files may not sit in the server's folders | None |
| Connections under `.local` | Their own `.json` files, and folders to sync them | None |
| Configuration, 2.x OAuth state, embedder model and pid file, extraction | Named files that aren't databases. Extraction and the embedder are child processes, whose closes can't drop our locks | None |
| `upkeep.db`, `adoption-staging.db` | Never opened outside SQLite | None |
| SQLite's own connections in the process | Yes, and safe: SQLite delays closing a descriptor while the process holds a lock on that file | None |
| Commands beside a server (`server status`, `backup drill`, `signet export`, `call`, `adopt`) | A separate process, which can drop only its own locks. They reach databases through SQLite, and every binary from 3.0.0 to 4.0.0 bundles SQLite 3.54.1, which has the guard | None |

### Owner advice

Each point says which versions it covers, so it stays true once the fix ships.

1. **Any version:** to look inside a live database, use `sqlite3 -readonly`. To
   take a copy of a signet, use `mandalore signet export`.
2. **3.0.0 to 4.0.0, on a server with a backup:** opening `signet.db` or
   `server.db` read-write with an SQLite older than 3.51.0 can lose saves. That
   includes the `sqlite3` packages of Debian 13 and Ubuntu 24.04 and 26.04, and
   any program with an older SQLite inside. Later releases keep the lock.
3. **3.0.0 to 4.0.0, if that may have happened:** before anything else, look
   for a deleted WAL the server still holds.
   - macOS: `lsof -a -p PID +L1`, and look for a name ending in `.db-wal`.
   - Linux: `ls -l /proc/PID/fd`, and look for `.db-wal (deleted)`.
   - In a container, run the check inside it, with the PID it shows there.
   - Do this before `mandalore server status`. That command makes a new `-wal`
     file, so the missing one no longer shows in the folder.
4. **If there is one, the saves survive only if the server is the database's
   last user when it stops,** since only then does its close copy the deleted
   WAL in.
   - Close every other program that has the database open; `lsof` on the
     database's path lists them.
   - Run nothing against it, `mandalore` or `sqlite3`, until the server has
     stopped and started again.
   - Stop the server cleanly, never with SIGKILL, which loses the saves. Use
     `kill -TERM PID` and wait for it to exit. Several stop commands follow
     with SIGKILL after a timeout: `docker stop` after 10 seconds unless given
     a longer `--timeout`, systemd after `TimeoutStopSec`, and
     `launchctl bootout` can also escalate.
   - Then start the server, which takes a fresh snapshot.

## Order of work

1. This plan, alone, reviewed before any code.
2. The lock probe and the regression tests, run against main's code to show
   they fail there. The PR records that output; the commit itself comes with
   the fix, so no commit on the branch is red.
3. The page read, and the one call in `Start`.
4. The remaining tests under Proof.
5. Step 0's losing cases on the fixed build, and the release compatibility
   runs.
6. The docs, the sweep rechecked against the final diff, self-review and the
   security pass.

## Risks

- **A wrong or short snapshot would break restores.** This is the main risk.
  The page checks above refuse one, and Proof 4 compares bytes and restores
  across releases.
- **A driver update could drop the page table.** Snapshots would then fail and
  health would say so. The byte test fails first, in `bin/ci`.
- **Snapshots are slower.** In the spike, 1,050 MiB took 1.5 s against 0.7 s on
  macOS, and 4.7 s against 1.0 s in a Linux container. Saves aren't held
  meanwhile, since the write lock is already released, but new segments wait
  for the snapshot, as today. The PR gives before and after figures from
  `TestMeasureSnapshotLock`.
- **Start and stop get slower by the same amount.** The server takes each
  stream's snapshot before it serves, and the final poll at a stop can start
  one inside its 10-second budget. At 1 GiB on Linux, start waits about 4 s
  longer per stream.
- **Memory.** One copy of the database, as today; the buffer is sized once.
- **The page above 1 GiB that SQLite reserves for locks** reads as zeros
  whatever the file holds. SQLite never stores data there, and the spike's
  file, which is past that point, was identical.
- **Security (risky change: stored data).** No new file, network path, secret
  or permission. The query is fixed text on a read-only connection. A read
  error reaches logs and status only through the existing fixed messages, never
  as its own text. The test helper is imported only by tests.

## Proof

1. **The lock survives every snapshot** (acceptance 2). From a separate
   process, `F_GETLK` over SQLite's shared range must find the server's lock.
   - `internal/backup`, for a signet stream and a `server` stream: after the
     start snapshot, a second `Start` (what the daily task calls), a new
     generation begun by `Poll` after a break in continuity, a snapshot that
     fails partway, and ordinary polls and checkpoints.
   - `internal/server`, on `signet.db` and `server.db` of one server: after
     start, after the daily snapshot task itself, and after a restore drill.
   - A control that opens and closes the file must make the probe say "free",
     so the probe can't pass by finding nothing.
   - **These tests never open a live database file outside SQLite in their own
     process.** The server runs inside the test process, so such an open would
     drop the locks itself and prove nothing either way. Every check, copy and
     closer runs in a child process. Existing tests that hash the file
     in-process (`TestSnapshotCopyIsSafeOutsideTheLock`) check no lock and
     stay as they are.
   - The PR shows each snapshot case failing with main's read put back.
2. **An unguarded closer can't delete the WAL,** with no download. The driver's
   `unix-excl` mode skips SQLite's guard. In the spike, on macOS and Linux, a
   second process using it deleted the WAL once the lock was gone, and was
   refused with `SQLITE_BUSY` while it was held. The test runs that closer
   against a server with a backup and saves more. A child process then copies
   the database and its WAL while the server still runs, which is what a
   SIGKILL would leave, and every save is counted in the copy. Stopping the
   server first wouldn't do: its close checkpoints. It must fail on main.
   This stands in for an old SQLite; item 5 uses the real ones.
3. **Both platforms.** `bin/ci` runs these tests on the machine it runs on,
   macOS for our receipts; its Linux builds are only compiled. So the PR also
   records `go test -race -count=1` in the development container
   (`Dockerfile.dev`), for all of `internal/backup` and the new server tests.
   `bin/container` needs a terminal, so this uses the plain `docker run` form
   in `docs/development.md`. The databases sit in the container's own
   filesystem. This is Linux arm64; amd64 is compiled, not run.
4. **Backup, restore and drills are unchanged** (acceptance 4).
   - The decrypted snapshot is byte-identical to the file as it stood under the
     write lock: `TestSnapshotCopyIsSafeOutsideTheLock` for a signet, with
     writes landing meanwhile, and a new case for `server.db`. One run past
     1 GiB is recorded in the PR.
   - The object format and `restore.go` don't change, and the existing backup,
     restore, drill and upgrade tests pass unedited.
   - A backup made by the released 4.0.0 binary restores and drills with this
     build, for both streams. A backup made by this build restores with 4.0.0,
     which is what a rollback needs.
5. **Step 0's losing cases on the fixed build**, 3 runs each on both databases:
   the Debian 13, Ubuntu 26.04 and Ubuntu 24.04 packages, and upstream 3.50.4
   on macOS and Linux. Expected: lock held, WAL kept, 16 of 16 and 9 of 9
   present after SIGKILL. The backup, given time to ship before the kill, holds
   every save. The same script on main's build is the control.
6. **The owner advice is run as written** on a 4.0.0 server in the losing
   state, on macOS and Linux. The check finds the WAL, and still finds it after
   `server status`; a clean stop and start keeps every save and ships a
   complete backup. A second run keeps another program's connection open
   through the stop, to show the loss the advice warns of.
7. `bin/ci` passes, and `govulncheck` finds nothing new.

The independent verifier can repeat items 1, 2 and 5 on the built binary with
their own scripts.

## Rollback

Revert the merge. No stored format, schema, configuration or state changes, and
backups restore in both directions (Proof 4). Reverting brings the exposure
back, so the owner advice would then have to cover the reverted versions too.
