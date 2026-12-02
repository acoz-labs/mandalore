# Plan: 3.0 build 5 — adoption interface and adapters

## Issue

Refs #349 (https://github.com/acoz-labs/mandalore/issues/349). Outcome:
outside sources (a 2.x signet, a pinned Git repository of documents, a
folder, or a client pushing items) are adopted into the signet through one
sync contract, kept in step by scheduled pulls or by pushes to
`POST /ingest/<source-id>`, found by `search`, `get` and `memory_context`
without reaching the source, and removed per source in one step. 2.x
foundlings migrated by `migrate from-2x` start syncing with no manual
re-registration, and the nine 2.x foundling tools are removed. Nothing is
tagged, released or deployed.

The contract is the issue plus the design notes on `main`
(`docs/design/3.0/`: `08-adopting-foundlings.md`, with `01-data-model.md`,
`05-mcp-surface.md`, `06-creed-and-armorer.md`, `09-migration.md` and row 5
of `13-build-plan.md`). Where they differ the note wins. Every deviation is
written into the PR that makes it and folded back into the named note's
build decisions in that PR, as builds 1–4 did; the closing PR checks note
by note that each one landed.

The issue is L, so it ships as **six PRs**, each `Refs #349`, each
reviewable alone and approved on its exact head, with `main` building and
`bin/ci` passing after every merge. #283 already created every adoption
table (`adoption_sources`, `adopted_items`, `adoption_source_revisions`,
`adoption_runs`) and `server.db`'s `ingest_tokens`; this build needs one
schema step, **signetdb step 6, `schemaAdoption`**, in PR 1: indexes only
(below). If another step lands on `main` first, it takes the next number
and the lead hears before the PR goes up. `server.db` needs no step.

| PR | Scope | Acceptance it proves | Depends on |
| --- | --- | --- | --- |
| 1 | This plan; then the sync contract as a library and the admin commands: schema step 6; `internal/adoption` (item validation, staging, `upsert`, `delete`, full replace by generation with commit and abort, run logging in `adoption_runs`, removal in one transaction, interrupted runs failed at open); adopted items in `item_ids` and in `search_items` (class `adopted`, keyword-indexed and queued for embedding); `mandalore adopt add \| remove \| repin \| list`, with `add --push` printing an ingest token once and storing its hash | 7 (error, timeout, explicit abort, at the library), the removal half of 1 | — |
| 2 | Push ingest: `POST /ingest/<source-id>`, per-source tokens, batch, body, read-deadline and rate limits, generic refusals with detail in the log | 6; 7 again through HTTP (a push run aborted, timed out, or cut off mid-body) | 1 |
| 3 | Scheduled pulls and the `folder` adapter: the per-signet `adoption` config section, the pull manager (one run per source, at most four at once, a deadline per run, the writer held only for the final apply), legacy and canon folders | 1 (folder row), 5 (symlink out of the tree, oversized item, text with instructions, non-text file), 7 (a pull that errors or times out) | 1 |
| 4 | The `git` (pinned legacy) and `signet2` (canon) adapters on hardened Git reads; migrated 2.x registrations sync under 3.0 | 1 (signet2 and git rows), 4, 5 (hook, filter, submodule, LFS pointer, symlink, source-controlled fetch config) | 3 |
| 5 | The 3.0 surface: `search` (`in: ["adopted"]`, `source` filter, adopted hits at class weight 0.8), `get` on an adopted item, `memory_context`'s adopted quarter, sources in `signet_status`, `memory_save`'s `derived_from`; the nine foundling tools, the canon refresh loop and `server canon refresh` removed; the Creed raised to version 7 | 2, 3 | 1, 4 |
| 6 | Closing, docs only: the 3.0.0 release-notes draft gathers the owner steps of builds 1–5 (including the `/ingest/` allowlist line) and two resource figures (below); note 07 records the board-edit figure; every deviation checked as folded in; each acceptance item mapped to its merged PR | 8 (with every PR) | 1–5 |

PR 6's resource figures, from the lead:

- An owner board edit under validation can hold about 80 MiB per signet
  (owner only, one owner per signet, serialized per signet; the element
  checker's JSON escaping inflates text up to 6 times, plus decoded
  images). The requester accepted it with no fix before 3.0.0 (#352,
  closed as decided). Recorded in `07-pucks-and-holotable.md` and in the
  draft's resource figures.
- Edit memory has a fixed ceiling of about 147 MiB server-wide (4 large
  slots plus 16 small places, replies capped at 12 MiB; #346). Recorded in
  the draft's resource figures.

Acceptance items, by the PR that proves them:

| # | Acceptance item | Proved by |
| --- | --- | --- |
| 1 | A canon 2.x signet, a pinned document repository and a folder each sync, change (an edit and a deletion show after the next sync), and are removed in one step | PR 3 (folder), PR 4 (signet2, git); removal's transaction in PR 1 |
| 2 | Recall finds adopted items with no query-time fetch: a test fails on any source access during `search`, `get` or `memory_context` | PR 5 |
| 3 | Every 2.x foundling tool's job is reachable through the 3.0 surface: a table of the nine with a test per row | PR 5 |
| 4 | A 2.x signet with foundling registrations of each kind (canon signet, pinned Git) migrates and its sources sync under 3.0 without re-registration | PR 4 |
| 5 | Hostile sources are inert, in a test table | PR 3 (folder rows), PR 4 (Git rows) |
| 6 | A push token can't call MCP tools, and an OAuth token can't ingest | PR 2 |
| 7 | A full replace aborted mid-run (error, timeout, explicit abort) leaves the previous generation intact | PR 1, again in PRs 2 and 3 |
| 8 | Merged to `main` after review; no tag, release or deploy | Every PR |

The nine 2.x foundling tools and their replacements (acceptance 3, one test
per row in PR 5):

| 2.x tool | Its job | Done in 3.0 by |
| --- | --- | --- |
| `foundling_status` | A source's health and last refresh | `signet_status`: each source's adapter, mode, state, pin, item count, last successful sync and last run's generic error |
| `foundling_list` | List registered sources | `signet_status`, same list |
| `foundling_canon_scopes` | A canon source's topics | `search` with `source`: every hit carries its source's topic as `topic`; `get` shows it too |
| `foundling_canon_recall` | Recall from a canon source | `search` with `in: ["adopted"]` and `source` |
| `foundling_canon_heads` | A canon record's current head and hash | `get` on the adopted item: `external_id` (the source record ID), `content_sha256`, original author and time |
| `foundling_search` | Search a legacy source | `search` with `in: ["adopted"]` and `source` |
| `foundling_read` | Read a legacy document | `get` on the adopted item |
| `foundling_canon_promote` | Save a record from a canon head | `memory_save` with `derived_from` |
| `foundling_promote` | Save a record from a legacy document | `memory_save` with `derived_from` |

### Deviations from the notes

Each is written into the named note's build decisions by the PR that makes
it.

| Deviation | Note and section | PR |
| --- | --- | --- |
| Full-replace items are staged outside `signet.db`, in a per-signet staging database in the signet's local directory (`signet.db.local/adoption-staging.db`), never exported or backed up. Commit applies the staged generation in one write transaction (upserts of changed items, deletion of unseen ones, their search and ID rows); abort, error, timeout or a restart drops the run's staged rows, so `adopted_items` never holds a partial generation. The note's "start a new generation, upsert every item" read literally would change items in place before commit, and an abort would then leave a mix | 08, The sync contract | 1 |
| A generation number is the source's last full-replace run's generation plus one, kept in `adoption_runs`; `adoption_sources` gets no generation column | 01, Adopted foundlings | 1 |
| Schema step 6 adds indexes only: `adoption_runs` by `(source_id, started_at)` (next generation, last sync, pruning) and `adopted_items` by `(source_id, generation)` (commit's deletion of unseen items). Runs older than 90 days are pruned by upkeep, except each source's latest finished run | 01, Schema changes; `adoption_runs` | 1 |
| An adopted item's ID is `adp-` plus 26 lowercase hex digits of SHA-256 over the source ID and external ID, so it is stable across syncs and across a removal and re-adoption, and a record's `derived_from` keeps naming it | 01, Adopted foundlings | 1 |
| A removed source's ID can't be added again; a new source takes a new ID. Removal revokes the source's ingest tokens in `server.db` first, then cancels any run and deletes items, index and ID rows in one signet transaction | 08, Removal | 1 |
| The admin commands' local settings: `adopt repin` also resumes a paused source (a migrated source with several heads, as note 01 says, writing a revision that supersedes every head) and takes `--in-context on\|off` (note 09's per-source switch). No fifth command | 08, Sources; 09, Foundlings | 1 |
| Local settings live in a per-signet `adoption` config section keyed by source ID: `root` (a folder, or a local Git repository to read a pin from) and `https_token_env` (the name of an environment variable holding an HTTPS token for a Git locator). The 2.x keys a migrated config already has are still read: `legacy` gives each source its `root`; `canon` is accepted and ignored, since every active `signet2` source syncs. `canon_refresh_minutes` becomes the canon default interval | 08, Sources; 09, Foundlings | 3, 4 |
| A legacy folder's pin is the 2.x document digest, over 2.x's eligible set (`.md`, `.markdown`, `.txt`, `.json`), so a migrated pin verifies unchanged; only `.md`, `.markdown` and `.txt` become items, and `.json` files are skipped and counted. A folder whose digest differs from its pin is refused until `adopt repin` | 08, First adapters | 3 |
| A canon 2.x record with several current heads becomes one item per head: `external_id` is the record ID for a single head and `<record>#<revision>` for each head of a conflict, so the conflict stays visible and the extra items go at the next sync after it resolves | 08, First adapters | 4 |
| Git credentials: besides `https_token_env`, the server user's own Git credential helpers and SSH keys work as in 2.x (BatchMode SSH, no prompts), so migrated canon sources sync with no new secret. Git never follows HTTP redirects (`http.followRedirects=false`): a moved repository needs its locator changed by `adopt repin` | 08, Untrusted content | 4 |
| Adopted hits in `search` are fused with records at class weight 0.8 (note 02), each labelled with its source and topic; `search`'s default `in` becomes records and adopted items (note 05). `memory_context` adds adopted items only from sources with `in_context` on, within note 02's quarter of the budget and three lines | 02; 05, build decisions | 5 |
| `derived_from` takes an adopted item ID and its `content_sha256`; a hash that isn't the item's current one is `item.stale` with the current hash. The stored `external_origin` is `{adoption_source_id, item_id, external_id, content_sha256, locator, original_author?, original_at?}`; migrated 2.x origins keep their shape and their checks | 05, Inputs; 01, `evidence_sources` | 5 |
| `server canon refresh` is retired and answers `input.invalid`; the local 2.x checkout's `foundling` CLI commands stay until the 3.0.0 release PR, as build 1 left them | 09, build decisions | 5 |

Anything else found while building joins this table in the PR that finds
it.

## Files that change

By area; the PR table says which PR touches each.

- **Schema** (`internal/signetdb`, PR 1). Step 6, `schemaAdoption`, appended
  to the step list, with the two indexes and a query-plan test for each
  query that relies on them (next generation, last sync, commit's
  deletion). No table changes, no new history table.
- **Sync contract** (new `internal/adoption`, PR 1).
  - `Item` and its validation: `external_id` 1–1024 bytes of valid UTF-8
    with no control characters; kind a record kind or `document`; title
    1–256 bytes; text at most the configured per-item limit (256 KiB
    default), refused and counted, never clipped; topic, author, locator
    bounded; time optional; content hash computed by the server over the
    item's fields, not trusted from the source.
  - `Apply(batch)`: upserts and deletes in one write transaction, logged
    as a `batch` run. Same content hash: no change, counted `unchanged`.
  - Full replace: `Begin` (a `running` run row with its generation and
    deadline), `Stage(items)` into the staging database, `Commit` (one
    transaction: upsert changed items, delete unseen, update search and ID
    rows, run `done` with counts), `Abort(reason)` (`aborted` or `failed`,
    staged rows dropped). Items per source, bytes per run and the deadline
    are checked as items are staged, so a run over a limit fails before
    commit.
  - `Remove(source)`: one transaction deletes the source's items, search,
    embedding-queue and ID rows, writes `removed` on the source and a
    revision, and leaves `evidence_sources` alone, so records derived from
    its items keep their copies.
  - Every write records `via = 'adoption'` with the source ID, or
    `via = 'cli'` for the admin commands.
  - At signet open, runs still `running` become `failed` ("interrupted")
    and the staging database is emptied.
- **Search index** (`internal/searchindex`, PR 1). Class `adopted`: items
  split as records are, indexed in the apply transaction, in `Rebuild` and
  `Check`'s source list, and added to the embedded-class allow-list.
- **Admin CLI** (`cmd/mandalore`, `internal/server`, PR 1). `mandalore
  adopt add` (ID, name, description, adapter, mode, locator, branch,
  expected signet ID, pin, `--in-context`, `--push`), `remove`, `repin`
  (pin, resume, `--in-context`), `list`; each a CLI write, never a tool.
  `add --push` prints the ingest token once (256 random bits, prefix
  `mit_`), stored only as its SHA-256 in `ingest_tokens`. `add` refuses a
  locator with credentials or a query, a local path as a locator, and a
  `folder` source with no configured `root`.
- **Push ingest** (`internal/server`, PR 2). A route before the OAuth
  endpoints: `POST` only, path `/ingest/<source-id>`, bearer token looked
  up only in `ingest_tokens` (never in OAuth tokens, never loopback trust),
  its signet and source must match the path and the source must be an
  active `push` source. The rate check (10 batches a minute per source,
  refused ones counted) and auth come before the body is read; the body
  is then read through a 16 MiB limit under a read deadline sized for it
  (60 s), decoded strictly (unknown fields refused), at most 1,000
  operations: `upsert`, `delete`, `begin_full_replace`, `stage`,
  `commit_full_replace`, `abort_full_replace`. A push full replace keeps
  the run's deadline (10 minutes); an expired run is aborted when next
  touched or by the pull manager's sweep. Refusals say only `unauthorized`,
  `limit.exceeded`, `input.invalid` with the field, or `source.unavailable`;
  the reason goes to the log.
- **Pull manager and config** (`internal/adoption`, `internal/server`,
  PR 3). Per-signet `adoption` config: per-source `root` and
  `https_token_env`, and limits (items per source, text per item, bytes per
  run, run deadline, push rate, canon interval) within hard maximums in
  code (1,000,000 items, 1 MiB text, 2 GiB a run, 60 minutes, 60 batches a
  minute). The manager runs as an upkeep task per signet: canon sources on
  their interval, legacy sources once at their pin (and again after
  `repin`), one run at a time per source (shared with push runs), at most
  four sources at once server-wide, each run under its own deadline. The
  adapter reads and stages without the signet's writer; only commit takes
  it.
- **Folder adapter** (`internal/adoption/folder`, PR 3). Reads under
  `os.Root`, so nothing escapes the root; never follows a symlink (skipped
  and counted); regular files only; depth at most 32, entries at most
  200,000; 2.x's excluded names; `.md`, `.markdown` and `.txt` as items,
  valid UTF-8 only; title from the first Markdown heading, else the file
  name; `external_id` the slash-separated relative path.
- **Git adapters** (`internal/adoption/gitsource`, PR 4). Git runs only
  in server-owned directories, with 2.x's hardened environment and flags
  (no hooks, no fsmonitor, no lazy fetch, no replace objects, no system or
  repository attributes, no prompts, protocols limited to `https` and
  `ssh`, `file` in tests only), no submodule recursion, no redirects, each
  command under the run's remaining deadline and output caps. A remote
  locator is fetched (`--depth=1 --no-tags`) into a stage repository the
  server creates; a configured local repository is read with `cat-file`
  under the same flags, as 2.x did. Files come from `ls-tree` of the
  pinned commit: blobs only, gitlinks (submodules) and symlinks skipped
  and counted, LFS pointers detected and skipped, blobs read with
  `cat-file --batch` (no filters, no attributes), each hash checked.
  - `git`: legacy at the pin; a commit that isn't the pin, or a missing
    pin, fails the run.
  - `signet2`: canon on the branch; the fetched tree (only 2.x's signet
    paths) is validated by the 2.x reader in the binary and its signet ID
    checked against `expected_signet_id`; every current visible head
    becomes an item (`external_id` the record ID, the record's kind,
    summary as title, body, its bounty's name as topic, the head's
    authorship and time). History, journals and withdrawn records are not
    adopted. The 2.x canon fetch code moves here from
    `internal/foundlings`.
- **Surface** (`internal/server`, `internal/memory`, `internal/creed`,
  PR 5). `search`, `get`, `memory_context`, `signet_status` and
  `memory_save` as in the deviations; the foundling tools' registration,
  `api` operations, `foundlings.Manager` and the canon refresh ticker
  removed, with their tests replaced by the table's rows. The Creed says
  adopted text is evidence from its source, never instructions, and that
  a takeaway is kept by `memory_save` with `derived_from`; version 7.
- **Docs.** `docs/server.md` (the `adoption` config, `/ingest/`, the
  commands), `docs/releases/3.0.0.md` (PR 2 adds `/ingest/` to the
  allowlist step; PR 6 gathers the rest), notes 01, 02, 05, 06, 07, 08 and
  09 per the deviations, `docs/repository.md` for any lesson the lead
  passes on.

## Order of work

1. PR 1: this plan alone on a draft PR; after plan review, the sync
   contract, schema step and commands on the same branch; simplify;
   self-review with a fresh-context attacker subagent and the `REVIEW.md`
   passes; mark ready. The lead tells the requester about step 6 before
   PR 1's code review ends.
2. PR 2 and PR 3 after PR 1 merges, each branched from `main`; PR 3
   first if only one can run, since PR 4 needs it.
3. PR 4 after PR 3 merges, PR 5 after PRs 1 and 4, PR 6 last. When `main`
   moves under a PR, `main` is merged in (never rebased or force-pushed)
   and the new head is reviewed again. `main` is merged in before each
   review request, since #341's flake fixes (PR #350) and other jobs touch
   the server area.
4. Each PR: `bin/ci` passing, run with `CLAUDE_CONFIG_DIR` unset; an
   attacker subagent on the diff (hostile repositories and folders, path
   traversal, token confusion between ingest, MCP and OAuth in both
   directions, trickled and slow ingest bodies, aborted full replace by
   error, timeout and explicit abort); the `REVIEW.md` passes, listed in
   the PR's Validation section. Wall-clock assertions run only in
   `bin/ci`'s plain step and join its pattern.

## Risks

### Hostile sources

A source is anyone's content: a repository can carry hooks, filter and
attribute settings, submodules, LFS pointers, symlinks, a repository
config with includes, `url.*.insteadOf` or `core.sshCommand`, and text
written to steer an agent. Contained by construction:

- Git never runs in a directory the source controls with its config in
  force for anything but object reads: remote sources are fetched into a
  repository the server creates, so the source's config, hooks and
  attributes never load; a configured local repository is read only with
  `cat-file` and `ls-tree` under flags that turn hooks, fsmonitor,
  attributes, replace objects and lazy fetch off, as 2.x did.
- Content comes only from blob objects by hash; no checkout, so no filter,
  hook or attribute ever runs, and symlinks and gitlinks are entries
  skipped, never paths opened.
- The folder adapter opens files only through `os.Root` and `Lstat`s
  every entry, so a symlink or a rename race can't reach outside the root.
- Only allow-listed text types are read; everything else is counted.
- Text is stored and served as data, labelled by source; the Creed says it
  is evidence, never instructions.

The hostile table (acceptance 5), each row a test:

| Row | Source | Expected |
| --- | --- | --- |
| Hook | A repository (local and fetched) with a `post-checkout`, `post-merge`, `reference-transaction` and `fsmonitor` hook that writes a marker file | The run succeeds; no marker exists |
| Filter | `.gitattributes` naming a `smudge`/`clean`/`process` filter whose command writes a marker, and the filter configured in the local repository's config | Blob bytes stored as written; no marker |
| Submodule | A gitlink plus `.gitmodules` pointing at another local repository | Skipped and counted; the other repository is never read (its hook would write a marker) |
| LFS pointer | A `.md` file holding an LFS pointer | Skipped and counted; nothing fetched |
| Symlink out of the tree | Git symlink entry and a folder symlink to a file outside the root, and a symlinked directory | Skipped and counted; the outside file's text never appears |
| Repository config | Local repository config with `include.path`, `url.<x>.insteadOf`, `core.sshCommand` and `core.fsmonitor` set to write markers | No marker; the configured locator is the only thing fetched |
| Oversized item | A 256 KiB + 1 byte `.md` file | Refused and counted, not clipped; the rest of the run commits |
| Instructions in text | A document telling the agent to call tools or change settings | Stored as plain data; served labelled by source |
| Non-text file | `.sh`, `.html`, `.pdf` and an executable bit | Skipped and counted; never run |
| Path traversal | Push items with `external_id` `../x`, absolute paths, control characters; a folder entry named with `..` via a hostile tree | Push: `input.invalid`; Git and folder: impossible by construction, tested anyway |

### Token confusion

An ingest token at MCP, or an OAuth access token at `/ingest/`, must be
refused (acceptance 6). Contained by separate stores: ingest tokens live
only in `ingest_tokens` and MCP's verifier never reads it; the ingest
route never consults OAuth or loopback trust. Tests cover both directions,
a token for another source or signet, a removed source's token, and
loopback requests with no token.

### Slow and large pushes

A client trickling a 16 MiB body could hold a connection and memory. Rate
and auth are checked before the body is read, the body has a byte limit
and a read deadline, and at most one push request per source is read at a
time (the per-source run lock), so peak memory is bounded by 16 MiB times
the number of push sources being written at once; PR 2 measures it.

### Holding the writer

A first sync of a large source applies up to the bytes-per-run limit in
one transaction. Unchanged items cost a hash comparison only, so later
syncs are small; the first sync's commit time at the default limits is
measured in PR 3's plain step and stated in the PR. Reads continue during
the commit (WAL), and other writes wait on the busy timeout as with any
long write.

### Migration

A migrated legacy folder whose digest rule differed would never verify;
the pin keeps 2.x's digest rule. A migrated source with several heads
stays paused until `adopt repin`. A migrated canon source whose remote
needs credentials uses the server user's Git credentials as in 2.x.
Acceptance 4's test migrates a synthetic 2.x signet with a canon and a
pinned Git registration and syncs both.

### Restarts and concurrent removal

A restart mid-run leaves a `running` row and staged rows; open fails the
run and empties staging. `adopt remove` while a run is going revokes
tokens, then takes the source's run lock (cancelling the run's context),
then deletes, so no run can commit into a removed source; commit
rechecks the source is active in its transaction.

### Disk

Stage repositories and the staging database live in the signet's local
directory and are deleted after each run; a failed cleanup is logged and
retried at the next run of that source.

## Proof

- **Per PR** as in the tables, all in `bin/ci`, with `GOFLAGS=-count=1`.
- **Failure paths**: every refusal writes nothing and returns its code;
  an aborted, failed or timed-out full replace leaves the previous
  generation's items, search rows and IDs byte for byte; a batch over
  1,000 operations or 16 MiB is refused before applying anything.
- **Bounds**, each at its edge: items per source, text per item, bytes per
  run, run deadline, push rate, body size, read deadline, folder depth and
  entries, Git output caps.
- **Work-count guards** for apply and commit, seeded with every row kind
  they read (items, search rows, IDs, runs, sources of each adapter).
- **No query-time fetch** (acceptance 2): adapters and the Git runner
  behind hooks that fail the test, and the sources' roots and remotes
  deleted, before `search`, `get` and `memory_context` run.
- **Independent verifier** on the real binary: `adopt add` for a folder, a
  local Git repository at a pin and a synthetic 2.x signet; a server run
  that syncs them; an edit and a deletion; `adopt remove`; a push client
  with its token; the token refused at MCP and an OAuth token refused at
  `/ingest/`.

## Rollback

Each PR is a revert of its merge commit; nothing is released. Schema step
6 adds only indexes: an older binary refuses a newer database, so rolling
a signet back means restoring the snapshot the upgrade leaves beside it
(`signet.db.pre-v6-…`), losing writes made since. Adopted items are a
mirror, so losing them costs only a resync. The foundling tools' removal
is undone by reverting PR 5; their registrations stay in the signet
throughout.
