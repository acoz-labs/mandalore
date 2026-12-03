# Plan: the first prompt covers session-start; signet_status shows when each duty was last seen

## Issue

Refs #368 (https://github.com/acoz-labs/mandalore/issues/368).

A harness that can't call tools when a session starts (Claude Code refuses
`mcp_tool` hooks at startup and resume) still gets the session-start block
(notices and scopes) on the session's first prompt, and `signet_status`
tells a fitter when each duty was last seen and whether `session-start` was
covered by that first-prompt fallback.

## Files that change

- **The context tool** (`internal/server/tools.go`, `contextCall`): on a
  prompt call with a session ID whose session has not yet been given a
  session-start block, build the block exactly as `session-start` builds it
  and put it ahead of the prompt's own context, in the same output shape
  (hook JSON with `hookEventName: UserPromptSubmit`, or text). Record the
  `session-start` duty as seen via the first prompt, only when the answer is
  delivered.
- **The session memory** (`internal/server/context_sessions.go`): each
  session gains one flag, `started`, set when a session-start answer or a
  fallback block is delivered to it. No new map: it rides on the existing
  per-signet session table, capped at 1,024 sessions with least-recently-used
  eviction and a 12-hour idle lapse.
- **The context text** (`internal/server/context.go`): a helper that joins the
  start block and the prompt part (one header, the start block's lines, then
  the prompt part's lines), and an explicit byte cap on the start block.
- **Observations** (`internal/server/creed.go`): per installation, signet and
  duty, the last time a successful call showed the duty, and whether that was
  the first-prompt fallback; kept in memory and flushed with the fits.
  `signet_status` gains `installation.duties_last_seen`; a duty last seen in
  the 14-day window counts as observed even with no counted call (so the
  fallback counts as `session-start`).
- **server.db schema** (`internal/serverdb/serverdb.go`): **a new schema
  step, step 5** (main's highest is step 4, `oauth_meta`): table
  `installation_duties (installation_id, signet_slug, duty, seen_at,
  via_first_prompt, PRIMARY KEY (installation_id, signet_slug, duty))`,
  STRICT. No signet.db change. The lead relays this step to the requester.
- **The Creed** (`internal/creed/creed.md`, `creed.go`, its test): Fitting
  says that where a harness can't call tools at session start, the first
  prompt's `memory_context` (with a `session`) covers `session-start`, and that
  a fit is verified in a fresh session, never by calling a tool by hand, by
  reading `duties_last_seen` after it. The prompt duty's arguments gain
  `creed_version`, so a harness that relies on the fallback still gets the
  Creed-change line. Both are rule and duty-argument changes, so
  `creed.Version` rises 8 → 9 (revision 0) and `dutiesByVersion` records 9.
- **Docs**: `docs/server.md` (memory_context's first-prompt block, the
  observations paragraph and the new table), `docs/design/3.0/04-server-state.md`
  (the table), `docs/design/3.0/06-creed-and-armorer.md` (a build-decisions
  entry for this change), `docs/releases/3.0.0.md` (Creed now version 9; the
  owner's refit note: a Claude Code fit needs no session-start hook, check
  `duties_last_seen` after a fresh session).
- **Tests**: `internal/server` (context, Creed and status tests),
  `internal/creed`, `internal/serverdb` (the step), and the upgrade test that
  rolls back server.db, if one lists tables by step.

## Order of work

0. **Probe (done, before this plan).** A throwaway server test, deleted
   after, called `memory_context` on a test server:
   - `session-start` (hook JSON): `{"hookSpecificOutput":{"additionalContext":
     "<header>\nMandalore: database check failing since … Tell the user.\n
     Mandalore has a Creed (v8) …\nScopes: signet … (1)","hookEventName":
     "SessionStart"}}`. A second start in the same session drops the scopes
     (listed once per session) and the once-a-day Creed pointer.
   - `prompt` with a matching record: `<header>\n- <record line>\nScopes:
     signet … (1)`, `hookEventName: UserPromptSubmit`; an unrelated prompt
     or an acknowledgement returns the empty string (no envelope).
   - Size: the start block's scopes list is held to the call's budget
     (default 2,048), but its notice lines (one per failing check, one for
     warnings, the recovered and Creed lines, two proposal-count lines) are
     added after that with no byte cap; they are server-written and bounded
     only by how many checks and backup destinations exist. So "keep the
     block's own cap" needs a cap made explicit: step 2.
1. **Session flag and fallback.** Add `started`; set it whenever a
   `session-start` (or 2.x `start`) answer is delivered, including the
   unreadable-signet answer. On a prompt with a session whose `started` is
   false, build the start part (`memoryContextGated` with event `start` and
   the default budget, plus `startNotices`) and the prompt part (with the
   call's own budget, the scopes treated as listed when the start part listed
   them, so they appear once). Join them; deliver both parts' bookkeeping and
   set `started` only inside the existing "the caller still takes the answer"
   branch, so a prompt past its deadline spends nothing and the next prompt
   gets the block. The start part runs under the signet lock in the same
   goroutine as the prompt part, so start and first prompt are serialised.
2. **Bounds.** The start part's budget is `contextDefaultBytes` whatever the
   prompt's `budget_bytes`, and its whole text (header, notices, scopes) is
   capped at `contextMaxBytes` (4,096) by dropping whole notice lines from
   the end, replaced by one "Mandalore: more notices; signet_status has
   details." line. The same cap applies to a direct `session-start`, so the
   block is the same content either way. The prompt part keeps its budget
   untouched. A fallback answer is at most 4,096 + 1 + 4,096 bytes, under
   Claude Code's 10,000-character `additionalContext` limit and the tool's
   64 KiB output cap.
3. **Duty last-seen.** `observe` records, for each duty whose evidence
   includes the call's name, the time of a successful call
   (`via_first_prompt` false). The fallback records `session-start` with
   `via_first_prompt` true when delivered. Pending entries override flushed
   rows on read, as fits do. Schema step 5 and its flush.
4. **signet_status.** `duties_last_seen`: an object keyed by duty ID, each
   `{"seen_at": <unix ns>, "via_first_prompt": <bool>}`, only for duties
   seen; `duties_observed` also counts a duty last seen within the window.
5. **Creed v9** text and duty args; served-Creed test.
6. **Docs**, then `bin/ci`, the fresh-context attacker pass, and the PR.

## Risks

- **Session ID abuse.** A client can send endless session IDs. State: the
  flag lives in the existing session table, at most 1,024 sessions per signet
  server-wide (all installations and clients of that signet together), each
  holding at most 512 revision IDs; nothing new grows per session ID. Work:
  each new session ID's first prompt does what one `session-start` call
  does (a health read and two proposal counts), which any client can already
  ask for at will. Notice one-time lines (the recovered line, the daily
  Creed pointer) are per installation, so a flood spends only the flooder's.
  Duty rows are per installation, signet and duty (9 duties), keyed like
  `installation_fit`, never by session.
- **An evicted session gets a second block.** A session evicted (1,024 more
  recently used sessions on the signet, or 12 hours idle) is new to the
  server, so its next prompt gets the block again. Accepted: it is bounded
  (≤ 4,097 extra bytes, once per eviction), carries no signet content beyond
  the scope counts, matches how an evicted session already gets its records
  again, and after 12 idle hours fresh notices are wanted. Keeping evicted
  IDs to prevent it would be the unbounded growth the cap exists to stop.
- **Double delivery.** A harness that calls `session-start` after its first
  prompt gets the block twice; the server can't tell that from a resume or a
  compaction, which re-send `session-start` with the same session ID and
  must still be answered. Within one session the order is serialised by the
  signet lock, so a start that arrives first always suppresses the
  fallback.
- **Prompt latency.** The fallback adds a health read and two proposal
  counts to one prompt per session, inside the prompt's one-second deadline;
  past it the hook gets nothing and the next prompt gets the block.
- **Old readers of server.db.** A pre-#368 3.0 build refuses a server.db at
  schema 5 (`ErrNewerSchema`). 3.0 is unreleased; the upgrade's own
  `VACUUM INTO` snapshot is the way back (Rollback).
- **Fitters who read `duties_observed`.** It only gains entries (the
  fallback), so no fitted harness loses a duty it had.
- Refusals stay generic: no new client-facing error carries detail; a failed
  duty flush is logged as the counts' flush is, without detail.

## Proof

Each item below fails a test when its code is mutated away; each mutation
is run once by hand and the failing test named in the PR.

- **First prompt only**: a session whose only calls are prompts gets the
  start block (failing-check line and scopes) on its first prompt, in hook
  JSON with `UserPromptSubmit` and in text; its second prompt has no notice
  line. (Mutation: never set `started` on the fallback.)
- **Never after session-start**: a session that called `session-start`
  first gets no notice line on its first prompt. (Mutation: don't set
  `started` on a start.)
- **No session ID, no block**: a prompt without `session` (and one with a
  session ID over 128 bytes) gets no notice line. (Mutation: build the block
  for a nil session.)
- **Fallback flagged**: after a fallback, `signet_status` shows
  `duties_last_seen["session-start"].via_first_prompt == true` and
  `session-start` in `duties_observed`; a later real `session-start` turns it
  false and moves `seen_at`. A prompt-only installation's status survives a
  flush and a reread from server.db. (Mutation: record the fallback with
  `via_first_prompt` false.)
- **Deadline**: a first prompt whose answer is dropped (fetch hook delay)
  spends nothing; the next prompt gets the block (fetch hooks, not sleeps).
- **Bounds**: the start part keeps its default budget when the prompt's
  `budget_bytes` is 256 or 4,096, and the prompt part's own content is
  byte-identical to what the same prompt gets in a session already started;
  a start block with many planted failing checks stays ≤ 4,096 bytes and
  ends with the "more notices" line.
- **Session tracking bound**: 5,000 distinct session IDs leave the session
  table at 1,024 entries; the oldest session's next prompt gets a block
  again (the argued behaviour), a recent one's doesn't.
- **Served Creed**: `creed_get` and `mandalore://creed` text name the
  first-prompt fallback and "fresh session, never by calling a tool by hand";
  version 9, `dutiesByVersion[9]`; the prompt duty's args carry
  `creed_version`. `TestHarnessFittedFromTheCreedAlone` gains a prompt-only
  variant whose first prompt carries the notices.
- **Schema**: server.db opens a schema-4 file and upgrades it to 5; a fresh
  file has the table.
- No time assertions outside `bin/ci`'s plain step. `bin/ci` passes, plus
  `GOFLAGS=-count=1` runs and `-count=100 -timeout 30m` on the new tests.
- The verifier can run a real Claude Code session against a built server
  with only a `UserPromptSubmit` `mcp_tool` hook and see the notices on the
  first prompt, then `signet_status` with `via_first_prompt: true`.

## Rollback

Revert the PR. The Creed goes back to v8 and harnesses refit (the change
line tells them). server.db keeps the `installation_duties` table at schema
5, which a reverted build refuses to open: restore the `VACUUM INTO`
snapshot the upgrade left beside server.db (it loses only observations and
OAuth state written since), or drop the table and set `user_version` back to
4. No signet data changes; 3.0 is unreleased, so no shipped release is
affected.
