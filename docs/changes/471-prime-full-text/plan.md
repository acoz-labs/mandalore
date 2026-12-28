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

### The requester's rulings

1. **Journal: every entry today's prime returns**, as the issue says. The
   journal gets no cap. The limit this leaves, below, is documented.
2. **The default budget rises from 8192 to 16384.** A call takes about 1 ms
   longer. A session that primes a large bounty gets up to 8 KB more text.
3. **Output as in "What the answer looks like"**, and a state record that
   doesn't fit is named in `omitted`: named unless the state records shown,
   conflicts and proposals leave no room. Its entry comes after conflicts and
   proposals, so it never costs one that today's answer shows, and before the
   journal and record text. Where no name fits, `truncated` and
   `matching_counts.state` show the gap. A full state record is never dropped to
   name the next one.
4. **A large bounty's answer may name fewer records.** At 8192 bytes main lists
   16 by summary; the change gives 4 in full and usually no summaries. At
   16384 it is 46 against 9 to 11. A caller who wants breadth uses `search`, or
   `memory_compile` on the bounty, which gives one-line summaries after its
   full records.

**The long-journal limit.** Today a small bounty with a long journal fills its
spare room with journal entries, and those entries stay. Measured on a
synthetic bounty of 1 state record, 12 other records of 640 bytes and 60
journal entries (the second row is from the prototype):

| | 8192 | 16384 | 32768 |
| --- | --- | --- | --- |
| Main | 0 of 12 in full, 8 journal | 0 of 12, 26 journal | 0 of 12, 60 journal |
| This change | 3 of 12 in full, 8 journal | 3 of 12, 26 journal | 4 of 12, 60 journal |

A larger budget therefore buys such a bounty little record text. Bounties too
large for the budget aren't affected: today's prime returns 3 entries there.

**Expected gain.** The requester's private test, simulated outside the server
(14 topics, 3 judging passes), gives the share of facts needed to resume:

| Budget | Main | This order | Difference (95% interval) |
| --- | --- | --- | --- |
| 16384 | 71.5% | 89.5% | +18.0 points (+7.5 to +29.9) |
| 8192 | 63.5% | 67.0% | +3.5 points (-0.5 to +7.9) |

The issue's 82% for 8192 was too high; about 67% is expected.

### Latency

500 synthetic records (bodies of 150 to 8,000 bytes, one in three linked, 40
journal entries and 6 attachments a bounty), measured over MCP on an otherwise
quiet machine, load average 3 to 4. Main and the prototype ran in turns, 120
calls a cell. **The "after" figures are the prototype's, now superseded:** the
finished code's are in the pull request's description. Times are in ms;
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
items but adds no work. It also had no step for naming state records left out;
every state record fit in these bounties, so that step would have done nothing.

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
  record adds its `scope`. A conflicted linked record has `conflict` and no
  summary, and its `kind` only when every head has it; one with a move conflict
  gives the contested `move_scopes` instead of a `scope`. The key is absent
  when empty.
- **A state record left out is named first**, before the journal and record
  text can use the room ("How it packs" gives the cases where there is no room
  even for that).
- **When `omitted` can't name everything**, `matching_counts` less the items
  shown gives the number left out. Conflicts, proposals and attachments keep
  their own lists and aren't repeated there.

Counts alone were the alternative. They cost nothing, but can't say *which*
record was skipped, and skipping is what makes that matter: today the missing
ones are always the oldest. Apart from state records' entries, summaries only
use room that every remaining body was already too big for, so they can't
displace one.

## How it packs

1. **First packing: today's**, with compact items and no `omitted`. It decides
   the labels, descriptions, state, conflicts, proposals and journal entries.
2. **Take out `current`, `linked` and the attachments.** Then, only if a state
   record was left out, take the journal out too, add an `omitted` entry for
   each state record left out, and put journal entries back, newest first, up
   to the number the first packing returned. Each step is measured on the real
   answer.
3. **Fill the rest** in this order: up to 3 newest attachments, current records
   in full, linked records in full, the remaining attachments, `omitted`.

**State records left out.** State stops at its first record that doesn't fit,
as now. That record and every older state record are then named, newest first,
each entry that fits. Names, descriptions, state, conflicts and proposals are
exactly the first packing's, so a name never pushes one out. Naming state
records before conflicts would: in the reviewer's prototype it cost a conflict
at 118 of 332 budgets in one synthetic bounty and 109 of 255 in another.

An older, smaller state record after an oversized one is named, not packed: the
issue keeps state "as now", and an old "where it stands" shown in full while
the current one is only named would mislead. There is no cap on the entries, so
a bounty with many state records left out spends room on their names.

An entry can be missing in three cases, and `truncated` and
`matching_counts.state` show the gap in each:

- What packs before it (names, descriptions, conflicts and proposals) leaves
  too little room. This isn't only near 1024: state packs until a record
  doesn't fit, so the room left can be small at any budget. In the same two
  bounties, no state record could be named at 53 of 332 budgets and 71 of 255.
- A state record packed in full leaves too little room to name the next one.
  The full record stays: it is worth more than another's name.
- So many state records are left out that their entries fill the budget. The
  newest are named.

**Journal.** The first packing sets the number of entries. Whether the answer
has exactly today's:

- **No state record left out:** exactly the entries today's `bounty_prime`
  returns at that budget. They always fit, being part of an answer that was
  within budget. The new notice is the same length in bytes as today's, so the
  first packing sees the same sizes; a test pins the length. (A shorter one
  could let in one more compact record and so push out an entry.) Its changed
  clause becomes "matching_counts gives the totals; omitted names some records
  left out".
- **A state record left out:** the journal is capped at the first packing's
  count. It has exactly that many entries unless the names take room it
  needed, and then the oldest of them go. The names stay out of the first
  packing because there they would compete with compact records that step 2
  removes, and could cost an entry that still fits.
- **`memory_prime`:** its envelope now counts, so near the limit the entries
  can differ from today's.

**Proposals** pack before the journal, as today. **Attachments** would lose
their place to full text, so the 3 newest are packed ahead of it, as today's 3
newest journal entries are. In the large synthetic bounties that shows 3 where
main shows none, at a cost of about one full record.

**Cost.** Skipping must not mean one marshal of the whole answer for each
record in the bounty. A record is rejected first on its raw body and summary
length, which JSON never shortens, then on its own marshalled length and the
bytes its list adds: a comma, or for a first `linked` or `omitted` item the list
itself, but nothing for the first item of a list always given. Only one
that passes both is added and the real whole answer measured, and it is taken
out again if over. So whole-answer marshals grow with the records that fit
(bounded by the budget), not with the bounty, and the hard limit is still
measured on the real response.

**`truncated` and `matching_counts`.** Counts are taken before packing, so
they don't change. `truncated` compares lengths, which stays right when the
gaps aren't at the end: any record left out sets it, even if `omitted`
names it. The traversal cap still sets it for a bounty with links.
Descriptions are still packed as a prefix, so `described()` holds; the
comments that promise "always the oldest of a section" are corrected.

## Files that change

- `internal/memory/prime.go`: the packing, `body` on current and linked items,
  `omitted` with state records named first, the notice and comments. The linked
  bodies come from the same graph read, and only for records with one head and
  no move conflict.
- `internal/server/droid.go`: the default budget, and the wrapper's comments.
- `internal/api/api.go`: the default budget and its schema text. `mandalore
  call`'s `memory_prime` shares the packing, so it behaves the same way. It is
  now measured with its envelope, as `bounty_prime` and `memory_compile` are;
  today it can overrun the budget by those 42 bytes.
- `internal/api/remember.go` (`memory_prime`'s description says "summaries
  without bodies") and `internal/server/tools3.go` (`bounty_prime`'s
  description says neither): both say current records come in full, newest
  first, and what `omitted` is.
- `docs/interface.md`, `docs/server.md` (fields, order, default, the
  long-journal limit, and the exception for a state record left out in the
  requester's words: "named unless the state records shown, conflicts and
  proposals leave no room") and a build
  decision in `docs/design/3.0/05-mcp-surface.md`, with its tool table's row and
  #393's note that prime keeps its JSON shape brought up to date.
- `docs/releases/unreleased.md`: a note with the new shape, order and default,
  the long-journal limit, the same exception in the same words, and that no
  refit is needed for it.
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
see fewer records per prime (ruling 4) and already have `search`, which their
instructions name.

**No schema change**, no migration, and nothing new is stored.

## Order of work

1. The tests below, run on main's code to record which fail.
2. The packing, `body` and `omitted`, with the default still 8192.
3. The default budget, 16384.
4. Descriptions, notice, docs and the release note; goldens.
5. The planted breaks, one at a time; then `bin/ci`.
6. A candidate for the requester (Proof). Merge waits for their rerun.

## Risks

- **Fewer records named in a large bounty** (ruling 4). `matching_counts`,
  `truncated`, `omitted` and the docs say so.
- **A long journal crowds out text** in a small bounty, at any budget (ruling
  1). Documented, not fixed.
- **Fewer journal entries than today** when a state record is left out and its
  entry needs their room. An entry is usually under 400 bytes, but a 256-byte
  summary of characters JSON escapes takes over 1,500, and several cost more.
- **A state record left out and not named**, when conflicts and proposals use
  the room. `truncated` and `matching_counts.state` say so, and so do the docs.
- **A client that reads `current` as the full list of records.** That was
  already wrong when `truncated` was set; it now happens at smaller sizes.
- **Newest first with skipping favours short records.** A long recent record
  can lose to older short ones; `omitted` names it when there is room.
- **More text for each session**, from the higher default.

## Proof

Limits in tests are written as literals. "Fails on main" was judged from
main's code and the prototype run; step 1 confirms it.

**The journal sweep** compares with counts recorded from main's code and kept
as a test file. Saved times drop trailing zeros, so sizes would vary by a few
bytes between runs; the sweep's bounty saves its records and journal entries
with fixed times instead.

| Test | On main | Planted break it catches |
| --- | --- | --- |
| Large bounty at 8192: exactly the expected records, listed by ID and including one after a misfit, newest first, each body equal to the saved one, 3 attachments, within 8192 | Fails | Stop at the first record that doesn't fit; oldest first; smallest first; clip a body; attachments after bodies |
| Twelve oversized records in a row, then small ones: the small ones in full | Fails | Give up after 8 misfits |
| Open proposals beside large bodies: all listed at a budget the bodies would fill | Can't fail: main packs them first | Proposals after bodies |
| A state record that nearly fills the budget: whole, then only what fits; the rest in `omitted` or counted | Fails (no `body`, no `omitted`) | Pack current records before state |
| A state record too big for 8192, beside conflicts, proposals and a long journal: named in `omitted` | Fails (no `omitted`) | Add its entry after the journal |
| Conflicts and proposals beside a left-out state record, at a budget where its name and they compete: every conflict and proposal main shows is there | Can't fail: main names nothing | Name state records before conflicts |
| An oversized state record, then an older small one: both named, newest first, neither in `state` | Fails (no `omitted`) | Skip past the oversized one and pack the older |
| A bounty holding only a state record, its name and description shown in full, at a budget where the entry can't fit: no entry, within budget, `truncated` true, `matching_counts.state` 1 | Can't fail: main already says so | Leave state out of the `truncated` check; count only what is shown; add the entry without measuring the answer |
| State records, conflicts and proposals that leave no room for any name: no state record in `omitted`, every conflict and proposal main shows is there, `truncated` true, `matching_counts.state` the full count | Can't fail: main already says so | Count only the state records shown or named; name state records before conflicts |
| A full state record that leaves no room to name the next: it stays whole, `truncated` true, both counted | Can't fail: main keeps it | Drop the full record to make room for the name |
| One oversized record, then small ones: the small ones in full, the big one in `omitted` | Fails | Stop instead of skip |
| No state record: current records in full | Fails | Skip step 3 when `state` is empty |
| Empty bounty: empty lists, zero counts, no `omitted` key, not truncated | Can't fail: the answer is the same | Emit `omitted` always; set `truncated` always |
| Small bounty with many links, among them an oversized record and both kinds of conflict, all asserted present: linked records in full after the bounty's own, the oversized one skipped, no record in both lists. At a smaller budget, a move conflict in `omitted` gives `move_scopes` and no `scope` | Fails | Leave out the linked bodies; stop linked at a misfit; linked before the bounty's own; list a bounty record again as linked; give a move conflict one `scope` |
| A conflicted record has no body anywhere; one in the bounty is in `conflicts` and nowhere else | Can't fail: main does this | Fill the body before the conflict check; list a bounty conflict in `current` |
| A withdrawn record appears nowhere, `omitted` included | Can't fail | Build the lists from heads that ignore withdrawal |
| No state record left out: the journal is exactly main's over a sweep of budgets from 1024 to 32768, in a bounty where main returns more than 3 entries but not all | Can't fail: it is main's behaviour | First packing with current or linked bodies; 16 extra bytes in it; only three entries; all of the journal first; the rest after bodies; journal after bodies |
| A state record left out, and its name takes no room the journal needed: the entry is there and the journal is exactly main's, over the same sweep | Fails (no `omitted`) | Put the name in the first packing |
| A state record left out, and its name needs the journal's room: the entry is there and only the oldest entries go | Fails (no `omitted`) | Leave out the name's room; let the journal pass the first packing's count |
| The notice's length in bytes, as a literal | Can't fail: the length is main's | Reword the notice 8 bytes longer |
| A record that fits to the byte is packed, as the first item of its list and as a later one | Fails | Count a comma for the first item |
| `truncated` is true when only a middle record is missing, even though `omitted` names it; counts are whole | Fails (nothing is skipped) | Set `truncated` only when the last item is missing; count a named record as shown |
| A capped traversal sets `truncated` when the bounty has links (existing) | Can't fail | Leave the cap out of `truncated` |
| Random budgets from 1024 to 32768 stay within budget (existing, extended to large bodies and `memory_prime`'s envelope), in a bounty with proposals, attachments, links, a journal and text JSON escapes | Fails for the envelope | Each on its own: accept on the length estimate alone; measure without the envelope, proposals and attachments, escaping, or authorship |
| The default budget is 16384 in the input schema's text, in `bounty_prime`, in `memory_prime` and in `docs/server.md`, together | Fails | Change it in the server only |
| The descriptions of `bounty_prime` and `memory_prime` say records come in full, except a linked one in conflict, and name `omitted`, and no longer say "without bodies" | Fails | Restore either old description |
| Whole-answer measurements in a 500-record bounty stay near the number of items returned, and in one of 200 equal records at every budget over a record's length | Can't fail: main stops early | Remove the two length checks; leave out the bytes the list adds |
| Many small records, more attachments and larger linked records compete: the bounty's own take the room after the 3 newest attachments | Fails | Attachments after bodies; linked before the bounty's own |
| A name that doesn't fit is skipped and the next is given; a linked record's entry has its `scope` | Fails (no `omitted`) | Stop at the first name that doesn't fit; leave out the scope |

**Existing tests that change.** The prototype, at the new default, fails seven,
all because they pin the old shape:

- Two compare with main's recorded answers (`TestCallsUnchangedFromBase`, one
  each in `internal/api` and `internal/server`). Those files can be rewritten:
  only the prime answers may change, and each changed span is read and named.
- Two compare with releases that can't be re-recorded (`TestPrimeFromBase`,
  `TestNoMoveReadsMatchGoldens`). They get a named transform that takes this
  change's additions out of the new answer. Where the budget cut the old
  answer, records are checked by rule instead, and names, state and journal
  are still compared; where a state record was left out, the journal is checked
  by rule too. Where 2.2.0's answer overran the budget by its envelope, only
  names and counts are.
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
later push makes a new candidate. It still reports version 4.1.0, as this PR
has no version bump, so tell it apart by `source_commit` and SHA-256.

The requester reruns the private test on it. It merges only if:

- at 16384 it gives clearly more of the needed facts than main does at 16384,
  and than main does at 8192 (95% interval above zero for both);
- at an explicit 8192 it is not worse than main;
- it shows no private or withdrawn text where main shows none.

## Rollback

Revert the merge. Nothing stored changes, so an older binary reads the same
signet, and clients get summaries and the 8192 default back.
