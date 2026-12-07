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
     rather than at one per 20 minutes.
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
     nothing back.
   - A released-but-queued link job keeps its full input (it isn't
     finished, so it isn't compacted), as a lapsed one does today.
   - Health's failed-jobs message becomes "not reported in three leases,
     or released on the third".
4. **Who may release; errors.** Only the droid holding the job's current
   lease. Every refusal changes nothing.

   | Caller or state | Code | From |
   |---|---|---|
   | An agent (not a droid) calls `droid_report` | `access.denied` | the call path, as today |
   | A read-only droid | `access.denied` ("This client is read-only.") | the call path, as today; the tool isn't listed for it either |
   | Another droid's lease | `droid.not_leased` | `droid.Release`, as a report |
   | This droid's lease has ended, or the job lapsed and went back to the queue or to another droid | `droid.not_leased` | the same; expiry runs first, so a lease past `lease_until` is never released |
   | The job is queued, done or failed, or unknown | `droid.not_leased` | the same |
   | `release: true` with actions, or no `job_id` | `input.invalid` | input decoding |

   A retried release after a lost response gets `droid.not_leased`; the
   tool description says that means the job is no longer this droid's.
   A runner that never sends `release` (3.3.1's) sees no difference
   apart from decision 1.

5. **Tool descriptions** (`internal/server/tools.go` and the schema
   text):
   - `droid_claim`: "Claim one upkeep job (the droid only) of the types
     named, or of every type when `types` is omitted: its type, bounty,
     inputs, instructions, allowed actions and limits, leased for 20
     minutes. If you already hold a lease on one of those types, that
     job comes back with its lease unchanged; a lease on a type not
     named is left alone and doesn't stop this claim. Do the job by
     reading with get, search and bounty_prime, then report it with
     droid_report, or give it back with droid_report's release; write
     nothing else. No job queued returns job null."
   - `droid_report`: the current text, plus "With release: true and no
     actions, it gives the job back instead: the lease ends at once,
     nothing is applied, and the job returns to the queue for any droid
     to claim. Each lease counts, released or lapsed; a job released on
     its third lease fails. A job no longer leased to you returns
     droid.not_leased."
   - `ClaimInput.types`: "The job types this droid handles; omitted
     means every type this server runs. A claim returns only these
     types."
   - `ReportInput.release`: "Give the job back unfinished, with no
     actions."

## Files that change

- `internal/droid/droid.go`: `Claim` (held lease filtered by the listed
  types, first to end; type check moved before the held lookup so an
  unknown type is refused either way); new `Release(m, droid, jobID,
  now) (Released, error)`; the finishing expression shared by `expire`
  and `Release`; the `failed` texts.
- `internal/server/droid.go`, `internal/server/tools.go`: `release` on
  `ReportInput`, `droidReport` sends it to `droid.Release`, the
  descriptions above.
- `internal/server/upkeep.go`: the failed-jobs message.
- Tests (below), and `bin/ci`'s plain step pattern for the one server
  test.
- Docs: `docs/server.md` (droid section: leases per type, release),
  `docs/interface.md` (the `droid_report` row and `droid.not_leased`),
  `docs/design/3.0/11-droid.md` (lease rule; build decisions for #413),
  `docs/design/3.0/05-mcp-surface.md` if it describes the lease, release
  notes `docs/releases/3.3.2.md`, `VERSION` 3.3.2, and the version
  pointers 3.3.1 changed (README, `docs/deployment.md`, `docs/setup.md`);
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
5. The server flag, descriptions, the server test, the health message.
6. Docs, release notes, `VERSION`; `bin/ci`, `bin/sdlc check`,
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
  released once and then reported normally leaves its records checked.
  `CheckDB` is clean after each.
- **Refusals.** Another droid's lease, a lease past `lease_until`, a
  queued, done, failed or unknown job: `ErrNotLeased`, with the row
  unchanged.
- **Through the server** (`TestDroidReleaseThroughTheCallPath`, plain
  step): the codes in decision 4's table for an agent, a read-only droid,
  another droid, `release` with actions; a release's result; and the
  incident's claim through `droid_claim`.
- **Unchanged for 3.3.1 runners (acceptance 3).** The existing droid and
  server droid tests pass untouched; a claim without `types` while
  holding a lease returns it with its lease unchanged.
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
  (any) as held, and the others lapse within 20 minutes and go back to
  the queue, each lease counted. That is at most one lease of delay per
  job, the same as 3.3.1's own behaviour.
- **A runner that sends `release`** gets `input.invalid` from 3.3.1 (an
  unknown field), with nothing changed, and its job lapses as on 3.3.1.
