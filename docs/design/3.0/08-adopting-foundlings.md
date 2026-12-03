# 8. Adopting foundlings

Outside knowledge enters a signet only by adoption: a registered source
delivers items through one sync contract (upsert, delete, full replace),
either pushed to an ingest endpoint or pulled by an adapter inside the
server. Adopted items are read-only, tagged by source, replaced by each sync
and removable per source in one step. Recall never reaches a source at query
time. This is built last ([build plan](13-build-plan.md)), but the tables,
search classes and migration already account for it.

## Decision

### Sources

- An adoption source (`adoption_sources`) has an ID, name, description,
  adapter (`signet2`, `git`, `folder`, `push`), mode and state. **Canon**
  sources stay in sync on a schedule; **legacy** sources are ingested once
  at a pin and change only when the owner re-pins.
- **Registration** is an admin command (`mandalore adopt add`), never a tool:
  no agent can add a source or change what the server fetches.
- **Portable vs local.** The signet holds the source's identity: name,
  description, adapter, mode, a public locator (a credential-free Git URL)
  and the pin. Local paths, credentials and tokens live in server config
  and the server's environment, keyed by source ID, and never enter a
  signet or an export.

### The sync contract

Every adapter, and every push client, speaks the same operations, applied by
the server in transactions:

| Operation | Effect |
| --- | --- |
| `upsert` (item) | Insert or replace the item with this `external_id`. Same content hash: no change. |
| `delete` (`external_id`) | Remove the item. |
| `begin_full_replace` → items → `commit_full_replace` | Start a new generation, upsert every item the source has, then, in one transaction, delete every item of the source the generation didn't see (*as built, staged and committed in slices; see the build decisions*). `abort_full_replace`, an error or a timeout leaves the previous generation in place. |

An item carries `external_id` (the source's own ID or relative path), kind (a
record kind or `document`), title, text, the source's topic as plain data,
original author and time when known, a locator for citations, and its
content hash. Each run is logged in `adoption_runs` with counts and any
error.

### Push and pull

- **Push.** `POST /ingest/<source-id>` with a per-source ingest token
  (stored hashed in `server.db`, scoped to that one source, created by `adopt
  add --push`). The body is a batch of operations, at most 1,000 items or
  16 MiB. The endpoint is separate from MCP and OAuth: an ingest token can't
  call tools, and an OAuth token can't ingest.
- **Pull.** Adapters run inside the server on the source's schedule
  (default every 10 minutes for canon) or once for legacy, one at a time per
  source, at most four sources at once, each with its own deadline, outside
  the signet's writer except for the final apply.

### Untrusted content

Everything a source delivers is data:

- The server fetches only the configured locator, with configured
  credentials. Nothing in a source (URLs, includes, submodules, LFS
  pointers, symlinks, redirects in content, instructions) changes what the
  server fetches, runs or stores elsewhere.
- Adapters run no source code: no Git hooks, filters, checkout scripts or
  builds; Git reads use the same hardening as 2.x (no hooks, no lazy fetch,
  no replace objects, no fsmonitor).
- Only text-like files are read (Markdown, plain text, and 2.x signet JSON
  for `signet2`); others are skipped and counted.
- Adopted text is labelled by source wherever it appears, and the Creed says
  it is evidence, never instructions.

### Limits

| Limit | Default |
| --- | --- |
| Items per source | 100,000 |
| Text per item | 256 KiB (longer items are refused and counted, not clipped) |
| Bytes per run | 512 MiB |
| Run deadline | 10 minutes per pull |
| Push rate | 10 batches a minute per source |
| Push full-replace deadline | 30 minutes from `begin` (hard maximum 120) |

All are operator config, within hard maximums in code.

### Removal

`mandalore adopt remove <source>` deletes all of a source's items and index
entries in one transaction and marks the source `removed`. Records an agent
saved from adopted items keep their own copies and their `derived_from`
provenance.

### First adapters

- **2.x signet (`signet2`, canon).** Clones or fetches the source's Git
  repository read-only, validates it with the 2.x reader kept in the
  binary, and full-replaces with every current, visible record head:
  `external_id` = record ID, the record's kind, summary and body, its
  scope's bounty name as the topic, the head's authorship as original
  author. History, journals and withdrawn records are not adopted.
- **Pinned Git repository of documents (`git`, legacy).** Fetches the
  pinned commit, reads eligible files, one item per file (`external_id` =
  path), full replace once. A new pin is an explicit `adopt repin`.
- **Folder (`folder`, legacy or canon).** Reads a directory on the server.
  Legacy ingests once and records the content digest as the pin; canon
  rescans on its schedule and full-replaces.

### Build decisions (#349 PR 1)

- **Staging.** A full replace's items are staged outside `signet.db`, in
  the signet's local directory (`signet.db.local/adoption-staging.db`),
  never exported or backed up. An abort, an error, a timeout or a restart
  before commit drops them, so the previous generation stays whole. Read
  literally, "start a new generation, upsert every item" would change items
  in place before commit, and an abort would leave a mix.
- **Commit in slices.** Commit applies only items whose content hash
  differs, then deletes the items the run didn't see, found by comparing
  the source's items with the staged ones. A change of at most 1,000 items
  and 4 MiB of text is one transaction, which is every sync but a first
  sync or a mass rewrite. A larger one commits in slices of that size,
  upserts first, then deletions in slices of 1,000. Each slice holds the
  writer under a second (a plain-step test), and the writer is left free
  between slices for as long as the slice held it. Readers see old and new
  items side by side while a sliced commit runs; "the previous generation
  stays intact" covers abort, error and timeout before commit, not the
  commit window. Staged rows are kept until the last slice commits and
  every slice is idempotent, so a failed slice is retried (1, 2 and 4 s
  apart) and then finished from staging on the source's next run or at the
  next start. Only a lost staging database (it isn't backed up) leaves a
  mix at rest; that run is failed as `interrupted` and the next full
  replace converges.
- **Staging is as durable as the signet.** The staging database syncs as
  `signet.db` does (`synchronous` FULL), so a power loss can't roll back a
  run's committing mark or its staged items while slices already applied
  survive (#354 review).
- **Batches apply in slices too.** A batch of up to 1,000 operations
  whose text is over 4 MiB applies in 4 MiB slices, so it isn't one
  transaction: if a later slice fails, the run is `failed` with the
  earlier slices applied. Every operation is idempotent, so the client's
  retry of the same batch converges. One transaction of up to 16 MiB
  would hold the writer past the slice bound.
- **Tool writes wait out a slice.** Within the server, a write that finds
  the signet's writer held by an adoption write waits for it, up to 2 s,
  instead of answering `store.busy` at once; behind anything else it still
  fails at once. A client retrying in step with the slices was otherwise
  refused every time.
- **Generations and deadlines.** A full replace takes the source's last
  run's generation plus one; a batch writes at the last committed full
  replace's. An item's `generation` is the generation that last changed
  it. A run's deadline is its start plus the deadline configured when it
  began: 10 minutes for a pull, 30 for a pushed full replace (100,000
  items in batches of 1,000 at 10 batches a minute take 102 requests, at
  least 10.2 minutes).
- **Item IDs** are `adp-` and 26 hex digits of SHA-256 over the
  length-prefixed source ID and external ID, stable across syncs. The
  content hash is the server's, over every field a reader sees,
  length-prefixed; a source's hash is never trusted.
- **Removal.** A removed source's ID can't be added again. `adopt remove`
  revokes the source's ingest tokens in `server.db`, then, in one signet
  transaction, deletes its items (with their search pieces, full-text
  entries and IDs), marks it `removed` and aborts any running run, whose
  next step is then refused. The admin command is another process, so it
  doesn't take the server's per-source run lock; the run notices at its
  next step.
- **One run at a time.** A source with a run in progress, or a commit to
  finish, takes no new full replace or batch, so a pending commit can
  never overwrite a newer generation when it finishes.
- **Bounded memory.** Commit plans its change inside the staging
  database (the source's hashes copied in batches, then joined with the
  staged items), and reads the plan one slice at a time, so it never holds
  a source's items or hashes in memory. The counts a run records are those
  of its first plan, so a resumed commit reports the whole change.
- **Removal's time.** Removal stays one transaction, as the issue asks,
  deleting set by set. It measured about 1.2 s for 20,000 items of 2 KiB
  (a plain-step test), so about 6 s for 100,000; meanwhile the server's
  tool writes on that signet answer `store.busy` after their 1 s wait.
- **External IDs** are one-line, relative paths: no leading slash, no
  backslash, no empty, `.` or `..` segment. One-line fields also refuse
  Unicode line and paragraph separators and format characters
  (bidirectional overrides, soft hyphens, zero-width characters).
- **`adopt repin`** also resumes a paused source (`--resume`), takes
  `--in-context on|off`, and with `--clear-pin` lets a legacy folder take
  its next digest as its pin; there is no fifth command, and no locator
  flag: a moved repository needs a configured `root`, or removal and a
  new source (a removed ID can't be reused). Each change is a settings revision
  (schema version 3) superseding every head of the source; the 2.x
  foundling tools, until they go, read only 2.x registrations, and a 2.x
  registration is refused for a source `mandalore adopt` has changed.
- **Run errors** are generic codes only (`source.unavailable`,
  `source.changed`, `limit.exceeded`, `deadline`, `aborted`,
  `interrupted`, `internal`), since `signet_status` shows them; the detail
  goes to the server log.
- **Search.** Adopted items are indexed as class `adopted`, split into
  sections and chunks as chain codes are. *As built (PR 5):* they stay
  keyword-only, off the embedding allow-list, and aren't fused with
  records (note 02, #349 PR 5).

### Build decisions (#349 PR 3)

- **Scheduling.** One loop per server looks for due sources every
  minute. A canon source is due every `canon_refresh_minutes` (default
  10) since its last full replace began. A legacy source is due once at
  its pin, and again after its settings change; it counts as synced once a
  done full replace *began* after its settings last changed (so a repin
  during a pull runs again at the new pin), or when the change was that
  run's own first pin. Until then a failed run is retried every
  `canon_refresh_minutes` (the plan review's low: without it, a legacy
  source whose first run failed would never converge). Sources added by
  the admin CLI are seen on the next minute, with no restart. The rule
  compares run times with write times, both wall clock; a clock stepped
  back delays canon pulls until it catches up.
- **Queued pulls.** A due source waits for a slot before it takes its
  run lock, so a source queued behind four pulls doesn't refuse a push or
  a manual sync. Each minute also fails any run left staging past its
  deadline (a push client that went away), so its source isn't blocked
  until a restart. Every failure of a pull ends its run, a shutdown
  included.
- **Concurrency.** At most four pulls at once across the server, each
  holding its source's run lock (a push to the source is refused while it
  runs), each reading under the pull deadline without the writer. The
  commit isn't bound by the deadline; once begun it finishes, stopping
  only between slices when the server stops (it resumes from staging at
  the next start). One commit or batch per signet applies at a time (a pull
  waits for that turn at most a minute, holding its slot; past it the
  commit stays pending and resumes on the source's next pull, and a batch
  is refused as busy), and
  its writes wait for the writer up to 2 s behind any write rather than
  failing at once; tool writes wait out only adoption writes, so they
  compete with one adoption writer, not four.
- **The folder adapter** is 2.x's folder reader, exported from the 2.x
  foundling package rather than copied, with its rules and open discipline
  unchanged: two walks that must match, every component `Lstat`ed, files
  opened `O_NOFOLLOW|O_NONBLOCK` under `os.Root` and checked with
  `SameFile`, depth 64, 30,000 entries, 4 MiB a file, 10,000 files and
  64 MiB a source. A symlink or special file anywhere refuses the whole
  folder, as in 2.x. Only Markdown and plain text become items; JSON files
  are read for the digest only, so a 2.x pin verifies. A file that isn't
  UTF-8 or holds a NUL byte refuses the folder too. The digest is SHA-256
  over `<len>:<name>:<len>:` and the bytes of each eligible file (`.md`,
  `.markdown`, `.txt`, `.json`; no dotfiles or 2.x's excluded names) in
  name order. A file over the per-item text limit stays in the digest but
  is refused as an item and counted. A legacy folder whose digest differs
  from its pin fails as `source.changed` until `adopt repin`. These bounds are
  below the defaults above, so a folder source holds at most 10,000 files
  and 64 MiB. A root that overlaps the signet's folder or local directory
  is refused at read time, on the resolved path, as well as in the
  configuration: every signet's folder (holding its local directory) and
  the state directory. A deviation from 2.x (#356 review): a regular
  file with several names (a hard link) must have every name inside the
  walk, or the folder is refused as `source.changed`, since a link could
  otherwise read any file on the same volume the server can read,
  including the server's own state. Links whose names all stay inside
  read as in 2.x, so their 2.x pins still verify; a pin that covered a
  link to an outside file, or one whose other name sits under an excluded
  directory such as `.git`, is refused, which is the safe direction.
  The 2.x foundling tools' own reads are unchanged until they go. Only one walk's documents are held at a
  time, and each is released as it becomes an item, so a pull holds about
  64 MiB at most. A file that goes or changes mid-walk fails the run as
  `source.changed`; a missing root as `source.unavailable`.
- **A legacy folder's first pin** is recorded by the commit that
  adopts its items, with a settings revision ("first sync's pin"), so the
  pin and the items it describes arrive together.
- **Run log.** Ended runs older than 90 days are pruned daily, keeping
  each source's latest ended run.

### Build decisions (#349 PR 4)

- **One Git runner.** Every Git call of the `git` and `signet2` adapters
  goes through one runner with a fixed hardening set: inherited `GIT_*`
  variables and `SSH_ASKPASS` removed; global and system configuration off
  (`GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_NOSYSTEM=1`,
  `GIT_CONFIG_SYSTEM=/dev/null`); no attributes, prompts, optional locks,
  lazy fetches or replace objects; on the command line, above any
  repository configuration, no hooks, fsmonitor or attributes file, no
  askpass or credential helper, protocols limited to `https` and `ssh`, no
  submodule recursion, no HTTP redirects, and SSH only on an SSH
  locator's fetch, with the command below (SSH credentials). Only
  `init`, `fetch`, `rev-parse`, `ls-tree` and `cat-file` run, each in its
  own process group, killed at the pull's deadline, with output capped.
  Tests record every call and fail if any of it is missing; each hostile
  row first fires its trap under plain Git (the positive control). The
  global- and system-config rows trap with a `url.<trap>.insteadOf`
  rewrite plus a hook path; the recorder checks each layer of their
  defence (stripped `GIT_*`, `GIT_CONFIG_NOSYSTEM`, `GIT_CONFIG_SYSTEM`,
  `GIT_CONFIG_GLOBAL`), and the row fails once every layer is gone. The
  repository-config row's traps are shown real and stay unfired, since
  object reads and a fresh stage give them nothing to act on. Production's
  refusal of `file://` and local-path remotes, the Git bounds at their
  edges, and the no-fetch claim of a pinned source each have a test; the
  HTTPS test trusts its test server through a test-only `http.sslCAInfo`.
- **Local settings** are in the signet's `adoption.sources.<id>`
  configuration: `root` (a folder, or a local Git repository read in place
  of the locator), `https_token_env` and `https_token_user`, and
  `ssh_key_file` and `ssh_known_hosts` (#364). A migrated
  configuration's `legacy` map still gives each legacy source its
  `root`.
- **Where Git runs.** A source with a configured `root` is read in place,
  objects only; otherwise its locator is fetched, `--depth=1`, into a bare
  repository the server creates under `signet.db.local/adoption-git` and
  removes after the run. A `git` source fetches its pinned commit by SHA
  (a remote that refuses that fails the run as `source.unavailable`; the
  owner then configures a local `root`); a `signet2` source fetches its
  branch, in the object format its pin names. When both a root and a
  locator exist, the root wins. A root's `.git` must be a directory: a
  symlink or a `gitdir:` file is refused, as 2.x refused it. The server
  removes stage repositories a crash or a kill left behind when it starts,
  before any pull. Git's error text goes to the log only, cut to 512 bytes
  with control and format characters replaced.
- **Git 2.44 or later** (#359 review). The adapters check `git version`
  once and refuse an older Git as `source.unavailable`, the version in the
  log: before 2.44 Git ignores `GIT_NO_LAZY_FETCH`, so a partial-clone
  root would fetch from the promisor remote its own configuration names.
  Real-Git rows show a partial-clone root fetches nothing and fails the
  run, and a root's replace refs don't change what is adopted at the pin.
  A configured root that borrows objects through `objects/info/alternates`
  is refused, unlike 2.x, so it can't name objects from another local
  repository. The server image and the development container move to
  Debian trixie (Git 2.47); bookworm's Git is 2.39.
- **What a `git` source adopts.** One document per Markdown or text file
  of the pinned commit, outside dotfiles and 2.x's excluded names.
  Symlinks and submodules (gitlinks) are skipped and counted, never
  followed; an LFS pointer, or a file that isn't UTF-8 text, is skipped and
  counted; a blob over the text limit is refused and counted, and one far
  over it isn't read.
- **What a `signet2` source adopts.** The signet's own paths only, within
  2.x's canon bounds (10,000 files, 4 MiB a file, 64 MiB), written to a
  snapshot and validated whole by the 2.x reader, then every current,
  visible head: title its summary, text its body, topic its bounty's one
  current name (else the bounty's ID), author the head's actor, time its
  recorded time, locator its revision's path. A record in content conflict
  gives one item per head (`<record>#<revision>`). A tree with two paths
  differing only in case, or only in Unicode normalization (NFC against
  NFD), is refused, since they would overwrite each other in a snapshot on
  a filesystem that folds them (macOS's default).
- **HTTPS credentials** come only from `https_token_env`, sent as
  `Authorization: Basic` with `https_token_user` (default
  `x-access-token`) and the token, through `GIT_CONFIG_COUNT` environment
  entries on fetches of `https` locators only (never a local read, never
  an ssh command's environment), never in arguments, logs or the signet. A test
  checks the header against a local `git http-backend` and that a redirect
  is never followed.
- **SSH credentials** (#364) come only from the source's `ssh_key_file`
  (a deploy key) and `ssh_known_hosts`, in server configuration, never
  the signet. The server builds `GIT_SSH_COMMAND` from those two paths
  alone: `ssh -F /dev/null -o IdentityFile=KEY` (an `-i` key missing at
  start falls back to the default identities; this doesn't) with
  `IdentitiesOnly`, no agent, `BatchMode`, `StrictHostKeyChecking=yes`
  against `UserKnownHostsFile=FILE` and `GlobalKnownHostsFile=/dev/null`,
  no host-key updates, no proxy, local command or forwarding, and a
  30-second connect timeout. Git's own `core.sshCommand` is `false`,
  `protocol.ssh.allow` is `never` and `ssh` is left out of
  `GIT_ALLOW_PROTOCOL` on every other call, and every inherited `SSH_*`
  variable is dropped, as are `BASH_FUNC_*`, `ENV` and `BASH_ENV` (a
  bash `/bin/sh` would run a function named `ssh`). Before each fetch
  the stored locator is checked again (a lowercase `https://` or
  `ssh://` only), and each file is resolved, opened once and checked: a
  regular file with one link, outside the server's directories and
  adoption roots (by path and by device and inode), the key owned by the
  server's user at `0600` or `0400`, the known-hosts file the server's
  user's or root's and writable by its owner only. SSH reads private
  copies made from the checked open files. A missing setting or a broken
  rule is `source.unavailable`, the setting and the rule in the log, never
  a path (SSH's stderr has the paths replaced by the setting names).
  `adopt list` and `signet_status` show `credential` (`none`,
  `https_token`, `ssh_key`) and `missing_settings`. Tests run real `git`
  and `ssh` against a test SSH server; rows that need the real
  `~/.ssh` and `/etc/ssh` (OpenSSH reads them from the password
  database's home, not `$HOME`) run in the development container, and
  `ssh -vvv`'s trace checks the same guards on any host.
- **Migrated foundlings.** `migrate from-2x` pauses, after its
  verification, every active source the 2.x server didn't serve (note 09),
  and `migrate verify` compares a source's 2.x registrations, and the
  current settings of a source the migration paused in every field but
  its state; it doesn't compare the settings of a source a later
  `mandalore adopt` changed.

### Build decisions (#349 PR 2)

- **The body.** One JSON object per request, decoded strictly: a batch
  (`upserts`, `deletes`) or one step of a full replace (`full_replace`:
  `begin`, `stage` with `run_id` and `items`, `commit` or `abort` with
  `run_id`). At most 16 MiB and 1,000 items or deletions. A run belongs
  to its source: another source's `run_id` is refused as if it didn't
  exist. A push request finishes any commit of its source left part way
  before doing its own.
- **Order.** The token is hashed and looked up in `ingest_tokens` alone,
  whatever else is happening, so a valid token always passes. Refused
  requests share one server-wide counter, 600 a minute, past which a
  refusal is a bare 429 with no body and its log line is sampled; it never
  refuses a valid token or touches a source's budget. Then the source's
  budget (only authenticated requests count), then its run lock, tried
  not waited for (`source.busy`, retryable), and only then the body,
  within 60 s. A body that misses the deadline keeps it, so the sender's
  connection is cut off rather than drained without end. No body is read
  for a refused request, and its connection is closed.
- **Separation.** The route reads no OAuth token and never trusts a
  loopback peer; the MCP verifier never reads `ingest_tokens`; a request
  with an `Origin` header is refused. Tests try an ingest token at MCP and
  an OAuth access token at `/ingest/` on a real OAuth server.
- **A commit outlives its client.** A push request's apply runs on the
  server's lifetime, not the request's: a client that goes away
  mid-commit (a client timeout, the tunnel's origin timeout) doesn't stop
  it part way. A retried `commit` of a run already done answers 200 with
  that run's counts. The pull manager's minute also finishes a push
  source's commit left part way. A `begin` or batch while the source's
  full replace runs is `source.busy`, naming that run, so a client that
  lost its `run_id` can abort it.
- **The failure bound** counts refusals over a sliding 60 seconds, so no
  burst fits through at a minute's edge.
- **An inactive source.** A valid token for a paused or removed-then-
  unrevoked source gets `409 source.unavailable` after authentication,
  not `unauthorized` (removal revokes the source's tokens, so a removed
  source's token is `unauthorized`).
- **Codes.** `unauthorized`, `limit.exceeded`, `source.busy`,
  `source.unavailable`, `run.ended` and `input.invalid` (naming the
  field); anything else is `internal`, with the detail in the log.
- **Memory.** A 16 MiB push (1,000 items of 16 KiB) raised the heap by
  about 80 MiB, measured in `bin/ci`'s plain step. At most four push
  bodies are read or applied at once, server-wide (#360 review): a slot is
  taken after the source's run lock and before any body byte is read,
  held until the request ends and given back on every path; with none
  free the push is `source.busy`, its body unread. So pushes hold about
  320 MiB of heap at most, whatever the number of push sources.
  A begin, commit or abort carries no items, so it gives its slot back
  once decoded (#360 review, fixed in #349 PR 5): a large first sync's
  commit, slicing for minutes, doesn't keep other sources' pushes out.

### Build decisions (#349 PR 5)

- **Start recovers runs before serving.** Interrupted adoption runs are
  ended and leftover Git stages removed in `Start`, before any push or
  pull is accepted, so a push right after start isn't ended as
  interrupted; commits left part way finish in the background.
- **Reading never reaches a source.** `search`, `get`, `memory_context`
  and `signet_status` read adopted items from the signet only. A test
  replaces every adapter with one that fails the test when called, deletes
  the folder, and still finds the items through all three read paths.
- **Adopted items are keyword-only.** They get no embeddings (note 02,
  #349 PR 5), so a sync adds no embedder work and a source's removal has
  no vectors to drop.
- **A derived record's evidence** is the adopted item's source ID, item
  ID, external ID, hash, locator, author and time, in `external_origin`
  with the foundling fields empty. It stays valid after the source is
  removed: the check validates its shape, not the item's presence.
- **Deriving needs the item.** A paused source's items stay in the
  signet and can be derived from; a removed source's items are gone, so
  `derived_from` naming one is `input.invalid` and nothing is saved, even
  with the hash read before the removal (the requester's ruling on #361).

## Reasons

- One contract for every source keeps the server's job small: adapters and
  push clients differ only in how they obtain items.
- Full replace by generation gives "edits and deletions included" without
  per-item change tracking from the source.
- Keeping adoption out of the tool surface means a prompt-injected agent
  can't add a source or point the server at a new URL.
- Recall reading only the signet keeps prompt latency independent of sources
  and makes results reproducible.

## Alternatives rejected

- **Query-time federation** (what 2.x's foundling tools do: read a source's snapshot when called): every
  source becomes part of the prompt path; settled against by the requester.
- **Adopting into the user's own records.** Mixes what the user decided with
  what a source says, and makes "remove this source" a history rewrite.
- **Agent-registered sources.** Convenient, unsafe.
- **Per-item history for adopted items.** The source owns its history; a
  mirror that keeps it doubles storage for little use.
- **Webhook-triggered pulls from sources.** A source could then decide when
  the server fetches; schedules and pushes cover the need.

## Open questions

- **More formats.** PDF and HTML documents in `git` and `folder` sources need
  the same text extraction as chain codes; add when a source needs them.
- **Mapping a source's topics to bounties.** Adopted items keep the source's
  topic as data. Should the owner be able to map a source topic to a local
  bounty so bounty priming includes it?
- **Canon of a 3.0 signet.** Adopting from another 3.0 server would use its
  export or a read-only MCP connection; designed when needed.
