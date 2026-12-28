# Plan: memory_compile with only a query returns what search ranks

## Issue

Refs [#472](https://github.com/acoz-labs/mandalore/issues/472). Merge only: no
release, no version bump, no schema change.

`memory_compile` with a query and no scope or seeds will return the records
`search` with `all_scopes` ranks, in that order, in full text within the
budget, without following links to choose them.

**The requester has two decisions to make: which ranking to match (1), and
whether this is still worth doing given what it doesn't remove (2).** We
recommend option A for the first and going ahead for the second.

### Decision 1: which `search` ranking

The `search` tool joins keyword ranking with ranking by meaning when the
server's embedder is up. `memory_compile` has never used meaning.

- **A. The `search` tool's own order, meaning included (recommended).** It is
  the only option that always meets acceptance 1.
  - Code: about 130 lines, 40 of them in the server to pass the meaning
    ranking in.
  - Latency: B's, plus embedding the query, which is cut off at 150 ms.
  - Same input, same text: no longer promised for this form. If the embedder
    is down or misses the 150 ms, the answer falls back to keyword order, as
    `search` does. The tool description will say so.
- **B. The keyword half only.** It equals `search` only when no embedder runs.
  - Code: about 90 lines.
  - Latency: below.
  - Same input, same text: kept while no record changes or takes effect.

With either, `mandalore call memory_compile` ranks by keyword only, because
the command has no embedder. With A it can therefore differ from the server.

If the private test's 63% / 79% for `search` came from a server with the
embedder on, B may not reach those figures.

### Decision 2: this adds code and removes almost none

The issue expects link-following and backfill code to become unused. **None of
it does.** A query with a scope, and a query with seeds, still use all of it,
and both must stay unchanged. The change adds about 130 lines beside it.

We think that is still a small change: one new path, with the other forms'
code untouched. If the requester disagrees, the fallback is guidance only:
tell agents to use `search` when they don't know the scope.

One effect to accept: "why" and "what depends on this" asked with only a query
will no longer bring in linked records. The answer lists links as pointers, and
the agent compiles again with those IDs as seeds.

### Latency

Measured on main (4e68b8fc) with the existing test on 5,000 synthetic records
and 15,000 links, load average about 23, 95th percentile:

- `memory_compile` today: 68 ms over mixed inputs, 71 ms for one common word.
- `search` over every scope, keyword half, two common words: 397 ms. That is
  the slowest of 10 calls, and nearly every record matches.

So the worst case goes from about 70 ms to about 400 ms, plus up to 150 ms with
A. That passes the 200 ms target, which is printed and not enforced. The call
holds the signet's lock for that time, as `search` does today. A query matching
few records should cost less, but that isn't measured. The figure works out at
under 0.1 ms a matching record, so the 0.8 ms in `docs/repository.md` is out of
date (it predates #476).

### What the answer looks like

- **Records:** the first 50 of the ranking, the most `search` can return. Each
  is written in full if it fits; one that doesn't is skipped and the next is
  tried.
- **Summary lines:** after all 50 are tried, skipped records get one line each,
  in rank order, while there is room. They never cost a full record its place.
- **Conflicts:** first, marked `not resolved` with every head, as compile shows
  them now. `search` gives them no rank and also packs them first. At most 10,
  `search`'s default limit. Putting them last would hide them whenever the
  budget fills.
- **Withdrawn records:** never shown, as now.
- **Header:** `Records: N in full, N as summaries, N omitted` stays. Omitted
  counts the conflicts and ranked records tried (at most 10 and 50) that appear
  in neither form. `Hops` and `Further hits` are left out, as neither applies.
  `hops` is still checked for 1 to 3, then ignored.
- **Links:** each full record lists its links to other records in the answer
  and counts the rest, as now.

### Other forms

- A query with seeds and no scope counts as the seeds form and is unchanged.
  It is why the unscoped branch of the old ranking stays.
- **Dotted names (#473):** this form uses `search`'s own two rankings (as typed,
  then by main part) and its joining rule: the typed order holds through the
  last record shown that has the whole name. "Shown" depends on what fits, so
  the order can differ from a given `search` call when the two show different
  whole-name records. If the join would drop or shorten a whole-name record,
  the answer without main parts is given, as now.

## Files that change

- `internal/memory/compile.go`: the new path for a query alone, using the
  ranking code `search` uses, and skip-and-try-next packing. About 90 lines.
- `internal/server/tools3.go`, `internal/server/evaluation.go` (A only): pass
  the meaning ranking in. About 40 lines.
- `internal/api/remember.go` and the input descriptions in `compile.go`: what
  each form does, and what `hops` applies to.
- `docs/server.md`, `docs/retrieval.md`, `docs/interface.md`,
  `docs/design/3.0/02-retrieval.md`, `docs/releases/unreleased.md`, and the
  latency note in `docs/repository.md`.
- `internal/creed/creed.md`: its tool list says compile follows links from a
  query. That line is corrected; the duties don't change.

### Existing tests that change

Scope-only and seeds-only goldens stay untouched. These tests pin the behaviour
the issue replaces:

- `TestCompileQueryWithoutScopeUnchanged`: 16 of its 26 recorded answers are for
  a query alone and are removed. The other 10 (seeds with a query, seeds with a
  scope) stay byte for byte.
- `TestSpeedCorpusUnchangedFromBa2254d9`: its 36 compile answers are all for a
  query alone, recorded from old code, and are removed. The rest stay.
- `TestCompileBackfillOrder`, `TestCompileBackfillStops`,
  `TestCompileBackfillNeighbourCap`: moved to a query with a scope or seeds,
  which still backfill.
- `TestCompileSeedsComeFromTheJoinedList`,
  `TestCompileFallsBackWhenTheHeaderGrows`, `TestVersionsAndIDsStayWhole`,
  `TestCompileWholeNamePlacesNeverMove`, `TestNoMainPartNoExtraRanking`: their
  comparison helper or counter assumes the old ranking. Each keeps its rule,
  on a form that still uses that ranking or against the new one.
- `TestCompileLatencyOnLargeSignet`: expects `Further hits` for a query alone,
  and its work limits (SQL statements, rows, pages, allocations, word lookups)
  were set without this ranking. A query alone gets its own measured limits, so
  the other forms' limits aren't loosened.
- May change, found by running: `TestCompileNoInScopeMatch` (compares with a
  query alone) and, with A, `TestSearchAllScopesFindsABountyRecord` (meaning
  may add a record).

## Order of work

1. Add failing tests for order, skipping and conflicts.
2. Add the new path, then the meaning ranking if A is chosen.
3. Move or trim the tests above, in a commit of their own.
4. Measure latency and set the work limits; update docs and descriptions.
5. Run `bin/ci`, then build the candidate for the requester.

**Stop rule:** if production code passes about 200 lines, or an unchanged form's
golden moves, work stops and the requester is told.

## Risks

- **Slower on large signets:** see Latency. The work limits catch growth.
- **"Why" questions asked by query alone lose linked records:** the description
  and Creed line send agents to seeds or a scope for those.
- **A write between ranking and rendering:** both use one loaded graph, and the
  existing retry applies. A record known only to the meaning ranking and absent
  from that graph is dropped.

## Proof

Each new test must fail on main:

- Compile's order equals `search` with `all_scopes` at limit 50, on random
  synthetic signets. With A, also through a started server with the fake
  embedder up, and with it down.
- A record too large for the budget is skipped and a later one appears in full;
  skipped ones follow as summary lines.
- A linked record that doesn't match the query is absent.
- A matching conflict shows every head, a withdrawn record never appears, and
  random budgets are never exceeded.
- A dotted name keeps its whole-name record first.

The verifier runs the built server and `mandalore call` on a synthetic signet.
Before merge, the requester gets a darwin_arm64 build of the PR head, with its
commit and sha256, reruns the private test on a copy, and gives the go.

## Rollback

Revert the PR. Nothing stored changes, so there is no data step.
