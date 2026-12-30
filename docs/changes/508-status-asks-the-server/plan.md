# Plan: server status has the running server check its files for each answer

## Issue

Closes [#508](https://github.com/acoz-labs/mandalore/issues/508). Merge only: no candidate, no version bump.

`mandalore server status` will ask the running server to check its database files then and there, and report
that result. It says "ok" only when the server checked for this answer. In every other case it says so and
names the last check's time, or says none is known.

The server gets one new entry in the state folder, a socket (`live-check.sock`). It is made at start and removed at
a clean stop. Status itself writes nothing there. The requester allowed this, and the change from `ok` to `warn` below, with
[conditions](https://github.com/acoz-labs/mandalore/issues/508#issuecomment-8202836985) worked in here. This version also
answers the [plan review](https://github.com/acoz-labs/mandalore/pull/519#issuecomment-8203167571).

"Measured" means macOS, the built program, synthetic signets, no test hooks. "Prototype" means a throwaway
build of the design below.

### What main does now

The issue's table still holds on 93974d96 (measured). Asked at once, status says "ok" after an older
`signet.db`, a replaced WAL and a deleted `-shm`. After another signet's file it says "database holds another
signet" with no advice. After the `-shm` was deleted, status also opened the database, which made a new `-shm`.
Status also says "ok" beside a frozen server, and after the server was killed.

### 1. How status reaches the server

**Choice: a Unix socket in `state_dir`.** Status connects, the server checks, writes one JSON answer and closes.
The server reads nothing from the caller, so there is no request to parse.

- **An HTTP route on `listen` or `pages_listen`:** rejected. Behind a tunnel every caller looks local, so it would
  need a secret, and it would add a path to a listener that can be public.
- **A TCP port of its own on loopback:** rejected. Every local user can reach it, and so can the tailnet through
  Tailscale in userspace mode.
- **A signal:** rejected. Its default action kills an older server, it needs a trusted process ID, and the answer
  still needs a file.
- **A request file the server watches for:** rejected. Status would write to the state folder, and the server would
  have to poll.
- **Only naming the last check's time (the issue's fallback):** kept for when no answer comes, not as the main design,
  since the check is cheap.

**Who can trigger it:** only the server's own user and root. The server reads the caller's user ID from the kernel
(`LOCAL_PEERCRED` on macOS, `SO_PEERCRED` on Linux) and closes on anyone else without checking. The socket is also set
to mode 0600. No network listener changes, so nothing remote can reach it. Anyone allowed to ask could already
stop the server.

**What the answer holds:** a format version, when the check began, and for each database its scope, role, configured path and
findings. Status reads at most 1 MiB.

**An answer counts only if** it is complete, has a format version status knows, names every database status reports on (each configured signet,
`server.db` and `upkeep.db`) once and at the configured path, and holds only known words. "Couldn't be checked", the word for failed arming, is one of
them. Any other answer is "not checked for this answer", with its own reason. Nothing is dropped from an answer to make it fit, as the reader of `live-check.json` does.

### 2. When the server doesn't answer

Status waits at most **10 seconds in all** per run. A healthy answer took under 5 ms, or about a second when something changed,
since the server looks again a second later to confirm. An answer can also wait for one check already running.

The `database files` row then never says "ok". Its state is `warn`, or `fail` where a problem is known:

> Not checked for this answer: REASON. The last check, at TIME, found no change; a later change wouldn't show here. NEXT.

NEXT depends on whether the server may have been stopped on purpose:

- **It may have been (no socket, a refusal, or a connection closed without a full answer):** "If the server was stopped on purpose or hasn't
  started yet, this is expected: its files are checked once it runs. If it may be running, don't stop it or move any file, and run this again."
- **It was running (no answer in time, or a full answer that doesn't count):** "Don't stop the server or move any file, and run this again."

The reasons:

- **Stopped, never started, starting, stopping, or an older server:** there is no socket, or it refuses. REASON is "no server answered (it may
  be stopped, starting, stopping or an older version)". Status can't reliably tell these apart, so it doesn't guess.
- **Stopping during the question:** the answer is empty or cut off. REASON is "the server closed the question without a full answer".
- **Hung or too busy:** the connection opens but no answer comes. REASON is "the server didn't answer within 10 seconds".
- **A newer server:** an unknown version or word. REASON is "the server's answer holds something this version doesn't know".
- **A server started with another configuration:** its answer lacks a database, or has another path for one. REASON is "the running server
  doesn't hold every database in this configuration".
- **A server that can't make the socket** (a `state_dir` too long for one, over 103 bytes with the name, or a filesystem without
  sockets): it logs that once at start and runs as before. REASON is as for a stopped server, or names the length.

**The last check's time** comes from `live-check.json`, else from the row's last "ok" time in `upkeep.db`. With neither, the
text says "No earlier check is known." It says "found no change" only if that check recorded nothing at all, not even a word status doesn't know. A row that was already failing stays `fail`. After the same first sentence it says "The last
check recorded found a problem, and its advice is for a server that is still running:", then that advice.

**Exit code and JSON shape stay as on main.** Status exits 0 whenever it can report, whatever its rows say, and nothing in this
repository reads the row's state. `warn` is already one of its three values.

**Before a server's first start,** where main shows no `database files` row, there is now the `warn` row above, with "No earlier check is known." Its
fields are the same as any row's. The upgrade steps run status at that point, so the "expected" sentence covers it.

**One exception, [allowed by the requester](https://github.com/acoz-labs/mandalore/issues/508#issuecomment-8202866758):** another signet's file under a running
server, asked at once. Main exits 1 with an error then, and exits 0 with a `fail` row after the minute. With this change the first ask already exits 0 with
the `fail` row and the full advice for a replaced file. The release note will say that a script must read the row's state, not the exit code, to notice this.
Without an answer it still exits 1 with "database holds another signet", since status can't tell a replaced file from a wrong
`signet_id`. If a server reported the file unchanged in the last 3 minutes, or one took the question and gave no answer that counts, the error adds the last
check's time, if known, and "Don't stop the server or move any file, and run this again." If the last check found a problem, however long ago, the error gives
its time and advice instead. "Found no change" appears only when the last known check found none.

**A problem the server already recorded is kept.** If its minute's check found the replaced file and it then froze or was killed, status shows that finding with
its advice, as a `fail` row and exit 0, while the record is under 3 minutes old. Main does this now. Status doesn't open that database, so the bare error can't replace the advice.
Exit 1 is only for when no fresh record names the change.

What status finds by itself stays: a missing database file or WAL beside a server that reported in the last 3 minutes.

### 3. How the answer is tied to the question

- The answer comes back on the connection that asked, so an older result has no way in.
- **A check counts only if it began after the question.** Callers that arrive during a check share the next one, never the
  running one.
- **A previous server's socket** refuses connections (measured), since no process listens on it. The next start replaces it.
- `live-check.json` is never shown as an answer to this question, only as the last check.

### 4. Cost, locks and false findings

**Time of the check** (prototype, 300 checks): 0.2 ms typical and 0.7 ms at most with one signet (3 databases);
2.7 ms and 3.7 ms with five signets (7 databases). Databases are checked at the same time, so several changed ones still take about a second.

**Save latency** (prototype, interleaved rounds, median / 95th percentile):

- One signet: 3.3 / 4.4 ms alone, 3.6 / 4.8 ms with status in a loop, 3.9 / 4.6 ms with 3,200 checks a second.
- Five signets: 3.3 / 4.2 ms alone, 3.6 / 4.7 ms with status in a loop, 4.6 / 6.0 ms with 330 checks a second.

The slowest save was no slower than without checks (at most 12.4 ms, against 15.9 ms). All 12,638 saves were kept.

**Locks:** the check takes no signet lock and no SQLite write lock. It reads one page through the connection kept for it, which
ends its read at once and so can't hold back a checkpoint. It briefly holds the lock that opening a pool connection takes; saves
use connections that are already open.

**Hard work:** one check runs at a time and at most one more waits, however many ask. At most 8 connections are open at once, each
with a write limit of 5 seconds. If accepting fails (no descriptors left), the server waits before it tries again.

**Why no false finding can arise.** It is the minute's check, unchanged, run more often. The question is whether it can now run
at a moment the minute's check can't:

- **During start:** no. The socket opens after arming, when every database is open.
- **During a stop:** no. It closes when the background work is told to end, and a check in progress finishes before any database
  closes. 12 clean stops under constant asking gave no finding.
- **Beside the minute's check:** both only read, and add findings under the same lock. Neither's result depends on the other.
- **Beside saves, a checkpoint or another command:** as for the minute's check. SQLite never replaces a file while the server holds it open,
  and an armed check's own finding must show twice, a second apart.
- **One difference:** a file moved away and put back within a minute can now be caught by a question. That is a real change, and
  opening a pool connection already catches it today.

The prototype gave no finding in 50,554 checks.

**When arming failed,** the check first makes a new attempt, as the minute's does. A failed attempt took 0.2 ms, 0.5 ms at most. It
opens and closes one connection under the pool-opening lock, so it can't be mistaken for a change. The answer is the
"couldn't arm its check" failure, never "ok". An attempt that succeeds arms the check early, which also lets the backup resume.

### 5. What is written

- **By status:** nothing in `state_dir`. SQLite may still make a `-shm` or an empty `-wal` beside an untouched database it reads, as
  `docs/server.md` says now.
- **By the server at start and stop:** the socket. A kill leaves it behind, harmless, until the next start. Before removing it, the server
  checks that the path is a socket, and at a stop that it is its own. Go's listener would delete the path by name when it closes, whoever's it is, so that is
  turned off.
- **By the server for a question:** a line in its log the first time it finds a change, as now. It doesn't write
  `live-check.json` or `upkeep.db`; the minute's check does, with what the question found.
- **Database files and `-wal`** stay byte-identical. Status doesn't open a database the answer calls changed, so that one's `-shm` stays as it is too, unless the change
  came between the answer and the read. One exception, found while building: the server's own check reads one page, and SQLite notes how far that read got in the
  server's `-shm` (bytes 100 to 119). Every read by the server does that, the minute's check and each prompt included.

### 6. The order inside status

1. Ask the server.
2. Open and read each database the answer calls unchanged.
3. Close them and ask again.
4. If the two answers differ in anything but their time, drop what was read and repeat from step 2 with the newer one. Any difference counts, not only a new
   change: "unchecked" and "couldn't be checked" can clear, and a question can itself arm a database.

**When it ends:** at two equal answers, after 4 rounds, or when the 10 seconds are used up. In the last two cases, databases with a finding in the last answer show
it, and the rest say "not checked for this answer", with the reason "the server's answers kept changing".

**No second question follows an unanswered first one.** If the second goes unanswered, the row is the unanswered one, but a finding from the first
answer is kept with its advice.

**The 10 seconds limit the questions, not the reading,** which takes as long as on main. Beside a changed file every question takes about a second, later ones too,
so status takes about 2 seconds there.

So "ok" is true after everything in the report was read. An error in step 2, such as "database holds another signet" or "database unreadable", is held back until
the second answer. If that names a change, the advice is shown instead.

A database that couldn't be armed is still read, as on main, and its row says `fail`.

### 7. Another signet's file

With an answer, the row is the server's own message, word for word what the minute's check records. "Database holds another
signet" remains, with exit 1, when no server answers and no fresh record names the change, or when the `signet_id` in the configuration is wrong.

### 8. Texts that carry the old delay

- **`mandalore adopt`'s message and its test:** "wait two minutes, then run mandalore server status and follow its advice" becomes "run
  mandalore server status and follow its advice". With an older or silent server, the text in section 2 takes over: it names the last check's
  time and says to change nothing and ask again.
- **The advice for a missing file:** "The server's own check says which within a minute" becomes "Run server status again: once the
  server has checked, it says which."
- **The step before replacing a launchd agent (`docs/deploy/local.md`):** it asks for no failing `database files` row, which a
  `warn` would pass. It will ask for a row that says `ok`.
- **`docs/server.md`:** "within two minutes of the change" goes. The parts on the minute's check, `live-check.json`, missing files, commands
  that only report and `server status` describe the question, the socket and the unanswered case. Three limits go in too:
  - Only the `database files` row is checked for the answer. The `backup` row beside it can be a minute old, and can still say `ok` just after a change that stopped the
    backup. Where the advice for a deleted database says to wait for that row, the docs will say to wait until it is `ok` with a `last_ok_at` later than the
    change, and point to the commands already there for converting that time. `since` doesn't move while the row stays `ok`.
  - The row says nothing about a file replaced while the server was stopped. The start's own checks (#506) cover that.
  - With two servers on one `state_dir`, the one started last answers, so status says nothing about the other's files.

**Not changed:** `signet_status`, `/healthz` and a session start still show the minute's check, up to a minute old, and the docs will say so.

### 9. Copying a state folder

A kill can leave the socket behind, and copying tools differ: some skip it, some copy it, some fail on it. A copied socket has no
server behind it, so it refuses as a leftover one does. `docs/server.md` will say, where it describes copying the folder, that
`live-check.sock` can be left out, or deleted while the server is stopped.

## Files that change

- `internal/server/livefiles.go`: one shared check for the minute's task and a question; the unanswered row; the missing-file advice.
- `internal/server/livecheck_socket.go` (new), with one small file each for macOS and Linux: the socket, the caller's user ID, sharing a check, and status's side.
- `internal/server/server.go`: open the socket after arming; close it with the background work.
- `internal/server/admin.go`: the order in section 6.
- `internal/server/adopt.go` and `internal/server/startup_change_test.go`: the message.
- Tests in `internal/server` and `cmd/mandalore`.
- `bin/ci` and `internal/racesteps`: `cmd/mandalore` leaves the shared race step for two of its own, as the new tests took it to 562 s of Go's 600 s limit.
- `docs/server.md`, `docs/deploy/local.md`, `docs/releases/unreleased.md` (with the `ok` to `warn` change and the exit code note), and `docs/repository.md` for lessons and any new race-step times.

`CheckFiles` in `internal/sqlstore` doesn't change.

## Order of work

1. The built-program tests for the four wrong answers, failing on main.
2. The socket and the shared check in the server, with their tests.
3. Status: asking, the order, the unanswered row.
4. The adopt message, the advice and the docs.
5. Planted breaks, measurements, `bin/ci`, simplification, and a self-review with the security pass.

## Risks

- **A new way into the server.** Contained by section 1. The security pass covers it as a change to who can reach a socket.
- **Scripts that read status on a stopped server** see `warn` where the row said `ok`. That is the point of the issue; the release note says it.
- **A server that never gets a socket** (a long path, or a macOS folder mounted into Docker) always gives the unanswered row. The
  issue allows that answer, and the log says why.
- **Status takes up to 10 seconds** beside a hung server, where it took 65 ms and said "ok".
- **A crash in the check** must not stop the server: it is caught as an upkeep task's is, and the question gets no answer.
- **Two servers on one `state_dir`** already overwrite each other's `live-check.json`; the socket belongs to the last one started, so status answers for that one only. The docs will say so.

## Proof

**With the built program and no hooks, asked at once after each change:** `signet.db` replaced by an older copy, `signet.db` replaced by another
signet's file, WAL replaced, `-shm` deleted. Each must give the text the minute's check gives. Then the cases already right (file deleted, file moved, WAL deleted), and an
untouched server, which says "ok". The first four must fail on main.
The tests for a deleted or moved file and a deleted WAL fail there too, but only on wording: main gives the right kind of advice, and the tests expect the
server's own, more exact text.

**Another signet's file, exit code included:** under a running server, the first ask exits 0 with state `fail` and the whole message for a replaced
file. With no server running, and with a wrong `signet_id` in the configuration (server running or stopped), it exits 1 with "database holds another signet".
These last three already pass on main and must keep passing. So does a finding recorded before the server froze or was killed, which must still
show with its full advice and exit 0.

**No answer, with the built program:** a frozen server (`SIGSTOP`), one that was killed, one stopped cleanly, one starting, and main's build as the older
server. Also one that has never started, and one that recorded a change and then froze (after a real minute's check, in a script). None says "ok", each names a time or says none is known, and none takes much over 10 seconds. Main's status beside the new server still works.

**Tests of the parts:**

- A question during a check gets the next one; many at once share it.
- A caller with another user ID is refused (the comparison is tested directly, and a second user is tried in a Linux container).
- A change made between the first answer and the read, one between the read and the second answer, and a finding that clears between the two answers.
- An answer that is empty, cut off, of an unknown version, holds an unknown word, or lacks `server.db`, `upkeep.db` or a signet: each is "not checked".
- A second question that goes unanswered after a first answer that named a change.
- Two servers on one `state_dir`: the first one's stop leaves the second one's socket.
- A database that couldn't be armed; a database at another path in the answer; a leftover socket; a file that isn't a socket at its path; a path too long.
- Two changed databases answer in about a second, not two.

**A socket left in the state folder, or copied into another:** start, the pre-upgrade copy, export, backup, restore and adopt each run beside one
and work as without it.

**Exit code and shape:** on main and on this branch, the same runs give the same exit code and the same JSON fields, except the exception in section 2.

**`server.db` and `upkeep.db` too:** each replaced, and each with its WAL replaced or its `-shm` deleted, asked at once.

**Nothing changed or slowed:** hashes of the database, `-wal` and `-shm` files before and after status, on an idle server and in every changed case. The timings in section 4
again on the final build, on a quiet machine, with a backup configured too. A run of questions beside saves, checkpoints, snapshots and stops,
with no finding and every save kept.

**Planted breaks**, one at a time in a throwaway copy, each failing a named test (the reviewer's list):

1. A question that arrives during a check gets that check's result.
2. `live-check.json` is taken as this question's answer.
3. A silent server reads as ok; the 10-second limit is removed.
4. A refused or missing socket reads as ok (stopped, killed, older server).
5. An unknown word is dropped from an answer; a cut-off or empty answer is accepted; a missing database is accepted.
6. "Couldn't be checked" is removed from the known words.
7. The caller's user ID check is skipped, or inverted for root.
8. The second question is skipped; an error from reading is shown before the second answer.
9. Status repeats only on a new change, not on any difference.
10. The socket opens before arming; a check is left running into the database close.
11. The socket is removed at a stop without checking whose it is, or by Go's own removal on close.
12. A file that isn't a socket is removed at start.
13. The check takes the signet's lock or the write lock.
14. The recorded advice for a replaced file is dropped when the server then hangs. The test stays in the repository: it freezes a real server and writes the
    record itself.
15. The exit code or JSON shape changes for a wrong `signet_id` or a stopped server.

**What must keep working:** the backup after a deleted or moved file, the refusals on a stopped server from #514, clean stops within 60 seconds, `/healthz`, `signet_status`
and session start as they are, and no descriptor opened on a live database (#450).

**The final report gives** the save latency and check time on the final build, whether a real second user was refused, and what isn't covered.

New built-program tests go in `cmd/mandalore`. The slowest `internal/server` race step was 277.7 s of 333 s, so new tests there are named for a step with
room, going by times measured on this branch.

## Rollback

Revert the merge. Nothing stored changes. An older server ignores the socket, and an older status goes on reading `live-check.json`, which the server
still writes. A leftover `live-check.sock` can be deleted while the server is stopped.
