# Plan: commands that only report leave the database files alone

## Issue

Closes [#514](https://github.com/acoz-labs/mandalore/issues/514), following the
[three rulings](https://github.com/acoz-labs/mandalore/issues/514#issuecomment-8188048149)
of 2026-12-29. Merge only.

Every command that only reports opens its databases read-only, in place, and never
creates or upgrades one. On a stopped server it first checks whether a leftover `-wal`
belongs to the file beside it. If the check shows it doesn't, the command refuses. If the
check can't decide, the command prints its result with a warning.

"Measured" means macOS, real binaries, synthetic data, on `main` (22d94472) or on a
throwaway build that opens read-only. The check itself was tried in a script, not yet in
Go. Nothing ran on Linux.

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
that in 24 of 300 runs. It's the same instant #506 leaves open for a start. Only a private copy
closes it, at the cost above.

### 3. Beside a running server

A command asks whether any process holds SQLite's lock on the `-shm`. It only queries the lock,
so it can't disturb a server. If one does, there is no check and no warning: results are as today.

- **Measured:** 2,233 commands in a loop beside 33 clean stops and 10 kills, with saves going on.
  No command failed, 532 of 532 saves were kept, and the slowest took 0.23 s.
- **Eight of the nine `call` operations gave the same JSON** as on `main`: beside a server,
  beside a leftover `-wal` and after a clean stop. `memory_prime` was only compared on an error,
  so a test covers its real answer.
- **A server that starts during a read** waits for nothing: SQLite gives the command one
  consistent view. That start keeps no #506 copy of the `-wal`, as today when any program has the
  database open. A server that stops then may leave its `-wal` for the next start, saves included.
- **If a file changes identity between the check and the read,** the command runs the check
  again, three times at most, and then refuses.
- **Limits:** another program holding the database open looks like a running server. A server in
  a virtual machine, such as Docker on macOS, doesn't show at all.

### 4. Whose `-wal` is it?

Only checked when the server is stopped and the `-wal` holds more than its header.

The command reads the file alone, then the file with its `-wal`, and checks both: SQLite's
integrity check and its foreign keys. For a `signet.db` it also checks that the pair has the
same signet ID and still has every write the file alone has.

- **The pair fails and the file alone passes:** the `-wal` doesn't belong.
- **Both fail:** undecided.
- **The pair passes, for a `signet.db`:** it belongs.
- **The pair passes, for `server.db` or `upkeep.db`:** this proves nothing, as unrelated files pass
  too (reviewer). #506's record of file numbers decides. Both files as recorded: it belongs. Another
  database file beside the recorded `-wal`: it doesn't. Anything else: undecided.
- **The end of the `-wal` is broken:** undecided, whatever else passes.

**How good the signet check is.** 676 pairs, made by real servers, saves and kills:

- 104 of 104 of a file's own `-wal` passed.
- 104 of 104 unrelated files were refused.
- 354 of 364 older copies and 71 of 104 newer files were refused. The other 43 passed, and each
  showed exactly the true state, table by table: there the pair is complete.
- In earlier runs without the foreign-key check, 2 older copies passed wrongly. The one I looked into
  lacked a device row.

So a pass needs no record, and commands that take only a path decide as well as the others. These
were small signets, so this is strong evidence, not proof.

**What the record can't see.** For `server.db` and `upkeep.db`, a file written over in place (`cp`
onto it) keeps its number and counts as the old one. This can't be closed; the docs say so. For a
`signet.db` the check above doesn't use the record.

**A broken end** means a cut or unreadable last part that carries the log's own mark. Cutting a
log at a random byte showed in 191 of 208 cases, and changing one byte in 96 of 104. A cut exactly
between two saves can't be seen. A kill in mid-save left such an end in 3 of 110 logs, so that
warning can be needless.

**Cost:** on 3,882 records (64 MB) the integrity check took 0.2 s, and it runs twice.

### 5. What the person sees

**Refuse when the `-wal` doesn't belong,** in every reporting command. Reading the file alone
instead would report something the next start won't serve, since the start writes that log into the
file. An empty file can't be read alone at all. And moving the `-wal` aside already gives exactly
that result, without a new flag. `server status` refuses as a whole and names each such
database; `migrate verify` puts the refusal in that signet's `error`.

**Where a warning goes:** to stderr as `warning: TEXT`, and into the JSON as a top-level `warnings`
list of strings beside `result`. It can't go inside `result`, which is a plain list for some
commands. The field is absent without a warning. `server clients list --format text` uses stderr
only. Exit 0.

NAME is `signet SLUG's signet.db`, `server.db` or `upkeep.db`; for a path, the file's own name.
Refusals keep each command's present error code and exit 1 (`eval` keeps 2).

- **A. Undecided, no record:** "Can't tell whether the write-ahead log beside NAME belongs to it. This
  result includes what the log holds. If NAME was replaced or restored since the server last ran,
  don't rely on this result and don't start the server: follow "A database replaced beside its old
  write-ahead log" in docs/server.md. Otherwise there is nothing to do."
- **B. Undecided, broken end:** "The end of the write-ahead log beside NAME can't be read. A crash can
  leave it so, and so can damage. This result includes the saves before that point; any later ones are
  missing. Before you start the server, copy NAME and its -wal somewhere safe."
- **C. Undecided, both fail:** "NAME fails its checks with and without the write-ahead log beside it, so
  nothing shows whether the log is its own. This result includes what the log holds. Don't start the
  server. Copy both files somewhere safe, then see docs/server.md."
- **D. Doesn't belong:** "The write-ahead log beside NAME isn't its own, or is damaged, so nothing was
  reported. Neither file was changed. Don't start the server: it would write that log into NAME. Copy
  both files somewhere safe, then follow "A database replaced beside its old write-ahead log" in
  docs/server.md. To report on NAME alone, move its -wal and -shm aside first."
- **E. Older schema:** "NAME has schema N and this version reads M. This command only reports, so it
  changed nothing. Start the server on this version: it upgrades NAME and keeps a copy first." With an
  undecided `-wal`, the last sentence is replaced by "Don't start the server yet:" and text A, B or C
  without its sentence about the result.
- **F. Can't be read:** "NAME can't be read: SQLite needs to create a file beside it and couldn't.
  Nothing was changed. Check that the folder is writable and the disk isn't full, or run this on a copy
  of NAME and its -wal in another folder."
- **G. No `server.db`:** "server.db doesn't exist, so there are no clients to list. Nothing was created.
  If this server has run before, check state_dir; otherwise its first start creates the file."
- **H. Stale search index:** "The search index of NAME is out of date, so this result may lack records.
  Start the server, which rebuilds it." With an undecided `-wal`, the last sentence becomes "Don't start the
  server until the warning about its write-ahead log is settled."

### 6. `signet export`

- **Doesn't belong:** text D, exit 1, no archive.
- **Undecided, and the pair passes its checks:** archive, warning, exit 0. The warning also goes into
  `manifest.json` as an extra `warnings` key. 4.0.0, 4.0.1, 4.0.2, 4.1.0 and `main` import such an
  archive (measured). 3.x refuses any archive from this schema, with or without the key.
- **Undecided, and the pair fails its checks:** exit 1, no archive, since import would refuse it. Text C,
  with "No archive was written." for the sentence about the result, then: "To export NAME alone, move its
  -wal and -shm aside first." That keeps
  [#301](https://github.com/acoz-labs/mandalore/issues/301)'s way out of a damaged signet.
- **No `-wal`, or a server running:** as today, also for a damaged signet.
- **Killed in mid-command:** today that leaves a partial archive under the final name (33 of 40,
  reviewer). It will be written as `.NAME.partial-*` and renamed when complete, never over a file.

### 7. The search index and `.local`

Today `call` and `upkeep changes` rebuild a stale index inside the database file. A read-only open
can't. With 5 records missing from the index, only `memory_compile` answered differently, of the eight
operations compared (all but `memory_prime`).

- `memory_compile` compares the index with the records and gives warning H. So do `eval --signet` and
  `eval replay`, whose figures would silently be too low.
- The other operations and `upkeep changes` don't use the index and ignore it. The test with a stale
  index covers `memory_prime` too.
- **Cost:** under a second on 3,882 records, which every `call` pays today.
- **Limit:** damage inside SQLite's own search table isn't found, as that check needs to write. The
  server's start still finds it.
- No reporting command creates `.local` any more.

### 8. `backup drill`

It checks the live `signet.db` first, before it writes anything. A `-wal` that doesn't belong refuses the
drill, with nothing recorded. An undecided one warns. An older `upkeep.db` is refused instead of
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
  change (criterion 5), the limits above, and the recovery steps. The advice to copy every file first
  stays, for a new reason: these commands no longer change anything, but the next start does.
- **`docs/interface.md`, `docs/signet-export-format.md`, `docs/privacy.md`** (the replay folder and a
  partial archive, with a command that finds them) and **`docs/repository.md`**.
- **`docs/releases/unreleased.md`:**

  > **Commands that only report no longer change a database.** `upkeep changes` used to upgrade a signet
  > with an older schema, one way, and to write a leftover `-wal` into the file. Now it refuses an older
  > signet and tells you to start the server, which upgrades it. `server clients list` no longer creates or
  > upgrades `server.db`. If a script relied on either command to upgrade a database, start the server
  > instead. After a crash, these commands may warn that they can't tell whose `-wal` they read, and they
  > refuse when it belongs to another file.

## Order of work

1. The tests that compare bytes, failing on today's code.
2. The read-only open, for every command on the list. Refuse instead of creating or upgrading.
3. The lock query and the check, then the warnings and refusals.
4. `signet export`, `backup drill`, `eval replay` and the stale index.
5. Docs and the release note, then a self-review with the risky-change security pass.

## Risks

- **A command refuses beside a healthy crash.** 0 of 104 did. The files are untouched, and the message
  says how to go on.
- **A wrong pair is called right.** 0 of 572 for a signet. For `server.db` and `upkeep.db` it can happen
  after a `cp` in place, as said above.
- **Scripts that relied on an upgrade** by `upkeep changes` now fail. The release note says so.
- **Dropped locks (#450).** The query opens and closes the `-shm`, which would drop the locks of a process
  that has the database open. Only commands run it, before they open that database. The server never
  does, and a test guards that.
- **Slower commands after a crash:** two integrity checks for each database with a leftover `-wal`.

## Proof

All on a built binary, with the server stopped by SIGKILL and rows shown to be only in the `-wal`.

- **Bytes:** every command, for every database it opens, beside its own file, an unrelated one, an older
  copy and an empty one, with and without a `-shm`. The database file and the `-wal` are the same bytes
  after each run.
- **Belonging, foreign, undecided:** every command prints its rows without a warning, refuses with
  text D, or prints with the right warning on stderr and in the JSON. Undecided is made with a
  broken end for signets, and also with a missing record for `server.db` and `upkeep.db`.
- **Rows:** the result has the rows that are only in the `-wal`. For `signet export`, the archive is
  imported and its rows counted.
- **A running server:** every command works without a warning, during saves, a start and a stop; and every
  `call` operation, `memory_prime` included, answers as before.
- **Ruling 1:** an older schema and a missing `server.db` are refused, with no new file except an empty
  `-wal` or a `-shm`.
- **Export:** each case in section 6, a kill in mid-command, and an import on 4.0.0 and 4.1.0.
- **The rest:** a stale index, no `.local` created, an unwritable folder, a full disk, and a file swapped
  between the check and the read.
- **The recovery steps** in `docs/server.md`, followed literally, with rows counted.

**Breaks to plant, each of which must fail a test:** open one command for writing; drop the empty-file
refusal; skip the check; drop the write IDs, the integrity check or the foreign keys; read an unknown
record as "own"; ignore the broken end; drop the warning from stderr, from the JSON or from the manifest;
run the check beside a running server; upgrade an older schema; create `server.db`; write the archive
under its final name; leave a command off the list.

The tests go in `cmd/mandalore` and `internal/sqlstore`, so `internal/server`'s race steps don't grow.

## Rollback

Revert the merge. No schema or stored data changes, and archives with the extra key still import on
4.0.0 and later.
