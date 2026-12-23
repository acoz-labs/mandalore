# Plan: a meaning-score gate for per-prompt recall

> **No schema change.** Vectors from the new model go into the existing
> `embeddings` table under their own model version, and each model's vector
> length is checked when its vectors are read. The gate's bookkeeping lives in
> memory and is worked out again at each start. Going back to 4.0.2 needs no
> migration (Rollback).

## Issue

Refs #478. Per-prompt recall (`memory_context`, event `prompt`) gets a gate
kind, `meaning`, that is off by default. It uses embeddinggemma-300M's cosine
score as a second check on the records today's rules pick, and can add up to two
records those rules missed.

The issue's five rules are frozen. The requester's rulings of 2026-12-23
(below, "Rulings") are part of the contract. With the gate off, or whenever the
gate can't run, a prompt gets exactly 4.0.2's output.

### Rulings (contract)

1. **No fusion on the gate path.** The gate starts from 4.0.2's order with no
   embedder: relevance, then first seen, then ID, with `fuseKept` skipped. The
   output is the kept records in that order, then the added ones, best cosine
   first. Every fallback, whatever the reason, gives exactly 4.0.2's output with
   no embedder: no fusion, even when gemma's scores exist, and the #264 pass
   runs.
2. **Sensitive records.** 4.0.2 excludes only withdrawn records, and today's
   picks stay unfiltered. Rule 2 never adds a record labelled `sensitive` or
   `restricted`. Such records keep their place in the top-ten ranking.
3. **Step order on the gate path:**
   1. Work out the best relevance and the 0.65 relative cut over all candidates
      (`chooseRanked` with no vectors, newer-first placement included).
   2. Drop what the session already has (`session.fresh`).
   3. Apply the meaning thresholds.
   4. Take the first 3.

   De-duplication doesn't change the relative cut. The gate-off path is
   untouched.
4. **The top-ten check** ranks every record that is current and in an allowed
   scope and has a vector, over the whole set, not meaning search's 50-record
   list. A record the session already has keeps its place in the ranking. "Ten
   best" means places 1 to 10, ties broken by record ID.
   - *Current* means recallable as `RecallableRecordsAll` defines it: not
     withheld, not conflicted or move-conflicted, content head in effect.
   - *Allowed scope*: the prompt path allows every scope, as 4.0.2 does.
   - *Has a vector* means the matrix holds a vector of the configured model for
     the record's piece, and its stored text hash equals the hash of the
     record's current text (the check `rankByMeaningScored` makes, done in
     memory from the recallable revision's summary and body).
5. **Only a supervised embedder with the pinned gemma hash.** Any endpoint is
   refused.
6. **Records without vectors.** This replaces "until every record has a
   vector":
   - Until the first fill is done, prompts use today's rules.
   - After it, a record with no vector, whether waiting or refused, is kept if
     today's rules pick it (within the cap of 3) and is never added.
   - Health shows how many records are refused.

   "First fill" is defined under Mechanics.
7. **Caps and pairs.**
   - If the older record of a newer-first pair passes, the newer one comes with
     it, placed just ahead of it, and both count toward the caps.
   - If only the newer one passes, it goes alone.
   - If one place is left when the older one passes, it goes to the newer one,
     alone.
   - The #264 second pass is skipped on the gate path, and meaning additions
     take its place.
   - Conflict lines and adopted items are unchanged.
   - Pairs and #264 prompts never occurred in the held-out set, so tests cover
     both.

**Explicit search** keeps 4.0.2's behaviour: hybrid ranking whenever the
embedder is up, so with gemma it's gemma hybrid. That's accepted, on condition
that the candidate passes the requester's private lookup and no-memory sets
against 4.0.2 with no embedder. A later option that runs the gate with
keyword-only search stays a one-line change, a nil vector ranker in `search`
behind a gate flag. It isn't built now. Search latency with gemma up is
reported. `memory_compile` uses no vectors and doesn't change.

**Offline replay** (new requirement). `mandalore eval replay` prints, for one
prompt on a copy of a signet, today's picks, the kept and added record IDs with
their scores and places, and any fallback reason. A live server never logs,
stores or reports prompt text.

### The rules as built

For a prompt on the gate path, when the gate is ready (Mechanics):

1. **Today's picks.** `relevantGated` runs with no vectors and without the #264
   pass, producing `chooseRanked`'s records, cut and placement done.
   `session.fresh` then drops what the session has.
2. **Keep.** Walk the picks in order. A record passes when:
   - its score is ≥ 0.36, or ≥ 0.28 with a place of 1–10 in the ranking;
   - or the prompt has more than 45 distinctive words and its score is ≥ 0.50
     (the ten-best path doesn't apply then);
   - or it has no vector, which passes it under ruling 6.

   Pairs follow ruling 7. Keeping stops at 3 records.

   *Distinctive words* means `len(strings.Fields(significant(prompt)))`,
   today's definition, duplicates counted.
3. **Add.** Up to `min(2, 5 − kept)` records, best cosine first (ties by record
   ID). Candidates must:
   - be in the ranking;
   - score ≥ 0.50;
   - not be kept already, and not given to this session;
   - not be labelled `sensitive` or `restricted`.

   A long prompt (over 45 distinctive words) adds nothing.
4. **Output.** The kept records, then the added ones, go through 4.0.2's
   packing in the call's budget (default 2,048 bytes, range 256–4,096): the
   first three share the room, clipped, and later records go in only if they
   fit whole. Conflict lines, the scopes list and adopted items are built as in
   4.0.2. Adopted items join only when at least one record is injected.
5. **Score.** The score is the dot product of unit vectors:
   - the query: the prefix `task: search result | query: ` plus the prompt, cut
     to 2,048 bytes at a rune boundary;
   - the record: the prefix `title: none | text: ` plus the summary, `"\n"` and
     the body. The newline is there even when the body is empty, and there's no
     label line.

   A record too long for the 2,048-token context is cut to 7,000 bytes, then
   4,000, then 2,500, whichever fits first.

### Mechanics

- **Ready.** The gate runs a prompt only when all three hold; otherwise the
  prompt falls back, and the fallback is counted under the reason in brackets:
  - the embedder is up and the prompt's embedding came back within 150 ms
    (`absent`, `starting`, `down`, `deadline`);
  - the signet's first fill is done (`filling`);
  - the vectors loaded at start (`filling`).
- **Fallback** calls the gate-off code path with nil vectors. That's 4.0.2's
  no-embedder path, #264 pass included, so its output is 4.0.2's with no
  embedder, byte for byte.
- **First fill** is a latch per signet and per running process, for the
  configured model version. It isn't stored; it's worked out again at each
  start.
  - At start, `loadVectors` queues every piece without a current vector, as
    today. The record-class pieces it queues become the signet's *fill set*,
    held in memory.
  - The worker removes a piece from the fill set when it settles it: embedded,
    refused (parked), or gone.
  - When the fill set is empty, the latch is set and stays set for the life of
    the process.
  - New saves never join the fill set. After the latch they are keep-only
    until embedded (ruling 6).
  - The nightly reload's re-queueing doesn't touch the latch.
  - The nightly reload builds a new matrix and swaps it in, so a prompt never
    sees a half-loaded one.
- **What a start needs to fill:**
  - After a model change (a restart with a new `embedder`), the fill set is
    every record, and the gate waits for the whole re-embed.
  - After a plain restart, the fill set is only the records still without a
    current vector: refused ones and any saved while no embedder ran. Each is
    tried once more, which typically takes seconds, and then the gate runs.
  - If loading the vectors fails at start, the latch is never set; the gate
    stays in fallback and health says why.
- **Refused records.** `s.unembeddable` keeps its item keys and also records
  each item's class and owner. Health counts distinct *records* among refused
  record-class items. Journal and other pieces don't count.
- **Deadline.** 150 ms, the existing `vectorDeadline`: meaning search's bound
  today, well inside the 1 s prompt deadline. A miss only costs a fallback.
- **Locking.** The prompt is embedded before the signet's lock is taken, as
  meaning search is today. Scoring runs under the lock: a full matrix scan, the
  recallable set, and in-memory hashes of current text.

### Acceptance, item by item

1. **Off by default; refused with any other embedder.** The key is
   `"gate": {"kind": "meaning"}`. Without it, or with `kind: rules`, nothing
   changes. Config validation, at load, refuses `meaning`:
   - with no `embedder`;
   - with any `endpoint`;
   - with a supervised `model_sha256` other than `b5ce9d77…0490d63`;
   - with `second_stage`.

   Each message names the model the thresholds belong to. The file's hash is
   checked again at every child start, as today, so a different file is
   refused, the embedder stays down, and the gate falls back.
2. **Fallback.** Prompts fall back to 4.0.2's no-embedder output when the
   embedder is absent, starting or down, or when it misses its deadline. Each
   case has a test (Proof).
   - Health shows the gate's state in the existing `embedder` row's message,
     only while the gate is on. No new row is added, so a rollback leaves none
     behind.
   - `signet_status` gains a `prompt_gate` object, only while the gate is on:
     `{"kind": "meaning", "state": "on|filling|falling-back", "prompts": N,
     "fell_back": M, "fell_back_by": {"absent", "starting", "down", "deadline",
     "filling"}, "refused_records": R}`. Counts run since start, per signet,
     with no prompt text.
3. **Gate off is byte-identical to 4.0.2**, with no embedder and with Qwen up.
   This is proven against goldens recorded from v4.0.2's own code (Proof).
4. **A model change re-embeds in the background.** This already happens
   (`loadVectors` queues, the worker drains, nightly upkeep prunes the old
   version only after full coverage). Until the first fill is done, prompts use
   today's rules (ruling 6).
5. **Search and memory_compile.** The gate never changes them: search follows
   the embedder as in 4.0.2, and compile uses no vectors. Tests compare gate on
   with gate off. Search latency with gemma up is measured.
6. **No harness or operator names, and no topic or conversation hints**, in
   code, docs, tests or commit messages. The gate adds no wording to the
   context. The PR lists the grep run over the diff. No sweep gets committed,
   because the sweep itself would have to name the words.
7. **Added latency under 100 ms at p95** on a 1,000-record synthetic signet,
   idle machine (Proof).
8. **Rollback to 4.0.2** is documented and tested (Rollback).
9. **`bin/fetch-embedder --model embeddinggemma DIR`** fetches llama.cpp b12909
   and the model, pinned:
   - repository `ggml-org/embeddinggemma-300M-GGUF`, revision
     `0f741b5a6585bd53aeb15cd1372c56f2a0f65e12`;
   - file `embeddinggemma-300M-Q8_0.gguf`, 333,590,944 bytes, sha256
     `b5ce9d77a3fc4b3b39ccb5643c36777911cc4eb46a66962eadfa3f5f60490d63`. Hugging
     Face's linked ETag for that file equals the hash. The repository isn't
     gated.

   The script refuses a mismatch and removes the file, then prints the
   `embedder` object. With no `--model` it fetches Qwen, as now.
10. **A candidate for the requester.** A darwin_arm64 binary is built from the
    PR head with `bin/build-artifacts`. It goes, with its commit and sha256,
    into a handoff folder on the build machine that the requester can fetch
    from. The merge waits for the requester's go.

## Files that change

### Embedder (`internal/embedder`)

- **Per-model settings (`models.go`, new).** A fixed table keyed by model file
  sha256 sets dimensions, per-slot context, pooling, query prefix, record prefix
  and cut ladder for each model:

  | | Qwen3 (`06507c7b…`) | gemma (`b5ce9d77…`) |
  |---|---|---|
  | Dimensions | 1024 | 768 |
  | Per-slot context | 8192 | 2048 |
  | Pooling | `last` | `mean` |
  | Query prefix | today's instruction | `task: search result \| query: ` |
  | Record prefix | none | `title: none \| text: ` |
  | Cut ladder | none | 7,000 / 4,000 / 2,500 bytes |

  `Config.Model()` picks the entry. An unknown hash, or any endpoint, gets
  Qwen's entry, which is today's behaviour. No configuration key sets these
  values.
- **Embedder configuration (`config.go`).** The globals become Qwen's entry.
  `Version()` doesn't change, so stored Qwen vectors are reused and nothing is
  re-embedded on upgrade.
- **Embedding client (`client.go`).** The client carries its model's settings.
  - `unit()` checks the model's dimension count.
  - `Query` adds the model's query prefix.
  - New `EmbedRecords` adds the record prefix and applies the ladder. A text
    whose prefixed form is over 2,040 bytes is measured with llama-server's
    `/tokenize` (`add_special: true`). Every token covers at least one byte, so
    shorter texts always fit. The first of the full text, 7,000, 4,000 or 2,500
    bytes that fits in 2,048 tokens is sent. If a chosen cut fails while the
    embedder is healthy, the next cut is tried before the item is parked.
- **Supervisor (`supervisor.go`).** `args()` take pooling, context and batch
  sizes from the entry. gemma runs with `--pooling mean --ctx-size 6144
  --parallel 3 --batch-size 2048 --ubatch-size 2048`. Qwen's argument list
  stays as it is.
- **Vector matrix (`matrix.go`).** `NewMatrix(dims)` replaces the global length.
- **Fake llama-server for tests (`fakeembed`, `embedtest`).** New mode fields:
  - `dims`;
  - `vectors`: exact input text mapped to a vector, so tests set the cosines;
  - `delay_ms`;
  - `slow_start_ms`;
  - `tokens_per_byte`, for `/tokenize`;
  - `inputs`: each received input is appended to a file, so tests can read the
    exact text sent.

### Server (`internal/server`)

- **Gate configuration (`gate.go`).** `kind: meaning`, with acceptance 1's
  refusals.
- **The meaning gate (`meaning_gate.go`, new).**
  - `meaningDecide(picks, scores, places, given, labels, longPrompt)` is a pure
    function of the rules and rulings, returning kept, added and each record's
    score and place. It's shared by the server and the replay.
  - The ranking: a full matrix scan, filtered to current records with a
    matching hash.
  - The fill latch, the fallback counters and the readiness check.
- **Per-prompt context (`context.go`).** The gate path:
  - `relevantGated` gets a flag that skips the #264 pass;
  - the vectors are nil, so `fuseKept` never runs;
  - after `session.fresh`, `meaningDecide` replaces the picks;
  - the empty-answer return moves after the meaning step on this path only.

  The gate-off and fallback paths call the existing code with the same
  arguments as 4.0.2.
- **memory_context handler (`tools.go`).** With `kind: meaning`, `contextCall`
  embeds the cut prompt within 150 ms and passes the vector, or the fallback
  reason, in place of today's fusion scores.
- **Embedding worker and vector storage (`embedding.go`).**
  - Dimensions come from the model when vectors are encoded and decoded.
  - The worker calls `EmbedRecords` for every piece under gemma. The stored
    `content_sha256` stays `EmbedText`'s hash.
  - The fill set is tracked in the worker.
  - The nightly reload swaps in a new matrix.
  - `embedderHealth` takes the gate's state and refused-record count, only
    while the gate is on.
- **Status and server setup (`creed.go`, `server.go`).** `signet_status`'s
  `prompt_gate` object. The fill set is taken from `loadVectors` at start.

### The replay command (`cmd/mandalore/eval.go`)

`mandalore eval replay --signet COPY.db --embedder FILE.json --prompt-file FILE
[--given ID,…]` opens the copy read-only. It reuses the stored gemma vectors
whose hash matches, embeds the rest with the supervised model, and prints JSON:

- today's picks;
- the ranking places;
- kept and added records with scores;
- any fallback reason.

It runs `meaningDecide`. It refuses a signet path that a running server's
configuration names, if `--config` is given, and an output inside a Git
worktree, as `eval` does.

### Scripts, tests and docs

- **`bin/fetch-embedder`.** `--model qwen3|embeddinggemma`, default `qwen3`.
  The header names both licences.
- **`bin/context-golden-4.0.2` (new).** Records the byte-identity goldens from
  v4.0.2's own code in a temporary worktree, as `bin/eval-baseline` does. Two
  files: `internal/server/testdata/context-from-4.0.2-none.golden` and
  `…-qwen.golden`.
- **`bin/rollback-check-4.0.2` (new).** Builds a signet with gemma vectors with
  this tree, then opens and uses it with v4.0.2's code (Rollback).
- **New test files:**
  - `internal/server/meaning_gate_test.go`
  - `internal/server/meaning_gate_fallback_test.go`
  - `internal/server/meaning_gate_latency_test.go` (opt-in)
  - `internal/server/context_from_402_test.go`
  - `internal/embedder/models_test.go`
  - `internal/embedder/fetch_script_test.go`
  - `cmd/mandalore/replay_test.go`
- **Existing tests.** Embedder and server tests change for the dimension
  parameter only.
- **`bin/ci`.** New plain-only tests join its plain step.
- **`docs/server.md`.**
  - Embedder: both models, how each is identified, and that Mandalore ships
    neither. embeddinggemma comes under the Gemma Terms of Use
    (https://ai.google.dev/gemma/terms) and the Gemma Prohibited Use Policy, not
    Apache-2.0.
  - The gate: kind `meaning`, its rules, the first fill, fallbacks, refusals,
    and the `embedder` health row and `prompt_gate`.
  - The replay.
  - The rollback steps.
- **`docs/retrieval.md`.** The rules, the rulings, and the issue's aggregate
  evidence.
- **`docs/repository.md`.** Entries for the two new scripts.
- **`docs/releases/unreleased.md`** (new). Notes, the WAF note (no new path),
  and the rollback keys. No `VERSION` bump.

## Order of work

Each step leaves `bin/ci` green.

1. **Goldens first.** Record both goldens from v4.0.2 with the new script, and
   add `TestContextUnchangedFrom402`. It must pass on main's code before
   anything changes.
2. **Per-model settings**, with Qwen pinned by tests before and after. Then
   the fake's new modes.
3. **The ladder and `/tokenize`.**
4. **Gate configuration and refusals.**
5. **`meaningDecide`** and its edge tests.
6. **Wiring.** The gate path in `context.go`, the ranking, the fill latch, the
   prompt embedding and deadline, and the counters. Then the server tests with
   the fake.
7. **Status and health.** The matrix swap.
8. **The replay command.**
9. **`bin/fetch-embedder`** and its test. Fetch the real model into a
   folder outside the repository and the clone.
10. **Real-model checks.** The latency run (exclusive slot) and the rollback
    check.
11. **Docs and notes.** Simplify, self-review against REVIEW.md including its
    security pass, `bin/ci` through the slot, the candidate into the handoff
    folder, then the PR.

## Risks

- **Gate-off or fallback output drifts from 4.0.2.** Both call 4.0.2's code with
  4.0.2's arguments. Goldens from v4.0.2 fail on any byte, and every fallback
  test compares with the no-embedder answer.
- **Qwen breaks.** Its table entry holds today's constants. Tests pin its
  arguments, instruction and 8,000-byte text. Its version string doesn't
  change. The existing tests and goldens run unchanged.
- **Token counts.** `/tokenize` could disagree with what an embedding request
  counts. The fallback to the next cut covers that, and the real-model check
  embeds a record over 2,048 tokens and confirms the cut used.
- **gemma's vectors differ from the replay's.** The real-model check compares
  the server's cosines with `llama-embedding` (b12909, mean pooling,
  normalised) on the same texts, to within 1e-4. The requester's
  record-by-record replay is the final check.
- **The race step.** The `internal/server` race parts run about 280–320 s of
  600 s. New tests use the fake, few servers and no sleeps. I read each part's
  time in the `bin/ci` log and tell the lead if one passes about 540 s. The
  latency test never runs in `bin/ci`.
- **Prompt text in logs.** The gate never logs. The fallback reasons are fixed
  words, and a test greps the server's log, health and status for the prompts
  it sent.
- **Security** (the change is flagged risky):
  - The download is pinned by revision and sha256 and fetched with `--proto
    =https --tlsv1.2`; a mismatched file is removed.
  - llama-server keeps its minimal environment and private socket. `/tokenize`
    goes through the same authenticated client.
  - The model never enters the repository or my clone.
  - Its licence is named.
- **Memory.** One model runs at a time. gemma Q8_0 is about half Qwen's size.
  A 1,000-record matrix at 768 dimensions is 3 MB.

## Proof

Every receipt run uses `GOFLAGS=-count=1`. Full suites run on a machine slot shared
with other test runs, and the latency run takes the machine alone. Long runs
keep their logs outside the repository.

Each planted break must make the named test fail. B numbers are the reviewer's
section 4 breaks that still apply; R numbers are its section 6 breaks. Each one
is planted alone, in its own worktree from the PR head.

### The rules, through `meaningDecide` (`meaning_gate_test.go`)

| Test | Proves | Breaks |
|---|---|---|
| `TestKeepAt036` | 0.36 kept; 0.3599 not, unless in the ten best | B2 |
| `TestKeep028OnlyInTopTen` | 0.30 at place 10 kept, at 11 not; 0.2799 at place 1 not | B1, R16 |
| `TestKeepAtMostThree` | five passing picks: the first three | B3 |
| `TestKeptInRelevanceOrderAddedByCosine` | kept in today's order, then added best first | R5, R6, B8 |
| `TestAddAt050AtMostTwo` | 0.4999 not added, 0.50 added, never three | B6, B9 |
| `TestAddSkipsGiven` | a given record at 0.9 isn't added | B7 |
| `TestAddSkipsSensitive` | `sensitive` at 0.9 not added | R10 |
| `TestAddSkipsRestricted` | `restricted` at 0.9 not added | R11 |
| `TestSensitivePickKept` | a `sensitive` pick at 0.40 is kept | R12 |
| `TestLongPromptAt46` / `…At45` | 46 words: keep needs 0.50, nothing added; 45: normal rules | B10, B11, B12 |
| `TestLongPromptCountsDistinctiveWords` | stopwords and function words don't count, duplicates do | B13 |
| `TestAtMostFive` | three kept plus two added, never six | B14 |
| `TestNoVectorPickKept` | a pick with no vector is kept within the 3 | R17 |
| `TestNoVectorNeverAdded` | an unranked record is never added | R18 |
| `TestPairOlderBringsNewer` | older passes: newer just ahead, both kept | R24, R25 |
| `TestPairCountsTwo` | a pair plus two more passing keeps 3, not 4 | R26 |
| `TestPairNewerAlone` | only the newer passes: it goes alone | R27 |
| `TestPairLastPlaceToNewer` | two kept, then a passing pair: the newer alone | R28 |
| `TestPairInFiveCap` | a kept pair plus additions stays at 5 | R29 |

### Through the server with the fake (`meaning_gate_test.go`)

| Test | Proves | Breaks |
|---|---|---|
| `TestRelativeCutBeforeDedup` | the session holds the best record; a weaker one under 0.65 of it isn't picked | R1, B4 |
| `TestDedupBeforeTakingThree` | three passing picks, one already given: the fourth fills the place | R2 |
| `TestGatePathNoFusion` | a meaning ranking opposite to relevance doesn't reorder the kept records | R4 |
| `TestGatePathSkips264` | on an either-or prompt the gate adds meaning additions only, no #264 lines | R9 |
| `TestTopTenFromFullRanking` | 60 records, built so the 50-record list and the full ranking disagree about place 9 | R14 |
| `TestGivenKeepTheirPlace` | given records at places 1–3 push a 0.30 pick to place 11, so it isn't kept | R15 |
| `TestAdditionsExclude` | one subtest each: withdrawn, conflicted, move-conflicted, content head not in effect, stale hash | R13, B16–B19 |
| `TestConflictsAndAdoptedUnchanged` | conflict and adopted lines equal the gate-off answer's | R30 |
| `TestBudgetProperty` | every budget 256–4,096 in steps, random records: output ≤ budget, ≤ 5 records | B15 |
| `TestPromptCut` | the fake's recorded input is the prefix plus exactly 2,048 bytes; a marker after byte 2,048 is absent | B20 |
| `TestRecordText` | the recorded input is `title: none \| text: ` + summary + `\n` + body, empty body included | B21 |
| `TestRecordLadder` | with `tokens_per_byte`, records sized to need each cut use 7,000, 4,000 and 2,500 | B22 |
| `TestRequestShapePerModel` | gemma's prefixes, never Qwen's instruction; Qwen's request unchanged | B23 |
| `TestSupervisorArgsPerModel` | gemma's arguments; Qwen's equal 4.0.2's | B24 |
| `TestPromptTextNeverLogged` | after gate prompts, including fallbacks, the log, health rows and `signet_status` hold none of the prompt text | R31 |

### Fallback and first fill (`meaning_gate_fallback_test.go`)

Every fallback answer is compared byte for byte with a no-embedder server's
answer on the same signet, prompt and session. Each test runs a plain prompt
and an either-or prompt, so the #264 pass must run (R8), and checks that
`fell_back_by` and the health message moved.

| Test | Case | Breaks |
|---|---|---|
| `TestFallbackAbsent` | model file missing, so refused | B25 |
| `TestFallbackStarting` | `slow_start_ms`, before the first health check | B26 |
| `TestFallbackDown` | fake stopped by its PID | B27 |
| `TestFallbackDeadline` | `delay_ms` 400 | B28 |
| `TestFallbackWhileFilling` | vectors exist for most records, one record still waiting in the fill set: the output equals no-embedder 4.0.2, with no fusion | R7, R19, B31 |
| `TestFallbackRuns264` | the either-or prompt in each case above gets 4.0.2's #264 lines | R8 |
| `TestFallbackCounted` | `signet_status` counts each reason | B29 |
| `TestFallbackHealth` | the `embedder` row names the state | B30 |
| `TestFirstFillWithARefusedRecord` | one record the fake refuses: once it is tried, the latch sets and the gate runs | R20 |
| `TestLatchSurvivesNewSaves` | after the latch, a save keeps the gate on, and the new record is keep-only until embedded | R21 |
| `TestRestartRefills` | a restart puts only refused and missing records in the fill set, and the gate runs once they are tried | — |
| `TestRefusedRecordsCounted` | one refused journal entry and one refused record: health and status show 1 | R22 |
| `TestModelChangeReembeds` | stored Qwen vectors, restart on gemma: fallback until filled, then the gate; Qwen rows pruned only after full coverage | — |
| `TestNightlyReloadKeepsTheGate` | a prompt during the index upkeep's reload sees the full matrix and the gate | — |

### Configuration

| Test | Proves | Breaks |
|---|---|---|
| `TestMeaningGateRefusals` | refused with: no embedder, Qwen, an unknown hash, a plain endpoint, an endpoint claiming gemma's version, `second_stage`; each message checked | B34, B35, R23 |
| `TestMeaningGateOffByDefault` | no `gate` key and `kind: rules`: the rules path, with no prompt embedding sent | B36 |

### Byte identity (`TestContextUnchangedFrom402`)

The test runs every prompt of the public sets through `memory_context` on a
started server and compares with the goldens recorded from v4.0.2. The public
sets are:

- `context-eval.json`: both splits, session and either-or groups;
- `either-or-probes.json`;
- the calibration sets.

Configurations and their goldens:

- gate off, no embedder: the no-embedder golden;
- gate off, fake embedder in Qwen shape: the Qwen golden;
- gate on with the embedder stopped: the no-embedder golden.

The goldens hold answers only. No score is computed, and held-out answers sit
in the file without any metric, per docs/retrieval.md's held-out rule. The
existing goldens (`unchanged-from-*`, `prime-from-base`, `nomove-golden`) run as
they are. Breaks: B37, B38, R3.

### Search and compile

| Test | Proves | Breaks |
|---|---|---|
| `TestGateLeavesSearch` | the same signet and fake vectors, gate on and off: scoped and all-scope `search` answers identical | B32 |
| `TestGateLeavesCompile` | the same for `memory_compile` | B33 |

### Replay (`cmd/mandalore/replay_test.go`)

`TestReplayMatchesTheServer` replays one prompt on a copy of a synthetic signet
with the fake. Its kept and added IDs and scores must equal what a gate-on
server answered for the same prompt and given set. It also checks that the
replay refuses an output inside a worktree. Break: R32.

### fetch-embedder (`fetch_script_test.go`)

These tests run the real script with stub `curl`, `shasum` and `tar` first on
`PATH`. Nothing is downloaded.

| Test | Proves | Breaks |
|---|---|---|
| `TestFetchRefusesWrongHash` | the bad file is removed, non-zero exit | B39 |
| `TestFetchUsesHTTPSOnly` | every curl call has `--proto =https --tlsv1.2` | B40 |
| `TestFetchPrintsTheEmbedder` | the JSON parses with gemma's path and sha; Qwen's without `--model` | B41 |
| `TestFetchRefusesARepository` | a directory inside a Git repository is refused | B42 |
| `TestFetchIsIdempotent` | a re-run with the files present calls curl zero times | — |

B43, harness and operator names: the grep over the diff that the PR lists.

### Real model, latency and rollback

- **Real-model check (opt-in).** `MANDALORE_EMBEDDER_*` point at a fetched
  gemma copy outside the repository. Twelve synthetic records and six prompts. It checks:
  - the server's cosines against `llama-embedding` on the same prefixed texts,
    to within 1e-4;
  - the cut a long record used;
  - one prompt per rule edge that real scores reach.

  The real fetch runs once into that folder, and its hashes go in the
  PR.
- **Latency (`TestMeaningGateLatency`).** It's opt-in, with
  `MANDALORE_GATE_TIMING=1` and the real model, and run as `go test
  -count=1 -run TestMeaningGateLatency -v ./internal/server` with no other
  test run on the machine. It should take
  under 10 minutes.
  - **Signet.** 1,000 deterministic synthetic records over 20 topics and 6
    scopes. Bodies run 40 bytes to 8 KiB; 30 need the ladder, and some records
    are pairs.
  - **Prompts.** 240 in all:
    - 140 short questions;
    - 40 prompts of over 45 distinctive words;
    - 30 prompts that match nothing;
    - 30 prompts of over 2,048 bytes.
  - **Method.** `memory_context` on started servers sharing the signet copy and
    one running embedder, gate on and off interleaved per prompt, a fresh
    session each time.
  - **Reported.**
    - p50 and p95 for each side, the paired p95, and the load average before
      and after;
    - how many records each prompt's recall matched;
    - `search` p95 with gemma up against no embedder, as the requester asked.
  - **Pass.** p95(on) − p95(off) < 100 ms, and the paired p95 < 100 ms.
- **Rollback.** `bin/rollback-check-4.0.2`; see Rollback.

The reviewer's probes run on the real artifact. The handoff candidate is what
the requester replays.

## Rollback

These steps go in `docs/server.md` and the release notes:

1. Stop the server.
2. Remove the `gate` key. 4.0.2 refuses `kind: meaning`.
3. Remove `embedder`, or point it back at Qwen (`bin/fetch-embedder DIR`
   without `--model`). A 4.0.2 server given the gemma file would use Qwen's
   settings, get 768-dimension vectors, refuse each, and park every item.
4. Start 4.0.2.

The database needs nothing:

- The schema doesn't change.
- gemma's `embeddings` rows carry their own model version, so 4.0.2 never reads
  them as Qwen's. A 4.0.2 server with Qwen deletes them in nightly upkeep once
  Qwen covers every item. With no embedder they stay, harmless.
- gemma's `embed_queue` rows are dropped at 4.0.2's first start.
- No health row is left behind.
- The gate's counters and latch were in memory only.

**`bin/rollback-check-4.0.2` tests this.** It builds a signet with this tree:
gate on, the fake in gemma shape, filled, with some gemma queue rows pending.
In a temporary v4.0.2 worktree, a test then opens the signet:

- (a) with no embedder: `database check`, `memory_context` and `search`;
- (b) with the fake in Qwen shape: a re-embed, after which index upkeep prunes
  gemma's rows;
- (c) with gemma's `embedder` left in: every item parked, as the docs warn.

The output goes in the PR. The reviewer's probe 6 repeats it with the real
binaries.

https://claude.ai/code/session_01JAL5uk7xonp7cuyEgXmPKG
