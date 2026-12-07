# Plan: revert a link job and offer its records again at once

## Issue

Refs #410. An opt-in requeue on `memory_link`'s `withdraw_job` and on
`mandalore upkeep revert` withdraws a link job's links as 3.3.0 does and
then frees the job's records for the next link job, with no rest and no
failure hold-back; released as 3.3.1.

### Rules (the requester's rulings, final)

1. **Which records.** A requeue frees the job's served records
   (`outcome.served[].record_id`, which includes every checked record)
   and both ends of every link the job applied, withdrawn by this call or
   before. Unlinked candidates (`served[].candidates`) are not freed.
2. **Cutoff, not deletion.** A requeue at time T ignores, for those
   records, every rest and every failed link job dated at or before T,
   whichever job caused it: checked rests (the job's `finished_at`),
   withdrawal rests (the entry's `at`) and failures (the failed job's
   `finished_at`). Rests and failures after T count as in 3.3.0. Nothing
   is deleted or rewritten.
3. **Eligible, not packed.** Each freed record that is still linkable and
   unlinked is eligible in the next queue run, oldest first; they need
   not fit in one job. A freed record that has another link, was
   withdrawn, is in a conflict or is in an open job is not offered, as
   in 3.3.0.
4. **Several jobs.** `upkeep revert --requeue` takes several job IDs, not
   `--all-link-jobs-before`.

## Files that change

- `internal/memory/link_job.go`: `withdrawJobLinks` takes `requeue`.
  With it, the call withdraws the job's current links as today, writes
  no withdrawal rest, and sets the row's `inputs.requeued` to the
  call's time (Unix nanoseconds), in the same transaction, even when
  nothing is left to withdraw (an already-reverted or a failed job). A
  job that has a marker keeps it: a later requeue writes nothing. The receipt
  gains `requeued: true` (omitted when false). The idempotency digest's
  arguments gain `"requeue"` only when it is true, so every 3.3.0 key
  keeps its digest. `WithdrawJobLinks` and its idempotent twin gain the
  flag; callers pass `false` except the new paths.
- `internal/droid/link.go`: `readLinkState` first reads a reset time per
  record: for each link job row whose `inputs.requeued` is set, its time
  applied to its `outcome.served[].record_id` and to both ends (from
  `record_links`) of every ID in `outcome.links` whose write names the
  job, as withdrawal's own read does. It then
  skips any checked rest, withdrawal rest or failed job dated at or
  before a record's reset. Hold-back counts only the failures after it
  (the 2-failure count and the 7-day window are otherwise unchanged).
  `revertLinks` and `Revert` take the flag; a requeue of a non-link job
  is refused before any write.
- `internal/api/remember.go`, `internal/server/links.go`: `requeue` on
  `memory_link` (with `withdraw_job` only; with any other form it is
  `input.invalid`), its jsonschema text, and `WithdrawJobText`.
- `cmd/mandalore/serve.go`: `upkeep revert --requeue JOB...`. Without
  `--requeue` the command and its output are unchanged and still take
  exactly one ID.
- `internal/server/droid.go`: `RevertJob` takes the flag and the IDs.
- Docs: `docs/server.md` (link jobs, Undo: requeue and the cutoff rule
  beside `withdraw_job`; the CLI line), `docs/interface.md`'s
  `memory_link` row, `docs/design/3.0/11-droid.md`, release notes
  `docs/releases/3.3.1.md`, `VERSION` to 3.3.1, and two corrections in
  `docs/releases/3.3.0.md` from #409's review (the race step had reached
  516–523 s, not 542 s; round 1's figures were a range, not a median).
  Repository lessons go in `docs/repository.md`.
- The Creed is unchanged. Its sentence ("aren't offered again for 30
  days unless they change") still describes the default; requeue is an
  owner's choice the tool's own description covers, and no duty changes,
  so `creed.Version` and `dutiesByVersion` stay.

## Where the requeue marker lives (lead's question c)

In `inputs.requeued`, one time, beside `inputs.withdrawn`.
3.3.0 keeps a finished job's history in its small `inputs` because
`state`, `finished_at` and `outcome` sit after it (code review M1 of
#407); the marker is a few bytes and keeps every row on its first page.
The issue's "the job's outcome says it was requeued" is met by this
row field: `signet_status` and the queue both read it from the row after
a restart. Only rows with a marker have their `outcome` read for the
reset, so the cost grows with requeued jobs, not with all history.

## Several jobs (lead's question f)

- IDs run in the order given. Before any write, each ID is read and must
  be a reported link job (exists, type `link`, not queued or leased);
  any bad ID refuses the whole call with nothing written, naming it.
- Then one `withdrawJobLinks` per ID, each its own transaction (atomic
  per job). A failure mid-list (for example `store.busy`) stops there:
  the output is a failure (`upkeep.revert_failed`, exit 1) whose message
  names the jobs already reverted and requeued, the one that failed and
  the ones not attempted, with a command naming only the failed and
  not-attempted IDs. Rerunning the whole command is still safe: a done
  job reports its links as already withdrawn and keeps its first
  marker, so its cutoff never moves.
- A duplicate ID runs once, at its first place.
- Success (exit 0) returns `{jobs: [{job_id, fixes, requeued: true}],
  notice}`. The CLI has no request keys, as today; `memory_link` keeps
  its `request_id` idempotency per job.

## Order of work

1. Store: `withdrawJobLinks` requeue, marker, receipt, digest; memory
   tests.
2. Rule: `readLinkState` reset time; droid tests for each rule above.
3. Surfaces: `memory_link` field, `upkeep revert --requeue JOB...`,
   `RevertJob`; one server test and CLI tests.
4. Cost measurement and its `bin/ci` guard.
5. Docs, release notes, `VERSION`, repository lessons; `bin/ci`.

## Risks

- **Freeing more than asked.** Requeue only skips rests and failures;
  the link withdrawal is 3.3.0's code, filtered on the job's write, so
  no other link is touched. Tests prove records outside the freed set
  keep their rests.
- **Default behaviour drifts.** No marker means no reset, so every
  existing rule reads as before; the existing link tests run unchanged,
  and a test compares the default path's stored rows with 3.3.0's shape.
- **History read cost.** One more read in `readLinkState`, which runs
  under the signet lock in the queue's insert and in `signet_status`.
  Measured as below; `TestLinkHistoryKeepsTheLockShort` must still pass.
- **Race-step budget.** `internal/server`'s two race halves are near
  257 s each of 600. New rule tests go in `internal/droid` and
  `internal/memory`; `internal/server` gets one small test (the MCP
  field through a server that isn't started) and `cmd/mandalore` the CLI
  tests. The receipt states the halves' times.

## Proof

- **Default unchanged (acceptance 1).** Existing link and revert tests
  pass untouched; a withdrawal without requeue writes the same
  `inputs.withdrawn` entry and no `requeued` key.
- **Requeue (acceptance 2),** in `internal/droid`, on jobs made by the
  real queue, claim and report code and compacted as 3.3.0 compacts
  them:
  - every link the job applied is withdrawn and no other (an agent's
    link with the same ends survives);
  - checked and unchecked served records and the far ends of its links
    are all queued in the next queue run, oldest first, across as many
    jobs as they need, and `link_records_held_back` counts none;
  - a record rested by a different, non-requeued job (checked, and
    withdrawal-rested) and a record with 2 failed jobs, one of them
    another job's, are freed; a rest or failure dated after the requeue
    holds the record again;
  - unlinked candidates, a far end with another link and a record
    withdrawn since stay out;
  - requeue on an already-withdrawn job (3.3.0 revert first) and on a
    failed job writes the marker and frees the records, including the
    ends of links withdrawn earlier.
- **Restart (acceptance 3).** The service is closed and reopened from
  the same database between the requeue and the queue run.
- **Several jobs (acceptance 4).** Three jobs in one CLI call; a bad ID
  mid-list writes nothing; a failure injected on the second job leaves
  the first done and the third untouched.
- **Surfaces.** `memory_link` `{withdraw_job, requeue: true}` over MCP;
  `requeue` alone or with `withdraw` is `input.invalid`; a repeated
  `request_id` with and without requeue is `ErrRequestMismatch`.
- **Cost.** With 8,000 finished link jobs made by the real queue, claim,
  report, lease expiry and withdraw code (one in ten failed), time
  `readLinkState` and `signet_status` with 0, 100 and 1,000 requeued
  jobs (`TestRequeueHistoryTimes`, `MANDALORE_LINK_TIMING=1`); the
  figures go in the PR. A guard in `internal/server`, `plainBuildOnly`
  and in `bin/ci`'s plain step beside `TestLinkHistoryKeepsTheLockShort`
  (`TestRequeueCostGrowsOnlyWithRequeuedJobs`), builds 400 jobs the same
  way and asserts ratios: 50 requeued at most double the read, and the
  next 50 cost at most twice the first 50.
- `bin/ci` with `CLAUDE_CONFIG_DIR` unset; `govulncheck`; `bin/sdlc
  check`.

## Rollback

Install 3.3.0. It ignores `inputs.requeued`, so records a requeue freed
are rested and held back again by the earlier rests and failures (the
marker is appended, nothing was deleted), which is the safe direction.
Requeue's own withdrawals wrote no rest entry, so 3.3.0 doesn't rest
their ends for that call; a 3.3.0 `withdraw_job` repeats nothing (the
links are already withdrawn). No schema step and no state-file field.

## Plan review (folded)

The [plan review](https://github.com/acoz-labs/mandalore/pull/411#issuecomment-7494070359)
passed with eight lows, folded as follows.

- **L1.** A job's first requeue sets its cutoff; a later one writes
  nothing (the lead's preference). A mid-list failure prints the
  not-attempted IDs and a command naming only the IDs left.
- **L2.** A requeue with nothing to withdraw records no writes row: it
  sets the marker straight on the job row, as a report's update does,
  with the time a write would have had. When it withdraws links, the
  marker equals that write's time. Tests run the database check after
  both kinds.
- **L3.** The guard compares requeued counts over one history and runs
  in `bin/ci`'s plain step (Proof, Cost). It holds 400 jobs, not
  1,000: the real-path build commits on every claim, report and expiry
  and took 87 s for 1,000 jobs.
- **L4.** The reset read joins `writes` on the job's ID, as `jobLinks`
  does.
- **L5.** The proof's "stay out" case includes a conflicted record.
- **L6.** `requeue` is a pointer: `false` or `true` with any form other
  than `withdraw_job` is `input.invalid`; `requeue: false` with
  `withdraw_job` is the default.
- **L7.** The cutoff is the requeue write's wall-clock time; checked
  rests and failures are dated by the droid code's `now`. Production
  reads one clock. The tests run the droid's clock hours behind the wall
  clock before the requeue and a minute ahead after it, so every date
  comes from the real path.
- **L8.** A duplicate ID runs once.

Departures from the plan above: the marker is one time, not a list (L1
makes a second entry impossible); the CLI's success output is `{jobs:
[{job_id, fixes, requeued}], notice}`; the guard's sizes follow L3.

## Self-review (folded before code review)

A fresh-context review of the diff against `REVIEW.md` (every pass, with
the security pass for stored data) found two mediums and five lows, all
fixed in this push:

- A failure after the cutoff wasn't tested: `TestRequeueOfAFailedJob`
  now fails the freed records once after the requeue (not held back:
  the earlier failures don't count) and again (held back).
- The cost helper picked jobs already requeued, so the guard measured 75
  where it said 100; it now skips marked jobs and asserts the count, and
  the figures were remeasured.
- `upkeep revert A B` without `--requeue` again gives 3.3.0's usage
  message before loading the configuration.
- The rule's scans read times as nullable, as 3.3.0's did.
- A planted link of another job in a requeued job's outcome keeps its
  ends rested (`TestRequeueAfterARevert`), which fails without the
  `writes.job_id` join.
- `internal/api`'s `memory_link` refuses `requeue` with every other form.
- The docs say any read-write agent can requeue, as it can
  `withdraw_job`, and that repeated requeues pass the hold-back.
