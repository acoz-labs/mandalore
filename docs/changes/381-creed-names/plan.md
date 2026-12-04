# Plan: the Creed's Names section

## Issue

Refs #381 (https://github.com/acoz-labs/mandalore/issues/381), a 3.0.0
blocker.

Users will speak to their agents in Mandalore's themed names ("check the
mission log"), while tool names stay plain. The Creed gains a short Names
section mapping each themed name to its plain word and the tools that act
on it, so an agent can translate in both directions. No tool, schema, CLI
or configuration name changes. Nothing here tags, nominates, releases or
deploys.

## Files that change

- **The Creed's text** (`internal/creed/creed.md`): a `## Names` section
  right after "What Mandalore is", one bullet per name:
  - **signet**: the user's memories, its records (`memory_save`, `search`,
    `get`), and also the store that holds them with the journal, bounties,
    pucks, attachments, chain codes and adopted items (`signet_status`);
  - **mission log**: the journal (`journal_add`; `search` with
    `in: ["journal"]`, adding `"record"` to search both, since `in`
    replaces the default classes);
  - **bounty**: a topic (`bounty_list`, `bounty_prime`, `bounty_save`); its
    working files are attachments (`attachment_save`);
  - **puck**: a page in a bounty (`puck_save`), shown live on the
    **holotable**;
  - **chain code**: a saved snapshot of a source (`chaincode_capture`);
  - **foundling**: an adopted outside source; there is no foundling tool:
    `search` finds its items, labelled by source, `get` reads one, and
    `signet_status` lists the sources;
  - **the droid**: the upkeep agent, with no tool named (only the droid's
    own installation calls its tools);
  - **the Creed** and **the Armorer**: this document (`creed_get`), and a
    harness fitting itself to it.
  One closing line: accept either name from the user, and answer in
  whichever the user uses.
- **The Creed's revision** (`internal/creed/creed.go`): `Revision` 1 → 2;
  `Version` stays 9 (see Risks for why). The comment on `Duties` is
  unchanged since the duties don't change.
- **MCP server instructions** (`creed.Instructions`, sent at initialize by
  `internal/server/tools.go`): one added sentence, "Themed names (signet,
  mission log, bounty, puck, …) are defined in the Creed's Names section."
  Read-only instructions grow from 362 bytes to about 450, under the
  600-byte cap the creed test enforces.
- **Tests**:
  - `internal/creed/creed_test.go`: the text has the Names section, placed
    after "What Mandalore is" and before "Capabilities"; every backticked
    bare identifier in the section (`^[a-z]+(_[a-z]+)*$`) is in `Tools()`,
    so an argument example such as `in: ["journal"]` neither fails the
    check nor hides a misspelt tool, and a mutated tool name is shown to
    fail it; the instructions mention the Names section.
  - `internal/server/creed_test.go`: on the served text (`creed_get` over
    MCP), the Names section with every name and its tools; and the refit
    answer: a harness that reports `creed_version` 9 gets no Creed-change
    line on session-start or its first prompt, and `signet_status` says
    `fitted_to_current`. A pin on the revision (the test fails if `Version`
    or `Revision` moves without its test being updated) records that
    revision 2 is the Names text at version 9.
  - The initialize instructions are read from a real MCP session in the
    server test, not only from the function.
- **README** (`README.md`, "A small vocabulary"): "Record and journal"
  names the journal's themed name, **mission log**; the Signet entry keeps
  "your private memory bank" and adds that it also holds the rest
  (journal, bounties, pucks, attachments, chain codes, adopted items).
- **Release notes** (`docs/releases/3.0.0.md`): one line that the Creed
  names the themed terms (revision 2 of version 9, no refit needed).
- **Design record** (`docs/design/3.0/06-creed-and-armorer.md`): a "Build
  decisions (#381)" entry: revision 2, why no version rise, and the
  instructions sentence; its table row for MCP server instructions gains
  "and where themed names are defined".

## Order of work

1. Tests first: the creed and server tests above, failing on today's text
   (no Names section, revision 1, instructions without the sentence).
2. The Names section, the revision, the instructions sentence; tests pass.
3. README, release notes, design record; `bin/check-current-docs`.
4. `bin/container bin/ci` (or `bin/ci`), `bin/sdlc check`.
5. Simplify pass, then an independent critic over the diff: does every
   tool named exist exactly as served; does any harness-facing text
   contradict the tool list; does the revision bump wrongly skip a refit.

## Risks

- **Revision or version: revision 2, version 9, no refit.** The Creed's
  rule (`creed.go`'s comment on `Version` and `Revision`, and the design's
  Versioning section) raises the version only when a duty, its call or a
  rule changes; wording-only edits raise the revision, which asks for no
  refit. Names adds no duty, no call and no entry under Rules. The server
  tells a harness to refit only when its reported `creed_version` is below
  `Version` (`internal/server/creed.go`, the session-start notices);
  `revision` is served by `creed_get` but never compared. Probed on a
  scratch build with `Revision = 2`, `Version = 9`, through the test
  server's MCP calls: `memory_context` session-start and first prompt with
  `creed_version` 9 carry no Creed line, `signet_status` reports
  `fitted_to_current: true`, and `creed_version` 8 still gets "Mandalore's
  Creed changed (v8 → v9); refit this harness: call creed_get."
- **Judgement call: the naming line is guidance, not a rule.** "Accept
  either name, answer in the user's" could be read as a rule, which would
  mean version 10 and a `dutiesByVersion` entry. It's treated as vocabulary
  guidance and kept in the Names section, not under Rules: refitting wires
  duties to hooks and instructions and would change nothing for it. The
  lead agreed. If review rules otherwise, the change is version 10, the
  pinned duty list for 10, the release notes' "now version 9", and the
  design record.
- **An already-fitted agent never rereads the Creed.** Without a refit, a
  fitted harness's agent sees the Names section only if it calls
  `creed_get`. The instructions sentence closes that: every session
  receives the instructions at initialize and is told where the names are
  defined. 3.0.0 is unreleased, so no harness outside pre-release testing
  is fitted to revision 1.
- **Instructions budget.** Clients cap or truncate instructions; the test
  keeps both forms under 600 bytes.
- **Docs check.** `bin/check-current-docs` reads the README and the 3.0.0
  notes; the new text has no to-do, plugin-install or 2.x wording.
- **A wrong tool name in harness-facing text** would send agents to a tool
  that doesn't exist. The test checks every backticked tool name in the
  Names section against `Tools()`, and the server test already checks
  `Tools()` against the served tool list.

## Proof

- `GOFLAGS=-count=1 go test ./internal/creed ./internal/server -run
  'TestCreed|TestDuties|Names|Refit|TestSessionStart|TestCreedGet'`:
  fails before the change, passes after.
- `bin/check-current-docs` passes.
- `bin/container bin/ci` (or `bin/ci`) ends with "Engine/interface checks
  and target builds passed; cross-builds are not native acceptance."
- `bin/sdlc check` prints `"conforms": true`.
- After merge (the issue's fourth acceptance item), the reviewer builds a
  candidate from the merge commit and verifies it with
  `bin/promote-local-candidate --verify-only`, reporting the sha256 per
  platform and the server image digest if the build produces one. No tag,
  nomination or publish.
- No timing assertions are added, so nothing joins `bin/ci`'s plain step.

## Rollback

Revert the PR: the Creed returns to revision 1, the instructions lose the
sentence, and docs return to their previous text. No stored data, schema or
configuration changes, and no harness is told to refit either way, since
the version doesn't move.
