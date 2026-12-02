# Plan: 3.0 build 2 — MCP surface, the Creed, hybrid retrieval, the droid

## Issue

Refs #296 (https://github.com/acoz-labs/mandalore/issues/296). Outcome: the
server serves the 3.0 memory, journal, bounty, status, proposal and droid
tools in place of the 13 2.x memory tools, with the 9 2.x foundling tools
unchanged beside them; harnesses fit themselves from the Creed; search and
per-prompt context use hybrid retrieval (FTS5 plus a supervised local
embedder, fused by reciprocal rank fusion) behind a gate whose default is
2.x's rules; and the droid can claim, do and report the four first upkeep
jobs. Nothing is tagged, released or deployed.

The contract is the issue plus the design note on `main`
(`docs/design/3.0/`, mainly `05-mcp-surface.md`, `06-creed-and-armorer.md`,
`02-retrieval.md`, `11-droid.md`, `10-upkeep.md`, and row 2 of
`13-build-plan.md`). Where they differ the note wins. Every deviation is
written into the PR that makes it and folded back into the note, in the
area's build decisions as #283 did.

The issue is XL, so it ships as **eight PRs** (ten since PR 4 split into
4a and 4b and PR 6 into 6a and 6b, the lead's decisions), each
`Refs #296`, each reviewable alone. After every merge `main` builds,
`bin/ci` passes, and the 9 2.x foundling tools pass their tests
unchanged. Until PR 6b the 13 2.x memory tools keep working too: PRs 1–4
change what sits under them, PR 5 adds the 3.0 tools beside them, and
PR 6b removes them. This PR (PR 1)
carries the plan; later PRs update this file when course changes.

| PR | Contains | Proves |
| --- | --- | --- |
| 1 | This plan; the search index: `search_items`, `search_fts` and `item_ids` kept in the write's own transaction for records and journal entries; a backfill for migrated and imported signets; FTS5 keyword search with 2.x's column weights and the exact-identifier check, as a library nothing serves yet | The index never lags a write (supersede, withdraw, restore, move); a backfill equals the incremental index; the index survives a `VACUUM INTO` snapshot; FTS5's keyword ranking measured against 2.x's per evaluation set through the existing evaluation test |
| 2 | The evaluation report format: `mandalore eval` writing `summary.json` and `questions.jsonl`, refusing an output directory inside any Git worktree, `--corrections`; v2.5.1's per-set results committed as the baseline; dozens of either-or prompts added to the tuning split; `bin/ci` compares every tuning set with the baseline | The report-format and tuning-data scope; the yardstick for acceptance 2 |
| 3 | The embedder: configuration, the supervised `llama-server` (hash check, a private Unix socket, the key in the environment, health check, restart with backoff) or a named compatible loopback endpoint; `embeddings` and `embed_queue`; one background worker that yields to prompt lookups; the in-memory vector matrix; model-version re-index; the embedder health check; a fake embedder for tests; an opt-in real-model run pinned by hash | The embedder scope; no other local process can take its address or use it; saves and the 2.x tools keep working with the embedder absent, slow or crashing |
| 4a | Hybrid ranking and the gate interface with the rules gate as default; meaning search's vector-hit filter; the per-prompt deadlines and keyword-only fallback; packing limits for the later classes; the per-prompt context and the evaluation's search on hybrid ranking; `mandalore eval --embedder` | Acceptance 2: keyword-only identical to v2.5.1 per question in `bin/ci`; hybrid in the real-model run meeting or beating it on every set, per question; the held-out split computed once on this frozen ranking |
| 4b | The fitted gate and its second stage, behind configuration and off by default; the opt-in fitting run on the tuning split with the real model, never in `bin/ci` | The fitted gate's build and fitting run (its adoption is decided at 3.0.0 acceptance) |
| 5 | The 3.0 tools beside the 2.x ones: `memory_context` (new events, `shape`, `creed_version`), `search`, `get`, `bounty_list`, `bounty_prime`, `memory_save`, `memory_withdraw`, `memory_restore`, `memory_move`, `journal_add`, `bounty_save`; new writes get typed IDs (`rec-`, `rev-`, …) and no transport session | Each new tool's contract, including grants, idempotent retries and stale heads; the replacement rows of acceptance 1 |
| 6a | The Creed and client observations: the Creed text, `creed_version` and `revision`, server instructions under 600 bytes, `creed_get`, the `mandalore://creed` resource and the `/creed` owner page; `client_observations` and `installation_fit`; `signet_status`; session-start lines for failing checks, recovery and a changed Creed | Acceptance 3 (a harness fitted only from the Creed) and 4 (every tool answers with the embedder stopped) |
| 6b | The 13 2.x memory tools removed from MCP; the server tests that drove them moved to the 3.0 tools, each keeping what it asserted; `request_id` on `memory_withdraw` and `memory_restore` | Acceptance 1 (the mapping table, a test per row, on 3.0 tools alone) |
| 7 | The droid contract and proposals: marking an installation as the droid, `droid_claim`, `droid_report`, refusing every ordinary write tool and `proposal_decide` to the droid, leases, limits, the report checks, `writes.job_id`, `proposals`, `proposal_decide`, proposals in `bounty_prime` and session-start context, `mandalore upkeep revert`, and the `tidy` job with its trigger | Part of acceptance 5: `tidy` end to end; a withdrawal arrives as a proposal and is never applied, and the droid can't apply or accept one by any other tool |
| 8 | The `bounty-upkeep`, `organisation-audit` and `probe-questions` jobs and their triggers; the droid health checks; `mandalore eval --signet`; the note's open questions this build settled | Acceptance 5 complete |

Acceptance items, by the PR that proves them:

| # | Acceptance item | Proved by |
| --- | --- | --- |
| 1 | Every 2.x memory tool's job reachable through the new surface, a test per row; the 9 foundling tools still pass | PR 5 writes a test per row against the new tool; PR 6b removes the 2.x tools and makes the table test check that each 2.x name is gone and each row passes on 3.0 tools alone. Every PR runs the foundling tool tests unchanged |
| 2 | The public evaluation, rules gate, meets or beats 2.5.1 on every set, per question | PR 2 sets the baseline and the per-question report; PR 4a proves it (tuning sets in `bin/ci`, held-out once, hybrid in the real-model run); every later PR keeps the tuning check green, and one that touches retrieval or context code reruns the real-model run (see "Acceptance 2: sets, baseline and rules") |
| 3 | A harness configured only from the Creed passes a scripted session | PR 6a, over the real Streamable HTTP transport with an OAuth installation |
| 4 | With the embedder stopped every tool answers, keyword-only, and `signet_status` says so | PR 3 (the 2.x tools), PR 4a (ranking), PR 6a (every served tool and `signet_status`); PR 6b keeps the test with the 2.x rows gone |
| 5 | The droid claims, performs and reports each of the four jobs on a synthetic signet; a withdrawal arrives as a proposal | PR 7 (`tidy`, withdrawal as proposal), PR 8 (the other three) |
| 6 | The lead hands over the merged commit and local commands for the private run | Not a PR deliverable: PR 3 and PR 4a document the commands in `docs/development.md` that the lead hands over |
| 7 | Merged after review; no tag, release or deploy | Every PR |

### Closing (PR 8): build 2 as merged

Every acceptance item, by the merged PR that proved it:

| # | Acceptance item | Proved by |
| --- | --- | --- |
| 1 | Every 2.x memory tool's job reachable through the new surface, a test per row; the 9 foundling tools still pass | #305 (PR 5: a 3.0 test per row beside the 2.x tools) and #308 (PR 6b: the 2.x names gone, every row on 3.0 tools alone); the foundling tests pass unchanged in every PR's `bin/ci` |
| 2 | The public evaluation, rules gate, meets or beats 2.5.1 on every set, per question | #302 (PR 2: the baseline and per-question report) and #304 (PR 4a: keyword-only identical in `bin/ci`, hybrid with the real model on every set, held-out included); #309 (PR 4b) left the rules gate's results unchanged |
| 3 | A harness configured only from the Creed passes a scripted session | #307 (PR 6a), over Streamable HTTP with an OAuth installation; #310 (PR 7) added the `proposals` duty to it |
| 4 | With the embedder stopped every tool answers, keyword-only, and `signet_status` says so | #303 (PR 3), #304 (PR 4a) and #307 (PR 6a: every served tool); #308 and #310 kept the test to the served set |
| 5 | The droid claims, performs and reports each of the four jobs on a synthetic signet; a withdrawal arrives as a proposal | #310 (PR 7: `tidy`, the withdrawal as a proposal) and PR 8 (this PR: `bounty-upkeep`, `organisation-audit`, `probe-questions`) |
| 6 | The lead hands over the merged commit and local commands for the private run | Not a PR deliverable: `docs/development.md` holds the commands (#303, #304, #309) |
| 7 | Merged to `main` after review; no tag, release or deploy | Every PR, each reviewed and merged; no tag, release, candidate or deploy, and the plugin and marketplace unchanged |

**Deviations as built.** The list below is complete as built, and each one
is folded back into its design note's build decisions:
02-retrieval (#296 and #296 PR 4b), 05-mcp-surface (#296 PR 5 and PR 6b),
06-creed-and-armorer (#296 PR 6a and PR 7), 10-upkeep (#296 PR 3) and
11-droid (#296 PR 7 and PR 8).

**Open questions this build settled**, in the notes' own lists:
- fusion weights: plain fusion with fitted constants (02);
- hook output shapes: `hook-json` and `text` (05);
- several droids: claim by job type, one job per droid (11);
- proposal fatigue, in part: no proposing job while open proposals are at
  their limit, no repeat of an open or declined action (11).

Still open, for later builds or 3.0.0 acceptance: the second-stage model
and the fitted gate's adoption and stability at scale (02); shortened
vectors (02); duplicate-pair hand-off to `tidy` (11); the notes' other
questions.

### Deviations from the notes, as built

Each is written into the note by the PR that makes it.

- **Only served tools are in the Creed** (PR 6a). `puck_save`,
  `puck_render`, `todo_save`, `attachment_save` and `chaincode_capture`
  arrive with builds 3 and 4, so build 2's Creed has no `show` or `cite`
  duty. Each later build adds its duties and raises `creed_version`.
- **`memory_save` takes none of `cites`, `puck` or `derived_from` yet**
  (PR 5). Chain codes, pucks and adopted items have no rows until builds
  4, 3 and 5; each build adds its input. For the same reason `search`
  takes no `source` filter until build 5.
- **`search`'s `in` lists only `record` and `journal`, and its default is
  records alone** (PR 5). Nothing on `main` writes `adopted_items` (the 2.x
  migration doesn't fill it), so adopted items join the later classes:
  build 5 adds `adopted` to `search` and `get`, indexes adopted rows, and
  restores the note's default of records plus adopted items. Each later
  build adds its class to the schema when it fills `search_items` with
  it, rather than accepting a class that can only return nothing. The
  per-prompt packing rules for adopted items and puck text exist as an
  interface in PR 4, tested with synthetic search items, not with stored
  rows.
- **The droid can't use the ordinary write tools or `proposal_decide`**
  (PR 7). The note gives the droid "a read-write grant like any agent"
  and says it doesn't write through ordinary tools while doing a job. The
  build enforces it: a droid installation's handler lists no ordinary
  write tool (`memory_save`, `memory_withdraw`, `memory_restore`,
  `memory_move`, `journal_add`, `bounty_save`, the two foundling
  promotions) and no `proposal_decide`, and the call path refuses each
  with `access.denied` whatever the listing, at any time, leased or not.
  Its only writes are `droid_report`, so "proposals only" can't be
  bypassed, and it can't accept its own proposal.
- **The embedder listens on a Unix socket in a private directory** (PR
  3), not a loopback port, which another local process could take first.
  There is no port fallback (the lead's plan-review ruling): the pinned
  build listens on a socket, and one that can't isn't supervised.
- **After a model change, meaning search covers only re-embedded pieces**
  (PR 3), where the note says search keeps the old vectors until the new
  ones cover the corpus: query vectors come from the configured model and
  can't be compared with another model's. The old vectors are kept until
  the new ones cover every piece, then dropped.
- **With no embedder configured, the `embedder` check is `ok`** with the
  message "not configured; keyword-only" and `signet_status` reports
  `embedder: off` (PR 3, PR 6a). Keyword-only by choice is not a fault;
  the 5-minute warning applies only to a configured embedder.
- **The local CLI's memory commands stay** (PR 6b). `mandalore
  memory_recall`, `memory_scopes`, `memory_history`,
  `memory_visibility_history`, `memory_journal` and `memory_withheld`
  are local admin reads through `internal/api`, not MCP tools; they and
  the memory half of the `internal/api` catalog stay until the 3.0.0
  release PR, which retires them with the local 2.x checkout commands.
  They keep 2.x's ranking (the CLI starts no embedder, and keyword-only
  ranking is 2.x's from PR 4a on). PR 6b removes only the MCP serving of the
  13 2.x tools.
- **The droid's `label` action is refused in build 2** (PR 7). Only
  `findability` uses it, and that job lands with builds 3 and 4.
- **`proposal_decide` takes no `request_id`** (PR 7): deciding again the
  same way returns the decision, the other way is `proposal.decided`.
- **`tidy` applies revisions to `fact` and `project-state` records only**
  (PR 7), and a report names each record once.
- **Proposals hold `revise`, `withdraw`, `file` or `note`** (PR 7, PR 8): a
  `note` is a finding with no action, for what the audit can't express as
  one (merging or renaming bounties); accepting it applies nothing.
- **`probe-questions` runs signet-wide, 20 records a day** (PR 8), rather
  than per bounty.
- **`upkeep revert` doesn't undo a new state record or a bounty's name**
  (PR 8): it lists them with a note; undoing them is a withdrawal or a
  rename, the user's to make.
- **Observation counts are flushed to `server.db` once a minute and at
  shutdown** (PR 6a), not on every call: every `server.db` write is shipped
  by its backup stream, and a write per prompt would keep it busy. A crash
  loses at most a minute of counts, which only feed fitting hints.
- **The baseline harness** (PR 2): `bin/eval-baseline` adds four harness
  files to the v2.5.1 worktree and runs every question through v2.5.1's
  unchanged code, instead of one added test for the new group beside
  v2.5.1's own report; v2.5.1's own test still runs unmodified as a check.
- **The public evaluation runs outside the race run** (PR 2). Both
  evaluation tests (the existing floors test and the baseline check) skip
  under `go test -race` and run in their own plain-build `bin/ci` step,
  every run, beside the latency checks. The server package already took
  500–590 s of Go's 600 s package timeout under the race detector; the
  timeout is not raised, so further growth still shows (the lead's
  ruling).
- **The evaluation output guard refuses any Git worktree** (PR 2), not
  only clones of this repository, so private results can't sit in a
  private Git repository either. The lead tells the requester at
  handover.
- **The index's pieces and identifiers, as built** (PR 1): one piece per
  current head of a visible record, none for a withheld one, no scope
  under a move conflict; identifiers matched exactly, not weighted in
  BM25. Recorded in the retrieval note's build decisions.
- **The keyword list is 2.x's own recall** (PR 4a), as Risks provided
  for: PR 1's measurement found keyword search alone one query short of
  2.x's top-3 on the tuning split (92.0% against 93.2%; top-1 79.5%
  against 77.3%). PR 1 planned FTS5 candidates re-scored by 2.x's scorer;
  4a uses 2.x's scorer over every visible current head (its recall, from
  the read cache), a superset that makes keyword-only ranking identical to
  v2.5.1's. Recorded in the retrieval note.
- **A held-out repair computes the split a second time** (PR 4a, only if
  the first computation loses), where the note says once per release;
  see "Acceptance 2: sets, baseline and rules".
- **The second stage has no chosen model** (PR 4b). It is built against the
  same supervision and an OpenAI-compatible local endpoint, tested with a
  fake, and stays off. Which model, and whether it meets 150 ms, is the
  note's open question for 3.0.0 acceptance.

### Acceptance 2: sets, baseline and rules

- **A set** is one group of the public evaluation file, split where the
  file splits it: the case trials (each case's phrasings, alone and in
  each wrapper) as tuning and held-out; `no_memory` tuning and held-out;
  and the tuning-only groups `short`, `collisions`, `filler_short`,
  `generic_two_word`, `generic_guard`, `named_guard`, `either_or_limit`,
  `newer_decisions` (newer and `older_only`), the scripted `session`, and
  PR 2's new `either_or_choice` group (which of two options was chosen).
- **Meeting or beating** a set means each of its measures is no worse
  than v2.5.1's: hook and search top-1 and top-3 counts where the set has
  answers, injected prompts and bytes where it has none. Per-question
  results are reported for every set; a single question may differ, the
  set's measures may not fall.
- **The baseline runs v2.5.1's own code on the grown file.**
  `bin/eval-baseline` checks out v2.5.1 in a temporary worktree and copies
  this tree's set file over its `internal/server/testdata/context-eval.json`;
  v2.5.1's loader (`json.Unmarshal`, unknown keys ignored) accepts it
  unchanged. It adds the evaluation harness (`set.go`, `run.go`, a copy of
  the server adapter frozen for v2.5.1, and a driver test), which runs
  every question through v2.5.1's unchanged `memory_recall` and
  `memory_context`. v2.5.1's own `TestContextSelectionEvaluation` also
  runs, unmodified, as a check. No v2.5.1 file is edited (checked before
  and after the runs). The baseline records the tag's commit, the set
  file's hash and the harness's hash, and `bin/ci` refuses a baseline
  whose set or harness hash differs from the tree's.
- **Search is scored on every set with answers**, each answered question
  searched bare in its record's scope; v2.5.1's own report scored search
  only for the case trials and the decision pairs.
- **Tuning sets** are compared in `bin/ci` on every PR from PR 2.
- **The held-out split** is computed once, in PR 4, on the frozen ranking,
  with `MANDALORE_EVAL_HELDOUT=1`. If any held-out set loses to v2.5.1, the
  build stops and the lead gets the per-question report. The only allowed
  repair is to write fresh tuning prompts for the failure's shape, fix the
  cause on the tuning split, and compute the held-out split a second time,
  with both computations and the cause recorded in the PR. A second loss
  escalates to the requester; no third computation.
- **The hybrid real-model run** (opt-in, PR 3's pinned model) is posted in
  PR 4, rules gate, per set and per question. Any later PR that changes
  `internal/retrieval`, `internal/embedder`, `internal/server/context.go`
  or the tools' packing reruns it and posts the result, or states in its
  Validation section why its change can't move ranking.

## Files that change

### PR 1: the search index

- **New package `internal/searchindex`** (as built; the plan named it
  `internal/retrieval`, but the engine's dependency rule allows it only
  storage packages, so the index is its own storage-only package and
  ranking, fusion and the gate go in `internal/retrieval` from PR 4):
  `IndexRecord` and `IndexJournal` write `search_items` and `search_fts`
  by explicit statements inside the caller's transaction; `Rebuild`
  rebuilds the index from history; `Check` compares it with history and
  `CheckFTS` runs FTS5's own check of `search_fts` against `search_items`
  (FTS5 runs that as an `INSERT`, so it needs a write transaction);
  `Keyword` runs FTS5 BM25 with weights summary 4, body 1, label 2 and no
  weight on identifiers, which are matched exactly instead, and returns
  the top 50 pieces in the caller's scopes and classes.
- **`internal/memory/sqlite.go` and the engine's write paths**: each
  write that creates, supersedes, withdraws, restores or moves a record,
  and each journal append, updates the index in the same transaction.
  Only current visible heads are indexed; a conflict indexes every visible
  head.
- **`internal/memory`**: `refreshDerived` reindexes each record whose
  `record_state` row changed, and `RebuildDerived` (import) rebuilds the
  index. Migration maps through the same write path, so a migrated signet
  is indexed as it is mapped. `OpenServiceDB` checks the index and
  rebuilds it in one transaction when it differs, which covers signets
  written before the index existed. No schema step was needed. `signet
  check` (and so the restore drill) doesn't check the index yet; PR 3's
  nightly index upkeep does.
- **Tests**: the import round trip compares the rebuilt index with the
  migrated source's and checks both.
- **Measuring FTS5 against 2.x before PR 2**: a test-only switch in the
  existing `TestContextSelectionEvaluation`
  (`MANDALORE_EVAL_RANKER=fts5`) ranks `memory_recall`'s queries by the
  new keyword search instead of 2.x's scorer and logs the same per-set
  report. The evaluation's file signet is format 1, which migration
  refuses, so `testfixture.WriteEvaluationDB` writes the same records
  into a SQLite copy with the engine's own writes. The PR posts both runs.
  Nothing served uses it.
- **Snapshot safety of the index**: `search_fts` maps to `search_items`
  by implicit rowid, which plain `VACUUM` may renumber. A test indexes,
  deletes, takes a `VACUUM INTO` snapshot (the pre-upgrade path), opens the
  copy and checks the hits. If it fails, the fix is a schema step giving
  `search_items` an explicit `INTEGER PRIMARY KEY`, with its rollback
  note. PR 3's nightly index check (the whole index) catches any drift later.
- **Docs**: the retrieval note's build decisions; `docs/retrieval.md`
  gains a 3.0 section.

### PR 2: evaluation report format and baseline

As built:

- **New package `internal/evaluation`**: the set file's type (the test
  fixture's `Evaluation` is now an alias of it) and loader; `Build`, which
  writes a set into a SQLite signet through the engine's own writes, with
  a fixed signet ID of 2.x's shape so injected bytes compare like for like;
  `Questions`, which lists every question with an ID stable for a given
  set file; `Run`, which asks an `Engine` (search and per-prompt context)
  each question and times the context; `Summarize`, `Curve` and
  `Compare`; the corrections log (`ReadCorrections`, `ApplyCorrections`);
  the output guard (`CheckOutputDir`) and `Write`; the `Baseline` file.
- **`internal/server/evaluation.go`**: `EvaluationEngine`, the server's
  retrieval as the evaluation measures it (today `memory_recall` and
  `memory_context`'s prompt event), and the model and gate versions a
  report records.
- **`cmd/mandalore`**: `mandalore eval --set FILE --out DIR
  [--corrections FILE] [--held-out]`, as the plan gave it: it refuses an
  output directory inside any Git worktree or bare repository (symlinks
  resolved, dangling ones followed) or an existing non-empty one before
  any work, and writes only `summary.json` and `questions.jsonl`, mode
  0600, with no prompt text.
- **`internal/server/testdata/context-eval.json`**: the tuning-only group
  `either_or_choice`, 32 synthetic questions asking which of two options
  was chosen, each naming its answer.
- **`internal/evaluation/testdata/baseline-2.5.1.json`** and
  **`bin/eval-baseline`**: v2.5.1's results per set and per question on
  the grown file, held-out split included, without latency. The script
  differs from the plan's description in one respect: rather than run
  v2.5.1's own test plus one added test for the new group, it adds the
  evaluation harness (`set.go`, `run.go`, a copy of the server adapter
  frozen for v2.5.1, and a driver test) and runs every question through
  v2.5.1's unchanged `memory_recall` and `memory_context`. v2.5.1's own
  `TestContextSelectionEvaluation` still runs, unmodified, as a check.
  The script refuses if any v2.5.1 file other than the copied set file
  changed. The baseline records the tag's commit, the set file's hash and
  the harness's hash.
- **`bin/ci`**: `TestEvaluationMeetsTheBaseline` runs every tuning
  question and fails on any set that does worse than v2.5.1 by the rule
  in "Acceptance 2: sets, baseline and rules", or when the set file's or
  harness's hash differs from the baseline's. It runs on a plain build,
  in its own `bin/ci` step beside the latency checks, and skips under the
  race detector, where it alone took minutes of the server package's ten.
  The existing floors test (`TestContextSelectionEvaluation` with its
  calibration checks) runs in that step too, because on PR 1 the server
  package already took 500–590 s of its 600 s under the race detector.
  Its code and assertions are unchanged: its runner was not moved into
  the library.
- **Tuning prompts stay away from held-out ones**:
  `TestTuningPromptsStayAwayFromHeldOut` fails when an answered tuning
  prompt's content words overlap a held-out variant of a case with the
  same expected record by more than 0.40 (Jaccard index, function words
  left out). The two #232 prompts above it are listed as known exceptions.
  Ten of the first `either_or_choice` prompts were reworded: the eight the
  guard flags, and two more by judgement (#302 review round 1; the count
  corrected after round 2).
- **Docs**: `docs/development.md` (running `mandalore eval`, the
  corrections log format, where results may go, regenerating the
  baseline), `docs/repository.md` (`bin/eval-baseline`), the retrieval
  note's build decisions.

### PR 3: the embedder

As built:

- **New package `internal/embedder`**:
  - `Config`: `binary`, `model`, `model_sha256`, or instead `endpoint` and
    `model_version`. An `endpoint` is loopback HTTP (`127.0.0.1`, `[::1]`
    or `localhost`) or a `unix://` socket; any other host, scheme, path,
    user or query is refused, a host name must resolve to loopback at every
    dial (a hosts file pointing `localhost` elsewhere is refused), and
    redirects aren't followed. Context 8192, last-token pooling and the
    query instruction are fixed in code.
  - `Supervisor`:
    - it refuses a model whose SHA-256 differs before every start, re-hashing
      only a changed file;
    - it starts `llama-server` with fixed arguments (no shell, `--offline`,
      `--log-disable`, no web UI), listening on a Unix socket in a 0700
      directory under `state_dir`, with a random per-start key in
      `LLAMA_API_KEY` and an otherwise minimal environment;
    - it counts the embedder as up only once `/health` answers on the
      socket, checks health every 15 s, restarts with backoff (1 s doubling
      to a minute) after an exit or three failed checks, and stops the child
      by its own PID;
    - it watches an `endpoint` the same way without starting anything;
    - status messages name no local path (the cause goes to the log).
  - `Client`: `/v1/embeddings`, two items per request, a 30 s deadline,
    bodies capped at 1 MiB, every vector checked for 1024 finite values and
    scaled to unit length.
  - `Matrix`: one float32 slice per signet, exact dot-product search.
  - Test helpers: `fakeembed` (a fake `llama-server` with failure modes)
    and `embedtest` (builds it, short socket-safe directories).
- **The lead's three plan-review lows** (round 2):
  - **No loopback-port fallback.** The pinned build is llama.cpp b12909,
    whose `llama-server` listens on a Unix socket and reads `LLAMA_API_KEY`.
    A build that can't listen on the socket exits or never creates it, and
    isn't supervised; the operator can use `endpoint` instead.
  - **The socket path length** (103 bytes) is checked when the
    configuration is validated, with a test on a long `state_dir`.
  - **An `endpoint`'s host is resolved at every dial** and must be
    loopback.
- **`internal/searchindex`**:
  - every piece written is queued in `embed_queue` in the same transaction,
    under an empty model version that means "whichever embedder the server
    runs";
  - `EmbedText` and `ContentSHA256` define the text a vector is made from;
  - #297 review low 1 is fixed: `Check` reports a read error instead of
    treating it as a difference that triggers a rebuild.
- **#302 review round 2's two lows**: a dangling link's relative target is
  now read from the link's real directory (`EvalSymlinks` of its parent),
  tested through a symlinked directory into a repository (refused) and
  into a plain directory (written where the link points); and the plan's
  count of reworded prompts is corrected to ten.
- **#297 review low 2** (a needed rebuild while another process holds the
  write lock refuses the signet) is kept and written into the retrieval
  note as a decision: serving a stale index could show withdrawn content.
- **`internal/server`**:
  - `embedder` configuration;
  - the supervisor's start and stop with the server;
  - `embedLoop`, one worker draining every signet's queue, reusing a stored
    vector for unchanged text and waiting while a `memory_context` lookup
    is waiting or running;
  - `loadVectors` at start, which fills the matrix and queues pieces without
    a current vector at priority 1 (the re-index after a model change, and
    the backfill for pieces indexed with no embedder);
  - the `embedder` health task (every minute);
  - the `search index` upkeep task (daily, heavy): check and rebuild,
    FTS5 `optimize`, pruning of vectors for removed items and for older
    models once the current one covers every piece.
- **#303 review round 1**: the worker stores a vector only for a piece
  still indexed with the text it embedded (checked inside its write
  transaction), deletes the vectors of pieces that are gone, and settles
  removals while the embedder is down; a `unix://` endpoint's socket must
  belong to the server's user, and `docs/server.md` says a port endpoint
  isn't authenticated; `TestMain` checks at run time, under `-race`, that
  every test `plainBuildOnly` skipped (through any helper) is in `bin/ci`'s
  plain step; the model-hash cache and the matrix's delayed removal are in
  the retrieval note.
- **The race run's headroom** (the lead's request after #302): the eleven
  deterministic, single-goroutine server tests (`TestNewerFirstCostsNoCase`,
  `TestEitherOrProbes`, `TestEitherOrOrders`, `TestSameSubjectPairs`,
  `TestMemoryContextRanksAndStaysBounded`, the three latency tests, and
  the three evaluation tests that already moved in PR 2) skip under
  `-race` through one helper, `plainBuildOnly`, and run in `bin/ci`'s
  plain-build step. `TestPlainBuildStepRunsEverySkippedTest` fails if the
  step's pattern misses one, so no test leaves `bin/ci`. `internal/server`
  under `-race` on a quiet machine: 381 s before, 160 s after; the plain
  step takes about 86 s. The timeout is unchanged.
- **From the fresh-context self-review**:
  - an item the embedder refuses alone while healthy is set aside and
    counted (health warns), so it can't stall the queue;
  - a piece's embedding text is capped at 8000 bytes, within the model's
    context however it tokenizes;
  - a piece that goes (withdrawn, superseded) loses its stored vectors in
    the same transaction and leaves the matrix when the worker sees it;
  - a vector reused for unchanged text isn't rewritten;
  - a PID file lets the next start stop a `llama-server` an earlier server
    left running, after checking its command line names this server's
    socket; the child stays in the server's process group, and on Linux
    gets a parent-death signal;
  - `llama-server` gets three slots, so a query never waits behind a
    two-item batch;
  - health warns when the embedder went down three times in five
    minutes.
- **New `bin/fetch-embedder`**: opt-in, outside `bin/ci`. It downloads
  llama.cpp b12909's release asset for this platform and the model from
  revision `370f27d`, refusing either unless its SHA-256 matches, into a
  directory outside any Git repository, and prints the `embedder`
  configuration.
- **Opt-in `TestRealModelSmoke`** runs the real model under supervision.
- **Docs**:
  - `docs/server.md`: the embedder and the two new tasks;
  - `docs/development.md`: a server and its embedder, locally, which is
    what the lead hands over for acceptance 6;
  - `NOTICE`: the two runtime dependencies the operator supplies;
  - the retrieval and upkeep notes' build decisions.

### PR 4a: hybrid ranking and the gate (as built)

PR 4 split in two at the lead's decision: 4a carries acceptance 2; 4b the
fitted gate and its second stage, off by default.

- **`internal/retrieval`**: `Fuse`, reciprocal rank fusion of a keyword
  and a vector list (each at most 50), and `NewerFirst`. The constants are
  fitted on the tuning split only: the vector list uses k = 60, the keyword
  list k = 15. With k = 60 for both, a record second by keyword and first
  by meaning overtook a clear keyword winner meaning search didn't rank,
  and `short`'s search top-1 fell to 34 against v2.5.1's 35; every keyword
  k from 10 to 15 lost no set. Weights stay 1. With no vector list, `Fuse`
  returns the keyword order unchanged.
- **The keyword list is 2.x's own recall** (deviation): its scorer over
  every visible current head, from the read cache, rather than FTS5's
  candidates re-scored by it, as PR 1 had planned. It is a superset of
  those candidates and makes keyword-only ranking identical to v2.5.1's by
  construction. FTS5 stays for the classes 2.x never ranked (the journal,
  from PR 5) and for the exact-identifier check.
- **The gate**: `Gate` (`Version`, `Choose`) with `rulesGate`, 2.x's rules
  unchanged: 2.x's measures decide which records are relevant; when there
  is a vector list, the kept records are reordered by fusion before the
  newer-first rule. Meaning search never adds a record the rules didn't
  keep.
- **Meaning search** (`rankByMeaning`): the query embedded within 150 ms;
  the matrix's best pieces, each checked against `search_items` (still
  indexed, a record, in an allowed scope) and its text hash before it
  ranks (#303 review); each record once, at most 50.
- **Explicit search** (`hybridSearch`, the evaluation's search now and the
  `search` tool's from PR 5): without a vector list, 2.x's recall exactly;
  with one, 2.x's whole ranking in the scope fused with it, then the newer
  of two records on one subject ahead of the older, when the newer also
  matches the query by keyword, as in 2.x's recall.
- **No soft weights after fusion** (deviation from the note's step 3):
  the keyword list already carries 2.x's own weights (the 1.2 boost for
  decisions and preferences inside its scorer, and its newer-decision
  pairs, which are within one scope and kind, on one subject). Plain
  fusion met or beat v2.5.1 on every set without more, so the class,
  bounty and recency weights wait until a set needs them; the class
  weights matter once adopted items and pucks are indexed (builds 3–5),
  and the bounty weight once `search` and `memory_context` take a bounty
  (PR 5).
- **Deviation (closed by PR 6b):** the 2.x `memory_recall` tool kept 2.x
  ranking until PR 6b removed it from MCP; no MCP tool ranks the 2.x way
  now, and only the local CLI's reads do; the evaluation measures `hybridSearch`, which `search`
  serves.
- **Deadlines**: meaning search's 150 ms, past which the lookup is
  keyword-only; a hard deadline of 1 s on the whole per-prompt lookup, past
  which the hook gets nothing and the session doesn't count the records as
  delivered.
- **Packing limits** for adopted items (a quarter of the budget, three
  lines) and puck text (one line, only above the best own record), and no
  journal, attachment or chain-code lines (`limitClasses`), tested on
  synthetic items until builds 3 to 5 index those classes.
- **`mandalore eval --embedder FILE`** runs the evaluation hybrid: it
  starts the embedder from an `embedder` object, embeds the set's signet
  and ranks with meaning search.
- **Tests**:
  - keyword-only search and context are identical to v2.5.1 per tuning
    question (`TestEvaluationMeetsTheBaseline`);
  - vector hits filtered for removal, a stale hash and scope;
  - the 150 ms fallback and the hard deadline;
  - the newer decision kept first through fusion when meaning search
    prefers the older (also in the plain-build step);
  - fusion and the packing limits.

**Acceptance 2's results** (public set against `baseline-2.5.1.json`; the
held-out split computed once, on this frozen ranking):

| Set | Keyword-only (no embedder) | Hybrid, rules gate, real model |
| --- | --- | --- |
| `cases.tune` | identical | hook top-1 737 (723), search top-3 83 (82); rest equal |
| `cases.held_out` | identical | hook top-1 999 (980), top-3 1086 (1070); search top-1 35 (33), top-3 40 (39) |
| `short` | identical | hook top-1 35 (34), top-3 37 (36) |
| `generic_guard` | identical | hook top-1 6 (4) |
| `either_or_choice` | identical | hook top-3 27 (26) |
| `newer_decisions`, `older_only` | identical | equal (newer first 6 of 6) |
| every other set, incl. `no_memory` both splits | identical | equal, false injections and bytes included |

v2.5.1's figures are in brackets. No set does worse in either run.

How often the held-out split ran: keyword-only once (on e395711), and
hybrid twice, on e395711 and again on the final head after the self-review
fixes, which changed no ranking on the public set: both hybrid runs agree
question for question, with 0 queries falling back to keyword-only
(`meaning_fallbacks`). No constant or prompt was chosen after any held-out
run; the constants were fixed on the tuning split (commit 77f8bdd) before
the first. The per-question hybrid report (every question whose result
differs from v2.5.1's) is posted on the PR. The held-out reading carries
two #232 tuning prompts the overlap guard lists
as known exceptions (`short`: "Phone number in my signature?", 0.60;
`filler_short`: "Which VLAN is the thermostat on?", 0.50), which v2.5.1's
calibration tuned on too.

### PR 4b: the fitted gate and its second stage (as built)

- **`internal/retrieval`**: the fitted gate's arithmetic (`Signals`,
  `FittedGate` with `Score`, `Decide` and `Validate`), a deterministic
  `Fit` (logistic regression by batch gradient descent, with the
  threshold kept to a false-injection cap), `Curve`, and the shipped
  parameters `fitted-gate.json`.
- **`internal/memory`**: `Packet.Unfound` (the share of a query's topical
  terms in no record) and `RecallableRecordsAll`.
- **`internal/embedder`**: `NewJudgeSupervisor` (the same supervision, in
  `state_dir/judge`, chat completions) and `Client.Judge`.
- **`internal/server`**: the `gate` configuration (off by default,
  refused for another model), `fittedGate` with its second stage, meaning
  search's cosines (`rankByMeaningScored`), the `Gate` interface taking one
  input, `memory_context` on the configured gate, and the evaluation's
  fitted engine and `PromptSignals`.
- **`mandalore eval`**: `--gate rules|fitted` and `--second-stage FILE`;
  the report's `gate_version` names the gate.
- **The fitting run** (`TestFitGate`, opt-in, real model): 1087 tuning
  prompts with a meaning ranking (1000 with answers, 87 without; 11 left
  to the rules), the cap the rules gate's 5 false injections on them.
- **Measured** with the real model on the tuning split, rules gate
  against fitted (hook top-1): `cases.tune` 737 → 685, `filler_short`
  18 → 10, `short` 35 → 33, `named_guard` 8 → 7, `either_or_limit` 0 → 5,
  the rest equal; false injections `generic_two_word` 0 → 3,
  `no_memory.tune` 3 → 1, `collisions` 2 → 1. The fitted gate stays off;
  its adoption is the 3.0.0 acceptance decision on the private run.
- **The rules gate is unchanged**: with the real model, this build's
  rules-gate run equals `main`'s question by question on all 1118 tuning
  questions (context, search and bytes).
- **Deviations** (in the retrieval note's build decisions): which records
  a passing prompt gets; no either-or leads (except where it falls back to
  the rules, which it then follows in full); without a second stage the
  threshold decides a score in the band; the curve over thresholds from
  the fitting run rather than the report.
- **Self-review fixes**: the fallback to the rules keeps their either-or
  leads; the second stage's question is cut to its slot (a long record was
  always a no); the deadline holds against a judge that ignores its
  context; the server's gate wiring is tested from a configuration; the
  report names the second stage's model; the judge's socket path is
  checked on its own; products in the score and fit are rounded, so a fit
  is the same on every platform.

### PR 5: the 3.0 tools beside the 2.x tools (as built)

- **`internal/server/tools3.go`**: `search`, `get`, `bounty_list`,
  `bounty_prime`, `memory_save`, `journal_add` and `bounty_save`, listed
  by grant and refused by grant on the call path.
  - `search`: hybrid records (4a's `hybridSearch`; a meaning-only hit
    shown from `RecallableRecords`), 2.x's conflicts apart, within
    `budget_bytes`; `in: ["journal"]` through 2.x's journal search; one
    scope, signet-wide when omitted.
  - `get`: `item_ids` gives the type; records return `HistoryPage` and
    `VisibilityHistory`, journal entries the entry; an ID two items share
    asks for `type`.
  - `bounty_list` and `bounty_prime` serve 2.x's `memory_scopes` and
    `memory_prime`.
  - `memory_save`, `journal_add` and `bounty_save` use 2.x's idempotent
    writes with typed IDs and no transport session.
- **`memory_context`**: `session-start`, `pre-compact`, `shape`, `bounty`
  and `creed_version`; a 2.x hook body still gets 2.x's output.
- **`internal/memory`**: `Service.Typed` (`rec-`/`rev-` IDs),
  `ItemTypes`, `JournalEntry`, `HitOf`; `RecallableRecords` returns the
  revision.
- **Deviations** (in the MCP-surface note's build decisions): typed IDs
  for records and revisions only; `search` one scope at a time, journal
  through 2.x's search; `get` for records and journal entries;
  `pre-compact`'s output; `request_id` on `memory_withdraw` and
  `memory_restore` from PR 6b.
- **Tests** (`tools3_test.go`): grants; `memory_save`'s typed IDs, no
  transport session, idempotent retry, changed retry, stale correction
  and limits; `get` including a shared ID; `search` for records and the
  journal and an unindexed class; `memory_context`'s inputs; acceptance
  1's table, one row per 2.x memory tool.
- **From the fresh-context self-review**: `get` pages revisions and
  visibility decisions from separate offsets (one shared offset failed
  past the first page) and fits a page to 32 KiB; `pre-compact` answers
  in text by default and doesn't use up the session's scope list; a
  `request_id` reused across a 2.x tool and its 3.0 replacement is a
  conflict; `search` refuses another signet's scope; `query` and `id`
  have schema length caps; 3.0 writes notify the backup once.
- **#304 review's low, carried here**: a scoped meaning search took the
  200 nearest pieces across the whole signet before its scope filter, so a
  small bounty in a large signet could get no meaning hits. The matrix now
  keeps each vector's scope and filters before ranking
  (`Matrix.Search(q, k, allow)`); `TestMeaningSearchKeepsToASmallScope`
  fails without the filter.
- **Docs**: `docs/interface.md` (the 3.0 tools), the MCP-surface note.

### PR 6a: the Creed and observations (as built)

The lead split PR 6 in two: the Creed and observations here, the removal
of the 2.x tools in 6b, so neither review carries the other.

- **New package `internal/creed`**: the Creed as Markdown compiled into
  the binary (`creed.md`), `Version` 1 and `Revision` 1, the duties as Go
  values emitted as the JSON block, the instructions, and the list of
  tools the Creed names. Five duties: `session-start`, `prompt`,
  `decision`, `pre-compact`, `work-outcome`.
- **`internal/server/creed.go`**: `creed_get`; the resource
  `mandalore://creed`; observation counting per installation (its
  installation, else its client ID), signet, UTC day, tool and event, with
  errors, flushed once a minute and at shutdown, a failed flush keeping
  its counts; the reported `creed_version` and last Creed read in
  `installation_fit`; `signet_status`; the session-start lines, placed
  after the context's header line. The server instructions come from the
  Creed; the 2.x instructions are gone.
- **Owner page**: `GET /creed` behind the owner session, under the
  existing page policy: the Creed text, then per installation and signet
  the reported Creed version, calls, errors and duties seen over 14 days.
- **Already on `main`** from #283: the two tables and the daily task that
  deletes observation rows older than 90 days (now tested).
- **Deviations** (in the Creed note's build decisions): foundling tools
  served outside the Creed until build 5; a duty counts as seen from its
  call (a 2.x `start` hook counts for `session-start`); the daily pointer
  and recovered lines kept in memory, so a restart can repeat or drop one;
  unknown tool names count as `other`; `signet_status`'s `backup` is the
  receipt's single state.
- **Tests** (`creed_test.go` in both packages): the Creed names every
  tool it lists and every duty's call; every Creed tool is served and every
  served tool outside the 2.x and foundling sets is in the Creed;
  `creed_get` and the resource agree and record the read; counts by tool,
  event and error, a sentinel scan of every `server.db` table, a failed
  flush keeping its counts, the flush loop, the 90-day prune;
  `signet_status` (this signet's checks only, embedder `off`, the
  caller's duties and Creed version, another installation's counts
  apart); the session-start lines (failing, warnings, recovered once,
  Creed change, the daily pointer across a day); `/creed` refused without
  an owner session, escaped, `GET` only; acceptance 3 and 4 below.
- **Acceptance 3** (`TestHarnessFittedFromTheCreedAlone`): an OAuth
  installation over Streamable HTTP reads the instructions, calls
  `creed_get`, and from the duties JSON alone runs session start, names
  and primes a bounty, saves a decision, gets context on a prompt that
  holds it, reads it back with `get` and `search`, runs pre-compact and
  adds a journal entry; `signet_status` then shows it fitted to the
  current Creed with every duty seen.
- **Acceptance 4** (`TestEveryToolAnswersWithTheEmbedderDown`): with the
  configured embedder down, every served tool (the 2.x ones included
  until 6b) answers, the test failing if a served tool has no call, and
  `signet_status` reports the embedder `down` and search keyword-only.
- **Docs**: `docs/interface.md`, `docs/server.md` (the Creed and
  observations), the Creed note, and `docs/repository.md` (`/creed` joins
  the firewall allowlist at the 3.0.0 rollout).

### PR 6b: removal of the 2.x memory tools (as built)

- **Removal**: the 9 2.x memory tools 3.0 replaced leave the served list, their
  descriptions and dispatch; `memory_move`, `memory_withdraw` and
  `memory_restore` stay under their names as 3.0 tools. The foundling
  tools and their `api` catalog stay, and so do the local CLI's memory
  commands and the memory half of the `api` catalog they use (see the
  deviations).
- **Tests moved**: every server test that drove a removed tool drives the
  3.0 tool that does its job, asserting the same behaviour; none is
  weakened or dropped. The PR lists any assertion that can't carry over
  and why.
- **`request_id`** required on `memory_withdraw` and `memory_restore`,
  idempotent as on the other writes.
- **Acceptance 1**: the table test checks each 2.x name is no longer
  listed or callable and each row passes on 3.0 tools alone (withdraw,
  restore and move included); acceptance 4's test drops its 2.x rows.
- **Closes the 4a deviation**: with `memory_recall` gone, no MCP tool
  ranks the 2.x way; the CLI's local reads keep it (see the deviations).
- **`internal/memory`**: `ChangeVisibilityIdempotent`, the visibility
  decision under a `request_id`, its receipt stored in the `requests` row
  that commits with the event (signet.db only).
- **Messages**: error text shared with the CLI names no tool ("the
  record's history", "the list of scopes"), since the CLI keeps its 2.x
  commands; schema text names the MCP tool in parentheses (review round 1); `memory_context`'s conflict line says
  "inspect it with get". The no-move golden test (#250) maps that one line
  back to 2.2.0's wording before comparing; every other byte stays pinned.
- **Tests moved** (each asserting the same behaviour through the 3.0 tool):
  `authorship_test.go`, `context_sessions_test.go`, `context_test.go`,
  `creed_test.go`, `embedding_test.go`, `migrated_test.go`,
  `moves_test.go`, `nomove_golden_test.go`, `oauth_installation_test.go`,
  `oauth_test.go`, `remember_input_test.go`, `server_test.go`,
  `tools3_test.go`, `topics_test.go`, and the server half of
  `cmd/mandalore/process_test.go`.
- **Assertions that couldn't carry over** (the MCP-surface note's PR 5
  decision that 3.0 writes record no transport session): #249's tests that a
  write records the connection's session ID
  (`TestWritesRecordTheTransportSession`, the valid-header cases and the
  restart case of `TestSessionHeaderIsBoundedAndNeverFailsAWrite`) now
  assert the 3.0 behaviour: the write succeeds and records none, device and
  harness are recorded, and reads return the authorship. Recording a
  session stays proven end to end where it still happens, on a foundling
  promotion (still a 2.x tool) in `TestLegacyFoundlingsReadFromConfiguredRoots`:
  a promotion over a real connection on the initialize path records the
  issued ID, and after a restart a raw request with that ID records it too
  (the restart assertion carried over). The test fails if the tool handler
  passes empty headers (review round 1). Which headers name a session,
  including a 128-byte ID with no protocol header, is
  `TestTransportSessionNeedsASessionProtocol`'s.
  `TestTwoXAndThreeZeroWritesStayApart` makes its 2.x write through the
  memory library with client c1's own authorship and key, as a pre-upgrade
  write, so only the generation differs (it fails without the `@3.0`
  digest suffix, as does the new `TestTypedWritesAreAnotherGeneration`).
- **New tests**: `TestWithdrawAndRestoreTakeARequestID` (retry, changed
  retry, no `request_id`, the withdraw's key on restore, one decision
  stored, restore found again) and, in `internal/memory`,
  `TestChangeVisibilityIdempotent` (the same, plus a save's key on a
  withdraw and the withdraw's key on a save) and
  `TestTypedWritesAreAnotherGeneration`; `TestFailedVisibilityLeavesNoReceipt`
  forces the decision's insert to fail after its receipt is written and
  finds neither (review round 1).
- **A timing fix**: `TestModelVersionChangeReindexes` failed once under
  load. The new server's own first index upkeep could drop the old vectors
  once the new ones were complete, before the test checked they were kept;
  the fake model now holds its first request, so the check runs while the
  new vectors are incomplete.
- **Docs**: `docs/interface.md`, `docs/server.md` (the tools section for
  3.0) and `docs/foundlings.md`; the MCP-surface note's PR 6b build
  decisions.

### PR 7: the droid contract, proposals and `tidy` (as built)

As planned below, with the build decisions in the droid note (what
`tidy` applies, one action per record, limit handling, `proposal_decide`
without a `request_id`, the trigger's saved scope) and the Creed's
version 2. Also built: `internal/memory`'s `Batch` (one transaction, one
write time, for a report or a decision), `Authorship.JobID` for
`writes.job_id`, installation roles in `server clients list`, and the
droid's backlog in `signet_status`. Tests: `internal/droid` (queue,
leases, the third-lease failure, every report check, decisions, lapses,
the open limit, revert) and the server's end-to-end tidy, refusals
(raw `tools/call` and the call path, leased and not) and role change
over OAuth through the cached handler. Self-review fixes: repeats keyed
on the action, not its wording, and open ones counted; the role failing
closed; the incremental tidy scan outside the lock; counts from job
outcomes; read errors no longer lapse proposals; a proposed revision's
text checked at report; storage errors kept apart from input errors;
partial limits defaulted; `upkeep revert` refusing an unknown job and
recognising an earlier run; new tests for a report failing partway, the
trigger, and repeats reworded.


- **`cmd/mandalore` and `internal/server/oauth_*`**: `mandalore server
  clients role --installation ID --role droid|agent`, stored in the
  existing `installations.role`; the per-installation handler cache key
  includes the role, so a role change takes effect on the next request.
- **New package `internal/droid`**: job queue on `droid_jobs` (queued,
  leased, done, failed, expired), 20-minute leases, failed after three
  unreported leases, one job per droid; report checks (action allowed for
  the job type, limits, heads current, never-applied kinds converted to
  proposals); applying a report in one transaction with `writes.job_id`
  and change reason `upkeep: <type>`; proposals (open, accepted, declined,
  lapsed), lapse on changed targets, no repeat of a declined action on the
  same heads; per-bounty daily and per-signet open-proposal limits from
  config within hard maximums.
- **`internal/server`**: `droid_claim` and `droid_report`, listed and
  callable only for a droid installation with a read-write grant; for a
  droid installation, the ordinary write tools and `proposal_decide` are
  neither listed nor callable (the call path refuses them with
  `access.denied`, checked from the installation's current role, not
  only from the listing); `proposal_decide` (read-write, agents only;
  accept applies the action as a write by the calling agent with the
  proposal ID in the change reason);
  `bounty_prime` lists open proposals; session-start context adds the
  proposal lines. The Creed gains its `proposals` duty and droid section
  and raises `creed_version`.
- **`internal/server/upkeep.go`**: the `tidy` trigger (a bounty with new
  records since its last tidy, at most daily).
- **`cmd/mandalore`**: `mandalore upkeep revert JOB`.
- **Docs**: the droid note, `docs/server.md`.

### PR 8: the remaining jobs and the note (as built)

As planned below, with the build decisions in the droid note: each job's
actions (`state`, `file`, `describe`, `probe`, and the proposal kinds
`file` and `note`), the triggers as one incremental scan, the health
warning for jobs unclaimed 3 days, and `eval --signet`'s sets. Also built:
`memory.Batch`'s `Move` and `NameScope`. Tests: each job in
`internal/droid` (applied, proposed, stale, refused), the triggers, the
three jobs over MCP by a droid installation (acceptance 5 with PR 7's
tidy), and `eval --signet` on a synthetic signet (figures only, the signet
unchanged, the worktree refused). The note's open questions record what
build 2 settled.


- **`internal/droid` and `internal/server/upkeep.go`**: `bounty-upkeep`
  (five or more journal entries since the state record changed;
  `state`, `file`, `describe`), `organisation-audit` (weekly; proposes
  only), `probe-questions` (records without probes; `probe` into
  `probe_questions`); health checks for jobs unclaimed 3 days and failed
  jobs.
- **`cmd/mandalore`**: `mandalore eval --signet DATABASE --out DIR`,
  which runs a signet's own probes through retrieval and the gate and
  writes the same report format; it refuses a worktree directory like the
  public run.
- **Docs**: the note's open questions this build settled; this plan's
  as-built deviation list.

### Every PR

`docs/design/3.0/` for deviations and settled questions; `NOTICE` for
any new dependency; `docs/development.md` and `docs/repository.md` for new
commands and lessons. No `VERSION`, `plugin.json`, `plugins/` or
`.claude-plugin/` change. No change to backup restore code
(`internal/backup` restore and drill), which #294 may be changing beside
this build.

## Order of work

1. PR 1 (this one): plan commit alone, draft PR, plan review. Then the
   index writes in the engine, the backfill, and keyword search, with the
   measurement against 2.x's ranking.
2. PR 2 once PR 1 is in review: the evaluation library and command, the
   baseline script and file, the new either-or prompts.
3. PR 3 after PR 1 merges (it queues from the index): the fake embedder
   first, then supervisor, client, worker and matrix, then health.
4. PR 4a after PRs 2 and 3 merge: the gate interface with the rules gate
   unchanged (the evaluation must not move), then fusion, then the
   real-model run and the held-out computation. PR 4b (the fitted gate and
   second stage, off by default) after 4a, beside PR 5.
5. PR 5 after PR 4a merges (the tools serve 4a's ranking).
6. PR 6a after PR 5 merges, then PR 6b; PR 4b after 6b, or beside 6b's
   review (it blocks nothing).
7. PR 7 after PR 6b merges (the Creed gains a duty); PR 8 after PR 7.

Each PR branches from current `main`, has its own code review (budget
3), and `main` is merged in rather than rebased, so reviewed SHAs stay
valid. The next PR starts while the previous one is in review where its
dependencies allow.

## Risks

- **Ranking regresses against 2.5.1.** FTS5's BM25 is not 2.x's lexical
  scorer, and a keyword-only fallback that ranks worse than 2.x would
  break the note's promise of "2.x-quality memory or nothing". Contained
  by measuring FTS5 against 2.x per set in PR 1 before anything serves it,
  the per-set baseline check in `bin/ci` from PR 2, and moving the rules
  gate unchanged in meaning. If FTS5 alone loses on a set, the keyword
  list re-scores FTS5's candidates with 2.x's lexical scorer, a deviation
  recorded in the note.
- **A per-prompt lookup slower than 300 ms p95.** The query now needs an
  embedding from another process. Contained by a sub-deadline for the
  vector half, after which the prompt uses keyword alone, a hard deadline
  for the whole lookup, the worker yielding to lookups, and the existing
  warm-path p95 assertion in `bin/ci`, now with the fake embedder in the
  path.
- **The supervised process** (security pass):
  - an operator-supplied binary runs as a child: fixed arguments, no
    shell, no config-supplied flags, and the model file's hash checked
    before every start;
  - another local process could take the address or call the embedder:
    it listens only on a Unix socket in a 0700 directory the server owns,
    so no other user can connect and no process can bind the path first;
    the per-start key is in the child's environment, not its argv, so `ps`
    doesn't show it, and a request without it is refused;
  - the `endpoint` option can't name a remote or hosted service: only
    loopback hosts and Unix sockets are accepted, and redirects aren't
    followed;
  - a hostile or broken embedder answer: vectors are length- and
    finiteness-checked, bodies size-capped, and a bad answer means
    keyword-only, never a failed tool call;
  - a crash loop: restart backoff is capped, and the health check warns
    after 5 minutes down;
  - children outliving the server or a test: stopped by exact PID, and
    tests assert no child remains.
- **New MCP surface** (security pass): read grants see and can call no
  write tool; the droid tools are listed and callable only for a droid
  installation; `get` and `search` never return withdrawn or superseded
  content as current; every input keeps 2.x's byte limits and strict
  decoding; idempotent retries return the original receipt and a changed
  input under the same `request_id` gets `request.conflict`.
- **The droid** (security pass): it can't change adopted items,
  decisions, preferences or `user-direction` records, or withdraw
  anything; those arrive as proposals. This holds whatever the droid
  does: its installation can call no ordinary write tool and not
  `proposal_decide`, so its only write is `droid_report`, and it can't
  accept its own proposal. Limits are checked over the whole
  report before anything applies; a stale action is dropped and counted.
  Every applied fix carries the job ID and is revertable as a job.
- **Privacy.** Observations hold counts by tool and event only; tests
  call every tool with planted sentinel strings in every argument and
  scan `server.db` and logs for them. Health lines and `signet_status`
  carry no signet content. Evaluation output can't be written inside any
  Git worktree, including forks and copies without this remote; no
  private set, result or figure enters it.
  All fixtures are synthetic.
- **`/creed` is a new public HTTP path.** Owner-session only and inert
  rendering; the 3.0.0 release notes add it to the firewall allowlist
  (recorded in `docs/repository.md`).
- **Live 2.x installs.** The plugin and marketplace on `main` are not
  touched (#229). Each PR's validation shows `git diff --stat
  origin/main -- plugins .claude-plugin` is empty. No live server, signet
  or backup destination is touched; no model service is called by CI.
- **Hosted downloads in tests.** None in `bin/ci`. The opt-in
  real-model script pins the file by SHA-256 and refuses any other.
- **Size.** Eight PRs over weeks. Each is mergeable alone; if the build
  stops after PR 4a the per-prompt context runs on the new ranking, and if it stops
  after PR 6b the droid moves into build 3 as `13-build-plan.md` allows.

## Proof

- **PR 1**: index rows after each write kind (save, correct, conflict,
  withdraw, restore, move, journal) equal a fresh backfill; a write whose
  transaction fails leaves no index change; a withdrawn or superseded
  revision is never a keyword hit; identifiers match exactly, not by stem;
  a migrated and an imported synthetic signet come out searchable; index,
  delete, `VACUUM INTO`, open the copy, and the hits are correct; the
  per-set comparison of FTS5 and 2.x ranking (the evaluation test with
  and without `MANDALORE_EVAL_RANKER=fts5`) in the PR.
- **PR 2**: `mandalore eval` on the public set writes both files with
  every field the note lists; refuses a directory inside a Git worktree
  (and a subdirectory of one) in each of these cases: a clone of this
  repository, a fork-like clone whose remote points elsewhere, a clone
  with its remote renamed, a worktree with no remote, a symlink from
  outside into a worktree, and a bare repository; also refuses an
  existing non-empty directory and a malformed corrections line;
  applies and lists corrections; the
  baseline file regenerates byte-identically from `bin/eval-baseline`,
  which edits no v2.5.1 file (its worktree's `git status` shows only the
  copied set file as changed; the harness files are new);
  `bin/ci` fails when a tuning set falls below the baseline (shown with a
  deliberately weakened ranking in a test).
- **PR 3**: with the fake embedder: start, health, embed, crash and
  restart with backoff, hang past the deadline, wrong vector length, wrong
  model hash refused before start, no child left after stop; a build that
  doesn't listen on the socket refused with the pinned build named; a file
  that isn't a socket at the socket path refused; an over-long socket path
  refused at validation; the Unix socket's directory is mode 0700; the key
  is in the child's environment and absent from its argv, and the child's
  environment holds nothing else of the server's; a request without the
  key refused; a host name resolving anywhere but loopback refused; an `endpoint` with a non-loopback
  host, another scheme or userinfo is refused at start, and a redirecting
  endpoint is not followed; with no embedder configured the check is `ok`
  and says keyword-only; the worker
  waits while a lookup is pending (a test hook, not a sleep); a model
  version change re-indexes, keeping the old vectors until the new cover
  every piece; a damaged index is rebuilt by the upkeep task; saves and all
  22 2.x tools work with the embedder absent; the health check goes `warn`
  after 5 minutes down (fake clock). Opt-in real-model smoke run, its
  output in the PR.
- **PR 4a (acceptance 2) and 4b**: the rules gate gives identical decisions to
  2.x's on the whole public set with the embedder absent; every tuning set
  meets or beats the baseline in `bin/ci`; the held-out split computed
  once, in the PR; the real-model hybrid run, rules gate, per set and per
  question, in the PR; if a held-out set loses, the procedure in
  "Acceptance 2: sets, baseline and rules"; the fitted gate and second
  stage are off unless
  configured, and a second-stage timeout counts as no; the p95 assertion
  holds with the fake embedder.
- **PR 5**: per tool: read grant refusals, schema limits, idempotent
  retry and `request.conflict`, stale heads, typed IDs and no transport
  session on new writes, `get` ambiguity, `memory_context` with each
  event and shape (a 2.x hook body with `start` and no `shape` gets 2.x's
  output); one test per acceptance-1 row driving the job through the new
  tool.
- **PR 6a (acceptances 3, 4) and PR 6b (acceptance 1)**:
  - the mapping table as a table test: for each 2.x memory tool, the 3.0
    tool that does its job, and the 2.x name is no longer listed;
  - the foundling tool tests unchanged and passing;
  - a scripted harness given only the server instructions and
    `creed_get`'s duties JSON, wiring each duty mechanically: primes a
    bounty, gets context on a prompt, saves a decision, reads it back
    with `search` and `get`. It runs over the real Streamable HTTP MCP
    transport with an OAuth installation, as the server tests' `connect`
    helper does, not by calling handlers; the Go SDK client opens with
    `server/discover`, so the test also covers that path;
  - with the embedder stopped, every served tool answers and
    `signet_status` reports the embedder check;
  - observations hold counts only (the sentinel scan); 90-day prune;
    instructions under 600 bytes; the Creed change line and the once-a-day
    line for an unversioned harness; `/creed` refused without an owner
    session.
- **PR 7 (acceptance 5, part)**: on a synthetic signet, a droid
  installation claims `tidy`, reads with `get` and `search`, reports a
  revision (applied, labelled, with the job ID) and a withdrawal (arrives
  as a proposal, not applied); `proposal_decide` accepts and declines;
  a lapsed proposal; lease expiry and the third-lease failure; limits;
  a non-droid installation neither sees nor can call the droid tools;
  a droid installation calling each ordinary write tool (`memory_save`
  on a decision and on a fact, `memory_withdraw`, `memory_restore`,
  `memory_move`, `journal_add`, `bounty_save`, both foundling
  promotions) and `proposal_decide` on its own proposal is refused on
  the call path with `access.denied`, with a raw `tools/call` that
  bypasses the listing, leased and not leased; an installation whose role
  changes from agent to droid (and back) is refused (and allowed) on its
  next request through the cached handler;
  `mandalore upkeep revert` restores the previous content.
- **PR 8 (acceptance 5)**: the other three jobs end to end on the same
  synthetic signet; `organisation-audit` applies nothing; `eval
  --signet` reports hits and false injections from probes.
- **Every PR**: `bin/ci` with `CLAUDE_CONFIG_DIR` unset, `bin/sdlc
  check`, `govulncheck`, `GOFLAGS=-count=1` on receipt commands, and the
  empty plugin diff.

## Rollback

Nothing is released, so rollback is a revert on `main`. Each PR can be
reverted alone, in reverse order. The index, vectors and queue are derived
tables, rebuilt from history, so reverting the code that fills them loses
nothing. A schema step added by any PR is recorded with its rollback note:
an older binary refuses a newer `user_version`, and going back means the
`VACUUM INTO` snapshot taken before the upgrade. Rows the 3.0 tools write
(typed IDs, `job_id`, proposals) fit the schema build 1 created, so an
earlier `main` still opens the signet. The 3.0.0 cutover makes undoing
harder, and this build doesn't run it.
