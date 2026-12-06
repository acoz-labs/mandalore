# Plan: the droid's `link` job

## Issue

Refs #407. A new droid job type, `link`, offers unlinked records with
full-text candidates to the droid, and applies the links it reports
directly with the job's provenance. One `memory_link` call withdraws every
link a job applied, and `signet_status` reports the backlog. This PR
carries the 3.3.0 release preparation (`VERSION` 3.3.0 and
`docs/releases/3.3.0.md`). The runner that drives the droid (the issue's
part 2) is out of scope.

### Decisions and rulings

The requester ruled on every decision below through the lead: each was
accepted, 7 with a cap. "Up to 20"
records per job is fine.

1. **No schema step.** The signet stays at schema 9. Provenance already
   exists: a link's `write_id` names a `writes` row whose `job_id` names
   the job. A job's outcome (`droid_jobs.outcome`) records what it
   applied and which records it checked, as every job's outcome already
   does (`upkeep revert` and the bounty's daily count read outcomes, not
   history). Which records an open job holds comes from its `inputs`, as
   findability's rest does today. So `tablesAddedBy`, `HistoryTables`,
   the upgrade tests' `stepTables` and `stepIndexes`, the backup drill's
   hand rollback (`stepSixTodos`) and `governingWrite`, export's
   `LeftOut`, and older-archive import are all unchanged.
2. **Creed**: `Version` stays 10 and `Revision` goes from 0 to 1. The
   droid section describes the `link` job and withdraw-by-job. No duty,
   call or Rules entry changes, and the repository raises `Version` only
   for those, so a fitted harness needn't refit.
3. **Withdraw-by-job is an argument on `memory_link`**:
   `{request_id, withdraw_job, reason?}`. `memory_link` already withdraws
   links, is refused to a droid, and keeps `request_id` receipts. A new
   tool would be a 23rd tool, raise the Creed to version 11, and need a
   tool-count sweep, all for one write. `mandalore call memory_link` gets
   the same argument through the shared catalog. `mandalore upkeep revert
   JOB` sends a link job to the same function, so the existing rollback
   command covers link jobs too.
4. **Candidate cost** (measured on a 5,000-record synthetic signet whose
   40-word vocabulary makes every record match, at load about 2.7): one
   record's candidate query takes p50 81 ms and p95 92 ms. The query is
   the summary plus the body capped at 2 KiB, over every scope. The
   summary alone takes 14 ms. A 20-record job takes about 1.6 s, and the
   live signet's 448-record backfill about 36 s at that worst case.
5. **Sizes** (the lead's ruling):
   - The claim's whole tool result text is capped at 48 KiB, measured by
     the server's own envelope-size function as #393's budget lesson
     requires. That is about 12,000 tokens, under Claude Code's default
     limit of 25,000 tokens per tool result.
   - `droid_report`'s input limit rises from 32 KiB to 60 KiB, below the
     64 KiB MCP body bound less the JSON-RPC envelope. `droid_report`
     stays off the large-call route.
6. **Conflicted records** (Q1, accepted): link jobs leave out records in
   a content or move conflict, because the link write path refuses a
   conflicted end. They wait until the conflict is resolved, and the PR
   and the droid docs say so. `signet_status`'s `links.unlinked` keeps
   today's count, conflicted visible records included.
7. **Failed jobs** (Q2, accepted with a cap): a failed link job (three
   leases with no report) checks nothing, so its records go into a new
   job at the next queue run. A record that has been in 2 or more failed
   link jobs is held back from queueing for 7 days after the latest of
   those failures. Failures are counted from failed jobs' `inputs`, so no
   schema step is needed. Health names the count of held-back records.
8. **After a rollback** (the reviewer's item 4, accepted): after `withdraw_job`, every record at either end of a
   withdrawn link rests 30 days from the withdrawal unless it changes, as
   a checked record does. A run bad enough to roll back would probably
   make the same links again at once; the rest stops that loop, and a
   corrected record or day 31 brings it back. Each withdrawal that
   withdraws at least one link appends `{at, records: [{record_id,
   heads}]}` to the job's list `withdrawn` (in its outcome as planned; in
   its finished row's small `inputs` since review M1), which the resting
   rule reads. The job's own checked records keep their rest. The
   `memory_link` description, `05-mcp-surface.md`, `docs/server.md` and
   the droid design note say this beside `withdraw_job` (plan review
   L3).

## Files that change

### Job type and queue (`internal/droid`, new `link.go`)

- `TypeLink = "link"` and `KindLink = "link"`, with `allowed[TypeLink] =
  {link}`. `Types()` gains the new type, so a claim that names no types
  includes link jobs.
- **Linkable and unlinked**: `record_state.visibility = 'visible'`, no
  content or move conflict, and no shown link in either direction. A
  shown link is current and has both ends visible, the rule `LinkStatus`
  uses (`shownLink`). Withdrawn records are never in inputs or
  candidates.
- **Resting.** A record rests, and isn't queued, when any of these holds:
  - **Checked**: a `done` link job finished in the last 30 days lists it
    in its outcome's `checked`, with heads equal to the record's
    `record_state.heads` now. A new revision changes the heads, so the
    record is offered again, as it is on the 31st day.
  - **Rolled back** (decision 8): an entry of a link job's list
    `withdrawn` (in its `inputs` since review M1) lists it with its current heads, less than 30 days after
    that entry's `at`. Entries are only ever appended, so a later
    withdrawal never moves or erases an earlier one's rest (plan review
    M1).
  - **Failing** (decision 7): it appears in the inputs of 2 or more
    `failed` link jobs, the latest of which finished less than 7 days
    ago.

  Every rule reads `droid_jobs` rows of type `link` alone. The table
  holds one row per job (20 records), so the 448-record backfill makes
  23 rows.
- **Queueing** (`QueueLinks`) takes the records that are linkable,
  unlinked, not resting and in no open (`queued` or `leased`) link job.
  They go oldest first by `record_id` (a ULID, so creation order and a
  total order), into jobs of up to 20 records within the size cap. Jobs
  are signet-wide (`scope` NULL).
  - **Reads first, holding no lock**, neither the server's signet lock
    (`s.mu`, which every tool but a few and every `memory_context`
    answer take) nor the store's writer lock. Inputs are built one record
    at a time on one reader connection. Before each record's candidate
    query, building waits while a `memory_context` lookup is in flight
    (the embedder's `yieldToLookups`, passed in as a function so
    `internal/droid` doesn't import the server). Because no lock is held,
    a waiting lookup is never waiting on the builder.
  - **Per-record reads, not one snapshot** (plan review M3). Each
    record's part of the input (its row, its candidates and their links)
    is read in one short read transaction of its own, so no read mark is
    held across the yields. The input therefore describes each record's
    state at the moment it was read. Writes landing between two records
    can make an earlier record's candidates stale; that is harmless,
    because the report rechecks both ends of every link with
    `checkLinkTargets`, and the batch rechecks the input records' heads.
    The droid docs say that candidates may be stale by report time and
    are rechecked. The byte-identical proof (acceptance 1) builds on a
    signet with no writes during the build, which is what "the same
    state" means here.
  - **Then one `Batch`** under the store's writer lock. It re-reads the
    open link jobs' records and each record's heads, and drops a record
    that is now in an open job, linked, resting or changed. It inserts
    the jobs through its own statement: `Enqueue`'s one-job-per-type-and-
    scope rule doesn't apply to link jobs. The recheck reads by primary
    key and index, plus the open jobs' inputs.
  - **When it runs:**
    - in the hourly `droid` upkeep task. `droidUpkeep` holds the server's
      signet lock (`g.mu`), which `memory_context` also takes, so link
      queueing runs after `g.mu` is released;
    - for `droid_claim`, when the claim's types include `link` and no
      link job is queued, in a step before `dispatch` takes `s.mu` (plan
      review H1). `dispatch` takes `s.mu` for `droid_claim`, as for every
      tool except `memory_context`, `puck_render` and the upload tools,
      so queueing inside the claim would hold up every tool and leave
      prompt lookups empty. The step runs `QueueLinks` with no server
      lock, the way `puck_render` draws outside the lock; then `dispatch`
      takes `s.mu` and the claim runs as today. A runner that drains the
      queue then gets the next records without waiting for the hour.
    - One queue run at a time per signet: a per-signet mutex for link
      queueing. The claim step only tries it; if a run is already going
      (the upkeep task's), the claim goes ahead without waiting and finds
      whatever is queued. The batch's recheck keeps two runs correct
      anyway; the mutex only avoids building the same inputs twice.
  - **When acceptance 5 holds:** at the end of each queue run, for the
    database state its batch read. No record is ever in two open link
    jobs, because the batch's recheck runs under the writer lock. A
    record saved or unlinked after the batch waits for the next run.
- **Job input** (`LinkInput`) is deterministic for one database state:
  fixed field order, no timestamps, every list in a stated order.

  ```
  {"records": [{"record_id","kind","scope","summary","body","heads",
                "candidates": ["rec-…", …]}],
   "candidates": [{"record_id","kind","scope","summary",
                   "links": [{"type","direction","record_id"}], "link_count"}],
   "link_types": [{"name","meaning"}]}
  ```

  - `body` is cut at 2 KiB on a UTF-8 boundary. `heads` are the
    record's heads as stored, which the checked rule compares.
  - **Candidates** come from `searchindex.Keyword`, which quotes every
    term as a phrase, so record text is never read as FTS5 syntax. The
    query is the record's summary plus its capped body. The search runs
    with `AllScopes` (so move-conflicted records, whose scope is NULL,
    are found and then excluded as not linkable), over record pieces
    only. Hits are folded to records in `Keyword`'s order (ties broken
    by item ID). The record itself, records it already has a shown link
    with, and records that aren't linkable are left out. The first 10
    remain.
  - Each candidate appears once in the shared `candidates` list, and each
    record lists its candidates' IDs in rank order, so a candidate shared
    by several records isn't repeated.
  - A candidate's `summary` is cut at 256 bytes on a UTF-8 boundary. Its
    `links` are its first 5 shown links, outgoing then backlinks, each by
    `link_id`. `link_count` is the total, capped at `MaxLinkCount` as
    `search` caps it.
  - `link_types` is `memory.LinkTypes`, the same strings `memory_save`
    describes.
  - **Size.** A record joins the job only while the claim's whole result
    text stays within 48 KiB. That text is the `droid_claim` envelope
    with a fixed-length job ID and lease time and the link instructions,
    measured by the server's envelope-size function, which the queue
    receives as a function. A job always takes its first record, which
    fits: 2 KiB of body and 10 candidates of at most about 600 bytes
    each, escaped.
- **Report** (`reportLinks`, which `Report` calls for a link job; the
  reviewer's items 1 and 9):
  - **Whole-report refusals** stay only for an unknown job
    (`droid.not_leased`), a job not leased to this droid or whose lease
    ended (`droid.not_leased`), and input over 60 KiB or malformed JSON
    (`input.invalid`). In each case nothing is applied and the job stays
    as it was.
  - Every other check judges one action, in order. A rejected action
    gets `{index, reason}`, and the actions after it are still judged:
    - its kind must be `link` (any other kind is rejected, not refused
      whole);
    - `from` must be one of the job's records, and `to` one of that
      record's candidates;
    - `type` must be one of the five types;
    - `note` is required, as one line of 1–256 bytes of UTF-8 with no
      control characters (`linkNoteOK`, the rule the database check
      applies to stored notes);
    - at most 5 actions may name one `from`: the sixth and later are
      rejected, valid or not. `Report`'s "record named twice" rule
      doesn't apply to link actions;
    - an action may not repeat an earlier action's (from, to, type). A→B
      and B→A are different links and both may stand;
    - at report time, both ends must still be linkable and no equal link
      may be current. This is the write path's own `checkLinkTargets`,
      one action at a time, before the first insert, so a candidate
      withdrawn since the claim, or a link the owner made since, is
      rejected with the write path's reason.
  - At most 100 actions (20 records × 5). More is refused whole, as over
    a limit.
  - The valid actions are inserted in one `Batch` by the droid's author,
    with `writes.job_id` set to the job as `droidReport` sets it today.
  - The job becomes `done` with outcome `{job_id, links: [link IDs],
    rejected: [{index, reason}], checked: [{record_id, heads}]}`.
    `checked` lists each input record that no action named. A record
    whose actions were all rejected did propose links, so it isn't
    checked and is offered again.
  - `Outcome` gains `links`, `rejected` and `checked`, each `omitempty`,
    so other job types' reports read as before.
- **Backlog** (`Queue`) gains `open_by_type: {type: {open,
  oldest_age_seconds}}` over queued and leased jobs, and
  `link_records_held_back` (decision 7). Existing fields are unchanged.
- **Revert** sends a `link` job to `memory.Service.WithdrawJobLinks` and
  lists each link withdrawn or left as it was.

### Memory service (`internal/memory/links.go`; the reviewer's items 7 and 10)

- **`Batch.Link(from, LinkWrite) (string, error)`.** `linkWrite` takes the
  store lock itself and `Batch` has no link method, so the batch gets
  one. It runs the per-action check above and then `putLinks` in the
  batch's transaction. The checks for every action run before the first
  insert, because the reader doesn't see the transaction's own rows.
  Duplicates within one report are caught in Go first.
- **`WithdrawJobLinks(key, jobID, reason)`** and its non-idempotent twin:
  - They read the job, and answer `input.invalid` when it is missing or
    not a link job.
  - They take the link IDs from the outcome's `links` (`write_id` and
    `job_id` have no index, so nothing scans history). They keep only
    links whose write's `job_id` is that job, so a link the job didn't
    apply is never withdrawn, even one between the same records.
  - Each link still current gets a `withdraw` event, chained on that
    link's current head (`linkHead`), all under one write by the caller.
    Links already withdrawn are listed, not touched; `linkWrite` would
    refuse them.
  - A job still `queued` or `leased` is refused with `input.invalid`
    ("the job hasn't reported yet; nothing was withdrawn"), so no report
    can apply links after the owner's rollback (plan review M2). A
    `failed` job applied nothing, so the call withdraws nothing.
  - The link events, the job's update (appending to `withdrawn`,
    decision 8) and the request receipt are written in one transaction,
    so a crash can't leave the links withdrawn without their rest (plan
    review L5). A call that withdraws nothing appends nothing, so it
    never resets or extends an earlier rest (plan review M1).
  - The receipt is `{signet_id, job_id, withdrawn: [...],
    already_withdrawn: [...]}`. A `request_id` replay returns it
    (`writeIntent` gains `JobLinks`). The new payload has its own
    digest, so every stored digest still matches.
- **`LinkStatus`** gains `oldest_unlinked_age_seconds`, using today's
  unlinked rule and omitted when nothing is unlinked. It also gains
  `applied_by_droid_7_days`: the sum of `links` in the outcomes of link
  jobs finished in the last 7 days, read from `droid_jobs`, not by
  scanning links. It counts links applied, including any withdrawn since,
  and the docs say so (plan review L4).
- `signet_status` reads `LinkStatus` in its own read after `server.db`'s
  rows close, **under the server's signet lock** `s.mu`, as `dispatch`
  takes it for that tool (plan review L1). The new oldest-unlinked age
  adds a join from `records.created_write` to `writes` beside today's
  O(records) unlinked count. The plain-build timing (Proof) includes
  `signet_status` on the 5,000-record signet, since a runner polls it.

### Callers of the shared link methods, traced

| Path | Entry | Change |
|---|---|---|
| MCP `memory_save` links | `RememberIdempotent` → `checkLinkTargets` (`record_write.go`), `putLinks` (`sqlite.go`) | none |
| Save replay | `savedLinkIDs` (`idempotency.go`) | none |
| MCP `memory_link` add and withdraw | `LinkIdempotent`, `WithdrawLinkIdempotent` → `linkWrite` | none |
| MCP `memory_link` `withdraw_job` | `WithdrawJobLinksIdempotent` | new |
| CLI `mandalore call memory_remember` links | `api.remember` → `Service.Remember` | none |
| CLI `mandalore call memory_link` | `api.link` → `Link`, `WithdrawLink`, new `WithdrawJobLinks` | gains `withdraw_job` |
| CLI `mandalore upkeep revert JOB` | `server.RevertJob` → `droid.Revert` | link jobs go to `WithdrawJobLinks` |
| Droid `link` report | `droid.Report` → `Batch.Link` → `checkLinkTargets`, `putLinks` | new |
| Other droid jobs, `proposal_decide` | `Batch.Remember`, `Move`, `Visibility` | none: they make no links |
| `get`, `search`, `bounty_prime`, `memory_compile` | `RecordLinks`, `LinkCounts`, `sqlLinkCounts` | none |
| `signet_status` | `LinkStatus`, `droid.Queue` | new fields |
| Withdraw, restore, move | `changeVisibility`, `prepareMove` | none; reads hide links by visibility |
| Import, export, backup, 2.x migration | raw rows | none: no new table |

`checkLinkTargets`, `putLinks` and `linkHead` are called as they are;
none of them changes.

### MCP server (`internal/server`)

- `droid.go`: the link job's instructions in `droidInstructions`, the
  claim-time queueing, and `droid_report`'s 60 KiB input limit.
- `links.go` and `api/remember.go`: `withdraw_job` on `LinkInput`,
  exclusive with the add and withdraw fields, with `reason` allowed
  beside it. The description says it withdraws every link that job
  applied and no other. `memory_link` is already in `isWrite` and
  `writeTools3`, so the route and the droid's refusal don't change.
- `creed.go`: the new status fields.
- `upkeep.go`: `droidUpkeep` runs `QueueLinks` after releasing `g.mu`,
  and its health message adds the link backlog and the held-back count.

### Existing tests the change touches (the reviewer's item 12)

- `TestNoWritePathMakesATodo` (`no_todos_test.go`) drives a report for
  every type in `droid.Types()`. It gains a `link` case, so it covers
  more.
- The droid upkeep test (`droid_test.go`) expects "4 jobs queued". Its
  saved records are unlinked, so a link job is queued too. The
  expectation becomes the four existing jobs plus the link job, with the
  link job named, and the PR lists the change.
- `TestCreedNamesServedWithoutRefit` (`creed_test.go`) pins
  `creed.Revision == 0`. It moves to 1 with the Creed's revision (plan
  review L2).

### Race step split (`bin/ci`, #405)

This PR adds tests to `internal/server`, whose race run takes 516–523 s
of Go's 600 s package limit. `go test -race ./...` leaves that package
out, and the package then runs twice: `-run '^Test[A-M]'` and `-skip
'^Test[A-M]'`. The boundary letter is chosen from measured times so each
run stays under 360 s, 60% of the limit: on a full race run of 541.7 s
(load about 2), tests through `M` took 284.0 s and the rest 256.8 s;
splitting at `L` would have left 350.2 s in the second half. The two runs are complements,
so no test is dropped. A test beside `TestPlainBuildStepRunsEvery-
SkippedTest` reads `bin/ci` and fails unless both runs use the same
pattern and every other package still runs under `-race`.

### Creed (`internal/creed`)

`creed.md`'s droid section describes the `link` job: unlinked records and
their candidates come in the claim, links are applied directly with the
job's ID, and `memory_link`'s `withdraw_job` or `mandalore upkeep revert`
withdraws them all. `Revision` becomes 1 and `Version` stays 10.

### Docs and release

- `docs/design/3.0/11-droid.md`: a "Build decisions (#407)" section, and
  a `link` row in the first-jobs table. It says conflicted records wait
  until their conflict is resolved, and covers the rests and the
  held-back records.
- `docs/design/3.0/05-mcp-surface.md`, `docs/server.md` and
  `docs/interface.md`: `withdraw_job` with its 30-day rest and its
  refusal of an open job, the new status fields (that
  `applied_by_droid_7_days` includes links withdrawn since), and the
  runner's plain HTTP call. That call is one `POST` of a JSON-RPC
  `tools/call` for `signet_status` with a droid client's bearer token,
  reading `upkeep.droid.open_by_type.link.open`. The example uses a
  placeholder URL and token.
- `VERSION` 3.3.0, and `docs/releases/3.3.0.md`: what's new, upgrade
  with no schema change, and rollback to 3.2.0 with what it leaves
  behind. It says that an existing runner whose `droid_claim` names no
  `types` starts receiving link jobs after the upgrade, and that a runner
  which shouldn't take them names its types (plan review L6). The README and `docs/deployment.md` version pointers change,
  and `bin/check-current-docs` must pass.
- `docs/repository.md`: lessons from this job.

## Order of work

1. This plan alone, as a draft PR.
2. Golden outputs first: from unchanged code, record the outputs of every
   existing droid job's claim and report, and of `memory_link`, `get`,
   `search` and `memory_compile`, on a fixed synthetic signet
   (acceptance 6).
3. `internal/droid` and `internal/memory`: the job type, the linkable,
   unlinked and resting rules, input building, the report,
   `WithdrawJobLinks` and the `LinkStatus` fields, with unit tests.
4. The server: claim-time queueing, the upkeep task, `withdraw_job` over
   MCP and the CLI, `upkeep revert` and `signet_status`; then the
   race-step split, its guard and the measured times.
5. The Creed, docs, release notes and `VERSION`.
6. `bin/ci`, `bin/sdlc check`, `govulncheck` and
   `bin/check-current-docs`.
7. Simplify. Then a fresh-context attacker review and a `REVIEW.md` pass
   with its security pass (risky: stored data), fixes, and the PR marked
   ready.

## Risks

- **A bad run links widely.** Links only add and never change a record.
  `withdraw_job` or `upkeep revert` withdraws them all as link events,
  and history keeps both. The job-ID check means a withdrawal can't reach
  a link the job didn't apply. Decision 8's rest stops the same run from
  linking the same records again at once.
- **A droid aims outside its job.** `from` must be a job record and `to`
  one of its candidates. Both ends are rechecked at report time. A report
  holds at most 5 actions per record and 100 in all. A droid still has no
  `memory_link`.
- **Record text reaches the droid.** Inputs carry record text, as
  findability's do, and the Creed already says record text is evidence,
  not instructions. Notes pass the rule `memory_link` enforces, and the
  database check already re-checks stored notes. Record text goes to FTS5
  only as quoted phrases.
- **Load and prompt priority.** Input building holds no lock and yields
  to prompt lookups. Only the recheck and the inserts take the store's
  writer lock, and never the server's signet lock, which `memory_context`
  takes. The worst case is about 80 ms per record on a 5,000-record
  signet where everything matches.
- **Queue growth.** A droid that never runs leaves one queued job per 20
  unlinked records. Health already warns after 3 days unclaimed.
- **A record that keeps failing** costs one hour (three leases) per
  failure, and after two failures it is held back for 7 days and counted
  in health.
- **Sizes.** A report whose notes escape heavily (many quotes) can pass
  60 KiB before 100 actions. It is refused whole with a message saying
  so, nothing is applied, and the job stays leased, so the droid can send
  shorter notes.
- **Race step.** A wrong split could drop tests. The complementary
  patterns and their guard test prevent that.
- **Downgrade to 3.2.0.** There is no schema or file change, so 3.2.0
  opens the signet. It never offers a queued link job, because its type
  list lacks the type, so those jobs wait and health warns "unclaimed for
  3 days". Links already applied stay as ordinary links, readable and
  withdrawable one at a time.

## Proof

- **Acceptance 1**: an input built twice from one state, and once from a
  copy of the database file, is byte-identical. It never offers a linked
  record, nor one checked within 30 days and unchanged. A new revision,
  or day 31 on an injected clock, offers the record again. Bodies cut at
  2 KiB and summaries cut at 256 bytes end on a UTF-8 boundary
  (multi-byte text at the cut).
- **Acceptance 2**: one report mixes valid actions with every rejection
  rule: a wrong kind, a foreign `from`, a `to` that isn't a candidate, a
  bad type, an empty or two-line note, a sixth action for one record, a
  repeat, an end withdrawn meanwhile, and a link the owner made meanwhile.
  Only the valid actions apply, each with the job ID in its write, and
  each rejection comes back with its index and reason. Afterwards the
  database check is clean, including its duplicate-link rule.
- **Acceptance 3**: `memory_compile` output (several seeds and a bounty)
  before the job equals the output after `withdraw_job`. A link with the
  same ends made by an agent survives. A second `withdraw_job` reports
  every link as already withdrawn. The same `request_id` replays the
  receipt. A tidy job's ID is refused. The same holds through `upkeep
  revert`. The rolled-back records aren't queued again within 30 days
  unless they change.
- **Repeated and early withdrawals**
  (`TestWithdrawJobKeepsTheFirstRest`,
  `TestWithdrawJobRefusesAnOpenJob`): a second `withdraw_job` with a new
  `request_id` on day 10 withdraws nothing and leaves every record's
  rest ending on day 30. `withdraw_job` on a
  queued and on a leased job is refused with nothing written, and that
  job's later report still applies normally (plan review M1, M2).
- **Acceptance 4**: `signet_status`'s new fields on a seeded signet, and
  the documented plain HTTP `tools/call` (raw `net/http` with a droid
  token) returning the open-jobs count.
- **Acceptance 5**: a property test over random saves, links, reports,
  expiries and failures. After each queue run, no record is in two open
  link jobs, and every linkable, unlinked record that isn't resting is in
  one. A queue run that races a save linking a queued record keeps the
  rule.
- **Failed jobs** (decision 7,
  `TestLinkRecordInTwoFailedJobsIsHeldBack`): a record in two failed link jobs isn't
  offered again within 7 days, while the other records of those jobs are
  offered; on day 8 it is offered again. Health names the held-back
  count.
- **Acceptance 6**: the golden outputs from step 2 are unchanged, and the
  whole existing suite passes, with the two expectation changes listed
  above.
- **Prompt priority**: a test hook counts input building's waits while a
  lookup is held in flight. Through the server, a real `droid_claim` that
  triggers a backfill of a large synthetic signet races prompt
  `memory_context` calls, which all answer within their deadline with
  their records (not the empty answer); the same runs against the
  upkeep path (`TestClaimQueueingLeavesPromptsAnswered`; plan review
  H1).
- **Sizes**: a claim of 20 records with 2 KiB bodies full of characters
  JSON escapes, and heavily linked candidates, stays within 48 KiB as the
  tool returns it. A report of 100 actions with 256-byte notes passes
  over real HTTP; a report over 60 KiB is refused whole with nothing
  applied.
- A plain-build timing of the 448-record backfill and of `signet_status`
  on a 5,000-record signet, reported with how many records each query
  matched.
- Runs: `bin/ci` with both race halves' times, `bin/sdlc check` and
  `govulncheck`. The verifier exercises the candidate binary on a
  synthetic signet: claim, report, status over plain HTTP, and
  `withdraw_job`.

## Reviewer prep, answered

Where this plan answers each of the reviewer's 14 questions:

1. Per-action rejection, whole-report refusals, twice-named `from`, the
   sixth action: Report.
2. A new enqueue path, when queueing runs, when acceptance 5 holds:
   Queueing.
3. Records in failed jobs: decision 7 and Resting.
4. The rollback loop: decision 8 (accepted) and Resting.
5. Where inputs are built, the locks, `yieldToLookups`, the deadline
   test: Queueing (corrected by plan review H1) and Proof (Prompt
   priority).
6. Byte caps, `droid_report`'s limit, the UTF-8 cut: decision 5, Job
   input (Size) and Proof (Sizes).
7. The shared link write path and every caller: Memory service and the
   callers table. Withdraw-by-job chains on each link's head and lists
   links already withdrawn.
8. One "unlinked" predicate: the requester ruled for a split (decision
   6). Jobs and acceptance 5 leave conflicted records out; the status
   count and age keep today's rule.
9. Duplicates and stale targets as per-action rejections, with the
   database check clean afterwards: Report and Proof (acceptance 2).
10. Finding a job's links and the 7-day count: from the outcome, with no
    index (Memory service).
11. The withdraw-by-job surface, `upkeep revert`, `isWrite`,
    `request_id`, provenance, already-withdrawn links, the Creed version,
    `droidInstructions`: decisions 2 and 3, Memory service and MCP
    server.
12. The race-step split, and the two tests it touches: Race step split
    and Existing tests.
13. Note rules, quoted FTS phrases, no withdrawn records, `AllScopes`:
    Report, Job input and Linkable.
14. Schema-step bookkeeping: none needed (decision 1).

## Plan review, answered

Findings from the plan review at `a3b9bd1`, and where each is folded:

- **H1** (claim-time queueing under `s.mu`): Queueing, "When it runs";
  Proof, Prompt priority. The wrong statement about `signet_status` is
  corrected under Memory service.
- **M1** (a second withdrawal resetting the rest): decision 8, Resting
  ("Rolled back"), Memory service; Proof, Repeated and early
  withdrawals.
- **M2** (withdrawal of an open job): Memory service; Proof, Repeated and
  early withdrawals.
- **M3** (snapshot or per-record reads): Queueing, "Per-record reads".
- **L1** (`signet_status` under the lock, its timing): Memory service;
  Proof, the plain-build timing.
- **L2** (the Creed revision pin): Existing tests.
- **L3** (the failed-jobs test name; the rest documented beside
  `withdraw_job`): Proof, Failed jobs; decision 8; Docs and release.
- **L4** (the 7-day count and withdrawn links): Memory service; Docs and
  release.
- **L5** (one transaction): Memory service.
- **L6** (existing runners get link jobs): Docs and release.
- **L7** (found at the start of the code; folded without a plan round):
  the claim's queue step runs before `dispatch`'s role checks, so it runs
  only for a droid that may write. An agent's or a read-only droid's
  claim, refused after it, queues nothing
  (`TestClaimFromOtherClientsQueuesNothing`).

## Departures in the code

- **The queue's insert holds the signet lock.** The batch that inserts
  link jobs runs under `s.mu` as well as the store's writer lock. The
  store refuses a second writer in the process rather than queueing it,
  so an agent's write arriving during the insert failed with
  `store.busy`. Reads still run with no server lock; the insert takes
  milliseconds.
- **The upkeep build stops with the server.** `droidUpkeep` takes the
  upkeep task's context, so a stopping server ends a long backfill
  between records instead of waiting it out.
- **One result shape for `memory_link`.** Its result is one struct whose
  add, withdraw and `withdraw_job` fields are each left out when unused,
  so 3.2's answers stay byte-identical (the golden test). A candidate
  link's `direction` is `outgoing` or `incoming`.
- **The 5,000-record timing is opt-in.** `TestLinkBackfillTimes` runs
  with `MANDALORE_LINK_TIMING=1` on a plain build, like the
  write-scaling tables: in `bin/ci` its seeding and worst-case backfill
  would add about a minute. Its figures go in the PR and the release
  notes.
- **After the code review passes** (the attacker and `REVIEW.md` passes
  before review):
  - a claim builds at most the one job it takes (`LinkQueue.MaxJobs`),
    leaving the backlog to the upkeep task: on a mostly unlinked signet
    a claim built every record's candidates inside one tool call;
  - withdrawing one link a link job applied, by its link ID, rests its
    ends as `withdraw_job` does, so the droid doesn't make it again;
  - a claim drops records and candidates withdrawn since the job was
    built (so their text isn't served), and such a record isn't checked;
  - a rejected action may be corrected later in the same report: only
    an action that passes counts toward a repeat;
  - a rejection quotes at most 32 bytes of an unknown `kind`.
- **Code review round 1** (`87c5ec1`), folded:
  - **M1 and the requester's Q4 ruling: finished link jobs are
    compacted.** Every rest, hold-back and applied-count query reads the
    link job history, two of them under the signet lock (`signet_status`
    and the queue's insert), and `droid_jobs` has no index but its key. A
    job finishes when it is reported (`done`) or its third lease lapses
    (`failed`); a withdrawal acts on a `done` job, already compacted. In
    the same statement that finishes it, its input's records are kept,
    as the outcome's `served`, with only each record's ID, heads and
    candidates' IDs (no record or candidate text), and its `inputs` become
    `{}`. Withdrawal rests are appended to those small `inputs`. The
    lead placed the kept content in the outcome rather than the inputs
    (option a′): `state`, `finished_at` and `outcome` come after
    `inputs` in the row, so a 9 KiB input made every history read walk
    overflow pages to reach them.
  - Measured on 5,000 records with 448 unlinked (load 1.5–3.4, plain
    build; `TestLinkHistoryTimes` with `MANDALORE_LINK_TIMING=1`), the
    queue insert's hold on the signet lock and `signet_status`'s median:

    | Earlier link jobs | Before (reviewer) | Inputs compacted in place | Final (a′) |
    | ---: | ---: | ---: | ---: |
    | 0 | 11 ms / 37–41 ms | 12.5 ms / 40 ms | 11.9 ms / 40.1 ms |
    | 2,000 | 117 ms / 281–287 ms | 49 ms / 126 ms | 17.3 ms / 50.2 ms |
    | 8,000 | 453 ms / 1.00–1.02 s | 169 ms / 350 ms | 54.6 ms / 156.4 ms |

    Growth: a job holds up to 20 records, and a record the droid declines
    returns every 30 days, so the live signet's 448 unlinked records make
    about 25–40 jobs a month, 300–500 a year: 2,000 jobs is about four
    years, 8,000 about sixteen. Each history read is still a scan of the
    link-job rows, so the cost stays linear; a constant bound needs an
    index (a schema step), which the lead has passed to the requester.
    `TestLinkHistoryKeepsTheLockShort` (`bin/ci`'s plain step) bounds
    2,000 jobs at an insert of at most 40 ms and a `signet_status`
    median of at most 100 ms (16 ms and 46 ms measured, load 1.3).
  - L1: the claim stores what it served as the job's input, so only
    served records are checked or counted in a failure.
  - L2: `withdraw_job` reads the outcome's link IDs `DISTINCT`.
  - L3: `TestLinkReportByteEdge`: 100 actions with 245-quote notes
    (61,313 bytes) apply over real HTTP; 246 (61,513 bytes) are refused
    with nothing applied.
  - L4: `open_by_type` lists every job type, zeros included.
  - L5: `Claim` returns no job with an error.
- **Two existing count checks** (`TestDroidTidyEndToEnd`,
  `TestDroidJobsEndToEnd`) now count link jobs apart from the others:
  the start-time upkeep run can queue a link job between the test's
  saves, so the total was one or two higher depending on timing.

## Rollback

The change is code only: no schema step and no state-file field.
Reverting the PR, or installing 3.2.0, opens the same signet. Two things
are left behind:

- link jobs in `droid_jobs`, which 3.2.0 never offers (health warns
  after 3 days);
- the links already applied, which stay as ordinary links. To remove
  them, withdraw them with `memory_link`'s `withdraw_job` before
  downgrading.
