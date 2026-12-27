# Plan: a dotted name also matches its main part

> **No schema change and no re-index.** The main part is worked out from the
> query only. The full-text index already stores a dotted name's words
> separately, and the in-memory ranker already holds each record's words.

## Issue

Closes [#473](https://github.com/acoz-labs/mandalore/issues/473). Merge only:
no release, no version bump.

A query for `examplename.net` will also find records that say only
"examplename", in record search, `memory_context` and `memory_compile`. A
record holding the whole name still comes first. The issue's comments are part
of the contract, including the requester's ruling that a generic name
(`main.go`) gets no main-part match in `memory_context`.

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
  coding questions. #227's evaluation holds such prompts on purpose
  ("How do I read a config.toml file in Rust?").

None of this needs names to stay whole. The change keeps all three protections,
and keeps the test above unedited: a bare word still doesn't match a longer
dotted name in `search` or `memory_context`.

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
| `main.go`, `readme.md` | `main`, `readme` | but not in `memory_context` (rule 3) |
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
  that hold it. Other records' scores don't change, and for them the whole
  name still counts as a word no record has.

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

### 3. `memory_context`: distinctive names only

A main part is *generic* if every hyphen- or underscore-separated piece of it
is a common word. A generic main part is ignored in per-prompt recall. The whole
name still matches, so a prompt naming `main.go` finds a record that contains
"main.go". `search` and `memory_compile` don't apply this.

**No rule without a list worked.** I measured candidates on names I hadn't
designed around: 719 file names used by three or more packages in macOS's
developer files and open-source packages, 372 of them English words, and 6,073
one-word Homebrew product names.

| Rule | English file names let through | Product names lost |
| --- | --- | --- |
| Shorter than 9 letters is generic | 27% (of all 719) | 81% |
| Shorter than 11 letters is generic | 11% (of all 719) | 94% |
| SCOWL list, size 20 (11,074 words) | 26% | 5% |
| SCOWL list, size 35 (40,155 words) | 16% | 11% |
| **SCOWL list, size 50 (63,334 words)** | **7%** | **13%** |

Two other signals fail in the reviewer's runs with the real model. Similarity
overlaps: "parser.go" scored 0.45 against an unrelated record, and
"examplename.net" 0.40 against its own. Rarity doesn't separate them, as each
generic word was in only one or two records.

**The list.** [SCOWL](http://wordlist.aspell.net/) 2020.12.07, size 50, English, American and British words of
3 or more letters a–z: 163 KB compressed. Its licence allows use, copying,
modification and sale if its notice is kept, which goes in `NOTICE`. A second
list of 60 computing words covers what a dictionary lacks (`config`, `readme`,
`utils`, `metadata`). Its rule: not in SCOWL 50, and a file name in three or
more packages of both that corpus and the Go module tree. It lowers the 7% to
5%, but it was drawn from the same names, so 7% is the honest figure.

**What it still gets wrong:**

- *Lets through:* computing words on neither list, such as `params`, `admin`,
  `repo` and `docker`. "What is docker.md?" can bring a record titled "Docker".
- *Loses:* names that are also words. `orchard.dev` and `beacon.dev` find
  nothing by main part in `memory_context`; `search` finds them.

**The rejected alternative** is a short hand list of file names (main, index,
readme, config, test). It lets through every word nobody thought of: `garden.md`,
`handler.go`, `parser.go`.

**As good as the bare word, no better.** Where no record holds the whole name, a
distinctive dotted name finds what its main part typed alone finds. Both find
nothing in a long prompt where other words are in no record ("Fix the bug in
examplename.net"). That is today's weak-match rule, which doesn't change.

**The meaning gate** needs no change. A main-part match is one of today's picks,
so it must also pass the similarity score (0.36, or 0.28 in the top ten). With
the gate off, or fallen back, the word lists alone keep generic names out. A
newly matched record can bring its newer/older pair, as the bare word does.

### Pinned answers

No recorded answer should change. Of the public prompts' dotted names, only
`door.memory.example.com` has a listed ending:

| Pinned prompt names | Result |
| --- | --- |
| `door.memory.example.com` | main part `example` is generic, and a record holds the whole name |
| `config.toml` | `toml` isn't an ending |
| `next.js` | `js` isn't an ending |
| `os.path.join`, `user.address.city`, `heapq.heappush`, `datetime.fromisoformat` | not an ending |
| `2.4`, `4.0`, `apache-2.0` | a label with no letter |

The generated prompts of the speed recording (#476) hold only versions. If a
recording does differ, I stop and report it; no recording is edited or skipped.

### Every caller

| Caller | Changes? |
| --- | --- |
| `search`, records, one scope or all, with or without an embedder | yes |
| `mandalore eval`'s search, which must match the served one | yes |
| `memory_context`, prompt, gate off, on or fallen back | yes, distinctive names only |
| `memory_compile`: seeds, backfill, in-scope ranking and its rerank | yes |
| `search` of adopted items, attachments, chain codes, journal | no |
| Adopted lines inside `memory_context` | no |
| Droid's link job (its query is a whole record) | no |
| CLI `memory_recall`, a foundling's recall, the 2.x import check | no |

Adopted lines stay as they are because they have no relevance check of their
own: they join any prompt that got a record. One effect remains: a prompt that
now gets a record can also get up to three adopted lines, as any such prompt
does.

`memory_compile` already finds a record holding 4.0.1 for "4.0". That stays,
and a test shows it gets no wider.

## Files that change

- **The rule** (`internal/memory/main_part.go`, new): the main part of a word,
  the generic check, and the map from query word to main part that both rankers
  take.
- **Word lists** (`internal/memory/words/`, new): the compressed SCOWL list, the
  60 words, and a note of source, archive hash and how to rebuild. Loaded once,
  on the first dotted name.
- **In-memory ranker** (`internal/memory/memory.go`): an opt-in on `Query`, off
  by default; the two ranking cases in `rank`, `bm25` and `recallHeads`; and a
  mark on `Packet` for records that match an absent name by its main part.
- **Entry points** (`internal/memory/service.go`): `RecallEvery`, `RecallScope`,
  `RecallScopeEvery` and `RecallAllNamed` opt in. `Recall` stays as it is, and a
  new `SearchRecords` is its opted-in form for `search`.
- **Full-text ranker** (`internal/searchindex/keyword.go`): `Filter.MainParts`,
  the whole-name check, the third read, and main-part hits last in `Before`.
- **Compile** (`internal/memory/compile.go`): its four `Keyword` calls and the
  rerank opt in.
- **Server** (`internal/server/tools3.go`, `evaluation.go`, `context.go`):
  `search` and the evaluation call `SearchRecords`; `relevance` reads the new
  mark.
- **Docs:** the new rule in `docs/retrieval.md`; `docs/design/3.0/02-retrieval.md`
  and `docs/signet-format.md` where they describe matching; `NOTICE`; the
  list's rebuild step in `docs/repository.md`.
- **Tests** beside each of these.

## Order of work

1. Failing tests for the issue's examples on all three surfaces.
2. The rule and word lists, with the table above as a test.
3. The in-memory ranker, then `search`.
4. `memory_context` with the generic check.
5. `Keyword`, then `memory_compile`.
6. Planted breaks, the public sets, latency, docs, `bin/ci`.
7. After review: a darwin_arm64 candidate from the PR head, with its commit and
   sha256, in the handoff folder. It merges only on the requester's go.

## Risks

- **Unwanted records in prompts.** The main risk. Contained by the word lists,
  the unchanged relevance rules and the pinned answers. The two error kinds
  above remain.
- **Reordered search results.** When no record holds the whole name, a record
  with its main part can now pass one that matches another word. That is the
  bare word's behaviour.
- **A whole name held by an unrelated record.** `memory_context` then ignores
  the main part, so it can miss a record that says only "examplename". `search`
  still lists it.
- **Latency.** One more lookup per dotted word and record, one index check per
  dotted word in compile, and the word list's one-time load. The load is timed
  and moved to start if a first prompt shows it.
- **Endings are a fixed list.** An unlisted ending behaves as today.
- **CI time.** `internal/server`'s race parts run at about 280 to 320 s of 600 s.
  I report any part past 540 s. Single-goroutine tests join the plain-build step.

## Proof

Each test fails without the fix or under its planted break. Breaks run one at a
time in a worktree of their own.

| Acceptance | Test | Planted break |
| --- | --- | --- |
| 1 Main part matches | `TestDottedNameFindsMainPart`: `search`, `memory_context`, `memory_compile`, through a started server | turn the opt-in off |
| 1, 4 The rule's table | `TestMainPart` | drop the letter check: 4.0.1.md gains one |
| 2 Whole name first | `TestWholeNameFirstInACrowd`: one long record with `crowdname.net`, 260 short ones with "Crowdname" | score the main part at the inflection weight |
| 2 Candidate limit | `TestKeywordKeepsWholeNameInACrowd` | join the main part to the text query when the whole name is held |
| 2 Today's order kept | `TestHeldNameKeepsTodaysResults`: today's results are an unchanged prefix | same |
| 3 Endings never match | `TestEndingsNeverMatch`: `examplename.net` doesn't find "Fishing net"; bare "net" and "go" as today | look up every label |
| 4 Versions, addresses, IDs | `TestVersionsAndIDsStayWhole`, with compile's "4.0" results the same set as with the opt-in off | drop the letter check |
| 4 Identifiers | `TestMainPartIsNoIdentifierHit`: `orchard.dev`, scope "orchard" | add main parts to `Keyword`'s exact words |
| 5 Other joiners | `TestOtherJoinersUnchanged`: hyphen, underscore, slash, `@` | split on hyphens |
| 6 Generic names add nothing | `TestGenericNamesAddNothing`: file and domain names, bare and in "What does X do?", gate off, on and fallen back | skip the generic check |
| 6 Whole generic name | `TestWholeGenericNameStillFound`: `main.go` finds "cmd/tool/main.go" | drop a generic word altogether |
| 6 Same as the bare word | `TestDottedNameDoesAsBareWord`: same records over a set of prompts, long ones included | count the whole name as absent |
| 6 Callers left out | `TestLinkJobIgnoresMainParts`, and the same for attachments, chain codes, journal, adopted items and `Recall` | opt every caller in |
| 6 Public answers | existing `TestContextUnchangedFrom402`, `TestContextServerUnchangedFrom402`, `TestGateUnchangedFrom5973`, `TestEvaluationMeetsTheBaseline` | list `js` as an ending |
| 7 Word lists | `TestGenericWordLists`: hash, count, and the 60-word rule's exclusions | edit the list |
| Speed | `TestRankingWorkGrowsWithTermsNotWords`, extended with dotted words | scan every record word for each main part |

I haven't yet seen each break fail. Any that doesn't gets a better test before
code review, and the PR lists all results.

**Names in tests** are made up, and the generic ones include words on no hand
list. Plan and code review should add names of their own.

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
behaviour. The tests above cover that.

**Latency.** `TestPromptLatencyAtTheLimit` on main and branch, alone on a quiet
machine (`--exclusive`), as p50 and p95 with the load average. I add a
2,048-byte prompt made of dotted names, and time `memory_compile` with one.

**The PR body** carries the before-and-after table for the issue's examples on
all three surfaces, the joiner decision, both error kinds of the generic check,
and why a rule alone wasn't enough.

**The independent verifier** runs the issue's examples, and names of their own
choosing, against a server built from the PR head, with the meaning gate off and
on with the real model.

## Rollback

Revert the merge commit. Nothing stored changes, so an older binary reads the
same signet with today's matching. No data or release step makes undoing harder.
