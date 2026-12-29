# Plan: let clients save again after an older signet.db is restored

## Issue

Closes [#511](https://github.com/acoz-labs/mandalore/issues/511) and
[#404](https://github.com/acoz-labs/mandalore/issues/404). Merge only.

After an older `signet.db` is put back, every client that `server.db` still allows
to write can save again, and nobody has to do anything. A lock timeout while a
client's device is recorded is a retryable `store.busy`, not `client.unenrolled`.

### Cause

`server.db` maps each client to a device ID (`client_devices`). The server loads that
map at start and trusts it. When `signet.db` has no such device, the authorship check
refuses every write, and nothing ever adds the device. Every other failure on that
path, a lock timeout included, gets the same `client.unenrolled`.

### Decided by the requester

1. **Criterion 3's sentence "a revocation recorded in `signet.db` itself is honoured"
   is dropped**, because nothing in `signet.db` records one.
   - A device there has an ID, a label and an enrolment time. No table or later schema
     step adds a revoked state, and triggers refuse changing or deleting a device.
   - 2.x device files held a version, an ID and a label. The reason given with 2.x's
     `--device-lost` does reach a migrated `signet.db`: the migration archives 2.x's
     `migration.json` in `import_files`. It isn't a revocation. It let 2.x's
     `server migrate init` go on without that clone's preflight receipt, and nothing
     reads it for access.
   - Revoking a client deletes its installation, grants and tokens in `server.db`.
     Authentication checks those on every request, before any of this code runs.
2. **A device put back is labelled** with the client's name, installation and host,
   then "device record added" and the day's date. The first label ended in "approved"
   and a date, and only the lost row held it.
3. **The cost to a rollback is accepted** ([Rollback](#rollback)). The release notes
   state it with its remedy.
4. **A slug reused for a new signet accepts the old slug's clients**
   ([Risks](#risks)). `docs/server.md` says so.

### Putting a missing device back

On a write, when `signet.db` lacks the client's device, the server adds it under the
**same ID**, then saves.

- **Same ID, not a new one.** It needs no `server.db` write. It still matches if the
  newer `signet.db` comes back. A retried `request_id` still returns its first
  receipt, because the request's digest includes the device ID.
- **Only on a write or an owner's approval, never at start.** #502 promises that a
  start leaves `signet.db`'s writes as they were.
- **Only once.** The insert skips a device that is there, in one transaction. A device
  already there is never touched.
- **Only when the lookup found no row.** `internal/memory` gets a typed
  `ErrUnknownDevice` for exactly that. A failed read is never taken as a missing
  device.
- **No cost otherwise.** The authorship check already does this lookup on every write.

### Enrolling a new client: server.db first

Today the device goes to `signet.db`, then the row to `server.db`. If the second
write fails, a retry enrols a second device. The order is reversed: choose an ID,
store the row in `server.db`, then add the device to `signet.db`.

- **`server.db` fails:** `signet.db` is untouched, and a retry starts clean.
- **`signet.db` fails, or the server is killed in between:** the row names a missing
  device, which the next write puts back as above, across a restart too.
- **The `server.db` commit happened but reported an error:** the insert keeps an
  existing row and reads the ID back, so a retry uses the same device.

A new client's label still says "approved" and the date when both writes succeed in
one call. A device completed later says "device record added".

### An invalid device ID in server.db

An ID in `client_devices` that fails the ID format, an empty one included, can't name any device, in any copy
of `signet.db`. Only damage or a hand edit puts one there. The server replaces it with
a new ID, and the client saves. The new device is labelled "device record added".

- **Only an ID that was read and fails the format check.** A read error replaces
  nothing. A well-formed ID that `signet.db` lacks is put back under the same ID.
- **The update names the old value**, in the transaction that read it. So two saves at
  once end with one new ID, and a good row is never overwritten.
- **On a permitted write or an approval**, like the put-back, never at start.
- **It is logged** with the signet's slug and the new ID. The line says the old ID was
  invalid and doesn't print it.

### Who may write doesn't change

The code runs after authentication and after the write check, as `author` does today:

- **Most write tools, `droid_report` and `proposal_decide`:** `dispatch` checks write
  access and the droid's role first, and holds the signet's lock (`s.mu`) throughout.
- **`attachment_save`:** checks both at its top, and takes the lock before `author`.
- **`chaincode_capture`:** checks both at its top. It holds the lock for `author` only
  and checks authorship after releasing it; both move under the lock.
- **OAuth approval:** takes the lock itself. It records a device for a read-only client
  too, as today. A device row grants nothing. Approving a client again also puts a
  missing device back.

### Errors

One shared function replaces the two refusals repeated in five places. "Nothing was
saved" is true of all of these, so `write_may_have_occurred` is false.

- **Lock timeout, on either database:** `store.busy`, `retryable: true`. The message
  calls it a lock timeout, says which database, and says to retry with the same
  `request_id`. `store.busy` is the code saves already use for this. The wait is 1 s
  for each database, as today.
- **Any other failure,** such as a full disk or changed database files:
  `store.unavailable`, `retryable: true`. It says to retry with the same `request_id`,
  and to look at `signet_status` if that keeps failing. The server's log has the cause.
- **A device record with a blank label:** `client.unenrolled`, not retryable, and the
  code's only use.

**No normal use of Mandalore leads to `client.unenrolled` any more.** Tried on a
synthetic `signet.db` with plain SQL, except the last part of the first point, which
was read in the code:

- Changing, deleting or replacing a device is refused by triggers, and a label that is
  NULL or a blob by the table. Enrolment and 2.x migration refuse a blank label.
- What did get in was a new row with a blank label, inserted by another program, and a
  label blanked after dropping the trigger. Both give `client.unenrolled` today, and
  the first was then reported by the `database check`.
- Putting back a copy from before the edit fixed it. If that copy also predates the
  enrolment, the put-back above covers it.

So the code stays for this case alone, as one branch with no repair. Its message says
that the device record in `signet.db` is damaged, that another program must have
changed it, and that the owner should keep the current file and restore a `signet.db`
from before that change, even if it has fewer saves. Otherwise the "more saves" rule
below leads back to the damaged file. Saves made since that copy are only in the file
it replaces. `docs/server.md` says the same.

`memory_withdraw` and `memory_restore` answer a held lock with `store.busy` but
`retryable: false`, for an enrolled client too. They get `retryable: true`, and nothing
else about that answer changes. It comes from `internal/api/visibility.go`, which
`mandalore call` also uses for the same two operations, so the flag changes there too.
It is right there as well: the lock is taken before anything is written, and the
command's other writes already say `true`.

One avoidable cause goes away. A label over 256 bytes is refused, and a client on a
very long host name can reach that, so it could never save. The host is now
shortened to fit, keeping its rightmost part, as the harness name already does. The
put-back label is 11 bytes longer than the first one, so both are tested at the limit.

## Files that change

- **The shared function, the enrolment order and the label**:
  `internal/server/signet.go`.
- **Its callers**: `tools3.go`, `droid.go`, `chaincodes.go` and `items4.go` in
  `internal/server`.
- **The typed error and an insert that takes the ID**: `internal/memory/service.go`
  and `sqlite.go`.
- **The retry flag of a withdraw or restore**: `internal/api/visibility.go`.
- **Tests**: new `internal/server/enrol_test.go`, additions to `internal/memory` and
  `internal/api`, and the comment in `last_write_test.go` that says such a client
  can't save any more.
- **Race steps**: `bin/ci`. On #510's receipt the last `internal/server` step took
  323 s, against the 333 s that leaves room for a loaded machine. It is split at
  `^TestR` (67 tests). The new tests first ran in `^Test[D-K]` as `TestEnrol…` and took
  it to 368 s, so they are named `TestUnenrolled…` and run in the last step, which the
  split left at 111 s. It then took 254 s, and `^Test[D-K]` 223 s.
- **`docs/server.md`**:
  - the save errors: add `client.unenrolled` and `store.unavailable`, and say that
    `store.busy` covers recording a device;
  - "Writes": the 1 s wait also covers `server.db` on a client's first save;
  - a damaged device record: the restore advice above, and how to pick the copy, by
    `last_ok_at` of the `database check`, since that check can notice the damage about
    a day late;
  - signet slugs: under a slug used before, the old signet's clients can use the new
    one. An OAuth client's grant is kept by slug, and the local client's access comes
    from `loopback-trust` and `local_scope`, which cover every signet served. A
    slug never used before keeps the OAuth clients out until they are approved for it;
  - "Who wrote it": when a device is put back, and its label;
  - `backup restore`: after an older `signet.db`, clients save again by themselves;
  - "A signet.db older than the last write served": the sentence that such a client is
    refused goes;
  - the restore steps, below.
- **Other docs**: the error table in `docs/interface.md` (it lacks
  `client.unenrolled`), the `client_devices` comment in
  `docs/design/3.0/04-server-state.md`, and the lesson and step times in
  `docs/repository.md`. `docs/releases/unreleased.md` gets the change, and the rollback
  cost with its remedy. The release notes don't say today that these saves are refused,
  so nothing there needs correcting. #502's plan stays as its record.

### The restore steps

Two places in `docs/server.md` change, for `signet.db` only:

- **Step 2 of the refused-start steps** opens with "use the one with the newest
  saves", which reads as the opposite of its own rule. It will open with the rule: use
  the file with more of your saves that passes the integrity check, even if another
  has a newer time.
- **"Compare it"** points only to the command and to steps 3 and 4, so its reader misses
  the rule and the warning about copies. It will give both: stop the server, then copy
  each `.db` with its own `-wal`, which for a file moved aside is the one moved with it.
  Run the command on the copies and never on the originals, since opening a file applies
  its `-wal`. Then use the file with more saves. The others are kept, as they can hold
  saves the chosen one lacks.

The `server.db` rule stays: more isn't better there, because a revoked client is a
deleted row.

## Order of work

1. Failing tests: a restored older copy with a local and an OAuth client, a lost
   enrolment, and a held lock on each database.
2. The typed error and the insert in `internal/memory`.
3. The shared function, the new order, the label and the errors; then the callers.
4. The access, once-only and failure tests, then the planted breaks.
5. The docs, and the written restore steps tried as written.
6. The race steps, from measured times.

## Risks

- **Access widening** is the worst outcome. Nothing here reads or writes a grant, a
  token or a role, and each case in criterion 3 gets a test.
- **A read error taken as a missing device** would add a needless row or hide a fault.
  Only the typed error leads to the insert, and a test makes the lookup fail.
- **A slug reused for a new signet** finds the old signet's rows in `client_devices`.
  Those clients' saves are refused today, by accident; now their devices are added to
  the new signet. Their access there is what it was: an OAuth client's grant is kept by
  slug, and the local client's comes from `loopback-trust` and `local_scope`.
- **A save already in flight when its client is revoked** goes through on main, because
  the token is checked when the request's headers arrive. One from a client whose device
  is missing is refused today, and will now go through like the rest. The rule itself
  doesn't change.
- **The wait under the signet's lock doesn't grow:** a new client's first save can wait
  1 s for each database, then 1 s for the save, as today.
- **Two copies of a signet** can hold one device ID with two labels. Nothing merges
  signets, so they never meet.

## Proof

Through a started server, saving over MCP, on synthetic signets.

- **Criterion 1:** put back a copy from before the enrolment, start, save. The save
  succeeds, and its write names the client's device ID and label. For a local client
  and an OAuth client.
- **Criterion 2:** the same with the enrolment alone lost. The start itself adds no
  write, and #502's notice still shows.
- **Criterion 3**, each with a copy from before and from after the change where that
  differs: a revoked client, a revoked installation, an expired token, a client limited
  to reading, and a droid calling a tool it may not use. Each is refused as before, and
  `signet.db` gains no device. Passing before the change too, these guard it.
- **Criterion 4:** existing devices and records are identical before and after. Three
  restarts, two saves at once and two write tools at once leave one device. So does a
  failure at each step of a new enrolment, then a retry, with and without a restart.
  The newer file put back needs no new device.
- **Criterion 5:** a blank label, a failing read and a failing write each give their own
  code, flags and text, and a copy from before the damage works again. A client with a
  very long host name can save, with the first label and the put-back one.
- **An invalid device ID**, malformed or empty: the client saves under a new ID, with one device and one row
  after two saves at once and a restart. The log line doesn't hold the old value. A
  start alone, a read-only client and a failed read replace nothing.
- **Criterion 6:** another process holds the write lock, on `signet.db` and then on
  `server.db`, during a first save and, for `signet.db`, while a device is put back.
  Each gives `store.busy`, retryable, with no write; the same `request_id` saves once
  the lock is free. The boards took #404's flaky test, `TestPuckPageLiveUpdatesOnRecordSave`,
  with them, so this test runs 50 times in a row instead.
- **Withdraw and restore**, for an enrolled client behind a held lock: `store.busy` with
  `retryable: true`, over MCP and through `mandalore call`.
- **Every write path** (`memory_save`, `droid_report`, `proposal_decide`,
  `attachment_save`, `chaincode_capture`) puts a missing device back and reports a held
  lock the same way.
- **Criterion 7:** the written steps are followed on a file in use with 7 saves and the
  newer time, and an older one with 10. They must lead to the 10. Tried with the older
  file restored from a backup, and with it moved aside beside its own `-wal`: without
  that `-wal`, the plan review saw it show 5 saves. A test runs the documented command
  on both.
- **Planted breaks**, one at a time:
  1. enrol again on each start;
  2. let two saves at once enrol twice;
  3. use a new ID where the old one should return;
  4. take any read error for a missing device;
  5. enrol before the access and role checks, in `dispatch`, `attachment_save` and
     `chaincode_capture` each;
  6. overwrite an existing device's label or time;
  7. answer a lock timeout with `retryable: false`, for withdraw and restore too;
  8. answer a lock timeout with `client.unenrolled`, for each database;
  9. let a new ID overwrite an existing `client_devices` row;
  10. say "approved" in the label of a device put back;
  11. write the two databases in main's order;
  12. replace a well-formed ID, or replace one after a read error;
  13. leave the old value out of the replacing update;
  14. put devices back, or replace IDs, at start.
- **By hand, on the real binary:** the restore with a local client, then 4.1.0 on the
  result. The verifier repeats the restore and one held lock.

## Rollback

Revert the merge. No schema changes, and a device put back is an ordinary row that
older versions read.

One case is worse after a rollback: a new client whose first save stopped between the
two databases has a row naming a missing device, and an older version refuses it with
`client.unenrolled`. One save on this version before rolling back completes it.
`docs/releases/unreleased.md` says both.
