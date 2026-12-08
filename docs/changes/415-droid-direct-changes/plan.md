# Plan: droid jobs apply changes directly; proposals retired

## Issue

Refs #415. From 3.4.0 the droid's reports change memory directly instead
of making proposals: every allowed action is applied as a write carrying
the job's ID, a change to the user's own records needs a newer record as
evidence, every kind of droid write can be undone by job ID, and a new
read lists what the droid changed. Open proposals are applied or lapsed
once at upgrade. It ships as 3.4.0 (`VERSION` and release notes in this
PR). The droid's prompts and the daily summary page are out of scope.

**Rollback is by snapshot only.** Hiding chain codes needs a new table,
so 3.4.0 adds schema step 10, and 3.3.x refuses to open the upgraded
signet. Going back to 3.3.x means restoring the pre-upgrade snapshot,
losing every write since the upgrade (Rollback). This is the same rule
3.2.0 set; the release notes open with it.

## Decisions

### 1. What each job type may do, applied directly

Every action is applied in the report's transaction under the job's
provenance (the writes row carries `job_id`, as today). No action becomes
a proposal. Requester ruling C1: the audit may hide chain codes, withdraw
and file; rule 2 applies everywhere; bounty-scoped jobs keep their scope.

| Job type | Kinds | Where |
|---|---|---|
| `tidy` | `revise` (any record kind), `withdraw`, `note`, `propose` (unwrapped) | records in its bounty |
| `bounty-upkeep` | `state`, `file`, `describe`, `note`, `propose` (unwrapped) | its bounty; `file` moves a signet-wide record into it |
| `organisation-audit` | `withdraw`, `file`, `remove_chaincode` (a hide), `note`, `propose` (unwrapped) | any record; `file` into any named bounty; its removal candidates |
| `probe-questions`, `findability`, `link` | unchanged | unchanged |

- Today `tidy` may revise only `fact` and `project-state` records
  directly. The `fixable` list goes: under the propose path it could
  already ask to revise any kind, and rule 2 now guards the user's own.
- **`propose` is unwrapped (ruling C4).** A `propose` action is applied
  as the action it wraps, under the same checks, so 3.3 runners keep
  working until the runner moves to direct actions. A wrapped action the
  job may not make directly (an audit's `revise`, a bounty job's `file`
  into another bounty) or that fails rule 2 is **dropped, not refused**:
  it is listed in the outcome's `skipped` with its reason, and the rest of
  the report applies. A direct action that fails rule 2 refuses the whole
  report as `input.invalid` (decision 2), as the issue asks. The
  distinction is there because a 3.3 runner can't name evidence, and
  refusing its whole report would fail every one of its audits after
  three leases.
- **`note` becomes a journal entry of kind `droid-note`** (issue point
  3, recommended). It goes in the job's bounty; an audit's note goes in
  the named record's bounty, or signet-wide when the record has none or
  no record is named (`journal_entries.scope` may be NULL, and 3.3's
  journal reads accept a NULL scope). Its summary is the note's reason,
  its write carries the job ID.
  - **Not memory (plan review M4).** A `droid-note` is an upkeep
    finding, not something the user or an agent established, so it isn't
    search-indexed (`journalItem` returns no piece for it), and
    `search` and `memory_context` never serve it. `bounty_prime`'s recent
    journal lists it with its kind `droid-note`, so an agent starting on
    the bounty sees the droid's findings labelled as the droid's;
    `upkeep_changes` lists it too.
  - **Not a trigger.** The bounty-upkeep trigger counts only journal
    entries whose write has no `job_id`, so the droid's notes never queue
    its own next job, and a bounty-upkeep job's journal inputs leave them
    out.
- **`remove_chaincode` becomes a hide** (requester ruling; decision 4).
  It may name only one of the job's removal candidates, and is applied
  only if the chain code still exists, isn't hidden or removed, nothing
  current cites it, and its newest capture is at least 7 days old.
- **Outcome.** `applied` lists every write's ID: revisions, visibility
  events, moves, bounty names, chain-code hide events and journal
  entries. `converted` stays and is always 0; `proposals` stays and is
  always `[]`; `repeated` and `over_open_limit` stay at 0. A 3.3 runner
  that reads them sees zeros and an empty list. New fields: `skipped`
  (dropped wrapped actions, each with a reason) and `evidence` (applied
  ID to the evidence record IDs it named, for the listing).
- `withdraw` needs the record's current content and visibility heads, as
  a proposal's did. `file` needs its move heads, as today.

### 2. Rule 2: a change to the user's own needs evidence

- **Which records (ruling B5):** a record is the user's own when its
  current head has basis `user-direction`, or its kind is `decision` or
  `preference`, whatever its basis (today's `protected()`). Rule 2 covers
  `revise`, `withdraw` and a `state` correction of such a record. Filing
  (moving) one needs no evidence.
- **The action names evidence:** a new field `evidence`, a list of 1–5
  record IDs. Without it, a direct action on the user's own is refused as
  `input.invalid`: "revising or withdrawing a record the user stated
  (basis user-direction, or a decision or preference) needs evidence:
  name a newer record that shows it is outdated or contradicted".
- **Each evidence record must (ruling B2):** exist; be a different record
  from the target; not be withdrawn; have one content head, no visibility
  conflict and no move conflict; be one the job can read (for a bounty
  job, in its bounty or signet-wide; for the audit, anywhere); and have a
  current head written by a write with no `job_id` whose `via` is `mcp`,
  `page` or `cli`, so neither a droid job (this one or any other), an
  adoption sync, a migration nor a system step can supply it.
- **"Newer" (B1):** that head's write comes after the write of the
  target's current head, by `writes.rowid`, the signet's write order (as
  `NewestFirst` and the link rule order writes). Not write time (clocks
  can tie or step back) and not record ID (ULIDs order only to the
  millisecond, and a record's ID is its first revision's age).
- **Why "any droid job", not just this one:** otherwise one job could
  write a state record and a later job cite it to change the user's own.
  Every droid write carries a job ID, so the check is one column.
- **Untrusted text:** the server checks only the evidence's provenance
  and order; whether it really contradicts the target is the droid's
  judgement, which the listing shows and revert undoes.
- **Where it's checked (B4):** in the report's transaction, as the head
  checks are today. The report holds the store's writer lock and the
  signet's lock, so no write lands between the read and the apply.
- **Where it's kept:** the change reason, `upkeep: <type>: <reason>
  (evidence: record-…)`, which every reader of history already shows, and
  the outcome's `evidence` map, which the listing reads.

### 2a. A revert or a decline sticks (plan review M1)

The owner's "no" holds for record changes as it does for hides. An
action is **skipped**, listed in the outcome's `skipped` with the reason
"reverted by the owner" or "declined by the user", never refusing the
report, when its record has:

- a revert of a droid change of the same group: a revision (revise or
  state correction), a withdrawal, or a move (file). A reverted
  revision also blocks a withdrawal of that record (plan review L5): the
  owner kept the record's content, so withdrawing it is the same "no" by
  another route. A revert's write is one on the record's own revisions,
  visibility events or moves whose change reason is `revert upkeep job
  <id>` and whose write is via `cli` with no `job_id` (L4), read by the
  existing per-record indexes; or
- a declined proposal of the same group on that record (the `proposals`
  table is frozen after the step: no new proposals are made, so this
  is one read of a small, fixed table per report, as `knownProposals`
  read it).

The skip lifts only when the record itself gets a qualifying write after
the revert or decline: a revision, visibility event or move on that
record, written via `mcp`, `page` or `cli` with no `job_id` (L4), so the
user or an agent corrected, withdrew, restored or moved it since.
A revert-shaped write (the revert reason on a `cli` write with no
`job_id`) doesn't count either (L6): the owner reverting job B's move of a
record doesn't lift the skip job A's reverted revision set on it.
Adoption syncs and system writes don't count, and neither does newer
evidence elsewhere (plan review M6): evidence written after the "no" is
just as much the droid's judgement as before it. A record the user has
touched since is a new decision; anything else is the same "no". For chain codes, a declined removal proposal
counts as an unhide does: the scan never offers it again (decision 4).

`knownProposals` and `key` stay, narrowed to declined proposals.

### 3. How a revised record of the user's own reads (B6)

A droid revision of a record whose head is `user-direction` keeps basis
`user-direction` (and its confidence, volatility and sensitivity): the
record still states the user's direction, corrected by the user's own
newer record. The parent link keeps the old text, so `get`'s history
shows exactly what changed; the change reason says why and names the
evidence; the listing shows the before and after summaries. Revisions of
other records keep today's basis `inference`.

### 4. Chain-code hide (requester ruling (a))

- **Storage (prep 2 item 1).** A new history table,
  `chaincode_hides(event_id PK, chaincode_id, parent_id UNIQUE, action
  'hide'|'unhide', reason, write_id)`, events with a parent chain as
  `link_events` have. A chain code is hidden while its newest event is a
  hide. It gets the append-only triggers, its key guard (`AddKeyGuard`),
  an index by chain code, `tablesAddedBy[10]`, the backup drill's table
  map and its hand rollback (`stepSixTodos`), `stepIndexes` and
  `indexesAfter`. No removal row is written, so `chaincode_text`'s
  delete trigger (removal only) never lets a hide delete text, and the
  blob liveness rule (chain codes without a removal are live) already
  keeps a hidden chain code's snapshot: the sweep never marks it, with no
  trigger change.
- **Never purged.** Nothing deletes a hidden chain code's text or bytes.
  It keeps counting toward the chain-code storage total.
- **Served again when cited (ruling point 2): explicit unhide events.**
  Any write that makes a hidden chain code cited by a current version
  writes an unhide event in the same write, so state changes only through
  attributable writes (the reviewer's recommendation). The paths:
  a new revision or block version with citations (given or carried
  forward); restoring a withdrawn record whose head cites it; a puck
  version that unarchives a puck whose current blocks cite it; a capture
  of the same bytes (the agent wants it); a bookmark import that reuses
  it. One helper (`unhideCited`) runs in each. Withdrawing the citing
  record later doesn't hide it again: only a new droid job does.
- **Belt and braces.** Reading a record's citations shows a hidden chain
  code's text (it still exists), so no record ever shows a citation
  without its quote, even if a path were missed. The database check gains
  "a current version cites a hidden chain code", which would name a missed
  path.
- **Index.** A hide removes the chain code's pieces from the search index
  in the same transaction; an unhide (revert, re-citation, capture)
  reindexes them in its transaction. The index reads context labels
  from `context_labels`, which a hide doesn't touch, so the labels count
  again. Findability doesn't offer a hidden chain code's pieces and
  refuses to label one, as for a removed one.
- **Reverted hides stay.** After a hide is reverted (or a chain code
  unhidden any way), the audit never offers it again: the owner has
  decided.
- **The exclusion is in the scan's SQL (plan review M2).**
  `sqlRemovalScan` stops reading after 220 rows, oldest first, so a Go
  skip would let hidden and once-unhidden chain codes fill those rows
  for good (about 11 audits at the cap of 20). The scan gains `AND NOT
  EXISTS (SELECT 1 FROM chaincode_hides h WHERE h.chaincode_id =
  c.chaincode_id)`, read through `chaincode_hides_by_chaincode`, and
  `AND c.chaincode_id NOT IN (SELECT value FROM json_each(?2))` for the
  chain codes of declined removal proposals, read once per scan from the
  frozen `proposals` table. The Go `skip` goes. A query-plan test checks
  the index is used.
- **Chain codes removed before 3.4** keep their removal row and have no
  text; nothing changes for them, and their blobs go as today. They are
  "removed before 3.4" in every reader. A revert can't reach them: the
  removal was an agent's accepted proposal, with no job ID.

Every reader that asks "is it removed" (prep 2 item 2), with its rule
after this change (hidden, removed before 3.4, live) and its test:

| Reader | Hidden | Removed before 3.4 | Test |
|---|---|---|---|
| `bookmark_import.go:29` (find bookmark by URL) | reused, unhidden by the import's citation | skipped (new chain code), as today | import over a hidden bookmark |
| `chaincodes.go:95` (capture dedupe by bytes) | reused and unhidden | new chain code, as today | capture of a hidden chain code's bytes |
| `chaincodes.go:256` (storage total) | counted | not counted | storage total with a hidden one |
| `chaincodes.go:316, 331` (`get` of a chain code) | metadata, `hidden: true`, the hiding job, no text | as today | get of each |
| `citations.go:125-132` (cited text) | text read | none, as today | a citing revision's quote over a hidden one |
| `citations.go:285` (citing refused) | allowed, unhides | refused, as today | cite a hidden one |
| `citations.go:437-441` (carry forward) | carried | dropped, as today | revise a record citing a hidden one |
| `citations.go:483-486` (removed marks) | marked hidden, not removed | as today | history view |
| `citations.go:626, 652` (citation check) | checked (has text) | skipped, as today | database check |
| `item_checks.go:32-35` | a hidden one has text; new rule: no current version cites a hidden one | as today | database check |
| `labels.go:178`, `droid.go:1772` | label refused; revert notes "hidden" | as today | label a hidden piece |
| `searchindex/items4.go:157` | not indexed | not indexed | hide, unhide, search |
| `signetdb/blobs.go:60` (`ServedBlob`) | refused while only hidden or removed chain codes name it | as today | snapshot fetch |
| `schema.go:546-549` (`liveBlob`, sweep) | live: unchanged | dead, as today | 30-day sweep keeps it |
| `schema.go:570` (text delete trigger) | unchanged; a hide writes no removal row | unchanged | hide leaves the text |
| `chaincode_removal.go` (candidates, state) | not a candidate; once unhidden never again | not a candidate | audit scan |
| `drill.go:397` | the drill compares `chaincode_hides` rows | unchanged | drill |

`RemoveChaincode` and `putChaincodeRemoval` are no longer called
(decision 6 turns accepted removals into hides) and are deleted.

### 5. Revert by job undoes every kind (A1-A7)

`mandalore upkeep revert JOB` (owner-only, ruling A8; `memory_link`'s
`withdraw_job` stays links-only) finds the job's writes by
`writes.job_id`, not the outcome, through a new partial index. So it
finds the report's writes and the one-time step's writes alike (decision
6), and compaction never matters (A6; no new compaction). Each change is
undone in its own transaction, only while the job's write is still the
current state of what it changed; otherwise it is listed "changed since:
left as it is". A second run reports each undone change as "already
reverted".

| Kind | Undo | Exactness |
|---|---|---|
| revision (revise, state correction) | a correction superseding the job's revision while it is the only head | kind, summary, body, basis, confidence, volatility, sensitivity, scope (where the record is now), citations (chain code, locator, quote) and evidence sources (`revision_sources`) copied from the revision before, puck refs too. Today's revert copies text and evidence fields but carries the droid revision's citations and drops sources; a new internal write option copies them from the named revision. Citations of chain codes removed before 3.4 can't be written again; such a revert says so (A2) |
| withdrawal | a restore while the job's event is the only visibility head and the content heads are unchanged | visibility back to visible; the restore unhides any hidden chain code the head cites (decision 4) |
| move (file) | a move back while the job's move is the only move head and the content heads are unchanged | today's `revertMoves`, without its "the user's own record now" refusal: the droid moved it, so moving it back is the undo (A4) |
| chain-code hide | an unhide while the job's hide is the newest event | text, snapshot, index and labels back; "already visible" when a citation or another revert unhid it first |
| link | unchanged (`revertLinks`) | as #407 |
| new state record | a withdrawal while the job's revision is its only head | restorable later; nothing deleted |
| context label | unchanged (`revertPieceLabels`) | as today |
| bounty name (`describe`) | left alone, listed | no earlier name to return to; nothing destroyed; rename with `bounty_save` |
| probe questions | left alone, listed | the droid's own retrieval tests, not memory; retiring is one-way, as today |
| `droid-note` journal entry | left alone, listed | journal entries are append-only and change nothing |

**The cycle (A1, prep 2 item 6).** Job W withdraws record R, the only
current citer of chain code C; a week later audit job H hides C.
Reverting W first restores R, whose restore unhides C (an unhide by the
revert's write); reverting H then reports C "already visible". Reverting
H first unhides C; reverting W restores R, and C needs nothing. Either
order ends with R visible and C served with its text. A droid revision
never drops a citation (it carries its parent's), so the revision form
of the cycle can't arise; the test covers it anyway.

### 6. The one-time step for open proposals (D1-D6)

- **Where:** the droid's upkeep (`droidUpkeep`), in place of
  `LapseStale`, under the signet's lock. A started server runs every
  upkeep task once at start, so it runs right after the upgrade, and
  again on every pass while any proposal is open. No CLI command.
- **Per proposal, oldest first** by its creating write's order, each in
  its own transaction that applies the action and marks the proposal in
  the same commit. A crash midway leaves each proposal either done or
  open; the next pass continues. With none open, it is one count query.
- **Accepted:** the proposal's heads all still match (today's
  `unchanged`), it doesn't touch the user's own (old proposals name no
  evidence, so every one on a user-direction, decision or preference
  record lapses, B7; the live count is the requester's), and the action
  applies under decision 1's rules for its job's type at the time of the
  step. A second proposal on a record the first one changed lapses on its
  heads (D2).
- **Lapsed:** anything else, including a removal whose chain code is
  cited, hidden, removed or captured since (age and citations checked
  again at apply time, D5) and a `file` whose bounty is unnamed now.
- **Notes** become `droid-note` journal entries as in decision 1;
  signet-wide when they have no bounty (D4). Removals become hides.
- **Provenance (D3, A7):** each write copies the proposal's creating
  write's `device_id`, `actor`, `harness`, `model` and `job_id`, with
  `via` `system` and no sessions; the change reason is `upkeep: <type>:
  proposal <id> applied at upgrade: <reason>`. Revert and the listing find
  it by the job ID. The proposal gets `state = 'accepted'` and
  `decided_write` = that write.
- **Limits:** the step isn't counted against the daily caps (it is a
  one-time backlog, at most 200 proposals by `MaxLimits.OpenProposals`).
- **`proposal_decide`** stays and works on any proposal still open,
  applying as the asking agent as today, except that accepting a removal
  writes a hide. After the step none are open, so it returns each
  proposal's recorded state.

### 7. What the droid changed (E)

- **MCP:** a new read tool, `upkeep_changes {since, cursor?}`: the
  droid's writes at or after `since` (RFC 3339), oldest first, 100 per
  page with a cursor (the write's rowid). Every client that can read the
  signet sees it; there are no per-bounty read grants. The Creed names it.
- **CLI:** `mandalore upkeep changes --config FILE [--signet SLUG]
  --since TIME`, the same rows as JSON, every page.
- **Each change:** `at`, `job_id`, job type, `kind` (revise, state,
  withdraw, move, hide, link, describe, note, probe, label), what it
  changed (record, chain code, link, bounty or piece), `before` and
  `after` summaries, the reason, the evidence IDs, and `reverted_by` when
  a revert undid it. Summaries are cut to 200 bytes.
  - revise and state: the record's summary before and after;
  - withdraw: the record's summary, `before: visible`, `after: withdrawn`;
  - move: the summary, the scope before and after;
  - hide: the chain code's title and URL, `served` then `hidden`;
  - link: both records' summaries and the type, before empty;
  - new state record, note, describe, probe, label: after only.
- **Cost:** one indexed range read of `writes` by time where `job_id IS
  NOT NULL` (a partial index; the query repeats its condition, so SQLite
  uses it), then each change by its table's write index. Today only
  `revisions`, `visibility_events` and `record_moves` have one, so step
  10 adds `<table>_by_write` on `bounty_labels`, `record_links`,
  `link_events`, `context_labels`, `probe_questions`, `journal_entries`
  and `chaincode_hides` (plan review M5); revert by job reads the same
  indexes. A query-plan test (`indexed`, as #392's) checks every query
  the listing and revert run. Measured in the PR on writes made by real
  reports.

### 8. Creed, `memory_context` and `bounty_prime`

- The `proposals` duty is removed and `creed.Version` goes to 11 with
  its `dutiesByVersion` entry; every fitted harness is told to refit once.
- `creed.md`'s droid section says the droid applies its changes itself,
  each carrying its job ID, a change to the user's own needs a newer
  record of theirs as evidence, the owner undoes a job with `mandalore
  upkeep revert`, `upkeep_changes` lists what changed, and a user's
  correction in conversation is saved as a newer record (the `decision`
  duty already says so). The "Decide upkeep proposals" line goes.
- `memory_context`'s proposal lines already appear only while proposals
  are open; they stay as they are, so after the step they never show.
- `bounty_prime` leaves out its `proposals` field when none are open; its
  description says "open proposals, if any remain from before 3.4".
- Tool descriptions: `droid_report` (direct application, rule 2,
  evidence, propose unwrapped, notes as journal entries), `proposal_decide`
  (kept for proposals made before 3.4), `droid_claim`'s instructions per
  type (`droidInstructions`), and the upkeep health line drops "proposals
  open" when none are.

### 9. Caps (ruling C2) and configuration (C3)

- Per job, unchanged: direct actions up to `limits.revisions` (10) and
  unwrapped proposals up to `limits.proposals` (10), so a 3.3 runner's
  report stays within its limits. The claim shows both, as today.
- Per bounty per day: everything in `applied` counts toward
  `bounty_daily` (20), withdrawals, hides, moves, notes and names
  included; probes, labels and links don't, as today.
- Signet-wide jobs (the audit) get their own day cap, a new limit
  `signet_daily`, default 20, maximum 100, counted over done signet-wide
  jobs' `applied` since midnight UTC.
- `proposals` and `open_proposals` stay valid configuration and keep
  their checks, so a 3.3 config file loads; `open_proposals` is no longer
  used. Queueing tidy, bounty-upkeep and audit jobs no longer waits on
  the open-proposal count (`proposing` in `Triggers.Queue` goes; plan
  review L3). A config that sets `signet_daily` won't load on 3.3.x (an unknown
  field); the release notes say so.

## Files that change

- `internal/droid/droid.go`: kinds per type, unwrapping, rule 2,
  `evidence` on `Action`, the outcome fields, direct withdraw, hide and
  note, the caps, `Revert` by job ID for every kind, the one-time step
  (replacing `LapseStale`), `Decide`'s removal as a hide, the audit's
  candidate exclusion moved into the scan's SQL, the skip rule for
  reverted and declined changes (decision 2a), the bounty-upkeep trigger
  without droid notes, the queue's open-proposal gate removed; `fixable`
  goes.
- `internal/droid/changes.go` (new): the listing.
- `internal/memory`: `chaincode_hides` writes (hide, unhide, the
  `unhideCited` helper) and every reader in decision 4's table; the
  revision copy option revert uses; `RemoveChaincode` deleted.
- `internal/searchindex/items4.go`: hidden chain codes aren't indexed.
- `internal/signetdb`: step 10 (`chaincode_hides` with triggers and key
  guard, `writes_by_job` and `writes_by_droid_time` partial indexes,
  the write-ID indexes of decision 7), `tablesAddedBy`, `ServedBlob`.
- `internal/searchindex/index.go`: a `droid-note` journal entry gets no
  piece.
- `internal/backup`: the drill's table map and hand rollback.
- `internal/server`: `droid.go` (report outcome, release unchanged,
  instructions, `proposalDecide`, `bountyPrime`), `tools.go` and
  `tools3.go` (descriptions, the new read tool), `upkeep.go` (the step,
  health line), `creed.go` (duty to tool map), the `upkeep changes`
  serving function.
- `internal/creed`: duties, `Version` 11, `creed.md`, `Tools()`.
- `cmd/mandalore/serve.go`: `upkeep changes`, usage text.
- Docs: `docs/design/3.0/11-droid.md`, `12-chain-codes.md` (removal
  becomes a hide), `01-data-model.md` (the new table and indexes),
  `05-mcp-surface.md`, `docs/interface.md`, `docs/server.md`,
  `docs/releases/3.4.0.md`, `VERSION` 3.4.0 and the version pointers;
  lessons in `docs/repository.md`.

### Callers traced (F)

| Shared code | Callers | Effect |
|---|---|---|
| `Batch.Remember` | report (revise, state), `Decide`, `Revert`, the remember API, fixtures | only `Revert` uses the new copy option; the others write as today |
| `Batch.Visibility` | `Decide`; now the report and the step (withdraw) and `Revert` (restore) | the restore path gains `unhideCited`, so every restore, an agent's too, unhides what it cites |
| `Batch.Move` | report, `Decide`, `revertMoves`, fixtures | unchanged |
| `RemoveChaincode` | `Decide` | deleted; `Decide` hides |
| `protected()` | report, `revertMoves` | report: rule 2; `revertMoves` no longer uses it |
| `Open` | `bounty_prime`, `proposalLines` | unchanged; empty after the step |
| `LapseStale` | upkeep | replaced by the step |
| the proposals count | upkeep health, `Queue`'s `Open` | shown only while non-zero |
| `knownProposals`, `key` | report | narrowed to declined proposals, for decision 2a |
| `removalCandidates`, audit candidate skip | report, `auditCandidates` | hidden, once-unhidden and declined chain codes excluded in `sqlRemovalScan` itself; the Go skip goes |
| journal trigger scan (`Triggers.Scan`) | upkeep | entries whose write has a `job_id` don't count |
| `journalItem` (search index) | every journal write, reindex | no piece for `droid-note` |
| `Triggers.Queue`'s `proposing` gate | upkeep | removed |
| citation writes (`putCitations`) | `memory_save`, `puck_save`, bookmark import, revert | gain `unhideCited` |
| `refusedToDroid` | the call path | unchanged: the droid still writes only through `droid_report` |
| backup drill tables | drill | gains `chaincode_hides` |
| Creed `proposals` duty | `creed.go` duty map, `dutiesByVersion` | removed |

## Order of work

1. This plan alone, as a draft PR.
2. Schema step 10 with its upgrade tests (rollback helpers, drill).
3. Hide and unhide in `internal/memory`, every reader of decision 4's
   table, `unhideCited` on each path, with their tests.
4. Direct application, rule 2, notes, caps and unwrapping in the droid
   package, tests first for each kind.
5. Revert by job ID for every kind, then the cycle tests.
6. The one-time step, with its crash and rerun tests.
7. The listing (droid package, server tool, CLI).
8. Creed 11, descriptions, `bounty_prime`, health line.
9. Docs, release notes, `VERSION`; `bin/ci`, `bin/sdlc check`,
   `govulncheck`, `bin/check-current-docs`; simplify; a fresh-context
   `REVIEW.md` pass with the security pass; ready.

## Risks

- **More write authority for the droid** (security). It may now withdraw
  and move records and hide chain codes without a person. Bounds: kinds
  per type (decision 1), scope (bounty jobs stay in their bounty), rule 2
  for the user's own, the day caps, and the fact that nothing is
  destroyed and every change is undone by job ID. The droid can't supply
  its own evidence (any write with a job ID is refused as evidence).
  Agents can't revert jobs (owner-only CLI), so an agent can't undo the
  owner's corrections through this path.
- **A missed re-citation path** would leave a cited chain code hidden
  from search and `get`. The citing record still shows its quote, the
  database check names it, and each path has a test.
- **Old runners.** A 3.3 runner's proposals are applied directly; one
  that fails rule 2 or the job's kinds is dropped with a reason, never
  refusing the report. Its tidy reports' revisions of non-fact records
  that it used to propose are applied now: that is the change asked for.
- **The schema step blocks rollback** (Rollback).
- **Race-step budget.** `internal/server` is near its limit. New rules are
  tested in `internal/droid`, `internal/memory` and `internal/signetdb`.
  Server tests (the tool, the step at start, `bounty_prime`) call
  `g.call` on a server that isn't started where they can, start with
  `plainBuildOnly(t)` and join the plain-build pattern; the receipt
  states both race halves' times.
- **Costs** are measured on rows made by real reports, claims and
  reverts, never seeded rows: the report with rule 2, the listing, revert
  by job, the step with 200 open proposals.

## Proof

All on synthetic signets, through the real queue, claim and report code
with an injected clock, logs kept outside the repository.

- **Each kind applied and reverted** (issue acceptance 1): revise (with a
  record that cites a chain code and has evidence sources: every field
  in decision 5's table compared before and after), state correction, new
  state record, withdraw, file (of a user-direction record too, A4),
  hide, link, describe, note, probe, label; each write carries the job ID;
  a second revert says "already reverted"; a change made since is left
  with a note.
- **Rule 2** (acceptance 2): a revise of a user-direction record, a
  decision and a preference without evidence is refused as
  `input.invalid` with nothing written; with valid evidence, applied,
  basis kept. Refused evidence: older, the same record, withdrawn, in
  conflict, outside the job's bounty, written by this job, by another
  droid job, by an adoption sync. A wrapped proposal failing rule 2 is
  skipped with a reason and the rest applies.
- **The one-time step** (acceptance 3): matching proposals of each kind
  applied under the original job's provenance and accepted; stale ones
  lapsed; ones on the user's own lapsed; a removal whose chain code was
  captured since lapsed; a crash after N proposals (an injected failure)
  then a rerun finishes the rest with no duplicate; revert of the
  original job finds the step's writes.
- **A "no" sticks (M1):** for each of revise, state correction,
  withdraw and file: after `upkeep revert`, the next job's same action is
  skipped with "reverted by the owner"; after a declined proposal (made on
  3.3.2's code, then the upgrade), skipped with "declined by the user";
  each lifts after a qualifying write to the record (an agent's
  revision, withdrawal or move via MCP), and does **not** lift for an
  action naming evidence newer than the revert or decline, nor after an
  adoption sync or system write; the rest of the report applies. After a
  reverted revision, the next job's withdrawal of that record is skipped
  until a qualifying write (L5).
  After the owner reverts job A's revision of a record and then job B's
  move of it, A's skip still holds: B's revert doesn't lift it (L6).
- **Candidates (M2):** 250 chain codes hidden and unhidden through real
  audit reports and reverts, older than one real candidate: the next
  audit's inputs hold the candidate; a declined removal's chain code is
  never offered; the scan's query plan uses `chaincode_hides_by_chaincode`.
- **Droid notes (M4):** five `droid-note` entries in a bounty don't queue
  a bounty-upkeep job and aren't in its inputs; five agent entries do;
  `search` and `memory_context` don't return a note; `bounty_prime` lists
  it with kind `droid-note`.
- **The listing** (acceptance 4): since a time, every kind, before and
  after, evidence, `reverted_by`, paging.
- **Chain codes:** the cycle in both orders; every row of decision 4's
  table; the sweep run 31 days later keeps a hidden chain code's blob;
  `ServedBlob` refuses it while hidden and serves it after an unhide.
- **Compatibility:** the 3.2 golden and 3.3 droid tests pass unchanged
  except where the plan changes behaviour (listed in the PR); a 3.3-style
  report with `propose` actions applies.
- **Upgrade:** step 10 from a 3.3.2 signet with open proposals, its
  snapshot named `pre-v10`; the drill passes across it.
- `bin/ci` with both race halves' times, `bin/sdlc check`,
  `govulncheck`, `bin/check-current-docs`.

## Rollback

3.3.x can't open a signet 3.4.0 has upgraded (schema 10): the server
refuses that signet with "database schema is newer than this binary
supports". Rolling back means stopping 3.4.0, restoring the
`signet.db.pre-v10-<time>` snapshot the upgrade writes (or an export taken
with 3.3.x before upgrading), and starting 3.3.x. Every write since the
upgrade is lost, the droid's included. In the restored signet:

- open proposals are open again, as before the upgrade, and nothing is
  hidden: chain codes the droid hid on 3.4 are served and indexed by
  3.3.x as they were (the requester accepted showing them again);
- a 3.3 runner works as on 3.3.x; a runner already moved to direct
  actions gets 3.3's refusals (`evidence` and the new kinds are unknown).

A config file that sets `signet_daily` must drop it before 3.3.x loads it.

The requester accepted this (M3): they check the candidate on a copy of
live data before the go and watch the first hour after the swap.

## Requester rulings

Relayed by the lead, final:

- **Chain-code removal:** option (a), hide and never purge; a hidden
  chain code cited again is served again; rollback showing hidden ones
  again is accepted (decision 4).
- **A8:** reversal of record writes stays owner-only through `mandalore
  upkeep revert`; `memory_link`'s `withdraw_job` stays links-only.
- **B2:** evidence is a live, different record the job can read, whose
  current head includes at least one write no droid job made.
- **B5:** rule 2 covers basis `user-direction` and the kinds `decision`
  and `preference` whatever their basis; filing needs no evidence.
- **C1:** the audit may hide chain codes, withdraw and file; rule 2
  everywhere; bounty-scoped jobs keep their scope.
- **C2:** every applied action counts toward the caps; the audit's
  signet-wide cap starts at 20 a day.
- **C4:** a `propose` action is unwrapped into the direct action it
  wraps, under rule 2.
- **M3 (plan review):** option (a), the new table in schema step 10.
  Rollback to 3.3.x by snapshot only is accepted: the requester checks
  the candidate on a copy of live data before the go and watches the
  first hour after the swap (Rollback).

Narrowings of the rulings, agreed by the reviewer and passed to the
requester by the lead:

- **C2 (L1):** probes, labels and links stay outside the day caps: each
  already has its own cap (50 probe actions and 20 labels a report, the
  link job's own limits), and they add to what a record has without
  changing it (decision 9).
- **B2 (L2):** evidence must come from a write via `mcp`, `page` or
  `cli`, so adoption, migration and system writes, which B2's wording
  would accept, can't supply it (decision 2).

## Reviewer prep, answered

- **A1** hide storage, sweep, guards, drill, check, reindex with labels,
  the cycle: decision 4, decision 5 (the cycle).
- **A2** revision citations and sources: decision 5's table.
- **A3** withdrawal revert: decision 5.
- **A4** moves of the user's own: decision 5; Proof.
- **A5** state record, bounty name, probes, notes: decision 5's table.
- **A6** compaction: decision 5 (writes by job ID; no new compaction).
- **A7** the step's writes: decision 6, Provenance.
- **A8** ruling; decision 5.
- **B1** newer by write order against the current head: decision 2.
- **B2** ruling; decision 2.
- **B3** live, single head, readable, provenance; untrusted text:
  decision 2.
- **B4** same transaction; kept in the reason and outcome: decision 2.
- **B5** ruling; decision 2.
- **B6** basis kept; the step writes no revision of the user's own:
  decisions 3 and 6.
- **B7** every old proposal on the user's own lapses: decision 6.
- **C1** ruling; decision 1's table.
- **C2** ruling; decision 9.
- **C3** configuration: decision 9.
- **C4** ruling; decision 1.
- **D1-D5** decision 6. **D6** Rollback (3.3.x refuses schema 10;
  accepted proposals and `droid-note` entries live only in the upgraded
  signet).
- **E** decision 7.
- **F** Files that change, Callers traced.
- **Second prep, items 1-8:** decision 4 (storage, readers, index,
  sweep, re-cite rule, reverted hides, removed before 3.4), decision 5
  (both revert orders), Rollback (item 8: 3.3.x doesn't open the signet,
  so its check and sweep never see a hide).

## Plan review, folded

The [plan review](https://github.com/acoz-labs/mandalore/pull/417#issuecomment-7504380855)
found five mediums and three lows.

- **M1** (a revert or decline doesn't stick for record changes):
  decision 2a; Proof, "A no sticks".
- **M2** (the candidate scan starves): decision 4, the exclusion in the
  scan's SQL; Proof, Candidates.
- **M3** (rollback needs the schema step): the requester's ruling, under
  Requester rulings; Rollback.
- **M4** (droid notes feed the trigger and reach search): decision 1,
  Not memory and Not a trigger; Proof, Droid notes.
- **M5** (write-ID indexes): decision 7, Cost; Files that change.
- **L1, L2** (narrowings of C2 and B2): Requester rulings.
- **L3** (the open-proposal gate on queueing): decision 9.

Scoped confirmation, [plan review 2](https://github.com/acoz-labs/mandalore/pull/417#issuecomment-7504441275):

- **M6** (evidence lifted a revert or decline): dropped; decision 2a,
  Proof.
- **L4** (what counts as a lifting write, and as a revert): decision 2a.
- **L5** (a reverted revision blocks a withdrawal): decision 2a, Proof.

From the [scoped confirmation](https://github.com/acoz-labs/mandalore/pull/417#issuecomment-7504460639):

- **L6** (a revert lifting another revert's skip): revert-shaped writes
  don't count as lifting writes; decision 2a, Proof.

## Departures in the build

Where the code differs from the decisions above:

- **Declines and reverts are read per record** (decision 2a): instead of
  narrowing `knownProposals` and `key`, `recordRefusals` reads one
  record's revisions, visibility events and moves by their per-record
  indexes, plus its declined proposals by `action ->> '$.record_id'`.
  `knownProposals`, `key` and `normalized` are gone.
- **The listing's cursor is the write's time and rowid** (`at.rowid`),
  not the rowid alone (decision 7): ordering by `(at, rowid)` lets the
  query use `writes_by_droid_time`; by rowid alone it scanned.
- **Filing still moves only records with no bounty** (decision 1): the
  audit files a signet-wide record into any named bounty, but doesn't
  move a record out of one bounty into another, as 3.3 didn't.
- **A direct `remove_chaincode` needs a reason**, like every direct
  change; a wrapped one may leave it to the rationale.
- **The history view doesn't mark a hidden chain code** (decision 4's
  `citations.go` row): citations to it are listed as before; `get` on
  the chain code says it is hidden.
- **A reverted revision carries the previous revision's sources**: its
  citations, evidence sources, puck reference and external origin are
  copied from the revision it restores.
- **Labels and probes show no `reverted_by`** in the listing: revert
  leaves them, with a note.
- **The one-time step lapses a removal the user declined before**: 3.3
  proposed a declined removal again once the chain code's citations
  changed, so the step reads, in each removal's transaction, whether a
  removal of that chain code was declined (self-review).
- **Evidence excludes `upkeep revert` writes** (decision 2), as lifting
  does (L6): a revert puts old content back (self-review).
- **A chain code is hidden at most once**: a report can't hide one that
  was hidden and unhidden, matching the scan (self-review).
- **`journal_add` refuses kind `droid-note`** (decision 1, Not memory).
- **The one-time step takes the signet's lock per proposal**, not for
  the whole step, and a failure no longer stops the queueing: 200 open
  proposals took 17 s (self-review and measurement).
- **Code review round 1**:
  - a report can't cite as evidence a record it changes itself (M1),
    and evidence is checked whenever it is named (L3);
  - a proposal that keeps failing doesn't stop the one-time step: it is
    tried on each upkeep and lapses on its third failure, counted per
    server process, while the rest go on (M2);
  - hide chains get the link events' integrity rules in the database
    check, so import refuses a planted second chain (M3);
  - `get` names the job that hid a chain code (L1);
  - a revert is recognised by its reason on a cli write with no job ID
    everywhere, not by the reason alone (L2);
  - the listing reads only the outcome's evidence (L5);
  - an unhide by a version nothing current relies on is kept, erring
    toward serving, and documented (L4).
  - a state record an upkeep revert withdrew counts as the bounty's
    state, so the next bounty-upkeep doesn't write it again.
- **A droid write's change reason is cut to fit**: only the droid's own
  text, at a character boundary, so evidence and the prefixes stay
  whole.
