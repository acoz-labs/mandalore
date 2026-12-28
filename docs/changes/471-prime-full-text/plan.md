# Plan: bounty_prime returns full record text

## Issue

Closes [#471](https://github.com/acoz-labs/mandalore/issues/471). Merge only:
no release, no version bump.

`bounty_prime` will spend its budget on whole records with their text,
instead of one-line summaries of many. The order is the issue's: names, state
records in full and conflicts; the journal entries today's prime returns; the
bounty's other current records, newest first, each in full; then linked
records in full. A record that doesn't fit is skipped and the next is tried.
Nothing is clipped, and the whole answer stays within `budget_bytes`.

### Questions for the requester

**1. Should a long journal be allowed to crowd out record text?** The issue's
step 2 keeps every journal entry today's prime returns. Today a small bounty
with a long journal fills its spare room with journal entries, so little room
is left for text. Measured on a synthetic bounty of 1 state record, 12 other
records of 640 bytes and 60 journal entries (prototype, except the first row):

| Order | 8192 | 16384 | 32768 |
| --- | --- | --- | --- |
| Main | 0 of 12 in full, 8 journal | 0 of 12, 26 journal | 0 of 12, 60 journal |
| A: the issue's order | 3 of 12 in full, 8 journal | 3 of 12, 26 journal | 4 of 12, 60 journal |
| B: 3 newest entries, record text, linked records, then more journal | 5 of 12 in full, 4 journal | 12 of 12, 8 journal | 12 of 12, 44 journal |

Where today's prime returns 3 entries or fewer, as it does in bounties too
large for the budget, A and B return the same records; B may add an entry in
room nothing else could use. *Recommended: B.* With
A, doubling the budget buys such a bounty no record text at all. This plan
builds A, as the issue says, unless the requester rules for B.

**2. Raise the default budget from 8192 to 16384?** *Recommended: yes.* It
adds about 1 ms to a call and gives about twice as many full records (9 to 11
instead of 4, below). The cost is up to 8 KB more text, very roughly 2,000
tokens, in each session that primes a large bounty.

**3. Is the skip rule's output right?** *Recommended: yes*, as in "What the
answer looks like" below: full records stay in `current`; records left out go
in a separate `omitted` list, by ID and summary, only in room no full record
could use; `matching_counts` always gives the totals.

**4. Is it acceptable that a large bounty's answer names fewer records?** This
follows from the issue and isn't optional within it. At 8192 bytes main lists
16 records by summary; the change lists 4 in full and usually no summaries, as
almost no room is left over. At 16384 it is 46 against 9 to 11. A caller who
wants breadth uses `search`, or `memory_compile` on the bounty, which gives
one-line summaries after its full records.

### Latency

500 synthetic records (bodies of 150 to 8,000 bytes, one in three linked, 40
journal entries and 6 attachments a bounty), measured over MCP on an otherwise
quiet machine, load average 3 to 4. Main and the prototype ran in turns, 120
calls a cell. **The "after" figures are prototype figures.** Times are in ms;
each cell gives the range of two runs.

About 95 records in the bounty (500 across 5 bounties):

| Budget | Packing p50, main → after | Whole call p50, main → after | Whole call p95, main → after |
| --- | --- | --- | --- |
| 8192 | 0.21–0.22 → 0.33 | 10.0–10.3 → 10.3–10.4 | 10.9–13.2 → 10.9–11.3 |
| 16384 | 0.75 → 1.04–1.06 | 11.0–11.3 → 11.4–11.7 | 11.9–13.6 → 12.0–12.5 |
| 32768 | 2.89–2.90 → 3.57–3.65 | 14.1–14.4 → 14.9–15.1 | 15.2–18.6 → 15.6 |

About 480 records in the bounty (all in one):

| Budget | Packing p50, main → after | Whole call p50, main → after | Whole call p95, main → after |
| --- | --- | --- | --- |
| 8192 | 0.22 → 0.36–0.37 | 10.5 → 10.3–10.7 | 10.9–11.0 → 11.1–11.3 |
| 16384 | 0.75 → 1.09–1.11 | 11.4 → 11.5–11.8 | 11.9–12.2 → 12.4–12.5 |
| 32768 | 2.80–2.88 → 3.71–3.76 | 14.6 → 15.2–15.6 | 15.1–15.3 → 15.9–16.2 |

Moving the default from main's 8192 to the new 16384 takes a call from about
10.5 ms to 11.8 ms. The timed prototype packed the attachments beyond the
first three before linked records; this plan packs them after, which moves
items but adds no work.

## What the answer looks like

A synthetic bounty at a 2,200-byte budget, IDs shortened. The 3,200-byte
procedure didn't fit; the older decision after it did.

```json
{
  "scope": {"kind": "project", "id": "orchard"},
  "labels": [{"id": "label-21…", "name": "orchard", "description": "A synthetic bounty."}],
  "state": [{"id": "rev-…t8w", "record_id": "rec-…qj", "kind": "project-state",
    "summary": "Orchard: hedge planted", "body": "Hedge planted; drainage next.", "…": "…"}],
  "conflicts": [],
  "current": [
    {"id": "rev-…kq", "record_id": "rec-…eq", "kind": "fact",
     "summary": "The pond freezes in January", "body": "Move the pump indoors by December.",
     "recorded_at": "…", "basis": "observation", "confidence": "medium"},
    {"id": "rev-…aj", "record_id": "rec-…sv3", "kind": "decision",
     "summary": "Quince goes by the south wall", "body": "It is sheltered there.",
     "recorded_at": "…", "basis": "observation", "confidence": "medium"}
  ],
  "omitted": [
    {"record_id": "rec-…ab", "kind": "procedure", "summary": "Full pruning calendar"}
  ],
  "journal": [],
  "matching_counts": {"labels": 1, "state": 1, "conflicts": 0, "current": 3, "journal": 0},
  "truncated": true,
  "notice": "…"
}
```

- **Full or summary.** Every item in `state` and `current` is whole. `current`
  items keep today's fields and gain `body`. Nothing in `omitted` has a body.
  The list, not a missing field, tells them apart.
- **`linked`** items gain `body`. A conflicted one is shown as today, marked
  `conflict` and with no body: a content conflict gives its head IDs and no
  summary; a move conflict gives the contested scopes and, as today, the
  summary.
- **`omitted`** covers state, current and linked records, in that order, each
  in its section's order. It has `record_id`, `kind` and `summary`; a linked
  record adds its `scope`; a conflicted one has `conflict` and no summary. The
  key is absent when empty.
- **When `omitted` can't name everything**, `matching_counts` less the items
  shown gives the number left out. Conflicts, proposals and attachments keep
  their own lists and aren't repeated there.

Counts alone were the alternative. They cost nothing, but can't say *which*
record was skipped, and skipping is what makes that matter: today the missing
ones are always the oldest. Summaries only use room that every remaining body
was already too big for, so they can't displace one.

## How it packs

1. **First pass: today's packing, unchanged**, with compact items. It decides
   the labels, descriptions, state, conflicts, proposals and journal entries.
2. **Second pass:** empty `current` and `linked`, keep the rest, and fill the
   freed room in this order: up to 3 newest attachments, current records in
   full, linked records in full, the remaining attachments, `omitted`.

**Journal.** The entries are the first pass's own result, so they are the ones
today's code picks, not an estimate. They always fit: names, state, conflicts,
proposals and journal are a subset of an answer that was within budget. What
may not fit is anything new beside them (question 1). The first pass is sized
with the new notice, which is no longer than today's, so an answer near its
limit can gain an entry and never lose one.
With B there is no first pass: the order is a single one.

**Proposals** pack before the journal, as today. **Attachments** would lose
their place to full text, so the 3 newest are packed ahead of it, as today's 3
newest journal entries are. In the large synthetic bounties that shows 3 where
main shows none, at a cost of about one full record.

**State** still stops at its first record that doesn't fit, as now. A state
record left out is the first thing named in `omitted`.

**Cost.** Skipping must not mean one marshal of the whole answer for each
record in the bounty. A record is rejected first on its raw body and summary
length, which JSON never shortens, then on its own marshalled length. Only one
that passes both is added and the real whole answer measured, and it is taken
out again if over. So whole-answer marshals grow with the records that fit
(bounded by the budget), not with the bounty, and the hard limit is still
measured on the real response.

**`truncated` and `matching_counts`.** Counts are taken before packing, so
they don't change. `truncated` compares lengths, which stays right when the
gaps aren't at the end: anything not shown whole sets it, even if `omitted`
names it. The traversal cap still sets it for a bounty with links.
Descriptions are still packed as a prefix, so `described()` holds; the
comments that promise "always the oldest of a section" are corrected.

## Files that change

- `internal/memory/prime.go`: the two passes, `body` on current and linked
  items, `omitted`, the notice and comments. The linked bodies come from the
  same graph read, and only for records with one head and no move conflict.
- `internal/server/droid.go`: the default budget, and the wrapper's comments.
- `internal/api/api.go`: the default budget and its schema text. `mandalore
  call`'s `memory_prime` shares the packing, so it behaves the same way. It is
  now measured with its envelope, as `bounty_prime` and `memory_compile` are;
  today it can overrun the budget by those 42 bytes. Near its limit it can
  therefore return one journal entry fewer than today.
- `internal/api/remember.go` (`memory_prime`'s description says "summaries
  without bodies") and `internal/server/tools3.go` (`bounty_prime`'s
  description says neither): both say current records come in full, newest
  first, and what `omitted` is.
- `docs/interface.md`, `docs/server.md` (fields, order, default) and a build
  decision in `docs/design/3.0/05-mcp-surface.md`.
- `docs/releases/unreleased.md`: a note with the new shape, order and default,
  and that no refit is needed for it.
- `docs/repository.md`: any lesson the work turns up.
- Tests and goldens (Proof).

**Creed: no change, so no refit for this issue.** It never says current items
omit bodies; it calls `bounty_prime` "the overview a session starts on one
with", which stays true, and the duty calls it without a budget. If the
requester wants a wording change, it can ride on version 16, which isn't
released, as a revision: revisions ask for no refit. Version 17 would be needed
only for a changed duty, call or rule.

**The droid's jobs** read with `bounty_prime` and get the new shape and
default. Their instructions name no field, so they don't change. Upkeep gains
the record text it now fetches one at a time. The tidy and organisation jobs
see fewer records per prime (question 4) and already have `search`, which their
instructions name.

**No schema change**, no migration, and nothing new is stored.

## Order of work

1. The tests below, run on main's code to record which fail.
2. The packing, `body` and `omitted`, with the default still 8192.
3. The default budget, if ruled.
4. Descriptions, notice, docs and the release note; goldens.
5. The planted breaks, one at a time; then `bin/ci`.
6. A candidate for the requester (Proof). Merge waits for their rerun.

## Risks

- **Fewer records named in a large bounty** (question 4). `matching_counts`,
  `truncated`, `omitted` and the docs say so.
- **A long journal crowds out text** (question 1).
- **A client that reads `current` as the full list of records.** That was
  already wrong when `truncated` was set; it now happens at smaller sizes.
- **Newest first with skipping favours short records.** A long recent record
  can lose to older short ones; `omitted` names it when there is room.
- **More text for each session**, from the higher default.

## Proof

Limits in tests are written as literals. "Fails on main" was judged from
main's code and the prototype run; step 1 confirms it.

| Test | On main | Planted break it catches |
| --- | --- | --- |
| Large bounty at 8192: whole records with bodies, newest first, 3 attachments, within 8192 | Fails | Stop at the first record that doesn't fit |
| A state record that nearly fills the budget: whole, then only what fits; the rest in `omitted` or counted | Fails (no `body`, no `omitted`) | Pack current records before state |
| One oversized record, then small ones: the small ones in full, the big one in `omitted` | Fails | Stop instead of skip |
| No state record: current records in full | Fails | Skip the second pass when `state` is empty |
| Empty bounty: empty lists, zero counts, no `omitted` key, not truncated | Can't fail: the answer is the same | Emit `omitted` always; set `truncated` always |
| Linked records in full when there is room | Fails | Leave out the linked bodies |
| A conflicted record, in the bounty or linked, has no body anywhere | Can't fail: main has no bodies there | Fill the body before the conflict check |
| A withdrawn record appears nowhere, `omitted` included | Can't fail | Build the lists from heads that ignore withdrawal |
| Journal entries are at least main's, at 2048, 8192, 16384 and 32768 (main's counts recorded as literals) | Can't fail: it is main's behaviour | Run the first pass with bodies |
| `truncated` is true when only a middle record is missing; counts are whole | Fails (nothing is skipped) | Set `truncated` only when the last item is missing |
| Random budgets from 1024 to 32768 stay within budget (existing, extended to large bodies and `memory_prime`'s envelope) | Fails for the envelope | Accept on the length estimate alone |
| Whole-answer measurements in a 500-record bounty stay near the number of items returned | Can't fail: main stops early | Remove the two length checks |

**Existing tests that change.** The prototype, at the new default, fails seven,
all because they pin the old shape:

- Two compare with main's recorded answers (`TestCallsUnchangedFromBase`, one
  each in `internal/api` and `internal/server`). Those files can be rewritten:
  only the prime answers may change, and each changed span is read and named.
- Two compare with releases that can't be re-recorded (`TestPrimeFromBase`,
  `TestNoMoveReadsMatchGoldens`). They get a named transform that takes this
  change's additions out of the new answer. Where the budget cut the old
  answer, records are checked by rule instead, and names, state and journal
  are still compared.
- Three state the old rule (`TestPrimeOrdersSectionsNewestFirst`: current
  items carry no body; `TestPrimeStaysUsefulOnALargeTopic`: all 40 summaries
  fit; `TestPrimeKeepsTheNewestProposals`: its budgets no longer reach a
  proposal). They are rewritten to the new rule, the last with lower budgets.

**The requester's gate.** The candidate is built from a clean checkout of the
PR head, before merge:

```sh
mise exec go@1.26.12 -- bin/build-artifacts --output "$RETAINED/candidate-$(git rev-parse --short=12 HEAD)"
```

It writes all four platforms' binaries, a manifest and checksums; the
requester needs the darwin_arm64 one. The PR gives its commit and SHA-256. A
later push makes a new candidate. It merges only if the private test's gain
holds on the real server.

## Rollback

Revert the merge. Nothing stored changes, so an older binary reads the same
signet, and clients get summaries and the 8192 default back.
