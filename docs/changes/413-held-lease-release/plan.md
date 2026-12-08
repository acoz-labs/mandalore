# Plan: a claim keeps to its types, and a droid can give a job back

## Issue

Refs #413. On 3.3.1 a droid that holds a lease gets that job back from
any `droid_claim`, even one whose `types` leave its type out, so a
runner that claims per job group can block one group on another's job
for a whole lease. This change makes a claim with `types` return only
jobs of those types, and adds a way to give a leased job back at once.
It ships as 3.3.2 (`VERSION` and release notes in this PR). How the
runner orders job groups, and why the `organisation-audit` reports were
refused, are out of scope.

## Decisions

1. **A held lease of another type is left alone; the claim goes ahead
   from the listed types.** `Claim` first looks for a lease this droid
   holds on one of the listed types and returns it unchanged, as today.
   With none, it leases the oldest queued job of the listed types, even
   while the droid holds a lease on another type.
   - Why not refuse: a 3.3.1 runner never gives a job back, so a refusal
     would leave its link process blocked for the rest of the lease,
     which is the incident itself. Leaving the lease alone fixes the
     incident for runners already deployed, with no runner change, and
     fits a runner that runs one process per job group.
   - What it changes: one droid installation may now hold several
     leases, at most one per job type. A claim leases a new job only when
     the droid holds none of the listed types, and the new job is of a
     listed type, so a second lease of one type can't arise. With six
     types, a droid holds at most six. The design note's "one droid
     holds at most one job at a time" becomes "at most one per type".
   - When the droid holds leases on more than one listed type, the claim
     returns the one whose lease ends first (ties by job ID), so the
     answer is deterministic.
   - Without `types`, the list is every type, as today, so the held job
     comes back whatever its type: the 3.3.1 behaviour. On 3.3.1 a droid
     could hold only one lease, so "the first to end" picks that one.
   - Expiry runs first in the claim's transaction, as today, so a lapsed
     lease never comes back as held.
   - `types` is validated before the held lookup: on 3.3.1 a claim of
     `["no-such-type"]` returned the held job; now it is `input.invalid`
     whatever the droid holds (the requester accepted this).
   - A droid is an installation, not a process: a runner's upkeep and
     link processes share one installation key, which is why the held
     lookup caught the link process. Reports are unchanged: each already
     checks the named job's own lease.
   - The requester ruled for this option.
2. **Release is a flag on `droid_report`: `{job_id, release: true}`.**
   A new tool would change the tool list and the Creed's calls, raising
   `creed.Version` and making every fitted harness refit (#407's
   decision 3 weighed the same choice for `withdraw_job`). A report
   already carries the job ID, the droid's own lease check and its error
   codes. With `release: true`, `actions` must be empty or omitted;
   anything else is `input.invalid` with nothing changed.
   - Release ends the lease at once (`leased_by` and `lease_until`
     cleared) in one transaction, checked against this droid's lease as
     a report is. Nothing is applied and the job isn't `done`, so it is
     not a success: a link job's records are not marked checked and get
     no rest.
   - The job goes back to `queued` with its place (its `created_at`), so
     it can be claimed again at once, by this droid or another. A runner
     that can't do it and keeps releasing burns its leases in seconds
     rather than at one per 20 minutes. The requester ruled for this:
     no skip window for the releasing droid.
   - The state stays one of the existing values (`queued`, `failed`):
     `droid_jobs.state` has a CHECK constraint, so a new state such as
     `released` would be a schema change that blocks rollback.
   - The result is `{job_id, released: true, state}`, where `state` is
     `queued` or `failed`.
   - The Creed is unchanged: no duty or call changes, and each tool's
     own description carries the rule (decision 5).
3. **Count and limit: the job's existing lease count, limit 3
   (`MaxLeases`).** A claim already adds one to `lease_count`; a release
   adds nothing more but ends that lease. A job whose `lease_count` has
   reached 3 when it is released fails, exactly as a third lapsed lease
   fails it today. Releases and lapses mix: two lapses and a release, or
   three releases, end the same way. No new column.
   - **Its failure is the lapse's failure.** One SQL expression,
     shared with `expire`, sets `state = 'failed'`, `finished_at`, and
     the outcome; for a link job it compacts in the same statement
     (`served` kept in the outcome, `inputs` set to `{}`), as #407's
     code review M1 requires of every finished link job. Only the
     outcome's `failed` text differs: `"released on its third lease"`,
     so the owner can tell the two causes apart.
   - **It counts as one of the 2 failures in the link hold-back, and
     should.** The hold-back reads every `failed` link job's `served`
     records, whatever ended it. A link job a droid always releases would
     otherwise put the same records into a new job at every queue run
     and loop forever, three claims at a time; counting it gives the
     loop the same bound as a droid that never reports: after 2 failed
     jobs a record is held back for 7 days, and `link_records_held_back`
     counts it. A release before the third lease fails nothing and holds
     nothing back. A runner that releases on shutdown spends a lease, as
     the same shutdown without a release spends one when the lease
     lapses on 3.3.1, so releasing is never costlier than not; it only
     frees the job sooner. Because the failure writes `served`, #410's
     requeue frees a job failed by release as it frees a lapsed one. The
     requester ruled for both.
   - **A failed job and upkeep's next job of its type:** decision 6.
   - A released-but-queued link job keeps its full input (it isn't
     finished, so it isn't compacted), as a lapsed one does today.
   - Health's failed-jobs message becomes "not reported in three leases,
     or released on the third". No code matches either `failed` text
     (`failed_last_week` and the unclaimed count read `state`,
     `lease_count` and times), so 3.3.1 reads the new text without
     effect.
4. **Who may release; errors.** Only the droid holding the job's current
   lease. Every refusal changes nothing.

   | Caller or state | Code | From |
   |---|---|---|
   | An agent (not a droid) calls `droid_report` | `access.denied` | the call path, as today |
   | A read-only droid | `access.denied` ("This client is read-only.") | the call path, as today; the tool isn't listed for it either |
   | Another droid's lease | `droid.not_leased` | `droid.Release`, as a report |
   | This droid's lease has ended, or the job lapsed and went back to the queue or to another droid | `droid.not_leased` | the same; expiry runs first, so a lease past `lease_until` is never released |
   | The job is queued, done or failed, or unknown | `droid.not_leased` | the same |
   | This droid's lease is past `lease_until` but not yet swept | `droid.not_leased` | the same: `Release` runs `expire` first in its transaction, and the job goes back to the queue or fails as today |
   | `release: true` with actions, or no `job_id` | `input.invalid` | input decoding |

   The check and the update are one `Batch` under the store's writer
   lock, inside `dispatch`'s signet lock, so a release is serialised
   with every claim, report and sweep.

   A retried release after a lost response gets `droid.not_leased`; the
   tool description says that means the job is no longer this droid's.
   A runner that never sends `release` (3.3.1's) sees no difference
   apart from decision 1.

5. **Tool descriptions** (`internal/server/tools.go` and the schema
   text):
   - `droid_claim`: "Claim one upkeep job (the droid only) of the types
     named, or of every type when `types` is omitted: its type, bounty,
     inputs, instructions, allowed actions and limits, leased for 20
     minutes. Leases belong to this installation, not to one process:
     every process using its token shares them. If the installation
     already holds a lease on one of those types, that job comes back
     with its lease unchanged; a lease on a type not named is left alone
     and doesn't stop this claim. Do the job by
     reading with get, search and bounty_prime, then report it with
     droid_report, or give it back with droid_report's release; write
     nothing else. No job queued returns job null."
   - `droid_report`: the current text, plus "With release: true and no
     actions, it gives the job back instead: the lease ends at once,
     nothing is applied, and the job returns to the queue for any droid
     to claim. Any process of this installation may release its job.
     Each lease counts, released or lapsed; a job released on its third
     lease fails. A job no longer leased to this installation returns
     droid.not_leased."
   - `ClaimInput.types`: "The job types this droid handles; omitted
     means every type this server runs. A claim returns only these
     types."
   - `ReportInput.release`: "Give the job back unfinished, with no
     actions."

6. **A failed job re-arms its trigger, at most once a day (plan review
   M1; the requester ruled for option (a)).** Today `tidy`,
   `bounty-upkeep` and `probe-questions` give up their trigger as soon
   as they queue a job, whatever becomes of it: a failed tidy is queued
   again only after a new write to its bounty, a failed bounty-upkeep
   only after 5 more journal entries, a failed probe-questions job's
   records only when they change. Lapse failures do this already;
   release makes failures fast and frequent. The `organisation-audit`
   and `findability` jobs already follow the clock and need nothing
   (their cadence reads the newest job's `created_at` whatever its
   state, and `Enqueue` declines only while a job is open). Link records
   follow the hold-back of decision 3.
   - **The rule.** A trigger stays armed until a job queued from it
     finishes `done`. A job that fails, by release or by lapse alike,
     gives its trigger back, but no sooner than 24 hours after it
     failed. A job that always fails is so tried at most once a day
     per bounty (tidy, bounty-upkeep) or once a day signet-wide
     (probe-questions), not on every upkeep pass. A `done` job drops
     its trigger as today, whatever it reported.
   - **The failure time** is the job's existing `finished_at`, which
     both the lapse and the release failure set in the statement that
     fails it. No new column, state or table: no schema change. The
     schema's unused `expired` state stays unused.
   - **tidy** is read from the database: "tidied since" counts only the
     bounty's tidy jobs that aren't `failed` (done or still open), so a
     failed one no longer clears the trigger. The 24-hour guard reads
     `max(finished_at)` of the bounty's failed tidy jobs. A restart
     rescans every write and comes to the same answer.
   - **bounty-upkeep and probe-questions** keep, in memory beside the
     triggers, what each queued job took (a bounty's journal entry
     times; probe records with their revision row and time), keyed by
     job ID. Each upkeep pass reads those jobs' `state` and
     `finished_at` by primary key: `done` drops the entry, `failed`
     hands its entries or records back to the trigger once
     `finished_at` is 24 hours old, and an open job waits. Given back,
     they pass the existing checks again: entries older than the
     bounty's newest state record drop out, and a record whose current
     probes are newer than its change is skipped. These two triggers
     were already rebuilt from scratch at every restart (the scan reads
     every write again), so a restart already re-armed them on 3.3.1.
     The 24-hour guard therefore also reads `max(finished_at)` of the
     type's failed jobs for that scope from the database, so a restart
     inside the 24 hours doesn't skip it.
   - The guard holds the type and scope, not only the given-back part:
     new writes within 24 hours of a failure also wait out the rest of
     those hours. Their own cadence (24 hours from the newest job's
     creation) already holds them for nearly as long, since a job fails
     at most an hour after it was created.
   - Each pass reads only the jobs it holds in memory and one
     `max(finished_at)` per due type and scope, both by `droid_jobs`'
     key or the small set of jobs of that type; `droid_jobs` has no
     other index, and history reads stay on each row's first page
     because the columns read come before `inputs`' bulk or are small.
     (Measured in the PR if the read shows in the upkeep pass.)
   - **The lapse change goes in the release notes:** on 3.3.1 a tidy,
     bounty-upkeep or probe-questions job that failed after three lapsed
     leases was not tried again until new writes; on 3.3.2 it is tried
     again 24 hours after it failed.

## Files that change

- `internal/droid/droid.go`: `Claim` (held lease filtered by the listed
  types, first to end; type check moved before the held lookup so an
  unknown type is refused either way); new `Release(m, droid, jobID,
  now) (Released, error)`; the finishing expression shared by `expire`
  and `Release`; the `failed` texts; `Triggers.Queue` and its state
  (decision 6), the only change outside the claim and release path,
  ruled by the requester; the comment on `Backlog.Failed`.
- `internal/server/droid.go`, `internal/server/tools.go`: `release` on
  `ReportInput`, `droidReport` sends it to `droid.Release`, the
  descriptions above.
- `internal/server/upkeep.go`: the failed-jobs message.
- Tests (below), and `bin/ci`'s plain step pattern for the one server
  test. `TestQueueAndLeases` gains the per-type cases; none of its
  assertions contradicts them (it never claims across types). The 3.2
  golden (`unchanged-from-3.2.golden`) stays byte-identical: its claims
  name their type while holding nothing else, and no report it records
  sends `release`.
- Docs: `docs/design/3.0/01-data-model.md` (the `lease_count` comment:
  failed after three leases, lapsed or released), `docs/server.md`
  (droid section: leases per installation and type, release, failed
  jobs tried again after 24 hours),
  `docs/interface.md` (the `droid_report` row and `droid.not_leased`),
  `docs/design/3.0/11-droid.md` (lease rule, the first-jobs triggers
  after a failure; build decisions for #413),
  `docs/design/3.0/05-mcp-surface.md` if it describes the lease, release
  notes `docs/releases/3.3.2.md` (in plain words: claims keep to their
  types, release, failed jobs tried again after 24 hours, which changes
  lapse failures too, and that a claim naming an unknown type is now
  refused while a lease is held, where 3.3.1 returned the held job),
  `VERSION` 3.3.2, and the version
  pointers 3.3.1 changed (README, `docs/deployment.md`, `docs/setup.md`,
  and `docs/server.md`'s Docker tag);
  `bin/check-current-docs` must pass. Lessons go in
  `docs/repository.md`.
- No schema step, no state-file field, no Creed change.

Nothing outside the droid claim and release path changes.

## Order of work

1. This plan alone, as a draft PR.
2. A failing test for the incident: a droid holding an
   `organisation-audit` lease claims `{"types": ["link"]}` with a link
   job queued and gets the audit job (3.3.1's code).
3. `Claim`'s held-lease filter; the test passes.
4. `Release`, its shared failing expression, and droid tests.
5. Failed jobs re-arm their triggers (decision 6), tests first: a
   failed tidy is not queued again on 3.3.1's code.
6. The server flag, descriptions, the server test, the health message.
7. Docs, release notes, `VERSION`; `bin/ci`, `bin/sdlc check`,
   `govulncheck`; simplify; a fresh-context `REVIEW.md` pass; ready.

## Risks

- **A droid holds several leases.** Bounded at one per type. Nothing
  else reads `leased_by` as one per droid: the report checks the named
  job's lease, and health and `signet_status` count leased jobs, not
  droids (checked by grep over every `leased_by` reader).
- **A runner that releases and claims in a loop.** The released job is
  first in its queue again, so a runner that can't do it gets it back;
  its third release fails it. That is the issue's bound. For link jobs
  the hold-back then stops the records cycling.
- **Release races expiry or a report.** Both run in one `Batch` under
  the store's writer lock, and the release's `UPDATE` is conditioned on
  `state = 'leased' AND leased_by = ? AND lease_until > now`, so a lease
  that ended meanwhile changes nothing and is refused.
- **Race-step budget.** `internal/server`'s race run is at about 520 s of
  600 across its two halves. The new rules are tested in
  `internal/droid`, which runs in the general race step. `internal/server`
  gets one test, `TestDroidReleaseThroughTheCallPath`: it calls
  `g.call` directly on a server that isn't started (as
  `TestDroidRefusals` does), single-goroutine, so it starts with
  `plainBuildOnly(t)` and joins `bin/ci`'s plain-build pattern; it adds
  nothing to either race half. The receipt states both halves' times.

## Proof

All in `internal/droid` unless named, on jobs made by the real queue,
claim, report, release and expiry code, with an injected clock.

- **Point 1 (acceptance 1).** A droid holding an `organisation-audit`
  lease claims `{"types": ["link"]}` with a link job queued: it gets the
  link job, and the audit lease is untouched (same `lease_until`, same
  `lease_count`). A second identical claim returns the link job again. A
  claim of `["organisation-audit"]` returns the audit job. With nothing
  of the listed types queued, the claim returns no job, never the held
  one. With two held leases, a claim without `types` returns the one
  that ends first. An unknown type is refused while a lease is held.
- **Release (acceptance 2).** A released job is `queued`, claimable at
  once by the same droid and by another, with `lease_count` kept. Three
  claims each ended by release fail it on the third, with the outcome
  text above; a mix of two lapses and a release fails it the same way.
  A link job released to failure is compacted exactly as a lapsed one
  (same `served`, `inputs` `{}`), and a record in two such jobs is held
  back for 7 days and counted in `link_records_held_back`; a link job
  released once and then reported normally leaves its records checked;
  `RevertRequeue` (`upkeep revert --requeue`) of a link job failed by
  release frees its served records: they are offered in the next queue
  run, and the hold-back no longer counts that failure.
- **Failed jobs re-arm (decision 6),** through the real `Scan`,
  `Queue`, `Claim`, `Release` and expiry code, for each of `tidy`,
  `bounty-upkeep` and `probe-questions`:
  - a job failed by release, and one failed by three lapses, is not
    queued again 23 h 59 min after it failed and is queued at 24 h,
    with the same bounty (tidy, bounty-upkeep) or records
    (probe-questions), with no new writes;
  - a `done` job drops its trigger as today: nothing is queued at 25 h
    or 49 h with no new writes;
  - a fresh `Triggers` (a restart) one hour after the failure queues
    nothing until 24 h;
  - given-back bounty-upkeep entries older than a state record written
    meanwhile drop out, and given-back probe records that got probes
    meanwhile are skipped.
  An `organisation-audit` job failed by release is followed by a fresh
  audit `AuditEvery` after the failed one's creation, not before; and a
  link job failed by release counts in `link_records_held_back` (ruling
  3).
- **Refusals.** Another droid's lease, a lease past `lease_until`, a
  queued, done, failed or unknown job: `ErrNotLeased`, with the row
  unchanged.
- **Through the server** (`TestDroidReleaseThroughTheCallPath`, plain
  step): the codes in decision 4's table for an agent, a read-only droid,
  another droid, `release` with actions; a release's result; and the
  incident through `droid_claim`. Its link job is built by the claim's
  own pre-claim build (`beforeClaim`, which `call` runs before the
  signet lock), not seeded into `droid_jobs`: no link job queued,
  unlinked records saved, the installation holds an
  `organisation-audit` lease, and `{"types": ["link"]}` builds and
  returns a link job. That build runs on a server that isn't started:
  it needs only a droid client with write access, and its yield to
  prompt lookups returns at once with none in flight.
- **Unchanged for 3.3.1 runners (acceptance 3).** The existing droid and
  server droid tests and the 3.2 golden pass untouched; a claim without
  `types` while holding a lease returns it with its lease unchanged; a
  runner that never releases sees its jobs lapse and fail after three
  leases, as on 3.3.1.
- **No schema change (acceptance 4).** No step is added; the schema
  tests are untouched.
- `bin/ci` with the race halves' times, `bin/sdlc check`, `govulncheck`,
  `bin/check-current-docs`; logs kept outside the repository.

## Rollback

Install 3.3.1. There is no schema step and no new column or field:
release writes only `state`, `leased_by`, `lease_until`, `finished_at`,
`outcome` and `inputs`, in shapes 3.3.1 itself writes. What 3.3.1 does
with what 3.3.2 left:

- **A released job** is an ordinary queued job with a lease count, as a
  lapsed one is; 3.3.1 claims it and counts its leases as before.
- **A job failed by release** is a failed job; only its `failed` text
  differs, which 3.3.1 doesn't read. Its link records count toward the
  hold-back on 3.3.1 too, since it reads every failed link job's
  `served`.
- **A droid holding several leases:** 3.3.1's claim returns one of them
  (any, whatever the types) as held, so the incident itself can recur:
  until the extra leases lapse, within 20 minutes, a claim may return a
  job of a type it didn't name, which that process can't report. Each
  of those lapses uses one of the job's 3 leases, so a job already on
  its third lease fails at that lapse. The release notes' rollback
  section says both.
- **Re-armed triggers:** they live only in memory, so nothing is left
  behind. 3.3.1 rebuilds its triggers at start from every write: a
  bounty whose newest tidy job failed is not tidied again until a new
  write (3.3.1's own rule), while bounty-upkeep entries and probe
  records come back on 3.3.1's cadence, as at any 3.3.1 restart.
  Failures go back to 3.3.1's behaviour.
- **A runner that sends `release`** gets `input.invalid` from 3.3.1 (an
  unknown field), with nothing changed, and its job lapses as on 3.3.1.

## Requester rulings

Relayed by the lead, final:

1. A held lease of another type is left alone; the claim goes ahead from
   the listed types (decision 1). Refusing an unknown type while a lease
   is held is fine.
2. Release is `droid_report {job_id, release: true}`, sharing
   `lease_count` with limit 3; a release on the third lease fails the
   job; no skip window (decisions 2 and 3). Condition: a job failed by
   release must not stop upkeep queueing a fresh job of its type on the
   normal schedule. It held only for the audit and findability jobs
   (plan review M1), hence ruling 4.
3. A release failure counts toward the 2-failure, 7-day hold-back, and
   #410's requeue can free it (decision 3).
4. Re-arm the tidy, bounty-upkeep and probe-questions triggers until a
   job finishes `done`, for release and lapse failures alike, no sooner
   than 24 hours after the failure; the lapse change goes in the release
   notes (decision 6).

## Reviewer prep, answered

1. Point 1's option, and whether it frees an unchanged 3.3.1 runner:
   decision 1.
2. The lease bound, which held job returns, no `types` unchanged, the
   design note and `TestQueueAndLeases`, reports unchanged: decision 1;
   Files that change.
3. `types` validated before the held lookup: decision 1.
4. The shared count and the release-then-claim loop: decisions 2 and 3.
5. A link job failed by release (`served`, compaction, hold-back,
   requeue, a release on shutdown): decision 3; Proof, Release.
6. The failure wording and what reads it: decision 3.
7. Who may release, in one transaction, each refusal tested: decision 4;
   Proof, Refusals and Through the server.
8. A flag on `droid_report`, refused with actions; the golden file and
   3.3.1's strict input: decision 2; Files that change; Rollback.
9. The Creed is unchanged, as no duty or call changes; the descriptions:
   decisions 2 and 5.
10. Rollback, including a droid holding several leases on 3.3.1:
    Rollback.
11. A lapsed lease not yet swept, and serialisation: decision 4.
12. Server tests, the claim-time link build, a runner that never
    releases, the plain step: Risks; Proof.

## Plan review, folded

The [plan review](https://github.com/acoz-labs/mandalore/pull/414#issuecomment-7499544584)
found one medium and six lows; no second round.

- **M1** (failed tidy, bounty-upkeep and probe-questions jobs drop their
  trigger): the requester ruled for re-arming with a 24-hour guard;
  decision 6, Files that change, Proof (Failed jobs re-arm), Rollback.
- **L1** (requeue of a job failed by release): Proof, Release.
- **L2** (rollback: the incident can recur, a job on its third lease
  fails): Rollback.
- **L3** (the `lease_count` comment, `Backlog.Failed`): Files that
  change.
- **L4** (leases belong to the installation): decision 5.
- **L5** (the server test's link job built by the claim itself): Proof,
  Through the server.
- **L6** (the unknown-type refusal in the release notes): Files that
  change.

## Departures in the code

From the [plan confirmation](https://github.com/acoz-labs/mandalore/pull/414#issuecomment-7499615272)
and from building it:

- **C1: a trigger is spent only by a done job.** Nothing is deleted when
  a job is queued, and an open job doesn't spend it either: `Enqueue`
  already declines a second job while one is open. Tests run an upkeep
  pass while the job is queued and one at each lease before it fails.
- **C2: only the failed job's part waits.** Writes made after the failed
  job was created follow the type's cadence; the 24 hours apply to the
  writes, entries or records the failed job held. Decision 6's sentence
  about new writes waiting is withdrawn.
  `TestNewWritesAfterAFailureKeepTheirCadence` pins it with a job that
  sat queued 20 hours before it failed.
- **C3 and decision 6's bookkeeping: everything is read from
  `droid_jobs`, nothing kept in memory.** One grouped query per pass
  reads every tidy and bounty-upkeep job's history by type and bounty
  (newest creation, newest done, newest failure's creation and
  `finished_at`); probe-questions reads the same per record from the
  probe jobs created since the oldest waiting record, only when a probe
  job is due. A trigger's part is spent when a done job was created
  after it, and waits while a failed one created after it failed less
  than 24 hours ago. A restart reads the same rows, so there is no
  in-memory job list to lose. Measured under Proof's figures in the PR.
- **`actions` stays required in `droid_report`'s schema,** as in 3.3.1,
  so a release sends `actions: []`; an omitted list is accepted too.
- **A refused release changes nothing at all.** `Release` runs the
  lapse sweep first, but a refusal rolls back the whole transaction,
  sweep included; the next claim or upkeep sweeps the lapsed lease
  (decision 4's table said the sweep stood).
- **Two existing tests changed with the rule.** `TestTriggerReviewFixes`
  counted a probe batch's records as spent once queued; it now reports
  the job and expects the 4 records left in the next job. `TestTidier`
  sets its clock after the fixture's writes, as upkeep queues after the
  writes it scans: the fixture's clock starts before its records are
  saved, so a job created at that time looked older than them.
- **Self-review folded.** A fresh-context `REVIEW.md` pass (with the
  security pass for who may end a lease) found three mediums and five
  lows, all fixed: tests for given-back journal entries dropping after
  a state record (`TestGivenBackEntriesDropAfterAStateRecord`) and for
  the audit's weekly cadence after a release failure
  (`TestAuditFailedByReleaseKeepsItsCadence`); the Docker tag in
  `docs/server.md` and two lease sentences in the design notes; a test
  that pins "the lease ending first" against job-ID order
  (`TestHeldLeaseEndingFirstComesBack`); the upkeep pass reads its
  queueing time after its scan, under the signet lock, so a write
  scanned in that pass is always older than the jobs it queues and a
  done job spends it; the upgrade's one-time tidy for bounties whose
  newest tidy failed, and 3.3.1's known issues, in the release notes.
  Given-back probe records that got probes meanwhile go through the
  existing `probed` check, which `TestTriggerReviewFixes` already pins
  for a restart's rescan; no separate test.
