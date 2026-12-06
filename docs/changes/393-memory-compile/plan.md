# Plan: memory_compile, a deterministic read that follows links

## Issue

Refs #393. A new read tool, `memory_compile`, assembles the records
connected to some seeds by typed links (#392) into one budgeted Markdown
text, the same bytes every time for the same state and inputs, with no
model in the server. `bounty_prime` follows links the same way and keeps
its budget as a hard limit on the text it returns. `search` gains an
explicit all-scopes option. The Creed goes to version 10. This PR is
3.2.0's release preparation: `VERSION` 3.2.0 and the release notes, which
also ship #392's links and its schema step 9 (3.1.1 is the latest
release).

### Contract

The issue body, plus these, all binding:

- **[A] The amendment** (issue comment from `case-mandalore-2`).
  `memory_compile`'s `query` seeds come from full-text search over current
  visible records in every scope unless `scope` is given. `search` gets an
  explicit all-scopes option, ranked together, with the default unchanged
  and the description plain about what each covers. Budgets are hard
  limits on the returned text for `bounty_prime` as well as
  `memory_compile`, each with a property test.
- **[B]** The release notes carry the requester's rollback text (under
  Rollback below).
- **[C]** `get` pages links with `link_after` in and `next_after` out. #392
  shipped exactly that to `main`, so nothing changes here; the golden test
  (Proof 7) holds it.
- **[D]** `internal/server`'s race step stays under Go's 600 s package
  limit (Risks, "Race step").
- **[E] Creed v10**, ruled by the requester: `creed_version` goes to 10
  and every harness refits on upgrade. The four new items are rules, not
  guidance.
- **[F]** p95 under 200 ms for a 16 KiB compile on a 5,000-record,
  15,000-link synthetic signet, measured as Proof 6 says, with the figure
  in the PR.
- **[G]** Public repository: no machine paths, host or account names in
  anything committed or posted.

### Requester rulings

Made through the lead before this plan's review, all binding. Marked
**[R1]** to **[R4]** where they apply.

- **[R1] Query compiles and the index.** Acceptance 1 (byte-identical
  output) holds for seed and scope compiles, and for query compiles across
  writes that don't change the full-text index. A query compile is
  byte-stable only while that index is unchanged. The tool description
  and design note 02 state the limit.
- **[R2] Prime's shape.** Prime keeps its JSON shape and order, gains
  link counts and the `linked` section, and is unchanged for bounties with
  no links. Prime is the overview; `memory_compile` is the deep read with
  full bodies. The Creed says so: prime to start on a bounty, compile to
  answer why, what-depends-on and whole-picture questions.
- **[R3]** `bounty_prime`'s trimming order, as below.
- **[R4]** `search`'s `all_scopes` boolean, as below.

## Files that change

### The compile core (`internal/memory`, new `compile.go`)

One function does the selection for both `memory_compile` and
`bounty_prime`: `compileGraph(seeds, hops) → []reached`, where each
reached record carries its best score, its hop and the shown links that
reached it. Rendering is separate (Markdown for compile, JSON for prime).

**Inputs** (`CompileInput`): `seeds` (record IDs, at most 16), `query`
(at most 2048 bytes), `scope` (a project, account or task scope), `hops`
1–3 (default 2), `budget_bytes` 2048–32768 (default 16384). At least one
of seeds, query and scope, or `input.invalid`. A seed that isn't a record
ID, or names a record that is withdrawn or in a visibility conflict, is
`input.invalid` naming it: a compile is a read, and a silent skip would
look like an empty answer.

**Entry points.** A record reached by several keeps its highest score.

- *Seeds*: 1.0 each.
- *Query*: full-text search through `searchindex.Keyword` (FTS5 BM25,
  record class only), never the vector half, so no embedding model or
  index state enters the result. With no `scope`, `AllScopes`; with
  `scope`, that scope only. Hits map to records by `owner_id`; a hit
  counts only when its revision is the record's current effective head
  and the record is visible, otherwise it's skipped. The filter's limit
  is `KeywordLimit` (50 pieces), in `Keyword`'s own order: pieces with
  more exact identifier matches first; among equal counts, text matches
  ahead of identifier-only hits (BM25 0), then BM25, then item ID. A record split into several pieces counts once, at its best piece.
  The first 5 distinct records score 1.0, 0.9, 0.8, 0.7 and 0.6 by rank.
  Fewer than 5 seeds come back when fewer distinct visible records match
  within those 50 pieces; they take the first scores in that list. A query
  with no searchable terms adds no seeds.
- *Scope*: every current project-state record in the bounty at 1.0 (a
  bounty can hold several, or none), and the bounty's 5 newest current
  records that aren't project-state at 0.7.

**Current records.** Heads come from the service's validated graph
(`store.graph()`, which the server caches between writes), resolved with
`RecallableHeads` at the call's time, as recall and prime do. A revision
whose `effective_from` hasn't come is never shown. The service's clock is
the injectable one tests already use. "Recency" is the record's newest
effective head's `recorded_at`; ties after that go by record ID.

**One state for both reads.** The graph and the hop statements must see
the same writes. The traversal's read transaction first reads the
signet's version (`max(rowid)` of `writes`, the query the cache already
uses) and compares it with the version the graph was loaded at. On a
difference it ends the transaction, reloads the graph and starts again, at
most 3 times, then answers `store.unavailable` (retryable). As a second
guard, a record SQL reaches that the graph doesn't hold is treated as not
reached, and SQL's visibility always wins over the graph's.

**Traversal.** Breadth-first, one SQL statement per hop (at most 3), in
one read transaction:

```sql
WITH f(id) AS (VALUES (?),(?),…)
SELECT l.link_id, l.from_record, l.to_record, l.type
  FROM f JOIN record_links l ON l.from_record = f.id
  JOIN record_state fs ON fs.record_id = l.from_record
  JOIN record_state ts ON ts.record_id = l.to_record
 WHERE <shownLink>
UNION ALL
SELECT … ON l.to_record = f.id …
```

- `shownLink` is #392's rule, reused as is: the link has no withdrawal
  ending its event chain, and both ends' `record_state.visibility` is
  `visible`. A content- or move-conflicted record is visible, so
  traversal passes through it, as `get` shows its links. A withdrawn or
  visibility-conflicted record is never reached, and a link to one is
  never shown. Restoring the record brings both back.
- The two halves use `record_links_by_from` and `record_links_by_to`. No
  new index and no schema step; a query-plan test pins both halves.
- Rows are read to the end and closed before the next statement (#392's
  reader-pool rule).
- **Scores.** A path's score is its seed's score × 0.5^hops × the product
  of its links' type weights. This is a reading of the issue's "seed
  score × 0.5^hop × type weight", which names one weight; on a multi-hop
  path every link's type counts. The weights are `because` and `depends-on` 1.0, `refines`
  and `contradicts` 0.9, `see-also` 0.5. A record's score is its best
  path. The hop loop keeps, per record, the best score of a walk of
  exactly *k* links and expands from that, which gives the best over all
  walks; a walk through a cycle multiplies in more factors of at most 0.5,
  so it never beats the path without the cycle. A seed reached again at a
  later hop keeps its seed score.
- **Bound.** Each hop expands at most 1,000 frontier records, the best by
  score, then recency, then ID; records past that are still reached and
  scored but not expanded. The reached set stops at 5,000 records. The
  32 KiB budget shows a few hundred at most. When a cap applies, the
  header says so. (Build: the 5,000 cap bounds what is kept, not work;
  see Departures.)

**Order.** Score descending, then recency (newest first), then record ID.
Nothing in the output comes from map iteration order; every list is
sorted before rendering.

### `memory_compile` output (`internal/memory/compile.go`, `internal/server`)

The tool's result is `{"signet_id": …, "text": "<Markdown>"}`. The text:

```
# Compile
Seeds: rec-…, rec-…. Query: "…". Scope: project:… Hops: 2. Budget: 16384 bytes.
Records: 7 in full, 12 as summaries, 3 omitted.

## rec-… · decision · project:garden · 2026-11-30T…Z
Summary line
Body…
→ depends-on rec-…
← because rec-…

## rec-… · fact · signet · … — conflict: 2 heads, not resolved
- rev-… Summary of one head
- rev-… Summary of the other

## Summaries
- rec-… · fact · project:garden · Summary
```

- The query is echoed clipped to 200 bytes at a rune boundary, so a long
  query can't take the budget.
- **Links inline.** A full record lists its shown links whose other end is
  in the reached set, outgoing then backlinks, by `link_id`, at most 20.
  Then "+N more links (get pages them)", where N counts all its other
  shown links, both those past the 20 and those whose other end wasn't
  reached.
- **Conflicts.** A content-conflicted record shows each head's revision ID
  and summary and no body, marked "not resolved", sorted by revision ID.
  A move conflict names its scopes. Nothing picks a side.
- **Budget.** Measured on the bytes the tool returns: `json.Marshal` of
  the whole envelope, with JSON's escaping (Go escapes `<`, `>` and `&` to
  six bytes). Records go in score order: full while the full form fits;
  from the first that doesn't, that record and every later one as a
  summary line while it fits; the rest are omitted. The header is packed
  with every count set to the total reached, its widest form, so the final
  header can only be shorter. Pieces are whole lines; nothing is cut
  inside a line, so no rune is split.
- `mandalore call` gains `memory_compile` in its catalog with the same
  result, measured on its own envelope.

### `bounty_prime` (`internal/memory/prime.go`, `internal/server/droid.go`)

**The overrun.** `memory.Prime` packs within the budget, then the server's
wrapper (`withProposals`) appends proposals, pucks and attachments after
the check, and nothing measures the envelope. That gave 16,459 bytes for a
16,384 budget on 3.1.0.

**The fix.** `Prime` takes a measure function and the wrapper sections
(proposals, pucks, attachments) as inputs, and packs everything in one
pass against the full returned text. The server passes a measure that
marshals the whole envelope. `mandalore call`'s `memory_prime` has no
wrapper sections and keeps measuring the packet alone, as in 3.1.0, so
its golden in `internal/api/unchanged_test.go` stays unchanged (the
amendment names `bounty_prime`).

**Trimming rule [R3].** One priority order over the whole response. Each
section is filled from its newest end with whole items and stops at its
first item that doesn't fit, as today:

1. label names
2. label descriptions
3. state records
4. conflicts
5. open proposals (a Creed duty puts each one to the user)
6. the 3 newest journal entries
7. current records
8. pucks
9. attachments
10. linked records (new, below)
11. the rest of the journal

Anything cut sets `truncated: true`. Packing runs with `truncated` false,
the longer value, as today.

**Records part as a compile.** The bounty's records are selected by
`compileGraph` with seeds every current state record (1.0) and every other
current record in the bounty (0.7), hops 2. With all bounty records as
seeds, the state and current sections hold the same records as 3.1.0.
They keep 3.1.0's order exactly: prime sorts them with `newestFirst`
(`recorded_at`, then head **revision** ID), not the compile's order,
whose last tie-break is the record ID as the issue says. Only the
`linked` section uses the compile's order. A test gives two heads equal
`recorded_at` with revision-ID and record-ID orders that disagree, and
checks prime keeps base's order.

**JSON after.** Every existing field keeps its name, shape and order.

- Each `state` and `current` item gains `links` (the count of its shown
  links, as on `search` hits, from one `LinkCounts` statement), omitted
  at 0.
- A new `linked` section, omitted when empty, after `current`: records
  outside the bounty reached by links, in compile order, each `{id,
  record_id, kind, scope, summary, recorded_at, via}`. `via` holds the
  link lines that reached it from records in the prime, such as
  `"← because rec-…"`, at most 5, then a count.
- `matching_counts` gains `linked`, omitted at 0.

So a no-link bounty's prime is byte-identical to 3.1.0's whenever 3.1.0's
whole response fits the budget, which is what "when budget allows" means
here. A no-link bounty without proposals, pucks or attachments keeps
3.1.0's record sections even when truncated, since the memory sections'
order doesn't change.

**Cost.** Prime already loads the cached graph; it adds one statement per
hop over the bounty's records. Proof 6 measures prime on the same
synthetic signet.

### `search` all scopes [R4] (`internal/server/tools3.go`, `evaluation.go`, `internal/memory/service.go`)

- `SearchInput` gains `all_scopes` (boolean). `scope` stays the strict
  `{kind, id}` object; `all_scopes` with `scope` is `input.invalid`.
- It changes only the record class. The keyword half is
  `store.Recall` with `AllScopes` (as `memory_context` uses), through a new
  budgeted `Service.RecallEvery`; the meaning half accepts every scope key
  and checks hits against `RecallableRecordsAll`. Both fuse as today.
  Conflicts are those whose heads match the query, as `memory_context`
  shows them.
- Journal, puck and attachment searches already cover every scope when
  `scope` is omitted, and chain codes and adopted items are signet-wide,
  so `all_scopes` leaves those classes as they are.
- Without `all_scopes` or `scope`, search is unchanged: signet-wide
  records only.
- The description says it: "An omitted scope searches records saved
  signet-wide (in no bounty); all_scopes: true searches records in every
  scope, ranked together. Journal, puck and attachment searches cover
  every scope unless scope names one."
- Cost: the same ranking `memory_context` runs on every prompt. Proof 6
  times it on 5,000 records.

### Tool wiring (`internal/server`, `internal/api`, `internal/creed`)

- `memory_compile` joins `readTools3`, `descriptions3`, `call3Read`, the
  read-grant section and the Creed's `Tools()`. A read, so a read-only
  grant may call it; a droid connection is refused it as it is every tool
  but its own two. 21 tools become 22.
- Description: "Assemble the records connected to seeds, a query's
  full-text hits (every scope unless scope is given) or a bounty, by
  typed links, into one Markdown text within budget_bytes: full records,
  then one-line summaries, with links inline and conflicts shown
  unresolved. Use it for why, what-depends-on and whole-picture
  questions; get the summarised records for more. The same inputs give
  the same text while memory is unchanged; with a query, any change to
  searchable text anywhere (records, journal entries, pucks, attachments,
  chain codes, context labels, or a background adoption sync) can reorder
  near-tied hits." **[R1]**
- `TestNoWritePathMakesATodo`'s `everyToolCall` and the CLI's
  every-operation test gain a `memory_compile` call.
- Other callers swept: `internal/sync/topics_test.go` calls `Prime` and
  moves to its new signature; `internal/api/unchanged_test.go`'s
  `memory_prime` golden stays unchanged.
- **Evaluation.** `internal/server/evaluation.go` calls `hybridSearch`.
  `all_scopes` adds a branch and leaves the scoped path byte for byte, so
  `TestEvaluationMeetsTheBaseline` stays green with no `bin/eval-baseline`
  regeneration; the PR shows it passing.

### The Creed (`internal/creed`)

- `Version` 9 → 10, `Revision` 4 → 0, `dutiesByVersion[10]`.
- Rules gain the four requester rules: save one idea per record; name the
  links you know when you save (`links` on `memory_save`); use
  `memory_compile` for "why", "what depends on" and "whole picture"
  questions; write a bounty's project-state record as a short "where it
  stands" text with typed links to the decisions and open items it
  summarises.
- No duty changes: the ruling made the four items rules, and a "why
  question" trigger is nothing a hook can detect. `dutiesByVersion[10]`
  records version 9's duty list unchanged; `Version` rises because the
  rules change.
- **[R2]** Capabilities' "Work on a bounty" says `bounty_prime` is the
  overview to start on a bounty, and "Find" says `memory_compile` is the
  deep read with full bodies for why, what-depends-on and whole-picture
  questions.
- The Names section's pin
  test moves to version 10 revision 0, and the Names text gains
  `memory_compile` beside `search`.

### Release preparation

- `VERSION` 3.2.0 (the release itself follows the lead's gate: a
  candidate, then `case-mandalore-2`'s evaluation, then nomination).
- `docs/releases/3.2.0.md`: links (#392) and schema step 9, `memory_link`,
  `memory_compile`, `search`'s `all_scopes`, `bounty_prime`'s hard budget
  and `linked` section, Creed v10 with every harness refitting, and the
  rollback text (below). The upgrade note gives the Cloudflare WAF step as
  "no new HTTP path" (every change is an MCP tool).
- No plugin change: the plugin's hooks and `.mcp.json` call no changed
  tool shape, and its skill reference mentions `search` generically.
  Since #380 merged into this branch the repository has no plugin at all,
  and the 3.2.0 notes say so.

### Docs

- Design notes 05 (22 tools, `memory_compile`, `all_scopes`, prime's
  `linked`), 02 (compile, all-scope search, and the query-seed limit
  [R1]), 06 (Creed v10), and the
  design README's tool count.
- `docs/interface.md` and `docs/server.md` tool lists, every tool count
  (swept with `git grep -P '\b2[12] tools\b'`), README's Documentation
  list for the 3.2.0 notes; `bin/check-current-docs`.
- `docs/repository.md`: lessons from this job.

### Tests (new and changed)

Listed under Proof. Placement for the race step: everything about
selection, scoring, rendering and budgets lives in `internal/memory`;
`internal/server` gets only wiring tests on one shared server, and its
deterministic single-goroutine property tests call the handler without a
started server and start with `plainBuildOnly(t)`, joining `bin/ci`'s
plain-step pattern.

## Order of work

1. **Reproduce and pin the base** (one commit, before any feature code):
   - `TestPrimeStaysWithinBudget` reproduces the overrun on unchanged code
     (a bounty whose proposals, pucks and attachments push the envelope
     past `budget_bytes`) and is committed skipped with the reason, then
     unskipped in step 4.
   - `TestSearchAllScopesFindsABountyRecord` shows a no-scope search
     missing a record that sits only in a project bounty.
   - Prime goldens recorded from unchanged code: the fixture bounties'
     full prime JSON, no links (Proof 4).
   - The race step's time on base, with load average, kept for the PR.
2. `compileGraph`: seeds, traversal, scores and order, with the
   hand-built-graph tests and query-plan tests.
3. `memory_compile` rendering and budget, the tool, the CLI op, and the
   property test.
4. `bounty_prime`: measure function, the single packing order, linked
   records; the overrun test unskipped; goldens unchanged.
5. `search`'s `all_scopes`.
6. Creed v10.
7. Performance test and work-count guard; `bin/ci` patterns.
8. Docs, `VERSION`, release notes; `bin/check-current-docs`.
9. `bin/ci`, `bin/sdlc check`, `govulncheck`; race step time recorded.
10. Simplify, then a fresh-context review against `REVIEW.md`; fix; mark
    the PR ready.

## Risks

- **Query seeds and BM25 statistics [R1].** FTS5's statistics span the
  whole index (`search_fts`), which holds every class. Any change to
  searchable text anywhere shifts them and can reorder query seeds that
  are nearly tied, changing a query compile's bytes: a record or journal
  entry, a puck save, an attachment, a chain-code capture, a context label
  (which re-indexes its attachment or chain code), and adoption's
  background sync, which changes the index with no write by anyone. Seed
  and scope compiles don't depend on them, and a query compile is
  byte-identical across writes that leave the index alone (links, bounty
  labels, proposals). The
  requester accepted this limit over a ranking that ignores corpus
  statistics; the tool description and design note 02 state it.
- **Time.** A revision whose `effective_from` passes between two calls
  changes the output; that is a state change, as for every other read.
- **Prime output changes.** Bounties with links gain `links` counts and a
  `linked` section; bounties with proposals, pucks or attachments that
  overran now trim. Both are named in the release notes. No other prime
  output changes (Proof 4).
- **A compile that reads a hub.** A record with thousands of backlinks is
  read in one indexed range per hop; the frontier cap bounds expansion
  and the reached cap bounds memory. Proof 6 includes a 2,000-backlink hub.
- **Disclosure.** Compile shows bodies of linked records in any bounty.
  Every grant already reads the whole signet (#392's note), and the shown
  rule keeps withdrawn and visibility-conflicted records out. The security
  pass checks each read path.
- **Race step [D].** It takes 495–503 s of 600 s. Chosen: the separate
  plain-build target the repository already uses. New server tests that
  are deterministic and single-goroutine skip under `-race` via
  `plainBuildOnly` and run in `bin/ci`'s plain step
  (`TestPlainBuildStepRunsEverySkippedTest` holds the pattern); the
  compile's own tests sit in `internal/memory`; the few wiring tests share
  one server. Not chosen: raising the limit (the repository's lesson says
  don't), and splitting the package (a large move unrelated to this
  issue). Base's own spread is 8 s, so one run each proves little. The PR
  records:
  - base and head race runs of `internal/server`, back to back at matched
    load, twice each, with load averages;
  - the race time (`go test -race -json`, `Elapsed`) of every new or
    changed `internal/server` test, including existing tests that call
    prime.

  `internal/memory` has room (247 s of 600 s on base at load about 1.9).
  Its new tests that skip under the race detector are the property test,
  the performance test and the work-count guard; they join `bin/ci`'s
  write-scaling step pattern by name, and a guard test like
  `internal/adoption`'s `TestPlainStepRunsThePlainOnlyTests` is added to
  `internal/memory` so the pattern can't miss one.
- **Creed refit.** Version 10 makes every fitted harness refit on
  upgrade, as the requester accepted; the release notes say so.
- **Ships #392 too.** 3.2.0 is the first release with schema step 9, so
  the rollback note covers the schema (below).

## Proof

1. **Selection and scores** (`internal/memory`, hand-built graphs):
   - each type weight on one hop, and products over two;
   - a cycle (A→B→C→A): scores match the shortest best path;
   - a diamond with mixed types: the better branch wins;
   - a cross-bounty path: a record in another bounty is reached;
   - a seed re-reached at a later hop keeps 1.0;
   - ties: equal scores order by recency, then record ID;
   - `hops` 1, 2 and 3 reach exactly the expected sets;
   - query seeds: 5 hits score 1.0–0.6, 3 hits score 1.0–0.8, a hit on a
     superseded revision or a withdrawn record is skipped;
   - scope seeds: a bounty with two state records, and one with none;
   - the frontier cap: a hub with 1,100 neighbours expands 1,000 and the
     header says so;
   - query-plan tests: both traversal halves on their indexes, no `SCAN`
     of `record_links` (stripping the `VALUES` scan, per the lesson).
2. **Visibility and conflicts:** a withdrawn record and a withdrawn link
   never appear; a link whose other end is withdrawn isn't shown and the
   end isn't reached; restoring brings both back; a content-conflicted
   record appears with every head marked unresolved and is traversed; a
   visibility-conflicted one doesn't appear.
3. **Determinism:** the same inputs twice give the same bytes; then after
   unrelated writes (a record and a journal entry in another bounty, a
   puck save, a link between records outside the result, a bounty label, a
   proposal), a seed compile and a scope compile are byte-identical. A
   query compile is byte-identical after the writes that leave
   `search_fts` alone: the link, the bounty label and the proposal. Run with the map
   iteration randomised by Go, 50 repetitions.
4. **Budgets and prime:**
   - Property test (`internal/memory`, seeded random graphs of 1–300
     records, bodies with multibyte UTF-8 and `<>&"` characters, every
     budget from 2048 to 32768 in random steps, all three hops): the
     returned envelope's bytes never exceed `budget_bytes`, the text is
     valid UTF-8, counts in the header match the sections.
   - The same property over `bounty_prime`'s whole response, proposals,
     pucks and attachments included, through the server's handler with no
     started server (`plainBuildOnly`), budgets 1024–32768.
   - Mutation: measure prime's packet without the wrapper sections, and
     the test fails.
   - Regression (acceptance 5), against the goldens recorded from base in
     step 1, over fixture bounties with no links, with and without
     proposals, pucks and attachments, under and over budget:
     - the whole JSON equals base wherever base's whole response fit its
       budget;
     - the record sections equal base for every bounty without proposals,
       pucks or attachments, truncated or not;
     - an over-budget bounty with wrapper sections may keep fewer current
       records than base (proposals now pack ahead of them, as [R3]
       orders). For those, the test asserts the [R3] order (a section is
       cut only after every higher one is complete, and each cut section
       keeps its newest items) and the hard budget, not equality.
5. **Search all scopes** (the amendment's acceptance): the only matching
   record sits in a project bounty; a query-only compile and `search`
   with `all_scopes` both find it, and a no-scope search still doesn't.
   `all_scopes` with `scope` is refused. The keyword-only and hybrid paths
   both run.
6. **Performance [F]** (`TestCompileLatencyOnLargeSignet`, plain build
   only): a synthetic signet of 5,000 records in 20 bounties and 15,000
   links of random types (seeded), with one 2,000-backlink hub, built
   with bulk inserts as `seedRecords` does. Warm the cache, then 200
   compiles at 16,384 bytes, hops 2, mixed seeds, queries and scopes,
   timed through the server's handler (envelope included). It asserts p95
   under 200 ms, the spec's bound, and logs p50, p95 and max; it also
   logs `bounty_prime` and `search all_scopes` p95. The run for the PR
   happens on a quiet machine with the load average noted, staggered with
   the reviewer's suites; scripts and logs stay outside the repository.
   A work-count guard checks that a compile over the same local graph
   reads the same number of link rows at 1,000 and 5,000 records.
7. **Unchanged calls:** #392's `TestCallsUnchangedFromBase` and its CLI
   twin stay green; the only golden changes are `tools/list` (the new tool,
   `all_scopes`, descriptions) and the Creed outputs, recorded apart.
   `get`'s `link_after`/`next_after` paging is in those goldens unchanged.
8. **Creed:** `dutiesByVersion[10]`, the names test at version 10
   revision 0, `TestCreedToolsAreServed` with `memory_compile`.
9. **Real artifact:** a binary from this head on a v3.1.1-made signet:
   upgrade, `mandalore signet check`, links added, `memory_compile` and
   `bounty_prime` called over MCP, output sizes against budgets; output in
   the PR with paths as placeholders.
10. **Checks:** `bin/ci` (host form when there's no TTY, with
    `CLAUDE_CONFIG_DIR` unset), `bin/sdlc check`, `govulncheck`,
    `bin/check-current-docs`, receipts with `GOFLAGS=-count=1`, and the
    load average beside every timing.

## Departures during the build

- **The clock.** The service has no injectable clock; each compile
  attempt reads `time.Now()` afresh, so a retry after the graph moved
  sees records that took effect meanwhile. Tests that need a time inject
  revisions with their own `recorded_at`.
- **A busy compile is `store.busy`.** After three attempts that each
  found the graph moved, a compile answers `store.busy` (retryable), not
  `store.unavailable`: the store is up, only changing, and `store.busy`
  is the code that says so.
- **Droids may compile.** `memory_compile` is a read, and a droid
  connection is served reads such as `search`, so it is served compile
  too, not refused.
- **Prime's regression claim.** A no-link bounty without proposals, pucks
  or attachments does not keep 3.1.0's record sections when truncated:
  3.1.0 measured the packet without its envelope and returned 1,031
  bytes for a 1,024 budget, so the hard budget trims such a bounty
  further. The regression test compares whole answers byte for byte
  wherever base's answer fit its budget, and for over-budget cases checks
  the [R3] order: each section kept is a newest-first prefix of the whole
  answer's, and the next item didn't fit when packed. The journal packs as
  one section, so its second phase isn't checked once the first is cut.
- **Prime's property test** runs through a started server's MCP session
  (the real path, wrapper sections included), still plain-build only, 150
  random budgets for each of five bounties, one of them linked.
- **The reached cap bounds output, not work** (code review L3). Records
  are cut to the best 5,000 after the traversal, so one traversal can
  reach more before the cut. Work is bounded by the frontier cap (1,000
  records expanded per hop), the hop limit (3), and the links those
  records hold. Stopping at 5,000 mid-layer would make the kept set
  depend on the order links come back in, which breaks determinism.
- **The performance test times the service** (code review L4), not the
  server's handler as Proof 6 says: `TestCompileLatencyOnLargeSignet`
  times `Service.Compile` with the envelope's size as the budget measure,
  so MCP decoding and transport are left out. The bulk-seeded signet it
  needs is built with `internal/memory`'s test helpers, which the server
  package can't use. The reviewer accepted the figure as an answer to the
  issue's bound.
- **Conflicts pick no side in prime or compile** (code review M1, L2):
  prime's `linked` gives a move-conflicted record's contested scopes and
  a content conflict's head IDs, and compile's conflict heading names no
  one head's kind or time.
- **Self-review fixes.** `bounty_prime` keeps the newest open proposals
  when it cuts some (their IDs are random, so 3.1's ID order says nothing
  of age; the kept ones list in that order). A compile's bodies can't
  forge a record heading (a line CommonMark reads as a heading, or a
  setext underline, is escaped; code review L1 widened it) and the query
  echo is bounded after quoting. Prime sets `truncated` when a capped
  traversal may have missed linked records.
- **`all_scopes`' cost.** Ranking every matching record took 1.35 s at the
  95th percentile where nearly all 5,000 records matched, the same
  ranking `memory_context` runs (1.30 s there). The requester ruled it
  ships as is, the figures stated in the PR and release notes, with the
  ranking's cost a separate follow-up.

## Rollback

Before release: revert the PR. After 3.2.0 ships, `memory_compile` and
`all_scopes` can be removed by a later release with no data change; the
tool and option write nothing. The schema is the hard part, from #392's
step 9, and the release notes carry the requester's text:

> **Take a snapshot before upgrading.** 3.2.0 upgrades the signet's
> schema on its first start, and 3.1.x and earlier can't open the result.
> Rolling back below 3.2 means restoring the pre-upgrade snapshot: the
> `signet.db.pre-v9-<time>` file the upgrade writes beside the signet, or
> a backup or export you took before upgrading. Either loses every write
> made since the upgrade, links included. Take your own snapshot first,
> with the 3.1.x binary before upgrading:
> `mandalore signet export <signet.db> --out <archive>`. It reads a
> consistent snapshot, so the server can keep running. A rollback then
> doesn't depend on the automatic snapshot alone.

A harness fitted to Creed v10 that meets a 3.1.x server again sees
version 9 and refits back; nothing is stored.

## Evaluation fix

### Issue

Refs #393. The requester's evaluation of the 3.2.0 candidate (merge
75d7e10) found two problems with query compiles, so nothing was
nominated. This section is the plan for the fix, a new PR from that
merge; everything above stands except where this section changes it.

1. **Bounty records crowd out the answer.** With `query` and `scope`
   together, the bounty's project-state record (1.0, often 4–8 KiB) and
   its five newest records (0.7) pack ahead of the query's hits and the
   records linked to them, so the question's records lose the budget.
2. **Unused budget.** A query compile on records without links stops
   after its five query seeds and leaves much of the budget unused, which
   gives less than a plain `search` at the same size.

The requester ruled the shape of the fix (binding):

- Records come in tiers, packed in this order: the **query tier**, then
  the **backfill tier**, then the **scope tier**. Question-relevant
  records outrank the bounty's general records whenever a query is given.
- **Query tier**: the query's seeds and explicit seed IDs, and every
  record their traversal reaches, by score. Explicit seeds given with
  `scope` lead like a query, with or without one.
- **Backfill tier** (only with a query): further full-text hits in rank
  order from the first one not already placed, each followed at once by
  its one-hop linked records, at most 200 further hits.
- **Scope tier**: the bounty's project-state records and five newest
  records and every record their traversal reaches, by score.
- A record placed in an earlier tier isn't repeated in a later one. A
  later tier still traverses through it (the lead's decision on plan
  check M1): placement isn't repeated, traversal is unaffected. So scope
  state → X (placed in the query tier) → Y reaches Y in the scope tier.
- Full bodies pack in tier order while they fit, then one-line summaries
  in the same order while they fit, as today.
- `scope` alone (no query, no seeds): unchanged, byte for byte.
- The query-compile stability limit (R1) applies unchanged.

### Files that change

- `internal/memory/compile.go`:
  - The traversal loop moves out of `compileGraph` into a walk that a
    compile runs once per tier, in one read transaction, sharing the edge
    cache. Each tier walks on its own, through every record including
    ones an earlier tier placed; a record is then placed in the first
    tier that reached it, with that tier's score. The frontier cap
    applies per tier and hop. The 5,000 reached cap applies to the
    assembled list (query tier, backfill, scope tier), so backfill
    records count toward it.
  - `compileGraph` keeps its one-seed-map form for `bounty_prime`
    (`internal/memory/prime.go`), which passes a single tier and doesn't
    change: `TestPrimeFromBase`, the prime linked tests and
    `TestPrimeStaysWithinBudget` pass unchanged.
  - `compileSeeds` returns the query tier (explicit seeds at 1.0, query
    seeds at 1.0 down to 0.6) and the scope tier (state records at 1.0,
    newest at 0.7) separately.
  - A new `backfill` step, run inside the same read transaction when a
    query is given: full-text hits (`searchindex.Keyword`, the same filter
    as the query seeds, a limit of 1,000 pieces) past the records already
    placed, in rank order, each hit followed by its one-hop neighbours not
    yet placed (link weight, then recency, then record ID; at most 20 per
    hit, the inline-link limit, so a hub can't flood it), stopping after
    200 further hits.
  - **What the 200 counts**: distinct visible records taken as hits. A
    hit whose record is already placed (by the query tier or as an earlier
    hit's neighbour), withdrawn, or whose indexed text isn't its effective
    heads is skipped and not counted; neighbours don't count.
  - **What the read costs**: `Keyword` reads up to 4 × 1,000 text rows
    plus up to 1,000 identifier rows. A record can hold several pieces, so
    1,000 pieces can hold fewer than 205 distinct records; backfill then
    stops at the hits it found.
  - `renderCompile` packs the three tiers in order. The header keeps its
    counts; a query compile adds `Further hits: N.` (backfill hits shown,
    in full or as summaries) so the reader can tell traversal from
    backfill. Backfill records that don't fit aren't counted as omitted:
    nobody selected them. Scope-tier records that lose the budget to the
    backfill still count as omitted. The header is sized before packing
    at its widest: every count at the total of all tiers, backfill
    included, and `Further hits: 200.`, so the final one can only be
    shorter.
- `internal/api/remember.go`: the description says how a query compile
  orders and fills its answer, and that its backfill, like its seeds,
  depends on the full-text index (the R1 limit covers the whole answer).
- `internal/memory/compile_test.go`, `compile_perf_test.go`: the tests
  below; the perf test's queries now exercise backfill.
- Docs: the server guide's "Compiling records", design note 02, the 3.2.0
  release notes. No evaluation prompts, questions or figures anywhere.

### Order of work

1. This plan section alone, in a draft PR.
2. The tier split in `compileGraph` and `compileSeeds`, with the
   scope-only golden recorded from main before any code changes, and the
   tier tests.
3. Backfill and its tests.
4. Rendering, header and description; the property and determinism tests
   rerun unchanged.
5. Docs and release notes.
6. Re-measure p95 on 5,000 records and 15,000 links (load checked
   first); `bin/ci` with `CLAUDE_CONFIG_DIR` unset; self-review; ready.

### Risks

- **Latency.** Backfill adds a wider full-text read (up to 1,000 pieces)
  and the edges of up to 200 hits, and query compiles with backfill now
  fill the budget, so more rendering. Bounded by the 200-hit cap and 20
  neighbours per hit; the edges are read in batched, indexed queries.
  The p95 bound (200 ms at 16 KiB) is re-measured.
- **Determinism.** Every tier and the backfill are ordered by total
  orders (score, recency, record ID; full-text rank then record ID), so
  the determinism test's seed and scope cases stay byte-identical, and
  query compiles keep the R1 limit.
- **Budget.** Packing is unchanged in kind (whole blocks, measured on the
  escaped envelope, header sized at its widest), so the hard limit and
  its property test hold; the property test gains query inputs with
  backfill.
- **Scope-only output.** Must stay byte-identical; a golden recorded from
  main guards it.
- **Behaviour change for query compiles.** Bounty records now come after
  the question's records and backfill when both are given. The release
  notes describe the final behaviour.

### Proof

Unit tests on hand-built graphs, each failing on main or on a deliberate
mutation:

- the query tier packs ahead of a heavy state record when `query` and
  `scope` are both given;
- a record reached from both the query and the scope tier appears once,
  in the query tier;
- backfill order: further hits in rank order, each followed by its
  one-hop links;
- backfill hits pack ahead of a scope state record (the ruled order);
- backfill stops when the budget is full and after 200 further hits;
- no backfill without a query;
- explicit seeds with `scope` lead over the scope tier;
- a later tier traverses through a record an earlier tier placed: scope
  state → X (in the query tier) → Y places Y in the scope tier;
- `scope` alone and `seeds` alone are byte-identical to main (goldens
  recorded from main);
- a no-link query compile at 16 KiB carries at least the full bodies of
  the records keyword-only `search` (no embedder; compile is full-text
  only) shows at that budget.

`TestCompileIsDeterministic` and `TestCompileStaysWithinBudget` run
unchanged and pass. `TestCompileLatencyOnLargeSignet` re-measures p95 on
5,000 records and 15,000 links (bound 200 ms), with the load average
checked first and the figure in the PR. It includes the worst case (plan
check M2): query compiles whose terms match most of the 5,000 records (at
least 1,000 pieces, so the 1,000-piece read and the 200-hit cap both
bind), with the match count asserted and logged, their own p95 logged
beside the overall figure, and the 200 ms bound asserted on them.

### Rollback

Before release: revert the PR; 3.2.0 isn't published, and nothing is
stored differently. After release: a later release can restore the
previous ordering with no data change, since compile writes nothing.

### Departures during the build

- **The determinism test's fixture.** Its "unrelated write" linked two
  records the query input matched. With backfill a query compile shows
  every record its query matches, so that link now sits inside the answer
  and changes it, correctly. The two records now hold text the query
  doesn't match; the test's assertions are unchanged.
- **The bounty's seeds aren't backfill neighbours** (self-review): a
  scope-tier seed (a state or newest record) linked to a backfill hit
  stays in the scope tier, so if the backfill leaves it no room it counts
  as omitted, as the plan check requires.
- **The 5,000 cap after backfill** (self-review): the cap applies to the
  assembled list, so a large query tier plus a full backfill (up to about
  4,200 records) can push scope-tier records past it; they're dropped
  uncounted, and the header's "Traversal capped" line covers that case.
- **Performance figures** (`TestCompileLatencyOnLargeSignet`, load average
  about 2.2): p95 51 ms over the mixed compiles, and 47 ms for the worst
  case, one common word matching a mean of about 4,300 of 5,000 records'
  pieces, both against the 200 ms bound.

## Evaluation fix 2

### Issue

Refs #393. The requester's re-run on the candidate with the first fix
(merge 189e9af) found that a compile given `query` and `scope` still
falls short of a plain in-scope `search` on bounties without links:
it leaves out, or shows only as a summary, a record inside the bounty
that search shows in full at the same budget. This section is the plan
for the fix, a new PR from 189e9af; everything above stands except
where this section changes it.

On 189e9af a query-plus-scope compile reads the full-text index for the
bounty only, in both its query seeds and its backfill. A synthetic
diagnosis (no requester data) found the cause:

- **Ranking.** `search` orders a bounty's matches with Mandalore's own
  keyword ranker (`Store.Recall`); the compile orders them by the index's
  BM25. On synthetic bounties of 70 and 300 records the two agree on the
  relative order of only about two pairs in three, so the records each
  shows in full differ. Most records search showed in full and the
  compile didn't sat within the compile's own full-record count in
  search's order.
- **Move-conflicted records.** The index holds no scope for a record in a
  move conflict, so a scoped read never returns one, though the record
  belongs to every scope its moves name. Search lists it as a conflict.
- Not the cause: the compile's per-record overhead (about 140 bytes beside
  search's 307) fits as many full records as search.

The requester ruled (binding):

1. **In scope first.** With `query` and `scope` both given, every
   full-text ranking in the compile (the query seeds and the backfill)
   puts records inside the scope ahead of records outside it, keeping
   rank order within each group. The lead's decision: since 189e9af reads
   only the bounty, this **widens** both reads to every scope, in-scope
   records first. Links still reach other bounties from any placed
   record; the scope tier (state and newest records) stays last.
2. **In scope means graph placement** (`Placement.In`, as prime and the
   scope tier use): a record moved into the bounty is in, one moved out
   is out, and a record whose contested move scopes include the bounty is
   in.
3. **The same ranking as search**, if the two differ, for the query seeds
   and backfill, bounded for cost as ruled below (Risks): search's ranker over every matching record takes about
   1.1 s at the 95th percentile on the 5,000-record synthetic signet when
   one word matches most records, and about 160 ms for one bounty of
   about 200 matches, against compile's 200 ms bound.
4. Query alone, scope alone and seeds (with or without scope) are
   unchanged.

**The requester's ruling on 3 and on packing** (binding): the in-scope
group's best 100 records by BM25 are
reranked with search's ranker, its term statistics taken over those 100;
in-scope records below them, and every out-of-scope record, keep BM25
order. Packing keeps the compile's rule: full bodies until the first
that doesn't fit, then summaries (search instead skips a hit that doesn't
fit and tries the next). The worst-case p95 stays under 200 ms,
asserted, with the figure in the PR.

What that means in the code (the reviewer's three points before code
review):

- **Search's ranker is its keyword half only**: the ordering
  `Store.Recall` gives (`recallHeads`), which is `search`'s order without
  an embedder. Never the fused hybrid ranking, which depends on the
  embedder and the vector index and would break determinism and the R1
  wording.
- **The rerank's cost is bounded by the 100 records**: the ranker runs on
  those 100 records' heads only, never a recall over the whole bounty, so
  its term statistics cover those 100. A record among them the keyword
  ranker doesn't place among its current matches (a content or move
  conflict, or no match by its own terms) follows the reranked ones in
  BM25 order, still ahead of the in-scope records below the 100.
- **One ranking per compile** (plan check M2): one ranked list at the
  backfill's read limit (1,000 pieces for each read), reranked once. The
  query seeds are its first five, with scores 1.0 down to 0.6, given
  after the partition and the rerank (L5); the backfill walks the rest.
  There is no separate seed read or rerank, which would disagree with the
  backfill and double the cost. Without a scope, the seeds and backfill
  read as on 189e9af.
- **"Best 100 by BM25"** (L1) means Keyword's order: more of the query's
  terms exact among the identifiers first, then a text match, then BM25,
  then the item ID.
- **Ties in the rerank** (L2) go by revision ID, as search's ranker breaks
  them.
- **Conflicts in the rerank's statistics** (L3): the ranker is called as
  a scoped search calls it (the scope, exact), so a content- or
  move-conflicted record among the 100 counts toward the term statistics
  as in search, and, since search lists it as a conflict rather than a
  match, follows the ranker's matches in BM25 order.
- **Move-conflicted in-scope records** (L4) come from the in-scope read
  itself: it asks for the scope's pieces and the pieces with no scope
  (`searchindex.Filter.Unscoped`), keeping those whose placement names
  the scope, so it doesn't depend on the all-scope read's limit.
- **Packing is unchanged across the boundary**: the first record that
  doesn't fit in full switches the rest to summaries, whether it falls
  among the reranked 100 or after them.

### Files that change

- `internal/memory/compile.go`:
  - A ranked-records helper that both the query seeds and the backfill
    use. Without a scope it is today's single all-scope read. With a
    scope: an in-scope read first (the scoped filter, plus the
    move-conflicted records whose placement includes the scope, which
    that filter can't find), then an all-scope read with repeats
    removed. Records are partitioned by graph placement, in-scope first,
    each group in its ranking's order; a record ranks by its best piece.
    The in-scope read comes first so read limits never drop an in-scope
    hit behind out-of-scope pieces.
  - The rerank of the in-scope group's best 100 with search's ranker
    (as ruled), through a memory-package function that ranks
    a given set of current heads as `Store.Recall` does.
  - `CompileInput.Scope`'s schema text: a query searches every scope,
    the bounty's records first.
- `internal/searchindex`: Keyword's order as an exported comparator, to
  merge the two reads' in-scope pieces, and `Filter.Unscoped` (L4).
- `internal/api/remember.go`: the tool description.
- Tests: a new `compile_scope_first_test.go` and a new golden file for query-only
  compiles, plus a seeds-and-scope golden, both recorded from 189e9af
  before any code change; the determinism, budget and latency tests gain
  query-and-scope inputs.
- `bounty_prime` and `search` don't change.
- Docs: the server guide's "Compiling records", design note 02 and the
  3.2.0 release notes, where they say a query searches only the bounty.

### Order of work

1. This plan section, alone, in a draft PR.
2. A query-only golden (with out-of-scope matches and a backfill) and a
   seeds-and-scope golden, recorded from 189e9af's code.
3. The two-read ranking with the in-scope partition, and its tests.
4. The in-scope rerank, as ruled.
5. Tool description, schema text, docs and release notes.
6. Self-review, including an attacker pass on the ranking, `bin/ci`, and
   the worst-case timing.

### Risks

- **Cost of search's ranker.** It grows with the number of matching
  records. Full parity for a bounty's matches can pass 200 ms near 200
  matches, and for every scope it is over a second. Reranking only the
  top N BM25 records bounds it (about 0.8 ms a record), but search's
  ranker takes its term statistics from its candidate set, so it won't
  reproduce search's order exactly. The requester ruled the top-100
  rerank; the worst-case p95 with both caps binding is asserted under
  200 ms.
- **Widening reads more.** Two full-text reads instead of one: at most
  2 × (4,000 text rows + 1,000 identifier rows) for the backfill.
- **A query compile with a scope now shows other scopes' records** after
  the bounty's own, where 189e9af showed none. That's the ruling.
- **Golden drift.** Query-only, scope-only, seeds-only and seeds-and-scope
  goldens from 189e9af must stay byte-identical.

### Proof

- With query and scope, an in-scope hit packs ahead of a higher-ranked
  out-of-scope hit, in the query seeds and in the backfill.
- An in-scope match ranked below 1,000 out-of-scope pieces still leads
  (a query term equal to the bounty's ID matches every in-scope record's
  identifiers, which builds the case cheaply).
- No in-scope match: the all-scope order applies unchanged, with the same
  header shape.
- All matches in scope (plan check M1): the same records as 189e9af, in
  the reranked order, so identical to 189e9af only where the two rankers
  agree.
- A record moved into the bounty counts as in, one moved out as out, and
  a move-conflicted record naming the bounty as in.
- Ties keep Keyword's order, ending on item ID; a record with several
  pieces ranks by its best.
- Backfill: in-scope first, the 200 cap across both groups, neighbours
  unchanged (links still reach other bounties), the bounty's state and
  newest records never neighbours, the scope tier last, each record
  placed once.
- The in-scope rerank: in a bounty whose records all match (so the 100
  are the bounty), where BM25 and search's ranker disagree, the compile's
  in-scope order equals keyword-only `search`'s order on the same
  records; below the 100, and for out-of-scope records, BM25 order.
- First-misfit packing across the boundary between the reranked 100 and
  the rest.
- The worst case also covers a big bounty with thousands of in-scope
  matches for one common word, so the rerank and both caps bind, with
  the match counts stated and 200 ms asserted.
- Query-only, scope-only, seeds-only and seeds-and-scope goldens pass;
  `TestPrimeFromBase` and the search tests pass unchanged.
- Determinism and hard-budget property tests with query-and-scope inputs
  that match other scopes.
- The worst-case p95 with a scope and one common word, both caps binding,
  with match counts and load stated and 200 ms asserted; the
  `internal/server` race step re-checked against the 600 s limit.

### Rollback

Before release: revert the PR. After release: a later release can restore
the previous ordering with no data change, since compile writes nothing.

### Departures during the build

- **The determinism and budget property tests** gained query-and-scope
  inputs with matches in other scopes, as the checklist asks; the budget
  test now draws among four input shapes instead of three, so its random
  inputs differ from 189e9af's.
- **A big-bounty timing** (`TestCompileLatencyOnABigBounty`, in `bin/ci`'s
  write-scaling step): 4,000 of 5,000 records in one bounty. At load
  average about 1.5, one common word matching a mean of about 3,500
  in-scope records (4,366 pieces in all) took p95 99 ms; the large-signet
  worst case, half its compiles with a scope, rose from 47 ms to 84 ms.
  Both against the 200 ms bound.
- **Self-review folds**: tests for conflicts after the reranked matches
  (L3), ties in both orders, and the backfill's cap across both groups;
  the query field's schema text now says it searches every scope. A
  piece both reads return carries the same order keys in each (both
  reads rank by the same columns), so the merge's duplicate rule has no
  case to test today; the all-scope read's in-scope merge likewise adds
  nothing while the index's scope and graph placement agree, and is kept
  so the partition doesn't depend on that.
