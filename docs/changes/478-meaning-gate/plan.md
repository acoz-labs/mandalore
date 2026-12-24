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
     the record's piece, and its stored text hash equals
     `searchindex.ContentSHA256(searchindex.EmbedText(summary, body, label))`
     for the record's current text: the stored `content_sha256` exactly, label
     line and 8,000-byte cut included, as `rankByMeaningScored` checks it. It is
     worked out in memory from the recallable revision (a record piece has no
     label). It is not a hash of the gemma text, or every long record would read
     as stale.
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
   - *Code round 2 (replaces "the #264 second pass is skipped on the gate
     path").* The #264 pass runs on the gate path as 4.0.2 runs it. Its
     records are appended after the first pass's picks as more of today's
     picks, without duplicates, and go through the same keep rule (0.36, or
     0.28 in the top ten, or 0.50 for a long prompt), at most 3 kept in all,
     first-pass picks first. They share the budget like any kept record; the
     pair, session and sensitivity rulings for picks apply unchanged, and
     their conflicts show as 4.0.2 shows them. Meaning additions are as
     before, and no record is exempt from the bars. Recall's pair data covers
     every current record in the query's scopes, matched or not, so the leads
     recall names no pair the first recall doesn't; #264's picks and meaning
     additions both read the first recall's. The requester's replay of
     the first candidate (5973e129) found 12 of 24 bare either-or questions
     answered, against 24 of 24 with no embedder; all 12 misses were
     lowercase, which only the #264 pass finds.
   - Conflict lines and adopted items are unchanged.
   - Pairs and #264 prompts never occurred in the held-out set, so tests cover
     both.
   - *Newer already given (plan, L2).* If the session already has the newer
     record, the older one goes alone, as 4.0.2 does when `session.fresh` drops
     the newer.
   - *Pairs among additions (ruling M3).* An added older record brings its
     newer one just ahead of it. Both count toward the 2 additions and the 5 in
     all. The older one isn't added when:
     - they don't both fit. Then only the older is dropped: the newer is
       judged alone by rule 2 on its own score, in its own place in the
       ranking (plan review, low);
     - the newer was already given to the session, or is labelled `sensitive`
       or `restricted`. Then neither is added.
     - the newer has no vector, because it is waiting or was refused. Then
       neither is added (the requester's ruling). This applies only to
       meaning additions: pairs among today's picks keep the rulings above,
       where a newer record without a vector comes with its older one.

     Only the pair data today's recall already returns is used, with no new
     lookup. An addition whose pair isn't known from recall counts as a single
     record. Recall computes `Packet.Newer` for every record that matched one
     of the prompt's queries by keyword (the whole prompt or a question clause),
     before its 10-record cut. So pair data is known only for an addition that
     keyword recall matched but today's rules didn't pick or the gate didn't
     keep. A record found only by meaning has no pair data, and nor does
     anything on a prompt with no distinctive word, where recall doesn't run.
     The rule applies only in those cases; most additions are single records.
8. **Session-start block in a fallback (ruling M2).** Byte identity with 4.0.2
   covers the memory lines and the conflict lines. A session's first prompt
   carries the session-start block (#368), which lists health checks that
   warn. That block may show the `embedder` row's warning, for example when
   the gemma file is missing. Tests cover a started session, where the whole
   answer is identical, and a fresh one, where it's identical apart from that
   health line.
9. **No special case for empty picks (ruling M4).** Rule 2 applies when today's
   rules pick nothing, and also to a prompt with no distinctive word, where
   recall never runs. Additions at 0.50 or above can answer either prompt.
   Tests expect this.

**The requester's comparison.** The requester compares the candidate's picks
with their replay record by record. Differences are expected only for
newer/older pairs, conflicted records and sensitive records. Any other
difference is a mismatch, so the candidate must match the replay everywhere
else.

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

1. **Today's picks.** The rules' first pass with no vectors gives
   `chooseRanked`'s records, cut and placement done; on a lowercase bare
   either-or prompt the #264 pass's records (`leadAdditions`, the code 4.0.2's
   path runs) follow them, each unit's newer record ahead of its older,
   without duplicates (code round 2). `session.fresh` then drops what the
   session has.
2. **Keep.** Walk the picks in order. A record passes when:
   - its score is ≥ 0.36, or ≥ 0.28 with a place of 1–10 in the ranking;
   - or the prompt has more than 45 distinctive words and its score is ≥ 0.50
     (the ten-best path doesn't apply then);
   - or it has no vector, which passes it under ruling 6.

   Pairs follow ruling 7. Keeping stops at 3 records.

   *Distinctive words* means the words `significant()` keeps from the prompt
   (cut at 2,048 bytes as now), each word counted once. 4.0.2 has no such
   count, so this is new code on the gate path only. `significant()` itself and
   gate-off recall are unchanged.
3. **Add.** Up to `min(2, 5 − kept)` records, best cosine first (ties by record
   ID). Candidates must:
   - be in the ranking;
   - score ≥ 0.50;
   - not be kept already, and not given to this session;
   - not be labelled `sensitive` or `restricted`.

   A long prompt (over 45 distinctive words) adds nothing. Pairs among
   additions follow ruling 7 (M3). An empty pick list, or a prompt with no
   distinctive word (recall not run, picks empty), still gets additions
   (ruling 9).
4. **Output.** The kept records, then the added ones, at most 5, all go to
   `packTop` in the call's budget (default 2,048 bytes, range 256–4,096). They
   share the room the way 4.0.2's top 3 do, each clipped to its share. If the
   shares get too small, `packTop` drops from the end, as it does today.
   Conflict lines keep their reserved room as now. The scopes list and adopted
   items are built as in 4.0.2, and adopted items join only when at least one
   record is injected. Gate off and every fallback keep 4.0.2's packing, top 3
   shared and later records only if whole. Packing only three on the gate path
   let long records fill the budget and push the additions out: in the
   requester's replay, 39 of 260 held-out prompts changed and 45 of 398
   records were lost.

   The arithmetic, as 4.0.2's code does it:
   - Conflict lines reserve at most (budget − header) / 4.
   - room = budget − header − the conflict lines' reserved room.
   - share = room / n, for n records.
   - An entry fits when its provenance (the bracketed kind, scope, record ID
     and device, which is never clipped) plus `min(len(claim), 24)` fits within
     the share. Its claim is then clipped to the share.
   - If any of the n doesn't fit, `packTop` tries n − 1, dropping from the end,
     so additions go before kept records.

   At the default 2,048 bytes, five entries get about 360–400 bytes each, even
   with a conflict line, and all fit. A record `packTop` drops is then tried
   whole after the conflict lines, as 4.0.2 does with `entries[len(top):]`, and
   appears only if it fits whole. Only lines actually written count as given to
   the session; a dropped record isn't counted.
5. **Score.** The score is the dot product of unit vectors:
   - the query: the prefix `task: search result | query: ` plus the prompt, cut
     to 2,048 bytes at a rune boundary;
   - the record: the prefix `title: none | text: ` plus the summary, `"\n"` and
     the body, with no label line. (A save's body can't be empty, so the
     newline is always followed by body text.)

   The prefixed record text (prefix, summary, newline and body) is always cut
   to 7,000 bytes first, at a rune boundary, with the prefix counted. A shorter
   text is sent whole, and nothing longer is ever sent. It is cut to 4,000
   bytes, then 2,500, only when llama-server answers that the input is too
   long for its context. If 2,500 bytes is refused as too long, the item is
   parked. Any other 4xx on an item sent alone, while health answers, parks it
   as today.

   *A failure that isn't a refusal (plan review, medium).* A timeout, a lost
   connection, or a 5xx without the too-long answer, on an item sent alone
   while health answers, holds the item: it stays queued for a later pass and
   the next try starts again at 7,000, while the rest of its batch is stored.
   After 3 such failures in a row, of any mix of these kinds, the item is
   parked and counts as refused, so
   an item that always fails can't stall the queue. A success clears the
   count. If health doesn't answer, the batch stays queued as today.
   Qwen's parking is unchanged: under Qwen an item that fails alone, while
   health answers, is parked at once, whatever the failure.

   Journal pieces under gemma get the record prefix and the same cuts, on
   their `EmbedText` text (they have no summary and body pair). Their refusals
   don't count as refused records.

### Mechanics

- **Ready.** The gate runs a prompt only when all three hold; otherwise the
  prompt falls back, and the fallback is counted under the reason in brackets:
  - the embedder is up and the prompt's embedding came back within 150 ms
    (`absent`, `starting`, `down`, `deadline`, or `error` when the query
    embedding fails another way, such as a refusal while healthy);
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
     "error", "filling"}, "refused_records": R}`. Counts run since start, per signet,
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

  `Config.Settings()` picks the entry. An unknown hash, or any endpoint, gets
  Qwen's entry, which is today's behaviour. No configuration key sets these
  values.
- **Embedder configuration (`config.go`).** The globals become Qwen's entry.
  `Version()` doesn't change, so stored Qwen vectors are reused and nothing is
  re-embedded on upgrade.
- **Embedding client (`client.go`).** The client carries its model's settings.
  - `unit()` checks the model's dimension count.
  - `Query` adds the model's query prefix.
  - The model's `ItemText` (`models.go`) adds the record prefix and cuts it to
    7,000 bytes. Only llama-server's too-long refusal sends it again at 4,000,
    then 2,500; refused at 2,500, it's parked. The client recognises that
    refusal by its error body, whatever the status: b12909 answers HTTP 500,
    type `server_error`, message `input (N tokens) is too large to process.
    increase the physical batch size (current batch size: 2048)` (checked
    against the real binary: 2,048 tokens pass, 2,058 are refused). The
    client matches the message's start, `input (N tokens) is too large to
    process`, or the type `exceed_context_size_error`. The real-model check
    asserts that wording against the real binary, so a llama.cpp bump that
    changes it fails a test; the fake answers with the same body. Other
    failures are held and retried as rule 5 says. There's no `/tokenize`
    call.
- **Supervisor (`supervisor.go`).** `args()` take pooling, context and batch
  sizes from the entry. gemma runs with `--pooling mean --ctx-size 8192
  --parallel 4 --batch-size 2048 --ubatch-size 2048`: b12909 aborts at start
  with gemma and `--parallel 3` (a `GGML_ASSERT` in pooling), while 1, 2 and 4
  slots work (the requester accepted 4 slots; their check over 12,660 pairs
  found a largest score difference of 0.0001). Qwen's argument list stays as
  it is.
- **Vector matrix (`matrix.go`).** `NewMatrix(dims)` replaces the global length.
  `BeginReload`, `Replace` and `EndReload` swap in a reloaded matrix whole.
- **Test pin (`testpin.go`, new).** `PinEmbeddingGemmaForTest` lets tests in
  other packages give a synthetic model file gemma's identity; it panics
  outside `go test` (`testing.Testing()`).
- **Fake llama-server for tests (`fakeembed`, `embedtest`).** New mode fields:
  - `dims`;
  - `vectors`: exact input text mapped to a vector, so tests set the cosines;
  - `delay_ms`;
  - `slow_start_ms`;
  - `refuse_over`: answer an input longer than this many bytes with
    llama-server's too-long error body;
  - `fail_text`, `fail_status`, `fail_times`: a request with an input
    containing the text fails, the given number of times (0: always), with
    the status, by closing the connection (-1), or by hanging (0);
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
  - `todaysPicks` runs the first pass and the #264 pass (`leadAdditions`,
    taken out of `relevantGated` so both paths share it), and returns #264's
    added conflicts for the gate path to show as 4.0.2 does (code round 2);
  - the vectors are nil, so `fuseKept` never runs;
  - after `session.fresh`, `meaningDecide` replaces the picks;
  - the empty-answer return moves after the meaning step on this path only.
  - `packTop` gets all the gate's records (at most 5) instead of the first 3,
    on this path only.

  The gate-off and fallback paths call the existing code with the same
  arguments as 4.0.2.
- **memory_context handler (`tools.go`).** With `kind: meaning`, `contextCall`
  embeds the cut prompt within 150 ms and passes the vector, or the fallback
  reason, in place of today's fusion scores.
- **Embedding worker and vector storage (`embedding.go`).**
  - Dimensions come from the model when vectors are encoded and decoded.
  - The worker sends every piece under gemma through `ItemText`. The stored
    `content_sha256` stays `EmbedText`'s hash.
  - The fill set is tracked in the worker.
  - The nightly reload swaps in a new matrix.
  - `embedderHealth` takes the gate's state and refused-record count, only
    while the gate is on.
- **Status and server setup (`creed.go`, `server.go`).** `signet_status`'s
  `prompt_gate` object. The fill set is taken from `loadVectors` at start.

### The replay command (`cmd/mandalore/replay.go`, `internal/server/meaning_replay.go`)

`mandalore eval replay --signet COPY.db --embedder FILE.json --prompt-file FILE
[--given ID,…]` opens the copy read-only. It reuses the stored gemma vectors
whose hash matches, embeds the rest with the supervised model, and prints JSON:

- today's picks;
- the ranking places;
- kept and added records with scores;
- any fallback reason.

It runs `meaningDecide`, with prompt and scores computed by the same code as
the server. It never reads the given signet in place: it opens it read-only
(`mode=ro`), so a leftover `-wal` never changes the given file (with no
`-wal` beside it, also `immutable=1`, so SQLite creates no `-wal` or `-shm`
there), copies it with
SQLite's `VACUUM INTO` into a private 0700 temporary directory, works only on
that copy, and removes it at the end (plan review, low). The replay test
includes a signet with a leftover WAL and checks the given files' bytes are
unchanged. Its supervised llama-server's socket is
in that directory too, under a short path. It writes to stdout only, and
refuses an `--out` inside a Git worktree, as `eval` does.

### Scripts, tests and docs

- **`bin/fetch-embedder`.** `--model qwen3|embeddinggemma`, default `qwen3`.
  The header names both licences.
- **`bin/context-golden-4.0.2` (new).** Records the byte-identity goldens from
  v4.0.2's own code in a temporary worktree, as `bin/eval-baseline` does. Four
  files in `internal/server/testdata/`: `context-from-4.0.2-none.golden` and
  `…-ranked.golden` (in-process), and `…-server-none.golden` and
  `…-server-qwen.golden` (a started server, no embedder and the fake as
  Qwen3) (Byte identity, below).
- **`bin/context-golden-gate` (new, code round 2).** Records
  `internal/server/testdata/context-gate-from-5973e129.golden`, the gate's
  answers on every public prompt the #264 pass doesn't reach, from
  5973e129's own code in a temporary worktree, with the driver
  `internal/server/context_gate_golden_test.go` copied in.
- **`bin/rollback-check-4.0.2` (new).** Builds a signet with gemma vectors with
  this tree, then opens and uses it with v4.0.2's code (Rollback).
- **New test files (as built):**
  - `internal/server/meaning_gate_test.go` (the decision, in-process)
  - `internal/server/meaning_gate_server_test.go` (through the server)
  - `internal/server/meaning_gate_path_test.go` (the gate path and packing)
  - `internal/server/meaning_gate_life_test.go` (fill, restart, model change,
    reload, logs, search and compile)
  - `internal/server/meaning_gate_lines_test.go` (conflict and adopted lines)
  - `internal/server/meaning_gate_latency_test.go` (opt-in)
  - `internal/server/context_golden_test.go` (the driver
    `bin/context-golden-4.0.2` also runs at v4.0.2) and
    `internal/server/context_from_402_test.go`
  - `internal/server/rollback_fixture_test.go` and
    `internal/server/testdata/rollback-4.0.2/rollback_402_test.go` (for
    `bin/rollback-check-4.0.2`)
  - `internal/embedder/models_test.go`
  - `internal/embedder/fetch_script_test.go`
  - `internal/embedder/realmodel_gemma_test.go` (opt-in)
  - `cmd/mandalore/replay_test.go`
- **Existing tests.** Embedder and server tests change for the dimension
  parameter only.
- **`bin/ci`.** `TestContextUnchangedFrom402` and `TestGateUnchangedFrom5973`
  join its plain step, and
  `TestContextServerUnchangedFrom402` runs in a plain step of its own.
- **`docs/server.md`.**
  - Embedder: both models, how each is identified, and that Mandalore ships
    neither. embeddinggemma comes under the Gemma Terms of Use and the Gemma
    Prohibited Use Policy, not Apache-2.0. The page names them without a
    link: `bin/ci`'s deployment-docs check allows no other host there.
  - The gate: kind `meaning`, its rules, the first fill, fallbacks, refusals,
    and the `embedder` health row and `prompt_gate`.
  - The replay.
  - The rollback steps.
- **`docs/retrieval.md`.** The rules, the rulings, and the issue's aggregate
  evidence.
- **`docs/repository.md`.** Entries for the two new scripts and the latency
  test.
- **`docs/development.md`.** The gemma fetch, its real-model check and the
  replay.
- **`docs/releases/unreleased.md`** (new). Notes, the WAF note (no new path),
  and the rollback keys. No `VERSION` bump.

## Order of work

Each step leaves `bin/ci` green.

1. **Goldens first.** Record both goldens from v4.0.2 with the new script, and
   add `TestContextUnchangedFrom402`. It must pass on main's code before
   anything changes.
2. **Per-model settings**, with Qwen pinned by tests before and after. Then
   the fake's new modes.
3. **The record cuts.**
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
- **A failure read as "too long".** A shorter cut would leave nothing visible:
  the search entry and stored text hash look the same. So only llama-server's
  too-long answer shortens the cut. Timeouts, lost connections and other 5xx
  hold the item, and tests pin that (an item that always fails is parked
  after 3; one that fails twice is embedded whole). The real-model check
  asserts b12909's too-long wording and embeds records needing each cut.
- **gemma's vectors differ from the replay's.** The real-model check compares
  the server's cosines with llama-server's own `/v1/embeddings` answer (b12909,
  mean pooling, normalised) on hand-built prefixed texts, to within 2e-4. The
  macOS b12909 release ships no `llama-embedding`. The requester's
  record-by-record replay is the final check; there a threshold flip counts as
  a mismatch only when the score is more than 0.0002 from the bar.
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
  - llama-server keeps its minimal environment and private socket.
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
| `TestMeaningDecide` "kept at 0.36 at any place"; `TestMeaningBarsAreInclusive` | 0.36 kept; 0.3599 not, unless in the ten best | B2 |
| `TestMeaningDecide` "0.28 kept only in places 1-10", "place 10 is in, ties broken by record ID", "below 0.28 dropped even at place 1" | 0.30 at place 10 kept, at 11 not; 0.2799 at place 1 not | B1, R16 |
| `TestMeaningDecide` "at most 3 kept" | five passing picks: the first three | B3 |
| `TestMeaningDecide` "added at 0.50, best first, at most 2"; `TestGatePathNoFusion` | kept in today's order, then added best first | R5, R6, B8 |
| `TestMeaningDecide` "added at 0.50, best first, at most 2"; `TestMeaningBarsAreInclusive` | 0.4999 not added, 0.50 added, never three | B6, B9 |
| `TestMeaningDecide` "never added: kept, given, sensitive or restricted; picks keep them" | a given record at 0.9 isn't added | B7 |
| `TestMeaningDecide` "never added: …" (above) | `sensitive` at 0.9 not added | R10 |
| `TestMeaningDecide` "never added: …" (above) | `restricted` at 0.9 not added | R11 |
| `TestMeaningDecide` "never added: …" (above); `TestMeaningGateServes` | a `sensitive` pick at 0.40 is kept | R12 |
| `TestMeaningDecide` "a long prompt keeps at 0.50 only and adds nothing"; `TestLongPromptEdge` | 46 words: keep needs 0.50, nothing added; 45: normal rules | B10, B11, B12 |
| `TestDistinctWords`; `TestLongPromptEdge` | new, gate path only: stopwords and function words don't count, and a repeated word counts once; 46 words of which 45 are distinct stay on the normal rules | B13, M6 |
| `TestMeaningDecide` "3 kept and 2 added: 5 in all"; `TestGatePacksFive` | three kept plus two added, never six | B14 |
| `TestMeaningDecide` "no vector: kept if picked, never added", "a stale vector counts as none" | a pick with no vector is kept within the 3, on a short prompt and on a long one | R17, L4 |
| `TestMeaningDecide` "no vector: …" (above); `TestLatchSurvivesNewSaves` | an unranked record is never added | R18 |
| `TestMeaningDecide` "pair: the older passes and brings the newer ahead", "pair: the newer already given, the older alone" | older passes: newer just ahead, both kept; with the newer already given, the older goes alone | R24, R25, L2 |
| `TestMeaningDecide` "added pair: the newer just ahead, both counted" | an added older record with recall's pair data brings its newer just ahead, both counting toward 2 and 5 | M3 |
| `TestMeaningDecide` "added pair that doesn't fit: …", "… the newer below 0.50: neither", "added pair, the newer given: neither", "added pair, the newer restricted: neither"; `TestAddedPairNeedsTheNewersVector`; `TestAddedPairWithoutTheNewersVector` | the older isn't added when the pair doesn't fit, the newer was given, or the newer is `sensitive` or `restricted` | M3 |
| `TestMeaningDecide` "added at 0.50, best first, at most 2" (no pair data) | an older record found only by meaning is added alone; no pair lookup runs | M3 |
| `TestMeaningDecide` "nothing picked: additions still answer" | today's rules pick nothing: additions at ≥ 0.50 still appear | M4 |
| `TestAdditionsWithNoDistinctiveWord` | "ok, thanks, go ahead": recall doesn't run, the prompt is scored, and a 0.50 record is added | M4 |
| `TestMeaningDecide` "pair: counts two of the three kept places" | a pair plus two more passing keeps 3, not 4 | R26 |
| `TestMeaningDecide` "pair: only the newer passes, alone" | only the newer passes: it goes alone | R27 |
| `TestMeaningDecide` "pair: one place left goes to the newer, alone" | two kept, then a passing pair: the newer alone | R28 |
| `TestMeaningDecide` "pair: a kept pair and two additions make five" | a kept pair plus additions stays at 5 | R29 |

### Through the server with the fake (`meaning_gate_server_test.go`, `meaning_gate_path_test.go`)

| Test | Proves | Breaks |
|---|---|---|
| `TestRelativeCutBeforeDedup` | the session holds the best record; a weaker one under 0.65 of it isn't picked | R1, B4 |
| `TestDedupBeforeTakingThree` | three passing picks, one already given: the fourth fills the place | R2 |
| `TestGatePathNoFusion` | a meaning ranking opposite to relevance doesn't reorder the kept records | R4 |
| `TestGatePathRuns264` (code round 2) | lowercase and capitalised "kopia or borg?" give the record at 0.40 and at 0.30 first by meaning, and drop it at 0.20, where 4.0.2 gives it | no #264 pass on the gate path; #264 records exempt from the bars |
| `TestGatePath264AfterTheFirstPass` (code round 2) | the first pass's record, then the first two of the #264 pass's three, are kept; the third isn't | #264 records ahead of the first pass's |
| `TestGateUnchangedFrom5973` (code round 2) | every public prompt the #264 pass doesn't reach (2,398 answers) gets the gate's answer byte for byte as 5973e129 gave it, with a fixed stand-in for the scores (`bin/context-golden-gate`) | the new picks list without the session's drop |
| `TestGatePath264Conflicts` (code round 2) | a conflict only #264's pass finds gets 4.0.2's conflict lines, as the answer's only lines and after a kept first-pass record | #264's conflicts dropped on the gate path |
| `TestGatePath264PairAndSession` (code round 2) | an older decision only #264's pass finds, passing, brings its failing newer one just ahead; in a session given both, the lowercase prompt gives neither again | #264's picks without pair data; the session's drop on first-pass picks only |
| `TestGatePath264KeepsSensitivePicks` (code round 3) | a `sensitive`, then a `restricted`, record only #264's pass finds, at 0.40, is kept | sensitive or restricted #264 picks dropped |
| `TestGatePath264LongPromptBar` (code round 3) | a 47-option bare either-or prompt drops #264's pick at 0.40 and keeps it at 0.55 | the long prompt's 0.50 bar skipped for #264's picks |
| `TestReplayShows264Picks` (code round 2) | the replay lists the #264 records among the picks, marked `either_or`, after the first pass's, and keeps what the server gives | the replay not marking them; the replay's picks without the #264 pass |
| `TestReplayLeavesTheSignetAlone` (its embedder forms, code rounds 2 and 3) | the embedder file wrapped in `"embedder"`, as `bin/fetch-embedder` prints it, runs; another key, more beside it, or the key twice is refused | no unwrapping; unwrapping any single key; a wrapper read as a map, keeping the last copy |
| `TestMeaningRankingIsFull` (in-process) | 60 records, built so the 50-record list and the full ranking disagree about place 9; a ranked record of 7,500 bytes counts as having a vector | R14 |
| `TestGivenKeepTheirPlace` | given records at places 1–3 push a 0.30 pick to place 11, so it isn't kept | R15 |
| `TestAdditionsExclude` (withdrawn; a second signet); `TestAdditionsExcludeConflicts` (content and move conflicts); `TestMeaningDecide` "a stale vector counts as none". A content head not yet in effect is left out by `RecallableRecordsAll`, unchanged from 4.0.2, with no gate test of its own | one subtest each: withdrawn, conflicted, move-conflicted, content head not in effect, stale hash, and a record of a second signet on the same server, which never reaches this signet's ranking | R13, B16–B19, L3 |
| `TestConflictsAndAdoptedUnchanged` (conflict lines at every budget 256–4,096 in steps of 128, within the budget; adopted lines) | conflict and adopted lines equal the gate-off answer's | R30 |
| `TestBudgetProperty` | every budget 256–4,096 in steps, random records: output ≤ budget, ≤ 5 records | B15 |
| `TestGatePromptCut` | the fake's recorded input is the prefix plus exactly 2,048 bytes; a marker after byte 2,048 is absent | B20 |
| `TestGemmaRecordTextAndCuts` | the recorded input is `title: none \| text: ` + summary + `\n` + body (a save's body can't be empty, 1–8,192 bytes, so no empty-body case is reachable) | B21 |
| `TestGemmaRecordTextAndCuts`; `TestRealModelGemma` (opt-in, real model) | a 9,000-byte record is sent as exactly 7,000 bytes, prefix counted; a record of 6,990 bytes before the prefix is cut to 7,000; a 6,000-byte record is sent whole; with `refuse_over` the cuts go 7,000, 4,000, 2,500, then parked | B22, M7 |
| `TestRetriedFailuresPark` (held items are retried at the same length; a plain 500 is sent at 7,000 bytes every time) | with `fail_once` (timeout, then 503), the item stays queued and its stored vector is the 7,000-byte one | M7 |
| `TestGatePacksFive` | five long records (3 kept, 2 added) at 2,048 bytes all appear, each clipped to its share | M5 |
| `TestGatePackingDropsFromTheEnd` (no conflict line in the fixture) | with a conflict line at 512 bytes, the additions drop before the kept records are clipped further; a dropped record that fits whole appears after the conflict lines | M5 |
| `TestGatePackingDropsFromTheEnd` | a record packing left out is offered again on the session's next prompt | M5 |
| `TestMeaningGateFallbacks` (byte-identical to 4.0.2) | the same records on gate off and on a fallback pack 4.0.2's way, top 3 shared | — |
| `TestRequestShapePerModel` | gemma's prefixes, never Qwen's instruction; Qwen's request unchanged | B23 |
| `TestSupervisorArgsPerModel` | gemma's arguments; Qwen's equal 4.0.2's | B24 |
| `TestPromptTextNeverLogged` | after gate prompts, including fallbacks, the log, health rows and `signet_status` hold none of the prompt text | R31 |

### Fallback and first fill (`meaning_gate_server_test.go`, `meaning_gate_life_test.go`)

As built, every fallback answer is compared byte for byte with 4.0.2's
no-embedder answer on the same signet and prompt, worked out by the same
server's `memoryContext` with no embedder. Each case asks four prompts and
checks the reason's count: a plain one, a capitalised either-or question in a
sentence (which doesn't reach the #264 pass), the lowercase bare "kopia or
borg?", where the first pass finds a drill log and only the #264 pass the three
Kopia records, and a compost bed prompt whose 4.0.2 answer gives four records.
The last two tell 4.0.2's answer from the gate's choice made with no vectors,
which would cap them at 3 (the round 2 review's medium); setup checks assert
both conditions. The started-server goldens (`TestContextServerUnchangedFrom402`) pin
the no-embedder server path itself against v4.0.2, sessions included.

| Test | Case | Breaks |
|---|---|---|
| `TestMeaningGateFallbacks/absent` | model file missing, so refused; in a started session the whole answer is identical, and in a fresh session only the start block's health line differs | B25, M2 |
| `TestMeaningGateFallbacks/starting` | `slow_start_ms`, before the first health check | B26 |
| `TestMeaningGateFallbacks/down` | fake stopped by its PID | B27 |
| `TestMeaningGateFallbacks/deadline` | `delay_ms` 400 | B28 |
| `TestMeaningGateFallbacks/filling`; `TestFallbackWhileFillingDoesNotFuse` | vectors exist for most records, one record still waiting in the fill set: the output equals no-embedder 4.0.2, with no fusion | R7, R19, B31 |
| `TestMeaningGateFallbacks` ("kopia or borg?" and the compost bed prompt, compared byte for byte) | in each case above, the #264 pass's records and a fourth record come as 4.0.2 gives them; each prompt alone fails when every fallback goes through the gate's choice with no vectors (`in.meaning` set without a query) | R8 |
| `TestMeaningGateFallbacks` (each reason counted) | `signet_status` counts each reason | B29 |
| `TestMeaningGateFallbacks/absent` | the `embedder` row names the state | B30 |
| `TestFirstFillWithARefusedRecord` | one record the fake refuses: once it is tried, the latch sets and the gate runs | R20 |
| `TestLatchSurvivesNewSaves` | after the latch, a save keeps the gate on, and the new record is keep-only until embedded | R21 |
| `TestRestartRefills` | a restart puts only refused and missing records in the fill set, and the gate runs once they are tried | — |
| `TestRefusedRecordsCountsRecords`; `TestFirstFillWithARefusedRecord` | one refused journal entry and one refused record: health and status show 1 | R22 |
| `TestModelChangeReembeds` | stored Qwen vectors, restart on gemma: fallback until filled, then the gate; Qwen rows pruned only after full coverage | — |
| `TestNightlyReloadKeepsTheGate`; `TestMatrixReplaceKeepsChangesMadeMeanwhile` | a prompt during the index upkeep's reload sees the full matrix and the gate | — |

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

As built, the test calls the answer function directly, in-process, through a
driver file (`context_golden_test.go`) that compiles unchanged at v4.0.2 and
at the head. `bin/context-golden-4.0.2` copies it into a v4.0.2 worktree,
checks the test data there is identical and that no v4.0.2 file changed, and
records. Each line is a prompt's ID and the SHA-256 of its answer, with minted
IDs normalised. The run covers every public prompt, the session prompts in
one session, and the either-or probes (each probe record saved in its own
millisecond, so their order is fixed). Configurations and their goldens:

- no embedder: `context-from-4.0.2-none.golden`;
- with a meaning ranking: `context-from-4.0.2-ranked.golden`. The ranking is
  a pure function in the driver (recallable records ordered by a hash of the
  prompt, summary and body), passed to 4.0.2's ranked path, which is what an
  embedder feeds it. That proves the fusion path with vectors is unchanged
  without depending on any fake's vectors, so `TestFakeQwenVectorsUnchanged`
  isn't needed;
- gate on with the embedder stopped: compared with the no-embedder answer on
  the same signet (`TestMeaningGateFallbacks`), the path the no-embedder
  golden pins.

The goldens hold answers only. No score is computed, and held-out answers sit
in the file without any metric, per docs/retrieval.md's held-out rule. The
existing goldens (`unchanged-from-*`, `prime-from-base`, `nomove-golden`) run as
they are. Breaks: B37, B38, R3.

### Search and compile

| Test | Proves | Breaks |
|---|---|---|
| `TestGateLeavesSearchAndCompile` | the same signet and fake vectors, gate on and off: scoped and all-scope `search` answers identical | B32 |
| `TestGateLeavesSearchAndCompile` | the same for `memory_compile` | B33 |

### Replay (`cmd/mandalore/replay_test.go`)

`TestReplayMatchesTheServer` replays one prompt on a copy of a synthetic signet
with the fake. Its kept and added IDs and scores must equal what a gate-on
server answered for the same prompt and given set. It also checks that the
replay works on its own copy (the given file's bytes and modification time are
unchanged, and no `-wal` or `-shm` file appears beside it), leaves no
temporary directory behind, and refuses an output inside a worktree. Breaks:
R32, L7.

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
  - the server's cosines against llama-server's `/v1/embeddings` called
    directly with hand-built prefixed texts, to within 2e-4;
  - b12909's too-long error body: the message starts `input (N tokens) is too
    large to process`, the form the client recognises, so a llama.cpp bump
    that changes it fails; and the cut each of three long records used;
  - one prompt per rule edge that real scores reach.

  The real fetch runs once into that folder, and its hashes go in the
  PR.
- **Latency (`TestMeaningGateLatency`).** It's opt-in, with
  `MANDALORE_GATE_TIMING=1` and the real model, and run as `go test
  -count=1 -run TestMeaningGateLatency -v ./internal/server` with no other
  test run on the machine. It should take
  under 10 minutes.
  - **Signet.** 1,000 deterministic synthetic records over 20 topics and 6
    scopes. Bodies run 40 bytes to 8 KiB; 30 are over 7,000 bytes, and some records
    are pairs.
  - **Prompts.** 240 in all:
    - 140 short questions;
    - 40 prompts of over 45 distinctive words;
    - 30 prompts that match nothing;
    - 30 prompts of over 2,048 bytes.
  - **Method.** `memory_context` on three started servers over copies of one
    signet, interleaved per prompt, a fresh session each time:
    - gate on, gemma up;
    - gate off, no embedder: the baseline the pass condition uses;
    - gate off, gemma up, reported as a second baseline. It already embeds
      every prompt for fusion, so it hides the gate's largest cost.
  - **Reported.**
    - p50 and p95 for each of the three, the paired p95 of gate on against
      each baseline, and the load average before and after;
    - how many records each prompt's recall matched;
    - `search` p95 with gemma up against no embedder, as the requester asked.
  - **Pass.** Against gate off with no embedder: p95(on) − p95(off) < 100 ms,
    and the paired p95 < 100 ms. Planted break: measuring against the gemma-up
    baseline alone leaves the report without the no-embedder figures.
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
