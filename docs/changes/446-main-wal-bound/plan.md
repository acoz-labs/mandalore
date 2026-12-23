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
  of short reads with no gap between them, which keeps a reader one save
  behind every checkpoint, so the WAL never restarts. The droid link queue does
  this: at every start and hourly it reads each unlinked record in its own
  read, back to back. Unchanged, its WAL peak grows with the backlog and the save
  rate without limit (past 3 GiB in the runs below, where they were stopped). This change makes the queue
  wait for a checkpoint between records; see The link queue waits.
- **The database check is one read**, at every start and daily. It adds what is
  written while it runs, the same on main as with this change; see The database
  check.
- **No other run of back-to-back reads.** A sweep of the server's background
  work found the link queue only. The other long single reads are the search
  index's daily upkeep and its vector load, the index check at open, and the
  weekly restore drill's comparison, which holds one read of the live database
  for the whole comparison. Each adds what is written while it runs, as the
  check does, and none is a back-to-back run the wait could break up.

## Files that change

- `internal/sqlstore/sqlstore.go`: `SetWriteWait` and `SelfCheckpoint` each
  remember their setting on the `DB`, so they combine in either order. Today
  the second call drops the first's setting.
- `internal/signetdb/signetdb.go`, `internal/memory/sqlite.go`: an open option,
  `SelfCheckpoint`, passed through to `sqlstore`, off by default.
- `internal/server/config.go`, `server.go`, `signet.go`: the one decision,
  `Config.selfCheckpoint()`, true when there is no `backup` section. `newServer`
  uses it for `server.db` and `openSignet` for each `signet.db`.
- `internal/sqlstore/wal.go` (new): `FramesInUse(path)`, which counts the
  frames of the WAL's current generation by reading the `-wal` file alone.
- `internal/server/signet.go`: besides the open option, a test hook
  (`afterShipCheckpoint`) in the backup loop, so a test counts the shipper's
  checkpoints by source.
- `internal/server/droid.go`: the link queue's `Yield` waits for a checkpoint
  when the WAL holds more than 2,048 frames in use (8 MiB of 4 KiB pages).
- `internal/backup/shipper.go`, in `NewShipper` only: it reads
  `PRAGMA wal_autocheckpoint` on the writer it is given and refuses anything
  but 0.
- Tests: `internal/server/upkeep_wal_test.go`, renamed `wal_test.go` and
  extended; `internal/server/droid_wal_test.go` (new);
  `internal/sqlstore/sqlstore_test.go`; `internal/sqlstore/wal_test.go` (new);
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

### The link queue waits

**Between records, when the WAL holds more than 2,048 frames in use, the queue
waits, holding no read, until the WAL restarts.** The checkpoint that lets it
restart is whichever one the database already has: a save's own checkpoint
without a backup, the shipper's with one. The queue never checkpoints.

- **It stops waiting** as soon as the frames in use fall (the WAL restarted),
  once they haven't grown for 100 ms (nothing is committing, so nothing needs
  room), or after 1 s at most.
- **Why wait rather than checkpoint.** With a backup the shipper must stay the
  only checkpointer: it seals frames before any checkpoint may pass them, and a
  checkpoint from elsewhere is what its pin and continuity checks exist to
  survive, not something to add on purpose. Without a backup, a save's own
  checkpoint already does the work once nothing holds a read. One rule covers
  both, and the queue never needs the writer or the signet's lock to make room.
- **Frames in use, not file size.** With a backup the file is never cut, so its
  size stays at its high-water mark and a size check would wait to the cap
  before every record. `FramesInUse` counts frames from the first while each
  frame's salts equal the WAL header's. A restart writes new salts, so frames
  from before it stop counting at once. It finds the end with a binary search
  over frame headers, about 20 reads of 24 bytes. In a prototype its count
  equalled SQLite's own count of frames in the log at every point sampled.
- **Why not the shipper's `walEnd`.** It checks every frame's checksum from the
  start, which reads the whole WAL: before each record, that could be gigabytes.
  The shipper needs the checksums, as it ships those frames; the wait only needs
  a count. So the counter goes in `sqlstore`, and `internal/backup` keeps only
  the `NewShipper` refusal.
- **Reading the `-wal` file can't drop a lock SQLite holds.** POSIX `fcntl`
  locks belong to the process and the file, and closing any descriptor of that
  file releases them, which is #450's bug for the database file. SQLite never
  locks the `-wal` file. It locks the database file (`unixLock` in
  `os_unix.c`) and the `-shm` file: the WAL's read and write locks
  (`walLockShared`, `walLockExclusive` in `wal.c`) go through
  `sqlite3OsShmLock` to `unixShmSystemLock`, which locks the `-shm`
  descriptor. The counter opens only the `-wal` file, read-only, and takes no
  lock, so it never blocks the shipper or a save. A read racing a commit or a
  restart can miscount once; the wait reads again every 5 ms, and the worst a
  wrong count does is end one wait early or late. A rolled-back transaction
  that spilled pages to the WAL can leave the count too high until the next
  restart (risk "The wait miscounts").
- **Idle cost: at most one wait a run.** With no saves the frames in use stay
  under the threshold, or stop growing and the wait ends after 100 ms. The
  queue then doesn't wait again until something commits: a complete checkpoint
  restarts the WAL only at the next write, so without that rule a WAL left over
  the threshold when saves stop would cost 100 ms on every later record (found
  in the self-review). In the idle runs below the queue never waited.
- **A claim's run doesn't wait.** A droid's claim builds one job on the request
  path, a few reads, too few to hold the WAL, and the claim's call stays short.
- **The bound while the queue runs** is the threshold, plus what is written
  during one record's read, plus one commit. With the start-time database check
  switched off, so that only the queue held reads, the most frames in use at 166
  to 176 saves a second were 4,528 to 5,642 (18.7 to 23.2 MB), with and without
  a backup, over 4 minutes each. Main, in the same conditions, reached 781,855
  (3.2 GB) in 2m10s. At 25 saves a second the whole run, check included, stayed
  at 8.9 to 20.8 MB. The higher peaks in the table at 200 saves a second
  (36 to 71 MB) are the database check's: the frames it holds stay in use until
  the next restart after it ends.

**Measured** on a prototype on main at `d1bbe56`, with synthetic signets of
3,000 and 9,000 unlinked records, the queue started with the server, and steady
saves. Each case ran in its own process, at most 12 minutes, beside other
jobs' checks. "Main" is the prototype with self-checkpointing and the wait both
off. "Restarts" counts changes of the WAL header's salts.

| Backlog | Saves/s | Backup | Build | Queue | Records/s | Peak WAL | Restarts | Shipper checkpoints (complete) | Waits (to the cap), time waiting |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 3,000 | 25 | No | Main | 2m13s | 22.5 | 532.1 MB | 1 | – | – |
| 3,000 | 25 | No | Self-checkpoint, no wait | 2m00s | 25.1 | 77.1 MB | 22 | – | – |
| 3,000 | 25 | No | **This change** | 2m02s | 24.5 | **8.9 MB** | 61 | – | 41 (0), 2.7 s |
| 3,000 | 25 | Yes | Main | 2m01s | 24.9 | 16.7 MB | 342 | 3,132 (1,155) | – |
| 3,000 | 25 | Yes | **This change** | 2m03s | 24.4 | **15.9 MB** | 306 | 3,162 (1,345) | 2 (0), 0.1 s |
| 3,000 | 248 | No | Main | stopped at 3 GiB after 1m25s, 879 done | 10.3 | 3.2 GB | 1 | – | – |
| 3,000 | 244 | No | Self-checkpoint, no wait | stopped at 3 GiB after 1m27s, 1,140 done | 13.1 | 3.2 GB | 1 | – | – |
| 3,000 | 233 | No | **This change** | not done in 12 min, 2,726 done | 3.8 | **36.8 MB** | 1,597 | – | 1,597 (0), 59.8 s |
| 3,000 | 82 | Yes | Main | 3m23s | 14.8 | 1.81 GB | 3 | 4,543 (831) | – |
| 3,000 | 81 | Yes | **This change** | 3m37s | 13.9 | **12.2 MB** | 292 | 4,536 (1,087) | 288 (0), 11.1 s |
| 9,000 | 25 | No | Main | not done in 12 min, 4,569 done | 6.3 | 2.75 GB | 1 | – | – |
| 9,000 | 25 | No | Self-checkpoint, no wait | not done, 7,610 done | 10.6 | 2.69 GB | 1 | – | – |
| 9,000 | 25 | No | **This change** | not done, 7,317 done | 10.2 | **17.7 MB** | 308 | – | 307 (1), 20.5 s |
| 9,000 | 25 | Yes | Main | not done, 5,450 done | 7.6 | 1.35 GB | 13 | 16,143 (2,173) | – |
| 9,000 | 25 | Yes | **This change** | not done, 5,677 done | 7.9 | **20.8 MB** | 314 | 17,054 (3,010) | 306 (1), 15.3 s |
| 9,000 | 163 | No | Main | stopped at 3 GiB after 2m09s, 452 done | 3.5 | 3.2 GB | 1 | – | – |
| 9,000 | 183 | No | Self-checkpoint, no wait | stopped at 3 GiB after 1m54s, 717 done | 6.3 | 3.2 GB | 1 | – | – |
| 9,000 | 207 | No | **This change** | not done in 12 min, 1,901 done | 2.6 | **71.1 MB** | 1,410 | – | 1,414 (2), 65.6 s |
| 9,000 | 67 | Yes | Main | stopped at 3 GiB after 5m18s, 2,303 done | 7.2 | 3.2 GB | 1 | 6,244 (678) | – |
| 9,000 | 76 | Yes | **This change** | not done in 12 min, 3,809 done | 5.3 | **36.1 MB** | 835 | 14,313 (1,735) | 835 (1), 43.0 s |
| 3,000 | 0 | No | Self-checkpoint, no wait | 1m08s | 44.3 | 15.8 MB | 1 | – | – |
| 3,000 | 0 | No | **This change** | 1m06s | 45.5 | 15.8 MB | 1 | – | 0 |
| 3,000 | 0 | Yes | Main | 1m07s | 44.8 | 12.1 MB | 2 | 4 (4) | – |
| 3,000 | 0 | Yes | **This change** | 1m10s | 42.8 | 9.9 MB | 2 | 4 (4) | 0 |

- **With a backup, the shipper's checkpoint does the cutting.** The writer's
  automatic checkpoint is 0 (refused otherwise) and the queue makes none, so
  every restart in those rows followed a shipper checkpoint. At 9,000 records
  and 25 saves/s the WAL restarted 13 times on main and 314 times with the wait,
  from about the same number of shipper checkpoints: on main nearly all of them
  found the queue's reader in the way.
- **With a backup the test couldn't reach 200 saves a second**: its saving loop
  reached 67 to 82 saves a second, as each save also nudges the shipper.
- **Throughput.** At 25 saves/s the queue is as fast or faster with the wait,
  because reads slow down as the WAL grows. At 200 saves/s and more it is two to
  three times slower than main managed before main's WAL passed 3 GiB, as it
  gives way to about 230 checkpoints a minute; saves weren't slowed (233 a
  second against 248). Sustained, that rate is about 20 million saves a day.
- **The idle rows' 15.8 MB is a file size, not frames in use**: the queue's own
  inserts grew the file before the first restart, and the wait, reading frames
  in use, never waited.
- **The cost of a record's read.** The prototype's records cost about 22 ms each
  in the queue with no saves (3,000 in 66 s); the plan review's cost about 72 ms,
  because a small vocabulary gives each record more candidates. Real signets
  sit between, and the wait doesn't depend on the cost: a slower record only adds
  its own read time's writes to the bound. The proof's one-off runs use both
  vocabularies.

### The database check

One read transaction validates the whole record graph, so it can't wait between
parts without validating a graph no single moment had. Its WAL peak is what is
written while it runs, the same on main and with this change, with and without a
backup:

| Records | Saves/s | Check took | Peak WAL, main | Peak WAL, this change (no backup) | This change, backup |
| --- | --- | --- | --- | --- | --- |
| 3,000 | 23 | 0.48 s | 1.7 MB | 1.6 MB | 1.6 MB |
| 3,000 | 234 to 248 | 0.50 to 0.55 s | 19.4 MB | 19.0 MB | 18.7 MB |
| 9,000 | 25 | 1.33 to 1.37 s | 5.0 MB | 5.1 MB | 5.0 MB |
| 9,000 | 190 to 200 | 1.72 to 1.81 s | 51.0 MB | 50.1 MB | 52.5 MB |
| 10,000 | 25 | 1.83 s | | 6.4 MB | |
| 10,000 | 168 to 188 | 2.55 to 2.66 s | 69.8 MB | 63.8 MB | |
| 50,000 | 25 | 10.5 s | | 41.9 MB | |
| 50,000 | 127 to 179 | 14.8 to 15.8 s | 385.1 MB | 285.7 MB | 398.0 MB |

The check's time grows with the signet, about 0.2 to 0.3 ms a record, and its
extra is that time times what is saved meanwhile. At 25 saves a second it stays
near the 4 to 8 MB bound up to 10,000 records and adds about 42 MB at 50,000; at
130 to 190 a second it adds 64 to 70 MB at 10,000 records and 290 to 400 MB at
50,000, for the 15 s the check takes, at start and once a day. The next
checkpoint after it ends cuts the WAL. The requester accepted the check
unchanged, with this as its stated extra; the docs give the figures. Splitting
the check would need a design of its own.

The 10,000- and 50,000-record rows ran on the prototype on main at
`d1bbe56`, whose check is main's, in shared slots, after the plan confirmation
asked for a larger signet.

**The other long single reads** (plan confirmation L2), timed three times each
on the same 9,000-record signet, with a vector for every item:

| Read | When | Time |
| --- | --- | --- |
| Search index check (`searchindex.Check`), at open and in the daily index upkeep | At open, daily | 0.49 s |
| Vector load (`loadVectors`'s query, 9,000 vectors) | At start, after the index upkeep | 0.08 s |
| Database check, for comparison | At start, daily | 1.38 s |
| Restore drill's comparison, one read of the live signet | Weekly, with a backup | 1.73 to 2.47 s |

The drill's comparison is the longest, so the docs give both it and the check.
The first of the three drills reported a mismatch while the server's start-time
upkeep was still writing; the next two matched, and all three times are shown.
None of these reads changes here.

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

**On the final code** (`8b09091` against main at `d1bbe56`, 6,000 saves each in
6 runs of 1,000, on the same 10,000-record signet, each build alone on the
machine): p50 3.04 and 3.08 ms, p95 3.72 and 3.91, p99 3.94 and 13.46, slowest
23.3 and 33.7, no save over 40 ms in either, and the largest WAL 151,142,232 and
5,290,112 bytes. The change has no more saves over 100 ms than main (none), which
was the pass condition. The release notes give these figures, not the
prototype's one save in 27.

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
4. `FramesInUse` and the link queue's wait, with their tests.
5. The docs, the lesson, and #446's entry in `docs/releases/unreleased.md`.
6. Remove or break each piece in turn, one at a time in a worktree of its own,
   and record which test fails.
7. The fix for #450 merged before this plan's second revision, and the branch
   and the prototype now sit on it. Its fix changes how `Shipper.Start` reads the
   live database: through `sqlite_dbpage`, inside its read transaction. This PR
   changes nothing there, but the exception depends on that read. So these run
   on a head that contains #450, and again on the rebased head whenever main
   moves before merge; each rebased head goes back for review:
   - the full `internal/backup` suite and the server's backup tests;
   - `TestLeftoverWALWithABackupIsReusedNotGrown`;
   - `TestServersWithAndWithoutABackupOverlap` and `TestLeftoverWALsAreReclaimed`;
   - the kill run at 400 MB or more of distinct pages;
   - a restore drill.

## Risks

- **Two checkpointers on one WAL.** The shipper's pin and continuity checks
  already protect the backup: with its writer checkpointing itself 470 times, the
  plan review still restored every sampled point. The single decision and the
  refusal in `NewShipper` are an extra guard, so the backup doesn't rest on those
  alone.
- **The bound isn't absolute.** Large commits and reads both raise it; see The
  bound. The docs will say so.
- **A checkpoint now runs inside some saves**; see Latency.
- **The link queue is slower under heavy saving.** At 200 saves a second and
  more it ran two to three times slower than main did before main's WAL passed
  3 GiB. A slower queue only delays link suggestions; at 25 saves a second it
  was as fast or faster.
- **The wait miscounts.** A count read during a commit or a restart can be wrong
  once. It can only end a wait early or late, never change the database, and
  each wait ends within 1 s. After a transaction that spilled pages to the WAL
  and then rolled back, the count can also stay too high until the next
  restart. That costs at most one idle wait; after it the queue doesn't wait
  again until frames pass the stale count, and the frames reused meanwhile are
  within the file's size, so the WAL doesn't grow.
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
| 3 and 4. Backup, restore, adding and removing | `TestBackupAddedAndRemovedAcrossRestarts`: the sequence above, by clean stops and with a kill's files. Both streams restore equal to the live databases, the drill passes, the old spool is cleared | 20 saves a step (60 made the test 12.7 s without the race detector) | **Regression guard:** broken by a spool that is never trimmed (skipping the start-time snapshot doesn't break it: the backup loop takes one) |
| 3. | `TestServersWithAndWithoutABackupOverlap`: the test drives the shipper itself and never asks it to checkpoint, so every change to the database file is the other server's checkpoint. It counts them and requires at least one | 120 saves | **Regression guard:** broken by releasing the pin after every seal and ignoring continuity breaks together. The count fails if self-checkpointing is off |
| 5. A leftover WAL shrinks | `TestLeftoverWALsAreReclaimed`, no backup: beside another connection; and with two overlapping reads, where the WAL must stay after the first ends and be cut within two saves of the second ending. Server not started | WALs over 8 MiB, cut to 5 MiB or less | Self-checkpointing is off |
| 5. | The same, nobody else connected, with and without a backup | Cut by the time the server is open | **Regression guard:** broken by the server holding an extra connection open |
| 5, the exception | `TestLeftoverWALWithABackupIsReusedNotGrown`: a backup, and another connection open at start. The restore must match | WALs over 8 MiB, each restarted at least twice and grown by at most 1 MiB over 100 saves and 500 `server.db` writes | **Regression guard:** broken by stopping the shipper's checkpoints |
| 6. No data loss | The leftover tests and the restart test compare every row before and after, and run the integrity check | As above | A changed row in the copied files |
| 2. Bounded while the link queue runs, no backup | `TestLinkQueueWaitsForACheckpoint`: a started server's own start-time queue run over 100 unlinked records, while the test saves as fast as it can until the run ends; once with the wait and once with it removed (its threshold out of reach). A test hook lowers the threshold to 1,200 frames, above the 1,000 at which a save checkpoints. Frames in use are read after every save. It asserts what the design guarantees, not an absolute size a loaded machine could pass (plan confirmation L1) | Without the wait, at least 4 times the threshold (14,773 frames in a run); with it, most waits end with a restart and the peak is under a third of that (1,398) | The wait is removed |
| 2 and 3. Bounded while the queue runs, with a backup | `TestLinkQueueWaitsForTheShipper`: the same run with a backup, the threshold at 300 frames (the backup loop checkpoints at every save once the file passes 4 MiB). It counts checkpoints by source: the backup loop's complete checkpoints through a hook in `deliver`; the writer's setting is 0 (`TestOneCheckpointerPerDatabase`) and the queue has none. On a 100-record signet, the shipper's checkpoints sometimes land between the queue's reads even without the wait, so a comparison with the wait removed proves nothing at this size; the measured runs cover it | Most waits end with a restart; at least one restart, and no more restarts than complete shipper checkpoints | The wait is removed; or it measures the file's size, which never falls with a backup, so no wait ends with a restart |
| 2. Idle and claims | `TestLinkQueueWaitsOnlyWhileSomethingCommits`: 30 unlinked records, the WAL over a threshold of 1 frame, nothing saving. A claim's run, then a full run | The claim's run waits 0 times; the full run once | The skip after an idle wait is removed (one wait a record), or claims wait |
| 2. The counter | `TestFramesInUse`: the count equals SQLite's own frame count (a checkpoint's `log` column, with automatic checkpoints off) as the WAL grows, after a restart that leaves older frames past the end, and on a missing or empty file | 3 restarts | It counts by file size, or counts the older frames |

`TestWriteWaitAndSelfCheckpointCombine` covers the two settings in both orders,
and fails on main's setters.

`TestLinkQueueWaitsForACheckpoint` and `TestLinkQueueWaitsForTheShipper` run in
`bin/ci`'s plain step (`plainBuildOnly`): under the race detector, at a load
average over 30, the queue's start-time run didn't end within their 2 minutes
(self-review). `TestLeftoverWALWithABackupIsReusedNotGrown` waits for a complete
backup checkpoint of each database every 10 saves, as a server's saves are paced
in normal running, and starts saving once the start-time database check and
link queue run have ended, as the check's stated extra isn't what it tests. It
asserts reuse, not an absolute size: each WAL restarts at least twice and grows
by at most 1 MiB, a fixed allowance that doesn't scale with the writes (#454).
Its first form, no growth at all, failed in `bin/ci` under the race detector at a load average of 30, by 280
to 350 KB, about two saves, after 13 MB of writes. The two tests that wait for a restore to
equal the live rows wait up to a minute: each try is a full restore, which
under the race detector and load took more than the first 10 s.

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
- **The link queue:** the table in The link queue waits, again on the final
  code: backlogs of 3,000 and 9,000, at 25 saves a second and the fastest the
  test sustains, with and without a backup, main against the change, with the
  prototype's vocabulary and the plan review's small one. It passes if, with the
  start-time database check switched off, the change's frames in use never pass
  8,192 (32 MiB, four times the threshold) with either vocabulary, and with a
  backup every restart follows a shipper checkpoint. Records a second and queue time go in the PR for both builds.
- **The database check:** its table again on the final code.
- **Latency:** at least 6,000 saves on each of main and the change, in runs of
  under 10 minutes each with no other heavy check running. It passes if the
  change has no more saves over 100 ms than main. Every save over 100 ms on the
  change that ran a checkpoint is logged with that checkpoint's page count and
  time.

`bin/ci`, `bin/check-current-docs`, `bin/sdlc check` and `govulncheck` must
pass. The independent verifier should repeat the growth run, and the
add, remove and add-again sequence, on the built binary.

## Rollback

Revert the PR. Neither setting is stored in a database, so an earlier version
opens the files as before and its WAL grows again. No schema, configuration or
backup format changes.
