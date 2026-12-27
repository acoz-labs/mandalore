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
  - A new `inflections(t)` lists the words `w` other than `t` for which
    `inflected(t, w)` or `inflected(w, t)` holds, each once. It tries twelve
    candidates and keeps those the old `inflected` accepts:
    - `inflected(t, w)` holds only for `t+s`, `t+es`, `t+ed`, `t+ing`, `t+d`
      and `t[:-1]+ing`;
    - `inflected(w, t)` holds only for `t` minus `s`, `es`, `ed`, `ing` or
      `d`, and for `t[:-3]+e` when `t` ends in `ing`.

    The code comment carries this argument.
  - `weight(t, forms)` adds `4 × (tokens[t] + identifiers[t])` and then the
    record's token count for each form. Forms are read from `tokens` only,
    never `identifiers`, as before. This is a handful of lookups instead of a
    pass over the record's words. `bm25` works out each term's forms once per
    ranking, not once per record.
  - Ranking keeps counting forms of function words ("even" adds weight to
    "evening"), as it does today.
- **Same-subject check** (`internal/memory/subjects.go`).
  - `overlap` drops function words from both sides first, as now. For each of
    `a`'s content terms, it counts one shared term if the term or any of its
    forms is among `b`'s content terms. Each term counts once, however many
    of `b`'s terms match it. The union is still `|as| + |bs| - shared`.
  - `newerFirst` keeps a memo of each word's forms for one call.
  - Ranking and `overlap` keep their own rules about function words; no shared
    helper merges them.
- **Work counter** (`internal/memory`). A hook that is nil in production
  counts word-form operations for the guard below, in each place that does
  them:
  - `weight`'s lookups;
  - `inflections`' `inflected` calls;
  - `overlap`'s lookups, with `newerFirst`'s pair checks counted separately.
- **Cut-off count** (`internal/server/tools.go`, `creed.go`).
  - When a prompt's lookup passes `contextDeadline`, `contextCall` adds one to
    a per-signet atomic counter. It logs
    `memory_context SLUG: a prompt lookup passed the 1s deadline and returned nothing (N since start)`,
    with no prompt text, session or client ID.
  - `signet_status` gains `prompt_cut_offs`, the number since the server
    started, whether or not the meaning gate is on. It is kept in memory, as
    the gate's counts are. `signetStatus` reads it without the signet's lock.
  - The count covers only the time inside the call. Time spent waiting for
    the signet's lock before the call starts isn't counted: `serve` takes that
    lock to fetch the MCP handler before the deadline starts
    ([#483](https://github.com/acoz-labs/mandalore/issues/483), out of scope
    here; this change doesn't add to that wait).
  - The hook's answer stays empty.
- **Docs.** `docs/server.md` (signet_status, with the #483 limit, and the
  per-prompt deadline) and `docs/releases/unreleased.md`. `docs/repository.md`
  gets a lesson if the work turns one up.

## Order of work

1. Add the equivalence tests, then make the word-form change in `memory.go`.
   The tests keep the old `inflected`, `weight` and `overlap` as reference
   copies (Proof, item 1).
2. Make the same-subject change.
3. Add the work counter and its guard (Proof, item 4).
4. Add the comparison against main on a generated corpus (Proof, item 3).
5. Add the cut-off counter, the log line, the status field and their tests.
6. Add the opt-in latency test, measure, update the docs and run `bin/ci`.
7. After code review approves, and when the lead asks: build the darwin_arm64
   candidate from the final head into the handoff folder, with its commit and
   sha256 (acceptance 6). The PR merges only on the requester's go, after they
   have replayed real prompts against it.

## Risks

- **A changed answer.** The new code must accept exactly the words `inflected`
  accepts. The candidate list is a superset that the old `inflected` filters.
  Old and new are compared at three levels: the reference tests, the committed
  goldens and the comparison against main.
- **The race step's time.** New tests in `internal/server` add to a race step
  that is close to its limit. The corpus comparison and the latency test skip
  under the race detector (`plainBuildOnly`) and join `bin/ci`'s plain step. I
  will report each race part's time.
- **Log privacy.** The cut-off line is a fixed format with only the signet's
  slug and a count. A test fails if any part of the prompt appears in the log.

## Proof

1. **Word forms, exhaustively.** The test enumerates every word over a small
   alphabet: `a e d s i n g`, one non-ASCII letter, a digit, `.`, `-` and `_`.
   Bases go up to 5 characters, and words up to 5 plus the longest suffix.
   - **Old and new `inflected`:** compared pair by pair.
   - **`inflections(t)`:** equals the set of words `w` other than `t` that
     either old `inflected` call accepts with `t`, with no duplicates.
   - **Named cases:** the 3/4-letter cut-off on both sides (`uses`→`use`
     refused, `bases`→`base` accepted), a word reachable two ways (`based` as
     `bas+ed` or `base+d`) and `ing`→`e` (`making`→`make`).
   - **Reference `weight` and `overlap`:** compared with the old code on
     random records and pairs. Named tests fail if any of these changes:
     - `t` counts as its own form;
     - a form counts twice;
     - identifiers count as forms;
     - `overlap` matches a function word ("even" against "evening");
     - `overlap` counts a term twice when two of the other side's words match
       it.
2. **Public sets.** The existing byte-identity goldens must still pass
   unchanged: `context-from-4.0.2-*` and the gate golden from 5973e129. So must
   every other test.
3. **Generated corpus against main.** `bin/context-golden-476` runs main's code
   (ba2254d9) in a temporary worktree, over a generated synthetic signet. The
   driver test file is copied in unchanged and uses only code main has.
   - **Corpus:** about 400 records and 400 prompts, from a few bytes up to
     2,400 bytes. It has inflected forms, punctuation, capitalised names,
     questions and non-ASCII words. It also has duplicate records, which tie
     exactly, and decision and preference families on one subject, some told
     apart only by inflection.
   - **What is recorded:**
     - `memory_context`'s text with no ranking, with a fixed meaning ranking,
       and through the meaning gate with `bin/context-golden-gate`'s fixed
       stand-in scores;
     - every packet `recallPrompt` builds: matches in order, conflicts, and
       strength, evidence, anchor, incidental, titled, newer, unfound and
       absent names, floats at full precision (`'g', -1`);
     - `RecallScopeEvery`'s full order and measures;
     - the record order `memory_compile` returns for a share of the prompts.
   - **Coverage counts:** the test counts the cases the change touches and
     fails if any count is zero:
     - exact ties broken by revision ID;
     - same-subject pairs `newerFirst` places;
     - prompts over 2,048 bytes cut mid-character;
     - matches made only through an inflection;
     - lone matches on a generic word.
   - **Planted break:** in the PR, I will drop one of `inflected`'s suffixes
     and show the test failing on it.
4. **Work guard (criterion 4).** A test in `internal/memory` counts word-form
   operations through `Store.Recall`, with each counter reported separately:
   - for `weight`, per prompt term and per candidate, the count stays under a
     fixed bound whether records have 20 words or 500;
   - for `overlap`, per pair checked, the count stays under the same kind of
     bound over summary and body lengths;
   - doubling the prompt's terms at most doubles the work;
   - every counter is above zero at both sizes.

   In the PR, I will show the guard failing with the old per-word `weight`
   loop put back, and separately with the old pairwise `overlap`.
5. **Latency (criterion 2).** An opt-in test (`MANDALORE_CONTEXT_TIMING=1`,
   never in `bin/ci`) builds the 1,000-record synthetic signet and times
   2,048-byte prompts. It measures end to end through a started server's MCP
   `memory_context` (the acceptance figure), with the in-process figure beside
   it, keyword-only with no embedder.
   - I run main and this branch back to back in one `slot --exclusive`.
   - I report p50 and p95, the terms kept per prompt, and the load average at
     each run's start and end.
   - If p95 isn't under 100 ms without changing any answer, I stop and report
     the numbers.
6. **Cut-offs (criterion 3).** With a short deadline and the signet's lock
   held, as `TestLookupPastTheHardDeadlineReturnsNothing` does:
   - the answer is empty in both the default hook shape and `shape: text`;
   - `signet_status`, read while the lookup still holds the lock, shows
     `prompt_cut_offs` going from 0 to 1, with the gate off;
   - the log has exactly the fixed line, and none of the prompt's words;
   - a call whose client cancels is not counted;
   - a late answer is still not delivered (the existing tests).
7. **No schema change (criterion 5).** The diff touches no schema step, and
   `bin/ci`'s schema checks pass.
8. `bin/ci` passes in full, with each race part's time reported.

## Rollback

Revert the merge. Nothing is written to disk: the cut-off count lives in
memory, and the new `signet_status` field disappears with the revert.
