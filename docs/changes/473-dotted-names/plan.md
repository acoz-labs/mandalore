# Plan: in search and compile, a dotted name also matches its main part

> **No schema change and no re-index.** The main part is worked out from the
> query only. The full-text index already stores a dotted name's words
> separately, and the in-memory ranker already holds each record's words.

## Issue

Closes [#473](https://github.com/acoz-labs/mandalore/issues/473). Merge only:
no release, no version bump.

A query for `examplename.net` will also find records that say only
"examplename", in record search and `memory_compile`. A record holding the
whole name still comes first.

Per-prompt recall (`memory_context`) doesn't change. The requester's stop rule
left it out after a measurement: with the meaning gate on, 49.7% of generic-name
prompts that get nothing on 4.1.0 newly got an unrelated record, against a limit
of 2% ([figures](https://github.com/acoz-labs/mandalore/issues/473#issuecomment-8130667654)).

### Why today's rule exists, and why it can change

`docs/retrieval.md` says "Domains, versions and identifiers are not split into
matching fragments".

- **Origin.** The tokenizer has kept inner dots since the first engine
  (dc6add6e). Commit 30b7c8ff wrote the sentence while fixing a word hidden by
  a sentence's final period; it gives no reason beyond keeping exact matches
  first. It added a test that "example" doesn't match "api.example.com" and
  "v1.2" doesn't match "v1.2.3".
- **Reason.** The 3.0 design (`docs/design/3.0/02-retrieval.md`, "Identifiers
  match exactly") says the full-text index "would match identifiers by stem or
  by a piece of an ID".
- **What it protects.** Versions, addresses and IDs from matching by a piece;
  exact matches from being outranked; and per-prompt recall from file names in
  coding questions, which is why `memory_context` stays as it is. #227's
  evaluation holds such prompts on purpose ("How do I read a config.toml file in
  Rust?").

None of this needs names to stay whole in an explicit search. The change keeps all three protections,
and keeps the test above unedited: a bare word still doesn't match a longer
dotted name in `search`.

### The likely cause is half the cause

The issue points at `internal/searchindex/keyword.go`. Record search and
`memory_context` don't use it: they rank in memory (`Store.Recall`,
`internal/memory/memory.go`), with a tokenizer of their own. `memory_compile`
uses both. So both rankers change, from one shared rule.

## The rule

### 1. The main part

A query word has a main part only if all of these hold:

1. It has at least two dot-separated labels, and every label contains a letter.
   This keeps versions, addresses and numbers whole.
2. Its last label is a listed ending:
   - **domains:** `com net org dev ai app co`, plus `uk au nz jp` when the
     label before is `co com org net ac gov edu`;
   - **files:** `go md json py rb rs sh ts`.
3. What is left gives a main part:
   - a domain's is the label just before the ending. Under `dev`, `ai`, `app` and
     `co`, only a bare name or `www.` counts; a longer one has no main part;
   - a file's is its first label.
4. The main part has at least 3 characters, and is neither a listed ending nor
   a function word.

| Query word | Main part | Why |
| --- | --- | --- |
| `examplename.net`, `www.examplename.net` | `examplename` | label before the ending |
| `sub.examplename.co.uk`, `examplename.co.uk` | `examplename` | two-label ending |
| `examplefile.go`, `dir/examplefile.go` | `examplefile` | the slash already splits words |
| `examplefile.test.go` | `examplefile` | a file's first label |
| `node.js`, `next.js` | none | `js` isn't listed; see below |
| `go.mod` | none | `mod` isn't listed |
| `main.go`, `readme.md` | `main`, `readme` | generic names match too, below whole-name records |
| `examplename.net.` ending a sentence | `examplename` | final dots are already dropped |
| `e.g`, `i.e` | none | not an ending |
| `4.0.1`, `v4.0.1`, `4.0.1-rc.1`, `10.0.0.1`, `4.0.1.md` | none | a label with no letter |
| a record ID | none | no dots |
| `someone@examplename.net` | `examplename` | `@` already splits words |
| `https://examplename.net/docs/examplefile.go` | `examplename`, `examplefile` | URL punctuation already splits words |
| `docs.examplename.dev`, `mosslantern.pages.dev` | none | could be a shared host; see below |
| `examplename.io`, `mosslantern.github.io` | none | `io` isn't listed; see below |
| `release-4.0.1.md`, `2026.md` | none | a label with no letter |
| `go.dev`, `json.org`, `about.md`, `x.com` | none | ending, function word or too short |
| `os.path.join`, `user.address.city`, `heapq.heappush` | none | code, not a listed ending |

**Endings beyond the issue's seven** (net, com, dev, org, go, md, json). With only
those seven, `examplename.app` or `examplefile.py` would still find nothing, which
is the fault the issue reports. Each addition has its reason:

| Ending | Why it is in |
| --- | --- |
| `ai`, `app`, `co` | common domains for software projects and companies |
| `uk`, `au`, `nz`, `jp`, only after `co`, `com` and the like | without them, `examplename.co.uk` finds nothing |
| `py`, `rb`, `rs`, `ts`, `sh` | source and script files, as `go` is |

`app` also ends some code names (`req.app`). In an explicit search that costs a
weaker extra match, below any whole-name record.

**Shared hosts.** In `mosslantern.github.io` the name is the first label, but in
`docs.examplename.net` it is the second, and only a list of hosts could tell them
apart. So `io` is left out, and the endings where such hosts are common (`dev`,
`app`, and with them `ai` and `co`) accept only a bare name. The cost is that
`examplename.io` and `docs.examplename.dev` find nothing new. Shared hosts under
`com`, `net` and `org` still give the host's name: `mosslantern.wordpress.com`
gives "wordpress".

**Endings left out.** `js` is mostly product names, and the public evaluation's
"…SvelteKit or Next.js?" is a scored `search` question: 100 public records say
"next", so a match could reorder it. `sql`, `css` and `html` often name a
property in code (`page.html`). `toml`, `yaml`, `txt` and `lock` are mostly
conventional file names. `info`, `name`, `id`, `is`, `it`, `me`, `to`, `log` and
`test` are common in code (`logger.info`, `user.id`).

**Common endings.** The ending itself is never looked up. My reading of
acceptance 3: a user who types the bare word "go" or "net" keeps today's
results.

**Other joiners don't change.** Hyphenated and underscored names stay whole
(`examplehost-prod`, `samplefield_id`): splitting them would match
"two-factor" on "factor", which #227 and #232 guard against. Slash and `@`
already split words, so only the dotted name beside them gains a match.

### 2. Ranking: two rankings, joined after the last whole-name record shown

**The guarantee (acceptance 2).** A record that holds a whole name from the query
and that today's answer shows is never pushed down or out by a main-part match,
across scopes and across several dotted names.

Main-part scores never enter today's ranking. A query with a main part is ranked
twice, and the two lists are joined:

1. **Today's list:** the query as typed, exactly as now.
2. **The main-part list:** the same query with each dotted name replaced by its
   main part, ranked as if the user had typed that.
3. **The answer** is today's list up to and including the last whole-name record
   that today's answer *shows*, after its limit and byte budget, then the
   main-part list, then what is left of today's, without repeats.

If today's answer shows no whole-name record, the answer is the main-part list.
If no record holds a main part, it is today's list. A query with no main part is
ranked once, as now.

The cut is the last one shown, not the last one ranked, because protecting a
place nobody sees costs answers. In the review's 100 queries whose whole name
sat in a long note, `search` showed the main-part record in 50 with the cut
at the last one ranked and in all 100 with this one, and no shown whole-name
record moved.

**A different limit or budget** can move the cut. A larger one may show a further
whole-name record, and main-part matches then follow that one, so a main-part
match can sit lower at limit 50 than at limit 10. A shorter answer is therefore
not always the start of a longer one. The guarantee holds at each limit and
budget on its own.

**In compile** a record is shown if it appears in full or as a summary line, so
today's answer is built first. The property test found no shown whole-name record
moved, cut or dropped by this cut in 212 random compiles, so compile uses it too.

*Whole-name record* means one that holds any of the query's dotted names in full.
In the in-memory ranker that is a word lookup. In compile it is whatever the
full-text index finds for the whole names alone.

**What it does for the review's cases:**

- *`twinname.com or twinname.net`:* the record holding `twinname.net` keeps its
  place, and the short "Twinname" records follow it.
- *"what is the plan for quillmarsh.net":* the record saying only "Quillmarsh"
  comes right after the whole-name record, ahead of records sharing just "is" or
  "the".
- *`main.go` in another scope:* compile joins its complete rankings, across
  scopes, so 40 in-scope "main" records follow the `main.go` record.
- *Compile without a scope:* today a 50-hit read picks the five seeds and a
  1,000-hit read fills the rest. For a query with a main part, both come from the
  one joined 1,000-hit list. Joined separately, a whole-name record ranked 61st
  isn't seen when seeds are picked, and it fell to 64th.

I checked the first two, the newer/older case below and the 260-record crowd by
joining main's own rankings in a throwaway test. In 400 random queries, none of
532 whole-name places moved, with keyword ranking alone or with simulated
meaning ranks. The reviewer's prototype confirmed these through the tools.

**What it costs:**

- A main-part match comes after everything today's ranking puts above the last
  whole-name record shown. If that record is near the end of the answer, the
  main-part match can miss it.
- After that record, today's results can be reordered or pushed out.
- Such a query is ranked twice, which roughly doubles its time (the reviewer's
  prototype: `search` 158 to 319 ms, compile 78 to 168 ms, on a busy machine).
  The two rankings share what is simple to share: the loaded records, their word
  index, and one embedding of the query as typed.

**One exception to "as if typed".** The main part isn't matched against
identifiers, so `orchard.dev` is not an exact hit on a scope named "orchard".
`inflections`, `terms` and `Terms` don't change.

**Newer and older decisions.** Today's pairing puts the newer decision ahead of
an older one only when both match. If the newer matches only by the main part, it
now comes after the older whole-name record, by its own score. On main it isn't
listed at all. Pairs that both match today keep their order, as do pairs within
the main-part list, as for the bare word.

**Conflicts.** An all-scope search also shows a contested record that matches only
by the main part. It comes from the main-part list, so today's word statistics
don't change.

**Byte budgets** could also push a record out, so whole-name records are packed
first:

- `search` packs today's conflicts and today's list up to the last whole-name
  record shown exactly as now, then the main-part conflicts, then the rest. With an
  embedder, the join happens after fusion and pairing, so meaning ranks can't
  lift a main-part match over a whole-name record.
- `memory_compile` sizes its header for the total number of records, and a longer
  total can take a few bytes from the last one shown. If a whole-name record
  shown in today's answer would be cut, lost or moved down, compile returns
  today's answer.

**Generic names match here too.** `search` for `main.go` can list a record about
"Main street", below any record that holds "main.go". The ruling accepts this:
both tools answer an explicit question.

### Pinned answers

No recorded answer should change. The public evaluation compares `search` with
v2.5.1 question by question, and only one of its searched questions names a
listed ending: `door.memory.example.com`. A record in its scope holds the whole
name, and the one record that says "example" is in another scope, so no record
gains a match. "Next.js" is also searched, and `js` isn't an
ending. If a recording does differ, I stop and report it; no recording is edited
or skipped. The reviewer's first prototype, with only the issue's seven endings,
kept the evaluation and the pinned 4.0.2 and gate answers unchanged. With this
list, the evaluation, the pinned 4.0.2 and gate answers and the speed corpus all
pass on the reviewer's later prototype; adding `js` fails the evaluation. `memory_context`'s recordings don't depend on it.

### Every caller

| Caller | Changes? |
| --- | --- |
| `search`, records, one scope or all, with or without an embedder | yes |
| `mandalore eval`'s search, which must match the served one | yes |
| `memory_context`, gate off, on or fallen back | no |
| `memory_compile`: seeds, backfill, in-scope ranking and its rerank | yes |
| `search` of adopted items, attachments, chain codes, journal | no |
| Droid's link job (its query is a whole record) | no |
| CLI `memory_recall`, a foundling's recall, the 2.x import check | no |

`memory_compile` already finds a record holding 4.0.1 for "4.0". That stays,
and a test shows it gets no wider.

## Files that change

- **The rule** (`internal/memory/main_part.go`, new): the main part of a word,
  and the map from query word to main part that both rankers take.
- **The join** (`internal/memory/main_part.go`): one function that both `search` and compile
  use.
- **In-memory ranker** (`internal/memory/memory.go`): words on `Query` that aren't
  matched against identifiers. Scoring doesn't change otherwise.
- **Entry points** (`internal/memory/service.go`): a new `RecallMainParts`
  ranks twice over one read, and `PackRecall` fits a ranking as `Recall` does. `Recall`, `RecallScope`,
  `RecallScopeEvery` and `RecallAllNamed` keep today's behaviour.
- **Full-text ranker** (`internal/searchindex/keyword.go`): the same exception for
  identifiers, on `Filter`. Its reads, limits and order don't change.
- **Compile** (`internal/memory/compile.go`): both rankings for the query seeds,
  the backfill and the in-scope ranking, joined before seeds are chosen; and the
  fall back to today's answer.
- **Server** (`internal/server/tools3.go`, `evaluation.go`): `search` and the
  evaluation share `searchRecords`, which joins, after fusion when there is an
  embedder, and packs.
- **Recording** (`bin/context-golden-4.1.0`, new, and its file in
  `internal/server/testdata`): `memory_context`'s answers to dotted-name prompts
  from v4.1.0's own code.
- **Docs:** the new rule in `docs/retrieval.md`, which also says plainly that
  per-prompt recall doesn't match main parts, and why: the meaning gate can't
  tell a generic name from a distinctive one; `docs/design/3.0/02-retrieval.md`
  where it describes matching; the new recording's
  command in `docs/repository.md`.
- **Tests** beside each of these.

## Order of work

1. Failing tests for the issue's examples in `search` and `memory_compile`, and
   the v4.1.0 recording for `memory_context`.
2. The rule, with the table above as a test.
3. The join and the in-memory ranker, then `search`, with and without an embedder.
4. `Keyword`, then `memory_compile`.
5. Planted breaks, the public sets, latency, docs, `bin/ci`.
6. After review: a darwin_arm64 candidate from the PR head, with its commit and
   sha256, in the handoff folder. It merges only on the requester's go.

## Risks

- **Reordered search results.** With no whole-name record shown, or after the last,
  a record with the main part can pass one that matches another word. That is the
  bare word's behaviour.
- **Unrelated results for generic names.** `search` and `memory_compile` list
  them after whole-name records, or alone if there are none.
- **Latency.** A query with a main part is ranked twice in `search` and
  `memory_compile`, and compile may pack twice. Every other query, and
  `memory_context`, does no new work.
- **Endings are a fixed list.** An unlisted ending behaves as today.
- **CI time.** `internal/server`'s race parts run at about 280 to 320 s of 600 s.
  I report any part past 540 s. Single-goroutine tests join the plain-build step.

## Proof

Each test fails without the fix or under its planted break. Breaks run one at a
time in a worktree of their own.

| Acceptance | Test | Planted break |
| --- | --- | --- |
| 1 Main part matches | `TestDottedNameFindsMainPart`: `search` (one scope and all) and `memory_compile`, through a started server | turn the opt-in off |
| 1, 4 The rule's table | `TestMainPart` | drop the letter check: `2026.md` and `release-4.0.1.md` gain one |
| 2 Whole name first | `TestWholeNameFirstInACrowd`: one long record with `crowdname.net`, 260 short ones with "Crowdname", 900 unrelated | answer with the main-part list alone; and, separately, score the main part at the inflection weight in today's list |
| 2 Candidate limit | `TestKeywordKeepsWholeNameInACrowd`: the same crowd in compile; the whole-name record is first and "Crowdname" records follow it | use the main-part list alone |
| 2 Several names | `TestWholeNameKeptAcrossNames`: `twinname.com or twinname.net` | choose the last whole-name record from the first name only |
| 2 Across scopes | `TestCompileKeepsWholeNameFromAnotherScope`: `main.go` elsewhere, 40 "main" records in scope; it is first, and more "main" records follow than today's answer shows, as that always lists the scope's five newest | join each scope group on its own |
| 2 Compile without a scope | `TestCompileSeedsComeFromTheJoinedList`: `copper kettle tidewell.net`, the whole-name record ranked 61st, 3 "Tidewell" records after it | join the 50-hit read on its own |
| 2 Compile's fall back | `TestCompileFallsBackWhenTheHeaderGrows`: a fixed signet and budget, found by stepping the budget a byte at a time | skip the fall back |
| 2 Shown, not ranked | `TestCutIsTheLastWholeNameShown`: a whole-name record below the limit doesn't hold main-part matches back; the same query at limits 10 and 50 keeps every shown one in place | cut at the last one ranked |
| 2 Any query | `TestWholeNamePlacesNeverMove`: random signets and queries, `search` with and without an embedder, one scope and all, at small budgets; `TestCompileWholeNamePlacesNeverMove` does the same for compile | join before fusion |
| 2 Newer decision | `TestWholeNameAheadOfNewerDecision` | pair after the join |
| 2 Pending revision | `TestWholeNameWithAPendingRevision`: a whole-name record with a revision not yet in effect, at every budget near its size | take the hits from the joined ranking only |
| No main part, no change | `TestCompileSeedsOnlyFromTheBestPieces`: with no scope, only records of the best 50 pieces seed a compile, as on main | seed from the longer read |
| 1 Beside common words | `TestMainPartAheadOfFunctionWords`: "what is the plan for quillmarsh.net" | append main-part matches after all of today's list |
| 1 Conflicts | `TestMainPartConflictShown`, and today's scores unchanged by it | drop them; add them to today's statistics |
| 2 Conflicts and the budget | `TestMainPartConflictPackedAfterWholeName`: at every budget where today's search shows the whole-name record, it is still shown | pack main-part conflicts ahead of whole-name records |
| 3 Endings never match | `TestDottedNameFindsMainPart`: `examplename.net` doesn't find "Fishing net"; bare "net" does | look up every label |
| 4 Versions, addresses, IDs | `TestVersionsAndIDsStayWhole`: `4.0.1`, `v4.0.1`, `10.0.0.1`, a record ID, `2026.md`, `release-4.0.1.md`, with records holding "2026" and "release-4"; compile's "4.0" results are the same set as main's | drop the letter check |
| 4 Identifiers | `TestMainPartIsNoIdentifierHit`: `orchard.dev`, scope "orchard", in both rankers | match main parts against identifiers |
| 1 Shared hosts | `TestDottedNameFindsMainPart` and `TestMainPart`: `mosslantern.github.io` and `mosslantern.pages.dev` don't find "GitHub token rotation" or "Pages" | list `io`; accept longer names under `dev` |
| 5 Other joiners | `TestOtherJoinersUnchanged`: hyphen, underscore, slash, `@` | split on hyphens |
| 1 Same as the bare word | `TestDottedNameSearchesAsBareWord`: `search` gives the same records in the same order when none holds the whole name and no scope is named for the bare word | leave the main part out |
| 6 `memory_context` unchanged | `TestContextDottedNamesUnchangedFrom410`: generic and distinctive names, bare and in sentences, against the v4.1.0 recording, with the gate off, on and fallen back. Its records hold the main parts and not the whole names, so a leak shows | use the main-part list in `RecallAllNamed` |
| 6 Callers left out | `TestCallersThatIgnoreMainParts`: `Recall`, `RecallAll`, the journal, the link job, attachments and chain codes; `TestAdoptedSearchIgnoresMainParts` | use the main-part list in each |
| 6 Public answers | existing `TestContextUnchangedFrom402`, `TestContextServerUnchangedFrom402`, `TestGateUnchangedFrom5973`, `TestEvaluationMeetsTheBaseline` | list `js` as an ending |
| Speed | `TestNoMainPartNoExtraRanking`: a query with no main part, or one no record holds, takes no extra ranking; one that is held takes exactly two | rank twice for every query |

Every break was run, and each fails its test. The PR lists the results.

**Public sets on main** (38e4e8d7, tuning split, no embedder; the reviewer's run
gave the same figures), to be repeated on the branch:

| Set | False injections | Hook top 1 / top 3 | Search top 1 / top 3 |
| --- | --- | --- | --- |
| No-memory | 3 prompts, 2,954 bytes | – | – |
| Collisions | 2 prompts, 1,261 bytes | – | – |
| Generic two-word | 0 | – | – |
| Cases | – | 723 / 785 of 880 | 68 / 82 of 88 |
| Short questions | – | 34 / 36 of 38 | 35 / 36 of 38 |
| Named guard | – | 8 / 8 of 10 | 9 / 10 of 10 |
| Either-or choice | – | 26 / 26 of 32 | 29 / 30 of 32 |

These sets hold few dotted names, so they show no harm rather than the new
behaviour. The tests above cover that. `memory_context`'s figures must be
identical on the branch, not only no worse.

**Latency.** `TestPromptLatencyAtTheLimit` on main and branch, alone on a quiet
machine (`--exclusive`), as p50 and p95 with the load average. I also
time `search` and `memory_compile` on both, with one dotted name in a sentence and
with a 2,048-byte query made of dotted names. The PR reports both timings. A test
counts rankings: a query with no main part takes exactly one.

**The PR body** carries the before-and-after table for the issue's examples on
all three surfaces (`memory_context`'s is unchanged), the joiner decision, and
that `memory_context` was left out, with a link to the figures.

**The independent verifier** runs the issue's examples, and names of their own
choosing, against a server built from the PR head.

## Rollback

Revert the merge commit. Nothing stored changes, so an older binary reads the
same signet with today's matching. No data or release step makes undoing harder.
