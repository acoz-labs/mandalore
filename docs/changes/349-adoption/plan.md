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
schema step, **signetdb step 6, `schemaAdoption`**, in PR 1: one index
(below). If another step lands on `main` first, it takes the next number
and the lead hears before the PR goes up. `server.db` needs no step.

| PR | Scope | Acceptance it proves | Depends on |
| --- | --- | --- | --- |
| 1 | This plan; then the sync contract as a library and the admin commands: schema step 6; `internal/adoption` (item validation, staging, `upsert`, `delete`, full replace by generation with commit and abort, run logging in `adoption_runs`, removal in one transaction, interrupted runs failed at open); adopted items in `item_ids` and in `search_items` (class `adopted`, keyword-indexed and queued for embedding); `mandalore adopt add \| remove \| repin \| list`, with `add --push` printing an ingest token once and storing its hash | 7 (error, timeout, explicit abort, at the library), the removal half of 1 | — |
| 2 | Push ingest: `POST /ingest/<source-id>`, per-source tokens, auth before the rate count, refusal at once while a source is busy, batch, body, read-deadline and rate limits, generic refusals with detail in the log | 6; 7 again through HTTP (a push run aborted, timed out, or cut off mid-body) | 1 |
| 3 | Scheduled pulls and the `folder` adapter (2.x's folder reader, moved): the per-signet `adoption` config section, the pull manager (one run per source, at most four at once, a deadline per run, the writer held only for the final apply), legacy and canon folders | 1 (folder row), 5 (folder symlink, FIFO swap, oversized item, text with instructions, non-text file), 7 (a pull that errors or times out) | 1 |
| 4 | The `git` (pinned legacy) and `signet2` (canon) adapters on one hardened Git runner; migration keeps what the 2.x server served; migrated 2.x registrations sync under 3.0 | 1 (signet2 and git rows), 4, 5 (global and system config, hook, filter, repository config, submodule, LFS pointer, Git symlink, each with its control, plus the runner's recorder) | 3 |
| 5 | The 3.0 surface: `search` (`in: ["adopted"]`, `source` filter, adopted hits at class weight 0.8), `get` on an adopted item, `memory_context`'s adopted quarter, sources in `signet_status`, `memory_save`'s `derived_from`; the nine foundling tools, the canon refresh loop and `server canon refresh` removed; the Creed raised to version 7. *As built:* adopted items stay keyword-only and unembedded, so removal and deletion leave no `embed_queue` rows and the removal test's "no `embed_queue` row" stands (#354 review asked for drop requests only if `adopted` joined the embedded classes) | 2, 3 | 1, 4 |
| 6 | Closing, docs only: the 3.0.0 release-notes draft gathers the owner steps of builds 1–5 (including the `/ingest/` allowlist line) and two resource figures (below); note 07 records the board-edit figure; every deviation checked as folded in; each acceptance item mapped to its merged PR. *As built:* also the edit-memory figure (about 148 MiB, #346), the repository lessons, and the notes' leftover text the deviation check found | 8 (with every PR) | 1–5 |
| 7 | The canon-source health check note 10 deferred to issue 5 (the requester's ruling after PR 6): `adoption sources`, a per-signet upkeep task every minute, warns while an active canon source the server pulls has failed its last 3 runs, computed from `adoption_runs` by its index (no schema step); `signet_status` and the session-start warnings line carry it, and a successful run clears it with the existing one-time recovered line; push, paused and removed sources never warn; runs ended by a server stop or an abort count neither way; a generic message, with the sources and codes in the log only | 9 | 3 |

PR 6's resource figures, from the lead:

- An owner board edit under validation can hold about 80 MiB per signet
  (owner only, one owner per signet, serialized per signet; the element
  checker's JSON escaping inflates text up to 6 times, plus decoded
  images). The requester accepted it with no fix before 3.0.0 (#352,
  closed as decided). Recorded in `07-pucks-and-holotable.md` and in the
  draft's resource figures.
- Edit memory has a fixed ceiling of about 147 MiB server-wide (4 large
  slots plus 16 small places, replies capped at 12 MiB; #346). Recorded in
  the draft's resource figures. *As built:* about 148 MiB, as #346's plan
  works it out (4 × 36 MiB plus 16 small places of at most 240 KiB);
  also recorded in note 07.

Acceptance items, by the PR that proves them:

| # | Acceptance item | Proved by |
| --- | --- | --- |
| 1 | A canon 2.x signet, a pinned document repository and a folder each sync, change (an edit and a deletion show after the next sync), and are removed in one step | PR 3 (folder), PR 4 (signet2, git); removal's transaction in PR 1 |
| 2 | Recall finds adopted items with no query-time fetch: a test fails on any source access during `search`, `get` or `memory_context` | PR 5 |
| 3 | Every 2.x foundling tool's job is reachable through the 3.0 surface: a table of the nine with a test per row | PR 5 |
| 4 | A 2.x signet with foundling registrations of each kind (canon signet, pinned Git) migrates and its sources sync under 3.0 without re-registration. The test also migrates a legacy local folder registration (it syncs at its 2.x pin), a canon registration the 2.x config's `canon` list leaves out and a legacy one its `legacy` map leaves out (both stay paused, nothing fetched, until `adopt repin --resume` resumes them) | PR 4 |
| 5 | Hostile sources are inert, in a test table | PR 3 (folder rows), PR 4 (Git rows) |
| 6 | A push token can't call MCP tools, and an OAuth token can't ingest | PR 2 |
| 7 | A full replace aborted mid-run (error, timeout, explicit abort) leaves the previous generation intact | PR 1, again in PRs 2 and 3 |
| 8 | Merged to `main` after review; no tag, release or deploy | Every PR |
| 9 | A canon source failing 3 runs in a row warns in `signet_status` and once in the next session's start context; a successful run clears it, with the one-time recovered line; a paused or removed source never warns; a threshold of 2 or 4 fails a test (`TestAdoptionSourcesCheck`, `TestAdoptionSourcesHealthSurfaces`) | PR 7 |

*As built:* the plan's PRs merged as #354 (PR 1, 98bc40f), #360 (PR 2,
2441989), #356 (PR 3, f6a35fb), #359 (PR 4, afebe21), #361 (PR 5,
29ee24c) and #363 (PR 7, 2b894b0). The tests that prove each item:

| # | Merged PR | Tests |
| --- | --- | --- |
| 1 | #356, #359, #354 | `TestFolderSyncsChangesAndIsRemoved`, `TestGitSourceSyncsChangesAndIsRemoved`, `TestSignet2SourceSyncsChangesAndIsRemoved`, `TestRemoveSourceInOneStep` |
| 2 | #361 | `TestRecallReachesNoSource` |
| 3 | #361 | `TestFoundlingToolJobsOnThe30Surface`, one subtest per tool |
| 4 | #359 | `TestMigratedFoundlingsSync` |
| 5 | #356, #359 | `TestHostileFolders`; `TestHostileGitGlobalAndSystemConfig`, `TestHostileGitRepositoryHooksFiltersAndConfig`, `TestHostileGitSubmoduleLFSAndSymlink`; the configured-root rows `TestPartialCloneRootIsNotLazilyFetched`, `TestReplaceRefsAreIgnored`, `TestAlternatesRootIsRefused` |
| 6 | #360 | `TestIngestAndOAuthTokensDontCross` |
| 7 | #354, #360, #356 | `TestAbortedFullReplaceKeepsThePreviousGeneration` (abort, error, timeout, over the limit), `TestPushedFullReplaceEndingEarlyKeepsThePreviousGeneration`, `TestFailedPullsKeepThePreviousGeneration` |
| 8 | All, and this closing PR | Each merged after review; nothing tagged, released or deployed |
| 9 | #363 (PR 7) | `TestAdoptionSourcesCheck` (the threshold, what counts, push, legacy, paused and removed sources), `TestAdoptionSourcesHealthSurfaces` (`signet_status`, the start line once, the recovered line) |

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
| Full-replace items are staged outside `signet.db`, in a per-signet staging database in the signet's local directory (`signet.db.local/adoption-staging.db`), never exported or backed up. Abort, error, timeout or a restart before commit drops the run's staged rows, so `adopted_items` keeps the previous generation whole. The note's "start a new generation, upsert every item" read literally would change items in place before commit, and an abort would then leave a mix | 08, The sync contract | 1 |
| Commit holds the writer in slices, not one transaction, when the change is large. Every tool write takes the signet's writer with a try-lock and answers `store.busy` (retryable) at once if it is held, so one long commit would refuse every `memory_save`, `journal_add` and board edit on the signet for its whole length. Commit applies only changed items (a same-hash item costs a comparison read before the writer is taken). A change set of at most 1,000 items and 4 MiB of text commits in one transaction, which is every sync but a first sync or a mass rewrite. A larger one commits in slices, each its own transaction of at most 1,000 items and 4 MiB: every upsert slice first, then the deletions of unseen items in slices of at most 1,000 items, the last of which marks the run `done`. Between slices the writer is released for at least as long as the slice held it. Each slice must hold the writer at most 1 s; PR 1's plain-step tests measure an upsert slice and a deletion slice at the limit and fail above 1 s. **While a sliced commit runs, readers see some new items beside old ones**: "the previous generation stays intact" covers abort, error and timeout before commit, not the commit window. Once commit starts it isn't cancelled by the run's deadline or an abort, and it always finishes: the staged rows are kept until the last slice commits, and every slice is idempotent (an upsert whose item already has the staged hash, or a deletion of an item already gone, does nothing), so the commit is finished from staging. The staging database records that the run is committing. A slice that fails (an I/O error, a full disk, `store.busy` behind an admin command) is retried 3 times, 1, 2 and 4 s apart; if it still fails, the run stays `running` and committing and the source's run lock is released, the manager retries the commit on the source's next tick, and server start finishes it before any new run of that source. Until it finishes, a push for that source gets `source.busy` and no new pull starts. So the source never holds a mix of generations at rest, except when the staging database itself is lost (it isn't backed up: a restore from backup, or the local directory deleted); then the run is marked `failed` (`interrupted`) at open and the next full replace converges | 08, The sync contract | 1 |
| A generation number is the source's last full-replace run's generation plus one, kept in `adoption_runs`; `adoption_sources` gets no generation column. A run's deadline is its `started_at` plus the run deadline configured when it began; configuration is read at server start, so it can't change mid-run (a restart fails the run anyway) | 01, Adopted foundlings | 1 |
| `adoption_runs.error` holds only a generic code (`source.unavailable`, `source.changed`, `limit.exceeded`, `deadline`, `aborted`, `interrupted`, `internal`), since `signet_status` shows it; the detail goes to the server log only | 01, `adoption_runs` | 1 |
| Schema step 6 adds one index: `adoption_runs` by `(source_id, started_at)` (next generation, last sync, pruning). *As built (PR 1):* the planned `adopted_items` `(source_id, generation)` index isn't needed, because commit finds unseen items by comparing the source's items (read by the UNIQUE `(source_id, external_id)` index) with the staged ones, and an item's `generation` is the generation that last changed it: recording every sighting would rewrite every unchanged item on every sync. Runs older than 90 days are pruned by upkeep (PR 3, with the pull manager), except each source's latest finished run | 01, Schema changes; `adoption_runs` | 1, 3 |
| *As built (PR 1):* within the server, a write that finds the signet's writer held by an adoption write waits for it, up to 2 s, instead of answering `store.busy` at once; behind anything else it still fails at once. Without it, a client retrying in step with the slices (each about 0.25 s, then an equal pause) was refused on every retry in testing | 08, The sync contract; 01, "A second writer waits" | 1 |
| *As built (PR 1):* a source with a run in progress or a commit to finish takes no new full replace or batch (the library refuses, not only its callers), so a pending commit can't overwrite a newer generation. Commit plans inside the staging database and reads one slice at a time, so its memory doesn't grow with the source; a run records its first plan's counts. Removal deletes set by set in its one transaction: about 1.2 s for 20,000 items measured, about 6 s for 100,000, during which the server's tool writes answer `store.busy` | 08, The sync contract, Removal | 1 |
| *As built (PR 3, the plan review's low):* a legacy source counts as synced once a full replace finishes done after its settings last changed; until then a failed run is retried every `canon_refresh_minutes`, so a legacy source whose first run failed still converges. Adoption writes from concurrent pulls wait for the writer up to 2 s behind any write instead of failing at once (four pulls committing together otherwise refused each other). A legacy folder's first pin is recorded by the commit that adopts its items, with a settings revision | 08, Push and pull, First adapters | 3 |
| *As built (PR 3, from its pre-review attacker pass):* a legacy source counts as synced once a done full replace *began* after its settings last changed, or the change was that run's own first pin, so a repin during a pull runs again. One commit or batch per signet applies at a time, so tool writes compete with one adoption writer. A queued pull takes its slot before its run lock. Each minute fails runs left staging past their deadline. A commit stops between slices when the server stops and resumes from staging. Roots are checked at read time against every signet's folder and the state directory, as they resolve. *From #356's review, a deviation from 2.x:* a file with several names must have every name inside the walk, or the folder is refused as `source.changed` (a hard link could read any file on the volume); inside links keep their 2.x pins. A pull waits for its signet's commit turn at most a minute, then leaves its commit pending and frees its slot. The FIFO row's bound is structural (a non-blocking open, checked with `SameFile`); its test fails if the read blocks, with no wall-clock assertion | 08, Push and pull, First adapters | 3 |
| *As built (PR 4):* the Git runner is as planned. The global- and system-config rows trap with a URL rewrite (`url.<trap>.insteadOf`) plus a hook path, since our command line overrides the hook path; each layer of their defence (stripping inherited `GIT_*`, `GIT_CONFIG_NOSYSTEM`, `GIT_CONFIG_SYSTEM`, `GIT_CONFIG_GLOBAL`) is checked by the call recorder, and the row fails once every layer is gone. A `git` source skips non-UTF-8 files rather than failing the run. A `signet2` source keeps 2.x's canon bounds. `migrate verify` skips the current settings of sources with a 3.0 settings revision. The HTTPS test trusts its test server through a test-only flag (`http.sslCAInfo`). From PR 4's pre-review attacker pass: the token goes only to `https` fetches; a root's `.git` must be a directory; stage repositories a crash left are removed at start; `signet2` fetches in its pin's object format and refuses paths differing only in case; Git's stderr is logged sanitized; `migrate verify` still compares a migration-paused source in every field but its state; and production's refusal of `file://` and local-path remotes, the Git bounds at their edges, and acceptance 4's no-fetch claim each have a test. The repository-config row shows its traps are real and stay unfired; the call recorder carries the proof that each override is present, since the adapter's object reads and fresh stage give that configuration nothing to act on | 08, build decisions; 09, build decisions | 4 |
| *As built (PR 2):* the body is one object: a batch (`upserts`, `deletes`) or one full-replace step (`full_replace`: `begin`, `stage` with `run_id` and `items`, `commit`, `abort`), at most 16 MiB and 1,000 items. Refusals add `run.ended` (a full replace that ended or passed its deadline) and refuse a request with an `Origin` header. A push request first finishes any commit of its source left part way. A body that misses its deadline keeps the deadline, so its connection is cut off instead of drained. Peak heap for a 16 MiB push: about 80 MiB. From PR 2's pre-review attacker pass: the apply runs on the server's lifetime, so a client gone mid-commit doesn't leave a mix; a retried commit of a run already done answers 200 with its counts; the pull manager finishes push sources' pending commits; `source.busy` names a running full replace; the failure bound is a sliding minute. A valid token for a paused source gets `409 source.unavailable` after authentication, not `unauthorized` as the plan's step 1 said. From #360's review: at most four push bodies at once server-wide, a slot taken after the run lock and before the body, so pushes hold about 320 MiB at most (the plan had bounded only one body per source) | 08, Push and pull | 2 |
| An adopted item's ID is `adp-` plus 26 lowercase hex digits of SHA-256 over the length-prefixed source ID and external ID (`<len>:<source>:<len>:<external>`, as 2.x's document digest frames names), so it is stable across syncs and a record's `derived_from` keeps naming it | 01, Adopted foundlings | 1 |
| A removed source's ID can't be added again; a new source takes a new ID. Removal revokes the source's ingest tokens in `server.db` first, then cancels any run and deletes items, index and ID rows in one signet transaction | 08, Removal | 1 |
| The admin commands' local settings: `adopt repin` also resumes a paused source (`--resume`; a migrated source with several heads, as note 01 says, writing a revision that supersedes every head) and takes `--in-context on\|off` (note 09's per-source switch). No fifth command | 08, Sources; 09, Foundlings | 1 |
| Local settings live in a per-signet `adoption` config section keyed by source ID: `root` (a folder, or a local Git repository to read a pin from) and `https_token_env` (the name of an environment variable holding an HTTPS token for a Git locator). A `root` may not overlap the folder holding `signet.db` or its local directory, as #283 PR 5 ruled for 2.x roots. The 2.x `legacy` map a migrated config already has still gives each source its `root`. `canon_refresh_minutes` becomes the canon default interval | 08, Sources; 09, Foundlings; 01, Local state | 3, 4 |
| The 2.x server's choice of what it served is kept. `migrate from-2x` reads the 2.x config's `canon` list and `legacy` map (it already parses both) and migrates a canon registration not in `canon`, or a legacy one not in `legacy`, as `paused`, so the 3.0 server fetches nothing the 2.x server didn't; `adopt repin --resume` resumes it. After migration the 3.0 server doesn't read `canon` (it accepts the key so a migrated config loads); a source's state decides | 09, Foundlings; 01, mapping table | 4 |
| The folder adapter is 2.x's folder reader, moved, with its rules unchanged, so a migrated pin verifies: the digest (`<len>:<name>:<len>:` then the bytes, per file in name order, SHA-256); the eligible set (`.md`, `.markdown`, `.txt`, `.json`, no file whose name starts with `.`, none under 2.x's excluded names); depth at most 64; at most 30,000 entries walked; at most 4 MiB a file, 10,000 files and 64 MiB a source; a file that isn't valid UTF-8 or holds a NUL byte, a symlink or a special file anywhere refuses the whole folder; the walk runs twice and must match. Only `.md`, `.markdown` and `.txt` files become items; `.json` files count in the digest and are skipped as items; a file over the per-item text limit (256 KiB) is in the digest but refused as an item and counted. These bounds are below note 08's defaults for items and bytes, so a folder source is at most 10,000 files and 64 MiB. A folder whose digest differs from its legacy pin fails the run (`source.changed`) until `adopt repin` | 08, First adapters, Untrusted content, Limits | 3 |
| A canon 2.x record with several current heads becomes one item per head: `external_id` is the record ID for a single head and `<record>#<revision>` for each head of a conflict, so the conflict stays visible and the extra items go at the next sync after it resolves | 08, First adapters | 4 |
| Git runs with global and system config off (`GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_SYSTEM=/dev/null`), unlike 2.x's canon fetch, which loaded the server user's `~/.gitconfig` for credential helpers. HTTPS credentials come only from the source's `https_token_env`, passed to Git through `GIT_CONFIG_COUNT` environment entries (an `http.extraHeader`), never in arguments, the signet or a log. The header is `Authorization: Basic <base64 of user:token>`, with the user from `https_token_user` (default `x-access-token`, which Git hosts accept with an access token; hosts that want another, such as `oauth2`, set it). SSH uses the server user's SSH keys and agent in BatchMode, as 2.x did. A migrated private HTTPS canon source therefore needs its token variable set in config: the "secrets that live in config" the issue allows. PR 4 adds the owner step to `docs/releases/3.0.0.md`: for each private HTTPS canon source, set `adoption.sources.<id>.https_token_env` (and `https_token_user` if the host needs it) and the variable before cutover; until then the source shows `source.unavailable` in `signet_status`. Git never follows HTTP redirects (`http.followRedirects=false`): a moved repository needs its locator changed by `adopt repin`. *As built:* `repin` has no locator flag; a moved repository needs a configured `root`, or removal and a new source. Test: a local `git http-backend` behind a test HTTP server checks the header arrives on the fetch, and a second server that answers with a redirect sees no follow-up request, so the header never reaches the redirect's target | 08, Untrusted content; 09, Foundlings | 4 |
| A push full replace has its own deadline, 30 minutes by default (hard maximum 120). At the defaults, 100,000 items in batches of 1,000 at 10 batches a minute is 100 stage batches plus begin and commit, 102 requests, at least 10.2 minutes, which the pull deadline of 10 minutes can't hold | 08, Limits | 2 |
| Push requests are refused at once while the source's run lock is held (`source.busy`, retryable), never queued | 08, Push and pull | 2 |
| Adopted hits in `search` are fused with records at class weight 0.8 (note 02), each labelled with its source and topic; `search`'s default `in` becomes records and adopted items (note 05). `memory_context` adds adopted items only from sources with `in_context` on, within note 02's quarter of the budget and three lines | 02; 05, build decisions | 5 |
| `derived_from` takes an adopted item ID and its `content_sha256`; a hash that isn't the item's current one is `item.stale` with the current hash. The stored `external_origin` is `{adoption_source_id, item_id, external_id, content_sha256, locator, original_author?, original_recorded_at?}`; migrated 2.x origins keep their shape and their checks | 05, Inputs; 01, `evidence_sources` | 5 |
| `server canon refresh` is retired and answers `input.invalid`; the local 2.x checkout's `foundling` CLI commands stay until the 3.0.0 release PR, as build 1 left them | 09, build decisions | 5 |
| *As built (PR 5), replacing the fusion row above:* adopted hits are a separate `adopted` list in `search`, ranked by keyword alone, not fused with records at 0.8; adopted items get no embeddings (a 100,000-item source would hold the embedder for hours, and no tuning set exists to fit the weight). `memory_context` adds its adopted lines only when the gate let a record in, since no meaning search gates adopted items alone. An empty query lists no adopted items. `memory_save` refuses a client-given `external_origin`. `derive` is a new Creed duty, counted on `memory_save` with `derived_from`. *From PR 5's pre-review attacker pass:* 2.x's promotion guard is kept: deriving content (source, external ID and hash) whose earlier derived record the owner withdrew is refused; a paused source's items can still be derived from, since they stay readable (2.x required an active registration because a disconnected one had no text). Search's source and in-context filters apply inside the ranking query, one hit per item. Adopted lines in per-prompt context come after every other line. Start ends interrupted adoption runs before anything serves, so a push or sync right after start isn't ended as interrupted; commits left part way still finish in the background. *From #360's review:* a body-less push (begin, commit, abort) gives its server-wide slot back once decoded | 02, 05, 06, 08, build decisions | 5 |

Anything else found while building joins this table in the PR that finds
it.

### The Claude plugin stays unchanged

No PR in this build changes `plugins/` or `.claude-plugin/` (#229: installed
plugins follow the marketplace on `main`, so a change there reaches live 2.x
installs). That includes the plugin's skill and its memory reference, which
name the foundling tools: they keep naming them until the 3.0.0 release PR
removes the plugin. Each PR's Validation section shows
`git diff --stat origin/main -- plugins .claude-plugin` with empty output.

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
  - `Apply(batch)`: upserts and deletes, logged as a `batch` run. Same
    content hash: no change, counted `unchanged`. *As built (#354 review):*
    a batch is at most 1,000 operations but up to 16 MiB of text, so it
    applies in 4 MiB slices, not one transaction; if a later slice fails
    the run is `failed` with earlier slices applied, and the client's retry
    converges, since every operation is idempotent.
  - Full replace: `Begin` (a `running` run row with its generation),
    `Stage(items)` into the staging database, `Commit` (changed items
    found by hash before the writer is taken, then applied in one
    transaction or in slices as the deviation says: upserts, then
    deletions of unseen items, the last transaction marking the run `done`
    with counts; staged rows are dropped only after it; a failed slice is
    retried and the commit finished from staging),
    `Abort(reason)` (`aborted` or `failed`, staged rows dropped). Items per
    source, bytes per run and the deadline are checked as items are
    staged, so a run over a limit fails before commit.
  - Every path that deletes an item (commit's unseen items, `delete`,
    removal) goes through one function, which removes its `search_items`
    rows and their `search_fts` entries, `embeddings`, `embed_queue` and
    `item_ids` rows, using the search index's existing delete
    (`internal/searchindex`, which already deletes embeddings).
  - `Remove(source)`: one transaction deletes every item of the source
    through that function, writes `removed` on the source and a
    revision, and leaves `evidence_sources` alone, so records derived from
    its items keep their copies.
  - Every write records `via = 'adoption'` with the source ID, or
    `via = 'cli'` for the admin commands.
  - At signet open, a run the staging database records as committing is
    finished from staging before the source's next run; every other run
    still `running` becomes `failed` (`interrupted`) and its staged rows are
    dropped. A running row with no staging behind it is failed too.
- **Search index** (`internal/searchindex`, PR 1). Class `adopted`: items
  split as records are, indexed in the apply transaction, in `Rebuild` and
  `Check`'s source list. *As built:* items are split into sections and
  chunks as chain codes are. PR 5 kept the class keyword-only, off the
  embedded-class allow-list and unfused (the PR 5 deviations row).
- **Admin CLI** (`cmd/mandalore`, `internal/server`, PR 1). `mandalore
  adopt add` (ID, name, description, adapter, mode, locator, branch,
  expected signet ID, pin, `--in-context`, `--push`), `remove`, `repin`
  (pin, resume, `--in-context`), `list`; each a CLI write, never a tool.
  `add --push` prints the ingest token once (256 random bits, prefix
  `mit_`), stored only as its SHA-256 in `ingest_tokens`. `add` refuses a
  locator with credentials or a query, a local path as a locator, a
  removed source's ID, and a `folder` source with no configured `root`.
- **Push ingest** (`internal/server`, PR 2). A route before the OAuth
  endpoints, `POST` only, path `/ingest/<source-id>`, in this order:
  1. **Auth.** The bearer token is hashed and looked up only in
     `ingest_tokens` (never in OAuth tokens, never loopback trust); its
     signet and source must match the path, and the source must be an
     active `push` source. A request that fails here never has its body
     read, gets `unauthorized` with the connection closed, and counts
     against no source. The lookup always runs, whatever else is
     happening, and a valid token always passes it. Failed lookups share
     one server-wide counter (600 a minute) that only throttles failures:
     above it a failed request is closed without a response body and its
     log line is sampled (one per second). It never refuses a valid token
     and never touches a source's budget.
  2. **Rate.** Only an authenticated request counts against its source's
     budget (10 a minute), whatever happens to it next.
  3. **Run lock.** The source's run lock is tried, not waited for: if a
     request or pull holds it, the request is refused at once with
     `source.busy` (retryable), body unread.
  4. **Body.** Read through a 16 MiB limit under a 60 s read deadline,
     decoded strictly (unknown fields refused), at most 1,000 operations:
     `upsert`, `delete`, `begin_full_replace`, `stage`,
     `commit_full_replace`, `abort_full_replace`.

  A push full replace has the push deadline (30 minutes); an expired run is
  aborted when next touched or by the pull manager's sweep. Refusals say
  only `unauthorized`, `limit.exceeded`, `source.busy`, `input.invalid`
  with the field, or `source.unavailable`; the reason goes to the log.
- **Pull manager and config** (`internal/adoption`, `internal/server`,
  PR 3). Per-signet `adoption` config: per-source `root`,
  `https_token_env` and `https_token_user`, and limits (items per source, text per item, bytes per
  run, pull and push deadlines, push rate, canon interval) within hard
  maximums in code (1,000,000 items, 1 MiB text, 2 GiB a run, 60 minutes a
  pull, 120 minutes a push, 60 batches a minute). The manager runs as an
  upkeep task per signet: canon sources on their interval, legacy sources
  once at their pin (and again after `repin`), one run at a time per
  source (the same lock push requests try), at most four sources at once
  server-wide, each run under its own deadline. The adapter reads and
  stages without the signet's writer; only commit takes it.
- **Folder adapter** (`internal/adoption`, PR 3). 2.x's folder reader
  (`internal/foundlings/source.go`), moved with its rules unchanged (the
  deviation lists them), including its open discipline: the root is
  `Lstat`ed before and after and must be the same directory; every path
  component is `Lstat`ed; files open under `os.Root` with
  `O_RDONLY|O_NOFOLLOW|O_NONBLOCK`, so a FIFO swapped in never blocks the
  open; the opened file must be regular and `os.SameFile` as the `Lstat`
  result; reads are capped at 4 MiB + 1; the walk runs twice and must
  match. Its digest code is shared with 2.x's pin check, not copied.
  Items: title from the first Markdown heading, else the file name;
  `external_id` the slash-separated relative path.
- **Git adapters** (`internal/adoption`, PR 4). One Git runner for every
  call, with a fixed hardening set, recorded by tests:
  - **Environment:** inherited `GIT_*` and `SSH_ASKPASS` removed;
    `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_SYSTEM=/dev/null`,
    `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_ATTR_NOSYSTEM=1`,
    `GIT_TERMINAL_PROMPT=0`, `GIT_OPTIONAL_LOCKS=0`, `GIT_NO_LAZY_FETCH=1`,
    `GIT_NO_REPLACE_OBJECTS=1`, `GIT_ALLOW_PROTOCOL=https:ssh` (`file` added
    only by a test-only hook). `HOME` stays the server user's, since SSH
    reads its keys and config from there; `GIT_CONFIG_GLOBAL` also stops
    Git's XDG user config, which the global-config trap below proves.
  - **Flags:** `core.hooksPath=/dev/null`, `core.fsmonitor=false`,
    `core.attributesFile=/dev/null`, `core.askPass=`,
    `credential.interactive=false`, `credential.helper=`,
    `protocol.allow=never` with `protocol.https.allow` and
    `protocol.ssh.allow` only, `protocol.ext.allow=never`,
    `protocol.file.allow=never` (tests excepted), `fetch.recurseSubmodules=false`,
    `submodule.recurse=false`, `http.followRedirects=false`,
    `core.sshCommand=ssh -oBatchMode=yes`.
  - Each call in its own process group, killed at the run's remaining
    deadline, with stdout and stderr capped.

  A remote locator is fetched into a stage repository the server creates
  under `signet.db.local`: `git fetch --depth=1 --no-tags
  --no-recurse-submodules -- <locator> <ref>`, where `<ref>` is the pinned
  commit for `git` (fetched by SHA, since the branch tip moves on) and
  `refs/heads/<branch>` for `signet2`. A remote that refuses a want by SHA
  fails the run (`source.unavailable`, detail in the log); the owner then
  configures a local `root`. When a source has both a configured `root`
  and a locator, the root wins and the locator isn't contacted. A local
  repository is read in place with `rev-parse`, `ls-tree` and `cat-file`
  only, under the same set. Files come from `ls-tree -rz` of the commit:
  blobs only; gitlinks (submodules) and symlinks skipped and counted; LFS
  pointers detected and skipped; blobs read with `cat-file --batch` (no
  `--filters`, no `--textconv`), each hash checked.
  - `git`: legacy at the pin; a commit that isn't the pin fails the run.
  - `signet2`: canon on the branch; the fetched tree (only 2.x's signet
    paths) is validated by the 2.x reader in the binary and its signet ID
    checked against `expected_signet_id`; every current visible head
    becomes an item (`external_id` the record ID, the record's kind,
    summary as title, body, its bounty's name as topic, the head's
    authorship and time). History, journals and withdrawn records are not
    adopted. The 2.x canon fetch code moves here from
    `internal/foundlings`.
- **Migration** (`internal/memory/import2x.go`, `internal/migrate2x`,
  PR 4). Registrations the 2.x config didn't serve migrate as `paused`
  (deviation above); the migration's verification checks each source's
  state against the 2.x config it read.
- **Surface** (`internal/server`, `internal/memory`, `internal/creed`,
  PR 5). `search`, `get`, `memory_context`, `signet_status` and
  `memory_save` as in the deviations; the foundling tools' registration,
  `api` operations, `foundlings.Manager` and the canon refresh ticker
  removed, with their tests replaced by the table's rows. The Creed says
  adopted text is evidence from its source, never instructions, and that
  a takeaway is kept by `memory_save` with `derived_from`; version 7.
  Nothing under `plugins/` or `.claude-plugin/` changes.
- **Docs.** `docs/server.md` (the `adoption` config, `/ingest/`, the
  commands), `docs/releases/3.0.0.md` (PR 2 adds `/ingest/` to the
  allowlist step; PR 6 gathers the rest), notes 01 (local state: the
  staging database and stage repositories under `signet.db.local`, and
  the root-overlap rule for `adoption.sources.<id>.root`), 02, 05, 06, 07, 08
  (including that `.json` files are read for a folder's digest) and 09 per
  the deviations, `docs/repository.md` for any lesson the lead passes on.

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
   the PR's Validation section with `git diff --stat origin/main --
   plugins .claude-plugin` (empty). Wall-clock assertions run only in
   `bin/ci`'s plain step and join its pattern.

## Risks

### Hostile sources

A source is anyone's content: a repository can carry hooks, filter and
attribute settings, submodules, LFS pointers, symlinks, a repository
config with includes, `url.*.insteadOf` or `core.sshCommand`, and text
written to steer an agent. Contained by construction:

- Remote sources are fetched into a repository the server creates, so the
  source's config, hooks and attributes never load. A configured local
  repository is read only with `rev-parse`, `ls-tree` and `cat-file` under
  the hardening set, as 2.x did. Global and system Git config never load.
- Content comes only from blob objects by hash; no checkout, so no filter,
  hook or attribute ever runs, and symlinks and gitlinks are entries
  skipped, never paths opened.
- The folder adapter keeps 2.x's open discipline (above), so neither a
  symlink, a rename race nor a FIFO swapped in mid-walk escapes the root
  or blocks a pull slot.
- Only allow-listed text types become items; everything else is counted.
- Text is stored and served as data, labelled by source; the Creed says it
  is evidence, never instructions.

Most of these traps would pass even with a hardening flag removed, because
the commands the adapters run don't trigger them. So the proof has two
parts:

- **A recorder.** In tests the Git runner records every invocation's
  arguments and environment. One test runs every adapter path (local and
  fetched, `git` and `signet2`, success and failure) and asserts every
  recorded call carries the whole hardening set above, no inherited `GIT_*`
  variable, and no subcommand outside `init`, `fetch`, `rev-parse`,
  `ls-tree` and `cat-file`. Dropping any one flag fails it.
- **Traps with positive controls.** Each trap fixture first runs a plain
  `git` command that must fire its marker (the control), in the same
  environment the test then gives the adapter; only then does the adapter
  run, and its marker must be absent. A control that doesn't fire fails
  the test, so a fixture that can't trigger proves nothing silently.

The hostile table (acceptance 5), each row a test:

| Row | Source | Control (must fire) | Adapter (must not) |
| --- | --- | --- | --- |
| Global config | A test `HOME` whose `.gitconfig` (and `.config/git/config`) sets `core.hooksPath` to a directory with a `reference-transaction` hook, and an `include.path` to a file setting the same | `git fetch` into a new repository under that `HOME` writes the marker | A fetched and a local source sync under that `HOME`; no marker |
| System config | `GIT_CONFIG_SYSTEM` in the server's environment naming a file with the same hook path and include | Same plain fetch writes the marker | No marker |
| Hook | A repository (local and fetched) with `post-checkout`, `post-merge`, `reference-transaction` hooks and an `fsmonitor` hook command, each writing a marker | `git checkout` and `git status` in it write markers | No marker; the run succeeds |
| Filter | `.gitattributes` naming a `smudge`/`clean`/`process` filter whose command writes a marker, configured in the local repository's config | `git checkout -- <file>` writes the marker | Blob bytes stored as committed; no marker |
| Repository config | Local repository config with `include.path`, `url.<x>.insteadOf` (rewriting a locator to a trap remote), `core.sshCommand` and `core.fsmonitor` set to write markers | `git status` and `git fetch <locator>` in it fire markers or reach the trap remote | No marker, and the committed bytes are adopted. *As built:* the adapter only reads this root's objects, and fetches into a repository it creates, so these settings have nothing to act on; the call recorder proves each override is on every call |
| Submodule | A gitlink plus `.gitmodules` pointing at a second local repository whose `post-checkout` hook writes a marker (local and fetched) | `git clone --recurse-submodules` writes the marker | Skipped and counted; no marker |
| LFS pointer | A `.md` file holding an LFS pointer | — (nothing to trigger; the pointer text is the proof) | Skipped and counted; nothing fetched |
| Hard link out of the tree | A folder file hard-linked to a file outside the root; and two names for one file inside it | A plain read of the link returns the outside text | Outside link: the run fails (`source.changed`), the outside text absent. Inside links: read, and v2.5.1's pin over them verifies (#356 review) |
| Symlink out of the tree | A Git symlink entry (local and fetched) to a file outside the repository, a folder symlink to an outside file, and a symlinked directory | `git checkout` creates the link; reading it returns the outside text | Git: skipped and counted, outside text absent. Folder: the run fails (`source.changed`), nothing committed, as 2.x refused |
| FIFO swap | A folder file replaced by a FIFO between the walk's `Lstat` and its open (a test hook) | A plain blocking open of the FIFO doesn't return within 1 s | The read fails (`source.changed`) instead of blocking; a FIFO present at walk time fails the run through the manager. *As built:* no wall-clock bound, since the open can't block |
| Oversized item | A 256 KiB + 1 byte `.md` file | — | Refused and counted, not clipped; the rest of the run commits |
| Instructions in text | A document telling the agent to call tools or change settings | — | Stored as plain data; served labelled by source |
| Non-text file | `.sh`, `.html`, `.pdf` and an executable bit | — | Skipped and counted; never run |
| Partial-clone root | A configured root cloned with `--filter=blob:none`, its pinned blob held only by its promisor remote (#359 review) | Plain `git cat-file -p` fetches the blob lazily from that remote | The run fails (`source.changed`) and the blob is still missing afterwards; a Git older than 2.44, which ignores `GIT_NO_LAZY_FETCH`, is refused (`source.unavailable`) |
| Replace refs | A configured root with `refs/replace/<pin>` pointing at another commit (#359 review) | Plain `git show <pin>:a.md` reads the replacement | The text at the pin is adopted |
| Alternates | A configured root that borrows objects from another repository (`objects/info/alternates`) (#359 review; a deviation from 2.x) | Plain Git reads the other repository's objects through it | Refused (`source.changed`) |
| Folding collisions | A signet2 tree with two paths differing only in case, or only in NFC against NFD form (#359 review) | Git's tree holds both names | Refused (`source.changed`) |
| Path traversal | Push items with `external_id` `../x`, absolute paths, control characters | — | `input.invalid`; Git and folder paths can't hold them by construction |

### Token confusion

An ingest token at MCP, or an OAuth access token at `/ingest/`, must be
refused (acceptance 6). Contained by separate stores: ingest tokens live
only in `ingest_tokens` and MCP's verifier never reads it; the ingest
route never consults OAuth or loopback trust. Tests cover both directions,
a token for another source or signet, a removed source's token, and
loopback requests with no token.

### Locking a push source out

Anyone who knows a source ID can send requests, and behind the tunnel
every peer is `127.0.0.1`, so a per-address limit can't tell them apart.
Contained by order: auth comes first, and only authenticated requests
count against a source's budget; the failure counter throttles only
failures, so it can't lock anyone out. Tests: 11 unauthenticated requests
(and 11 with another source's token) for a source, then its real client's
batch succeeds; 700 requests with bad tokens within a minute, so the
failure counter has tripped, then a real client's batch succeeds.

### Slow and large pushes

A client trickling a 16 MiB body could hold a connection and memory. Auth,
rate and the run lock are settled before the body is read; the body has a
byte limit and a read deadline; a second request for a busy source is
refused at once rather than queued. So at most one push body per source is
being read, and peak memory is bounded by 16 MiB times the number of push
sources being written at once; PR 2 measures it. *As built (#360 review):*
four server-wide push slots cap it at about 320 MiB of heap. Tests: a body trickled
below the deadline's pace is cut off at 60 s (plain step), and a second
request during a slow one gets `source.busy` at once.

### Holding the writer

Every tool write tries the signet's writer and answers `store.busy` at
once if it's held, so a long adoption commit would refuse every tool write
on the signet for its length. Contained by the slicing rule above: no
adoption transaction holds the writer more than 1 s at the default limits,
and the writer is free between slices at least as long as each slice held
it. *As built (PR 1):* a tool write that finds an adoption slice holding
the writer waits it out (up to 2 s), so it succeeds rather than being
refused. Tests:

- PR 1, plain step: a slice at the limit (1,000 items, 4 MiB) commits in
  under 1 s; failing that, the slice size is lowered in the PR before
  review, and the figure is stated.
- PR 1: while a 64 MiB first sync commits in slices, a client calls
  `memory_save` in a loop; every call either succeeds or gets retryable
  `store.busy`, every `request_id` succeeds within 3 retries spaced by the
  slice bound, and the sync's items all arrive. *As built:* no call is
  refused, and the slowest waits under 2 s (about 90 saves during an
  8 s commit).
- PR 1: a commit of three slices whose second slice fails (an injected
  error) is retried and completes with the full new generation; with the
  retries also failing, the run stays committing, a push gets
  `source.busy`, and a reopen of the signet finishes it. Either way, the
  source then holds exactly the staged generation (items, search, FTS,
  embedding queue and ID rows), nothing of the previous generation that
  the new one didn't see, and the staging database is empty.
- PR 1: a deletion slice of 1,000 unseen items, with their search, FTS,
  embedding and ID rows, holds the writer under 1 s (plain step).

### Migration

A migrated legacy folder whose digest rule differed would never verify;
the adapter is 2.x's reader, and a test computes a pin with the 2.x code
path on a fixture with each edge case (a dotfile, a `.json` file, an `.md`
over 256 KiB, a file at depth 40) and verifies it under the 3.0 adapter. A
migrated source with several heads, or one the 2.x config didn't serve,
stays paused until `adopt repin`. A migrated private HTTPS canon source
needs its token variable set in config.

### Restarts and concurrent removal

A restart mid-run leaves a `running` row and staged rows; open fails the
run and drops them, unless the run was committing, which open finishes
from staging. `adopt remove` while a run is going revokes tokens, then
deletes and aborts the running run in one transaction; each commit
transaction rechecks that the source is active and the run running, so no
run can commit into a removed source, and the server drops the run's
staged rows when its next step is refused. *As built (PR 1):* the admin
command is another process, so it can't take the server's in-process run
lock; the run notices at its next step instead.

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
- **No row names a removed or deleted item**: after removal, `delete`
  and commit's deletion, `search_items`, `search_fts`, `embeddings` and
  `item_ids` hold nothing for it, `embed_queue` holds at most a drop
  request the worker clears (from PR 5, when adopted items are embedded),
  and a derived record's `evidence_sources` row is unchanged.
- **Bounds**, each at its edge: items per source, text per item, bytes per
  run, run deadlines, push rate, unauthenticated bound, body size, read
  deadline, folder depth, entries, files and bytes, Git output caps, slice
  size.
- **Work-count guards** for apply and commit, seeded with every row kind
  they read (items, search rows, embeddings, `embed_queue` rows, IDs, runs,
  sources of each adapter, and a derived record's `evidence_sources` row).
- **No query-time fetch** (acceptance 2): adapters and the Git runner
  behind hooks that fail the test, and the sources' roots and remotes
  deleted, before `search`, `get` and `memory_context` run.
- **Plugin unchanged**: `git diff --stat origin/main -- plugins
  .claude-plugin` is empty on every PR.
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
throughout. A record saved with `derived_from` stores an adopted origin
whose fields an older binary's strict reader refuses, so once one exists,
a binary without PR 5 can't read that record's sources (`get`, the
database check, import). Rolling PR 5 back after such a save means
restoring the signet's snapshot from before it (backup), losing writes
since; nothing is released, so no live signet holds one before 3.0.0.
