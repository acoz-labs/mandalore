# Plan: a dotted name also matches its main part

> **No schema change and no re-index.** The main part is worked out from the
> query only. The full-text index already stores a dotted name's words
> separately, and the in-memory ranker already holds each record's words.

## Issue

Closes [#473](https://github.com/acoz-labs/mandalore/issues/473). Merge only:
no release, no version bump.

A query for `examplename.net` will also find records that say only
"examplename", in record search and `memory_compile`. A record holding the
whole name still comes first.

Per-prompt recall (`memory_context`) is conditional. The requester's
[second ruling](https://github.com/acoz-labs/mandalore/issues/473#issuecomment-8130279028)
lets it join only with the meaning gate on, and only if a measurement passes.
It has its own section below, "`memory_context` (conditional)", its own step in
the order of work and one row in the table of callers. If the measurement fails,
those are cut back to "unchanged" and the rest of the plan stands.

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
  coding questions, which is why `memory_context` is treated apart. #227's
  evaluation holds such prompts on purpose ("How do I read a config.toml file in
  Rust?").

None of this needs names to stay whole. The change keeps all three protections,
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
   - **domains:** `com net org dev io ai app co`, plus `uk au nz jp` when the
     label before is `co com org net ac gov edu`;
   - **files:** `go md json py rb rs ts tsx sh sql css html`.
3. What is left gives a main part:
   - a domain's is the label just before the ending;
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
| `go.dev`, `json.org`, `about.md`, `x.com` | none | ending, function word or too short |
| `os.path.join`, `user.address.city`, `heapq.heappush` | none | code, not a listed ending |

**Endings left out.** `js` is mostly product names, and the pinned prompt
"…SvelteKit or Next.js?" is also a scored `search` query: 100 public records
say "next", so a match would reorder it. `toml`, `yaml`, `txt` and `lock` are
mostly conventional file names. `info`, `name`, `id`, `is`, `it`, `me`, `to`,
`log` and `test` are common in code (`logger.info`, `user.id`).

**Common endings.** The ending itself is never looked up. My reading of
acceptance 3: a user who types the bare word "go" or "net" keeps today's
results.

**Other joiners don't change.** Hyphenated and underscored names stay whole
(`examplehost-prod`, `samplefield_id`): splitting them would match
"two-factor" on "factor", which #227 and #232 guard against. Slash and `@`
already split words, so only the dotted name beside them gains a match.

### 2. Ranking: the whole name first, by construction

A small weight can't promise this. The reviewer's prototype at the inflection
weight dropped the exact record from `search`'s 10 results when 260 short
records held the main part. So the rule has two cases, decided for each dotted
name:

- **Some record being ranked holds the whole name.** The main part adds nothing
  to any score. Records matched only by it are listed after every record that
  matches today, so today's results keep their order.
- **None does.** The main part counts as if the user had typed it, for records
  that hold it in their summary or body. Other records' scores don't change.

An all-scope search also shows conflicts whose versions match. A conflict
matched only by the main part is shown in the second case, as for the bare word.
In the first it isn't, because adding it would change the word statistics and
so today's order.

The main part is read in a record's summary and body, never its identifiers, so
`orchard.dev` is not an exact hit on a scope named "orchard". It gets no
inflections, and `inflections`, `terms` and `Terms` don't change.

**In `searchindex.Keyword`** (used by `memory_compile`):

- Whether a record holds the whole name is checked over every scope, because
  two calls' hits are merged on scores that mustn't depend on the filter.
- If one does, today's two reads run unchanged and a third, with its own
  `LIMIT`, adds main-part hits after them. Exact hits can't be crowded out.
- If none does, the main part joins the text query.
- `ExactIdentifiers` counts whole words only, as today.

**Generic names match here too.** `search` for `main.go` can list a record about
"Main street", below any record that holds "main.go". The ruling accepts this:
both tools answer an explicit question. No word list is used anywhere.

### Pinned answers

No recorded answer should change. The public evaluation compares `search` with
v2.5.1 question by question, and only one of its searched questions names a
listed ending: `door.memory.example.com`. A record in its scope holds the whole
name, so today's results keep their order, and the one record that says
"example" is in another scope. "Next.js" is also searched, and `js` isn't an
ending. If a recording does differ, I stop and report it; no recording is edited
or skipped. This is from reading: the recordings haven't been run yet.

### Every caller

| Caller | Changes? |
| --- | --- |
| `search`, records, one scope or all, with or without an embedder | yes |
| `mandalore eval`'s search, which must match the served one | yes |
| `memory_context`, gate off or fallen back | no |
| `memory_context`, gate on and answering | only if the measurement passes |
| `memory_compile`: seeds, backfill, in-scope ranking and its rerank | yes |
| `search` of adopted items, attachments, chain codes, journal | no |
| Adopted lines inside `memory_context` | no |
| Droid's link job (its query is a whole record) | no |
| CLI `memory_recall`, a foundling's recall, the 2.x import check | no |

`memory_compile` already finds a record holding 4.0.1 for "4.0". That stays,
and a test shows it gets no wider.

## `memory_context` (conditional)

**The stop rule.** The reviewer measures a throwaway prototype with the real
model and the gate on, against 4.1.0, on made-up names the change wasn't
designed around. If more than 2% of generic-name prompts that get nothing on
4.1.0 start getting unrelated records, `memory_context` is left out, with no
further tuning. The first small run, with an earlier prototype, had unrelated records
for 16 of 22 generic-name prompts, so I expect it to be left out.

**If it is left out,** `memory_context` never opts in, and a recording proves its
output is unchanged from 4.1.0 (Proof). The PR says so, with the figures.

**If it passes:**

- *Gate off or fallen back* (absent, starting, filling, down, deadline or
  error): no main-part matching, byte for byte 4.1.0's output.
- *Gate on and answering:*
  1. Today's picks are worked out as now, with no main parts.
  2. A second recall, only for a prompt with a main part, opts in. Records that
     pass today's relevance rules there and aren't picks already become
     candidates, after every one of today's picks.
  3. All of them go through the existing keep rule and the cap of 3. No
     threshold changes.
  4. A record matched only by its main part and with no vector is not kept.
     Today's picks without a vector stay kept.
- *A ranked record holds the whole name:* main-part matches are ignored. So an
  unrelated record holding it can hide one that says only "examplename".
- *Adopted lines* don't change: they have no relevance check of their own. A
  prompt that newly gets a record can also get up to three of them, as any such
  prompt does.
- *Files:* `internal/server/context.go` and `meaning_gate.go`, and an opt-in on
  `RecallAllNamed`.
- *Risks:* unrelated records under the 2% bar, and a second recall's time on
  prompts with a dotted name.

| Test, only if it passes | Planted break |
| --- | --- |
| `TestGateMainPartCandidates`: a distinctive name's record is kept; today's picks come first | put the candidates first |
| `TestGateMainPartNeedsAVector` | keep a main-part match with no vector |
| `TestGateMainPartIgnoredWhenHeld` | drop the held check |
| `TestFallbackHasNoMainParts`: every fallback reason, and the gate off | opt in on the fallback path |

## Files that change

- **The rule** (`internal/memory/main_part.go`, new): the main part of a word,
  and the map from query word to main part that both rankers take. It knows
  nothing of `memory_context`.
- **In-memory ranker** (`internal/memory/memory.go`): an opt-in on `Query`, off
  by default, and the two ranking cases in `rank`, `bm25` and `recallHeads`.
- **Entry points** (`internal/memory/service.go`): `RecallEvery`, `RecallScope`
  and `RecallScopeEvery` opt in; `RecallAllNamed` doesn't. `Recall` stays as it
  is, and a new `SearchRecords` is its opted-in form for `search`.
- **Full-text ranker** (`internal/searchindex/keyword.go`): `Filter.MainParts`,
  the whole-name check, the third read, and main-part hits last in `Before`.
- **Compile** (`internal/memory/compile.go`): its four `Keyword` calls and the
  rerank opt in.
- **Server** (`internal/server/tools3.go`, `evaluation.go`): `search` and the
  evaluation call `SearchRecords`.
- **Recording** (`bin/context-golden-4.1.0`, new, and its file in
  `internal/server/testdata`): `memory_context`'s answers to dotted-name prompts
  from v4.1.0's own code.
- **Docs:** the new rule in `docs/retrieval.md`; `docs/design/3.0/02-retrieval.md`
  and `docs/signet-format.md` where they describe matching; the new recording's
  command in `docs/repository.md`.
- **Tests** beside each of these.

## Order of work

1. Failing tests for the issue's examples in `search` and `memory_compile`, and
   the v4.1.0 recording for `memory_context`.
2. The rule, with the table above as a test.
3. The in-memory ranker, then `search`.
4. `Keyword`, then `memory_compile`.
5. *Conditional:* `memory_context` with the gate on.
6. Planted breaks, the public sets, latency, docs, `bin/ci`.
7. After review: a darwin_arm64 candidate from the PR head, with its commit and
   sha256, in the handoff folder. It merges only on the requester's go.

## Risks

- **Reordered search results.** When no record holds the whole name, a record
  with its main part can now pass one that matches another word. That is the
  bare word's behaviour.
- **Unrelated results for generic names.** `search` and `memory_compile` list
  them after whole-name records, or alone if there are none.
- **Two notions of "held".** The full-text index treats `www.examplename.net` as
  holding `examplename.net`; the in-memory ranker doesn't. In compile the
  main-part hits then come later, but still come.
- **Latency.** One more lookup per dotted word and record, and one index check
  per dotted word in compile. `memory_context` does no new work if it is left
  out.
- **Endings are a fixed list.** An unlisted ending behaves as today.
- **CI time.** `internal/server`'s race parts run at about 280 to 320 s of 600 s.
  I report any part past 540 s. Single-goroutine tests join the plain-build step.

## Proof

Each test fails without the fix or under its planted break. Breaks run one at a
time in a worktree of their own.

| Acceptance | Test | Planted break |
| --- | --- | --- |
| 1 Main part matches | `TestDottedNameFindsMainPart`: `search` (one scope and all) and `memory_compile`, through a started server | turn the opt-in off |
| 1, 4 The rule's table | `TestMainPart` | drop the letter check: 4.0.1.md gains one |
| 2 Whole name first | `TestWholeNameFirstInACrowd`: one long record with `crowdname.net`, 260 short ones with "Crowdname" | score the main part at the inflection weight |
| 2 Candidate limit | `TestKeywordKeepsWholeNameInACrowd` | join the main part to the text query when the whole name is held |
| 2 Today's order kept | `TestHeldNameKeepsTodaysResults`: today's results are an unchanged prefix | same |
| 3 Endings never match | `TestEndingsNeverMatch`: `examplename.net` doesn't find "Fishing net"; bare "net" and "go" as today | look up every label |
| 4 Versions, addresses, IDs | `TestVersionsAndIDsStayWhole`, with compile's "4.0" results the same set as with the opt-in off | drop the letter check |
| 4 Identifiers | `TestMainPartIsNoIdentifierHit`: `orchard.dev`, scope "orchard" | add main parts to `Keyword`'s exact words |
| 5 Other joiners | `TestOtherJoinersUnchanged`: hyphen, underscore, slash, `@` | split on hyphens |
| 1 Same as the bare word | `TestDottedNameSearchesAsBareWord`: `search` gives the same records when none holds the whole name and the bare word matches only summaries and bodies | leave the main part out of the score |
| 6 `memory_context` unchanged | `TestContextDottedNamesUnchangedFrom410`: generic and distinctive names, bare and in sentences, against the v4.1.0 recording, with the gate off, on and fallen back. If the conditional part ships, the gate-on answers leave this test | opt `RecallAllNamed` in |
| 6 Callers left out | `TestLinkJobIgnoresMainParts`, and the same for attachments, chain codes, journal, adopted items and `Recall` | opt every caller in |
| 6 Public answers | existing `TestContextUnchangedFrom402`, `TestContextServerUnchangedFrom402`, `TestGateUnchangedFrom5973`, `TestEvaluationMeetsTheBaseline` | list `js` as an ending |
| Speed | `TestRankingWorkGrowsWithTermsNotWords`, extended with dotted words | scan every record word for each main part |

I haven't yet seen each break fail. Any that doesn't gets a better test before
code review, and the PR lists all results.

**Public sets on main** (38e4e8d7, tuning split, no embedder), to be repeated on
the branch:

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
machine (`--exclusive`), as p50 and p95 with the load average. I add a
2,048-byte prompt made of dotted names, and time `memory_compile` with one.

**The PR body** carries the before-and-after table for the issue's examples on
all three surfaces, the joiner decision, and whether `memory_context` shipped,
with the reviewer's figures.

**The independent verifier** runs the issue's examples, and names of their own
choosing, against a server built from the PR head.

## Rollback

Revert the merge commit. Nothing stored changes, so an older binary reads the
same signet with today's matching. No data or release step makes undoing harder.
