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

**One decision for the requester, before code review ends:** the
measurement says (d) needs the index (below), which is a signet schema
step. This plan includes it; if the requester declines, step 4 drops out
and the figure is recorded instead.

### (d) What the measurement shows

`elementsAt` reads, for the elements another writer changed after the
agent's `base_seq`, the copy that stood at `base_seq`. Its query filters
`board_changes` by `block_id` and `seq <= base_seq` using the primary key
`(block_id, seq, element_id)`, then by element ID: it walks every change
of the board up to `base_seq`. Nothing prunes `board_changes`, so the walk
grows with the board's whole history, without bound.

Method: a Go test in `internal/memory` built the board through the real
write paths (one agent save, then page edits through `ApplyBoardEdits`) to
100,000 change rows, in two shapes: 100 elements changed 1,000 times, and
10,000 elements changed 10 times. It timed `elementsAt` (mean of 5 calls,
in the writer's transaction) for 1, 100 and every element, at `base_seq`
1 and at the latest seq less one, with and without a temporary
`(block_id, element_id, seq)` index. Machine: the factory's macOS
workbench, load average 6.4–8.5 (other jobs running), so the absolute
figures are high; the ratios are the finding.

| Board | Elements checked | `base_seq` | Now | With index |
| --- | --- | --- | --- | --- |
| 100 × 1,000 changes | 1 | latest − 1 | 10.6 ms | 0.19 ms |
| 100 × 1,000 changes | 100 | latest − 1 | 56–61 ms | 17 ms |
| 10,000 × 10 changes | 1 | latest − 1 | 9.8 ms | 0.04 ms |
| 10,000 × 10 changes | 100 | latest − 1 | 13.4 ms | 1.2 ms |
| 10,000 × 10 changes | 10,000 | latest − 1 | 163 ms | 145 ms |
| either | any | 1 | 0.04–111 ms | 0.05–133 ms |

A whole-scene agent save of the 100-element board costs 1.7 ms in the same
run, so one element someone else changed since the read adds about six
times the save's own cost at 100,000 changes, and ten times that at a
million. That breaks the repository's rule that a query a write runs reads
by an indexed column (`docs/repository.md`, #301/#320). With the index the
lookup no longer depends on the history's length. Checking every element
of a 10,000-element board stays about 150 ms either way: that cost is the
one read per element, which grows with the save, not the history.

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
- **#346's plan** (`docs/changes/346-edit-reply-bounds/plan.md`): the
  store bullet says `BoardLosers` returns the losers among `elements`, in
  the order given, each with its stored copy's size in bytes.
- **The Excalidraw upgrade steps** (`docs/development.md`, "The vendored
  Excalidraw"): the "Updating Excalidraw" bullet gains a step: recheck the
  five defaults the board tests' page model copies from Excalidraw's
  `restoreElements` (`x`, `y`, `width`, `height` 0 and `strokeColor`
  `#1e1e1e`, in `excalidrawRestored`) against the new version's
  `restoreElementWithProperties`, and update them and the version named in
  that helper's comment.
- **The index** (`internal/signetdb/schema.go`): a new step,
  `CREATE INDEX board_changes_by_element ON board_changes(block_id,
  element_id, seq)`, indexes only, with the step's doc comment naming
  #357. The upgrade tests' step-index list (`stepIndexes` /
  `indexesAfter` in `schema_upgrade_test.go`) gains it.
- **`elementsAt`** (`internal/memory/board.go`): the query stays as it is
  if SQLite picks the new index for it (the probe showed it does);
  otherwise it is rewritten so it does. A query-plan test asserts it reads
  through `board_changes_by_element`, as the repository asks for an index
  a write depends on. The measurement stays in the repository as a
  benchmark (`BenchmarkElementsAtAfter100kChanges`), which `bin/ci` doesn't
  run, so the figure can be rerun.
- **The delete-all guard** (`internal/memory/board.go`, `mergeAgent`): an
  element that stood live at `base_seq` and is unchanged since counts as
  kept only when the agent sends it live. When the agent sends it deleted,
  it counts as a deletion, alongside the elements left out. The guard
  refuses a whole-scene save that deletes at least one element it could
  have read, by either means, and keeps none. The refusal stays the
  existing generic `input.invalid` text (which says to read the board or
  send `partial: true`), with the count of deletions; no detail beyond
  that reaches the agent. The function's doc comment and the design note
  (`docs/design/3.0/07-pucks-and-holotable.md`, "Agents send the scene
  they want") say deletes sent explicitly count.
- **Tests for (e)** (`internal/memory/board_test.go`): below, under Proof.
- **Repository lessons** (`docs/repository.md`): only what the lead passes
  on, per the implement process.

### (e) Exactly which saves change

Refused now, accepted before: a whole-scene save (not `partial: true`)
that keeps live none of the elements that stood live at its `base_seq`,
and sends at least one of them, unchanged since `base_seq`, with
`isDeleted: true`. Two shapes:

1. Every element it read is sent deleted and none is left out. Before,
   nothing was left out, so the guard never looked; the board was emptied.
2. Some elements it read are sent deleted and the rest are left out.
   Before, the first explicit delete counted as "kept", so the guard let
   the save empty the board.

Either shape may also add new elements (replacing the board); that is
refused too, as it already is when the old elements are left out.

Unchanged: any save that keeps at least one element it read live
(unchanged, changed, or changed since by someone else); every
`partial: true` save, which stays the documented way to delete elements
explicitly, including all of them; a save that deletes nothing; a save to
a board where nothing stood live at `base_seq`; the page's own edits,
which don't go through `mergeAgent`. An element changed by someone else
since `base_seq` and sent deleted already counted as not kept, and it
still isn't deleted (the other change stands).

## Order of work

1. (b) and (c): the two doc fixes.
2. (a): the test rewrite; run it `-race -count=100` under load; the
   mutation run.
3. (e): the failing tests first, then the guard change, then the
   mutations.
4. (d): the schema step, the upgrade-test list, the query-plan test and
   the benchmark; the figure rerun on the built branch. Only after the
   requester accepts the step (above).
5. Docs: the design note and `mergeAgent`'s comment for (e); the plan
   updated if the work departs from it.
6. `bin/ci`, `bin/sdlc check`, govulncheck; the self-review pass against
   `REVIEW.md`; a fresh-context attacker subagent on the diff (what can
   still delete everything an agent read, what bound is missing).

## Risks

- **(e) refuses a save an agent makes on purpose.** An agent that wants to
  clear a board with a whole-scene save of tombstones now gets the
  refusal, which already tells it to send `partial: true`. No agent
  instructions or tool text describe a whole-scene clear, so nothing
  documented breaks.
- **(e) moves where the guard's input comes from**, so a mistake could
  refuse ordinary saves. The existing guard tests
  (`TestBoardReviewFixes`, `TestBoardReadThenOthersChangeEveryKeptElement`,
  `TestBoardMergeRules`) stay as they are and must pass unchanged, and new
  rows cover the accepted shapes listed above.
- **(d) the schema step** upgrades every signet on first start of the new
  binary: an index build over `board_changes`, whose size is every board
  change ever made; seconds at most for the sizes measured. The upgrade
  snapshot (`signet.db.pre-v<latest>-…`) is taken as for every step. The
  first backup drill after the upgrade fails until the server's first
  upload starts a generation at the new schema, as after #366; the release
  notes say so. The index adds one index entry per change row (block ID,
  element ID, seq).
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
  'TestOwnerChangeBeatsTheServersRewrite$' ./internal/server` while
  another `go test -race ./internal/memory` runs beside it as load (its PID
  recorded and stopped by me), with the load average noted in the PR. The
  only randomness left is the server's nonce: the owner's tie is lost
  unless the server draws the one nonce that loses to it, about one chance
  in 2 × 10^8 per element. Mutation: the page model's reapply removed
  (`receive` takes the server copy over an unsaved change); the test must
  fail.
- **(e):** a test with real saves through `SavePuckIdempotent`, on a board
  of elements the agent read: shape 1 and shape 2 above, each also with a
  new element added, are refused with `input.invalid` and leave every
  element live (read back from the store, so a refusal that came after the
  tombstones were written would fail it). Without the guard each would
  have emptied the board; a control row in the same test makes the same
  deletion with `partial: true` and checks the board is empty, proving the
  save would delete everything. Accepted rows: one read element kept live
  and the rest sent deleted (the rest deleted); an element changed since
  and sent deleted plus one read element kept live (no deletion of the
  changed one). Mutations, each run and shown failing in the PR: (1) an
  explicitly deleted read element counts as kept again (the old code's
  rule); (2) explicit deletes are left out of the deletion count, so
  shape 1 passes the guard.
- **(d):** the query-plan test (with the index, the query uses
  `board_changes_by_element`; mutation: the step removed, the test fails);
  the upgrade tests with the new step; the benchmark rerun on the branch,
  with machine load, against the figures above.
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
