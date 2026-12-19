---
title: 'Mandalore 3.0 design: one self-hosted system for agents'
status: Proposed (design issue #281; built through the follow-up issues in the build plan and released in 3.0.0)
created: '2026-11-30'
source: 'acoz-labs/mandalore at 4978055 (2.5.1)'
---

# Mandalore 3.0 design

> **The canvas was removed in 4.0.** What this page says about pucks, boards
> and the holotable describes 3.x; Mandalore 4.0.0 removed them
> ([#441](https://github.com/acoz-labs/mandalore/issues/441),
> [4.0.0](../../releases/4.0.0.md)).

Mandalore 3.0 replaces the Git-backed signet with one SQLite database per
signet and widens it from memory into everything agents share with their
user: memory, bounties and their working files, pages for the human
(pucks) and snapshots of outside sources (chain codes). This note settles
the thirteen areas of #281, one file each, every one with its decision,
reasons, rejected alternatives and open questions. The [build plan](13-build-plan.md)
lists the five follow-up issues that built it; each area records its build
decisions, and 3.0.0 released them (#383).

File and type names refer to the repository at commit `4978055` (version
2.5.1, the last 2.x release).

## Principles

1. **Agent-first data.** Everything is structured data shaped for agents to
   query and write, not documents shaped for people.
2. **Human views are built from that data.** A page a person looks at is
   rendered from the same records agents use, never a second copy.
3. **Soundness beats compatibility.** 3.0 is a major version; 2.x storage
   compatibility gives way where it conflicts with a sound design. The
   migration still loses nothing.
4. **Self-hosted and provider-independent.** Any authorized agent from any
   provider reaches the same signet; nothing depends on a hosted service.

## Settled before this note

The requester decided these on 2026-11-30, beyond the issue text:

- Themed names only for new concepts; plain words for familiar ones
  (memory, journal, attachment) in tool, schema and doc names.
- Clients fail open when the server is unreachable; no local replicas.
- No valid-from/valid-until dates on records; supersession only.
- The evaluation reports per-question results and keeps a corrections log,
  both private; nothing of either enters the repository.
- No session transcripts are stored.
- Storage soundness beats 2.x compatibility.
- Adopting foundlings is built last, but the architecture accounts for it
  now.
- Running agent sessions is out of scope.
- #277 is closed and folded into this design.

<!-- removed-behaviour -->
- To-dos are not part of 3.0 (the owner, 2026-12-03, #366): a bounty is a
  long-lived topic with no lifecycle, a to-do exists to reach a finished
  state, and a task list without dates or reminders blurs what the product
  is. Where a bounty stands stays in its project-state record and journal.
  Builds 3 and 4 had them; schema step 7 drops their tables.
<!-- /removed-behaviour -->

## Words

| Word | Meaning |
| --- | --- |
| Signet | One user-owned store, now a SQLite database, served at its own MCP URL |
| Record | A memory: a fact, preference, decision or similar, with revisions |
| Journal | Short entries on what happened, in a bounty or signet-wide |
| Bounty | A named topic (a named scope), which an agent primes on in one call |
| Attachment | A bounty's working file |
| Puck | A page in a bounty: HTML, boards and live views of records |
| Holotable | The mechanism that shows pucks to the human live and carries edits both ways |
| Chain code | A read-only snapshot of an outside source that a record or puck cites |
| Foundling | An outside knowledge source; *adopting* one brings its items into the signet, read-only |
| The Creed | Mandalore's description of itself and of what a harness should do when |
| The Armorer | A harness fitting its own configuration to the Creed |
| The droid | An agent the operator configures to do upkeep jobs Mandalore publishes |

## Areas

| # | Area | Decision in one line |
| --- | --- | --- |
| 1 | [Data model](01-data-model.md) | One `signet.db` per signet: typed, strict tables; history as append-only rows; one provenance row per write; 2.x's supersession, visibility and move graphs kept; blobs in the database; a mapping for every 2.x object |
| 2 | [Retrieval](02-retrieval.md) | FTS5 plus Qwen3-Embedding-0.6B (Q8_0) in a supervised `llama-server`, fused by reciprocal rank fusion; 2.x's rules gate unless a fitted gate matches it on every private set; own records above puck text, with adopted items in their own keyword list (#349) |
| 3 | [History and portability](03-history-and-portability.md) | Append-only tables replace Git history; encrypted WAL-segment backup with daily snapshots and a weekly restore drill to operator-configured destinations; a versioned JSON Lines export |
| 4 | [Server state](04-server-state.md) | A separate `server.db` for OAuth, installations, passkeys, sessions and observations, backed up as its own encrypted stream, never exported; health, the upkeep schedule and backup bookkeeping in `upkeep.db` beside it, not backed up |
| 5 | [MCP surface](05-mcp-surface.md) | 22 tools (20 in 3.0, `memory_link` and `memory_compile` in 3.2) named `<noun>_<verb>`, with generic `search` and `get`; every 2.x tool kept, renamed, merged or removed |
| 6 | [The Creed and the Armorer](06-creed-and-armorer.md) | A versioned Creed in the binary, served by a short instructions pointer, a tool, a resource and a page; per-day call counts by tool and event, plus the Creed version each installation reports, tell a harness how well it is fitted; no prompts or arguments |
| 7 | [Pucks and the holotable](07-pucks-and-holotable.md) | Pucks as blocks; sanitized HTML with no agent script under a strict policy; Excalidraw boards merged by element version; server-sent events and an edit endpoint; a Go renderer; owner passkey sign-in for links |
| 8 | [Adopting foundlings](08-adopting-foundlings.md) | One sync contract (upsert, delete, full replace) for pushed and pulled sources; registration by admin only; content is data; adapters for 2.x signets, pinned Git document repositories and folders |
| 9 | [Migration from 2.x](09-migration.md) | One command that writes nothing in 2.x, reading a pinned 2.x commit, archiving every file verbatim, verifying every record's state and a content sample against the 2.x reader; rollback is running 2.x |
| 10 | [Upkeep without the user](10-upkeep.md) | Mechanical upkeep on the server's own schedule; failures surface in `signet_status` and the next session's start context (issue 2; `server status` and `/healthz` from issue 1) |
| 11 | [The droid](11-droid.md) | Jobs leased through `droid_claim` and reported through `droid_report`; small fixes applied as labelled, reversible revisions; withdrawals and changes to the user's decisions become proposals |
| 12 | [Chain codes](12-chain-codes.md) | Safe server-side capture or supplied files, content-addressed; citations to a verified passage; searchable on request, never injected; removal only by an accepted proposal; one-time bookmark import |
| 13 | [Build plan](13-build-plan.md) | Five issues in the set order (XL, XL, L, L, L), one 3.0.0 release after the last |

## Not in scope

Running or orchestrating agent sessions; any code; choosing a hosted vector
or model service.

## What changes for a 2.x user

- The server's data moves from a Git checkout and a state directory to two
  kinds of SQLite file, after one migration that leaves the 2.x data
  untouched.
- Backups go to a destination the operator configures, encrypted, instead of
  a Git remote.
- Clients keep their approvals and MCP URLs, but tool names change, and the
  Claude plugin goes away: each harness fits itself from the Creed.
- Foundlings are adopted into the signet instead of consulted through separate tools.
