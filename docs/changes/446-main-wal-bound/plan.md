# Plan: Keep server.db's and signet.db's WALs bounded without a backup

## Issue

[#446](https://github.com/acoz-labs/mandalore/issues/446). On a server with no
`backup` section, `server.db` and every `signet.db` get a write-ahead log (WAL)
that stays near 4 MB, instead of one that grows until the server stops. With a
backup, nothing about checkpoints changes.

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
- With a backup, the WAL is as large as what is written between two of the
  shipper's one-second polls: this run saved about 60 records a second. That is
  existing behaviour and stays as it is.

## Files that change

- `internal/sqlstore/sqlstore.go`: `SetWriteWait` and `SelfCheckpoint` each
  remember their setting on the `DB`, so they combine in either order. Today
  the second call drops the first's setting.
- `internal/signetdb/signetdb.go`, `internal/memory/sqlite.go`: an open option,
  `SelfCheckpoint`, passed through to `sqlstore`, off by default.
- `internal/server/config.go`, `server.go`, `signet.go`: the one decision,
  `Config.selfCheckpoint()`, true when there is no `backup` section. `newServer`
  uses it for `server.db` and `openSignet` for each `signet.db`.
- `internal/backup/shipper.go`: `NewShipper` reads `PRAGMA wal_autocheckpoint`
  on the writer it is given and refuses anything but 0.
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
  locks this out, on main or here. The existing protections against another
  process's checkpoint cover it: SQLite allows one checkpoint at a time, the
  shipper's pinned read keeps any checkpoint from passing unsealed frames, and a
  break in continuity starts a new generation. In a prototype, both servers
  saved in turn, 300 saves in all, and the restore equalled the live signet at
  100, 200 and 300.

### Every writable open of server.db and signet.db

Only the running server without a backup checkpoints itself. Commands never do:
beside a server, the server's own writes or its shipper checkpoint for them, and
with no server, closing the last connection checkpoints and removes the WAL, as
it does today.

| Open | Self-checkpoints | Why that is safe |
| --- | --- | --- |
| Server: `server.db` (`newServer`) | Only without a backup | The same condition builds the shipper |
| Server: `signet.db`, both the upgrade probe and the serving open (`openSignet`) | Only without a backup | As above; embedding, droid jobs and adoption write through the serving open |
| `upkeep.db` (`openUpkeep`) | Always (#445) | It never has a shipper |
| OAuth client and owner passkey commands (`openServerDB` in `oauth_admin.go`, `owner.go`) | No | Short writes; see above |
| `mandalore call` (`OpenCLISignet`) | No | Uses `SetWriteWait` alone |
| `adopt` commands (`adoptStore`, and `serverdb.Open` for ingest tokens) | No | Short writes; removing a source is one transaction |
| `chaincode import-bookmarks`, `upkeep revert` | No | Its WAL can grow for the length of the command only |
| `signet create`, import, `migrate` (`signetdb.Create`, `CreateAt`, `memory.OpenDB`, `importServerState`) | No | New files no server has open yet |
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
| Another connection | Cut to 4 MiB by the first or second write | Not cut: it is reused without growing, until the last connection closes |
| A read in progress | Grows until that read ends, then cut by the second write | As above, once the read ends |

- "Nobody" already works on main, for these two databases, because the server
  opens each one twice and the first close is the last connection's.
- The right-hand column is today's behaviour. Cutting the file there would mean
  changing the settings of a database the shipper owns, so it is left alone.
- The server's own start-time database check is a long read too. In 1 of 32
  prototype runs, `signet.db`'s WAL wasn't cut in the six saves after the other
  read ended. That check is the likely cause but wasn't caught in the act.

### Latency

About one save in 27 now includes a checkpoint, which adds roughly 8 ms to it;
the median save doesn't change. Measured through the prototype on a signet of
10,000 records (24 MB), 1,000 saves a run, with no other test suite running.
Times are in milliseconds.

| Run | Checkpoint in saves | Mean | p50 | p95 | p99 | Slowest | Largest WAL |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | No | 3.17 | 3.05 | 3.83 | 5.96 | 12.52 | 150,116,352 |
| 1 | Yes | 4.30 | 3.30 | 9.43 | 14.64 | 224.22 | 4,293,072 |
| 2 | No | 3.35 | 3.18 | 4.04 | 4.88 | 13.88 | 151,253,472 |
| 2 | Yes | 3.50 | 3.12 | 4.31 | 11.19 | 13.35 | 4,350,752 |
| 3 | No | 3.34 | 3.21 | 3.98 | 4.31 | 9.61 | 149,955,672 |
| 3 | Yes | 3.54 | 3.09 | 4.58 | 11.01 | 18.71 | 4,260,112 |

- One save took 224 ms, in the first run only. Its cause is unknown; the runs on
  the final code will show whether it recurs.
- The largest single commit was at most 338 KB.
- On a 1.5 GB leftover WAL beside another connection, the first two saves took
  27 and 38 ms, and the second cut the file to 4 MiB. The open took 0.49 s.

## Order of work

1. `sqlstore`: the two settings combine, with a test. No caller changes.
2. `backup`: `NewShipper`'s refusal, its test, and the two raw writers.
3. The open option and the server's decision, with the bound, restart and
   leftover-WAL tests.
4. The docs and the lesson.
5. Remove each guard in turn, one at a time in a worktree of its own, and
   record which test fails.

## Risks

- **Two checkpointers on one WAL** would lose data from a backup, silently.
  Contained by the single decision, the refusal in `NewShipper`, and the
  shipper's existing pin and continuity checks.
- **The bound isn't absolute.** It is 1,000 frames (4,120,032 bytes) plus the
  largest single commit, and while a read is in progress the WAL also keeps
  whatever is written meanwhile. The daily database check is such a read. The
  docs will say so.
- **A checkpoint now runs inside some saves**; see Latency.
- **A reader of the docs deletes a WAL by hand.** `docs/server.md` already warns
  against it for `upkeep.db`; the warning will cover all three.
- **Test time.** `internal/server`'s race steps run at 313 to 347 s of a 600 s
  limit. The new tests should add under 30 s in all; the PR will give each
  step's time.

## Proof

Each test must fail with the code it covers removed.

| Acceptance | Test | Bound and writes |
| --- | --- | --- |
| 1. Measure `signet.db` first | The table above, repeated in the PR; the test for 2 keeps it covered | 6,000 saves |
| 2. Bounded without a backup | `TestWALsStayBoundedWithoutABackup`: real record saves, and `server.db` writes, on a server without a backup | 200 saves (about 30 MB of WAL on main) and 2,500 writes (10.3 MB on main). Bound: 4,120,032 bytes plus the largest commit the test saw, itself asserted under 1 MiB |
| 3. The shipper stays the only checkpointer | `TestOneCheckpointerPerDatabase`: the setting read on every writer and reader, with a backup (0) and without (1,000 on writers, 0 on readers); `TestShipperRefusesASelfCheckpointingWriter`. Backup and restore: the test for 4, on the changed code, and the whole `internal/backup` suite | No count |
| 4. Adding and removing a backup | `TestBackupAddedAndRemovedAcrossRestarts`, with clean stops and with a kill's files: the sequence above. Restores of both streams equal the live databases, the signet drill passes, and the old spool is cleared | 60 saves a step |
| 5. A leftover WAL shrinks | `TestLeftoverWALsAreReclaimed`: both databases, in the three no-backup cases above, on a server that isn't started so its own check can't hold the WAL | WALs over 8 MiB, cut to 5 MiB or less at open, or by the second write |
| 6. No data loss | The tests for 4 and 5 compare every row before and after, and run the integrity check | As above |

`TestWriteWaitAndSelfCheckpointCombine` covers the two settings in both orders.
`TestServersWithAndWithoutABackupOverlap` keeps the two-server prototype, with
60 saves.

One-off checks, reported in the PR: a server binary built from main, killed with
SIGKILL on an oversized WAL, then opened by the changed binary with and without
a backup, every row compared; repeated kills during that first start; and the
latency runs again on the final code.

`bin/ci`, `bin/check-current-docs`, `bin/sdlc check` and `govulncheck` must
pass. The independent verifier should repeat the growth run, and the
add, remove and add-again sequence, on the built binary.

## Rollback

Revert the PR. Neither setting is stored in a database, so an earlier version
opens the files as before and its WAL grows again. No schema, configuration or
backup format changes.
