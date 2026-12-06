# Plan: writes go only into named bounties (3.1.0)

## Issue

Refs #389. A write that names a project, account or task scope with no
bounty name is refused with `input.invalid`, naming the scope and up to
three near matches, and writes nothing; a new scope exists only once
`bounty_save` names it. Released as 3.1.0: the requester ruled a new
refusal a minor change.

This follows the owner decision on the issue, which replaces its original
"Expected" section: no opt-in flag on writes. Signet-wide writes are
unchanged, and unnamed scopes that already hold records stay readable.

## Files that change

- `internal/memory/scope_labels.go`: one check, `requireBounty(scope)`,
  for a project, account or task scope with a valid ID. It asks the store
  whether the scope has any label: in `signet.db`, `SELECT EXISTS (SELECT
  1 FROM bounty_labels WHERE scope = ?)`; in a file signet, its labels. A
  scope without one gets an `ErrInvalidInput` error: "scope project/x has
  no bounty name; name it with bounty_save first, or write into an
  existing bounty; nearest bounties: project/a, project/b" (or "none is
  close; bounty_list lists them").
  Near matches are computed only on refusal, from the named scopes: each
  scope ID and each label name (lowercased, other characters as `-`) is
  compared with the requested ID. A candidate counts when one contains the
  other or its edit distance is at most a third of the longer ID (at
  least 2). The closest three are listed: containment first, then
  distance, same kind first, then ID.
- The scoped write paths call it after the idempotency lookup, so a retry
  of a request that already succeeded still returns its first receipt:
  - `idempotency.go`: `RememberIdempotent` (`memory_save`, a new record
    or a correction whose `record.scope` names a scope) and
    `AppendJournalIdempotent` (`journal_add`).
  - `moves.go`: `MoveIdempotent` (`memory_move`'s destination).
  - `pucks.go`: `SavePuckIdempotent`, only when a write creates a puck
    (`puck_save` with `scope`).
  - `attachments.go`: `SaveAttachmentIdempotent`, only when a write
    creates an attachment (`attachment_save` with `scope`).
  - `bookmark_import.go`: the owner's `mandalore chaincode
    import-bookmarks --bounty`, the one other write that takes a scope.
  - `batch.go` gains `Batch.RequireBounty`, and `internal/droid` calls it
    before two moves: when the owner accepts a droid's proposal to file a
    record in a bounty (`proposal_decide`), and when a droid's report
    files a record into its job's bounty as a fix (`droid_report`'s file
    action). Either is refused like any other `memory_move` into an
    unnamed scope: the accept with `input.invalid`, the report as a
    whole with `input.invalid`, since a report applies all or nothing.
    The check reads inside the report's batch, so a describe action
    earlier in the same report that names the bounty lets the file
    through. Reverting a droid job's move, which puts a record back in
    the scope it came from, stays exempt (the requester's ruling on
    this plan).
  Updates that don't name a scope are unchanged: withdraw and restore,
  puck and attachment changes by ID, and the droid's revisions.
- Tool text, so agents name a bounty first: the `memory_save`,
  `journal_add`, `memory_move`, `puck_save` and `attachment_save`
  descriptions (`internal/server/tools.go`, `tools3.go`, `items4.go`) and
  the scope fields' schema descriptions (`api.JournalWrite`,
  `memory.Write`, `memory.MoveWrite`, `memory.PuckWrite`,
  `AttachmentInput`) say a new scope must be named with `bounty_save`
  first; `bounty_save`'s description says it is how a new scope starts.
- The Creed (`internal/creed/creed.md`, `creed.go`): one sentence in the
  "Work on a bounty" capability: name a new bounty with `bounty_save`
  before writing into it; writes into an unnamed scope are refused.
  `Revision` goes from 2 to 3 and `Version` stays 9 (measured below), so
  no harness refits.
- Durable docs: `docs/interface.md` and `docs/server.md`, where they
  describe scoped writes and `bounty_save`; `docs/design/3.0/05-mcp-surface.md`
  where it lists the writes' refusals.
- Release preparation: `VERSION` 3.1.0, `docs/releases/3.1.0.md` (the
  behaviour change first, with what an agent sees and how to recover:
  `bounty_save`, or `memory_move` a stray record into a named bounty),
  `README.md` and `docs/deployment.md` pointers, and whatever
  `bin/check-current-docs` and `bin/ci` need for the new notes, as
  3.0.1 did.
- Tests (below). Existing tests that write into a scope they never named
  name it first in their setup, through one shared helper; no assertion
  is loosened.

### Measured

- **No schema step.** `bounty_labels` already stores each label's scope,
  so the check is one query on existing columns. That column has no
  index: the check scans the label table. The table grows with bounties
  named (one row per name or rename), not with records, so the scan is
  bounded by the bounty count; adding `bounty_labels(scope)` would be
  schema step 9 with its upgrade-test and backup-drill rollback updates,
  for no measurable gain. The check never uses the label loader
  (`loadLabels`), which also reads every row of `writes`; the refusal
  path's near-match read is a narrow `SELECT scope, name FROM
  bounty_labels`.
- **Creed: text only.** No duty's ID, call, arguments or "why" changes,
  so `TestDutiesPinnedToVersion` is unaffected: `Revision` 2 → 3,
  `Version` stays 9, and refit (which fires on `creed_version` below 9)
  doesn't.

## Order of work

1. Tests first: the per-tool refusals fail on main (each write succeeds).
2. The check and near matches in `internal/memory`, with unit tests.
3. Wire it into each write path; fix existing tests' setup to name their
   scopes.
4. Tool and schema descriptions, the Creed sentence and revision.
5. Durable docs, version bump, release notes, docs check; `bin/ci`.
6. Simplify and review passes against `REVIEW.md`.

## Risks

- **Agents that wrote into unnamed scopes now get refusals.** That is
  the change. The refusal says what to do (name it with `bounty_save`),
  lists near bounties, and is `input.invalid`, not retryable, so no
  client retries it blindly. The release notes call it out.
- **Correcting a record that already sits in an unnamed scope** is
  refused too, because `memory_save` names the scope. Withdraw, restore,
  and moving it out still work; naming the scope or moving the record
  into a named bounty fixes it. The release notes say so.
- **A retry across the upgrade**: a request accepted on 3.0.1 and
  retried with the same `request_id` on 3.1.0 still returns its first
  receipt, because the check runs after the idempotency lookup.
- **Write cost**: one extra unindexed read of the small label table per
  scoped write; the existing cost-ratio guards in `internal/memory` still
  run, and their seed gets a label so the check does real work there.
- **Tests that wrote into unnamed scopes** fail until named; that is the
  bulk of the diff's test churn and changes setup only.

## Proof

- One server test per tool, over MCP, each on a scope no label names:
  `journal_add`, `memory_save` (new record and correction),
  `memory_move` (destination), `puck_save` (create) and
  `attachment_save` (create). Each asserts `input.invalid`, not
  retryable, `write_may_have_occurred` false, the scope named in the
  message, the near matches listed (from a synthetic signet with named
  bounties close to the typo, matched by ID and by name), and every row
  of every table in `signet.db` byte-identical before and after.
- `proposal_decide` accepting a droid file proposal into an unnamed scope
  is refused the same way; into a named bounty it moves the record.
- A droid report whose fix files a record into its job's unnamed bounty
  is refused as `input.invalid` with every table unchanged; the same
  report with a describe action first applies; reverting a job's move
  back into an unnamed scope still succeeds.
- `bounty_save` on a new scope, then each of the writes above into it,
  succeeds.
- Signet-wide writes, writes into named bounties, reads of an unnamed
  scope that already holds records (`search`, `get`, `bounty_list`,
  `bounty_prime`), and withdrawing or moving a record out of it still
  work.
- A retry across the upgrade: a scoped write accepted without a label
  (its intent planted as 3.0.1 left it) and retried with the same
  `request_id` returns its first receipt, and nothing new is written.
- Unit tests of the near-match ranking: containment, edit distance,
  label names, the limit of three, and none close.
- The bookmark import refuses an unnamed `--bounty`.
- The Creed test and the duties pin pass at version 9, revision 3.
- `bin/ci` with `CLAUDE_CONFIG_DIR` unset; `bin/sdlc check`. Synthetic
  scopes only; the live server is never touched.

## Rollback

Reinstall 3.0.1's binary. There is no schema, signet-format, state-file
or configuration change, so nothing written under 3.1.0 needs undoing:
3.1.0 writes only what 3.0.1 would have written, and refuses more.
