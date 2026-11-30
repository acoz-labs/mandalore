# Plan: recall consults the foundlings a signet serves

## Issue

Refs #276 (https://github.com/acoz-labs/mandalore/issues/276). Outcome:
`memory_recall` and `memory_context` (the per-prompt hook) also search every
foundling a signet serves with recall `auto`. Each foundling item is labelled
with its source and identities and ranks after the primary signet's on equal
relevance. A foundling item takes a primary item's place only when it is
strictly more relevant. When no foundling item clears the guards, the output
is byte for byte what it is without foundlings. This follows the requester's
change to requirement 4 and acceptance 3
(https://github.com/acoz-labs/mandalore/issues/276#issuecomment-7282813872).
Ships as minor release 2.6.0, server and Claude plugin together.

### No signet format change

Nothing in the signet, its manifest, `.mandalore/` intents or the sync paths
changes. Recall reads the canon snapshots the refresher already publishes
under `.mandalore/` and the legacy roots the config names, and writes
nothing. The one new persistent input is a server-config field (below). So
`bin/check-old-reader` has nothing new to check, and older readers see the
signet exactly as today.

### The numbers fixed before code

**(a) One relevance scale, displacement and the byte budget.**

*One corpus.* The engine scores a query against a list of candidate
revisions, taking every term statistic from that list: document frequency,
IDF and average length (`bm25` in `internal/memory/memory.go`). Today the list
is the primary signet's current heads in the query's scopes. For comparison
across sources, the list becomes the **union**: those primary heads plus each
`auto` canon reference's current heads in the same scopes. Each store still
decides its own heads, with its own supersession, withdrawal and conflict
rules. One `bm25` call then scores them all, so primary and canon items share
one set of statistics and one scale. A small snapshot can't inflate its
scores: its words are counted together with the primary signet's.

*Relevance.* An item's relevance is the hook's existing measure (`relevance`
in `internal/server/context.go`), computed on the union. That measure is the
largest of coverage ÷ 0.25, evidence ÷ 0.70 and anchor ÷ 0.70. It is 0 when the
item is incidental, or when the prompt names something no union candidate
holds and the item matches only in its body. A prompt's relevance to an item
is the largest over the queries the hook already runs: the whole prompt, up to
3 question clauses and either-or leads, as `choose` does. `memory_recall`
uses the same measure for its one query, in its scope.

*Every primary item gets a shared value.* The union scoring computes the
measures for every candidate before any limit is applied. Today
`recallHeads` sorts and then cuts to the query's limit (`memory.go:795-800`:
10 in the hook, `contextRecallLimit`), and with canon heads in the same list,
strong canon matches could push a primary item past that cut. So the union
call returns measures for all candidates and applies no limit, and each item
of P looks up its union relevance by revision ID. If an item of P has no
union value anyway, it counts as **more relevant than every foundling item**,
never less: it can't be displaced and ranks ahead of all of them. A fixture
proves it (Proof, "More canon matches than the limit").

*Equal and strictly higher.* Two relevances are equal when they differ by at
most 1e-9; strictly higher means more than 1e-9 above. A canon copy of a
primary record (same summary, body, kind, scope) produces the same term
weights in the same union, so its relevance is bit-for-bit equal; the
tolerance only absorbs floating-point summation order.

*Legacy.* Legacy documents aren't revisions and have no place in the corpus.
**A legacy excerpt never displaces a primary or canon item and always ranks
after every one of them**, whatever their relevance. It qualifies only
through the legacy guard (Behaviour).

*The primary selection is unchanged.* O₀, the output without foundlings, is
computed exactly as today, with the primary signet's own statistics. Its
items P, its 0.65 relative cut and its guards never see foundling
candidates. Union relevance is used only to qualify canon items and to
compare them with P's items.

*Which canon items qualify.* A canon item qualifies when its union relevance
is at least 1, and at least 0.65 of the best union relevance among P and the
canon candidates. A canon item is also dropped when the primary signet holds
a current record promoted from that same canon revision: the promotion's
`external_origin` names the foundling, the `memory/records/<record>/<revision>.json`
locator and the content digest. The primary copy then stands for it. A newer
canon revision of a promoted record isn't dropped, because it is new
evidence.

*Order.* Items sort by union relevance, highest first. On a tie the primary
item comes first, then canon, then legacy. P keeps its own relative order:
each canon item goes right after the last item of P whose union relevance is
at least its own (not strictly lower). So every primary item that is at least
as relevant comes before it. Canon items keep their own order, then legacy
excerpts follow.

*Caps.* Foundling items take at most ⌊budget_bytes / 4⌋ bytes and at most 3
lines in the hook: 64, 128, 512 and 1,024 bytes at budgets 256, 512, 2,048 and
4,096. In `memory_recall` they take at most ⌊budget_bytes / 4⌋ encoded bytes
(2,048 at the default 8,192) and at most min(limit, 3) entries.

*Line size.* The shortest canon line is a 19-byte prefix, the name (capped at
32 bytes), a 24-byte claim and the identity tail (format under Behaviour). The
tail is 103 bytes plus the foundling ID: 145 bytes with a generated,
42-byte `foundling-<32 hex>` ID. With a 16-byte name, a line is at least 207
bytes. The 64- and 128-byte caps at budgets 256 and 512 therefore never carry
one. A budget carries a line only when ⌊budget / 4⌋ is at least that line's
size: in practice 828 and up, 2 short lines at the default 2,048 and up to 3
at 4,096. The test computes each fixture
line's exact size and uses the smallest budget that fits it.

*Packing.* Start from O₀ and P, and take the qualifying foundling items F,
best first, at most 3. For k = |F| down to 1:

1. Merge F's first k items into P by the order rule.
2. Pack the merged list with today's packer. In the hook that's top-3
   clipping, conflict lines, whole later lines and the scopes list. In
   `memory_recall` it's `limit` over the merged list and the `budget_bytes`
   fit.
3. Keep the result only if its foundling items are within the caps and it
   meets the displacement rule below. Otherwise try the next smaller k.

The first k that passes wins. If none passes, or F is empty, the output is O₀
unchanged, byte for byte. In `memory_recall`, `current` never holds more than
`limit` entries; a foundling entry takes a slot.

*The displacement rule.* The lead's decision on the round 2 review; the
packing loop and the property test (Proof) state it identically.

- **R0.** When no foundling item qualifies, the output is O₀, byte for byte.
- **R1.** A primary item of P is left out only if its union relevance is
  strictly lower than that of every foundling item kept. A legacy excerpt is
  kept only if no item of P is left out.
- **R2.** The primary items present keep O₀'s relative order and their
  `record_id`s. Their text changes only by today's packer's own split rule.
  In the hook, `packTop` gives each of the top 3 entries an even share of
  the room, so a primary claim in the top 3 may be clipped shorter when a
  foundling line joins them; its identity tail is never clipped. A primary
  line after the top 3 is whole, as today. A `memory_recall` entry is never
  clipped, so present entries are byte-identical.
- **R3.** Lines without a relevance are never dropped or shortened to make
  room for a foundling item: in the hook, the conflict lines and #264's
  either-or additions; in `memory_recall`, the primary `conflicts` entries.
  They follow today's packer, and the packing takes their bytes off the
  budget first, exactly as they appear in O₀. A packing in which any of them
  is missing or differs from O₀ fails, and the loop tries the next smaller k.
- **R3, the scopes list (the lead's decision on the confirmation review).**
  Today the hook's scopes list grows to fill whatever room is left
  (`context.go:527-545`), so holding it byte-identical would block every
  foundling line whenever it is shown. It may shorten for a foundling line,
  but only to a prefix of O₀'s list: the same scopes, in the same order,
  whole entries only, never a clipped entry. Packing places the item lines
  first and then lists as many of O₀'s scope entries as still fit, as today's
  packer does. If no entry fits, the line is left out; the session then
  doesn't count the scopes as listed, so a later prompt in the session lists
  them, as today when the budget is full.

The requester's private evaluation judges primary non-regression under this
rule.

*The one exception to byte for byte: skip notes in `memory_recall`.* When an
`auto` reference is skipped (unavailable, timed out, unreadable),
`memory_recall` reports it in `foundling_notes`, even when no foundling item
qualifies. That field is acceptance 5's one-line note. Its items and every
other field stay byte for byte the no-foundling output; only that field is
added. The hook has no such exception: it adds a skip note only when its
output already holds a foundling item.

The requester's private evaluation judges primary non-regression on the
candidate, including a canon source that holds a competing record. The
competing-record fixtures in Proof check it locally first.

**(b) Latency.** p95 of `memory_context` with two served references (one
canon, one legacy, both `auto`) is at most **p95 without them + 100 ms**, and
below **300 ms** absolute on plain builds. 300 ms is the warm-path bound the
2.1 hook spec already sets. A new benchmark, `BenchmarkMemoryContextFoundlings`
in `internal/server`, measures it, with sub-benchmarks `none` and
`two-references` over the same prompts:

- primary: the 1,000-record `large` fixture that `BenchmarkMemoryContext` uses
  (today p95 9.9 ms on an M1 Pro, 200 samples);
- canon: the 250-record evaluation signet (`context-eval.json`), published as a
  canon source and refreshed once so a verified snapshot exists;
- legacy: 1,000 synthetic documents, about 0.5 MB, as in
  `BenchmarkFoundlingRetrieval/files-1000`. Today one `foundling_search` there
  has p95 59.7 ms, nearly all of it the two-pass verification of the root;
- prompts: the evaluation set's tuning prompts with the cache warm, at least
  200 samples per sub-benchmark.

The `two-references` run fails unless foundling items actually appear: at
least one canon line on the prompts the canon snapshot answers, and at least
one legacy excerpt. So it can't pass by skipping the work. The PR posts the
benchmark's p95 for both sub-benchmarks and the difference.

In `bin/ci`, `TestMemoryContextFoundlingLatency` asserts only the spec's
300 ms warm bound for `two-references` on plain builds, as the existing
latency tests do (`docs/repository.md`: assert only the bound the spec sets).
It also has a loose tripwire for the difference: it fails only past 500 ms.

Three design choices make the bound reachable:

- Each call verifies a legacy root once, then runs every query of the prompt
  against that one snapshot.
- A canon snapshot is opened and verified once per published receipt and then
  cached (Risks covers what that gives up).
- The foundling work runs outside the signet mutex. It reads only the
  published receipts, the cached snapshots and the legacy root, through the
  read-only view the canon refresher already uses.

**A 500 ms deadline per call cancels the foundling work** (the hook times out
at 3 s). The deadline's context reaches the legacy walk, which already checks
it at every entry (`observeOnce`), and the file reads: each file read and hash
checks it before starting. It also reaches the canon open (`openCanon`'s walk
already checks it) and the union scoring loop. A reference whose work is
cancelled is skipped with a note, and the primary output is unaffected. The
stall hook for the test sits inside the legacy walk, per file, so the test
proves the walk stops, not just that a late result is dropped.

**(c) No-answer injection.** Today (main, 6ad5550),
`TestContextSelectionEvaluation` logs "false injection 3 of 62 no-memory
prompts (4.8%)" on the tuning split. A prompt counts as injected when
`memory_context` returns any bytes. The held-out split is 3 of 28 (10.7%),
the figure `docs/retrieval.md` already records for 2.5.0's frozen code. I
computed it once on main while measuring for this plan, before writing any
design. It matched the published figure, so it carried no new information.
It isn't computed again until the code is frozen.

The fixtures gain foundling content and 24 tuning plus 12 held-out no-answer
prompts whose distinctive words appear only in that content. 8 of the 24 and
4 of the 12 are name collisions (#262's case): a name that appears in
foundling content as a different subject, as in "What does Larkspur cost?"
when the canon snapshot's Larkspur is a meeting room. The bar on the tuning
split, over the 62 existing and the 24 new prompts: **no prompt that injects
nothing without foundlings injects anything with them**, so the count can't
rise. Without foundlings the new prompts are expected to inject 0, because
their words are in no primary record. The first fixture commit records the
real figure before any code changes.

**Measured with no session.** The requester's private evaluation calls
`memory_context` with only `event: "prompt"` and the prompt, with no session,
so every prompt there gets the scopes list. The live plugin hook sends a
session ID, so in real use only a session's first prompt does. The measured
runs follow the evaluation: the no-answer counts above and below, and the
top-3 floors in Proof, call the hook with no session, as
`TestContextSelectionEvaluation` already does (`contextFor` passes no
session). A with-session run of the same prompts is an extra check that is
reported but not the measured figure.

**The held-out split** (28 existing plus 12 new) is computed once, on the
frozen code, with and without foundlings. *Result (84c2324):* 3 of 40 inject
without foundlings, 4 with; "Suggest a design doc for a treehouse." injects
only with foundlings, so acceptance 6 failed and the work stopped. The
requester chose to accept it for the candidate with no change; #279 is the
follow-up. After code review round 1 changed the legacy guard (a review
finding, not the held-out result), the split ran once more on d958d4f, with
nothing changed in response: 3 of 40 without foundlings, 4 with, the same
one prompt added. If any prompt there injects with
foundlings and not without, acceptance 6 fails: I stop and report, with no
further tuning.

### Config, and setting `consult` before the upgrade

Each signet gains an optional map from served reference to its recall
setting:

```json
"canon": ["canon-team"],
"legacy": {"legacy-notes": "/srv/mandalore/legacy-notes"},
"foundling_recall": {"legacy-notes": "consult"}
```

Values are `auto` or `consult`. A missing entry means `auto`, so existing
configs keep working and get `auto`. Validation refuses an ID not listed in
`canon` or `legacy`, any other value, and more than 128 entries. `server
status` shows each reference's setting, so an operator can check it before
and after starting.

**2.5.1 refuses the new field, so it can't be written into the live config
file ahead of the upgrade.** The requester accepted the staged swap below,
with no 2.5.2. Evidence:

- At the v2.5.1 tag (9f84133), `LoadConfig` decodes with
  `strictjson.Decode`, which calls `DisallowUnknownFields`
  (`internal/server/config.go:84`, `internal/strictjson/strict.go:131`).
  `server migrate init` reads the config the same way (`readConfig`,
  `internal/server/migrate.go:241`). Every config-reading command goes
  through one of the two: `serve`, `server status`, `reconcile`, `canon
  refresh`, `owner enroll`, the `clients` commands, `install-launchd` and
  `migrate`.
- Run: I built a 2.5.1 binary from the tag and ran `server status --config`
  on a synthetic config. Without the field it passes config validation and
  fails later ("signet example: cannot open checkout", exit 1, as expected
  for a synthetic root). With only `foundling_recall` added it refuses:
  `input.invalid`, "invalid server configuration: unknown, duplicate or
  mistyped field", exit 2.
- 2.5.1's `serve` reads the config once at start and has no reload, so a
  running 2.5.1 never sees a later edit. Its next restart (a crash,
  `launchctl kickstart`, a reboot) or any admin command would refuse.

No encoding inside the existing fields avoids this: `legacy` values must be
clean absolute paths and `canon` entries foundling IDs, and both have fixed
meanings in 2.5.1. So the setting is prepared beside the live config, not in
it, and swapped in with the binary:

1. While 2.5.1 runs, copy the live config to a staging file, note the
   copy's sha256, and add `foundling_recall` to the staged file. Check it
   with the 2.6.0 binary: `mandalore server status --config <staged>`
   validates the config and reports each reference's setting without
   starting a server. The live file and the running 2.5.1 are untouched.
2. Before the swap, check that the live config's sha256 still matches the
   copy's. If it doesn't, someone edited the live file: stage again.
3. Keep a copy of the live 2.5.1 config for rollback. Rename the staged file
   over the live config path first (atomic), then swap the binary (atomic),
   then `launchctl kickstart -k`. If 2.5.1 restarts between the two renames,
   it refuses the field and stays down (it fails closed), rather than 2.6.0
   serving a legacy reference as `auto`. 2.6.0's first start reads
   `consult`, so a `consult` reference is never served as `auto`.

Rollback is in its own section. The release notes and `docs/server.md` give
these steps, and the release notes put them first, ahead of the feature
description: on upgrade, every existing legacy reference becomes `auto`
unless the operator stages `consult`. A config that never sets the field
stays valid on both versions.

### Release

2.6.0: new recall behaviour, a config field and plugin wording. `VERSION`
and `plugins/claude/.claude-plugin/plugin.json` both move to 2.6.0, because a
plugin change bumps `plugin.json`. The PR says `Refs #276`. Recall paths
change, so the requester runs the private recall evaluation on the candidate
before publication. The bar is on the issue (sealed set sha256
`97ef68b3…7ad3`), with canon `auto` and legacy `consult`:

- `memory_context` top-3 at least 9 of 12;
- `memory_recall` top-3 (limit 3) at least 10 of 12;
- no-memory prompts injected at most 4 of 8;
- every existing set at or above its 2.5.1 baseline.

The plugin wording is true on both 2.5.1 and 2.6.0 (Behaviour, "Plugin
wording"), so it can merge on the reviewer's evidence. If the reviewer finds
it isn't, it moves to its own PR that waits for the owner's confirmation
after the server upgrade (#229).

## Behaviour

**Which references.** Every reference in the signet's `canon` list and
`legacy` map whose setting is `auto`. A `consult` reference is reachable only
through the foundling tools, exactly as today. The foundling tools don't
change.

**Canon.** Each query runs against the reference's last verified snapshot,
inside the union scoring of (a). Only current heads come back, withdrawn and
superseded revisions never do, and a conflicted record comes back as a
conflict, as in the existing canon rules. A `stale` reference still serves its
snapshot, labelled with its age.

**Scopes for canon candidates.** A canon candidate is in a query's scope by
the same rule the primary signet applies:

- `memory_recall` with a scope: `Recall` uses `ExactScope`, so a canon record
  is a candidate only when its current scope has the same kind and ID as the
  requested one. A canon `project homelab` record answers a `project homelab`
  query. Canon signet-wide records don't join a scoped query, because primary
  signet-wide records don't either.
- `memory_recall` with no scope: the primary signet's signet-wide scope
  corresponds to the canon signet's own signet-wide scope. Canon records there
  are candidates; canon project, account and task records aren't.
- `memory_context`: it reads every scope (`AllScopes`), and canon candidates
  come from every scope of the snapshot.

Matching project IDs across signets is deliberate. A team's canon source and
a member's signet name a shared project the same way, and the label shows
which signet an item came from.

**Legacy.** Each query runs the existing literal-term search over the
verified root, one verification per call. The legacy guard: an excerpt
qualifies only when a single document holds every significant term of the
whole prompt or of one question clause, at least 2 terms, and every name in
it (the absent-names guard). The same guard applies in both tools. Terms
match whole words as recall reads them (`memory.Terms`), or a plural or
tense of one (`memory.SameTerm`), never inside a longer word: "art" doesn't
match "restart" (code review round 1, medium 1). The fixtures gain 3
substring-only no-answer tuning prompts ("Where is the lock box?" against a
note's "lockbox").

**A skipped reference is logged** (code review round 1, medium 2), once
per 10 minutes for each reference and reason: `signet <slug>: foundling
<id> skipped in recall: <reason>`. `docs/server.md` and the release notes
give a measured legacy size guide. Caching legacy verification, which would
remove most of its cost, is #280.

**Guards and the one tuning knob.** A canon candidate goes through the same
`relevance` and `choose` rules as a primary one, on the union, on the same
queries, with the same thresholds. If the extended tuning fixtures show
foundling injections on no-answer prompts, the only knob is one multiplier on
the canon qualifying bar: at least 1, chosen on the tuning split, within the
4-round budget relevance-threshold work gets.

*Set during the work (reported to the lead; the requester's ruling on
the guard and threshold).* At bar 1 the tuning split had 6 no-answer
prompts that inject only with foundlings (2 existing, 4 new). The requester
allowed one principled guard on foundling candidates, then a hook bar below
2.35 only where no no-answer tuning prompt injects only with foundlings.
`memory_recall` keeps bar 1.

**The guard (#262's name-collision check, on canon candidates in both
tools).** A canon candidate's relevance is 0 when the prompt names
something no candidate in the union holds, even if the canon record matches
a term in its summary; and when the prompt has two or more informative
content terms and the canon record matches only one of them. A term every
candidate holds tells none apart and counts as neither a match nor a term to
match: in a scoped `memory_recall`, the scope ID is one, since the engine
indexes it on every record (`memory.Packet.Matched`). The primary signet's
rules don't change. The guard first applied to the hook only and counted
every term; a competing-records run then showed a canon record matching
only the scope ID and "get" taking a top-3 place in a scoped
`memory_recall`, so it now counts informative terms and applies to both.

Sweep on the tuning split, no session: hook and `memory_recall` (limit 3)
top-3 on the 12 canon questions and paraphrases, legacy hook top-3, and the
no-answer prompts that inject only with foundlings (of 86):

| Guard | Hook bar | Hook questions | Hook paraphrases | Recall questions | Recall paraphrases | Legacy | No-answer added |
| --- | --- | --- | --- | --- | --- | --- | --- |
| off | 1 | 12 | 11 | 10 | 9 | 6 | 6 |
| off | 1.25 | 12 | 11 | 10 | 9 | 6 | 3 |
| off | 1.5 | 12 | 9 | 10 | 9 | 6 | 2 |
| off | 2.0 | 11 | 9 | 10 | 9 | 6 | 1 |
| off | 2.35 | 9 | 7 | 10 | 9 | 6 | 0 |
| on | 1 | 12 | 11 | 10 | 8 | 6 | 0 |
| on | 1.5 | 12 | 9 | 10 | 8 | 6 | 0 |
| on | 2.0 | 11 | 9 | 10 | 8 | 6 | 0 |
| on | 2.35 | 9 | 7 | 10 | 8 | 6 | 0 |

**Frozen: guard on in both tools, hook bar 1**, the lowest bar with no
added no-answer injection. The held-out split runs only after the code is
frozen.

**`memory_context` on the start event: no foundling content.** Start has no
prompt, so nothing can be judged relevant. Injecting foundling items there
would put unasked external content into every session. A list of references
would cost budget each session and tells the agent nothing the tool list
doesn't. Start output stays byte for byte today's.

**Where `record_id` appears.** The requester's harness reads `record_id`
values in result order. Every canon item carries its source record's ID
(`record-<32 hex>`) in both outputs.

In `memory_recall`:

- Canon items are entries of `current`, in the (a) order, with the primary
  hit's fields (`id`, `record_id`, `kind`, `scope`, `summary`, `body`, …)
  plus a `foundling` object: `foundling_id`, `name`, `mode: "canon"`,
  `registration_revision_id`, `commit`, `observed_at`, `state`, `age_seconds`
  and the canon notice. Primary entries gain no field.
- Canon conflicts join `conflicts`, with the same `foundling` object.
- Legacy excerpts go in a new `foundling_excerpts` array after `current`. Each
  has `foundling_id`, `name`, `registration_revision_id`, `pin`,
  `relative_locator`, `offset`, `content_sha256`, `text`, `unreviewed` and
  the legacy notice (added in self-review).
- Skipped references go in a new `foundling_notes` array of one-line strings.
- `current` holds at most `limit` entries, foundling entries included.
  `matching_count` and `conflict_count` count the primary signet only, so with
  canon conflicts `conflict_count` can be less than `len(conflicts)`.
  `truncated` is true when any primary match is left out, displaced ones
  included.
- Each new field appears only when it isn't empty.

`docs/interface.md` and the `memory_recall` description state all of this,
including that an entry with a `foundling` object isn't in this signet: use
`foundling_canon_heads` on it, not `memory_history`.

In `memory_context`:

- A canon line is `- Foundling (canon <name>): <claim> [<record_id>,
  foundling <foundling_id>, commit <12 hex>, observed <YYYY-MM-DDTHH:MMZ>]`,
  plus `, stale <age>` before the `]` when stale. The name is in the prefix
  only. The kind and scope aren't in the line; `memory_recall` has them.
- A canon conflict line is `- Foundling conflict (canon <name>): <record_id>
  has N competing revisions; inspect foundling_canon_heads.`
- A legacy line is `- Foundling excerpt (legacy <name>): <text> [foundling
  <id>, registration <id>, <locator>, pin <algorithm>:<12 hex>]`.

Primary lines keep their exact format. A line's prefix tells the two apart,
and no foundling text can pass as a primary line.

**Legacy items carry no `record_id`.** A legacy reference is a set of
documents, not records. Its items' identity is the registration, locator and
pin, which is what `foundling_read` takes. The requester accepted this on the
issue; its bar runs with legacy `consult`. So that a scorer reading
`record_id` values never takes one from a legacy line, any
`record-<32 hex>` in excerpt text is replaced by `record-…` in both outputs,
and the excerpt's `content_sha256` still names the exact document. The line's identities
are the reference's own IDs, generated as `foundling-…` and
`registration-…`.

**Collapsing.** Every canon-supplied field that reaches a line goes through
`oneLine` (`strings.Fields`, which also splits on U+0085, U+2028 and U+2029),
after control characters (C0, C1, so no terminal escape) and invisible
format characters (Unicode category Cf: bidirectional overrides and
isolates, zero-width characters, direction marks, U+FEFF) are dropped
(added in self-review and code review round 1):
summary, body, kind, scope kind and ID, and the reference name. So no field
can start a new line. The name is also capped at 32 bytes.

**Notes.** An unavailable reference (no snapshot, registration changed), a
timed-out one or an unreadable one is skipped. `memory_recall` lists a
one-line note per skipped reference in `foundling_notes` (a). The hook adds
one line, `- Foundlings skipped: <name> (unavailable), …`, only when its
output already holds a foundling item and the line fits the caps. A note
never injects on its own, so notes can't raise the no-answer injection rate.

**Sessions.** A foundling revision the hook has injected in a session isn't
injected again in that session, as for primary revisions.

**Read-only.** Recall never writes: not to a foundling, not to the primary
signet, not to `.mandalore/`. It reads published canon receipts and snapshots,
never fetches (only the refresher does), and never promotes. A canon item's
`id` or `record_id` given to a write tool (`memory_remember` as a correction,
`memory_withdraw`, `memory_move`) is refused, because no such record exists in
the primary signet, and nothing is written.

**Canon cache, bounded.** At most one opened snapshot per canon reference,
keyed by foundling, registration, commit and digest. It is replaced as soon
as the reference's published receipt changes, and is dropped when the
reference stops being `auto` or leaves the config. The cache stores the parsed
read-only service, not the raw files. It also has a byte cap per signet:
snapshots totalling at most **256 MiB** of source bytes, measured as the
verified file bytes, with least-recently-used eviction. An evicted snapshot is
reopened and re-verified on its next use, within the deadline. One signet can
list 64 canon references, each up to the 64 MiB snapshot limit, so without
the cap the worst case would be 4 GiB. A typical canon signet of 1,000 records
is 1–2 MiB.

**Plugin wording.** The memory reference's "Foundlings" section
(`plugins/claude/skills/this-is-the-way/references/memory.md`) gains wording
that is true on both versions: "When recall shows `Foundling` lines, or
entries with a `foundling` object, they come from references the server
includes in recall; otherwise reach foundlings with the foundling tools."
A second new sentence says the foundling tools appear only for the kinds of
reference the server serves. The memory reference doesn't say this today,
and requirement 7 asks for it. It is true on 2.5.1 as well
(`foundlingTools`, `internal/server/tools.go:31` at v2.5.1), so it stays
inside the wording exception. No
hook, `.mcp.json` or skill-behaviour change.

## Files that change

- `internal/server/config.go`: the `foundling_recall` field and its
  validation; `config_test.go` covers both.
- `internal/memory`: a union recall that takes the primary store and the
  canon stores. Each store supplies its own heads in scope. One `rank`/`bm25`
  call scores them all and returns each candidate's measures and source.
  `Recall` and `RecallAllNamed` keep their output unchanged.
- `internal/foundlings`, `recall.go` (new):
  - `Config` gains the recall settings and the shared, bounded canon cache.
  - The per-call entry point opens each `auto` reference once (canon from the
    cache, legacy verified once) under the deadline, outside the signet
    mutex. It returns the canon stores for union scoring, legacy matches and
    skip notes.
  - It reuses `selectedCanon`, `openCanon`, `verified` and the search
    matcher, with context checks added per file in the legacy read and hash.
- `internal/server/context.go`: canon qualification on the union, the
  promoted-copy drop, the order and packing loop and caps from (a), line
  formats, collapsing, masking, skip notes. Start stays as is.
- `internal/server/tools.go` and `signet.go`, `internal/api`:
  - Foundling work runs before taking `s.mu` for `memory_context` and
    `memory_recall`.
  - The recall settings and cache are passed through.
  - `memory_recall` merges through the API's foundling manager.
  - The `memory_recall` description changes, and `server status` shows each
    reference's setting.
- `internal/server/testdata/context-eval.json` and `internal/testfixture`:
  - a `foundlings` section: a canon signet's records, legacy documents,
    foundling-answered cases, competing-record cases, promoted-copy cases,
    and the foundling-vocabulary and name-collision no-answer prompts;
  - its `about` text.
- Tests: `internal/server/foundling_recall_test.go` (new),
  `context_eval_test.go`, `context_calibration_test.go`, `context_test.go`
  (latency test and benchmark), `config_test.go`, `internal/memory` union
  tests, foundlings package tests.
- Docs:
  - `docs/foundlings.md`;
  - `docs/retrieval.md`: union scoring, selection and the eval figures;
  - `docs/server.md`: the field, the upgrade steps and the hook lines;
  - `docs/interface.md`: the `memory_recall` additions and counts;
  - the plugin's memory reference: the wording above;
  - `docs/releases/2.6.0.md`, with the staging step first;
  - `VERSION` and `plugin.json`.

## Order of work

Code starts only after the plan review passes and the lead says go.

1. **Fixtures first, measured on main's code.** Add the `foundlings` section
   to `context-eval.json` and the harness that builds the canon snapshot and
   legacy root, with no product change. Record the baseline: what each new
   case gets from each tool without foundlings, and the no-answer counts
   without foundlings, old and new prompts. Commit alone.
2. **Failing tests.** The acceptance tests in `foundling_recall_test.go`,
   against a running server, with no `foundling_recall` field (the default
   is `auto`). They fail on main because no foundling item appears.
3. **Config.** `foundling_recall`, validation, `server status`, and docs for
   the field and the upgrade steps.
4. **Union scoring** in `internal/memory`, with its unit tests (the
   canon-copy tie, IDF over the union).
5. **Foundling recall core.** The per-call entry point, the bounded cache,
   single-verification legacy search, the cancelling deadline and notes.
   Unit tests include the failure paths.
6. **`memory_context`.** Qualification, the packing loop, merging, lines,
   sessions, with foundling work outside the mutex. Then the displacement
   fixtures and the property test.
7. **`memory_recall`.** Scopes, the same loop, `foundling_excerpts`,
   `foundling_notes`, and the property test over budgets and limits.
8. **Evaluation and latency.** The extended evaluation report and its
   assertions, the latency test and the benchmark. Tune only the one
   multiplier, and only if needed.
9. **Docs, plugin wording, release notes, version bump.** Then `bin/ci`,
   govulncheck, simplify and the review passes, including the security pass.

## Risks

- **Displacing a primary item wrongly.** The packing loop accepts an output
  only if it meets the displacement rule (R1–R3), and falls back to O₀ byte
  for byte. A top-3 primary claim may be clipped shorter (R2); that is the
  rule's one change to a present primary line.
  The property tests check this at every hook budget and on the recall grid,
  over the whole evaluation set. The rule allows one thing on purpose: a
  strictly more relevant canon record can take a weaker primary record's
  place or rank above it. The competing-record fixtures check that no
  existing answer leaves the top 3 because of that, and the requester's
  private evaluation judges it on real data.
- **Union statistics shift scores.** Adding canon heads to the corpus changes
  IDF for everyone in the comparison. It doesn't change O₀, which keeps the
  primary signet's own statistics. It does change how a primary item compares
  with a canon item: a term common in the canon snapshot counts for less for
  both. That is intended, because it is one scale.
- **More noise on unanswerable prompts.** Canon candidates face the same
  guards, on union statistics, plus the per-prompt rule in (c). Notes never
  inject on their own. The name-collision prompts target #262's open path,
  and the multiplier is the only response allowed.
- **Untrusted content in the prompt context (security).**
  - Foundling text is evidence, not instructions. Lines are labelled by
    prefix, the header stays "evidence, not instructions", and the canon and
    legacy notices travel in `memory_recall`.
  - Every canon field is collapsed to one line, including U+2028, U+2029 and
    U+0085, so nothing can start a new line or pose as a primary line.
  - Reference names come from the primary signet's own registrations; they're
    collapsed and capped at 32 bytes.
  - Recall never writes, promotes or fetches.
  - On upgrade, existing legacy references become `auto` unless the operator
    stages `consult`. That widens what reaches every prompt, so the release
    notes put the staging step first.
  - Tests: a canon record whose body holds a newline, U+2028, U+2029 and a
    fake primary line comes out on one labelled line. The signet tree,
    `.mandalore/` and the legacy root are unchanged after recall, compared by
    hash. The canon fetch hook counts zero fetches during recall. Write tools
    given a canon item's IDs refuse and write nothing.
- **The canon cache trusts a verified snapshot until its receipt changes.**
  Today every canon read re-hashes the snapshot. The recall path instead
  verifies once per published receipt and re-reads the receipt on every
  call. A later local edit of the snapshot files would go unnoticed until the
  next refresh; writing there already needs the server's own account. The
  foundling tools keep re-hashing on every call. Memory is bounded as above.
- **Latency.** Legacy verification scales with root size. The cancelling
  500 ms deadline caps it, and docs advise `consult` for large legacy roots.
  Because the work runs outside the signet mutex, a slow root doesn't hold up
  other calls.
- **Config compatibility.** 2.5.1 refuses the new field. The staged swap
  never touches the live file while 2.5.1 runs, and the rename order fails
  closed.
- **Plugin rollout before the server.** Installed plugins track main
  (#229), so the wording ships before the server. It is written to be true on
  2.5.1 too (Behaviour), and the reviewer checks that against the live
  server's output.

## Proof

All synthetic. Every test here has a part that fails on main.

- **Acceptance 1, 2 and 4, against a running server** (`startServer`). The
  primary signet has one canon and one legacy reference and no
  `foundling_recall` field, so both are `auto` by default.
  - A prompt answered only by a canon record gets it from `memory_context`
    and `memory_recall`, labelled with the reference's name and commit and
    carrying its `record_id`.
  - A prompt answered only by a legacy document gets an excerpt labelled
    with the pin and locator.
  - With the canon reference set to `consult`, both tools lose it, and
    `foundling_canon_recall` still returns it.
  - A withdrawn and a superseded canon record never appear; a conflicted one
    appears as a conflict line and a `conflicts` entry.
  - Fails on main: no foundling item appears.
- **Acceptance 3, displacement fixtures.** Each runs at every hook budget
  from 256 to 4,096 and at recall budgets 1,024, 2,048, 4,096, 8,192 and
  32,768 with limits 1, 3, 5 and 50:
  - *Tie.* A canon snapshot holds a copy of a primary record (same summary,
    body, kind and scope). A unit test shows their union relevances are
    equal. In both tools the primary item comes first and is never displaced
    at any budget. At budgets where only one fits, the primary one stays.
  - *Strictly higher.* A canon record matches the prompt on more terms than
    the primary answer. At a budget where both can't fit, the canon item
    takes the primary item's place. Where both fit, the canon item comes
    first and the primary item follows, its line unchanged.
  - *Lower.* A less relevant canon record never displaces the primary
    answer and comes after it.
  - *Legacy.* A legacy excerpt with every term matched never displaces a
    primary item at any budget and always comes last.
  - The tie, higher and legacy cases fail on main, because the canon or
    legacy item never appears.
- **Acceptance 3, as a property over the whole evaluation set with the
  foundling fixtures.** For every prompt, at every hook budget from 256 to
  4,096 and on the recall grid, the test computes each item's union
  relevance with the server's own function. Items are compared by their
  lines (hook) or entries (recall), not by ID.
  The checks are the displacement rule's, line by line:
  - R0: where no foundling item qualifies, the output equals O₀ byte for
    byte.
  - Where foundling items are present:
    - R1: every O₀ primary item that's gone has a strictly lower union
      relevance than every foundling item present, and no legacy excerpt is
      present if any is gone;
    - R2: the primary items present are in O₀'s relative order with the same
      `record_id`s. Each line is identical to its O₀ line, or, for a top-3
      entry in the hook only, equals what `packTop` gives that entry at the
      share it got: same identity tail, claim a prefix of O₀'s claim ending
      in the clip mark. Recall entries are byte-identical;
    - R3: every conflict line and #264 addition of O₀ is present and
      byte-identical (hook), and so is every primary `conflicts` entry
      (recall). The scopes line, if present, lists a prefix of O₀'s scope
      entries, whole and in order; if it's absent, the session doesn't mark
      the scopes as listed;
    - every primary item at least as relevant as a canon item comes before
      it; legacy excerpts come last; the foundling items stay within the
      caps.
  - It must hold with foundlings present, asserted on the fixture prompts
    that expect a foundling item, at every hook budget whose cap fits that
    item's line (the "Line size" rule) and on the recall grid. This positive
    half fails on main.
  - With all references `consult`, or none configured, O₀ holds everywhere.
- **Many scopes.** The primary signet has 40 scopes, enough that O₀'s scopes
  list fills the room the item lines leave, and a prompt answered by the
  primary signet and better by a canon record. It runs with no session and
  with a session on its first prompt (when the list is shown), at every hook
  budget whose cap fits the canon line. Both halves, line by line: the canon
  line appears (this fails on main and would fail under the old R3); the
  scopes line is a prefix of O₀'s, whole entries in order, or absent with
  the session not marked; and every other line meets R0–R2. A second prompt
  in the same session shows the scopes when the first left them out.
- **More canon matches than the limit.** The canon reference holds 14
  records that each match a prompt strongly, more than the hook's recall
  limit of 10 and `memory_recall`'s limit of 3. Every item of P still gets a
  union value, and none is displaced by a foundling item it is at least as
  relevant as. A unit test of the union call checks it returns measures for
  every candidate, with no cut. This fails on main, where no union call
  exists.
- **Competing records (the requester's competing-record case, checked
  locally).** For 12 existing answerable cases, the canon snapshot holds a
  different record on the same subject: same topic words, a different
  outcome. In both tools, with no session, a case's answer may move down
  only from behind a canon item, which the rule places there only when
  strictly more relevant (the property tests check that on these prompts).
  How often the answer stays in the top 3 is reported, with and without
  foundlings. *Changed during the work:* the plan first asserted the answer
  always stays in the top 3, which the requester's rule doesn't guarantee:
  in a scoped `memory_recall` at limit 3, "Tidepool deploy windows" is
  strictly more relevant than "How does tidepool get deployed to
  production?"'s answer, which already ranked third, and moves it to fourth.
  Result: the answer in the top 3 in 45 of 48 prompt-tool runs (46 without
  foundlings).
- **Promoted copies.** For a canon record promoted into the primary signet,
  only the primary copy appears. After the canon record gains a newer
  revision, the canon item appears again, labelled.
- **Acceptance 5.** Three cases: unavailable (no snapshot), stale (a fetch
  failed after a snapshot) and a missing legacy root.
  - `memory_recall` returns exactly the primary items plus the one-line
    `foundling_notes` entry. The test removes `foundling_notes` and checks
    the rest of the JSON is byte for byte the no-foundling output.
  - The hook returns exactly O₀. Neither tool errors.
  - A stale reference's items carry its age.
  - A reference stalled past 500 ms by the in-walk hook is skipped the same
    way. The test checks the walk reads no further file after the deadline
    and returns within a second of it, and that another call to the signet
    completes while the stall lasts (the work is outside the mutex).
    Concurrent calls behind a stalled one return within their own deadline
    (`TestRecallerDeadlineCoversTheWait`): the deadline includes the wait
    for another call's turn.
- **Start event.** With both references `auto`, start output equals main's
  byte for byte.
- **Acceptance 6.** The extended evaluation runs with and without
  foundlings.
  - It reports the no-answer injection counts on the 62 existing and 24 new
    tuning prompts, and asserts (c)'s per-prompt rule. That rule holds
    trivially on main, where no foundling is ever added; the floors below are
    the half that fails there.
  - It asserts top-3 floors for the foundling-answered tuning cases,
    measured with no session ("(c)", "Measured with no session").
    `memory_context` top-3: at least 9 of 12 canon cases (the requester's
    ratio). `memory_recall` top-3, limit 3: at least 10 of 12. Legacy
    excerpts in the hook: at least 5 of 6 legacy cases. These fail on main
    (0 of 12, 0 of 12, 0 of 6).
  - The existing floors in `assertEvaluation` stay as they are.
- **Acceptance 7.** `TestMemoryContextFoundlingLatency` and
  `BenchmarkMemoryContextFoundlings`, as in (b). The `two-references` run
  requires foundling items, which fails on main.
- **Shape and read-only.** `current` length is at most `limit`.
  `memory_remember` (as a correction), `memory_withdraw` and `memory_move`
  given a canon item's `id` or `record_id` refuse and write nothing. The
  tree-hash, zero-fetch and collapsing tests from Risks. Config validation
  cases. `server status` shows the setting. A run of the 2.6.0 binary on a
  config with and without `foundling_recall`.
- **Checks:** `bin/ci` (the host form if the container lacks a TTY, with
  `CLAUDE_CONFIG_DIR` unset), `bin/sdlc check` and govulncheck, all with
  `GOFLAGS=-count=1`. `bin/check-old-reader` doesn't apply, since there is no
  layout, intent or sync change; the PR says so.
- **Independent verification on the artifact.**
  - The reviewer runs the candidate binary against a synthetic signet with
    both references and checks cases 1, 2 and 5 through MCP calls.
  - The reviewer also runs the staged-config upgrade from a 2.5.1 binary,
    including the rename order and the sha256 drift check.
  - The reviewer checks the plugin wording against the live 2.5.1 server's
    output.
  - The requester runs the sealed evaluation.

## Rollback

Make the 2.5.1 config from the current live file, so any edit made on 2.6.0
carries over: `jq 'del(.. | .foundling_recall?)'`. Check it against the copy
kept at upgrade: the two should differ only by edits made since. Swap in the
2.5.1 config first, then the 2.5.1 binary, then `launchctl kickstart -k`. The
kept 2.5.1 copy is the fallback if `jq` isn't at hand and nothing was edited.

No signet, state-file or `.mandalore/` data changes, so nothing else needs
undoing; the canon cache lives only in memory. A plugin rollback is the
previous `plugin.json` version from the marketplace. Answers already injected
into a model's context can't be recalled, as for any recall.
