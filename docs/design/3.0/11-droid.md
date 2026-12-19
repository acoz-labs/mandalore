# 11. The droid (upkeep jobs)

> **The canvas was removed in 4.0.** What this page says about pucks, boards
> and the holotable describes 3.x; Mandalore 4.0.0 removed them
> ([#441](https://github.com/acoz-labs/mandalore/issues/441),
> [4.0.0](../../releases/4.0.0.md)).

Mandalore queues upkeep jobs that need judgement and publishes them through
two tools; an agent the operator configures (any harness run headless on a
schedule, or a local model behind one) claims a job, does it with the
ordinary tools, and reports results. The server applies small fixes as
labelled, reversible revisions and turns anything bigger into proposals that
the next session on the bounty puts to the user. No AI model runs inside the
server. From 3.4 (#415) there are no new proposals: every change is applied
directly, guarded by evidence and undone by job
([Build decisions (#415, 3.4)](#build-decisions-415-34)).

## Decision

### Who the droid is

An installation the owner marks with the `droid` role
([server state](04-server-state.md)). It has a read-write grant like any
agent, plus `droid_claim` and `droid_report`. Its writes carry the job ID in
provenance (`writes.job_id`), so everything it did can be listed and
reverted. Scheduling the droid (how often its harness runs) is the
operator's; the server only queues work and reports a backlog.

### The job contract

`droid_claim` takes the job types the droid handles and returns one job:

```json
{
  "job_id": "job-…",
  "type": "tidy",
  "scope": "project:garden",
  "lease_until": "…",
  "instructions": "…",          // from the Creed's droid section, versioned
  "inputs": {"items": ["rec-…", "rec-…"]},
  "allowed": ["revise", "label", "propose"],
  "limits": {"revisions": 10, "proposals": 10}
}
```

- **Lease.** 20 minutes. A job not reported in time returns to the queue; a
  job leased three times without a report is marked `failed` and shows in
  health. A droid installation holds at most one job of each type at a
  time (one in all before 3.3.2), and may give a job back unfinished
  (#413).
- **Work.** The droid reads with `get`, `search` and `bounty_prime` as usual.
  It doesn't write through the ordinary write tools while doing a job:
  everything goes in the report, so the server can check it against the
  contract as a whole.
- **Report.** `droid_report` takes the job ID and a list of actions:
  - `revise`: a new revision of a record (supersedes its current heads),
    with a change reason;
  - `label`: a context label for a search piece of an attachment or puck,
    kept as history in `context_labels`;
  - `state`: a correction of the bounty's `project-state` record;
  - `file`: move a record with no bounty into one (`memory_move`);
  - `describe`: a bounty description where it has none;
  - `probe`: synthetic questions for a record (or no-answer probes);
  - `propose`: anything else, as a proposal with the exact action and a
    rationale.
- **Checks.** The server applies the report in one transaction after
  checking every action: allowed for the job type, within limits, heads
  still current. A stale action is dropped and counted; an action of a kind
  only proposals may make is converted into a proposal, never applied.
- **Never applied, always proposed:** withdrawals; any change to a
  `decision` or `preference`, or to a record whose basis is
  `user-direction`; merging or renaming bounties; removing a chain code;
  anything touching adopted items (which the droid can't change at all).

### Reversible and labelled

Every applied fix is a new revision, label or move written with the job's
provenance and the change reason `upkeep: <job type>`. `get` shows it like
any change. Undoing one is an ordinary correction that supersedes it with
the previous content; `mandalore upkeep revert JOB` does that for every fix
of a job at once.

### Proposals

- Stored in `proposals` with the job, bounty, exact action and rationale.
- **Raised by the next session on that bounty:** `bounty_prime` lists open
  proposals, and `memory_context` at session start adds one line with how
  many are open when the session names its bounty. The Creed's `proposals`
  duty tells the agent to ask the user and record the answer with
  `proposal_decide`.
- Accepting applies the action as a write by the agent with the user's
  decision recorded (`via = 'mcp'`, the proposal ID in the change reason).
  Declining closes it; the droid doesn't propose the same action on the same
  heads again. A proposal whose targets changed since it was made lapses.
- Signet-wide proposals (no bounty) appear at any session start, at most one
  line.

### First jobs

| Job | Trigger | Does | Applies | Proposes |
| --- | --- | --- | --- | --- |
| `tidy` | A bounty with new records since its last tidy, at most daily | Finds duplicates, contradictions, stale `project-state`, supersessions nobody marked | A revision of an older `fact` or `project-state` record saying which newer record replaces it | Withdrawing duplicates or replaced records; resolving contradictions; anything touching decisions or preferences |
| `bounty-upkeep` | Five or more journal entries since the bounty's state record last changed | Writes the state record from the journal; files loose records into bounties; writes missing descriptions | `state`, `file` (when one bounty clearly fits), `describe` | Filing when several bounties could fit |
| `findability` | Attachment or puck pieces without a context label | Writes a one-line label per piece saying what it is about | `label` | Nothing |
| `organisation-audit` | Weekly | Looks for catch-all bounties, near-duplicate bounty names, records with no bounty, chain codes nothing cites | Nothing | Everything it finds |
| `probe-questions` | New or revised records without probes | Writes questions each record answers (in other words than the record's) and near-miss questions it doesn't | `probe` | Nothing |
| `link` (3.3) | Visible records with no shown link, up to 20 per job | Picks typed links from each record to its full-text candidates | `link`, at most 5 per record | Nothing |

### Limits

Per job: at most 10 applied revisions and 10 proposals. Per bounty per day:
at most 20 applied fixes. Per signet: at most 50 open proposals; above that,
no new proposing jobs are queued until some are decided. All are operator
config within hard maximums.

### The signet's own gate test

`probe-questions` builds a test from the user's own records
(`probe_questions`). `mandalore eval --signet` runs it against the server's
retrieval and gate and reports hits and false injections, privately, on the
server. It tells the owner when a model or gate change would hurt their own
signet; it never leaves the server and is never part of the public
evaluation.

### Build decisions (issue 2, #296 PR 7)

- **The droid writes only through its report.** A droid installation is
  listed no ordinary write tool and no `proposal_decide`, and the call path
  refuses each with `access.denied` from the request's own role, so
  "proposals only" can't be bypassed and it can't accept its own proposal.
  The role is read from `server.db` at every request and is part of the
  handler cache key.
- **What `tidy` applies**: revisions of a `fact` or `project-state`
  record only, written with the job's ID and `upkeep: tidy: <reason>`;
  every other kind, and anything protected, becomes a proposal. The
  droid's `label` action is refused in build 2 (only `findability` uses
  it, with builds 3 and 4).
- **A report names each record once** and its current revision IDs; the
  writes in one report share one transaction and one write time.
- **Limits**: a report over the job's limits or the bounty's daily fixes is
  refused whole; proposals over the signet's open limit are dropped and
  counted, and no tidy is queued while it is reached.
- **Proposals hold an action** (revise or withdraw in PR 7; file and note
  from PR 8). `proposal_decide`
  refuses a droid itself, not only on the call path, and
  records the decision without a `request_id`: deciding again the same way
  returns the decision, the other way is `proposal.decided`. A proposal
  whose record changed is left out of listings at once and lapsed by the
  hourly `droid` task or when decided.
- **The tidy trigger** reads a record's saved scope, so a record moved
  into a bounty counts for the bounty it was saved in. It scans only the
  revisions added since its last scan (by rowid), outside the signet's
  lock, and remembers bounties not yet due; a restart scans everything
  once. A droid job's own revisions don't count.
- **Repeats**: an action already open or declined on the same record,
  heads and text isn't proposed again. The text is a revision's new summary
  and body only: a reworded revision is a new proposal, while a withdrawal
  is the same whatever text or reason comes with it.
- **Lapses**: a proposal stores every head of its record (content,
  visibility and moves) whatever its kind, so the user's correction,
  withdrawal, restore or move since lapses it.
- **The role fails closed**: a role that can't be read is the droid's.
- **Counts from outcomes**: the bounty's daily fixes and `upkeep revert`
  read what each job applied from its outcome in `droid_jobs`, not by
  scanning revisions.
- **`mandalore upkeep revert`** writes as the owner on the signet's server
  device.

### Build decisions (issue 2, #296 PR 8)

- **`bounty-upkeep`'s actions**: `state` writes a new `project-state`
  record when the bounty has none, or corrects the one it names (a
  user-directed one, or one of another kind, is proposed or dropped);
  `file` moves only a signet-wide record into the job's own bounty;
  `describe` only names a bounty that has no name. A filing where several
  bounties fit is a proposed `file` naming the bounty. From 3.1.0 a `file`
  or new `state` record needs the bounty named: by an earlier name, or by
  a `describe` in the same report, which applies first (#389).
- **`organisation-audit` proposes `file` and `note`**: a `note` is a
  finding with no action (a catch-all bounty, near-duplicate names); accepting
  it records the user's answer and applies nothing. Merging or renaming
  bounties stays a note.
- **`probe-questions`** covers up to 20 records per job, signet-wide, daily;
  each probe action holds 1–5 questions, replacing (retiring) the record's
  earlier ones, and a probe without a record is a no-answer probe.
- **The triggers** share one incremental scan of new revisions and
  journal entries; a restart rescans once. Probes skip a record whose
  current probes are newer than its last change, and take the newest
  records first, so a new record never waits behind a rescan.
- **Guards** (self-review): filing a decision, preference or user-directed
  record is a proposal; a new state record where the bounty has one is
  stale, and a report holds at most one; a note naming a record names its
  heads, so it lapses only when the record changes; a probe's record is
  one of the job's inputs.
- **Revert** moves a filed record back while that move is its only move
  head; a new state record and a bounty's name have nothing to go back to
  and are listed with a note (a deviation from "revert undoes every fix":
  undoing those is a withdrawal or a rename, the user's to make).
- **The unclaimed warning** waits until an installation is the droid, and
  counts only jobs never leased.
- **Review round 1** (#311):
  - a `note` states its finding in its reason, which is its identity for
    repeats, so two findings are two proposals;
  - a proposed `file` names a project, account or task bounty;
  - a state record in conflict counts as the bounty's state record;
  - revert leaves a filed record the user corrected since, or that is
    now theirs (a decision, preference or direction), as for revisions;
  - no-answer probes are capped at 100 active: the oldest retire as new
    ones arrive.
- **`eval --signet`** reads the signet read-only, never writes it, and
  reports by probe ID; its sets are `signet.probes` and
  `signet.unanswered`, and its digest names the probes as a set file's does.

### Build decisions (issue 3, #312 PR 8)

- **`findability` labels puck pieces** (attachment pieces come with build
  4). A piece is one chunk of an `html` block's text in the search index
  (`blk-…#n`). Its context label is one line of printable UTF-8, at most
  256 bytes, kept in `context_labels` by block and chunk. The label is
  copied into the piece's `search_items.label` and `search_fts`, where
  keyword search weighs it 2 (between summary and body). Puck pieces
  aren't embedded, so the label reaches keyword search only.
- **A label describes the text it was written for.** It counts only while
  it is newer than the block's current version (compared by the `writes`
  row order), so editing a block retires its labels and its pieces wait
  again. A rebuild of the index derives the same labels from
  `context_labels`.
- **The trigger** is "a piece without a label": `search_items.label IS
  NULL`. At most hourly, and one job at a time, the oldest waiting pieces
  are queued as one signet-wide job: at most 20, and at most 40 KiB of
  input as JSON, so a claim fits a tool result. A piece offered in the
  last day and left unlabelled (the same block version) rests a day, so
  pieces the droid declines don't hold back the rest. Each input carries the piece's
  `item_id`, block, chunk, block version, puck title and text; the claim
  is the payload, and the droid needs no other read.
- **The `label` action** names one of the job's inputs and its label. A
  label for a piece whose block changed since the job was queued is
  dropped as stale; the report goes through. Labels don't count against
  the job's revision limit or the bounty's daily fixes: like probes, they
  add to a piece and change nothing of it. A report holds at most 20.
- **Revert** withdraws each label the job wrote, with an empty label,
  while it is still its piece's latest and counts (its block unchanged
  since), even while the puck is archived, so it doesn't come back on
  unarchive; the piece waits for a new one. A label an edit retired, or
  one labelled again since, is left and noted.
- **Known limit:** a label is keyed by its block and chunk number and
  counts while the block's version is unchanged. Moving a block (a new
  version) retires its labels though its text is the same, and a change to
  how text is split into chunks would need labels written again. A hash
  of the chunk's text beside each label would fix both; it needs a schema
  step, left for when it matters.
- **Health and `signet_status`** count the pieces waiting:
  `unlabelled_puck_pieces`, and "N puck pieces unlabelled" on the droid's
  upkeep line.

### Build decisions (issue 4, #330 PR 8)

- **`findability` labels attachment and chain-code pieces too**, after
  puck pieces, each class oldest first, under the same 20 pieces and
  40 KiB per job. An input names its class: an attachment piece its
  attachment and version, a chain-code piece its chain code, which also
  stands as its version (its text never changes), so the day's rest
  works as for pucks. Jobs queued before this carry no class and are
  puck pieces.
- **Labels are keyed by what their text came from.** An attachment
  piece's label is kept by attachment version and chunk, so a new
  version retires it without the write-order rule; a chain-code piece's
  by chain code and chunk. A label for an attachment that changed, or a
  chain code removed, since the job was queued is stale. Health counts
  unlabelled pieces per class; revert withdraws each class's labels by
  the same rules, reading the job's inputs for the version it labelled.
- **`organisation-audit` proposes chain-code removals.** Its inputs list
  up to 20 removal candidates within 8 KiB, oldest first: chain codes no
  current version cites (a record's unwithdrawn current head, or the
  current version of a live block in an unarchived puck), captured at
  least 7 days ago, without an open or declined proposal naming their
  newest citation. The audit is queued for candidates even in a signet
  with no records. A `remove_chaincode` proposal names one listed
  chain code and no record; the server checks it is still uncited when
  reported and stores its newest citation, which the proposal's key
  names, so a declined one returns only when its citations change.
- **Lapse and acceptance.** A removal proposal lapses once its chain
  code is cited, removed, or cited differently. Accepting it removes the
  chain code in the decision's write, after the same checks: a removal
  row naming the proposal, its text deleted and unindexed. Its title,
  URL, hash, captures and citations stay; `/b/` answers 410 for its
  snapshot at once, unless something live names the same bytes; the
  weekly blob sweep deletes the bytes 30 days after it marks them. The
  server reads the chain-code storage total afresh after an accepted
  decision.

### Build decisions (#407, 3.3)

- **Which records.** A link job offers visible records with no shown
  link either way, oldest first by record ID, up to 20 a job within a
  48 KiB claim. Records in a content or move conflict are left out
  until the conflict is resolved, because a link to or from one is
  refused. Each record comes with up to 10 candidates: the full-text
  hits for its summary and the first 2 KiB of its body, over every
  scope, visible and unconflicted, each with its kind, summary and up to
  5 of its links.
- **When.** The hourly `droid` task queues them all. A droid's claim
  that asks for link jobs when none is queued builds just the one job it
  takes, so a runner that drains the queue doesn't wait an hour and its
  claim stays short; it doesn't wait for a build already running.
  Building reads with no server lock and waits while any prompt lookup
  is in flight, then one short write inserts the jobs, rechecking each
  record. A record already in an open link job isn't queued again.
- **Candidates may be stale.** Each record's part of the input is read
  on its own, so writes during a build can change what a candidate
  looked like. A claim drops records and candidates withdrawn since the
  job was built, and a report checks every link again as it applies it.
- **Reports apply per action.** A link job's report is refused whole
  as any report is (not leased to this droid, malformed, or over
  60 KiB), and above 100 actions. Each action is otherwise checked alone and
  applied or rejected with a reason: it must be a `link` with only
  `from`, `to`, `type` and `note`, from a job record to one of that
  record's candidates, at most 5 per record and none repeated, and pass
  `memory_link`'s own checks. Applied links carry the job's ID in their
  write's provenance, so `memory_link`'s `withdraw_job` or `mandalore
  upkeep revert JOB` withdraws them all.
- **Rests.** A record the report named in no action is `checked`, and
  rests 30 days unless it changes (its heads differ). After
  `withdraw_job`, records at either end of a withdrawn link rest 30 days
  from the withdrawal unless they change, so a rolled-back run doesn't
  make the same links again at once; withdrawing one of a job's links by
  its link ID rests its two ends the same way. A record withdrawn since
  the claim isn't checked. A record that has been in 2 failed
  link jobs is held back for 7 days after the later failure, and the
  `droid` health check names the count.
- **Requeue (3.3.1, #410).** `withdraw_job` with `requeue: true` (or
  `mandalore upkeep revert --requeue JOB...`) writes no withdrawal rest
  and sets the job row's `inputs.requeued` to the call's time T, once:
  a later requeue of the job writes nothing. It frees the job's served records (each record its
  input offered, checked or not) and both ends of every link the job
  applied, withdrawn then or earlier: for those records, every rest and
  every failed link job dated at or before T stops counting, whichever job
  made it, so they are offered in the next queue run, oldest first, if
  they are still visible, unlinked and out of conflict. Candidates the job
  showed but didn't link to are not freed. Rests and failures after T
  count as usual, and nothing is deleted.
  The rule reads each requeued row's outcome (`served` and the links
  whose write names the job), so its added cost grows with requeued jobs
  (about 60 µs each beside 400 jobs, 110–170 µs beside 8,000, measured
  in #410); nothing expires, since the
  failure count has no window. 3.3.0 ignores the marker, so after a rollback the earlier
  rests and failures hold the records again.
- **No schema step.** Open-job membership lives in the job's inputs,
  checked records and applied links in its outcome, provenance in
  `writes.job_id`.
- **Finished jobs are compacted.** When a link job is reported or fails,
  in the same statement, its input's records are kept in the outcome as
  `served` (record IDs, heads and candidates' IDs, no text) and its
  inputs become `{}`; withdrawal rests are appended there. Every rest
  and hold-back read scans the link job history, two of them under the
  signet lock, so finished rows stay small. Beside 8,000 earlier link
  jobs built through the real code, one in ten failed, on 5,000 records,
  the queue's insert held the lock 282 ms and `signet_status` took
  665 ms (3.3.0's second code review; rows seeded directly measured 55 ms
  and 156 ms, understating real rows). The hold-back read also scans
  every failed link job. The cost still grows with the history; an
  index would bound it.

### Build decisions (#413, 3.3.2)

- **A claim keeps to its types.** A droid installation's held lease is
  returned only to a claim naming its type (the one whose lease ends
  first, if several); a lease on another type is left alone and the
  claim leases from the named types. A runner's processes share one
  installation key, so a refusal would have left a 3.3.1 runner's link
  process blocked for the whole lease; leaving the lease alone needs no
  runner change. One installation now holds at most one lease per type.
  Unknown types are refused before the held lookup.
- **Release is `droid_report`'s `release: true`**, not a new tool, so
  the Creed's calls don't change. It ends the lease in one transaction
  guarded on the holder and `lease_until`, by the same expression a
  lapse uses: back to the queue in its place, or failed on the third
  lease (`lease_count`, limit 3, shared with lapses), a link job
  compacted with its `served` records. A release failure counts toward
  the link hold-back, and a requeue frees it (the requester's rulings).
  A refused release changes nothing, not even the sweep of lapsed
  leases it ran first; the next claim or upkeep sweeps them.
- **Failed jobs re-arm their triggers.** A `tidy`, `bounty-upkeep` or
  `probe-questions` trigger was spent when its job was queued, so a
  failed job's work waited for new writes. Now it is spent only by a job
  that finishes `done` (a bounty's tidy and journal entries up to a done
  job's creation; a probe record in a done job created after its
  revision), and a failed job's part comes back `RetryAfter` (24 hours)
  after its `finished_at`. Writes after the failed job's creation follow
  the usual cadence. All of it is read from `droid_jobs` each pass, one
  grouped query for the bounty jobs and one for the probe jobs created
  since the oldest waiting record, so a restart comes to the same
  answer, and nothing is stored. `organisation-audit` and `findability`
  already ran by the clock.

### Build decisions (#415, 3.4)

These replace the proposal sections above; the plan with every ruling
is `docs/changes/415-droid-direct-changes/plan.md`.

- **Every allowed change is applied directly**, in the report's
  transaction, as a write carrying the job's ID. `tidy` may revise any
  record kind, withdraw and note; `bounty-upkeep` corrects the state
  record, files, describes and notes; `organisation-audit` withdraws,
  files into any named bounty, hides chain codes and notes. Filing moves
  only records with no bounty, as before. Probes, labels and links are
  unchanged.
- **`propose` is unwrapped** so 3.3 runners keep working: it is applied
  as the action it wraps. A wrapped action the job can't make, or one
  that would need evidence (a proposal can't carry any), is listed in
  the outcome's `skipped` and the rest applies.
- **Rule 2: a change to the user's own needs evidence.** Revising,
  withdrawing or correcting a decision, a preference or a record with
  basis `user-direction` names 1 to 5 evidence records. Each is a
  different record, current (visible, one head, no placement conflict),
  in the job's bounty or signet-wide, and its head was written after the
  target's head, through `mcp`, `page` or `cli`, by no droid job. A
  direct action that fails refuses the whole report as `input.invalid`.
  The evidence is kept in the job's outcome and shown by
  `upkeep_changes`. A revised user-direction record keeps its basis.
- **A revert or a decline sticks.** For each record, the server reads
  the owner's reverts (`cli` writes with no job ID whose reason starts
  `revert upkeep job `) and the declined proposals from before 3.4, in
  three groups: content (revise, state), visibility (withdraw) and move
  (file). An action in a group with a revert or decline newer than the
  record's last write by a person or agent is skipped. A revert's own
  writes don't count as that write (plan review L6), so reverting a
  second job doesn't lift the first one's skip, and a system or droid
  write doesn't either. Nor are they evidence: a revert puts old
  content back. A reverted revision also skips a withdrawal
  (L5).
- **Notes are journal entries of kind `droid-note`**, in the job's
  bounty, or for an audit the named record's bounty or signet-wide.
  They aren't search-indexed, `search` and `memory_context` never serve
  them, and they don't count toward the bounty-upkeep trigger;
  `bounty_prime`'s journal and `get` show them with their kind; other
  writers can't use that kind.
- **A chain-code hide keeps everything.** The audit's `remove_chaincode`
  appends a hide to `chaincode_hides` (schema step 10): the chain code
  leaves search and serving, and its text and snapshot stay, so a revert
  unhides it exactly. Any write that cites the chain code again,
  restores or unarchives something that cites it, or captures its bytes
  again unhides it in the same write ([chain codes](12-chain-codes.md)).
- **Revert by job undoes every kind**, found by `writes.job_id`: a
  revision is superseded by a copy of the previous one (citations,
  evidence sources and puck reference included), a record the job made
  is withdrawn, a withdrawal is restored, a move is moved back, a hide
  is unhidden. A part someone changed since is left, with a note why.
  Bounty names, notes and probes are listed and left.
- **Caps.** Per job, at most 10 direct revisions and 10 wrapped
  proposals. `bounty_daily` counts a bounty's applied changes in a day,
  and the new `signet_daily` (default 20, at most 100) counts
  signet-wide jobs'. Probes and labels aren't counted. The open-proposal
  gate on queueing is gone.
- **Open proposals are applied once, at upgrade.** The droid's first
  upkeep pass on 3.4 applies each open proposal that still passes 3.4's
  checks, in its own transaction under the proposal's job and the
  original author, with `via` system and the reason `upkeep: <type>:
  proposal <id> applied at upgrade: <reason>`; the rest lapse. A crash
  midway resumes on the next pass, and each proposal holds the signet's
  lock for its own transaction only. A removal of a chain code whose
  removal the user declined before lapses. `proposal_decide` still
  decides one left open.
- **What changed.** `upkeep_changes` (and `mandalore upkeep changes`)
  lists the droid's writes since a time, oldest first, each with its job,
  kind, before and after (cut to 200 bytes), reason, evidence and the
  revert that undid it. Pages hold at least 100 changes and never split
  a write; the cursor is the write's time and order.
- **The Creed goes to version 11.** The `proposals` duty is removed and
  `upkeep_changes` joins the calls.

## Reasons

- Keeping models out of the server keeps it small and provider-neutral; any
  harness the user already trusts can do the judgement.
- Reporting actions in one batch lets the server enforce the contract on the
  whole job, rather than trusting each write.
- Labelled revisions are reversible by construction; anything that can't be
  cheaply reversed, or that overrides the user, waits for the user.

## Alternatives rejected

- **A model inside the server** (or a server-run agent). Settled by the
  requester: no built-in model; running agent sessions is out of scope.
- **The droid writing through ordinary tools.** Each write would pass on its
  own, and limits per job couldn't be enforced.
- **Automatic organisation fixes.** Merging or renaming bounties guesses at
  the user's intent; the droid still can't do either.
- **Proposals delivered outside sessions** (a review page). The user
  decides where the work is; a page can come later. From 3.4 there are no
  new proposals: the owner reads `upkeep_changes` and reverts by job.
- **Keeping proposals for the user's own records** (3.4). The proposals
  went unanswered; evidence plus a revert that sticks gives the user the
  same last word without a queue.

## Open questions

- **Duplicate detection.** Should the server pre-compute candidate pairs by
  embedding similarity and hand them to `tidy`, rather than leaving the
  droid to search? Probably yes; measure the droid's cost first. (Build 2:
  the droid searches; no pairs are handed over.)
- **Several droids.** Settled in build 2 as far as the contract goes: claim
  takes job types, and each droid holds one job of each type at a time
  (one in all before 3.3.2), so a local model
  for probes and a stronger harness for tidying can share the queue. What
  remains is whether an owner wants it.
- **Proposal fatigue.** Settled in 3.4: no proposals are made.
