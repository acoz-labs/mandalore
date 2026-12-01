# Plan: Mandalore 3.0 build 2 — MCP surface, the Creed, hybrid retrieval and the droid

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

The issue is XL, so it ships as **eight PRs**, each `Refs #296`, each
reviewable alone. After every merge `main` builds, `bin/ci` passes, and the
9 2.x foundling tools pass their tests unchanged. Until PR 6 the 13 2.x
memory tools keep working too: PRs 1–4 change what sits under them, PR 5
adds the 3.0 tools beside them, and PR 6 removes them. This PR (PR 1)
carries the plan; later PRs update this file when course changes.

| PR | Contains | Proves |
| --- | --- | --- |
| 1 | This plan; the search index: `search_items`, `search_fts` and `item_ids` kept in the write's own transaction for records and journal entries; a backfill for migrated and imported signets; FTS5 keyword search with 2.x's column weights and the exact-identifier check, as a library nothing serves yet | The index never lags a write (supersede, withdraw, restore, move); a backfill equals the incremental index; FTS5's keyword ranking measured against 2.x's per evaluation set |
| 2 | The evaluation report format: `mandalore eval` writing `summary.json` and `questions.jsonl`, refusing an output directory inside a Git worktree of this repository, `--corrections`; v2.5.1's per-set results committed as the baseline; dozens of either-or prompts added to the tuning split; `bin/ci` compares every tuning set with the baseline | The report-format and tuning-data scope; the yardstick for acceptance 2 |
| 3 | The embedder: configuration, the supervised `llama-server` (hash check, loopback, health check, restart with backoff) or a named compatible local endpoint; `embeddings` and `embed_queue`; one background worker that yields to prompt lookups; the in-memory vector matrix; model-version re-index; the embedder health check; a fake embedder for tests; an opt-in real-model run pinned by hash | The embedder scope; saves and the 2.x tools keep working with the embedder absent, slow or crashing |
| 4 | Hybrid ranking and the gate: fusion and the soft weights; the gate interface with the rules gate as default; the fitted gate and its second stage behind configuration, off; the per-prompt deadline and keyword-only fallback; per-prompt packing for the new classes; the 2.x `memory_recall` and `memory_context` switched onto it | Acceptance 2: keyword-only in `bin/ci` on every tuning set, and hybrid in the real-model run, both per question; the held-out split computed once on this frozen ranking |
| 5 | The 3.0 tools beside the 2.x ones: `memory_context` (new events, `shape`, `creed_version`), `search`, `get`, `bounty_list`, `bounty_prime`, `memory_save` (with `derived_from`), `memory_withdraw`, `memory_restore`, `memory_move`, `journal_add`, `bounty_save`; new writes get typed IDs (`rec-`, `rev-`, …) and no transport session | Each new tool's contract, including grants, idempotent retries and stale heads; the replacement rows of acceptance 1 |
| 6 | The Creed and client observations: the Creed text, `creed_version` and `revision`, server instructions under 600 bytes, `creed_get`, the `mandalore://creed` resource and the `/creed` owner page; `client_observations` and `installation_fit`; `signet_status`; session-start lines for failing checks, recovery and a changed Creed; the 13 2.x memory tools removed | Acceptance 1 (the mapping table, a test per row), 3 (a harness fitted only from the Creed) and 4 (every tool answers with the embedder stopped) |
| 7 | The droid contract and proposals: marking an installation as the droid, `droid_claim`, `droid_report`, leases, limits, the report checks, `writes.job_id`, `proposals`, `proposal_decide`, proposals in `bounty_prime` and session-start context, `mandalore upkeep revert`, and the `tidy` job with its trigger | Part of acceptance 5: `tidy` end to end; a withdrawal arrives as a proposal and is never applied |
| 8 | The `bounty-upkeep`, `organisation-audit` and `probe-questions` jobs and their triggers; the droid health checks; `mandalore eval --signet`; the note's open questions this build settled | Acceptance 5 complete |

Acceptance items, by the PR that proves them:

| # | Acceptance item | Proved by |
| --- | --- | --- |
| 1 | Every 2.x memory tool's job reachable through the new surface, a test per row; the 9 foundling tools still pass | PR 5 writes a test per row against the new tool; PR 6 adds the table test that removes the 2.x tools. Every PR runs the foundling tool tests unchanged |
| 2 | The public evaluation, rules gate, meets or beats 2.5.1 on every set, per question | PR 2 sets the baseline and the per-question report; PR 4 proves it (tuning sets in `bin/ci`, held-out once, hybrid in the real-model run); every later PR keeps the tuning check green |
| 3 | A harness configured only from the Creed passes a scripted session | PR 6 |
| 4 | With the embedder stopped every tool answers, keyword-only, and `signet_status` says so | PR 3 (the 2.x tools), PR 4 (ranking), PR 6 (every 3.0 tool and `signet_status`) |
| 5 | The droid claims, performs and reports each of the four jobs on a synthetic signet; a withdrawal arrives as a proposal | PR 7 (`tidy`, withdrawal as proposal), PR 8 (the other three) |
| 6 | The lead hands over the merged commit and local commands for the private run | Not a PR deliverable: PR 3 and PR 4 document the commands in `docs/development.md` that the lead hands over |
| 7 | Merged after review; no tag, release or deploy | Every PR |

### Deviations from the note, known now

Each is written into the note by the PR that makes it.

- **Only served tools are in the Creed** (PR 6). `puck_save`,
  `puck_render`, `todo_save`, `attachment_save` and `chaincode_capture`
  arrive with builds 3 and 4, so build 2's Creed has no `show` or `cite`
  duty. Each later build adds its duties and raises `creed_version`.
- **`memory_save` takes `derived_from` but not yet `cites` or `puck`**
  (PR 5). Chain codes and pucks have no rows until builds 4 and 3; each
  build adds its input.
- **`search`'s `in` lists only `record`, `journal` and `adopted`** (PR 5).
  Each later build adds its class to the schema when it fills
  `search_items` with it, rather than accepting a class that can only
  return nothing. Adopted items are searchable from migrated rows and test
  fixtures; their syncs arrive with build 5.
- **The droid's `label` action is refused in build 2** (PR 7). Only
  `findability` uses it, and that job lands with builds 3 and 4.
- **Observation counts are flushed to `server.db` once a minute and at
  shutdown** (PR 6), not on every call: every `server.db` write is shipped
  by its backup stream, and a write per prompt would keep it busy. A crash
  loses at most a minute of counts, which only feed fitting hints.
- **The second stage has no chosen model** (PR 4). It is built against the
  same supervision and an OpenAI-compatible local endpoint, tested with a
  fake, and stays off. Which model, and whether it meets 150 ms, is the
  note's open question for 3.0.0 acceptance.

## Files that change

### PR 1: the search index

- **New package `internal/retrieval`**: the derived-index code.
  `IndexRecord`, `IndexJournal` and `Unindex` write `search_items` (and,
  through its triggers or explicit statements, `search_fts`) inside the
  caller's `*signetdb.Tx`; `Backfill` rebuilds the index of a signet from
  history; `Keyword` runs FTS5 BM25 with weights identifiers 8, summary 4,
  body 1, label 2, plus the exact-token check on identifiers, and returns
  the top 50 visible current items in the caller's scopes.
- **`internal/memory/sqlite.go` and the engine's write paths**: each
  write that creates, supersedes, withdraws, restores or moves a record,
  and each journal append, updates the index in the same transaction.
  Only current visible heads are indexed; a conflict indexes every visible
  head.
- **`internal/signetdb`**: a schema step only if an index is needed (for
  example on `search_items(owner_id)`), with its rollback note; the open
  path runs `Backfill` when the index is empty and records exist, which
  covers migrated (#283 PR 3) and imported (#283 PR 7) signets.
- **`internal/migrate2x` and the import path**: no change beyond calling
  the same backfill, so their tests show a migrated and an imported
  signet come out searchable.
- **Docs**: the retrieval note's build decisions; `docs/retrieval.md`
  gains a 3.0 section.

### PR 2: evaluation report format and baseline

- **New package `internal/evaluation`**: the evaluation now in
  `internal/server/context_eval_test.go` and its calibration test moves
  here as a library that loads a set file, runs it through the server's
  retrieval and context code, and produces per-question results and a
  per-set summary (top-1 and top-3 for the hook and for search, false
  injections, injected bytes, p95 latency, the hit-against-false-injection
  curve, model version, gate version). Corrections are applied before
  scoring and listed in the summary.
- **`cmd/mandalore`**: `mandalore eval --set FILE --out DIR
  [--corrections FILE] [--held-out]`. It refuses `DIR` when `DIR` or any
  parent is inside a Git worktree whose origin is this repository, and
  refuses an existing non-empty `DIR`. It writes only `summary.json` and
  `questions.jsonl`.
- **`internal/server/testdata/context-eval.json`**: dozens of new
  synthetic either-or prompts in the tuning split (which of two options
  was chosen), each naming its answer.
- **New `internal/evaluation/testdata/baseline-2.5.1.json`**: v2.5.1's
  results per set and per question on the same public set, produced by a
  checked-in script (`bin/eval-baseline`) that runs v2.5.1's own ranking
  in a temporary worktree of the tag. The file is synthetic-only output.
- **`bin/ci`**: the evaluation test compares every tuning set with the
  baseline: no set's top-1 or top-3 below v2.5.1's, no set's false
  injections above it. The existing floors stay as they are.
- **Docs**: `docs/development.md` (how to run `mandalore eval`, the
  corrections log format, the private-run rule that results stay outside
  the repository), the retrieval note.

### PR 3: the embedder

- **New package `internal/embedder`**:
  - configuration: `binary`, `model`, `model_sha256`, or instead
    `endpoint` (a loopback URL to a compatible server); context 8192,
    last-token pooling and the query instruction prefix fixed in code;
  - the supervisor: refuses a model whose SHA-256 differs before starting;
    starts `llama-server` with fixed arguments (no shell, no extra
    arguments from config), `--host 127.0.0.1`, a port chosen at start, a
    random per-start API key; checks `/health`; restarts with backoff
    (capped); stops the child by its own PID on shutdown;
  - the client: `/v1/embeddings`, two items per request, a per-request
    deadline, vectors checked for length 1024 and finite values;
  - the worker: drains `embed_queue` by priority, checks before each
    request whether a prompt lookup is waiting and waits for it;
  - the matrix: all current vectors as one float32 matrix loaded at start
    and updated on each write; dot-product search; vectors reused only
    when model version and text hash match; a changed model version queues
    a re-index (priority 1) and search keeps the old vectors until the new
    ones cover the corpus.
- **`internal/retrieval`**: queuing an item's embedding in the index
  write's transaction.
- **`internal/server`**: start and stop the supervisor and worker with
  the server; the `embedder` health check (down 5 minutes warns) through
  `internal/serverdb/health.go`; an `upkeep` task for nightly index upkeep
  (FTS5 `optimize`, a sampled index check against history).
- **Test helper `internal/embedder/fakeembed`**: a small Go program that
  speaks `/health` and `/v1/embeddings` with deterministic vectors, and
  can be told to crash, hang or answer wrongly. Tests build it into a
  temporary directory; nothing downloads.
- **New `bin/fetch-embedder`**: opt-in, outside `bin/ci`. Downloads the
  Qwen3-Embedding-0.6B Q8_0 GGUF from a pinned revision into a cache
  directory outside the repository and refuses it unless its SHA-256
  matches the one in the script; checks a `llama-server` already on
  `PATH` or named by the operator. CI never runs it.
- **Docs**: `docs/server.md` (embedder configuration), `docs/development.md`
  (running the server and its embedder locally: what the lead hands over
  for acceptance 6), `NOTICE` for the model's Apache-2.0 licence as a
  runtime dependency the operator supplies, the retrieval and upkeep
  notes.

### PR 4: hybrid ranking and the gate

- **`internal/retrieval`**:
  - `Search`: top 50 by keyword and top 50 by vector, hard filters first,
    reciprocal rank fusion (`Σ 1/(60+rank)`), then the soft weights as
    named constants (class, bounty, kind, recency for `project-state` and
    journal, newer decision first);
  - `Gate` interface. `RulesGate` is 2.x's rules moved out of
    `internal/server/context.go` unchanged in meaning, scoring with 2.x's
    lexical scorer over the hybrid candidates. `FittedGate` (logistic over
    best cosine, its lead, keyword coverage, unmatched-term share,
    parameters stored with the model version they were fitted for) and
    `SecondStage` (top three asked of a local relevance model, 150 ms,
    timeout counts as no) exist behind configuration, off by default;
  - fallback: with no embedder, or past the vector half's sub-deadline,
    ranking is keyword alone and the gate is the rules gate.
- **`internal/server/context.go`**: packing extended per the note
  (adopted items at most a quarter and three lines, puck text one line as
  an interface, journal and others never per prompt), the hard deadline
  for the whole lookup, the in-memory per-session repeat rule kept.
- **The 2.x `memory_recall` and `memory_context`** call the new ranking,
  so the evaluation measures it before the 3.0 tools exist.
- **A fitting command** (`go test -run TestFitGate` with the real
  embedder, opt-in) that fits the gate on the tuning split only and writes
  its parameters; the committed parameters name their model version.
- **Docs**: the retrieval note (gate as built, fallback, sub-deadline),
  `docs/retrieval.md`, `docs/development.md` (the hybrid evaluation run
  and gate configuration for the private run).

### PR 5: the 3.0 tools beside the 2.x tools

- **`internal/server/tools3.go`** (new) and **`tools.go`**: the eleven
  tools with their schemas, descriptions, grants and read-only hints:
  - `search` (`query` ≤2048 bytes, `in`, `scope`, `source`, `limit`
    1–50, `budget_bytes`; empty query lists newest first for the journal);
  - `get` (`id`, optional `type`, `offset`, `limit`; a 32 KiB page; any
    record, journal entry or adopted item; `input.invalid` naming the
    types when an ID is ambiguous);
  - `bounty_list` and `bounty_prime` (2.x's scopes and prime, plus open
    proposals once PR 7 lands);
  - `memory_context` with `session-start` (and `start`), `prompt`,
    `pre-compact`, `budget_bytes`, `session`, `bounty`, `creed_version`
    and `shape` (`hook-json` default, `text`);
  - `memory_save` (2.x's record input plus `derived_from`, stored as an
    `evidence_sources` row naming source, item and hash, checked against
    the adopted item's current hash), `memory_withdraw`,
    `memory_restore`, `memory_move`, `journal_add`, `bounty_save`, each
    with `request_id` and 2.x's receipts and error codes.
- **`internal/memory`**: new writes from the 3.0 tools mint typed IDs and
  leave `transport_session` NULL; the 2.x tools keep their behaviour until
  PR 6.
- **Docs**: `docs/interface.md` (the 3.0 tools), the MCP-surface note.

### PR 6: the Creed, observations and removal of the 2.x memory tools

- **New package `internal/creed`**: the Creed as Markdown compiled into
  the binary, with `creed_version` and `revision`; the duties block also
  emitted as JSON; a test that every tool the Creed names is served and
  every served tool is in the Creed.
- **`internal/server`**: server instructions under 600 bytes (tested);
  `creed_get`; the resource `mandalore://creed`; `GET /creed` behind the
  owner session, rendered as escaped Markdown under the existing page
  policy; observation counting per installation, signet, UTC day, tool and
  event, flushed once a minute; `installation_fit`; a daily upkeep task
  deleting observation rows older than 90 days; `signet_status` (health
  checks with state and message, backup, adoption sources and last sync,
  embedder state, upkeep backlog, and the caller's observed duties, Creed
  version and error counts); session-start lines (one per failing check,
  one summary line for warnings, one-time recovered lines, the Creed
  change line, once a day per installation for a harness that sends no
  version).
- **Removal**: the 13 2.x memory tools leave the served list, their
  descriptions and dispatch; the 2.x server tests that drove them move to
  the 3.0 tools. The foundling tools and their `api` catalog stay.
- **Owner page**: per-installation observations on the existing owner
  pages.
- **Docs**: `docs/interface.md`, `docs/server.md`, the Creed and
  MCP-surface notes; `docs/repository.md` gains the rule that `/creed` is
  a new public path for the 3.0.0 release notes' firewall step.

### PR 7: the droid contract, proposals and `tidy`

- **`cmd/mandalore` and `internal/server/oauth_*`**: `mandalore server
  clients role --installation ID --role droid|agent`, stored in the
  existing `installations.role`; the per-installation handler cache key
  includes the role.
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
  callable only for a droid installation with a read-write grant;
  `proposal_decide` (read-write; accept applies the action as a write by
  the calling agent with the proposal ID in the change reason);
  `bounty_prime` lists open proposals; session-start context adds the
  proposal lines. The Creed gains its `proposals` duty and droid section
  and raises `creed_version`.
- **`internal/server/upkeep.go`**: the `tidy` trigger (a bounty with new
  records since its last tidy, at most daily).
- **`cmd/mandalore`**: `mandalore upkeep revert JOB`.
- **Docs**: the droid note, `docs/server.md`.

### PR 8: the remaining jobs and the note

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
4. PR 4 after PRs 2 and 3 merge: the gate interface with the rules gate
   moved unchanged (the evaluation must not move), then fusion, then the
   fitted gate and second stage behind configuration, then the real-model
   run and the held-out computation.
5. PR 5 after PR 4 merges (the tools serve PR 4's ranking).
6. PR 6 after PR 5 merges.
7. PR 7 after PR 6 merges (the Creed gains a duty); PR 8 after PR 7.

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
  - another local process could take the port or call the embedder: it
    binds loopback only, a start whose port is taken fails and retries on
    another, and the per-start API key keeps other local callers out;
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
  decoding; `derived_from` is checked against the adopted item's current
  hash; idempotent retries return the original receipt and a changed
  input under the same `request_id` gets `request.conflict`.
- **The droid** (security pass): it can't change adopted items,
  decisions, preferences or `user-direction` records, or withdraw
  anything; those arrive as proposals. Limits are checked over the whole
  report before anything applies; a stale action is dropped and counted.
  Every applied fix carries the job ID and is revertable as a job.
- **Privacy.** Observations hold counts by tool and event only; tests
  call every tool with planted sentinel strings in every argument and
  scan `server.db` and logs for them. Health lines and `signet_status`
  carry no signet content. Evaluation output can't be written inside a
  worktree of this repository; no private set, result or figure enters it.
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
  stops after PR 4 the 2.x tools run on the new ranking, and if it stops
  after PR 6 the droid moves into build 3 as `13-build-plan.md` allows.

## Proof

- **PR 1**: index rows after each write kind (save, correct, conflict,
  withdraw, restore, move, journal) equal a fresh backfill; a write whose
  transaction fails leaves no index change; a withdrawn or superseded
  revision is never a keyword hit; identifiers match exactly, not by stem;
  a migrated and an imported synthetic signet come out searchable; the
  per-set comparison of FTS5 and 2.x ranking in the PR.
- **PR 2**: `mandalore eval` on the public set writes both files with
  every field the note lists; refuses a directory inside this repository's
  worktree (and a subdirectory of one), an existing non-empty directory,
  and a malformed corrections line; applies and lists corrections; the
  baseline file regenerates byte-identically from `bin/eval-baseline`;
  `bin/ci` fails when a tuning set falls below the baseline (shown with a
  deliberately weakened ranking in a test).
- **PR 3**: with the fake embedder: start, health, embed, crash and
  restart with backoff, hang past the deadline, wrong vector length, wrong
  model hash refused before start, no child left after stop; the worker
  waits while a lookup is pending (a fetch hook, not a sleep); a model
  version change re-indexes while search keeps old vectors; saves and all
  22 2.x tools work with the embedder absent; the health check goes `warn`
  after 5 minutes down (fake clock). Opt-in real-model smoke run, its
  output in the PR.
- **PR 4 (acceptance 2)**: the rules gate gives identical decisions to
  2.x's on the whole public set with the embedder absent; every tuning set
  meets or beats the baseline in `bin/ci`; the held-out split computed
  once, in the PR; the real-model hybrid run, rules gate, per set and per
  question, in the PR; the fitted gate and second stage are off unless
  configured, and a second-stage timeout counts as no; the p95 assertion
  holds with the fake embedder.
- **PR 5**: per tool: read grant refusals, schema limits, idempotent
  retry and `request.conflict`, stale heads, typed IDs and no transport
  session on new writes, `get` ambiguity, `memory_context` with each
  event and shape (a 2.x hook body with `start` and no `shape` gets 2.x's
  output); one test per acceptance-1 row driving the job through the new
  tool.
- **PR 6 (acceptances 1, 3, 4)**:
  - the mapping table as a table test: for each 2.x memory tool, the 3.0
    tool that does its job, and the 2.x name is no longer listed;
  - the foundling tool tests unchanged and passing;
  - a scripted harness given only the server instructions and
    `creed_get`'s duties JSON, wiring each duty mechanically: primes a
    bounty, gets context on a prompt, saves a decision, reads it back
    with `search` and `get`;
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
