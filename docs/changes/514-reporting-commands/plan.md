# Plan: commands that only report leave the database files alone

## Issue

Closes [#514](https://github.com/acoz-labs/mandalore/issues/514), following the
[first](https://github.com/acoz-labs/mandalore/issues/514#issuecomment-8188048149),
[second](https://github.com/acoz-labs/mandalore/issues/514#issuecomment-8188471223) and
[third](https://github.com/acoz-labs/mandalore/issues/514#issuecomment-8188843321) set of rulings.
Merge only. This is version 4, after plan review
[round 1](https://github.com/acoz-labs/mandalore/pull/516#issuecomment-8188831926) and
[round 2](https://github.com/acoz-labs/mandalore/pull/516#issuecomment-8189335656) and the
[extra check](https://github.com/acoz-labs/mandalore/pull/516#issuecomment-8189527070).

Every command that only reports opens its databases read-only, in place, and never
creates or upgrades one. On a stopped server it first checks whether a leftover `-wal`
belongs to the file beside it. It refuses if the log doesn't belong, or if the file was
replaced. If it can't decide, it prints its result with a warning.

"Measured" means macOS, real binaries, synthetic data, on `main` (22d94472) or on a
throwaway build that opens read-only. The check ran as a throwaway Go program, with rule A
(section 4) in a script. On Linux only finding the server was tried, in a container.

### What is wrong on main

- **Three commands write the `-wal` into the database file and delete it:**
  `upkeep changes`, `server clients list`, and `call` for reading operations, with or without
  `--read-only`.
- **Two delete it beside an empty file:** `eval replay` and `backup drill` (reviewer).
- **The others leave both files alone** since #506, which refuses an empty file before SQLite
  opens it. But they can print a mix of two files: `signet export` exits 0 beside an
  unrelated file.

### 1. The commands

From the dispatch code; the reviewer's separate list agrees.

- `server status`: every `signet.db`, and `upkeep.db`. It never opens `server.db`.
- `adopt list`, `upkeep changes`: one `signet.db`.
- `call` with `memory_recall`, `memory_scopes`, `memory_prime`, `memory_compile`,
  `memory_history`, `memory_journal`, `memory_inspect`, `memory_withheld` or
  `memory_visibility_history`: one `signet.db`.
- `server clients list`, JSON and text: `server.db`.
- `signet check`, `signet export`, `eval --signet`, `eval replay`: the `signet.db` given by path.
- `migrate verify`: every `signet.db` under the folder given.
- `backup drill` (ruling 2): the live `signet.db`. It may write to `upkeep.db`.

**Not reports:** `migrate from-2x` reads an existing target before refusing a rerun. Beside an
empty target it keeps the `-wal`, as it uses the shared open (measured), so it needs no
follow-up. `backup restore` reads only the live file's size. `release`, `operations`,
`version`, `menu`, `server migrate` and the launchd commands open no database.

A test reads the help text and fails when a command isn't on the list as reporting, changing or
opening no database. `eval replay`, which the help lacks, is added to it.

### 2. How they open a database

**Choice: SQLite's `mode=ro`, in place.** Such a connection can't write the database or
checkpoint, and it takes the same locks as the server's own connections.

Five ways were compared, with 6 rows only in the `-wal`:

- **`mode=ro` (chosen).** Shows all 6; both files unchanged. It creates a missing `-shm`, and an
  empty `-wal` where there is none. No extra space: 30 ms on a 2.1 GB database with a 68 MB `-wal`.
- **`mode=ro` with `readonly_shm`.** The same, and leaves the `-shm` alone, but fails when there is
  no `-shm`.
- **`immutable`.** Creates nothing, but misses all 6 without an error. Used only to read the file alone.
- **A private copy of both files.** Shows all 6. Took 2.5 s and 2.1 GB; fails on a full disk. A
  killed command leaves a second copy of the signet behind, and beside a running server the
  copy can be torn.
- **A cloned copy (APFS).** 0.2 s, but not every filesystem can, and it leaves the same copy behind.

In the harder cases, `mode=ro` does this:

- **Empty file:** SQLite would delete the `-wal`, so the file is refused before SQLite opens it.
- **Unwritable folder:** works with a `-shm` there, and fails without one or without a `-wal`.
- **Full disk:** works with a `-shm` there, and failed without one.
- The last two get a message saying why (text F below). Neither changes a file.

**No temporary copies are added.** `eval replay` keeps the one it has always made, in
`/tmp/mandalore-replay-*` (mode 0700, removed at the end and on an interrupt). It no longer reads
the whole database into memory. After a SIGKILL its folder stays, as today; `docs/privacy.md`
will say so and how to find it.

**One instant stays open.** If someone puts an empty file at the path between the check and
SQLite's open, SQLite deletes the `-wal`. Swapping one in at a random moment of `adopt list` did
that in 24 of 300 runs. It's the same instant #506 leaves open for a start. The requester accepted
it: no private copy, and a reporting command never writes a `-wal`. `docs/server.md` will say so.

### 3. Beside a running server or another command

**The gap in version 1.** It skipped the check when any process held SQLite's lock on the `-shm`. A
reporting command holds that lock too. With one read-only connection held open beside another file's
`-wal`, the check was skipped, and `adopt list` printed a mixed result without a warning.

**The fix: look for a server among the lock's holders.** A plain lock query names one holder, the oldest, so a
command that started first would hide a server. The command therefore asks about every holder:

- **macOS:** the query that takes a process ID (`F_GETLKPID`), for each running process, but only when the plain
  query names someone other than a server.
- **Linux:** `/proc/locks`, which lists them all. The kernel can skip a line while locks change, so "no server" is
  believed only after 5 looks.

A holder is a server when its first argument is `serve`, read from the kernel on macOS and from `/proc` on Linux.
With a server there is no check and no warning, and results are as today. With any other holder, or one whose
arguments can't be read, the check runs. It also runs if either system call fails or `/proc/locks` can't be read:
"no server" is never assumed from an error. This needs only the database's path, so path-only commands work the same way.

- **Measured** with 1 to 6 commands opened before the server and 2 after it, while the server was idle, saving and
  checkpointing, restarted and killed: right in all 6,976 looks on macOS and all 11,622 on Linux. Every save was kept.
- **With a single look on Linux** it missed the server in 12 of 16,713.
- **Cost:** under 0.2 ms when the server is the oldest holder, about 1 ms behind others on macOS, and up to 25 ms on
  Linux when there is a holder and no server.
- **Beside a held connection** and another file's `-wal`, the check ran and said "doesn't belong".

If the file still changes after 3 tries of the check, the result counts as undecided (text J). Beside a server whose
arguments can't be read and that is saving, that can happen often: 149 of 580 checks kept changing through 4 tries.

**Results as today.** 2,233 commands in a loop beside 33 clean stops and 10 kills: none failed, 532 of 532
saves were kept, and the slowest took 0.23 s. All nine `call` operations gave the same JSON as on `main`: beside
a server, beside a leftover `-wal` and after a clean stop.

**A server that starts or stops during a read:** SQLite gives the command one consistent view. That start
keeps no #506 copy of the `-wal`, as today when any program has the database open. An open that fails is tried
again for up to a second before text F, since a starting or stopping server can cause it (6 of 5,479,
reviewer).

**Limits:** a server in a virtual machine, such as Docker on macOS, doesn't show. A server whose arguments
can't be read, such as another user's or one in a container, gets the check and perhaps a needless warning. Any
other program run as `NAME serve` that has the database open counts as a server.

### 4. Whose `-wal` is it?

Checked when no server is known to run and the `-wal` holds more than its header.

**The check.** Read the file alone, then the file with its `-wal`, in that order. Run SQLite's integrity and
foreign-key checks on both. For a `signet.db`, the pair must also have the same signet ID and every write the
file alone has. The reviewer got 17 false "doesn't belong" in 2,723 with the order swapped, and none in 2,756
this way.

**Rule A**, for a `signet.db`: every write in the pair still has at least one row it made. It leaves out:

- writes made by adoption, whose rows later syncs replace or delete;
- writes made by the system: the sweep of unused blobs, a device added, a schema step;
- writes that have no row in the file alone either. A signet upgraded from an older version has many: the upgrade to
  schema 13 dropped the canvas tables. With the 3.8.0 fixture, upgraded by the real server and killed after 5 saves, 19
  such writes came from agents and the command line, and the pair passed. A real, long-lived signet had no row-less
  writes of any other origin; that copy had no `-wal`, so it shows nothing about a log;
- everything, when the file alone has another schema than the pair, since a schema step drops tables.

It also requires that **each record has exactly one first version**, as `main`'s own validation does. A correction
that lost its link to the version it corrects looks like a second first version. A record that breaks this in the file
alone as well doesn't count against the log. The query took 0.1 to 0.3 s on 40,000 records.

**The record** is #506's: the file numbers of the database and its `-wal`. The server configuration locates it.
Path-only commands do without it: `--config` has no default, so there is nothing to look up.

For a `signet.db`, the first line that fits decides:

| What is found | Outcome |
| --- | --- |
| The pair fails and the file alone passes, or the signet ID, a write or a write's rows are missing | Doesn't belong: refuse, text D |
| The record says the database file was replaced, and the contents fit | Refuse, text I |
| The record says it was replaced, and both fail their checks | Refuse, text D |
| Both fail their checks | Undecided, text C |
| The end of the `-wal` can't be read | Undecided, text B |
| All pass, and the record says the log is its own | Belongs: no warning |
| All pass, and there is no record, or it can't tell | Undecided, text A |

For `server.db` and `upkeep.db`, passing the check proves nothing, as unrelated files pass too (reviewer). There
the record decides: its own, no warning; replaced, text I, or D if the pair fails and the file alone passes; no
record, text A. Texts B and C apply as above.

`migrate from-2x` needs no exception. For an empty 2.x signet it makes one write without a row, but it closes the file
before a server opens it. After a real migration of one, 5 saves and a kill, that write had no row in the file alone
either, and the pair passed. So did a migrated signet with 42 migrated writes, which all had their rows.

**What each write leaves**, from the code:

- **Save, correction or bookmark import:** a revision, with its evidence. A new record, links and citations are
  extra rows.
- **Withdraw, restore, move, journal entry, bounty name:** one row of that kind.
- **Link, or withdrawing a link or a job's links:** a link or an event for each. Withdrawing a job's links when
  none is left makes no write.
- **Attachment or chain code:** a version or a capture, also when the content was there already. Hiding one
  makes an event.
- **Upkeep job, or a decision on a proposal:** the rows of what it applied, a label, a probe question, or the
  proposal it decided.
- **A repeated request ID, a refused call or a lapse** makes no write.

This was also logged for every write while the test suites of six packages ran: about 35,000 writes. Outside
adoption and system, only 8 had no row, and all 8 were inserted directly by tests. The `internal/server` run
stopped at its time limit, so it is incomplete.

**How good it is.** With the reviewer's recipe (a copy, one change, a stop, more changes, a kill), 473 rounds, most of
them with a correction as the first change:

- 473 of 473 own logs passed.
- 388 older copies were refused by the check alone.
- 78 more passed the check with something missing. For 73, a write had no row left. The other 5 had each lost only a
  correction's link to the version it corrects.
- 7 passed and equalled the true state.

The "one first version" query flagged both of the lost links it was tried on. For the reviewer it caught 33 of 33, with no
false alarm on 693 own logs, on three upgraded 3.x signets and on one migrated from 2.x.

**What stays unseen**, for `docs/server.md`:

- A copy put back with `cp` onto the old file keeps its number, so the record calls it the old file. If it lacks
  only adopted items or system work, or only some rows of a write, it passes without a warning. One such case is a
  correction that merges several versions and lost only one of its links.
- For `server.db` and `upkeep.db`, `cp` onto the file always looks like the old file.
- The safe way to restore a backup is to move the old `-wal` and `-shm` aside first.

**A broken end** is a cut or unreadable last part that carries the log's own mark. It showed in 191 of 208 logs
cut at a random byte, and in 96 of 104 with one byte changed. A cut exactly between two saves can't be seen. A kill
in mid-save left one in 3 of 110 logs, and in 7 of 108 for the reviewer, with no acknowledged save missing.

**Cost of the check:** 1.9 to 3.8 s on 40,000 records (156 MB), 0.3 s on 4,000. The reviewer measured 0.03 s for
rule A on 120,000 writes.

### 5. What the person sees

**Refuse when the `-wal` doesn't belong or the file was replaced,** in every reporting command. Reading the
file alone instead would report something the next start won't serve, since the start writes that log into the
file. And an empty file can't be read alone at all. `server status` checks every database first, then
refuses as a whole: it names each one that doesn't belong or was replaced, and adds any warnings.
`migrate verify` puts the refusal in that signet's `error`.

**Where a warning goes:** to stderr as `warning: TEXT`, and into the JSON as a top-level `warnings`
list of strings beside `result`. It can't go inside `result`, which is a plain list for some
commands. The field is absent without a warning. `server clients list --format text` uses stderr
only. Exit 0.

NAME is `signet SLUG's signet.db`, `server.db` or `upkeep.db`; for a path, the file's own name.
Refusals keep each command's present error code and exit 1 (`eval` keeps 2).

- **A. Undecided:** "Can't tell whether the write-ahead log beside NAME belongs to it. This result includes
  what the log holds. If NAME was replaced or restored since the server last ran, don't rely on this result, and
  don't start the server or move the log. A service manager can start it by itself: stop the service first, as step 1 of
  "Before a start: whose write-ahead log is it" in docs/server.md shows.
  Otherwise there is nothing to do."
- **B. Broken end:** "The end of the write-ahead log beside NAME can't be read. A crash in the middle of a save can
  leave it so with nothing lost, and so can damage. This result includes the saves before that point; any later
  ones would be missing. Before you start the server, copy NAME and its -wal somewhere safe. A service manager can start
  it by itself: stop the service first, as step 1 of "Before a start: whose write-ahead log is it" in docs/server.md shows."
- **C. Both fail:** "NAME fails its checks with and without the write-ahead log beside it, so NAME itself is damaged, and
  they can't show whether the log is its own. This result includes what the log holds. The log may hold saves that are
  nowhere else: leave it where it is, and don't start the server yet. A service manager can start it by itself: stop the
  service first, as step 1 of "Before a start: whose write-ahead log is it" in docs/server.md shows."
- **D. Doesn't belong:** "The write-ahead log beside NAME isn't its own, or one of them is damaged, so nothing was
  reported. Neither file was changed. If NAME was never replaced or restored, the log is its own and may hold saves that
  are nowhere else: don't move it. If it was, a start would write another file's log into NAME. Don't
  start the server yet. A service manager can start it by itself: stop the service first, as step 1 of "Before a start: whose write-ahead log is it" in docs/server.md shows."
- **I. Replaced, contents fit:** "NAME was replaced since the server last ran, and what is in it fits the
  write-ahead log beside it. It may be a copy of the same file, so the log may hold saves that are nowhere else.
  Nothing was reported or changed. Leave the log where it is and don't start the server yet. A service
  manager can start it by itself: stop the service first, as step 1 of "Before a start: whose write-ahead log is it" in
  docs/server.md shows, then follow the steps there." For
  `server.db` and `upkeep.db`, "and what is in it fits" becomes "and nothing shows whether it goes with".
- **J. Kept changing:** "NAME kept changing while this command checked its write-ahead log, so it can't tell
  whether the log belongs to it. This result includes what the log holds. Run the command again."
- **K. An export that fails its full check:** "The signet fails its full check, so no archive was written: import may refuse
  one. Run mandalore signet check on NAME to see what is wrong. The write-ahead log beside NAME may hold
  saves that are nowhere else: leave it where it is. See "Before a start: whose write-ahead log is it" in docs/server.md."
- **E. Older schema:** "NAME has schema N and this version reads M. This command only reports, so it
  changed nothing. Start the server on this version: it upgrades NAME and keeps a copy first." With an
  undecided `-wal`, the last sentence is replaced by "Don't start the server yet:" and text A, B or C
  without its sentence about the result.
- **F. Can't be read, after the retries:** "NAME can't be read: SQLite needs to create a file beside it and couldn't.
  Nothing was changed. Check that the folder is writable and the disk isn't full, or run this on a copy
  of NAME and its -wal in another folder."
- **G. No `server.db`:** "server.db doesn't exist, so there are no clients to list. Nothing was created.
  If this server has run before, check state_dir; otherwise its first start creates the file."
- **H. Stale search index:** "The search index of NAME is out of date, so this result may lack records.
  Start the server, which rebuilds it." With an undecided `-wal`, the last sentence becomes "Don't start the
  server until the warning about its write-ahead log is settled."

**Older schemas.** `signet check`, `signet export`, `eval --signet`, `eval replay`, `migrate verify`, `server
status`, `adopt list` and `call` already refuse schema 12 on `main` (measured), so text E takes nothing away.
Only `upkeep changes` upgraded it.

**The docs section those texts name** is for the time before any start. It asks what happened to the file first, because
no command can tell a damaged log from another file's:

1. **Keep everything.** Stop the service as step 1 of the page's section on a refused start says, with two additions there:
   - For systemd: `sudo systemctl stop NAME`, or `systemctl --user stop NAME`. Until you have finished, don't restart the
     machine or log out: launchd and an enabled unit then start the server again.
   - Check that no server runs: `pgrep -fl ' serve( |$)'` lists none, and `sudo lsof` on the database, its `-wal` and its
     `-shm` lists nothing.

   Then copy the database and its `-wal` to a new folder. If a server has started since the file was replaced, it has
   used the log already: follow "A database replaced beside its old write-ahead log" instead. If you don't know, look for
   the copies a start keeps beside the database, with the start's time (UTC) in the name. A `replaced-wal` copy means a
   start found the file replaced: follow that section. So does an `unsure-wal` copy from a start that may have come after
   the replacement. A `crash-wal` copy means that start took the file for the server's own, which it also does after a `cp`
   onto the old file. The server's log shows every start that served, as "serving N signet(s)".
2. **Has the database file been replaced or restored since the server last ran?**
   - **No,** or only by a copy of the same file made after the server stopped: the log is its own, also when a command says
     it isn't. Start with the `-wal` in place. Only if a command says that the end of the log can't be read, do step 3 first.
   - **Yes, and you have the replaced file:** put it back with this `-wal`, and start.
   - **Yes, and it's gone, or you want the new file:** the log isn't for the file that is there. For the new file, move the
     `-wal` and `-shm` aside, and start. Otherwise do step 3, without the pair.
   - **You can't tell:** do step 3.
3. **Choose, for a `signet.db`.** Make a folder for each: the file alone, the file with its `-wal` (the pair), and the
   newest backup, restored with `mandalore backup restore`. If that refuses the backup because it fails its checks, add
   `--at` with an earlier time. Run the page's compare command, with its `-readonly`, in each folder.
   - Use the one with the most saves that passes the integrity check; if two show the same, the restored one. A pair that
     fails it can show every save and still be a mix of two files. If none passes, use the pair:
     the start may then serve such a mix, so keep every other file. Where step 2 left the pair out, only the
     file alone is left, as `backup restore` refuses a backup that fails its checks. Use it: it is damaged, but without the
     log it isn't a mix.
   - **Before you start:** if your choice failed the check, or one that failed it showed more saves, the start may serve
     fewer saves than you had, and the other files may hold the rest. Keep them all. If those saves matter, stop here and
     get help first.
   - Never choose another signet's file, alone or in the pair: the start refuses it. If nothing else is left and there is no
     backup, stop here and get help.
   - **The pair:** start with the `-wal` in place. **The file alone:** move the `-wal` and `-shm` aside, and start. **The
     restored file:** move all three aside, put it at the path, and start.
4. **`server.db`:** step 2 holds. For step 3 nothing can be compared, so restore the newest backup (`--stream server`).
   Without one, use the file alone if it is an older copy of this server's, never another server's. Before the start, check
   who has access, as the page's step 5 says: a revoked client can be back, and so can a passkey, which no list shows.
5. **`upkeep.db`:** the server's own bookkeeping. Move it aside with its `-wal` and `-shm`, and start. It also holds the
   record of each signet's last write, so that start can't tell whether a `signet.db` is an older copy. If one was replaced
   too, settle that first.

**Followed literally** on macOS, with real starts and real backups. Each signet got 15 writes, 5 of them only in the log. A
new save worked after every start.

| `signet.db` | Replaced? | What the steps led to | Writes served |
| --- | --- | --- | --- |
| Own file or an identical copy | No | Log in place | 15 |
| Damaged before the crash: broken reference, broken index, lost link | No | Log in place | 15 each |
| Damaged while the server ran: broken reference, lost link | No | Log in place | 15 each |
| End of the log cut or changed | No | Backup; or the pair if the backup is behind or there is none | 15; 14 |
| Older copy, another signet's file, or older copy of a damaged file | Yes, replaced file kept | Put back with the log | 15 each |
| Older copy, or another signet's file | Yes, it's gone | Backup | 15 |
| Older copy, backup 5 writes behind | Yes, it's gone | Backup | 10 |
| Older copy with 4 writes, no backup | Yes, it's gone | File alone | 4 |
| Older copy of a damaged file, newest backup refused | Yes, it's gone, or can't tell | Backup from before the damage | 4 |
| Older copy with 4 writes and a broken index; no backup, or only refused ones | Yes, it's gone | File alone, which fails the check | 4 |
| Own file, healthy, with a broken reference or a lost link | Can't tell | The pair or the backup | 15 each |
| Own file, broken index, newest backup refused | Can't tell | Backup from before the damage | 4 |
| Own file, broken index; no backup, or only refused ones | Can't tell | The pair | 15 |
| Older copy with a broken index; no backup, or only refused ones | Can't tell | The pair, a mix | 15, by the count |
| Older copy with 4 writes, no backup | Can't tell | File alone | 4 |
| Another signet's file, no backup | Yes, it's gone, or can't tell | Stop and get help; the start refused the pair | None |
| Older copy, or another signet's file | Can't tell | Backup | 15 |
| Older copy, backup 5 writes behind | Can't tell | Backup | 10 |

For a file's own log, the broken index is the one case where the rule serves less than the pair would. A mix looks the
same: of 100 older copies beside another file's log, none passed the integrity check, and 14 showed every save. So the count
of a mix doesn't show that every save is whole.

For `server.db`, with a client revoked only in the log: it stayed revoked after an identical copy, and after the replaced
file was put back. An older copy alone listed it again, and revoking it worked. A backup that had the revocation listed the
right clients, also when another server's file was at the path. With `upkeep.db` moved aside, the start served 15.

The compare command left every copy's bytes as they were; without `-readonly` it changes them. `launchctl bootout` kept a
throwaway job with the installed agent's settings stopped, where a kill alone had it running again within 9 s. The systemd
commands come from its documentation and weren't run. `lsof` misses a server whose files were all moved, so both checks
are needed.

### 6. `signet export`

- **Doesn't belong, or replaced:** text D or I, exit 1, no archive.
- **Undecided, and the pair passes its checks:** archive, warning, exit 0. The warning also goes into
  `manifest.json` as an extra `warnings` key. 4.0.0, 4.0.1, 4.0.2, 4.1.0 and `main` import such an
  archive (measured). 3.x refuses any archive from this schema, with or without the key.
- **A `-wal` with content was read on a stopped server, and the full check fails:** text K, exit 1, no archive. That is
  `signet check`'s whole validation, which export already runs today: only its exit code and the archive change. It
  takes about
  5 s on 40,000 records. Without this, `main` exports a correction that lost its link with exit 0, and import refuses the
  archive (measured).
- **No `-wal`, or a server running:** as today, also for a damaged signet. That keeps
  [#301](https://github.com/acoz-labs/mandalore/issues/301)'s way out: once the log is settled and the server has run and
  stopped, the damaged signet exports as before.
- **Killed in mid-command:** today that leaves a partial archive under the final name (33 of 40,
  reviewer). It will be written as `.NAME.partial-*` and moved to its name when complete, with a rename that fails if that
  name exists by then.

### 7. The search index and `.local`

Today `call` and `upkeep changes` rebuild a stale index inside the database file. A read-only open
can't. With 5 records missing from the index, only `memory_compile` of the nine operations answered
differently.

- `memory_compile` compares the index with the records and gives warning H. So do `eval --signet` and
  `eval replay`, whose figures would silently be too low.
- The other operations and `upkeep changes` don't use the index and ignore it.
- **Cost:** under a second on 3,882 records, which every `call` pays today.
- **Limit:** damage inside SQLite's own search table isn't found, as that check needs to write. The
  server's start still finds it.
- No reporting command creates `.local` any more.

### 8. `backup drill`

It checks the live `signet.db` first, before it writes anything. A `-wal` that doesn't belong, or a replaced
file, refuses the drill, with nothing recorded. An undecided one warns. An older `upkeep.db` is refused instead of
upgraded. A leftover `upkeep.db-wal` can still be written into `upkeep.db`; ruling 2 accepts that, and the
docs say so. The server's own drill doesn't change.

## Files that change

- **The read-only open, the lock query and the check:** `internal/sqlstore` (a new file, and
  `OpenReadOnly`), with the signet's part in `internal/signetdb`.
- **The commands:** `internal/server` (`admin.go`, `adopt.go`, `droid.go`, `oauth_admin.go`,
  `cli_signet.go`), `internal/memory` (a read-only service that creates no folder),
  `internal/migrate2x`, `internal/backup/drill.go` and `cmd/mandalore`.
- **The JSON field and the archive:** `internal/api`, `internal/portable`.
- **`docs/server.md`:** the commands, the warnings, that an empty `-wal` and a `-shm` may appear or
  change (criterion 5), the limits above, and the new section "Before a start: whose write-ahead log is it". It says that
  `server status` never opens `server.db`, so a clean status says nothing about that file's log; `server clients list` is
  the command that checks it. The
  advice to copy every file first
  stays, for a new reason: these commands no longer change anything, but the next start does.
- **`docs/interface.md`, `docs/signet-export-format.md`, `docs/privacy.md`** (the replay folder and a
  partial archive, with a command that finds them) and **`docs/repository.md`**.
- **`docs/releases/unreleased.md`:**

  > **Commands that only report no longer change a database.** `upkeep changes` used to upgrade a signet
  > with an older schema, one way, and to write a leftover `-wal` into the file. Now it refuses an older
  > signet and tells you to start the server, which upgrades it. `server clients list` no longer creates or
  > upgrades `server.db`. If a script relied on either command to upgrade a database, start the server
  > instead. After a crash, these commands may warn that they can't tell whose `-wal` they read, and commands
  > given only a file's path always do. They refuse when the `-wal` belongs to another file, or the database
  > file was replaced. `signet export` also writes no archive when it read such a `-wal` and the signet fails
  > `signet check`; it used to write one that import refuses.

## Order of work

1. The tests that compare bytes, failing on today's code.
2. The read-only open, for every command on the list. Refuse instead of creating or upgrading.
3. Telling a server from a command, the check, rule A and the record, then the warnings and refusals.
4. `signet export`, `backup drill`, `eval replay` and the stale index.
5. Docs and the release note, then a self-review with the risky-change security pass.

## Risks

- **A command refuses beside a healthy crash.** None of 473 did, nor of the reviewer's 693. The files are
  untouched, and the message says how to go on.
- **A new kind of write makes no row,** and rule A then refuses a healthy log. A test runs rule A after every
  kind of write, so a new kind must be added to it.
- **A wrong pair is called right without a warning.** Only after a `cp` onto the old file, as section 4 says.
- **Scripts that relied on an upgrade** by `upkeep changes` now fail. The release note says so.
- **Dropped locks (#450).** The lock query opens and closes the `-shm`, which would drop the locks of a process
  that has the database open. Only commands run it, before they open that database. The server never
  does, and a test guards that.
- **Slower commands after a crash:** two integrity checks for each database with a leftover `-wal`.

## Proof

All on a built binary, with the server stopped by SIGKILL and rows shown to be only in the `-wal`.

- **Bytes:** every command, for every database it opens, beside its own file, an unrelated one, an older
  copy and an empty one, with and without a `-shm`. The database file and the `-wal` are the same bytes
  after each run.
- **Every line of the table in section 4,** for every command that can reach it: no warning, the right warning on
  stderr and in the JSON, or the right refusal. The review's 6 wrong passes are among the cases, made as it
  describes: each refuses or warns.
- **Rule A:** no refusal after any kind of write the server makes, repeated requests and calls that change nothing
  included; nor for signets upgraded from an older schema or migrated from 2.x.
- **Two commands at once:** one command is held open beside another file's `-wal`, and each other command runs beside
  it, path-only ones included. None is silent. Then a server starts behind the held command: no command warns while it
  is idle,
  saving or checkpointing, on macOS and on Linux.
- **A holder that can't be read:** the check runs. Without a second account, the test uses a stand-in for the call that
  reads a process's arguments, and the evidence will say so. The same for a failing lock query and an unreadable
  `/proc/locks`.
- **An upgraded signet:** an older synthetic signet with canvas rows is upgraded by a real start, so it is on schema 13 with
  many row-less writes, by `mcp` and by `page`. Beside its own log it passes.
- **An empty 2.x signet,** really migrated, saved to and killed: it passes.
- **An upkeep job's correction that lost its link,** after a `cp` in place: `upkeep changes` refuses.
- **Rows:** the result has the rows that are only in the `-wal`. For `signet export`, the archive is
  imported and its rows counted.
- **A running server:** every command works without a warning, during saves, a start and a stop; and every
  `call` operation, `memory_prime` included, answers as before.
- **Ruling 1:** an older schema and a missing `server.db` are refused, with no new file except an empty
  `-wal` or a `-shm`.
- **Export:** each case in section 6, a lost link with exit 1 and no archive, a kill in mid-command, a file that
  appears under the final name during the
  export, and an import on 4.0.0 and 4.1.0.
- **The rest:** a stale index, no `.local` created, an unwritable folder, a full disk, an open that fails once, and a
  file swapped between the check and the read.
- **The new docs section,** followed literally with the built commands and rows counted: every line of the table in section 5,
  damage made while the server runs and text B among them. For `server.db`, with a client revoked only in the log: an
  identical copy; an older copy with the replaced file kept, and with it gone, with and without a backup; and another
  server's file. And `upkeep.db`. The compare command leaves the copy's bytes as they were, and step 1's stop is checked
  with a throwaway launchd job.

**Breaks to plant, each of which must fail a test:** open one command for writing; drop the empty-file
refusal; skip the check; read the pair before the file alone; drop the write IDs, the integrity check, the
foreign keys, rule A or its "one first version" part; drop each of rule A's exceptions, "no row in the file alone
either" among them; read an unknown record as "own"; ignore a record that says
"replaced"; ignore the broken end; count any lock holder as a server; ask only for the oldest holder; look once on
Linux; take an error for "no server"; don't retry an open; drop the warning from stderr, from the JSON or from the
manifest;
run the check beside a running server; upgrade an older schema; create `server.db`; write the archive
under its final name; let its rename replace a file; export after a failed full check; leave a command off the list.

The tests go in `cmd/mandalore` and `internal/sqlstore`, so `internal/server`'s race steps don't grow.

## Rollback

Revert the merge. No schema or stored data changes, and archives with the extra key still import on
4.0.0 and later.
