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
3. The original SQLite error stays in the wrapped error: the connector's
   error (`guard.Connect`, the one every Writer and Reader call returns).
   `startupError` doesn't wrap, so the cause never reaches `New`'s error;
   the startup message stays fixed words.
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
  is a finding, worded as the successful path words it (a WAL or
  shared-memory file that SQLite's failed open made in place of a deleted
  one reads "deleted", not "replaced"; the database file reads "moved away",
  "deleted" or "replaced"). Findings latch, through the same `latch` the
  running alarm reads, and the open returns the guard's refusal carrying
  SQLite's error; no finding returns SQLite's error unchanged. A file counts
  as gone only when `lstat` says it doesn't exist; any other `lstat` failure
  is "couldn't check" and yields no finding on this path.
- `internal/sqlstore/livefiles.go`: the guard's refusal error
  (`FilesChangedError`) gains a `Cause` field. `Unwrap` returns both
  `ErrFilesChanged` and the cause, so `errors.Is` and `errors.As` reach
  SQLite's error. `Error()` stays fixed words only: SQLite's message may
  name a path, which the configuration keeps private.
- `internal/sqlstore/sqlstore.go`: the pool connector (`guard.Connect`)
  passes the cause into the refusal it returns instead of dropping it.
- `internal/sqlstore/testhooks.go`: a test seam for SQLite's open, so the
  package's tests can make an open fail, with or without a file change, and
  with a cause of their choosing, on both systems; and a seam for the
  failure path's `lstat`, so an error other than "not found" can be planted
  where file permissions can't make one (the Linux container runs as root).
- `internal/sqlstore/conns_test.go`: the new tests (Proof).
- `internal/signetdb/signetdb.go`: `IsBusy` and `IsEnvironment` answer
  no for the guard's refusal before looking for a SQLite error, since the
  refusal now carries one as its cause (self-review: a refusal with a busy
  cause read as "writer busy", and the busy writer opens anyway). Tested in
  `internal/signetdb/signetdb_test.go` with a real `SQLITE_BUSY`.
- `internal/server/livefiles_unarmed_test.go`: the "held" case of
  `TestStartRefusesAWALChangedDuringStartup` asserts #459's phrases too,
  and checks the saves are only in the WAL when it deletes it, by copying
  the database file with `cp` (another process, so no SQLite lock is
  dropped, #450) and counting the copy's records.
- `docs/repository.md`: any lesson the work turns up.

`startupError` (`internal/server/server.go`) needs no change: it already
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

What reproducing the bug on main showed (the reviewer, on main 5258136, on
macOS and in a Linux container): the refused start's fifth open fails with
"disk I/O error (522)". All three files are at their paths before and after
that open, but the WAL is a different file: SQLite's failed open made a new
WAL in place of the deleted one. So the evidence is an identity change, not
a missing file, and the wording has to follow the successful path's rule to
read "deleted".

What the fix must not break, and how the plan keeps each:

- **Refusing without evidence (#459's rule).** An open that fails for an
  ordinary reason (a busy lock, a full disk) must not latch the alarm or
  refuse later connections. The failure path latches only on the
  before-and-after comparison. An `lstat` failure other than "not found"
  gives no finding on this path. Tests cover a failing open with every file
  untouched, and one whose `lstat` fails with a permission error.
- **The held condition.** With no connection of ours live and nothing armed,
  a first open that creates or replaces the WAL is normal and gives no
  finding, on the failure path as on the successful one. A test makes a
  first open fail after a file vanished, with nothing live, and expects no
  finding.
- **The wording.** A WAL or shared-memory file that the failed open
  recreated reads "deleted", as on the successful path; the database file
  reads "moved away", "deleted" or "replaced". Each wording has a test.
- **Leaking a path.** `FilesChangedError.Error()` and the startup message
  stay fixed words. SQLite's error is reachable only through `errors.Is` and
  `errors.As`. modernc's open errors carry no path today, but a test plants
  a cause holding a path-like string and checks that neither text contains
  it.
- **Existing callers.** `errors.Is(err, ErrFilesChanged)` and
  `startupError`'s `errors.As` keep working through the new `Unwrap`, which
  skips a nil cause. `Verify` returns the bare `ErrFilesChanged`, and its
  callers' `!= ErrFilesChanged` comparisons don't see this error type. The
  callers that classify by SQLite code (`signetdb.IsBusy`, which the busy
  writer and `ensureIndex` read, and `IsEnvironment`, which import reads)
  would see the cause; they check for the refusal first.
- **The running alarm.** The latch goes through `latch`, which updates the
  view the alarm reads (`changedFindings`, through `look()` and
  `CheckFiles`), not just the guard's own list. A test reads that view and
  checks the next open is refused.
- **Every save after the next start.** #464's content check in the "held"
  case stays as it is.
- **A couldn't-check failure read as a deletion elsewhere.** `statPaths`
  treats any `lstat` error as "nothing there" on main's existing paths too.
  Out of scope (plan review round 1), with a follow-up noted on the PR:
  before an open that reading breaks #459's rule, but at a connection's
  close it keeps the connection open, the safe side, so flipping it there
  could close the only holder of a deleted WAL's saves. The new
  not-found-only look (`statKnown`) is used on the failure path only.
- **A half-open connection.** When SQLite's open fails, the driver closes
  its own handle; that happens on main today and this change doesn't touch
  it. The guard gets no connection to keep aside.
- **Race-step time.** The server test only adds assertions and a `cp`; the
  new tests are in `internal/sqlstore`. I'll read the step times.

## Proof

Every test runs with `GOFLAGS=-count=1`, on macOS and in a Linux container.
The PR shows each new or strengthened test failing on main's code on both
systems, and passing with the fix.

Tests:

1. **Held start, real short read** (`TestStartRefusesAWALChangedDuringStartup`,
   "held"): the start is refused with all five #459 phrases, including
   "write-ahead log was deleted"; the startup text holds no path; at the
   deletion the saves are only in the WAL (a `cp` of the database file,
   counted, lacks them); exactly one open failed inside SQLite, with a short
   read (a tripwire: if SQLite's open stops failing here, this case no
   longer covers the failure path; `sqlstore.SetAfterFailedOpen` reports
   it); the next start finds every save with its body.
2. **Failing open after a WAL deletion, connection live**
   (`TestAFailedOpenReportsAChangeItCanSee`), through a Writer call, so
   through the connector and database/sql: the error matches
   `ErrFilesChanged` and names the WAL as deleted; `errors.Is` finds the
   seam's cause in it; `changedFindings` shows the finding; the next open is
   refused; `CheckFiles` names the WAL (the armed check's own wording may
   say "replaced", as it words a file by the descriptor it holds); every
   save is kept.
3. **Failing open, files untouched**
   (`TestAFailedOpenWithNothingChangedPassesItsError`): the cause comes back unchanged and
   doesn't match `ErrFilesChanged`; nothing latches; the next open succeeds.
4. **Failing first open, nothing live or armed, a file vanished**
   (`TestAFailedFirstOpenIsNoChange`): the database file removed during the
   open, so SQLite's own open fails; no finding, nothing latches, SQLite's
   error comes back.
5. **Failing open, `lstat` refused**
   (`TestAFailedOpenWithAnUncheckableFileIsNoChange`): through the `lstat`
   seam, on both systems, `lstat` fails with a permission error; no finding,
   nothing latches, the cause comes back. A second case takes search
   permission off the data directory, which makes SQLite's open fail for
   real; it first checks that `lstat` really fails with a permission error
   there and skips with a message when it doesn't (as root, in the Linux
   container).
6. **Database file on a failing open**
   (`TestAFailedOpenNamesTheDatabaseFilesChange`): one case moves it away (the
   descriptor listing still sees it linked), one replaces it; each reads
   its own wording.
7. **No path in the text** (`TestAFailedOpensRefusalNamesNoPath`), through
   a Writer call: a seam cause holding a path-like string is reachable with
   `errors.Is` and absent from the error's text. The startup message never
   holds the cause (`startupError` builds it from the findings alone);
   test 1 checks it names no folder.

8. **Armed, none live** (`TestAFailedOpenOnAnArmedDatabaseWithNoneLiveReportsTheChange`):
   with the pools' idle connections closed, only the armed detection
   connection makes the open held; the failed open's WAL change is still
   reported and latched.
9. **The classifiers** (`TestAGuardRefusalIsNeitherBusyNorEnvironment`): a
   real `SQLITE_BUSY` reads busy; the guard's refusal carrying it reads
   neither busy nor environment.

Tests 3, 4 and 5 pass on main as well: they guard against a fix that
refuses too much, so the planted breaks B, D and I are what show them
working. Tests 8 and 9 were added at self-review, after the tests-only
commit: test 8 fails under break A (main's behaviour), and test 9 guards a
cause that main's refusal doesn't carry.

Planted breaks, each alone in its own worktree, each must turn a named test
red:

| Break | What it plants | Caught by |
|---|---|---|
| A | No latch on an open failure (main as it is) | 1, 2 |
| B | Latch on every open failure, changed or not | 3 |
| C | The connector drops the cause as it rebuilds the refusal from the latched findings | 2, 7 |
| D | Held condition dropped on the failure path | 4 |
| E | `present` passed as `after.ok[i]`, so the recreated WAL reads "replaced" | 1, 2 |
| F | Return the refusal but skip the latch | 2 |
| G | Latch but return the raw error | 1, 2 |
| H | Cause put into `Error()` | 7 |
| I | A non-not-found `lstat` error counted as gone | 5 |
| J | `ChangeDeleted` hardcoded for the database file | 6 |
| K | A checkpoint before the deletion (#466's open low) | 1 |
| L | The classifiers' refusal check removed | 9 |
| M | Held counts live connections only, not arming | 8 |

Each break's red output goes in the PR's Validation section.

## Rollback

Revert the merge commit. The change adds no stored state, schema or
configuration; reverting brings back main's plain startup message in this
case, with no save at risk either way.
