# Plan: faster prompt lookups, and counted deadline cut-offs

> **Speed only.** Every prompt gets the same records in the same order, byte
> for byte. No schema change and no new state on disk.

## Issue

Refs #476. A prompt lookup (`memory_context`, event `prompt`) gets slower with
each term in the prompt; a long prompt can pass the 1 s deadline and come back
empty with nothing to say so. This makes the lookup's cost independent of
record length and counts every cut-off.

## Profile (synthetic data)

A 1,000-record synthetic signet (varied made-up words, inflected English
words, versions, hyphenated names, non-ASCII words; bodies of 20 to 120
words), 20 prompts per size, in-process, warm read cache, on main (ba2254d9).
The machine was busy (load average 23 to 31), so the figures are for shape,
not for the 100 ms bound:

| Prompt bytes | Terms kept | p50 | p95 |
| --- | --- | --- | --- |
| 64 | 7 | 241 ms | 378 ms |
| 256 | 24 | 671 ms | 837 ms |
| 512 | 49 | 1.06 s | 1.43 s |
| 1,024 | 97 | 2.12 s | 2.87 s |
| 2,048 | 189 | 3.11 s | 5.71 s |

The cost grows linearly with the prompt's terms. The CPU profile confirms the
issue's guess:

- `termIndex.weight` takes 81% of the CPU (cumulative). For each prompt term
  and each candidate record, it walks every word of the record and calls
  `inflected` twice per word. The work is terms × records × words per record.
- `inflected` itself is 75% (cumulative). Most of that is building
  `base + word` and `base + suffix` strings (`runtime.concatstrings`, 50%).
- Once `weight` is fixed, the next cost is the same-subject check that puts a
  newer decision ahead of an older one (`newerFirst` → `onOneSubject` →
  `overlap`). It compares every pair of summary words with `inflected`, and
  more prompt terms rank more records, so it grows too. It was 5% before and
  became about 70% of a lookup after the first fix.

A throwaway prototype of the three changes below brought a 2,048-byte prompt to
65 ms p50 and 78 ms p95 at load average 31.

## Files that change

- **Word-form matching** (`internal/memory/memory.go`).
  - `inflected` stops building strings: it compares lengths, prefixes and
    suffixes, with the same answers.
  - A new `inflections(t)` lists the words `w` for which `inflected(t, w)` or
    `inflected(w, t)` holds. Each such word is `t` with one of `inflected`'s
    suffixes added or removed, so it tries those few candidates and keeps the
    ones `inflected` accepts.
  - `weight(t, forms)` adds up the record's count for each of those forms (a
    handful of lookups) instead of walking the record's words. `bm25` works out
    each term's forms once per ranking, not once per record.
- **Same-subject check** (`internal/memory/subjects.go`). `overlap` looks each
  word's forms up in the other set instead of comparing every pair.
  `newerFirst` keeps a memo of each word's forms for the duration of one call.
- **Work counter** (`internal/memory`). A hook that is nil in production
  counts the word-form operations (lookups and `inflected` calls), for the
  guard below.
- **Cut-off count** (`internal/server/tools.go`, `creed.go`).
  - When a prompt's lookup passes `contextDeadline`, `contextCall` adds one to
    a per-signet counter. It logs
    `memory_context SLUG: a prompt lookup passed the 1s deadline and returned nothing (N since start)`,
    with no prompt text, session or client ID.
  - `signet_status` gains `prompt_cut_offs`, the number since the server
    started. It is kept in memory, as the gate's counts are.
  - The hook's answer stays empty.
- **Docs.** `docs/server.md` (signet_status and the per-prompt deadline) and
  `docs/releases/unreleased.md`. `docs/repository.md` gets a lesson if the work
  turns one up.

## Order of work

1. Add the equivalence test and the work guard first, then make the word-form
   change in `memory.go`. The equivalence test keeps the old `weight` and
   `inflected` as reference copies and compares them with the new code on
   random and edge-case words.
2. Make the same-subject change, with the same kind of reference test for
   `overlap`.
3. Add the comparison against main on a generated corpus (Proof, item 2).
4. Add the cut-off counter, the log line, the status field and their tests.
5. Add the opt-in latency test, measure, update the docs and run `bin/ci`.

## Risks

- **A changed answer.** The new code must accept exactly the words `inflected`
  accepts. The candidate list is a superset that `inflected` itself filters,
  and three checks compare old and new: the reference tests, the committed
  goldens and the comparison against main.
- **The race step's time.** New tests in `internal/server` add to a race step
  that is close to its limit. The corpus comparison and the latency test skip
  under the race detector (`plainBuildOnly`) and join `bin/ci`'s plain step. I
  will report each race part's time.
- **Log privacy.** The cut-off line is a fixed format with only the signet's
  slug and a count. A test fails if any part of the prompt appears in the log.

## Proof

1. **Public sets.** The existing byte-identity goldens must still pass
   unchanged: `context-from-4.0.2-*` and the gate golden from 5973e129. So must
   every other test.
2. **Generated corpus against main.** `bin/context-golden-476` runs main's code
   (ba2254d9), in a temporary worktree, over a generated synthetic corpus: 500
   records and 400 prompts with lengths from a few bytes up to 2,048, inflected
   forms, punctuation, capitalised names, questions and non-ASCII words. It
   records each answer's record IDs in order and the answer text's sha256. A
   test compares this tree's answers with that recording. In the PR, I will
   plant a ranking change (dropping one of `inflected`'s suffixes) and show the
   test failing on it.
3. **Work guard (criterion 4).** A test in `internal/memory` counts word-form
   operations for a recall:
   - per prompt term and per candidate, it stays under a fixed bound whether
     records have 20 words or 500;
   - doubling the prompt's terms at most doubles the work.

   In the PR, I will put the old per-word loop back and show the guard
   failing.
4. **Latency (criterion 2).** An opt-in test (`MANDALORE_CONTEXT_TIMING=1`,
   never in `bin/ci`) builds the 1,000-record synthetic signet and times
   2,048-byte prompts through a server's `memory_context` call. I will run it
   with `slot --exclusive` on this branch and on main, and report p50, p95 and
   the load average. If p95 isn't under 100 ms without changing any answer, I
   stop and report the numbers.
5. **Cut-offs (criterion 3).** With a short deadline and the signet's lock
   held, as `TestLookupPastTheHardDeadlineReturnsNothing` does:
   - the answer is an empty hook result;
   - `signet_status`'s `prompt_cut_offs` goes from 0 to 1;
   - the log has exactly the fixed line, and none of the prompt's words.
6. **No schema change (criterion 5).** The diff touches no schema step, and
   `bin/ci`'s schema checks pass.
7. `bin/ci` passes in full, with each race part's time reported.

## Rollback

Revert the merge. Nothing is written to disk: the cut-off count lives in
memory, and the new `signet_status` field disappears with the revert.
