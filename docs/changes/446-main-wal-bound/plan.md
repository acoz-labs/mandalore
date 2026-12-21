# Plan: Keep server.db's and signet.db's WALs bounded without a backup

## Issue

[#446](https://github.com/acoz-labs/mandalore/issues/446). On a server with no
`backup` section, `server.db` and every `signet.db` get a bounded write-ahead log
(WAL), normally 4 to 8 MB, instead of one that grows until the server stops. With
a backup, nothing about checkpoints changes.

Every connection turns SQLite's automatic checkpoint off, because the backup
shipper checkpoints. Without a backup there is no shipper. #445 fixed
`upkeep.db`, which never has one, with `SelfCheckpoint`
(`internal/sqlstore/sqlstore.go`): SQLite checkpoints after a commit that leaves
the WAL at 1,000 pages or more, and cuts a longer file to 4 MiB when the WAL
next restarts.

**Measured first (acceptance 1).** A started server on unchanged main with
production timings. Each round is one real record save in `signet.db` and one
small write in `server.db`. Sizes are in bytes.

| Rounds | signet.db | its WAL | server.db | its WAL |
| --- | --- | --- | --- | --- |
| **No backup** | | | | |
| 500 | 798,720 | 70,167,752 | 172,032 | 2,064,152 |
| 1,000 | 798,720 | 145,613,192 | 172,032 | 4,124,152 |
| 2,000 | 798,720 | 297,278,632 | 172,032 | 8,244,152 |
| 4,000 | 798,720 | 604,436,992 | 172,032 | 16,484,152 |
| 6,000 | 798,720 | 908,839,072 | 172,032 | 24,724,152 |
| **With a backup** (control) | | | | |
| 500 | 1,634,304 | 21,032,632 | 172,032 | 2,064,152 |
| 1,000 | 2,887,680 | 23,162,672 | 172,032 | 4,124,152 |
| 2,000 | 5,087,232 | 23,352,192 | 172,032 | 4,556,752 |
| 4,000 | 9,879,552 | 26,541,072 | 172,032 | 4,556,752 |
| 6,000 | 14,409,728 | 29,734,072 | 172,032 | 4,556,752 |
| **No backup, prototype of this plan** | | | | |
| 500 | 1,802,240 | 4,194,304 | 172,032 | 2,064,152 |
| 1,000 | 2,936,832 | 4,194,304 | 172,032 | 4,120,032 |
| 6,000 | 14,479,360 | 4,194,304 | 172,032 | 4,120,032 |

- A real save commits about 151 KB of WAL, so a signet's WAL grows far faster
  than the 24.7 MB for 6,000 commits measured in #445 with one-page writes.
- **The control's 29.7 MB was the measurement's doing.** It saved through the
  store, without the nudge that a real tool save gives the backup loop. Over
  2,000 varied saves the WAL peaked at 33,227,832 bytes without the nudge and at
  4,552,632 with it, which agrees with the plan review's 4.5 MB.

### The bound

**With no read in progress, the WAL holds at most 999 pages (4.1 MB) plus one
commit.** SQLite checkpoints after the commit that takes it to 1,000 pages, and
the next write reuses the file.

- **One commit can be megabytes.** Over 6,000 saves with bodies of 200 to 3,000
  bytes, the largest was 1,886,960 bytes here and 3,629,720 in the plan review;
  10 and 30 saves passed 1 MiB. They cluster near multiples of 64 and 1,024
  saves, which suggests search-index merges.
- **Largest WAL seen on a prototype:** over 6,000 varied saves, 4,873,992 bytes
  on a server that wasn't started and 5,706,232 on a started one; 7.1 MB in the
  plan review. The docs will say 4 to 8 MB.
- **A read in progress adds whatever is written while it lasts.** So does a run
  of short reads with no gap between them. Two things in the server do this:
  the database check, at every start and daily, and the droid link queue, at
  every start and hourly, which reads each unlinked record in turn. With 3,000
  unlinked records and about 37 saves a second, the queue ran for 36 s and the
  WAL peaked at 22,828,952 bytes. It was back at 4 MiB when the queue ended.

## Files that change

- `internal/sqlstore/sqlstore.go`: `SetWriteWait` and `SelfCheckpoint` each
  remember their setting on the `DB`, so they combine in either order. Today
  the second call drops the first's setting.
- `internal/signetdb/signetdb.go`, `internal/memory/sqlite.go`: an open option,
  `SelfCheckpoint`, passed through to `sqlstore`, off by default.
- `internal/server/config.go`, `server.go`, `signet.go`: the one decision,
  `Config.selfCheckpoint()`, true when there is no `backup` section. `newServer`
  uses it for `server.db` and `openSignet` for each `signet.db`.
- `internal/backup/shipper.go`, in `NewShipper` only: it reads
  `PRAGMA wal_autocheckpoint` on the writer it is given and refuses anything
  but 0.
- Tests: `internal/server/upkeep_wal_test.go`, renamed `wal_test.go` and
  extended; `internal/sqlstore/sqlstore_test.go`;
  `internal/backup/backup_test.go`; `internal/backup/upgrade_drill_test.go`,
  whose two raw writers have SQLite's default of 1,000 and must set 0 to pass
  the new refusal.
- Docs: `docs/server.md`, `docs/architecture.md`,
  `docs/design/3.0/03-history-and-portability.md`,
  `docs/design/3.0/10-upkeep.md`, and `docs/repository.md`, whose line saying
  `server.db` and `signet.db` still grow is corrected.
- Docs-only extra, unrelated to the WAL: the example link in
  `docs/deploy/local.md` still uses `/p/`, a page 4.0 removed. It becomes one
  that still exists, once the sentence around it is checked against the route.

### One checkpointer per database

- **Where it is decided.** `newServer` builds shippers only when `c.Backup` is
  set, and turns self-checkpointing on only when it isn't. The configuration
  doesn't change while a process runs.
- **What refuses a wrong combination.** `NewShipper` won't start on a writer
  that checkpoints itself, so the server doesn't start. A `SelfCheckpoint` call
  made after that closes the writer the shipper holds, so its next seal fails
  and the stream reports failing; it can't go on unnoticed.
- **Two servers on the same files**, one with a backup and one without. Nothing
  locks this out, on main or here. The refusal can't see another process, so the
  shipper's existing protections cover it: SQLite allows one checkpoint at a
  time, the pinned read keeps any checkpoint from passing unsealed frames, and a
  break in continuity starts a new generation. In a prototype and in the plan
  review's 16 overlap runs, every restore matched.
- **What such an overlap does cost, on main too:** the server without a backup
  runs `dropStale` on the shared `upkeep.db`, which deletes the running shipper's
  progress and snapshot schedule. Each such start caused two extra generations
  in the plan review, and extra generations use up retention. This change
  doesn't make it worse and doesn't fix it.

### Every writable open of server.db and signet.db

Only the running server without a backup checkpoints itself. Commands never do:
beside a server, the server's own writes or its shipper checkpoint for them, and
with no server, closing the last connection checkpoints and removes the WAL, as
it does today.

| Open | Self-checkpoints | Why that is safe |
| --- | --- | --- |
| Server: `server.db` (`newServer`) | Only without a backup | The same condition builds the shipper |
| Server: `signet.db`, both the upgrade probe and the serving open (`openSignet`) | Only without a backup | As above; embedding, droid jobs and adoption write through the serving open |
| Server: `upkeep.db` (`openUpkeep`) | Yes (#445) | It never has a shipper |
| `backup drill`: `upkeep.db` (`serverdb.Open`) | No | One health row and one state row; the server's writes checkpoint them |
| OAuth client and owner passkey commands (`openServerDB` in `oauth_admin.go`, `owner.go`) | No | Short writes; see above |
| `mandalore call` (`OpenCLISignet`) | No | Uses `SetWriteWait` alone |
| `adopt` commands (`adoptStore`, and `serverdb.Open` for ingest tokens) | No | Short writes; removing a source is one transaction |
| `chaincode import-bookmarks`, `upkeep revert` | No | Beside a server, a large import leaves a large WAL until the server's next saves, or its shipper, checkpoint it |
| `signet create`, import, `migrate` (`signetdb.Create`, `CreateAt`, `memory.OpenDB`) | No | New files no server has open yet |
| `migrate`: `server.db` (`importServerState`) | No | New, or one an earlier signet's migration made; one transaction, and closing checkpoints it |
| `eval`'s temporary signet (`internal/evaluation/build.go`) | No | Deleted after the run; no server opens it |
| Schema upgrade (`sqlstore.Open`) and its snapshot | No | Runs before the setting is applied; `OpenWithoutUpgrade` differs only in refusing an old schema |
| Shipper's checkpoint connection | No | It sets 0 itself and checkpoints explicitly |

A command that closes while a server with a backup is starting can still be the
last connection and checkpoint, as today. A server's start always takes a new
full snapshot, which covers that.

### Adding and removing a backup

Both need a restart, and the existing start does the work.

- **Adding.** Whatever the last run left, `Shipper.Start` checkpoints it under
  the write lock, then takes a full snapshot as a new generation. If a reader
  blocks that checkpoint, no snapshot is taken and the loop retries.
- **Removing.** The server starts without shippers and `dropStale` deletes the
  stream's backup progress from `upkeep.db`. The spool and the destination's
  objects stay where they are, and what the destination holds still restores.
- **Adding again.** A new generation starts. Objects of the old one that never
  shipped are deleted from the spool, not uploaded. The new snapshot holds their
  data, but a restore to a time between the last upload and the removal isn't
  possible. The destination's old generations stay until retention prunes them.

A prototype ran no backup, backup, backup with the destination failing, no
backup, and backup again, with 60 saves in each, once with clean stops and once
with files as a kill leaves them. Each restore of both databases equalled the
live one row for row. The 60 or 61 spooled objects were cleared when the backup
came back.

### A WAL an earlier version left oversized

SQLite shrinks it; no code truncates or deletes a WAL. Measured on both
databases with 10 MB WALs:

| Also connected at start | No backup | With a backup |
| --- | --- | --- |
| Nobody | Gone once the server has opened it | The same, before the shipper exists |
| Another connection | Cut to 4 MiB by the first or second write | **Exception:** not cut |
| A read in progress | Grows until that read ends, then cut by the second write | As above, once the read ends |

- "Nobody" already works on main for these two databases, because the server
  opens each one twice and the first close is the last connection's.
- **The exception, accepted by the requester.** With a backup configured, and
  another process holding the database open when the server starts, an oversized
  WAL is not cut. Cutting it would change the settings of a database the shipper
  owns, so nothing here does.
  - It is reused without growing: 10.8 MB and 10.3 MB files stayed at exactly
    their size over 300 saves and 3,000 `server.db` writes, in three runs, and
    the restore equalled the live signet. It could grow only if more than its
    own size were written between two of the shipper's checkpoints.
  - While it is over 4 MiB, an idle server checkpoints every second instead of
    every minute (12 times in 12 seconds in the plan review, on main).
  - A clean stop with nothing else connected clears it.
  - `docs/server.md` and the PR will say all of this.
- **The WAL that wasn't cut in 1 of 32 runs** was most likely held by the droid
  link queue's run of short reads, not the database check as first suspected.
  That run wasn't instrumented, but later ones showed the same thing. A save's own checkpoint then always finds a reader one save behind, so the WAL
  never restarts. In 100 started servers, 7 WALs were still uncut after six
  saves, and all 7 were cut while the queue was still running. With the queue switched off, the two slowest of 100 were cut on the
  seventh save.

### Latency

About one save in 27 now includes a checkpoint; the median save doesn't change.
Measured through the prototype on a signet of 10,000 records (24 MB), 1,000 saves
a run, with no other test suite running. Times are in milliseconds.

| Run | Checkpoint in saves | Mean | p50 | p95 | p99 | Slowest | Largest WAL |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | No | 3.17 | 3.05 | 3.83 | 5.96 | 12.52 | 150,116,352 |
| 1 | Yes | 4.30 | 3.30 | 9.43 | 14.64 | 224.22 | 4,293,072 |
| 2 | No | 3.35 | 3.18 | 4.04 | 4.88 | 13.88 | 151,253,472 |
| 2 | Yes | 3.50 | 3.12 | 4.31 | 11.19 | 13.35 | 4,350,752 |
| 3 | No | 3.34 | 3.21 | 3.98 | 4.31 | 9.61 | 149,955,672 |
| 3 | Yes | 3.54 | 3.09 | 4.58 | 11.01 | 18.71 | 4,260,112 |

- **One save took 224 ms**, in the first run only. Its cause isn't known. The plan
  review's slowest was 27 ms in 6,000 saves, on main and the prototype alike.
  See Proof for what decides it.
- **The first save on a leftover WAL can stall once, beside another connection.**
  The stall grows with the distinct pages in the WAL, not with its size. On a
  1.5 GB WAL that rewrote the same 24 MB the first two saves took 27 and 38 ms.
  On 422 MB of distinct pages the first took 1.97 to 1.99 s (plan review). With
  nobody else connected, that copy happens while the server opens the file.

## Order of work

1. `sqlstore`: the two settings combine, with a test. No caller changes.
2. `backup`: `NewShipper`'s refusal, its test, and the two raw writers.
3. The open option and the server's decision, with the bound, restart and
   leftover-WAL tests.
4. The docs and the lesson.
5. Remove or break each piece in turn, one at a time in a worktree of its own,
   and record which test fails.
6. If the fix for #450 (`Shipper.Start`'s read of the live database) merges
   first, rebase onto it and rerun the backup and restore proof. This PR changes
   nothing there.

## Risks

- **Two checkpointers on one WAL.** The shipper's pin and continuity checks
  already protect the backup: with its writer checkpointing itself 470 times, the
  plan review still restored every sampled point. The single decision and the
  refusal in `NewShipper` are an extra guard, so the backup doesn't rest on those
  alone.
- **The bound isn't absolute.** Large commits and reads both raise it; see The
  bound. The docs will say so.
- **A checkpoint now runs inside some saves**; see Latency.
- **A reader of the docs deletes a WAL by hand.** `docs/server.md` already warns
  against it for `upkeep.db`; the warning will cover all three.
- **Test time.** `internal/server`'s race steps run at 313 to 347 s of a 600 s
  limit. The new tests should add under 30 s in all; the PR will give each
  step's time.

## Proof

Tests of the change must fail with the change removed. Tests of behaviour main
already has are marked as regression guards: they aren't proof of the change, and
each is shown to fail by breaking what it relies on.

| Acceptance | Test | Bound and writes | Fails when |
| --- | --- | --- | --- |
| 1. Measure `signet.db` first | The table above, repeated in the PR | 6,000 saves | One-off; the next test keeps it covered |
| 2. Bounded without a backup | `TestWALsStayBoundedWithoutABackup`: real saves with one fixed body size, and `server.db` writes. The server isn't started, so its own reads can't hold the WAL | 200 saves (about 30 MB of WAL on main) and 2,500 writes (10.3 MB on main), each WAL at most 5 MiB | Self-checkpointing is off for that database |
| 3. The shipper stays the only checkpointer | `TestOneCheckpointerPerDatabase`: the setting on every writer and reader, 0 everywhere with a backup; 1,000 on writers and 0 on readers without | None | The decision ignores the backup, or is off |
| 3. | `TestShipperRefusesASelfCheckpointingWriter` | None | The refusal is removed |
| 3 and 4. Backup, restore, adding and removing | `TestBackupAddedAndRemovedAcrossRestarts`: the sequence above, by clean stops and with a kill's files. Both streams restore equal to the live databases, the drill passes, the old spool is cleared | 60 saves a step | **Regression guard:** broken by `Start` keeping the old generation instead of taking a new one |
| 3. | `TestServersWithAndWithoutABackupOverlap`: the test drives the shipper itself and never asks it to checkpoint, so every change to the database file is the other server's checkpoint. It counts them and requires at least one | 120 saves | **Regression guard:** broken by disabling the pin and the continuity check together. The count fails if self-checkpointing is off |
| 5. A leftover WAL shrinks | `TestLeftoverWALsAreReclaimed`, no backup: beside another connection; and with two overlapping reads, where the WAL must stay after the first ends and be cut within two saves of the second ending. Server not started | WALs over 8 MiB, cut to 5 MiB or less | Self-checkpointing is off |
| 5. | The same, nobody else connected, with and without a backup | Cut by the time the server is open | **Regression guard:** broken by holding a connection open |
| 5, the exception | `TestLeftoverWALWithABackupIsReusedNotGrown`: a backup, and another connection open at start. The restore must match | WALs over 8 MiB, no larger after 100 saves and 500 `server.db` writes | **Regression guard:** broken by stopping the shipper's checkpoints |
| 6. No data loss | The leftover tests and the restart test compare every row before and after, and run the integrity check | As above | A changed row in the copied files |

`TestWriteWaitAndSelfCheckpointCombine` covers the two settings in both orders,
and fails on main's setters.

**One-off runs on the final code, reported in the PR:**

- **Bound:** at least 6,000 saves with varied bodies, started and not started,
  with the largest commit and the largest WAL.
- **State from before the change:** a server binary built from main, killed with
  SIGKILL on an oversized WAL, then opened by the changed binary with and without
  a backup, every row compared.
- **Kills during the copy:** a WAL with at least 400 MB of distinct pages, killed
  during the open, and during the first save beside another connection. The PR
  gives where each kill landed. Every row must survive each one.
- **The uncut WAL:** at least 32 started servers. For each WAL not cut within two
  saves, record whether the link queue, the database check or another read was in
  progress. It passes if later saves cut every one and each had such a read.
- **Latency:** at least three runs each of main and the change, 1,000 saves a run.
  Log every save over 100 ms with whether it checkpointed. If such saves occur
  only with the change, they are explained before merge.

`bin/ci`, `bin/check-current-docs`, `bin/sdlc check` and `govulncheck` must
pass. The independent verifier should repeat the growth run, and the
add, remove and add-again sequence, on the built binary.

## Rollback

Revert the PR. Neither setting is stored in a database, so an earlier version
opens the files as before and its WAL grows again. No schema, configuration or
backup format changes.
