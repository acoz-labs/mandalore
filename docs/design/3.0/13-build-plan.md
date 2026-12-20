# 13. Build plan

> **The canvas was removed in 4.0.** What this page says about pucks, boards
> and the holotable describes 3.x; Mandalore 4.0.0 removed them
> ([#441](https://github.com/acoz-labs/mandalore/issues/441),
> [4.0.0](../../releases/4.0.0.md)).

3.0 is built in five follow-up issues, in the order the design issue set,
and released once as 3.0.0 after the fifth. Each issue is a reviewed merge
with its own plan; none releases on its own. Sizes are rough: **M** is about
a week and one or two PRs, **L** two to three weeks and several PRs, **XL**
a month or more, split into sub-issues. 3.0.0 released all five (#383); the
plan below is kept as it was decided.

## Decision

| # | Issue | Size | Contains | Done when |
| --- | --- | --- | --- | --- |
| 1 | Storage, migration and backup | XL | `signet.db` and `server.db` schemas; the engine's records, revisions, visibility, moves, labels and journal on SQLite with the 2.x rules; provenance; blobs and the blob sweep; the 2.x reader kept for migration; `migrate from-2x` and `migrate verify`; encrypted backup, snapshots and the restore drill; export and import; the upkeep scheduler and health table. All 22 2.x tools keep working on the new store with 2.x keyword ranking (the foundling tools still read the references 2.x config names, and their promotions write to the new store), so this issue can be accepted on its own. | A copy of a synthetic 2.x signet migrates and verifies; every 2.x tool test passes on SQLite; a backup restores in the drill; an export imports into an empty signet with equal counts |
| 2 | MCP surface and the Creed | XL | The memory, journal, bounty, status and proposal tools (`creed_get`, `memory_context`, `search`, `get`, `bounty_list`, `bounty_prime`, `signet_status`, `memory_save`, `memory_withdraw`, `memory_restore`, `memory_move`, `journal_add`, `bounty_save`, `proposal_decide`, `droid_claim`, `droid_report`) replacing the 13 2.x memory tools; the 9 2.x foundling tools stay served unchanged beside them until issue 5; the Creed, its versioning and the server instructions; client observations and `signet_status`; hybrid retrieval (FTS5, the supervised embedder, fusion, the gate interface with the rules gate, the fitted-gate experiment and its second stage); the evaluation report format; the droid contract with `tidy`, `bounty-upkeep`, `organisation-audit` and `probe-questions`; proposals | Every 2.x memory tool's job is reachable through the new surface, which issues 3 and 4 extend to the full 20 tools (21 until #366 removed `todo_save`), and the 2.x foundling tools still pass their tests; the public evaluation meets or beats 2.5.1 on every set; a harness fitted only from the Creed passes a scripted session |
| 3 | Pucks and the holotable | L | Puck and block tables; `puck_save` and `puck_render`; owner pages for pucks and blobs; the HTML sanitizer and page policy; the page with live record and to-do blocks (with a minimal to-do store: a bounty's open to-dos, ticked done; `todo_save` is issue 4's); server-sent events and the edit endpoint; board merge; the Go renderer; vendored Excalidraw; the `findability` job for pucks | An agent and a browser edit one board at once and converge; the renderer shows a freehand mark; a hostile HTML block renders inert |
| 4 | Bounty attachments, to-dos and chain codes | L | Attachment and to-do tables; `attachment_save`, `todo_save` and `chaincode_capture`, with the safe fetcher and text extraction; citations; bookmark import; `findability` for attachments; chain-code removal proposals | Capture refuses every non-public address in a test table; a citation's quote is verified; a bookmark export imports without fetching |
| 5 | Adoption interface and adapters | L | The sync contract; push ingest with its tokens; scheduled pulls; the `signet2`, `git` and `folder` adapters; removal per source; migrated 2.x foundlings start syncing; the 9 2.x foundling tools are removed, their jobs now done by `search`, `get`, `memory_save` and `signet_status` | A canon 2.x signet, a pinned document repository and a folder each sync, change, and are removed in one step; recall finds adopted items with no query-time fetch; every 2.x foundling tool's job is reachable through the 3.0 surface |

To-dos (builds 3 and 4) were removed before 3.0.0 (#366): they aren't part
of 3.0 ([why](README.md)), and schema step 7 drops their tables.

After issue 5: release acceptance of 3.0.0 under the repository's usual
process, including the requester's private evaluation run (which also
decides the default gate) and the old-to-new migration on a real-size copy.

### Order of risky steps

- **The 2.x Claude plugin retires only with the 3.0.0 release.** Installed
  plugins follow the marketplace on `main` (#229), so removing or changing
  the plugin on `main` before the release would change live 2.x installs.
  The removal is the release PR's last change, or #229 is fixed first.
- **2.x maintenance.** Before issue 1 merges, a `2.x` branch is cut from the
  last 2.x release, v2.5.1, so security and bug fixes can still ship as 2.5.x while
  `main` moves to 3.0.
- **New public paths.** Puck pages and their events, edits and renders
  (`/p/…`), blob downloads (`/b/…`), the pages' assets (`/h/…`), chain-code
  pages (`/c/…`, build 4), `/creed` and `/ingest/…` are new public HTTP
  paths, so each joins the live deployment's web
  firewall allowlist at rollout; the 3.0.0 release notes carry that step for
  the owner.
- **Migration first, on copies.** Issue 1 runs the migration against
  synthetic signets in CI and against a copy of a real signet in
  acceptance; nothing touches a live signet until the 3.0.0 cutover.

## Reasons

- Storage first: everything else stores into it, and keeping the 2.x tools
  working on it lets the riskiest change be accepted alone.
- The surface and retrieval come next because every later feature is a tool
  on it, and the gate decision needs the most evaluation time.
- Pucks before attachments and chain codes: the prototype already proved
  them, and chain-code citations from puck blocks reuse the block machinery.
  Blobs come with storage in issue 1, since both pucks and attachments need
  them.
- Adoption last, as the requester settled; the tables and migration mapping
  for it exist from issue 1.

## Alternatives rejected

- **Releasing each issue as 3.0 betas** to users. Users would cut over to a
  system missing foundlings and pucks, then again later. Pre-release
  candidates for acceptance are fine; user releases wait.
- **Retrieval as its own issue.** The issue order is fixed by the design
  issue; retrieval belongs with the surface it serves.
- **Building pucks and attachments together.** One XL issue instead of two
  reviewable L ones.

## Open questions

- **Where the droid's later jobs land.** `findability` needs pucks and
  attachments, so it is split across issues 3 and 4; if issue 2 runs long,
  the droid contract can move into issue 3.
- **Pre-release tags.** Should acceptance of issues 1–4 use tagged
  pre-release candidates (`3.0.0-rc.N`) or untagged builds?
