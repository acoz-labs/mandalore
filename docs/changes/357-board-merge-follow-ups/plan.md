# Plan: board-merge follow-ups from #341 and #346

## Issue

Refs #357 (from #341, #346 and PR #350). Five loose ends, as the requester
decided on the issue: (a) the owner-rewrite board test waits on the page's
stream instead of sleeping; (b) #346's plan describes `BoardLosers` as it
is; (c) the Excalidraw upgrade steps recheck the page model's copied
defaults; (d) the cost of reading a board as it stood at `base_seq` is
measured at 100,000 board changes, with an index only if needed; (e) the
delete-all guard refuses a whole-scene save that deletes every element the
agent read, including deletes sent explicitly on elements unchanged since
the read.

**The index is accepted** (the requester, relayed by the lead on
2026-12-03): `board_changes_by_element` on `(block_id, element_id, seq)`
is schema step 8, the next after main's step 7; #371 takes no schema step.
At 100,000 board changes, the index takes reading one element as it stood
at `base_seq` from 10.6 ms to 0.19 ms, and the per-element query below
takes it to 0.02 ms (the benchmark on the built branch, below). The (e)
refusal shape below is accepted as planned, with plan review's
corrections folded in.

### (d) What the measurement shows

`elementsAt` reads, for the elements another writer changed after the
agent's `base_seq`, the copy that stood at `base_seq`. Its query filters
`board_changes` by `block_id` and `seq <= base_seq` using the primary key
`(block_id, seq, element_id)`, then by element ID: it walks every change
of the board up to `base_seq`. Nothing prunes `board_changes`, so the walk
grows with the board's whole history, without bound.

The index alone is not enough. With `(block_id, element_id, seq)`, the
grouped query (`max(seq) … element_id IN (…) GROUP BY element_id`) seeks
each element but then walks all of that element's changes up to
`base_seq`, so its cost still grows with the history of the elements
checked. A separate `SELECT max(seq) FROM board_changes WHERE block_id = ?
AND element_id = ? AND seq <= ?` per element uses SQLite's min/max
shortcut and reads one index entry (`SEARCH board_changes USING COVERING
INDEX … (block_id=? AND element_id=? AND seq<?)`). That form's cost depends
on the number of elements checked, not on the history.

Method: a Go test in `internal/memory` built the board through the real
write paths (one agent save, then page edits through `ApplyBoardEdits`) to
100,000 change rows, in two shapes: 100 elements changed 1,000 times (long
per-element histories), and 10,000 elements changed 10 times. It timed the
lookup (mean of 5 calls, in the writer's transaction, including the read of
each element's stored row) for 1, 100 and every element, at `base_seq` 1
and at the latest seq less one: today's query without and with a temporary
index, and the per-element query with it. Machine: a shared macOS
development machine, load average 6.3–8.5 (other jobs running), so the
absolute figures are high; the ratios are the finding.

| Board | Elements checked | `base_seq` | Today | Today + index | Per element + index |
| --- | --- | --- | --- | --- | --- |
| 100 × 1,000 changes | 1 | latest − 1 | 10.6–11.1 ms | 0.19 ms | 0.04 ms |
| 100 × 1,000 changes | 100 | latest − 1 | 56–61 ms | 17 ms | 1.8 ms |
| 100 × 1,000 changes | 100 | 1 | 0.95 ms | 1.25 ms | 1.8–2.0 ms |
| 10,000 × 10 changes | 1 | latest − 1 | 9.2–9.8 ms | 0.04 ms | 0.03 ms |
| 10,000 × 10 changes | 100 | latest − 1 | 12.8–13.4 ms | 1.2 ms | 1.7 ms |
| 10,000 × 10 changes | 10,000 | latest − 1 | 158–163 ms | 145–147 ms | 167 ms |

A whole-scene agent save of the 100-element board costs 1.7 ms in the same
run, so today one element someone else changed since the read adds about
six times the save's own cost at 100,000 changes, and ten times that at a
million. That breaks the repository's rule that a query a write runs reads
by an indexed column (`docs/repository.md`, #301/#320). With the index and
the per-element query, the lookup costs about 0.02–0.04 ms per element
checked, whatever the history's length. Checking every element of a
10,000-element board stays about 150–170 ms in every form: that is one
lookup and one row read per element, which grows with the save, not the
history.

Rerun on the built branch with the benchmark
(`BenchmarkElementsAtAfter100kChanges`, `go test -run '^$' -bench
ElementsAtAfter100kChanges ./internal/memory`), load average 6.7–7.8, the
per-element query with the index:

| Board | Elements checked | `base_seq` 1 | `base_seq` latest − 1 |
| --- | --- | --- | --- |
| 100 × 1,000 changes | 1 | 0.018 ms | 0.018 ms |
| 100 × 1,000 changes | 100 | 1.75 ms | 1.78 ms |
| 10,000 × 10 changes | 1 | 0.018 ms | 0.017 ms |
| 10,000 × 10 changes | 100 | 1.77 ms | 1.75 ms |
| 10,000 × 10 changes | 10,000 | 187 ms | 179 ms |

The benchmark's loop times single lookups more finely than the probe's
mean of 5, so one element reads 0.018 ms here against the probe's
0.03–0.04 ms; the history no longer shows in any row.

## Files that change

- **The owner-rewrite test** (`internal/server/board_test.go`,
  `TestOwnerChangeBeatsTheServersRewrite`): the stream is applied by
  `pageScene.follow`; before the first send the test reads the board's seq
  and waits for the stream's connect scene (`pageScene.connected`), so
  every later write's puck event reaches the page. The two 300 ms sleeps
  become: read the board's seq, wait until the page has applied it
  (`pageScene.reach`), resend what is unsaved, and fail after 10 rounds
  still unsaved; then one more `reach` before comparing. The test also
  counts each element the server answers as stale and requires every
  owner change to have lost its tie once, so it proves the tie it means to
  force instead of assuming it.
- **#346's plan** (`docs/changes/346-edit-reply-bounds/plan.md`, the store
  bullet at lines 134–136): `BoardLosers` returns the losers among
  `elements`, in the order given, each with its stored copy's size in
  bytes.
- **The Excalidraw upgrade steps** (`docs/development.md`, "The vendored
  Excalidraw"): the "Updating Excalidraw" bullet gains a step: recheck the
  five defaults the board tests' page model copies from Excalidraw's
  `restoreElements` (`x`, `y`, `width`, `height` 0 and `strokeColor`
  `#1e1e1e`, in `excalidrawRestored`) against the new version's
  `restoreElementWithProperties`, and update them and the version named in
  that helper's comment.
- **The index** (`internal/signetdb/schema.go`, `signetdb.go`'s step
  list): step 8,
  `CREATE INDEX board_changes_by_element ON board_changes(block_id,
  element_id, seq)`, indexes only, with the step's doc comment naming
  #357. The upgrade tests' step-index list (`stepIndexes` /
  `indexesAfter` in `schema_upgrade_test.go`) gains it.
- **`elementsAt`** (`internal/memory/board.go`): the grouped `IN (…)`
  query becomes one `SELECT max(seq) FROM board_changes WHERE block_id = ?
  AND element_id = ? AND seq <= ?` per element, held in a named constant
  (as `boardLoserQuery` is for #346), followed by the existing read of that
  row by primary key. An element with no change at or before `base_seq`
  (a NULL max) is left out, as now.
- **A query-plan test** (`internal/memory`): runs `EXPLAIN QUERY PLAN` on
  that same constant, the exact SQL the code runs, with real arguments for
  several elements in turn, and requires `SEARCH … USING COVERING INDEX
  board_changes_by_element` with no `SCAN`, as the repository asks for an
  index a write depends on.
- **A benchmark** (`BenchmarkElementsAtAfter100kChanges`, `internal/memory`):
  the measurement above, kept so the figure can be rerun; `bin/ci` doesn't
  run it. It covers the long-history shape (100 × 1,000) at 1 and 100
  elements, and the wide shape (10,000 × 10) at 1, 100 and 10,000, at
  `base_seq` 1 and latest − 1.
- **The delete-all guard** (`internal/memory/board.go`, `mergeAgent`):
  - An element that stood live at `base_seq` and is unchanged since counts
    as kept only when the agent sends it live. Sent deleted, it counts as
    an explicit deletion.
  - The deletion count is the elements left out (`gone`) plus those
    explicit deletions.
  - The check of elements someone else changed since `base_seq` and the
    agent sent back as they now stand (`since`) is skipped today when
    `keptRead || len(gone) == 0` (line 238). It becomes `keptRead ||
    len(gone)+explicit == 0`, so such an element still counts as kept when
    the only deletions are explicit (plan review, medium 1).
  - The guard refuses a whole-scene save whose deletion count is at least
    one and that keeps none of the elements it could have read.
  - The refusal stays the generic `input.invalid` text, which says to read
    the board or send `partial: true`, with the deletion count (`gone` plus
    explicit), not `len(gone)`. "Delete all N elements" becomes "delete N
    elements", since the elements changed since aren't deleted. No other
    detail reaches the agent.
  - The function's doc comment and the design note
    (`docs/design/3.0/07-pucks-and-holotable.md`, "Agents send the scene
    they want") say deletes sent explicitly count.
- **The 3.0.0 release-notes draft** (`docs/releases/3.0.0.md`, "For the
  3.0.0 release PR"): a pre-release signet builds the new index once, at
  its first start on this release (schema step 8), which takes reading an
  element as it stood at an agent's read from 10.6 ms to 0.19 ms at
  100,000 board changes, and to 0.02 ms with the per-element query. The
  first backup drill after that upgrade can fail with "signet schema 7;
  this binary reads 8 only after upgrading it" until the server's first
  backup upload after start.
- **Tests for (e)** (`internal/memory/board_test.go`): below, under Proof.
- **The backup drill test across the to-do drop**
  (`internal/backup/upgrade_drill_test.go`, `stepSixTodos`): it rolls the
  latest signet back to step 6 by hand, so it also drops step 8's index;
  without that, step 8 fails on reopening ("index board_changes_by_element
  already exists"). Found by `bin/ci`.
- **Repository lessons** (`docs/repository.md`): only what the lead passes
  on, per the implement process.

### (e) Exactly which saves change

Refused now, accepted before: a whole-scene save (not `partial: true`)
that keeps live none of the elements that stood live at its `base_seq`,
and sends at least one of them, unchanged since `base_seq`, with
`isDeleted: true`. Three shapes, and a fourth the attacker pass found
(below):

1. Every element it read is sent deleted and none is left out. Before,
   nothing was left out, so the guard never looked; the board was emptied.
2. Some elements it read are sent deleted and the rest are left out.
   Before, the first explicit delete counted as "kept", so the guard let
   the save empty the board.
3. Some elements it read are sent deleted, and the rest were changed by
   someone else since `base_seq` and are left out or sent deleted. Before,
   it was accepted: the unchanged ones were deleted and the changed ones
   survived. Now it is refused, as the same save is already refused when
   the unchanged ones are left out rather than sent deleted.

4. (Added after the attacker pass on the code.) The only read element it
   sends live is one someone else deleted since `base_seq`; the rest are
   left out. Before, that element counted as kept, but the other delete
   stands, so the save emptied the board with no conflict listed. Now an
   element someone else changed since counts as kept only if it is still
   live; the same element sent live beside another kept element is still
   accepted.

Any of the shapes may also add new elements (replacing the board); that is
refused too, as it already is when the old elements are left out.

Unchanged: any save that keeps at least one element it read live
(unchanged, changed, or changed since by someone else and sent back as it
was read, changed, or as it now stands); every `partial: true` save, which
stays the documented way to delete elements explicitly, including all of
them; a save that deletes nothing; a save to a board where nothing stood
live at `base_seq`; the page's own edits, which don't go through
`mergeAgent`. An element changed by someone else since `base_seq` and sent
deleted already counted as not kept, and it still isn't deleted (the other
change stands).

## Order of work

1. (b) and (c): the two doc fixes.
2. (a): the test rewrite; run it `-race -count=100` under load; the
   mutation runs.
3. (e): the failing tests first, then the guard change, then the
   mutations.
4. (d): the schema step, the upgrade-test list, the per-element query,
   the query-plan test and the benchmark; the figure rerun on the built
   branch; the release-notes entry.
5. Docs: the design note and `mergeAgent`'s comment for (e); the plan
   updated if the work departs from it.
6. `bin/ci`, `bin/sdlc check`, govulncheck; the self-review pass against
   `REVIEW.md`; a fresh-context attacker subagent on the diff (what can
   still delete everything an agent read, what bound is missing).

## Risks

- **(e) refuses a save an agent makes on purpose.** An agent that wants to
  clear a board with a whole-scene save of tombstones now gets the
  refusal, which already tells it to send `partial: true`. No agent
  instructions or tool text describe a whole-scene clear (the `puck_save`
  description already points to `partial: true` for explicit deletes), so
  nothing documented breaks.
- **(e) moves where the guard's input comes from**, so a mistake could
  refuse ordinary saves. Plan review showed the existing `TestBoard*` and
  `TestPuck*` tests don't catch the `since` mistake (medium 1), so the
  existing tests passing is not enough: the accepted rows below,
  including the one plan review found, carry that proof, each with a
  mutation that fails it.
- **(d) the schema step** upgrades every signet on first start of the new
  binary: an index build over `board_changes`, whose size is every board
  change ever made; seconds at most for the sizes measured. The upgrade
  snapshot (`signet.db.pre-v<latest>-…`) is taken as for every step. The
  first backup drill after the upgrade fails until the server's first
  upload starts a generation at the new schema, as after #366; the
  release-notes draft says so. The index adds one index entry per change
  row (block ID, element ID, seq).
- **(d) the per-element query** runs one statement per checked element
  instead of one for all; at 100 elements with a short history it is about
  1 ms slower than today (1.8 against 0.95 ms at `base_seq` 1), and it
  removes the history-length term everywhere else.
- **(a) could expose a product race** once the sleeps stop masking it. If
  it does, I stop and report to the lead before changing product code.
- **Load-sensitive timings**: no new wall-clock assert. The benchmark
  measures and asserts nothing; the query-plan test asserts the plan, not
  time.

## Proof

- **(a) deterministic:** the test has no sleep and no time assert; every
  wait is on the page's own stream (`reach`, `connected`), bounded only by
  the test binary's deadline (`deadlineNear`). Run `GOFLAGS=-count=1 go
  test -race -count=100 -timeout 30m -run
  'TestOwnerChangeBeatsTheServersRewrite$' ./internal/server`. For the
  whole loop, a load script runs `go test -race ./internal/memory` again
  each time it finishes; I record that script's PID and stop it by that
  PID when the loop ends, and note the load average in the PR. The only
  randomness left is the server's nonce: `nonce()` draws from [0, 2^31),
  and the owner's tie goes the other way only if the server draws 2^31 − 1
  (which loses to the owner's 2^31 − 2), or 2^31 − 2 (an equal nonce),
  about one chance in 10^9 per element. Mutations, each run and shown
  failing in the PR: (1) the page model's reapply removed (`receive` takes
  the server copy over an unsaved change), so the stored-board check
  fails; (2) the owner's change sent with a winning nonce (0) instead of
  `losing`, so the "every owner change lost its tie once" assertion fails.
- **(e):** a test with real saves through `SavePuckIdempotent`, on a board
  of elements the agent read, each save's effect read back from the store.
  - Refused rows: shapes 1, 2 and 3 above, and shapes 1 and 2 with a new
    element added. Each is refused with `input.invalid` and leaves every
    element live (so a refusal that came after the tombstones were written
    would fail it).
  - The refusal's count: shape 1's refusal names the number of elements it
    sent deleted, not 0.
  - A control row makes shape 1's deletion with `partial: true` and checks
    the board is empty.
  - Accepted rows:
    - one read element kept live and the rest sent deleted: the rest are
      deleted;
    - an element changed since and sent deleted, plus one read element
      kept live: the changed one isn't deleted;
    - plan review's row: on a board of p and q, the owner moves q after
      the agent's read, and the agent sends p deleted and q as it now
      stands. p is deleted and q is kept.
  - Mutations, each run and shown failing in the PR:
    1. An explicitly deleted read element counts as kept again (the old
       code's rule).
    2. Explicit deletes are left out of the deletion count, so shape 1
       passes the guard.
    3. The refusal removed entirely: shapes 1 and 2 fail because the
       read-back finds the board emptied.
    4. Line 238 left as `keptRead || len(gone) == 0`: plan review's
       accepted row fails.
    5. An element someone else deleted since counts as kept again: shape
       4's rows fail.
- **(d):** the query-plan test (mutation: the step removed, the test
  fails); the upgrade tests with the new step; the benchmark rerun on the
  branch, with machine load, against the figures above.
- **(b), (c):** read in the diff.
- **Whole branch:** `bin/ci` (exit 0 and its healthy last line),
  `bin/sdlc check`, `govulncheck` (no reachable finding), receipt commands
  with `GOFLAGS=-count=1`.
- **For the independent verifier:** rerun the (a) loop and the (e)
  mutations on the built branch; upgrade a signet made by `main` with the
  branch's binary and check the index exists and `mandalore` starts.

## Rollback

Revert the PR. (a), (b), (c) and (e) carry no data. The index is the one
thing that outlasts a revert: an older binary refuses a signet at a newer
schema, so rolling back after the upgrade means restoring the upgrade's
`signet.db.pre-v<latest>-…` snapshot (losing writes since), or shipping a
forward step that drops the index. Nothing is released by this PR: no
tag, release or deploy.
