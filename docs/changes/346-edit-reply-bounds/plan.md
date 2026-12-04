# Plan: the owner's edit reply is written outside the signet's lock, and edit memory is bounded

## Issue

Refs #346, Refs #345. An owner's page edit (`POST /p/<puck>/edits`) can no
longer stall the signet's writes, and the memory edits hold at once has a
bound by construction: at most 4 large edits, each with a body and a reply
of at most 12 MiB, and at most 16 small ones, each with a body and a reply
of at most 64 KiB. An edit the server refuses for lack of a place is never
dropped: the page keeps it and resends it with backoff until it lands.

### The memory bound, by construction

Every edit holds one of two kinds of place, server-wide, from before its
body is read until its reply is written:

- **Large edits**: at most 4 at once (the large slots). Each holds a body
  of at most 12 MiB, its decoded copy (at most about the same), and a
  reply of at most 12 MiB, `omitted` IDs included: about 4 × 36 MiB =
  144 MiB.
- **Small edits**: at most 16 at once (the small places), whatever the
  session: a per-session count would leak, since a session evicted at
  sign-in keeps its edits in flight. Each holds a body of at most 64 KiB,
  its decoded copy, and a reply of at most 64 KiB, `omitted` IDs
  included: about 16 × 192 KiB = 3 MiB.
- **The ceiling**: about 148 MiB for every owner edit in flight at once,
  whatever the number of connections or sessions. That allows a small
  edit's reply of up to about 112 KiB, written anyway when another
  writer changed the board between the check and the write and no large
  slot is free (below): 16 × (64 KiB + 64 KiB + 112 KiB) = 3.75 MiB. A small edit whose reply
  turns out large takes a large slot as well (below); it still counts once
  in each figure, so the ceiling holds.
- **Under the lock**, one edit per signet at a time also holds what its
  checks and write build, as before this change, serialised by `g.mu`:
  the board's stored elements the write loads, the checked copy of each
  element, which can be up to about 6 times the element as sent (the
  checker's JSON encoding escapes `<`, `>` and `&` as six bytes; an edit
  of 12 MiB of such text checks to about 70 MiB before the board's bounds
  refuse it), and its images decoded (about 9 MiB of a 12 MiB edit's
  base64). So the figures above are what edits hold waiting and
  answering; add up to about 80 MiB per signet for the one edit each is
  checking. Bounding that is outside #346 and #345; it is filed as #352.

### What happens today

- The handler (`puckEdits`, `internal/server/pages.go`) holds the signet's
  mutex (`g.mu`) for its whole run, including writing the reply. A 200
  lists, under `stale`, the stored form of every element the page sent
  that lost to a newer version. On a large board that reply fills the
  socket's buffers, so a client that stops reading holds `g.mu`, and with
  it every write to the signet (MCP tool calls included), until the
  connection ends: the server sets no write deadline.
- Nothing bounds how many edit bodies (up to 12 MiB each, read under 30 s
  plus 1 s per 256 KiB, #340) are read at once, large or small. (MCP
  requests are capped at 8 in flight per device, `perDeviceInFlight`;
  owner edits have no such cap.)
- The reply can be far larger than the edit. Losers come back per op, and
  nothing stops several ops naming the same board, so a 61 KB edit got a
  30.6 MiB reply in the attacker probe of the first fix. A puck holds up to
  200 blocks; a board up to 8 MiB of live elements and 100,000 tombstones,
  and a losing tombstone comes back too.

### Where this plan came from

A first fix (write the reply after releasing the lock, 4 slots for bodies
over 64 KiB) passed its own tests, but its attacker pass showed that,
without the lock serialising replies, small edits with large replies pin
memory without bound: 8 connections reading only the status line held
293 MiB for 152 s. The lead ruled plan-first, with this design.

### What the page does today (checked in the page code)

- **Board batches** (`sendBoard` in `internal/holotable/assets/page.js`,
  the board module's `flush` in `web/holotable/board.jsx`): a board's
  changes go as one request with one `elements` op for that board; the
  page never sends two ops for one board, or two boards in one request.
  A 503 (or any 5xx, or a network error) is `retry`: the module tries
  again after a fixed 2 s, with whatever is unsaved then, so nothing is
  dropped, but there's no backoff. On a 200 it marks every element it
  sent as saved except those listed in `stale`.
- **To-do ticks and html block text** (`edit` in `page.js`): one op per
  request. A 503 shows "Not saved (503)"; an html edit reopens its editor
  with the owner's text, but nothing is resent; a tick is not retried.
  A tick is under 64 KiB, so it never meets the cap, but an html edit's
  raw text can be over 64 KiB before sanitizing (the stored text is under
  about 48 KiB), so it can.

## Files that change

- **The edit handler** (`internal/server/pages.go`).
  - The locked part becomes a function that returns the reply unwritten
    (status, text or JSON). The handler releases `g.mu` and only then
    writes it, with `Content-Length`, under a write deadline of 30 s plus
    1 s per 256 KiB of the reply, cleared once it's flushed.
  - An edit that names one board in more than one op is refused with 400
    (`ops[i]: block listed twice`) before anything is written. The page
    never sends one, so it can't reach a page.
  - Under `g.mu`, after every op is checked and before any write, the
    handler asks the store what each board op's losers would cost and
    works out the reply's size, `omitted` IDs included, capped at 12 MiB.
    The store's estimate uses the same version rule as `ApplyBoardEdits`
    (one shared function), so the two can't drift.
  - If that reply would be over 64 KiB and the edit holds no large slot,
    it tries to take one, without waiting. None free: 503 with
    `Retry-After`, nothing written, so a retry can't meet a 409 on a tick
    it already made.
  - After the writes, the reply is built in op order up to the cap (12 MiB
    with a large slot, 64 KiB without), counting the whole encoded reply:
    the `stale` elements and the `omitted` IDs. Losers past the cap are
    listed by ID only, under a new `omitted` key, so the page knows they
    weren't saved. The first loser in op order is always admitted: an
    element is at most 48 KiB (`MaxElementBytes`), under even the 64 KiB
    cap, so each round lands at least one loser and the page converges.
    If the first loser and the `omitted` IDs together don't fit 64 KiB,
    the reply counts as large and needs the large slot above. The
    post-write cap holds even if another writer, such as the CLI, changed
    the board between the check and the write. If such a change makes a
    small edit's reply need a large slot after the writes and none is
    free, the edit can't be refused any more: it is written anyway with
    the first loser forced in, at most one element (48 KiB) and the
    `omitted` IDs (at most the 64 KiB body's) over the small cap, about
    112 KiB in all; the ceiling below allows for it.
- **The places** (`internal/server/bodies.go`), server-wide and never
  waited for:
  - 16 small places (`maxSmallEdits`): an edit declaring at most 64 KiB
    takes one before its body is read;
  - 4 large slots (`maxLargeEdits`), separate from the one large-upload
    slot, so owner edits and agent uploads don't wait on each other: an
    edit declaring over 64 KiB (or chunked) takes one before its body is
    read, and a small edit takes one before writing a reply over 64 KiB.
  An edit keeps what it took until its reply is written. None free: 503
  with `Retry-After: 10`, the connection closed unread when the body isn't
  read yet.
- **The store** (`internal/memory/board.go`): a read-only
  `BoardLosers(blockID, elements)` that returns the losers among
  `elements`, in the order given, each with the size in bytes of the
  stored JSON it would come back as. It reads
  only the listed IDs by the table's primary key (`block_id,
  element_id`), not the whole board, with a query-plan test as
  `docs/repository.md` asks for an index a hot path depends on.
  `ApplyBoardEdits` is unchanged.
- **The board module** (`web/holotable/board.jsx`, rebuilt into
  `internal/holotable/assets/excalidraw/board.js` by
  `bin/vendor-holotable`): on a 200, an element listed in `omitted` stays
  unsaved and goes again in the next batch. A `retry` waits 2 s, doubling
  on each retry in a row up to 30 s, and back to 2 s after any answer
  that isn't `retry`. A 503's `Retry-After` is a floor on that wait.
- **The page** (`internal/holotable/assets/page.js`): `sendBoard` passes
  `omitted` and `Retry-After` to the module. `edit` (ticks and html)
  resends a 503 or network failure with the same `edit_id`, the identical
  body (the html as it was when saved, not the editor's current text: the
  html write is idempotent by `edit_id`, and other text under the same key
  is refused as a mismatch), and the same backoff, saying "Not saved yet; retrying." until it lands, and only
  then reports the outcome (an html edit reopens its editor on a final
  refusal, as now).
- **Docs**: `docs/server.md`, the edit endpoint's row (the slot, the 503,
  the 400 for a repeated board, `omitted`, the reply's write deadline) and
  the request-body paragraph (edits have their own 4 large slots and 16
  small places, apart from the upload slot). `docs/repository.md` gets the lesson: never write a
  reply while holding a signet's lock; build it, release, then write.
- **The test hooks**: each is a production variable, nil (or its
  production value) by default and set only by tests, as `bodyGate.waited`
  is: `editReplyHeld`, run before an edit's reply is written, which tests
  use to hold a reply so the edit's own event reaches the page first;
  `pageEventHeld`, run before the event stream sends changed elements,
  which the browser test uses to hold them so the page edits without
  knowing a newer stored copy; the reply caps (`smallReplyCap`,
  `largeReplyCap`) and the deadline's rate (`largeRate`, beside
  `largeGrace`), which tests lower. The browser harness counts the edits
  refused with 503 in its own wrapper, a test file.
- **Tests** (`internal/server/edits_reply_test.go`, the browser harness
  `internal/server/browser_harness_test.go`, `web/holotable/browser-test.mjs`,
  `internal/memory/board_test.go`), and the wall-clock test's name in
  `bin/ci`'s plain step.

## Order of work

1. The reply built under the lock and written after it, with its write
   deadline; the large slots. (Written and reviewed once already, on a
   local branch; it comes in after this plan review.) Before step 2, the
   convergence flake below is diagnosed with a test that forces the order,
   and fixed where it lives (the test's page model, or the page if the
   page has it too).
2. The small places, the repeated-board refusal, the store's `BoardLosers`, the reply's
   size check and slot before any write, and the capped stale list with
   `omitted`. Go tests for each.
3. The page: `omitted`, backoff and `Retry-After` in the board module, the
   retry in `edit`, the bundle rebuilt. The browser test's new step.
4. Docs; `bin/ci`; the attacker and REVIEW.md passes again; the PR marked
   ready.

## Risks

- **A page left with an element it thinks is saved.** Contained by
  `omitted`: the page marks saved only what it sent that's neither in
  `stale` nor in `omitted`. A page bundle older than the server can't see
  `omitted`; it only matters past 12 MiB of losers on one board, which
  the page's one-board batches reach only on a board with a great many
  losing tombstones, and a reload then fixes it.
- **Retries that never end.** The backoff caps at 30 s; an edit retried
  that long is one the server keeps refusing for lack of a slot, which
  frees within one edit's deadlines (at most 78 s to read, then the reply
  at most 78 s). The page says it's retrying, so the owner sees it.
- **A stalled owner holding all 4 slots** blocks large edits for up to
  78 s plus 78 s each; small edits and agents are unaffected. Holding all
  16 small places blocks every other owner edit (ticks too) for up to
  about 30 s plus 30 s each; the page retries, and agents are unaffected.
  Owner-only.
- **The extra read before each board write** costs a primary-key lookup
  per element sent, under the lock the write already holds; checked
  against the existing cost guards (`TestPuckSaveCostDoesNotGrowWithSignet`
  and its kind) staying green, and the query-plan test.
- **Race-step time** (`internal/server` is near Go's 10-minute timeout
  under `-race`): the stall test stores a 7.6 MiB board; its time under
  `-race` goes in the PR, and if it adds more than about 10 s the race copy
  uses a smaller board, keeping the large one on the plain step.
- **Replies now reach the page after its own change's event.** With the
  reply written after the lock is released, the event stream can deliver
  the change an edit made before the edit's reply arrives. On the first
  fix, the randomized page-and-agent convergence test
  (`TestAgentAndPageConvergeOnOneBoard`) failed once in `bin/ci` and once
  in 25 runs under `-race` (0 in 25 on `main`, 0 in 60 plain on either):
  the page model sent an element without `x`, which the server refused.
  That order was already possible before (the event is published before
  the reply was written), only rarer. Step 1 finds out whether the real
  board module (`board.jsx`) mishandles an event that beats its own
  reply, as the model does, and fixes it there if so. Its proof is a
  deterministic test (below), not a run count; 200 runs of the
  randomized test under `-race` without a failure, on the final head, are
  the further check, with the count posted. The fix never loosens the
  server's element check.
  Found in step 1: the model, given its own write's copy (stored a
  version on when the server rewrites a colour) before the reply,
  reapplied its change on top of it; on a deletion, the stored tombstone
  carries no position, so the reapplied element had none. The board
  module does the same reapply (its `restoreElements` fills a position
  in, so the server takes it), and sends the change again for nothing,
  once per such push. Both now hold pushes while a batch is in flight and
  apply them after its answer.
- **A tie with the release**: this must land before 3.0.0; no tag,
  release or deploy here.

## Proof

Go tests (`GOFLAGS=-count=1`), each with the mutation that must fail it.
Each timing or heap assertion says where it runs: in `bin/ci`'s plain
step (`plainBuildOnly`), or as a loose tripwire on every build. Waits use
hooks or the slot counts, not sleeps.

- **Stalled reader (#346).** A client reads only the status line of a
  7.6 MiB stale reply (more than the socket buffers: 4 MiB send, 4 KiB
  receive), while an agent's save goes to the same signet. The save
  completes within 5 s, asserted only in `bin/ci`'s plain step; on every
  build, a 45 s fail-safe below the reply's own ~60 s deadline, and a
  check that the reply was still stalled. Mutation: write the reply under
  the lock; it fails.
- **The write deadline gives the slot back.** With the grace shortened, a
  large edit whose reader stalls has its connection closed and its slot
  free: the test waits on the slot count, with a fail-safe on every
  build, and asserts the time against the deadline only in the plain
  step. Mutations: drop the write deadline; release the slot before the
  reply. Each fails.
- **The large cap (#345).** With 4 large edits holding slots, a fifth gets
  503 with `Retry-After`, declared or chunked; a small edit still lands;
  once the 4 end, a large edit lands. Waits on the slot count; no time
  assertion. Mutations: no slot; no cap. Each fails.
- **The small cap.** With 16 small edits in flight (bodies begun, then
  stalled), a seventeenth gets 503 with `Retry-After` before its body is
  read, and a large edit still lands; once they end, a small edit lands.
  Waits on the place count; no time assertion. Mutations: no small place;
  no cap. Each fails.
- **The amplification probe.** More small edits than the cap (24), each
  under 64 KiB and each of whose losers would come back as MiBs, from
  clients that read only the status line: at most 16 are in flight;
  each reply is at most 64 KiB, or the edit holds a large slot; the rest
  get 503 with nothing written (the board unchanged, ticks not made). The
  heap's growth stays under the ceiling plus slack, asserted only in the
  plain step. Mutations: no reply slot; no 64 KiB cap; no small cap; take
  the reply slot after the writes (the board then changes before a 503).
  Each fails.
- **The reply cap.** An edit with a slot whose losers are over 12 MiB
  gets a reply of at most 12 MiB, `stale` and `omitted` together, the
  first loser always in `stale`; a repeated board is 400 with nothing
  written. Mutations: no cap; no repeat check; `omitted` left out of the
  count. Each fails.
- **Convergence.** The board test's model of the page
  (`pageScene` in `internal/server/board_test.go`), taught `omitted`,
  resends until every element it sent is adopted or saved, on a board
  whose losers exceed the cap. Mutation: the model ignores `omitted`; it
  never converges.
- **The event before the reply.** A test-only hook holds an edit's reply
  until the page model has received that edit's own event (as
  `TestOwnerChangeBeatsTheServersRewrite` forces its tie), for a new
  element whose colour the server rewrites, a moved one and a deleted
  one; the model must then send only valid elements and converge. It
  runs on every build. Mutation: drop the model's (or the module's) fix;
  it fails. If the real board module has the fault too, the browser test
  forces the same order there.
- **An html retry.** A 503-refused html edit (no large slot free), resent
  with the same `edit_id` and body, lands (the 503 recorded no key).

In a real browser (`bin/holotable-browser-test`, Chrome, the real
Excalidraw), two new steps, output posted in the PR:

- **Refused, then landed.** The harness holds all 4 large slots; the owner
  drops a large image on the board and saves a large html edit. The
  server counts the refusals (a browser still uploading can see the 503
  as a reset connection, so the page's count isn't used); the harness
  frees the slots; both land (the server's scene and the html block hold
  them). Two mutations, each run alone and each failing the step: the
  board module treats `retry` as saved; `edit` stops retrying.
- **Omitted, then resent.** A test-only hook lowers the reply cap so that
  a board batch's 200 lists one of its elements under `omitted`; the
  module resends it and it lands (the server's scene holds the page's
  version). Mutation: the module ignores `omitted`; the step fails.

The independent verifier runs these tests and the browser test on the
branch's head, and the attacker probe (many small edits with large
replies, stalled readers) against a built server.

## Rollback

Revert the PR. Nothing stored changes shape; `omitted` is a new reply key
only, and an older page ignores it. A reverted server goes back to
writing under the lock, which brings back #346.
