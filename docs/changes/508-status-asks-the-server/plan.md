# Plan: server status has the running server check its files for each answer

## Issue

Closes [#508](https://github.com/acoz-labs/mandalore/issues/508). Merge only: no candidate, no version bump.

`mandalore server status` will ask the running server to check its database files then and there, and report
that result. It says "ok" only when the server checked for this answer. In every other case it says so and
names the last check's time, or says none is known.

**For the requester:** the server gets one new entry in the state folder, a socket (`live-check.sock`). It is
made at start and removed at a clean stop. Status itself writes nothing there.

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
findings. Status accepts only the fixed words, as it does for `live-check.json`, and reads at most 1 MiB.

### 2. When the server doesn't answer

Status waits at most **10 seconds in all** per run. A healthy answer took under 5 ms, or about a second when something changed,
since the server looks again a second later to confirm. An answer can also wait for one check already running.

The `database files` row then never says "ok". Its state is `warn`, or `fail` where a problem is known:

> Not checked for this answer: REASON. The last check, at TIME, found no change; a later change wouldn't show here. If a file
> may have changed, don't stop the server or move any file, and run this again.

- **Stopped, starting, stopping, or an older server:** there is no socket, or it refuses. REASON is "no server answered (it may
  be stopped, starting, stopping or an older version)". Status can't reliably tell these apart, so it doesn't guess.
- **Hung or too busy:** the connection opens but no answer comes. REASON is "the server didn't answer within 10 seconds".
- **A server that can't make the socket** (a `state_dir` too long for one, over 103 bytes with the name, or a filesystem without
  sockets): it logs that once at start and runs as before. REASON is as for a stopped server, or names the length.
- **A server started with another configuration:** if its answer lacks a signet, or has another path for it, REASON is "the
  running server doesn't hold this database".

**The last check's time** comes from `live-check.json`, else from the row's last "ok" time in `upkeep.db`. With neither, the
text says "no earlier check is known". A row that was already failing keeps its advice, after the same first sentence.

What status finds by itself stays: a missing database file or WAL beside a server that reported in the last 3 minutes. One case joins it:
another signet's file at the path of a database that server holds gets the "replaced" advice.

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
  checks that the path is a socket, and at a stop that it is its own.
- **By the server for a question:** a line in its log the first time it finds a change, as now. It doesn't write
  `live-check.json` or `upkeep.db`; the minute's check does, with what the question found.
- **Database files and `-wal`** stay byte-identical, and so does the `-shm` of a changed database, which status doesn't open.

### 6. The order inside status

1. Ask the server.
2. Open and read each database the answer calls unchanged.
3. Close them and ask again.
4. If the second answer names a new change, drop what was read and repeat from step 2. Findings never go away, so this ends; it
   stops after 4 rounds or at the 10-second limit, and then says "not checked for this answer".

So "ok" is true after everything in the report was read. An error in step 2, such as "database holds another signet", is shown only if
the second answer finds no change. If it does, the advice is shown instead.

### 7. Another signet's file

With an answer, the row is the server's own message, word for word what the minute's check records. "Database holds another
signet" remains for a real mismatch: a stopped server, or a wrong `signet_id`.

### 8. Texts that carry the old delay

- **`mandalore adopt`'s message and its test:** "wait two minutes, then run mandalore server status and follow its advice" becomes "run
  mandalore server status and follow its advice". With an older or silent server, the text in section 2 takes over: it names the last check's
  time and says to change nothing and ask again.
- **The advice for a missing file:** "The server's own check says which within a minute" becomes "Run server status again: once the
  server has checked, it says which."
- **`docs/server.md`:** "within two minutes of the change" goes. The parts on the minute's check, `live-check.json`, missing files, commands
  that only report and `server status` describe the question, the socket and the unanswered case.

**Not changed:** `signet_status`, `/healthz` and a session start still show the minute's check, up to a minute old. The issue is about
`server status` only.

## Files that change

- `internal/server/livefiles.go`: one shared check for the minute's task and a question; the unanswered row; the missing-file advice.
- `internal/server/livecheck_socket.go` (new), with one small file each for macOS and Linux: the socket, the caller's user ID, sharing a check, and status's side.
- `internal/server/server.go`: open the socket after arming; close it with the background work.
- `internal/server/admin.go`: the order in section 6.
- `internal/server/adopt.go` and `internal/server/startup_change_test.go`: the message.
- Tests in `internal/server` and `cmd/mandalore`.
- `docs/server.md`, `docs/releases/unreleased.md`, and `docs/repository.md` for lessons and any new race-step times.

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
- **Two servers on one `state_dir`** already overwrite each other's `live-check.json`; the socket belongs to the last one started.

## Proof

**With the built program and no hooks, asked at once after each change:** `signet.db` replaced by an older copy, `signet.db` replaced by another
signet's file, WAL replaced, `-shm` deleted. Each must give the text the minute's check gives. Then the cases already right (file deleted, file moved, WAL deleted), and an
untouched server, which says "ok". The first four must fail on main.

**No answer, with the built program:** a frozen server (`SIGSTOP`), one that was killed, one stopped cleanly, one starting, and main's build as the older
server. None says "ok", each names a time or says none is known, and none takes much over 10 seconds. Main's status beside the new server still works.

**Tests of the parts:**

- A question during a check gets the next one; many at once share it.
- A caller with another user ID is refused (the comparison is tested directly, and a second user is tried in a Linux container).
- A change made between the first answer and the read, and one between the read and the second answer.
- A database that couldn't be armed; a signet missing from the answer, or with another path; a leftover socket; a file that isn't a socket at its path; a path too long.
- Two changed databases answer in about a second, not two.

**Nothing changed or slowed:** hashes of the database, `-wal` and `-shm` of the server's files before and after status, on an idle server. The timings in section 4
again on the final build, on a quiet machine, with a backup configured too. A run of questions beside saves, checkpoints, snapshots and stops,
with no finding and every save kept.

**Planted breaks**, one at a time, each failing a named test: share the running check, skip the user ID, skip the second question, say "ok" without an answer,
open the socket before arming, leave a check running into the close.

New built-program tests go in `cmd/mandalore`. The slowest `internal/server` race step was 277.7 s of 333 s, so new tests there are named for a step with
room, going by times measured on this branch.

## Rollback

Revert the merge. Nothing stored changes. An older server ignores the socket, and an older status goes on reading `live-check.json`, which the server
still writes. A leftover `live-check.sock` can be deleted while the server is stopped.
