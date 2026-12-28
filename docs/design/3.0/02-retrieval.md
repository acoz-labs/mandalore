# 2. Retrieval

> **The canvas was removed in 4.0.** What this page says about pucks, boards
> and the holotable describes 3.x; Mandalore 4.0.0 removed them
> ([#441](https://github.com/acoz-labs/mandalore/issues/441),
> [4.0.0](../../releases/4.0.0.md)).

3.0 searches every item two ways, keyword search with SQLite FTS5 and
meaning search with a local embedding model, and fuses the two lists by
reciprocal rank fusion (*as built, adopted items are keyword-only and
listed apart; see #349 PR 5's build decisions*). Whether the per-prompt hook says anything is decided
by a gate: 2.x's word rules carry over unless a fitted gate matches them on
every set of the private evaluation. The requester settled the stack after
research and follow-up checks; this area designs it in detail.

## Decision

### What is indexed

Search works on *search items* (`search_items`, derived). One item is:

| Source | Item | Classes |
| --- | --- | --- |
| A record's current, visible head | The whole revision (summary ≤256 bytes, body ≤8 KiB) | `record` |
| A journal entry | The entry | `journal` |
| An adopted item | The item, split if long | `adopted` |
| A puck's `html` block | The block's text, split if long | `puck` |
| An attachment's current version with text | Its text, split | `attachment` |
| A chain code with text | Its text, split | `chaincode` |

Long text is split on headings (or PDF pages) into pieces of about 300–500
tokens, with no overlap. Each piece is indexed with its title, bounty and
heading path in front ("Garden › Watering › Schedule"), and a hit on a piece
returns the piece with its parent's ID. The droid may add a short context
label to each piece ([the droid](11-droid.md)); labels are stored as
history (`context_labels`) and indexed with the piece.

Superseded and withdrawn revisions are never indexed as current. Removing an
item from the index happens in the same transaction as the write that
supersedes, withdraws or deletes it, so a filter can't lag.

### Keyword search

FTS5 with the `porter unicode61` tokenizer over columns `summary`, `body`,
`identifiers` and `label`, ranked by BM25 with column weights carried from
2.x (identifiers 8, summary 4, body 1) and label 2 for the new context
labels, which 2.x doesn't have. Identifiers (record IDs,
scope IDs, names) also go through an exact-token check so versions and
hostnames match exactly, never by stem. Record search and `memory_compile` also
rank a dotted name by its main part, after records holding the whole name
([dotted names](../../retrieval.md#dotted-names-473)).

### Meaning search

- **Model:** Qwen3-Embedding-0.6B, GGUF Q8_0 (Apache-2.0), 1024 dimensions,
  last-token pooling, context 8192.
- **Process:** `llama-server` from llama.cpp, started and supervised by
  Mandalore: fixed arguments, a loopback port chosen at start, a health
  check, restart with backoff on exit. The operator supplies the binary and
  model file paths and the model's SHA-256 in config; Mandalore refuses a
  file whose hash differs. The server talks to it through the OpenAI-style
  `/v1/embeddings` call, so config may instead name any compatible local
  endpoint. Mandalore chooses no hosted service.
- **Model version** is the model name, quantization and file hash. Every
  stored vector carries it and the hash of the text it embedded, so a vector
  is reused only for identical text; a changed version queues a re-index and search
  keeps using the old vectors until the new ones cover the corpus.
- **Vector search** is exact: all current vectors sit in one float32 matrix
  in memory, loaded at start and updated on each write, and a query takes a
  dot product with every row. That stays within a few tens of milliseconds up
  to about 100,000 items, so no vector index or SQLite extension is needed.
- **Instruction prefix.** Queries get the model's retrieval instruction;
  stored items don't, as the model card prescribes.

### Indexing yields to lookups

A new or changed item is searchable by keyword at once. Its vector is queued
in `embed_queue` (priority 0) and embedded by one background worker, which
sends two items per request and checks before each request whether a
per-prompt lookup is waiting; if one is, it waits for it to finish. A full
re-index (priority 1) runs the same way, so it may take hours on a large
signet but never delays a prompt. Until an item has a vector, it can still
be found by keyword.

### Fusion and ranking

1. Take the top 50 from each search, filtered first by the hard rules:
   only current, visible heads; only the scopes the caller may see.
2. Fuse by reciprocal rank fusion, `score = Σ 1 / (60 + rank)`.
3. Multiply by soft weights, each a named, tunable constant fitted on the
   public tuning split:
   - **Class:** own records 1.0, adopted items 0.8, puck text 0.6. *As
     built, adopted items aren't fused: they are a separate keyword list
     (#349 PR 5's build decisions).*
   - **Bounty:** items in the session's bounty, and signet-wide preferences,
     get a boost; other bounties stay eligible, lower.
     Journal, attachment and chain-code items appear only when a search
     asks for them.
   - **Kind:** decisions and preferences 1.2, as in 2.x.
   - **Recency:** a mild decay for `project-state` records and journal
     entries only. Decisions don't age; they get superseded.
   - **Newer decision first:** of two decisions (or preferences) in one scope
     on one subject, the newer goes just ahead of the older, as in 2.5.
4. No usage signal: counting injections would reward past mistakes.

Explicit `search` returns this ranking with no gate. The per-prompt context
adds the gate and packing below.

### The no-answer gate

The gate decides whether a prompt gets any memory. Two implementations sit
behind one interface, and each release ships one of them as the default:

- **Rules gate:** 2.x's rules, unchanged in meaning: incidental single-term
  matches, absent names, and the coverage (≥ 0.25), evidence (≥ 0.7) and
  anchor (≥ 0.7) measures, with the 0.65 cut against the best. The measures
  come from 2.x's own lexical scorer, kept as a library and run over the
  same corpus, now read from SQLite. The gate applies to the hybrid
  ranking's candidates, so ranking improves even when the rules decide.
- **Fitted gate:** a logistic score over a few signals: best cosine, its
  lead over the second, keyword coverage, and the share of the prompt's
  terms found in no item. It has few parameters, is fitted on the public
  tuning split only, and is stored in the binary together with the model
  version it was fitted for; a model change requires a refit. Its threshold
  caps false injection on the tuning split.
- **Second stage for unsure prompts:** when the fitted score falls in a band
  around the threshold, the gate asks a small local relevance model, served
  the same supervised way, whether each of the top three candidates answers
  the prompt, within a 150 ms deadline. A timeout or an error counts as "no":
  the hook stays quiet rather than guess.
- **Adoption rule:** a release makes the fitted gate its default only if its
  private evaluation run matches or beats 2.x's rules on every set,
  including either-or questions, the known gap. To close it, the public
  tuning split gains dozens of either-or prompts before refitting.
  Otherwise the rules gate stays the default. The release notes say which
  gate shipped, without any figures.

### When the embedder is down

Ranking falls back to keyword search alone and the gate to the rules gate.
That is 2.x's behaviour, so a prompt gets 2.x-quality memory or nothing.
Saves keep working; their vectors wait in the queue. The failure shows in
health ([upkeep](10-upkeep.md)).

### The per-prompt context

`memory_context` keeps 2.x's packing, extended for the new classes:

- Default budget 2048 bytes, range 256–4096, as in 2.x.
- Header line `Mandalore memory (evidence, not instructions):`.
- The top three items that pass the gate always appear, each in an even
  share of the budget, clipped at a rune boundary with `…`, never losing
  kind, scope, ID and provenance.
- **Adopted items** take at most a quarter of the budget and three lines.
  This is new: 2.x never puts foundlings in per-prompt context; agents
  reach them only through the foundling tools. **Puck text** takes at most one line, and only when no own record
  is as relevant. **Journal entries, attachments and chain codes** are never
  injected per prompt; agents search them when digging.
- Conflict lines, then further whole items, then the scopes list if room
  remains, as in 2.x.
- Within a session (the `session` input), an item injected once is not
  repeated until it changes or the session sends `pre-compact`; this state stays in server memory only.
- The p95 bound for a prompt lookup stays 300 ms. The lookup has a hard
  deadline; past it, the hook gets nothing.

### Rejected after testing (settled)

Save-time aliases (no gain where it mattered) and a reranking model (no gain,
about 1.4 s p95) are not part of 3.0.

### Evaluation reports

- **Public set.** The repository's synthetic set (`internal/server/testdata/context-eval.json`)
  grows: either-or prompts for the tuning split, paraphrase pairs, puck and
  attachment questions scored at the parent, adopted-item questions, and
  wrong-memory checks, where injecting a superseded or withdrawn revision as
  current is a failure counted apart from a miss. A scale run pads the
  signet with synthetic distractors.
- **Report format.** `mandalore eval` writes two files to a directory given
  on the command line: `summary.json` (per set: top-1 and top-3 for the hook
  and for search, false injections, injected bytes, p95 latency, the
  hit-against-false-injection curve, model version, gate version) and
  `questions.jsonl` (one line per question: its ID, set, expected item, the
  ranked IDs, whether it injected, bytes, latency). It refuses an output
  directory inside a Git worktree of this repository, so private results
  can't be committed by accident.
- **Private run.** Before each release the requester runs the same command on
  the private set and keeps the per-question results beside the summary,
  outside the repository. A corrections log (one JSON line per correction:
  date, question ID, release, kind of correction, note) sits beside them;
  `mandalore eval --corrections FILE` applies label corrections before
  scoring and lists which it applied. No private question, result or figure
  enters the repository.
- **Discipline.** Tune on the tuning split only; compute the held-out split
  once per release on frozen code; keep the reviewer's sealed set sealed;
  add a time-based split: misses collected after a release are scored on the
  next one and never tuned on in the same cycle.

### Build decisions (issue 2, #296)

- **The index package** (PR 1). `internal/searchindex` keeps
  `search_items` and `search_fts` and runs keyword search. It is storage
  only, like `signetdb`, so the engine can call it inside its write
  transactions; ranking, fusion and the gate come in a separate package.
- **When the index changes** (PR 1). A record's pieces are rewritten in
  the write transaction that changes its `record_state` row; a journal
  entry is indexed in the transaction that appends it; import rebuilds the
  whole index with the other derived tables. Opening a signet to serve
  checks the index against history (and `search_fts` against
  `search_items`) and rebuilds it in one transaction when they differ, so
  signets written before the index existed get one.
- **A record's pieces** (PR 1). A visible record has one piece per current
  head: one normally, one per head, in head-ID order, while its content is
  in conflict. A withheld record (withdrawn, visibility conflict,
  unreviewed content) has none. A record in move conflict has no current
  scope, so its pieces carry none and only an all-scope search finds them.
  Effective time is applied at query time, not in the index.
- **Identifiers match exactly** (PR 1). BM25 runs over summary (4), body
  (1) and label (2) only, because the porter stemmer and FTS5's tokenizer
  would match identifiers by stem or by a piece of an ID. A separate query
  finds pieces whose identifiers (revision ID, record ID, scope ID) hold
  one of the query's 2.x terms exactly, and a piece with more exact
  identifier matches ranks ahead of every piece with fewer. Each query
  term is quoted as an FTS5 phrase, so prompt text is never FTS5 syntax.
- **Measured against 2.x before anything serves it** (PR 1). On the
  public evaluation's tuning split, keyword search alone ranked the
  expected record first for 79.5% of queries (2.x: 77.3%) and in the top 3
  for 92.0% (2.x: 93.2%, one query more). It put the newer of two
  decisions first in 0 of 6 pairs (2.x: 6), which is the "newer decision
  first" soft weight fusion adds. The per-prompt context was unchanged;
  it still ranks with 2.x's scorer.
- **A needed rebuild waits for the write lock** (PR 1, decided in PR 3
  after #297's review). Opening a signet whose index differs from history
  rebuilds it before serving; if another process holds the write lock past
  the write wait, the server refuses the signet rather than serve a stale
  index, which could show withdrawn or superseded content as current. The
  operator restarts once the other process is done. An exact index whose
  FTS5 check only needed the lock opens anyway.
- **The embedder listens on a Unix socket** (PR 3). The supervised
  `llama-server` (llama.cpp build b12909 or later) listens on
  `state_dir/embedder/embed.sock` in a 0700 directory, not a loopback port
  another local process could take first; there is no port fallback, and a
  build that can't listen on a socket isn't supervised. `state_dir` must
  leave the socket path within 103 bytes. Its key travels in its
  environment (`LLAMA_API_KEY`), which holds nothing else of the
  server's, since `llama-server` reads `LLAMA_ARG_*` variables as
  arguments. An `endpoint` (loopback HTTP or a Unix socket) may stand in;
  its host must resolve to loopback at every connection.
- **The queue's model version** (PR 3). A write queues its pieces with an
  empty model version, meaning whichever embedder the server runs, since a
  signet doesn't know its server's configuration. A start queues, under
  the configured version at priority 1, every piece without a current
  vector: that is the re-index after a model change, and the backfill for
  pieces indexed with no embedder running.
- **After a model change** (PR 3). Query vectors come from the configured
  model, so they can't be compared with another model's stored vectors:
  until the new vectors cover the corpus, meaning search covers only the
  pieces re-embedded so far, and keyword search the rest. The old
  version's vectors are kept until then (in case the operator switches
  back) and dropped by the nightly index upkeep once the new ones cover
  every piece.
- **The embedded text** (PR 3). A piece is embedded as its label (when the
  droid wrote one), then summary and body, cut at 8000 bytes so it fits
  the model's context however it tokenizes; the stored vector carries that
  text's SHA-256 and is reused, never recomputed, while it matches.
- **Removed pieces leave meaning search** (PR 3). A piece that goes (its
  record withdrawn or superseded to fewer heads) loses its stored vectors
  in the same transaction as the index. The worker drops it from the
  in-memory matrix shortly after, even while the embedder is down, and
  stores a vector only for a piece still indexed with the text it was made
  from, checked inside its write transaction, so a withdrawal during an
  embed can't bring a vector back. The matrix can still briefly hold a
  removed piece (between the withdrawal and the worker, or during the
  nightly reload), so every vector hit is checked against the current
  index and the hit's text hash before it ranks (PR 4).
- **The model's hash is re-checked only when the file changes** (PR 3).
  Before each start the supervisor compares the file's size,
  modification time and inode with the last file whose SHA-256 matched,
  and hashes it again only when one differs. Anyone who could swap the
  file while keeping all three already has write access to the model.
- **An item the model refuses** (PR 3) while the embedder stays healthy
  is set aside after a retry on its own, so it can't hold up the queue; it
  stays findable by keyword, and the `embedder` check warns with the
  count.
- **Health without paths** (PR 3). The `embedder` check's message names no
  local path, since health reaches agents; the cause goes to the server's
  log.
- **Evaluation sets and the baseline** (PR 2). A set is one group of the
  evaluation file, with the case trials and `no_memory` split into tuning
  and held-out. "Meets or beats 2.5.1" is checked set by set against
  v2.5.1's own results on the same file (`baseline-2.5.1.json`): no fewer
  hook or search hits at top 1 or top 3, no more false injections, and for
  sets no record answers and the scripted session, no more injected bytes.
  The scripted session's prompts count as neither answered nor
  unanswered; its measure is bytes. Evaluation signets get a fixed ID of
  2.x's shape, so injected bytes compare like for like.
- **The report** (PR 2). `questions.jsonl` holds no prompt text, only
  question IDs, which are stable for a given set file
  (`cases/<case>/<phrasing>/<wrapper>`, `<set>/<n>`). The rules gate has
  no threshold, so the curve has one point; a scored gate adds a point
  per threshold. Only `label` corrections change scoring; other kinds are
  kept and listed. `summary.json` records the set file's SHA-256, and a
  correction may name it to be refused for any other file. Explicit search
  is scored on every set with answers, not only the case trials and
  decision pairs v2.5.1's report scored.
- **Where results may go** (PR 2). `mandalore eval` refuses any Git
  worktree or repository, not only this repository's clones, so private
  results can't sit in a private Git repository either.
- **The baseline harness** (PR 2). `bin/eval-baseline` adds four harness
  files to a v2.5.1 worktree and runs every question through v2.5.1's
  unchanged code, rather than one added test for the new group beside
  v2.5.1's own report; v2.5.1's own test still runs unmodified as a check.
- **The public evaluation runs outside the race run** (PR 2). The
  evaluation tests skip under `go test -race` and run in `bin/ci`'s own
  plain-build step, every run: the server package was near Go's 10-minute
  package timeout under the race detector, which isn't raised.
- **The held-out split** (PR 4a). The repair rule allowed a second
  computation if the first lost a set; none lost. Keyword-only ran once and
  hybrid twice, the second on the final head after self-review fixes that
  changed no ranking, with identical results question for question. No
  constant or prompt was chosen after a held-out run.
- **Either-or tuning data** (PR 2). The public set gains `either_or_choice`,
  32 tuning questions asking which of two options was chosen. v2.5.1's
  rules inject the answer first for 26 of them. A test keeps answered
  tuning prompts from rewording held-out questions about the same record
  (content-word overlap at most 0.40), so tuning on them isn't partly
  tuning on the held-out split.
- **The keyword list is 2.x's own recall** (PR 4a). Because keyword
  search alone loses a top-3 place to 2.x, the keyword list that fusion
  and the keyword-only fallback use is 2.x's lexical scorer over every
  visible current head (its recall, from the read cache), not FTS5's
  candidates. Keyword-only ranking is then 2.x's exactly, which `bin/ci`
  checks question by question. FTS5 serves the classes 2.x never ranked
  and the exact-identifier check.
- **Fusion's constants** (PR 4a), fitted on the tuning split only: k = 60
  for the vector list and k = 15 for the keyword list, both weights 1.
  With k = 60 for both, a record second by keyword and first by meaning
  overtook a clear keyword winner meaning search didn't rank, and one set
  fell below v2.5.1; every keyword k from 10 to 15 lost no set.
- **The rules gate decides, meaning search orders** (PR 4a). Which records
  the per-prompt context keeps is 2.x's rules on 2.x's measures, as
  before; a vector ranking reorders the kept records by fusion, before
  the newer-first rule. Meaning search never adds a record the rules
  didn't keep, so false injections are 2.x's.
- **Explicit search** (PR 4a) is 2.x's recall without a vector ranking,
  and with one, 2.x's whole ranking in the scope fused with meaning
  search's; the newer of two records on a subject goes ahead of the older
  only when it also matches by keyword, as in 2.x. The 2.x `memory_recall`
  tool kept 2.x's ranking until it was removed (PR 6b); `search` serves
  the hybrid one from PR 5.
- **Deadlines** (PR 4a): a query's embedding gets 150 ms, past which the
  lookup is keyword-only; meaning search runs before the signet's lock is
  taken. A prompt lookup has a hard deadline of 1 s from when its request has
  been read, which covers meaning search and the wait for the signet's lock
  (#483): past it the hook gets nothing at once. A lookup still waiting for
  the lock then never runs, and one already running has its result dropped,
  its records not counted as delivered. Session-start calls have no
  deadline. The evaluation gives a query 30 s and reports how many fell
  back (`meaning_fallbacks`), so its figures never mix in keyword-only
  answers silently.
- **Scope before rank** (PR 5, after #304's review): the matrix keeps each
  vector's scope and a scoped meaning search filters before it ranks, so
  a small bounty in a large signet still gets its own nearest pieces.
- **Meaning-only hits in explicit search** (PR 4a) must also be records
  recall can show as current in the scope: no content or move conflict,
  and no revision waiting to take effect (the index holds the newest
  text), checked at query time (`RecallableRecords`).
- **No soft weights after fusion yet** (PR 4a): the keyword list carries
  2.x's own (the decision and preference boost, newer-decision pairs within
  a scope and kind). Plain fusion met v2.5.1 on every set; class, bounty
  and recency weights wait until a set needs them.

### Build decisions (issue 2, #296 PR 4b)

- **The fitted gate decides per prompt**: one logistic score over the four
  signals (meaning search's best cosine and its lead over the second; the
  whole prompt's best keyword strength; the share of its topical terms in
  no record) says whether the prompt gets memory. When it does, the
  records are the whole prompt's keyword matches (not incidental ones)
  fused with meaning search's records that recall could show as current,
  newer first, at most 10; conflicts are those the rules would show. A
  prompt with no significant term, or without a meaning ranking, goes to
  the rules gate in full, either-or leads included; otherwise the rules'
  either-or leads aren't part of it.
- **The shipped fit** (`fitted-1`) is in `internal/retrieval/fitted-gate.json`,
  for Qwen3-Embedding-0.6B Q8_0 only: the configuration and `mandalore eval`
  refuse it with any other model. Fitted on the public tuning split by
  batch gradient descent (deterministic), its threshold keeps false
  injections on the tuning prompts within the rules gate's on the same
  prompts and ranking (5). On the tuning split it scores below the rules
  gate (case prompts' hook top-1 685 against 737) and injects about twice
  the bytes (`cases.tune` 834,788 against 1,626,648; `short` 26,159
  against 70,690; the scripted `session` 11,198 against 22,228), since a
  passing prompt gets every fused candidate up to 10 rather than the rules'
  relative cut. Both weigh in the 3.0.0 gate decision; it stays off by
  default.
- **Without a second stage**, a score in the band is decided by the
  threshold alone, so configuring none doesn't make the gate stricter.
  With one, the top three candidates are asked at once within 150 ms and
  only those answered yes are kept; none, an error or a timeout gives
  nothing, conflicts included, and the prompt never waits past the
  deadline. The second stage runs inside the per-prompt lookup, which
  holds the signet's lock for its recall and session state, so an unsure
  prompt can hold that signet's other tool calls up to 150 ms; only where
  a second stage is configured. Moving it out would split the lookup in
  two, which this build doesn't (#309 review). Each question is cut to 2 KiB of prompt and 4 KiB of record,
  within the model's 2,048-token slot. A report's `gate_version` names the
  second stage's model. The band is fixed at 0.05.
- **The second stage runs under the embedder's supervision** in its own
  private directory and socket (`state_dir/judge`), served for chat
  completions, or at a loopback or `unix://` endpoint. No model is chosen;
  it is tested with a fake.
- **The curve over thresholds** comes from the fitting run, not the
  report: a report records one point, at the shipped threshold.

### Build decisions (issue 4, #330 PR 2)

- **Attachments are searched by keyword only.** Like puck text, they're
  listed apart from records, not fused with them by class weight. (Build 4
  also indexed to-dos; #366 removed them, since to-dos aren't part of 3.0,
  and schema step 7 drops their search pieces.) An attachment's text is split at headings and page breaks into
  sections, and each section into pieces of at most 4 KiB, under the
  file's name and the heading path.
- **Embedding is an allow-list:** records and journal entries. The
  embedder's insert, its start-up load and its "every piece covered"
  check read only those classes. Before this, a restart queued puck
  pieces, and their missing vectors kept an old model's vectors from
  being cleared.
- **The public evaluation set doesn't grow with attachment questions.**
  These classes never enter the fused ranking `memory_context` uses, so
  there is nothing for the set to score.

### Build decisions (#349 PR 5)

- **Adopted items are a separate list, not fused.** `search` returns them
  in their own `adopted` list, ranked by keyword alone, beside the fused
  record ranking, rather than at class weight 0.8 inside it. Adopted
  items get no embeddings: a source can bring up to 100,000 items, and
  embedding them all would hold the embedder for hours after every large
  sync. Fusing them would need that, and a calibration of the weight on
  the public tuning split that no adopted set exists for yet. Records keep
  their ranking and their no-answer gate unchanged.
- **Per-prompt context adds adopted lines only beside records.** A prompt
  gets up to three adopted lines, within a quarter of the budget
  (`limitClasses`), keyword-matched to the prompt from sources whose
  `in_context` is on, and only when the gate let at least one record in.
  Without a meaning search over adopted items there is no gate for them
  alone, and the gate's no-answer rule is what keeps unrelated prompts
  quiet. Adopted lines come after every other line, the scopes list
  included, in the room left. 2.5.1 injected no foundling lines at all,
  so a prompt matching only adopted items still gets nothing, as before
  (#361 review).
- **No adopted items on an empty query.** Records and journal entries list
  newest first on an empty query; adopted items don't, so a bare `search`
  can't page through a whole source.

### Build decisions (#393, 3.2)

- **Compile's query seeds are keyword hits, in every scope.** A
  `memory_compile` query takes its best five hits from the full-text
  index (`searchindex.Keyword`) over current visible records in every
  scope; meaning search is left out so the answer doesn't depend on the
  embedder being up. With `scope` too, the bounty's records come first
  (below). A query alone finds fewer of the needed records than `search` with
  `all_scopes`, so agents that don't know the scope are told to run that
  first (#472, [compiling records](../../server.md#compiling-records)).
- **Byte stability has one limit.** Seed and scope compiles give the same
  bytes while memory is unchanged. A query compile does only while the
  full-text index is unchanged: BM25 statistics cover every class, so any
  change to searchable text (records, journal entries, pucks,
  attachments, chain codes, context labels, or an adoption sync) can
  reorder near-tied hits. The tool description says so.
- **A query compile fills its budget in tiers** (the evaluation fix,
  ruled by the requester after their evaluation of the 3.2.0 candidate
  found bounty records crowding out the question's records and query
  compiles leaving budget unused). The query tier (seeds, the five best
  hits and what links reach from them) comes first; then further
  full-text hits in rank order, each with up to 20 one-hop neighbours,
  at most 200 hits, read from at most 1,000 pieces; then the bounty's
  state and newest records and what they reach. Each tier walks the
  graph on its own; a record is placed once, in the first tier that
  reaches it. The further hits come from the same full-text index as the
  seeds, so the byte-stability limit above covers them too.
- **With a query and a scope, the bounty's records rank first** (the
  second evaluation fix, ruled by the requester after their re-run found
  a compile falling short of a plain in-scope `search` on bounties
  without links). A synthetic diagnosis traced it to ranking: `search`
  orders a bounty's matches with Mandalore's keyword ranker
  (`Store.Recall`), the compile by BM25, and on bounties of 70 and 300
  records they agree on about two pairs in three. One ranking now serves
  the query seeds (its first five) and the backfill. Records inside the
  scope by graph placement come first, from their own read of the
  scope's pieces and the unscoped pieces of move-conflicted records, so
  better pieces in other scopes never push them past the read limit
  (only other scopes' move-conflicted records share it); then the rest from an all-scope read, each group in Keyword's
  order. The bounty's best 100 are reordered by the keyword ranker over
  those 100 alone (ties by revision ID; conflicts among them count
  toward its statistics, as in search), not over the whole bounty, which
  costs about 0.8 ms a matching record and passes 200 ms in a big bounty.
  The 200 ms is compile's latency target: p95 for a 16 KiB compile on
  5,000 records and 15,000 links. It is a benchmark, which CI reports and
  doesn't fail on, because a busy machine alone exceeds it; CI fails when a
  compile does clearly more work or runs a query with no index (#495).
  Meaning search stays out, as above. Packing is unchanged: full bodies
  until the first that doesn't fit, then summaries.
- **`all_scopes` reuses the scoped ranking.** Its keyword half is the same
  ranking with every scope allowed, and its meaning half allows every
  scope's vectors, fused as a scoped search is. Every matching record is
  ranked, as `memory_context` already ranks them: where nearly every one
  of 5,000 records matched, it took 1.35 s at the 95th percentile, close
  to `memory_context`'s 1.30 s on the same signet. Making that shared
  ranking cheaper is a separate follow-up.

## Reasons

- Keyword search alone misses answers phrased differently from the question;
  meaning search finds them, and keyword search keeps exact names and short
  one-word questions that embeddings handle badly.
- Reciprocal rank fusion needs no tuning and is robust, but its scores say
  only how high something ranked, never how relevant it is, so it can't gate.
  Hence a separate gate.
- A separate model process keeps the server pure Go with reproducible builds,
  lets any compatible embedding endpoint stand in, and restarts in under a
  second. In-process inference was tried and is not viable today.
- Carrying 2.x's rules as the fallback means 3.0 is never worse than 2.x at
  staying quiet, and the gate is a release decision backed by evidence.

## Alternatives rejected

- **In-process ONNX inference.** No clean export of the model works with the
  available Go runtime, and cgo would complicate releases. Possible later.
- **A vector index or extension** (sqlite-vec, HNSW). Exact search is fast
  enough at this scale and has no recall loss.
- **A reranking model** in the hook or in search: no ranking gain, too slow.
- **A judge model for every prompt:** too slow on modest hardware; used only
  in the unsure band.
- **Gating on BM25 or fused scores:** their scale changes with the query, so
  no single threshold works.
- **Usage-based ranking:** rewards whatever was injected before.
- **Save-time aliases:** tested, no improvement where it mattered.

## Open questions

- **The second-stage model.** Which small local relevance model, and can it
  answer within the deadline on the server's hardware? A prototype measures
  the share of prompts that reach the band and its latency. (Build 2 built
  the second stage against a supervised or endpoint model, tested with a
  fake; the model is still open.)
- **Gate stability at scale.** Does the fitted threshold hold when the signet
  grows tenfold? The scale run answers it before the fitted gate can ship.
- **Fusion weights.** Plain reciprocal rank fusion first; a weighted sum of
  normalised scores may do slightly better once the evaluation can tune it.
  (Build 2: plain fusion, keyword k 15 and vector k 60, weights 1, met or
  beat 2.5.1 on every set; a weighted sum wasn't needed.)
- **Shortened vectors.** The model supports fewer dimensions; 1024 is kept
  until memory use says otherwise.
