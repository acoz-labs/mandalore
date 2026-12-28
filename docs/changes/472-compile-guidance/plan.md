# Plan: say when to search before memory_compile

## Issue

Refs [#472](https://github.com/acoz-labs/mandalore/issues/472). Merge only: no
release, no version bump, no candidate build.

`memory_compile` with only a query finds fewer of the needed records than
`search` with `all_scopes`. The requester ruled **guidance only**: the tool
description, the docs and the Creed will all tell agents to search first when
they don't know the scope. No behaviour changes, and the query-only form keeps
working.

In a private test on 4.0.1, the share of needed records returned in full was:

- `memory_compile` with only a query: 53% at 8 KB, 62% at 16 KB.
- `search` with `all_scopes`, its hits' full text packed to the same size: 63%
  at 8 KB, 79% at 16 KB.

### Considered and not built

Two ways to make the query-only form return what `search` ranks:

- **The `search` tool's own order, meaning included:** about 130 lines. The
  answer would vary with the embedder's state.
- **Its keyword half only:** about 90 lines. It equals `search` only when no
  embedder runs.

The requester's reasons for building neither: it is more than a small change;
it adds code and removes none, as the other forms still use all the
link-following code; it is slower on large signets; and `search` gives the
result today.

Latency on 5,000 synthetic records, on main:

- One- and two-word queries, nearly every record matching: `memory_compile`
  about 70 ms at the 95th percentile; `search` over every scope, keyword half,
  397 ms (the slowest of 10 calls).
- Six-word queries, about 3,600 records matching (the reviewer's run, on a busy
  machine): 41 ms at the 95th percentile against 250 ms.

### The Creed's version

The text joins Creed version 16 as `Revision` 1; `Version` stays 16. A rule
change normally raises `Version`, so that fitted harnesses refit. Version 16
has never been released (4.1.0 has 15), so every released installation still
refits once, from 15 to 16, and gets this rule then. Only a harness fitted to
an unreleased build of 16 isn't told. The duties don't change, so
`dutiesByVersion` stays as it is. The comment in `creed.go` will say this.

### The text

The Creed's rule on `memory_compile` becomes:

> Use `memory_compile` for "why", "what depends on" and "what's the whole
> picture" questions. If you know the `scope`, pass it. If you don't, run
> `search` with `all_scopes` first, then `memory_compile` with the `scope` it
> points to, or with the best record IDs as `seeds`. With only a query,
> `memory_compile` finds fewer of the needed records than `search` with
> `all_scopes`.

The tool description opens with the same route in the same words, so one test
can hold both, then says what each form does:

> For why, what-depends-on and whole-picture questions. If you know the scope,
> pass it. If you don't, run search with all_scopes first, then memory_compile
> with the scope it points to, or with the best record IDs as seeds. With only
> a query, memory_compile finds fewer of the needed records than search with
> all_scopes. The query-only form starts from the query's 5 best full-text hits
> in every scope and what their links reach, then adds further hits.

The rest of today's description follows, without repeating this. The whole
stays under 2,048 bytes, since some clients cut longer ones.

## Files that change

- `internal/api/remember.go`: the tool description.
- `internal/memory/compile.go`: input descriptions only. `query` says what it
  does alone and names the search-first route; `scope` says to pass it when
  known; `seeds` says the IDs can come from `search`.
- `internal/creed/creed.md`: the rule above, and the "Find" capability, which
  points to it. `internal/creed/creed.go`: `Revision` 1 and the comment.
- `docs/server.md` (compiling records) and `docs/interface.md`: the same route
  and what the query-only form does. `docs/server.md` gives the figures above.
  `docs/interface.md` also says that `search` isn't on the command line, where
  `mandalore operations` prints the same description.
- `docs/design/3.0/02-retrieval.md` and `05-mcp-surface.md`: a pointer to the
  route.
- `docs/design/3.0/06-creed-and-armorer.md`: a build decision for revision 1.
- `docs/releases/unreleased.md`: the rule, in the version 16 section, and the
  `bounty_prime` section's advice on breadth, which now passes the scope.
- `internal/server/creed_test.go`: the new test, and the existing test that pins
  version 16 to revision 0 moves to revision 1.

No recorded file changes: none holds the tool description or the Creed's text.

## Order of work

1. Add the route test and see it fail on main's text.
2. Change the description, input descriptions and Creed.
3. Change the docs and release notes.
4. Run `bin/ci`.

## Risks

- **Texts drift apart later:** the new test guards the description and the
  Creed. The docs are checked in review only.
- **Agents make two calls instead of one:** only when the scope is unknown,
  which is the case the requester's figures cover.
- **Stop rule:** if a test or rule turns out to need Creed version 17, work
  stops and the requester is told.

## Proof

- One test reads the served tool description and the Creed's rule (not the rest
  of the Creed) and requires the same three sentences in each: pass a known
  scope; otherwise `search` with `all_scopes` first, then `memory_compile` with
  the `scope` or with `seeds`; and a query alone finds fewer. Rewording either
  text fails it, so someone looks at both.
- That test fails on main. It is also shown to fail, for each text, when a step
  or a condition is removed, the order is reversed or "fewer" is turned round,
  and when the Creed's rule is gone but its words stand elsewhere.
- `TestDutiesPinnedToVersion` passes untouched, and the existing refit test
  still tells a harness on version 15 to refit and one on 16 nothing.
- Every compile test and golden passes untouched.
- The verifier reads `tools/list` and `creed_get` from a built server.

## Rollback

Revert the PR. Nothing stored changes. If version 16 has been released by then,
a revert is another Creed edit and follows the version rule again.
