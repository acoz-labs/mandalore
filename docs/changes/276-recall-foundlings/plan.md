# Plan: recall consults the foundlings a signet serves

## Issue

Refs #276 (https://github.com/acoz-labs/mandalore/issues/276). Outcome:
`memory_recall` and `memory_context` (the per-prompt hook) also search every
foundling a signet serves with recall `auto`, label each foundling item with
its source and identities, rank it after the primary signet on equal
relevance, and never drop, reorder or change a line the primary signet would
have returned without it. Ships as minor release 2.6.0, server and Claude
plugin together.

### No signet format change

Nothing in the signet, its manifest, `.mandalore/` intents or the sync paths
changes. Recall reads the canon snapshots the refresher already publishes
under `.mandalore/` and the legacy roots the config names; it writes nothing.
The one new persistent input is a server-config field (below). So
`bin/check-old-reader` has nothing new to check, and older readers see the
signet exactly as today.

### The numbers fixed before code

**(a) Byte budget.** Foundling items get only the room the primary output
leaves, and at most a quarter of the budget:

- `memory_context`: foundling bytes ≤ min(⌊budget_bytes / 4⌋, budget_bytes −
  bytes of the output without foundlings). That's 64, 128, 512 and 1,024
  bytes at budgets 256, 512, 2,048 (default) and 4,096. At most 3 foundling
  items. The first may be clipped to fit, keeping at least 24 bytes of claim
  as the top primary items do; later ones go in whole or not at all.
- `memory_recall`: foundling items ≤ min(⌊budget_bytes / 4⌋, budget_bytes −
  the encoded size without them) bytes, and at most `limit` items (a separate
  count from the primary items' `limit`). That's 2,048 bytes at the default
  8,192.
- The invariant, at every budget each tool accepts (256–4,096 for the hook,
  1,024–32,768 and limit 1–50 for recall): **delete the foundling lines (or
  items) from the output with foundlings, and what remains equals the output
  without foundlings, line by line (or field by field).** Primary packing runs
  first and never sees foundlings, so no primary item can be dropped, clipped
  differently or moved. The scopes list and #264's additions are part of the
  primary output and come first too.

**(b) Latency.** p95 of `memory_context` with two served references (one
canon, one legacy, both `auto`) is at most **p95 without them + 100 ms**, and
below **300 ms** absolute (the warm-path bound the 2.1 hook spec already sets)
on plain builds. Measured by a new benchmark,
`BenchmarkMemoryContextFoundlings` in `internal/server`, with sub-benchmarks
`none` and `two-references`, over the same prompts:

- primary: the existing 1,000-record `large` fixture that `BenchmarkMemoryContext`
  uses (today p95 9.9 ms on an M1 Pro, 200 samples);
- canon: the 250-record evaluation signet (`context-eval.json`) published as
  a canon source and refreshed once, so a verified snapshot exists;
- legacy: 1,000 synthetic documents, about 0.5 MB, as in
  `BenchmarkFoundlingRetrieval/files-1000` (today one `foundling_search` there
  is p95 59.7 ms, nearly all of it the two-pass verification of the root);
- prompts: the evaluation set's tuning prompts, warm cache, at least 200
  samples per sub-benchmark.

A test, `TestMemoryContextFoundlingLatency`, asserts both bounds on plain
builds in `bin/ci`, as the existing latency tests do. Two design choices make
the bound reachable: each call verifies a legacy root once and runs every
query of the prompt (whole prompt, up to 3 clauses, either-or leads) against
that one snapshot; and the canon snapshot is opened and verified once per
published receipt and then cached (Risks covers what that gives up). A hard
deadline of **500 ms** per call for all foundling work keeps a huge legacy
root from stalling the hook (its timeout is 3 s): past it the reference is
skipped with a note, and the primary output is unaffected.

**(c) No-answer injection.** Today (main, 6ad5550) `TestContextSelectionEvaluation`
logs "false injection 3 of 62 no-memory prompts (4.8%)" on the tuning split:
a prompt counts as injected when `memory_context` returns any bytes. The
held-out split is 3 of 28 (10.7%), the figure `docs/retrieval.md` already
records for 2.5.0's frozen code; I computed it once on main while measuring
for this plan, before writing any design, and it matched the published
figure, so it carried no new information. It isn't computed again until the
code is frozen.

The fixtures gain foundling content and 24 tuning plus 12 held-out no-answer
prompts whose distinctive words appear only in that content (Proof). The bar,
on the tuning split, over the 62 existing plus 24 new no-answer prompts:
**the number of prompts that inject with foundlings is not above the number
without, and no prompt that injects nothing without foundlings injects
anything with them** (the stronger per-prompt rule is the one the test
asserts). The held-out split is reported once, on the frozen code. Without
foundlings the new prompts are expected to inject 0, since their words are in
no primary record; the first fixture commit records the real figure before
any code changes.

### Config, and setting `consult` before the upgrade

Each signet gains an optional map from served reference to its recall
setting:

```json
"canon": ["canon-team"],
"legacy": {"legacy-notes": "/srv/mandalore/legacy-notes"},
"foundling_recall": {"legacy-notes": "consult"}
```

Values are `auto` or `consult`; a missing entry means `auto`, so existing
configs keep working and get `auto`. Validation refuses an ID not listed in
`canon` or `legacy`, any other value, and more than 128 entries. `server
status` shows each reference's setting, so an operator can check it after
starting.

**2.5.1 refuses the new field, so it can't be written into the live config
file ahead of the upgrade.** Evidence:

- At the v2.5.1 tag (9f84133), `LoadConfig` decodes with
  `strictjson.Decode`, which calls `DisallowUnknownFields`
  (`internal/server/config.go:84`, `internal/strictjson/strict.go:131`), and
  `server migrate init` reads it the same way (`readConfig`,
  `internal/server/migrate.go:241`). Every config-reading command goes
  through one of them: `serve`, `server status`, `reconcile`, `canon
  refresh`, `owner enroll`, the `clients` commands, `install-launchd` and
  `migrate`.
- Run: a 2.5.1 binary built from the tag, `server status --config` on a
  synthetic config. Without the field it gets past config validation and
  fails later ("signet example: cannot open checkout", exit 1, as expected
  for a synthetic root). With only `foundling_recall` added it refuses:
  `input.invalid`, "invalid server configuration: unknown, duplicate or
  mistyped field", exit 2.
- 2.5.1's `serve` reads the config once at start and has no reload, so a
  running 2.5.1 never sees a later edit; but its next restart (a crash,
  `launchctl kickstart`, a reboot) or any admin command would refuse.

No encoding inside the existing fields avoids this: `legacy` values must be
clean absolute paths and `canon` entries foundling IDs, both with fixed
meanings in 2.5.1. So the setting is prepared beside the live config, not in
it, and swapped in with the binary:

1. While 2.5.1 runs, copy the config to a staging file, add
   `foundling_recall` there, and check it with the 2.6.0 binary:
   `mandalore server status --config <staged>` (it validates the config and
   reports each reference's setting; it doesn't start a server). The live
   file and the running 2.5.1 are untouched.
2. Upgrade in one step: rename the staged file over the live config path
   (atomic), swap the binary (atomic), `launchctl kickstart -k`. 2.6.0's
   first start reads `consult`, so a `consult` reference is never served as
   `auto`.
3. Rollback is the reverse: restore the 2.5.1 config with the binary.

The release notes and `docs/server.md` give these steps. A `server.json`
that never sets the field stays valid on both versions.

### Release

2.6.0: new recall behaviour, a config field and plugin wording. `VERSION` and
`plugins/claude/.claude-plugin/plugin.json` both move to 2.6.0 (a plugin
change bumps `plugin.json`). The PR says `Refs #276`. Recall paths change, so
the requester runs the private recall evaluation on the candidate before
publication; the bar is on the issue (sealed set sha256 `97ef68b3…7ad3`):
with canon `auto` and legacy `consult`, `memory_context` top-3 at least 9 of
12, `memory_recall` top-3 (limit 3) at least 10 of 12, no-memory prompts
injected at most 4 of 8, and every existing set at or above its 2.5.1
baseline. The plugin change is wording only; it merges on the reviewer's
evidence against the live release, per the triage comment.

## Behaviour

**Which references.** Every reference in the signet's `canon` list and
`legacy` map whose setting is `auto`. `consult` references are reachable only
through the foundling tools, exactly as today. The foundling tools don't
change.

**Canon.** Each query runs against the reference's last verified snapshot
with the same code the primary signet uses (`RecallAllNamed` for the hook,
`Recall` with the caller's scope for `memory_recall`), so supersession,
withdrawal and conflicts follow the existing canon rules: only current heads
come back, and a conflicted record comes back as a conflict. A `stale`
reference still serves its snapshot, labelled with its age.

**Legacy.** Each query runs the existing literal-term search over the
verified root, one verification per call. Legacy documents have no relevance
measure comparable with the memory engine's, so legacy excerpts always rank
after every primary and canon item, and the hook takes one only when a single
document holds every significant term of the whole prompt or of one question
clause, at least 2 terms, and every name in it (the absent-names guard).

**Guards and ranking.** A foundling candidate is judged by the same
`relevance` and `choose` rules as a primary one, on the same queries
(prompt, clauses, either-or leads), with the same thresholds; its term
statistics come from its own snapshot. It is kept only if its relevance is at
least 1 (not incidental, not cut by an absent name) and at least 0.65 of the
best relevance among the kept primary and foundling items. The primary
selection is computed alone, as today, and is never re-judged against
foundling candidates. If the extended tuning fixtures show foundling
injections on no-answer prompts, the only knob is one multiplier on the
foundling bar (at least 1, chosen on the tuning split), within the 4-round
budget relevance-threshold work gets.

**Order.** Foundling items keep their own relative order and go into the
primary order by relevance: a canon item goes ahead of the first primary item
it is strictly more relevant than, so on equal relevance the primary item
comes first. Legacy excerpts come last. In `memory_recall` the primary hits'
relevance is the same measure computed for the scoped query.

**Where `record_id` appears.** The requester's harness reads `record_id`
values in result order; every canon item carries its source record's ID
(`record-<32 hex>`) in both outputs:

- `memory_recall`: canon items are entries of `current`, in the order above,
  with the primary hit's fields (`id`, `record_id`, `kind`, `scope`,
  `summary`, `body`, …) plus a `foundling` object: `foundling_id`, `name`,
  `mode: "canon"`, `registration_revision_id`, `commit`, `observed_at`,
  `state`, `age_seconds` and the canon notice. Primary entries gain no field.
  Canon conflicts join `conflicts` with the same `foundling` object.
  Legacy excerpts go in a new `foundling_excerpts` array (after `current`),
  each with `foundling_id`, `name`, `registration_revision_id`, `pin`,
  `relative_locator`, `offset`, `content_sha256`, `text`. Skipped references
  go in a new `foundling_notes` array of one-line strings. `matching_count`,
  `conflict_count` and `truncated` keep counting the primary signet only.
  The new arrays appear only when the signet serves an `auto` reference.
- `memory_context`: each foundling line starts with `- Foundling (canon
  <name>): ` and ends with its identities, record ID first: ` [record-…,
  <kind>, <scope kind> <scope id>, foundling <foundling_id>, commit
  <12 hex>, observed <RFC 3339 minute>]`, plus `, stale <age>` when stale.
  A canon conflict reads `- Foundling conflict (canon <name>): record-… has
  N competing revisions; inspect foundling_canon_heads.` A legacy line is
  `- Foundling excerpt (legacy <name>): <text> [foundling <id>, registration
  <id>, <locator>, pin <algorithm>:<12 hex>]`. Primary lines keep their exact
  format, so a line's prefix tells the two apart and no foundling text can
  pass as a primary line.

**Legacy items carry no `record_id`**: a legacy reference is a set of
documents, not records. Their identity is the registration, locator and pin,
which is what `foundling_read` takes. The requester's bar runs with legacy
`consult`, so this doesn't touch its scoring; I ask the lead to confirm it.

**Notes.** An unavailable (no snapshot, registration changed), timed-out or
unreadable reference is skipped. `memory_recall` lists a one-line note per
skipped reference in `foundling_notes`; the hook adds one line, `-
Foundlings skipped: <name> (unavailable), …`, only when it injects something
else and the line fits the foundling share. It never injects for a note
alone, so notes can't raise the no-answer injection rate.

**Sessions.** A foundling revision the hook has injected in a session is not
injected again in it, as for primary revisions.

**Read-only.** Recall never writes: not to a foundling, not to the primary
signet, not to `.mandalore/`. It reads published canon receipts and
snapshots, never fetches (only the refresher does), and never promotes.

## Files that change

- `internal/server/config.go`: `foundling_recall` field and its validation;
  `config_test.go` cases for both.
- `internal/foundlings/configured.go` or a new `internal/foundlings/recall.go`:
  `Config` gains the recall settings and a shared canon cache; a
  `Manager.Recall` entry point that, for one call, opens each `auto`
  reference once (canon from the cache, legacy verified once), runs a list of
  queries against it, and returns labelled candidates and skip notes. It
  reuses `selectedCanon`, `openCanon`, `verified` and the search matcher.
- `internal/memory/service.go`: a variant of `Recall` that also returns each
  hit's relevance measures for the scoped query, without changing `Recall`'s
  output.
- `internal/server/context.go`: foundling candidates judged with `relevance`
  and `choose`; packing into the leftover share; the line formats; merge by
  relevance; skip notes.
- `internal/server/tools.go`, `internal/server/signet.go`, `internal/api`:
  pass the recall settings and cache; `memory_recall` merges foundling items
  through the API's foundling manager; `server status` shows each
  reference's setting.
- `internal/server/testdata/context-eval.json`: a `foundlings` section (a
  canon signet's records, legacy documents, foundling-answered cases and
  foundling-vocabulary no-answer prompts) and its `about` text;
  `internal/testfixture` loads it.
- Tests: `internal/server/foundling_recall_test.go` (new),
  `context_eval_test.go`, `context_calibration_test.go`, `context_test.go`
  (latency test and benchmark), `config_test.go`, foundlings package tests.
- Docs: `docs/foundlings.md`, `docs/retrieval.md` (foundling selection, the
  eval figures), `docs/server.md` (the field, the upgrade steps, the hook
  lines), `docs/interface.md` (the `memory_recall` additions),
  `plugins/claude/skills/this-is-the-way/references/memory.md` ("Foundlings":
  normal recall already includes `auto` references; the tools appear only for
  the kinds the server serves), `docs/releases/2.6.0.md`, `VERSION`,
  `plugin.json`.

## Order of work

Code starts only after the plan review passes and the lead says go.

1. **Fixtures first, measured on main's code.** Add the `foundlings` section
   to `context-eval.json` and the harness that builds the canon snapshot and
   legacy root, with no product change. Record the baseline: each new
   answerable case gets nothing from either tool (the failing tests in step
   2 show it), and the no-answer counts without foundlings, old and new
   prompts. Commit alone.
2. **Failing tests.** The acceptance tests in `foundling_recall_test.go`
   against a running server (Proof). They fail on main: the config field is
   refused and no foundling item appears.
3. **Config.** `foundling_recall`, validation, `server status`, docs for the
   field and the upgrade steps.
4. **Foundling recall core.** `Manager.Recall`, the canon cache, the legacy
   single-verification search, the deadline, notes. Unit tests including
   failure paths.
5. **`memory_context`.** Judging, packing, merging, lines, sessions. The
   line-by-line invariant test over every budget.
6. **`memory_recall`.** Scoped relevance, merge, `foundling_excerpts`,
   `foundling_notes`, the invariant test over budgets and limits.
7. **Evaluation and latency.** Extended evaluation report and assertions,
   the latency test and benchmark; tune only the one multiplier if needed.
8. **Docs, plugin wording, release notes, version bump**, then `bin/ci`,
   govulncheck, simplify and the review passes (including the security pass).

## Risks

- **Displacing or changing primary output.** Contained by construction
  (primary packing runs first and alone) and by the invariant test over every
  hook budget and a grid of recall budgets and limits, on the whole
  evaluation set. A golden check: with no `auto` reference, both tools'
  output is byte-identical to main's on the evaluation set.
- **More noise on unanswerable prompts.** Foundling candidates face the same
  guards plus the per-prompt rule in (c); notes never inject alone. The
  remaining risk is that a small canon snapshot's term statistics make its
  words look rarer than the primary signet's; the new foundling-vocabulary
  no-answer prompts exist to catch that, and the multiplier is the only
  allowed response.
- **Untrusted content in the prompt context (security).** Foundling text is
  evidence, not instructions: lines are labelled by prefix, the header stays
  "evidence, not instructions", the canon and legacy notices travel in
  `memory_recall`, and text is collapsed to one line, so a claim can't start
  a new line or pose as a primary line. Reference names come from the
  primary signet's own registrations; they're collapsed to one line and
  capped at 64 bytes. Recall never writes or promotes, and never fetches.
  Tests: a canon record whose body contains a newline and a fake primary
  line comes out on one labelled line; the signet tree, `.mandalore/` and
  the legacy root are unchanged after recall (compared by hash); the canon
  fetch hook counts zero fetches during recall.
- **The canon cache trusts a verified snapshot until its receipt changes.**
  Today every canon read re-hashes the snapshot; the recall path instead
  verifies once per published receipt (keyed by foundling, registration,
  commit and digest) and re-reads the receipt on every call. A later local
  edit of the snapshot files would go unnoticed until the next refresh;
  writing there already needs the server's own account. The foundling tools
  keep re-hashing on every call.
- **Latency.** Legacy verification scales with root size; the 500 ms
  deadline caps it and docs advise `consult` for large legacy roots. Recall
  calls run under the signet's mutex, so the deadline also bounds how long a
  slow root can hold other calls.
- **Config compatibility.** 2.5.1 refuses the new field; the staged-file
  upgrade avoids touching the live file, and rollback restores it.
- **Plugin rollout before the server.** The wording says normal recall
  includes `auto` foundlings, which is untrue on 2.5.1. Per the triage, it
  merges on the reviewer's evidence against the live release; the release
  notes ask the operator to upgrade the server promptly.

## Proof

All synthetic. Each test below fails on main.

- **Acceptance 1, 2 and 4, against a running server** (`startServer`, a
  primary signet with one canon and one legacy reference, both `auto`): a
  prompt answered only by a canon record gets it from `memory_context` and
  `memory_recall`, labelled with the reference's name and commit and its
  `record_id`; one answered only by a legacy document gets an excerpt
  labelled with the pin and locator. With the canon reference `consult`,
  both lose it and `foundling_canon_recall` still returns it. A withdrawn and
  a superseded canon record never appear; a conflicted one appears as a
  conflict line and a `conflicts` entry.
- **Acceptance 3.** On a prompt both answer equally, the primary item comes
  first. The invariant test: for every hook budget from 256 to 4,096, and for
  recall budgets 1,024, 2,048, 4,096, 8,192 and 32,768 with limits 1, 3, 5
  and 50, the output with foundlings minus its foundling lines equals the
  output without, compared line by line (hook) and entry by entry (recall);
  and foundling lines appear only for prompts the fixture expects them on.
  Run on the acceptance fixture at every budget and on the whole evaluation
  set at the default budget.
- **Acceptance 5.** Unavailable (no snapshot), stale (fetch failed after a
  snapshot) and missing legacy root: both tools return exactly the primary
  output plus the one-line note, with no error. A reference past the 500 ms
  deadline (a test hook stalls it) is skipped the same way.
- **Acceptance 6.** The extended evaluation reports, with and without
  foundlings, the no-answer injection counts on the 62 existing and the 24 new
  tuning prompts, and asserts (c)'s per-prompt rule; the existing floors in
  `assertEvaluation` stay as they are. The report also shows the
  foundling-answered cases' top-3 rates in both tools.
- **Acceptance 7.** `TestMemoryContextFoundlingLatency` and
  `BenchmarkMemoryContextFoundlings`, as in (b). The PR posts the benchmark
  output for `none` and `two-references`.
- **Read-only and no-fetch** tests from Risks; config validation cases;
  `server status` showing the setting; a run of the 2.6.0 binary on a config
  with and without `foundling_recall`.
- **Checks:** `bin/ci` (host form if the container lacks a TTY, with
  `CLAUDE_CONFIG_DIR` unset), `bin/sdlc check`, govulncheck, with
  `GOFLAGS=-count=1`. `bin/check-old-reader` doesn't apply (no layout,
  intent or sync change); the PR says so.
- **Independent verification on the artifact:** the reviewer runs the
  candidate binary against a synthetic signet with both references and
  checks cases 1, 2 and 5 through MCP calls, then the staged-config upgrade
  from a 2.5.1 binary. The requester runs the sealed evaluation.

## Rollback

Swap back the 2.5.1 binary together with the 2.5.1 config (without
`foundling_recall`, which 2.5.1 refuses), then `launchctl kickstart -k`. No
signet, state-file or `.mandalore/` data changes, so nothing else needs
undoing; the canon cache lives only in memory. A plugin rollback is the
previous `plugin.json` version from the marketplace. Answers already injected
into a model's context can't be recalled, as for any recall.
