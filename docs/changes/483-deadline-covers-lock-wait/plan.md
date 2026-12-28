# Plan: a prompt's deadline covers its wait for the signet's lock

## Issue

Closes #483. A `memory_context` prompt call answers within its 1 s deadline of
its request being read, whatever else holds the signet's lock.

## Files that change

- **Handler cache** (`internal/server/signet.go`, `tools.go`, `server.go`). The
  map of MCP handlers gets its own mutex, held only to look up or build a
  handler, never while a request is served. It is released with `defer`, since
  building can panic. The signet's lock is never taken under it.
  Building reads the client's fields, the tool catalogue and the Creed's
  instructions, none of the signet's data, so a client's first request also
  answers while the signet's lock is held. The key doesn't change. The device
  registry and session memory stay under the signet's lock.
- **Deadline start** (`server.go`, `tools.go`). Once the body is read, `serve`
  puts the time and the HTTP request's own context into the request's context.
  `contextCall` counts its deadline from that time, or from now when called
  directly. Nothing per request is kept on the cached handler or client, and
  no deadline is put on the context.
- **Meaning search** (`tools.go`, `embedding.go`). It moves to the start of the
  lookup's goroutine, still before the signet's lock, so the timer covers it.
  Answers don't change. `vectorDeadline` becomes a variable, so a test can
  lengthen it.
- **A waiter that timed out** (`tools.go`). A mutex wait can't be cancelled, so
  the goroutine stays until it gets the lock, sees that the deadline already
  answered, and releases the lock with no lookup. The check comes after
  `pre-compact`'s reset, and only a prompt's timer can trigger it.
  `contextAnswered` still runs.
- **Cut-off count** (`tools.go`). Only the side that wins `settled` counts, so
  a call counts at most once. `cutOff` skips a call when its own context or the
  HTTP request's has ended. The second check is needed because the SDK passes
  a disconnect to the tool only on protocol 2026-07-28. If a disconnect and the
  deadline come close together, the call isn't counted when the request had
  ended by the time of the check. A client that leaves 1 to 2 ms before the
  deadline can still be counted, as the server may not have seen it go.
- **Text.** In `tools.go`, the comments on `cutOff`, on `handler` ("The caller
  holds s.mu"), on `contextCall` (where meaning search runs and when the
  deadline starts) and on its lookup count. In the docs, `docs/server.md`
  (Deadline) and `docs/design/3.0/02-retrieval.md` (Deadlines).
- **Tests** in `internal/server`, and `bin/ci`'s plain-build pattern.
- **Race steps** (`bin/ci`). `internal/server`'s go from three parts to six
  and `internal/memory`'s from two to three, with the 600 s limits unchanged.
  Each package keeps one catch-all `-skip` part.
- **Memory's split guard** (`internal/memory/race_step_test.go`). It allowed
  only two parts. It now takes several `-run` parts and exactly one catch-all,
  requires every test in exactly one part, as `internal/server`'s guard does,
  and keeps its minimum of 75 tests a part.
- **Comment** on `contextAnswered` (`tools.go`): it also runs when a late
  lookup is skipped. `docs/repository.md` records the new race parts.

No release, version bump, schema change or new state on disk.

## Order of work

1. Write the HTTP deadline test and show it failing on ba2254d9.
2. Give the handler cache its own lock, with the isolation tests.
3. Start the deadline in `serve`, move meaning search, add the early return.
4. Count by the request's context, with the count tests.
5. Update the text, run the 18 breaks, then `bin/ci` and the self-review with
   its security pass.

## Risks

- **Client isolation.** The cache never decides access: every request is
  authenticated before `serve`, and handlers aren't dropped on revocation,
  today or after this. A request authenticated just before a revocation may
  still store a handler and finish, as today. The next request with that token
  gets 401 before any lookup. Concurrent builds are serialised by the cache's
  lock and keyed by all six fields.
- **Outside the deadline.** The OAuth token check runs before the body is
  read. It can wait up to 1 s for another process's lock on `server.db`. This
  plan doesn't change it.
- **A lookup that already has the lock** still runs to its end after its
  deadline, as today. Later prompts now answer on time meanwhile.
- **Other waits after the body is read:** the store's and vectors' locks and
  the read connections are used only in the goroutine the timer covers. The
  observation counts' lock is held only for work in memory. The in-flight count
  is an atomic and never waits.
- **Upkeep.** A prompt cut off while waiting leaves the in-flight and lookup
  counts after about 1 s, where it used to stay in them for the whole wait.
  Both still rise and fall in pairs.
- **Race step time.** Wall-clock tests run in the plain-build step; the others
  add about 47 s to the race run. Both review runs of `bin/ci` hit the 600 s
  limit on a loaded machine, in a part this change adds no tests to. Such a
  machine runs a part about 1.8 times slower, so both packages' steps are
  split to stay under about 500 s even then. Only part of the new times is
  measured; the review's run gives the rest.

## Proof

Every run uses `GOFLAGS=-count=1`. Tests hold the lock themselves and wait on
events: a request counted as in flight, a context ending, an answer arriving.

A throwaway prototype, with the lock held, answered first prompts over HTTP in
1.001 to 1.003 s on protocols 2025-06-18, 2025-11-25 and 2026-07-28.
`tools/list` answered in under 10 ms, and no cancelled call was counted.

**Tests**

- **T1, deadline over HTTP:** with the lock held until the answers arrive, a
  client's first prompt and two more each answer empty within the 1 s deadline
  plus a 500 ms margin. It uses only code ba2254d9 has. A fail-safe frees the
  lock, so there it fails instead of hanging.
- **T2, no lock needed:** a new client's `tools/list` and `initialize` answer
  while the lock is held, and while another client's `signet_status` waits for
  it. That call answers only after the release.
- **T3, start time:** on 2025-11-25 and 2026-07-28, a request is held at the
  cache's lock past its deadline, then answers at once although the signet's
  lock is still held. The same client's next prompt, with the lock free, gets
  its records.
- **T4, meaning search:** the embedder is held, with `vectorDeadline` long, and
  the prompt answers before the embedder does. Run with the gate on and off.
- **T5, no deadline:** `session-start` and `pre-compact` sent over HTTP wait
  past the deadline and answer in full. `pre-compact` still resets its session,
  even when its client gives up while it waits.
- **T6, handler key:** clients that differ in one field, for each of the six,
  get different handlers, with the right tools and authorship.
- **T7, race:** first requests released together, many from one client and some
  from each of several (read, read-write, droid). Each gets its own tool list,
  and each save its own authorship. Runs under `-race`.
- **T8, revocation over OAuth:** a client with a cached handler is revoked and
  gets 401. A second request is held at the cache's lock, its client revoked,
  then released. That client's next request gets 401.
- **T9, late waiter:** after a cut-off the lock is freed. A counting gate shows
  no lookup ran, `contextAnswered` ran, and the next prompt still gets the
  session's records and one-time notices.
- **T9b, late lookup:** a lookup gets the signet's lock and is held there, at a
  blocking gate, until the deadline has answered, then released. It runs to its
  end (`contextAnswered`), and the session's next prompt still gets its records
  and one-time notices. `TestDroppedFirstPromptSpendsNothing` holds the lock
  instead, so with the early return it no longer reaches this check.
- **T10, count over HTTP:** one cut-off gives `prompt_cut_offs` exactly 1 and
  one log line in the fixed form, ten times over on each protocol. Neither the
  context `serve` hands the SDK nor the HTTP request's has a deadline. A call
  cancelled while waiting adds none, on both protocols: the count is read once
  the lookups in flight are back to 0 with the lock still held, which comes
  after any cut-off is counted. Cancels raced against the deadline add 0 or 1,
  never 2.

**The 18 planted breaks**, each run alone in a scratch worktree:

1. Start taken in `contextCall`, handler lookup under the signet's lock: T1.
2. Start taken after the lock: T1. Start taken after meaning search: T4.
3. `serve`'s start time ignored: T3, on both protocols.
4. Start time kept on the handler or client: T3's second prompt.
5. Deadline applied to `session-start` or `pre-compact`: T5.
6. Handler lookup under the signet's lock: T2.
7. Cache lock held while serving: T2, with the waiting `signet_status`.
8. Key loses a field: T6, one run for each of the six.
9. One pending build shared across clients: this design has no pending slot,
   as builds run under the cache's lock. T7 catches one if it's added.
10. Map used without its lock: T7 under `-race`.
11. Handler found by token or before authentication: T8, first half.
12. Handler stored by a request in flight at the revocation: storing it is
    allowed. T8's second half shows it is never served to a revoked client.
13. Late waiter runs its lookup: T9's count of lookups.
14. Wait not counted: T10.
15. Cancelled call counted: T10, on both protocols.
16. Call counted twice: T10's exact count and single log line.
17. Deadline put on the request's context: in `serve`, T10's check that neither
    context has one. In `contextCall`, T10's twenty exact counts, as one count
    alone can miss it when the two timers race.
18. Late answer records a delivery or spends a notice: T9b, planted with the
    early return in place.

The existing cut-off, first-prompt, compaction and golden tests must pass
unchanged, then `bin/ci` in full.

## Rollback

Revert the merge. Nothing is written to disk, and no stored data or client
setup depends on the change.
