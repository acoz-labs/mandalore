# Plan: The guard reports a file change when SQLite's open fails

## Issue

Refs [#465](https://github.com/acoz-labs/mandalore/issues/465). Merge only;
no release or version bump of its own.

When the guard around a database's files opens a pool connection
(`conns.open`, `internal/sqlstore/conns.go`) and SQLite's own open fails, the
guard returns SQLite's error without looking at the files. In the one case
where saves are really at risk (a write-ahead log, WAL, that still held saves
when it was deleted during startup), that open fails with a short read
(`SQLITE_IOERR_SHORT_READ`, 522), so the start is refused with the plain
"signet a: cannot open its database for serving" instead of #459's message
naming the file and saying what to do. No save is lost; only the report is
wrong.

The issue's acceptance, which this plan meets:

1. When SQLite's own open fails and the guard can see that a file was
   deleted, moved or replaced, the server reports that change: at startup
   the error names the file and says what to do; on a running server the
   alarm latches.
2. When the open fails and no file changed, the original error passes
   through and nothing latches.
3. The original SQLite error stays in the wrapped error.
4. #464's "held" case asserts the message and still finds every save after
   the next start.
5. The tests fail without the fix on macOS and Linux; the PR shows the
   failure on main.

#459's rule stands: a new connection is refused only on evidence that a file
changed, never because a check couldn't run.

Also folded in, from #466's review (an open low finding): the "held" case
checks, at the moment it deletes the WAL, that the saves are still only in
that WAL, so an earlier checkpoint can't quietly turn the case into one that
catches no lost save.

## Files that change

- `internal/sqlstore/conns.go`: when SQLite's open fails, `open` takes the
  files at the paths again and applies the same rule the successful open
  already applies: with a connection of ours live (or the database armed), a
  file that was at its path before the open and is gone or different after
  is a finding. Findings latch and the open returns the guard's refusal
  carrying SQLite's error; no finding returns SQLite's error unchanged. A
  file counts as gone only when `lstat` says it doesn't exist; any other
  `lstat` failure is "couldn't check" and yields no finding on this path.
- `internal/sqlstore/livefiles.go`: the guard's refusal error
  (`FilesChangedError`) gains a `Cause` field. `Unwrap` returns both
  `ErrFilesChanged` and the cause, so `errors.Is` and `errors.As` reach
  SQLite's error. `Error()` stays fixed words only: SQLite's message may
  name a path, which the configuration keeps private.
- `internal/sqlstore/sqlstore.go`: the pool connector (`guard.Connect`)
  passes the cause into the refusal it returns instead of dropping it.
- `internal/sqlstore/testhooks.go`: a test seam for SQLite's open, so the
  package's tests can make an open fail, with or without a file change,
  on both systems.
- `internal/sqlstore/conns_test.go`: the new tests (Proof).
- `internal/server/livefiles_unarmed_test.go`: the "held" case of
  `TestStartRefusesAWALChangedDuringStartup` asserts #459's phrases too,
  and checks the saves are only in the WAL when it deletes it, by copying
  the database file with `cp` (another process, so no SQLite lock is
  dropped, #450) and counting the copy's records.
- `docs/repository.md`: any lesson the work turns up.

`internal/server/signet.go`'s `startupError` needs no change: it already
turns any `FilesChangedError` with findings into #459's message.

## Order of work

1. Show the failure on main: the strengthened "held" case and the new
   `sqlstore` tests, run on main's code, on macOS and in the Linux
   development container. Record the output for the PR.
2. Add the error's cause field and the connector change.
3. Add the open-failure path in `conns.open`, with the `lstat`-not-found
   rule.
4. Run the new tests on macOS and Linux, then the planted breaks (Proof),
   each in its own worktree.
5. `bin/ci` through the slot wrapper; read each race step's time.
6. Self-review against `REVIEW.md`, security pass included.

## Risks

- **Refusing without evidence.** An open that fails for an ordinary reason
  (a busy lock, a full disk) must not latch the alarm or refuse later
  connections. The failure path latches only on the before-and-after
  comparison, and only while a connection of ours is live or the database
  is armed, the same condition the successful path uses; with none live, a
  first open creating the WAL is normal. A test covers a failing open with
  every file untouched.
- **A couldn't-check failure read as a deletion.** `statPaths` today treats
  any `lstat` error as "nothing there". On the new path only "not found"
  counts. The existing paths keep their behaviour; changing them is outside
  this issue, and I'll note it on the PR for the reviewer to decide whether
  it needs its own issue.
- **Leaking a path.** SQLite's message goes only into the wrapped cause,
  never into `Error()` or the startup message; a test checks the startup
  text holds no path.
- **A half-open connection.** When SQLite's open fails the driver closes its
  own handle; that close happens on main today and this change doesn't
  touch it. The guard gets no connection to keep aside.
- **Race-step time.** The server test only adds assertions and a `cp`; the
  new tests are in `internal/sqlstore`. I'll read the step times.

## Proof

Tests (each run with `GOFLAGS=-count=1`, on macOS and in the Linux
development container):

- A failing open after a WAL deletion, with a connection live: the open
  returns `ErrFilesChanged` naming the WAL as deleted, `errors.Is` finds
  SQLite's (or the seam's) error in it, the finding latches, and the next
  open is refused.
- A failing open with every file untouched: SQLite's error comes back
  unchanged (`errors.Is(err, ErrFilesChanged)` false), nothing latches, and
  the next open succeeds.
- A failing open whose `lstat` fails with something other than "not found":
  no finding, nothing latches.
- A failing open with a file replaced: the finding says "replaced".
- The server's "held" case: the real short read. The start is refused with
  #459's phrases, the saves are only in the WAL at deletion, the startup
  text has no path, and the next start finds every save.

Planted breaks, each in its own worktree, each must turn a test red:

- No latch on an open failure (main's behaviour).
- Latch on every open failure, whether or not a file changed.
- Count an `lstat` failure other than "not found" as a deletion.
- Drop the cause from the refusal.
- The held case's own check: a checkpoint before the deletion must fail it.

The reviewer is reproducing the bug on main and will send a list of named
planted breaks; I'll add each to this list before code starts.

## Rollback

Revert the merge commit. The change adds no stored state, schema or
configuration; reverting brings back main's plain startup message in this
case, with no save at risk either way.
