# 1. Data model

> **The canvas was removed in 4.0.** What this page says about pucks, boards
> and the holotable describes 3.x; Mandalore 4.0.0 removed them
> ([#441](https://github.com/acoz-labs/mandalore/issues/441),
> [4.0.0](../../releases/4.0.0.md)).

Each signet becomes one SQLite database, `signet.db`, holding every kind of
item in typed tables, with history kept as append-only rows and one
provenance row behind every write. Server state (OAuth, installations,
passkeys) lives in a second database, `server.db` ([server
state](04-server-state.md)). The last section maps every 2.x signet object
to its table, which is what [the migration](09-migration.md) implements.

## Decision

### Conventions

- **One file per signet.** `signet.db` is the single source of truth for one
  signet. A server serving several signets has one file each, so the 2.x
  isolation (own URL, own token audience, nothing shared) stays physical.
- **Settings.** WAL journal mode, `synchronous=FULL` (a confirmed save
  survives power loss), `foreign_keys=ON`, `STRICT` tables. One writer
  connection inside the server takes `BEGIN IMMEDIATE` for every write;
  readers use a pool. The admin CLI opens the same file and waits on
  `busy_timeout`, so it never needs a separate lock.
- **IDs** are text matching 2.x's pattern `^[a-z][a-z0-9-]{2,127}$`, so every
  2.x ID survives unchanged. New IDs are `<prefix>-<ULID in lowercase>`, for
  example `rev-01jx…`. The prefix names the type (`rec`, `rev`, `att`,
  `puck`, `blk`, `chc`, `cit`, `job`, `prp`, `wr`; issue 1 added `signet`
  and `mig`, and keeps 2.x ID shapes for new 2.x-tool writes until issue 2:
  see build decisions). Migrated 2.x IDs don't
  reliably say their type, so a derived table, `item_ids (id, type, PRIMARY
  KEY (id, type))`, lets one `get` tool fetch any item by ID
  ([MCP surface](05-mcp-surface.md)).
- **Times** are `INTEGER` Unix nanoseconds, UTC, which holds 2.x's
  RFC 3339 nanosecond timestamps exactly; ties in time order break by ID.
  2.x's original timestamp strings (with their offsets) survive byte for
  byte in the migration archive, `import_files`.
- **Four kinds of table.** *History* tables accept `INSERT` only; a trigger
  on each raises on `UPDATE` or `DELETE`. *State* tables hold a lifecycle
  that only moves forward (a job, a proposal, a source's settings); their
  rows are updated in place and each change names its write. *Mirror* tables
  (adopted items, board elements' current state, a puck's change counter)
  are changed in place by design, and each says why. *Derived* tables are
  rebuilt from the others and may be dropped at any time.
- **Provenance.** Every write transaction inserts one row in `writes`.
  Writes with no client behind them (`via` = `page`, `cli`, `system` or
  `adoption`) use the server's own device, `signet_meta.server_device_id`,
  enrolled at signet creation (2.x's configured server device when
  migrated); page writes record the owner as actor, and the others record
  `Mandalore`. Every
  stored row points at the write that created it. A row's provenance is that
  write: device (the installation that wrote it), actor, harness, model, the
  agent session it says it came from, the path it came in by, and the
  adoption source or upkeep job behind it, when there is one.

### Tables

The SQL is the design, not final DDL: types, keys and constraints are
binding; column order, index names and `CHECK` wording are not. Byte sizes
in comments (for example "1–256 bytes") are the tools' input limits on new
writes, not table constraints: 2.x's reader accepts longer text from older
writers, and migrated rows keep it.

#### Signet, devices and provenance

```sql
CREATE TABLE signet_meta (            -- history: one row per key, set once
  key   TEXT PRIMARY KEY,             -- 'signet_id', 'name', 'created_at', 'server_device_id', 'origin' (#283)
  value TEXT NOT NULL
) STRICT;
-- The schema version is PRAGMA user_version; see "Schema changes" below.

CREATE TABLE devices (                -- history
  device_id   TEXT PRIMARY KEY,       -- 2.x provenance/devices/<id>
  label       TEXT NOT NULL,          -- owner-controlled, never a hostname
  enrolled_at INTEGER                 -- NULL for migrated devices: 2.x device files hold no time
) STRICT;

CREATE TABLE writes (                 -- history: one row per write transaction
  write_id      TEXT PRIMARY KEY,     -- 'wr-…'
  at            INTEGER NOT NULL,
  device_id     TEXT NOT NULL REFERENCES devices,
  actor         TEXT,                 -- the owner's configured name; NULL only for migrated
                                      -- 2.x source evidence, which recorded none
  harness       TEXT,                 -- 2.x harness string, ≤128 bytes
  model         TEXT,
  agent_session TEXT,                 -- opaque, client-supplied, ≤128 bytes
  transport_session TEXT,             -- 2.x authorship.session_id (new writes too until issue 2; build decisions)
  via           TEXT NOT NULL CHECK (via IN
                  ('mcp','page','cli','adoption','migration','system')),
  source_id     TEXT REFERENCES adoption_sources,  -- set when via = 'adoption'
  job_id        TEXT REFERENCES droid_jobs,        -- set for upkeep work
  migration_id  TEXT REFERENCES migrations         -- set when via = 'migration'
) STRICT;
```

`agent_session` is what the client reports as its session (the gap 2.x
tracked in #258). `transport_session` holds 2.x's `authorship.session_id`,
the MCP transport session a 2.x write came over, for migrated rows only;
3.0 records no transport session, so new writes leave it NULL. (Until issue
2 replaces the 2.x tools, they keep recording it on new writes; see build
decisions.) Keeping the
two apart means neither column changes meaning. No prompt or transcript is stored anywhere ([product
rules](README.md#settled-before-this-note)).

#### Scopes and bounties

```sql
CREATE TABLE scopes (                 -- history
  scope         TEXT PRIMARY KEY,     -- '<kind>:<id>', e.g. 'project:garden'
  kind          TEXT NOT NULL CHECK (kind IN ('signet','project','account','task')),
  id            TEXT NOT NULL,        -- 2.x scope ID; the signet scope uses the signet ID
  created_write TEXT NOT NULL REFERENCES writes,
  UNIQUE (kind, id)
) STRICT;

CREATE TABLE bounty_labels (          -- history: 2.x scope labels
  label_id      TEXT PRIMARY KEY,     -- 2.x 'label-…'
  scope         TEXT NOT NULL REFERENCES scopes,
  name          TEXT NOT NULL,        -- 1–256 bytes, one line
  description   TEXT NOT NULL,        -- 1–1024 bytes
  change_reason TEXT NOT NULL,
  write_id      TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE bounty_label_parents (   -- history: 'supersedes'
  label_id  TEXT NOT NULL REFERENCES bounty_labels,
  parent_id TEXT NOT NULL REFERENCES bounty_labels,
  PRIMARY KEY (label_id, parent_id)
) STRICT;
```

A bounty is a named project, account or task scope, as in 2.2+. The
signet-wide scope can't be named. A label head is a label nothing
supersedes; two heads are a visible name conflict, settled by a label that
supersedes both.

#### Records, revisions, visibility and moves

```sql
CREATE TABLE records (                -- history
  record_id     TEXT PRIMARY KEY,
  kind          TEXT NOT NULL CHECK (kind IN ('fact','preference','decision',
                  'procedure','project-state','entity','commitment','research-claim')),
  saved_scope   TEXT NOT NULL REFERENCES scopes,   -- scope it was created in
  created_write TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE revisions (              -- history
  revision_id      TEXT PRIMARY KEY,
  record_id        TEXT NOT NULL REFERENCES records,
  summary          TEXT NOT NULL,     -- 1–256 bytes
  body             TEXT NOT NULL,     -- 1–8192 bytes
  sensitivity      TEXT NOT NULL CHECK (sensitivity IN ('public','private','sensitive','restricted')),
  volatility       TEXT NOT NULL CHECK (volatility IN ('stable','drift-prone','live-state')),
  basis            TEXT NOT NULL CHECK (basis IN ('user-direction','observation','inference','import')),
  confidence       TEXT NOT NULL CHECK (confidence IN ('low','medium','high')),
  effective_from   INTEGER NOT NULL,  -- migrated rows keep 2.x's value; 3.0 sets the write time
  last_verified_at INTEGER,
  change_reason    TEXT NOT NULL,
  extensions       TEXT,              -- JSON object, kept verbatim from 2.x
  origin_schema    INTEGER NOT NULL,  -- 1 or 2 for migrated rows, 3 for new
  write_id         TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE revision_parents (       -- history: 'supersedes', ≤32 per revision
  revision_id TEXT NOT NULL REFERENCES revisions,
  parent_id   TEXT NOT NULL REFERENCES revisions,
  PRIMARY KEY (revision_id, parent_id)
) STRICT;

CREATE TABLE evidence_sources (       -- history: 2.x memory/sources
  source_ref      TEXT PRIMARY KEY,   -- 2.x source ID
  kind            TEXT NOT NULL,
  summary         TEXT NOT NULL,
  external_origin TEXT,               -- JSON; 2.x foundling citation, or an adopted item
  write_id        TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE revision_sources (       -- history: evidence.source_refs
  revision_id TEXT NOT NULL REFERENCES revisions,
  source_ref  TEXT NOT NULL REFERENCES evidence_sources,
  PRIMARY KEY (revision_id, source_ref)
) STRICT;

CREATE TABLE visibility_events (      -- history: withdraw and restore
  event_id TEXT PRIMARY KEY,
  record_id TEXT NOT NULL REFERENCES records,
  action   TEXT NOT NULL CHECK (action IN ('withdraw','restore')),
  reason   TEXT NOT NULL,
  write_id TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE visibility_event_parents (    -- history: parent_visibility_heads
  event_id  TEXT NOT NULL REFERENCES visibility_events,
  parent_id TEXT NOT NULL REFERENCES visibility_events,
  PRIMARY KEY (event_id, parent_id)
) STRICT;

CREATE TABLE visibility_event_observed (   -- history: observed_content_heads
  event_id    TEXT NOT NULL REFERENCES visibility_events,
  revision_id TEXT NOT NULL REFERENCES revisions,
  PRIMARY KEY (event_id, revision_id)
) STRICT;

CREATE TABLE revision_visibility_refs (    -- history: a revision's visibility_refs
  revision_id TEXT NOT NULL REFERENCES revisions,
  event_id    TEXT NOT NULL REFERENCES visibility_events,
  PRIMARY KEY (revision_id, event_id)
) STRICT;

CREATE TABLE record_moves (           -- history: 2.3 moves
  move_id  TEXT PRIMARY KEY,
  record_id TEXT NOT NULL REFERENCES records,
  to_scope TEXT NOT NULL REFERENCES scopes,
  reason   TEXT NOT NULL,
  write_id TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE record_move_parents (    -- history: parent_move_heads
  move_id   TEXT NOT NULL REFERENCES record_moves,
  parent_id TEXT NOT NULL REFERENCES record_moves,
  PRIMARY KEY (move_id, parent_id)
) STRICT;

CREATE TABLE record_move_observed (   -- history: observed_content_heads
  move_id     TEXT NOT NULL REFERENCES record_moves,
  revision_id TEXT NOT NULL REFERENCES revisions,
  PRIMARY KEY (move_id, revision_id)
) STRICT;

CREATE TABLE record_state (           -- derived, updated in each write's transaction
  record_id     TEXT PRIMARY KEY REFERENCES records,
  heads         TEXT NOT NULL,        -- JSON array of current revision IDs
  current_scope TEXT REFERENCES scopes,   -- NULL while moves conflict
  visibility    TEXT NOT NULL CHECK (visibility IN ('visible','withdrawn','conflict')),
  content_conflict INTEGER NOT NULL,  -- more than one head
  move_conflict    INTEGER NOT NULL
) STRICT;
```

The rules are 2.x's, unchanged, only stored differently:

- **Supersession.** A head is a revision nothing supersedes. One head is the
  record's current content; two or more are a visible conflict, never settled
  by time; a revision that supersedes every head settles it. A revision keeps
  the record's kind and the scope it was saved in.
- **Withdrawal and restore.** Visibility follows the visibility-event graph
  exactly as in format 2 (one withdraw head withholds; several heads are a
  visibility conflict; a restore covers the content it observed and later
  revisions that acknowledge it). Withheld records are filtered out before
  ranking.
- **Moves.** A record's current scope is `saved_scope` until it has moves,
  then the agreed scope of its move heads; disagreeing heads are a move
  conflict, listed in each scope they name and current in none.
- **Single writer.** Every write compares the heads it names with
  `record_state` inside its transaction and refuses stale input
  (`memory.stale_heads`). One server can therefore no longer create a new
  conflict; conflicts exist only because 2.x clones made them, and the
  migration keeps them.

`record_state` is a cache: `mandalore signet check` rebuilds it from history
and compares.

**Record links** (schema 9, #392, 3.2). `record_links (link_id, from_record,
to_record, type, note, write_id, created_at)` holds a typed link between two
records (`depends-on`, `because`, `refines`, `contradicts`, `see-also`),
with an optional one-line note of at most 256 bytes; `from_record` can't
equal `to_record`, and `created_at` is its write's time. `link_events
(event_id, link_id, parent_id, action, reason, write_id)` withdraws a link:
each event names the one before it (`parent_id`, unique), so a link's
events form one chain, and a link is current while it has no withdrawal.
Both tables are history: append-only and key-guarded. A link names
records, not revisions, so a correction or a move keeps it; it is shown
only while both its records are visible (a record in a content or move
conflict is visible; a visibility conflict is not). The database
check refuses an unknown type, a misdated link, a note or reason the write
path would refuse, an event chain that forks or repeats an action, and two
current links with the same records and type.

#### Journal

```sql
CREATE TABLE journal_entries (        -- history
  entry_id TEXT PRIMARY KEY,
  scope    TEXT REFERENCES scopes,    -- NULL = signet-wide (2.x schema 1)
  kind     TEXT NOT NULL,             -- 1–64 bytes
  summary  TEXT NOT NULL,             -- 1–4096 bytes
  write_id TEXT NOT NULL REFERENCES writes
) STRICT;
```

#### Blobs and attachments

```sql
CREATE TABLE blobs (                  -- history; removed only by the blob sweep below
  sha256     TEXT PRIMARY KEY,        -- lowercase hex of data
  size       INTEGER NOT NULL,
  data       BLOB NOT NULL,
  created_at INTEGER NOT NULL
) STRICT;

CREATE TABLE attachments (            -- history: a bounty's working file
  attachment_id TEXT PRIMARY KEY,     -- 'att-…'
  scope         TEXT NOT NULL REFERENCES scopes,
  created_write TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE attachment_versions (    -- history: a linear chain per attachment
  version_id    TEXT PRIMARY KEY,
  attachment_id TEXT NOT NULL REFERENCES attachments,
  parent_id     TEXT UNIQUE REFERENCES attachment_versions,  -- NULL for the first
  name          TEXT NOT NULL,        -- relative name, e.g. 'notes/plan.md'
  media_type    TEXT NOT NULL,
  blob_sha256   TEXT,                 -- NULL = archived; a hash, not a foreign key (see blobs)
  note          TEXT,
  write_id      TEXT NOT NULL REFERENCES writes
) STRICT;
```

**Blobs live in the database.** Attachments, board images and chain-code
snapshots are content-addressed rows in `blobs`, deduplicated by hash. The
blob and the row that points at it commit in one transaction, the backup
covers both with one mechanism, and an export is self-contained. Size limits
keep this sound: 25 MiB per blob by default (operator config, at most
100 MiB), with SQLite's incremental blob I/O for reading.

Other tables name a blob by its hash, not by a foreign key, so the blob can
go while the row that once named it stays as history. A blob is *live* while
any attachment version names it, any chain code without a removal names it,
or a board element that isn't a tombstone uses a `board_files` entry that
names it. The weekly blob sweep ([upkeep](10-upkeep.md)) deletes blobs that
have not been live for 30 days; it is the only `DELETE` on `blobs`. A row
whose blob is gone reads as "content removed", never as an error.

#### To-dos (removed)

To-dos are not part of 3.0 ([why](README.md), #366): step 1's `todos` and
`todo_versions` tables are dropped by schema step 7, below.

#### Pucks and boards

```sql
CREATE TABLE pucks (                  -- history
  puck_id       TEXT PRIMARY KEY,     -- 'puck-…'
  scope         TEXT NOT NULL REFERENCES scopes,
  created_write TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE puck_versions (          -- history: title and archive state
  version_id TEXT PRIMARY KEY,
  puck_id    TEXT NOT NULL REFERENCES pucks,
  parent_id  TEXT UNIQUE REFERENCES puck_versions,
  title      TEXT NOT NULL,
  archived   INTEGER NOT NULL,        -- pucks are archived, never deleted
  write_id   TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE puck_blocks (            -- history
  block_id      TEXT PRIMARY KEY,     -- 'blk-…'
  puck_id       TEXT NOT NULL REFERENCES pucks,
  type          TEXT NOT NULL CHECK (type IN ('html','board','record','todos')),  -- 'todos': only a retired block (schema step 7)
  created_write TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE block_versions (         -- history: a linear chain per block
  version_id TEXT PRIMARY KEY,
  block_id   TEXT NOT NULL REFERENCES puck_blocks,
  parent_id  TEXT UNIQUE REFERENCES block_versions,
  position   TEXT NOT NULL,           -- fractional index within the puck
  html       TEXT,                    -- 'html' blocks: sanitized HTML, ≤256 KiB
  record_id  TEXT REFERENCES records, -- 'record' blocks
  removed    INTEGER NOT NULL,
  seq        INTEGER NOT NULL,        -- the puck change that made it
  write_id   TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE puck_sequences (         -- mirror: one change counter per puck
  puck_id TEXT PRIMARY KEY REFERENCES pucks,
  seq     INTEGER NOT NULL            -- raised by every block or element change
) STRICT;

CREATE TABLE puck_refs (              -- history: a record revision that links back to a puck
  revision_id TEXT NOT NULL REFERENCES revisions,
  puck_id     TEXT NOT NULL REFERENCES pucks,
  block_id    TEXT REFERENCES puck_blocks,   -- optional: the part it came from
  PRIMARY KEY (revision_id, puck_id)
) STRICT;

CREATE TABLE puck_ref_elements (      -- history, schema 12 (3.5): the board element a takeaway came from
  revision_id TEXT NOT NULL REFERENCES revisions,
  puck_id     TEXT NOT NULL REFERENCES pucks,
  element_id  TEXT NOT NULL,          -- may later be deleted; get marks it
  PRIMARY KEY (revision_id, puck_id),
  FOREIGN KEY (revision_id, puck_id) REFERENCES puck_refs
) STRICT;

CREATE TABLE board_text_dirty (       -- derived, schema 12 (3.5): boards whose search pieces wait for their edits to settle
  block_id TEXT PRIMARY KEY REFERENCES puck_blocks,
  since    INTEGER NOT NULL           -- the first unsettled edit, Unix nanoseconds
) STRICT;

CREATE TABLE board_elements (         -- mirror: current scene of a 'board' block
  block_id      TEXT NOT NULL REFERENCES puck_blocks,
  element_id    TEXT NOT NULL,        -- Excalidraw element id
  version       INTEGER NOT NULL,
  version_nonce INTEGER NOT NULL,
  is_deleted    INTEGER NOT NULL,     -- tombstone; never removed
  element       TEXT NOT NULL,        -- the element's JSON
  seq           INTEGER NOT NULL,     -- the puck change that set it
  PRIMARY KEY (block_id, element_id)
) STRICT;

CREATE TABLE board_changes (          -- history: every applied element version
  block_id   TEXT NOT NULL REFERENCES puck_blocks,
  seq        INTEGER NOT NULL,        -- the puck change that applied it
  element_id TEXT NOT NULL,
  version    INTEGER NOT NULL,
  element    TEXT NOT NULL,
  write_id   TEXT NOT NULL REFERENCES writes,
  PRIMARY KEY (block_id, seq, element_id)
) STRICT;

CREATE TABLE board_files (            -- history: images placed on a board
  block_id    TEXT NOT NULL REFERENCES puck_blocks,
  file_id     TEXT NOT NULL,          -- Excalidraw fileId
  blob_sha256 TEXT NOT NULL,          -- a hash, not a foreign key (see blobs)
  PRIMARY KEY (block_id, file_id)
) STRICT;
```

Every change to a puck, to any block or board element, takes the next
number from `puck_sequences`, so one sequence orders everything an open page
must apply and resumes its event stream. `puck_refs` links a session's
takeaways (records) back to the puck they came from.
`board_elements` is a mirror because Excalidraw's merge rule needs the
current version of each element on every edit; `board_changes` keeps every
version applied, so a board's history is complete. A puck is a list of
blocks rendered as one page; [pucks and the holotable](07-pucks-and-holotable.md)
explains why.

#### Chain codes and citations

```sql
CREATE TABLE chaincodes (             -- history
  chaincode_id  TEXT PRIMARY KEY,     -- 'chc-…'
  kind          TEXT NOT NULL CHECK (kind IN ('page','file','pdf','image','bookmark')),
  title         TEXT NOT NULL,
  origin_url    TEXT,                 -- http(s) only; NULL for an uploaded file
  origin        TEXT NOT NULL CHECK (origin IN ('fetched','supplied','imported')),
  media_type    TEXT,
  blob_sha256   TEXT,                 -- the snapshot's hash; NULL for a bookmark
  created_write TEXT NOT NULL REFERENCES writes
) STRICT;
CREATE INDEX chaincodes_by_content ON chaincodes(blob_sha256);
-- Not unique: capture reuses the chain code with this hash that has no
-- removal; after a removal, the same bytes make a new chain code.

CREATE TABLE chaincode_text (         -- history: extracted text, ≤2 MiB
  chaincode_id TEXT PRIMARY KEY REFERENCES chaincodes,
  text         TEXT NOT NULL
) STRICT;

CREATE TABLE chaincode_captures (     -- history: each time the same content was captured
  capture_id   TEXT PRIMARY KEY,
  chaincode_id TEXT NOT NULL REFERENCES chaincodes,
  url          TEXT,
  final_url    TEXT,                  -- after redirects
  http_status  INTEGER,
  write_id     TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE chaincode_removals (     -- history: content removed, metadata kept
  chaincode_id TEXT PRIMARY KEY REFERENCES chaincodes,
  reason       TEXT NOT NULL,
  proposal_id  TEXT REFERENCES proposals,
  write_id     TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE chaincode_hides (        -- history (schema 10, #415, 3.4): one chain per chain code
  event_id     TEXT PRIMARY KEY,      -- 'chh-…'
  chaincode_id TEXT NOT NULL REFERENCES chaincodes,
  parent_id    TEXT UNIQUE REFERENCES chaincode_hides,
  action       TEXT NOT NULL CHECK (action IN ('hide','unhide')),
  reason       TEXT NOT NULL,
  write_id     TEXT NOT NULL REFERENCES writes
) STRICT;
-- The newest event (no child) says whether the chain code is hidden: out of
-- search and serving, text and snapshot kept. Schema 10 also adds
-- writes_by_job and writes_by_droid_time (partial, job_id IS NOT NULL) and a
-- by-write index on each table a droid writes, for revert and upkeep_changes.

CREATE TABLE citations (              -- history
  citation_id      TEXT PRIMARY KEY,  -- 'cit-…'
  chaincode_id     TEXT NOT NULL REFERENCES chaincodes,
  revision_id      TEXT REFERENCES revisions,
  block_version_id TEXT REFERENCES block_versions,
  locator          TEXT NOT NULL,     -- JSON: page, heading path, character range
  quote            TEXT,              -- ≤500 bytes, verified against chaincode_text
  write_id         TEXT NOT NULL REFERENCES writes,
  CHECK ((revision_id IS NULL) <> (block_version_id IS NULL))
) STRICT;
```

Removing a chain code deletes its `chaincode_text` row (the one exception to
history for that table, done in the removal's transaction) and leaves its
blob unreferenced for the sweep. Its `chaincodes` row and citations stay, so
history shows what was cited and that it was removed.

#### Adopted foundlings

```sql
CREATE TABLE adoption_sources (       -- state: changed only by admin commands
  source_id    TEXT PRIMARY KEY,      -- 2.x foundling ID when migrated
  name         TEXT NOT NULL,
  description  TEXT NOT NULL,
  adapter      TEXT NOT NULL CHECK (adapter IN ('signet2','git','folder','push')),
  mode         TEXT NOT NULL CHECK (mode IN ('canon','legacy')),
  locator      TEXT,                  -- portable public locator only; never a local path or credential
  branch       TEXT,                  -- canon Git sources: the tracked branch
  expected_signet_id TEXT,            -- 'signet2' sources: the source signet's ID, checked on every sync
  pin_algorithm TEXT CHECK (pin_algorithm IN ('git-sha1','git-sha256','sha256')),
  pin          TEXT,                  -- legacy: the pin's value (commit or content digest)
  in_context   INTEGER NOT NULL,      -- 1: items may join per-prompt context; migrated sources start at 1
  state        TEXT NOT NULL CHECK (state IN ('active','paused','removed')),
  created_write TEXT NOT NULL REFERENCES writes,
  updated_write TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE adopted_items (          -- mirror: replaced by each sync
  item_id        TEXT PRIMARY KEY,    -- 'adp-…', stable per (source, external_id)
  source_id      TEXT NOT NULL REFERENCES adoption_sources,
  external_id    TEXT NOT NULL,       -- the source's own ID or relative path
  kind           TEXT NOT NULL,       -- a record kind, or 'document'
  title          TEXT NOT NULL,
  body           TEXT NOT NULL,       -- text, ≤256 KiB
  source_scope   TEXT,                -- the source's topic name, as data
  original_author TEXT,
  original_at    INTEGER,
  locator        TEXT,                -- where in the source, for citation
  content_sha256 TEXT NOT NULL,
  generation     INTEGER NOT NULL,    -- the generation that last changed it (build decisions)
  write_id       TEXT NOT NULL REFERENCES writes,
  UNIQUE (source_id, external_id)
) STRICT;

CREATE TABLE adoption_source_revisions (   -- history: every 2.x registration revision, and each 3.0 settings change
  revision_id    TEXT PRIMARY KEY,    -- 2.x registration revision ID when migrated
  source_id      TEXT NOT NULL REFERENCES adoption_sources,  -- 2.x foundling_id
  schema_version INTEGER NOT NULL,    -- 2.x registration version 1 or 2; 3 for new
  name           TEXT NOT NULL,
  description    TEXT NOT NULL,
  mode           TEXT,                -- NULL when 2.x omitted it (legacy), else 'legacy' or 'canon'
  branch         TEXT,
  source_signet_id TEXT,
  source_kind    TEXT,                -- 2.x source.kind: 'git' or 'local'
  locator        TEXT,                -- 2.x source.locator (portable; local sources use an opaque ID)
  pin_algorithm  TEXT,
  pin            TEXT,                -- 2.x pin.value
  state          TEXT NOT NULL,       -- 2.x 'active' or 'disconnected'; 3.0 states
  change_reason  TEXT NOT NULL,
  write_id       TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE adoption_source_revision_parents (   -- history: 'supersedes'
  revision_id TEXT NOT NULL REFERENCES adoption_source_revisions,
  parent_id   TEXT NOT NULL REFERENCES adoption_source_revisions,
  PRIMARY KEY (revision_id, parent_id)
) STRICT;

CREATE TABLE adoption_runs (          -- state, not history (#283 build decisions)
  run_id      TEXT PRIMARY KEY,
  source_id   TEXT NOT NULL REFERENCES adoption_sources,
  kind        TEXT NOT NULL CHECK (kind IN ('batch','full-replace')),
  generation  INTEGER,
  started_at  INTEGER NOT NULL,
  finished_at INTEGER,
  state       TEXT NOT NULL CHECK (state IN ('running','done','failed','aborted')),
  counts      TEXT,                   -- JSON: upserted, unchanged, deleted, refused
  error       TEXT
) STRICT;
```

Adopted items are a mirror by design: the requester's contract is that the
next sync replaces them, edits and deletions included, and that a source can
be removed in one step. History lives with the source. When an agent wants
to keep something an adopted item says, it saves its own record with an
`evidence_sources` row whose `external_origin` names the source, external ID
and content hash, and that record survives the source's removal.

#### Upkeep jobs and proposals

From 3.4 (#415) no proposal is made: `proposals` keeps the history, and
the open ones are applied or lapsed once at upgrade. A note the droid
reports is a `journal_entries` row of kind `droid-note`.

```sql
CREATE TABLE droid_jobs (             -- state: moves forward only
  job_id      TEXT PRIMARY KEY,       -- 'job-…'
  type        TEXT NOT NULL,          -- see the droid area
  scope       TEXT REFERENCES scopes,
  inputs      TEXT NOT NULL,          -- JSON
  state       TEXT NOT NULL CHECK (state IN ('queued','leased','done','failed','expired')),
  leased_by   TEXT,                   -- installation ID
  lease_count INTEGER NOT NULL,       -- failed after three leases without a report, each lapsed or released
  lease_until INTEGER,
  created_at  INTEGER NOT NULL,
  finished_at INTEGER,
  outcome     TEXT                    -- JSON summary: counts, refusals
) STRICT;

CREATE TABLE proposals (              -- state: open → accepted | declined | lapsed
  proposal_id   TEXT PRIMARY KEY,     -- 'prp-…'
  job_id        TEXT REFERENCES droid_jobs,
  scope         TEXT REFERENCES scopes,
  action        TEXT NOT NULL,        -- JSON: the exact write it would make
  rationale     TEXT NOT NULL,
  state         TEXT NOT NULL CHECK (state IN ('open','accepted','declined','lapsed')),
  created_write TEXT NOT NULL REFERENCES writes,
  decided_write TEXT REFERENCES writes
) STRICT;

CREATE TABLE context_labels (         -- history: droid-written labels for search pieces
  owner_id TEXT NOT NULL,             -- attachment version or block version
  chunk    INTEGER NOT NULL,
  label    TEXT NOT NULL,             -- ≤256 bytes
  write_id TEXT NOT NULL REFERENCES writes,
  PRIMARY KEY (owner_id, chunk, write_id)
) STRICT;
-- The newest label per piece is current; search_items copies it.

CREATE TABLE probe_questions (        -- history but for setting retired_write once (#283): the signet's own gate test
  probe_id      TEXT PRIMARY KEY,
  record_id     TEXT REFERENCES records,  -- NULL for a no-answer probe
  question      TEXT NOT NULL,
  write_id      TEXT NOT NULL REFERENCES writes,
  retired_write TEXT REFERENCES writes
) STRICT;
```

#### Requests, search and migration

```sql
CREATE TABLE requests (               -- idempotency, pruned after 30 days
  request_key TEXT PRIMARY KEY,       -- sha256(client, installation, request_id); 2.x hashed the client alone
  tool        TEXT NOT NULL,
  digest      TEXT NOT NULL,          -- sha256 of the canonical input
  result      TEXT NOT NULL,          -- the original receipt
  at          INTEGER NOT NULL
) STRICT;

CREATE TABLE search_items (           -- derived
  item_id      TEXT PRIMARY KEY,      -- '<owner id>#<chunk>'
  owner_id     TEXT NOT NULL,         -- record, entry, adopted item, block, attachment or chain code
  class        TEXT NOT NULL CHECK (class IN ('record','journal','adopted','puck','attachment','chaincode','todo')), -- 'todo': none since step 7
  scope        TEXT,
  kind         TEXT,
  chunk        INTEGER NOT NULL,
  heading_path TEXT,                  -- 'Bounty › Section › Subsection'
  label        TEXT,                  -- copied from context_labels
  summary      TEXT NOT NULL,
  body         TEXT NOT NULL,
  identifiers  TEXT NOT NULL
) STRICT;
CREATE VIRTUAL TABLE search_fts USING fts5(
  summary, body, identifiers, label,
  content='search_items', content_rowid='rowid',
  tokenize='porter unicode61'
);

CREATE TABLE embeddings (             -- derived, but kept: costly to rebuild
  item_id       TEXT NOT NULL,
  model_version TEXT NOT NULL,        -- model name, quantization and file sha256
  content_sha256 TEXT NOT NULL,       -- of the embedded text; a mismatch means re-embed
  vector        BLOB NOT NULL,        -- float32, little-endian
  PRIMARY KEY (item_id, model_version)
) STRICT;

CREATE TABLE embed_queue (            -- derived
  item_id       TEXT NOT NULL,
  model_version TEXT NOT NULL,
  priority      INTEGER NOT NULL,     -- 0 = new write, 1 = re-index
  enqueued_at   INTEGER NOT NULL,
  PRIMARY KEY (item_id, model_version)
) STRICT;

CREATE TABLE migrations (             -- state: running → verified | failed
  migration_id  TEXT PRIMARY KEY,     -- inserted first, so writes can name it
  from_format   INTEGER NOT NULL,     -- 2
  source_commit TEXT NOT NULL,        -- the 2.x checkout's HEAD
  at            INTEGER NOT NULL,
  state         TEXT NOT NULL CHECK (state IN ('running','verified','failed')),
  receipt       TEXT                  -- JSON: counts, samples, result; set when verification ends
) STRICT;
-- The server refuses to open a signet whose latest migration isn't 'verified'.

CREATE TABLE import_files (           -- history: every 2.x file, verbatim
  migration_id TEXT NOT NULL REFERENCES migrations,
  path         TEXT NOT NULL,         -- relative to the 2.x signet root, or 'state_dir/…' for server-state files
  sha256       TEXT NOT NULL,
  bytes        BLOB NOT NULL,
  PRIMARY KEY (migration_id, path)
) STRICT;
```

### Schema changes

`PRAGMA user_version` holds the schema version. A binary refuses a database
newer than it knows. Upgrades run forward-only, at startup, in one
transaction, after taking a local snapshot (`VACUUM INTO`) beside the
database; rolling back a schema upgrade means restoring that snapshot with
the older binary.

Schema 2 (#301) adds only indexes, on the columns one write reads by:
`revisions`, `visibility_events` and `record_moves` by `record_id` and by
`write_id`, and `search_items` by `owner_id`. With them, a save's cost
doesn't grow with the signet.

Schema 3 (#312 PR 3) adds only indexes too, on the columns a puck save
and a puck page read by: `puck_versions`, `puck_blocks` and `puck_refs` by
`puck_id`, `block_versions` by `block_id`, `pucks` and `todos` by `scope`,
and `todo_versions` by `todo_id` (the to-do ones until step 7).

Schema 4 (#320) adds two indexes for foundling promotion's check that no
withheld record cites the promoted origin: `evidence_sources` by the stored
external origin's content hash (a partial expression index over valid JSON
only), and `revision_sources` by `source_ref`. With them, promotion reads
only the records citing the same content. The step is permanent: the
indexes stay after 3.0 build 5 retires the foundling tools, unless a later
step drops them.

Schema 5 (#330 PR 2) adds one history table, `attachment_text
(attachment_id, blob_sha256, version_id, text)`, keyed by attachment and
blob: an attachment's extracted text, stored once per content by the
version that first stored those bytes, so a rename, a note change or a
return to earlier bytes reads the same row. Search is rebuilt from it and
never extracts again. It is append-only and key-guarded like the others;
the restore drill dates it by its version's write. The step also indexes
`attachments` by `scope`, `attachment_versions` by `attachment_id`,
`chaincodes` by `origin_url`, `chaincode_captures` by `chaincode_id` and
by `url`, and `citations` by `chaincode_id`, `revision_id` and
`block_version_id`, the columns build 4's reads join by.

Schema 6 (#349 PR 1) adds one index, `adoption_runs` by `(source_id,
started_at)`: a run's generation, a source's last sync and the run log
read one source's runs. Adopted items need none: their UNIQUE `(source_id,
external_id)` serves every lookup a sync makes, and commit finds unseen
items by comparing with its staged items rather than by generation.

Schema 7 (#366) removes to-dos, which 3.0 doesn't ship ([why](README.md)).
Any `todos` puck block still current in a pre-release signet gets a removal
version under one system write, as an owner's removal would, so history
stays append-only; the derived to-do rows (search pieces, embeddings, the
embed queue, `item_ids`) and `todo_save`'s stored receipts go; then the to-do tables' triggers, indexes and
tables are dropped. The `puck_blocks.type` and `search_items.class` CHECK
constraints keep `'todos'` and `'todo'`: changing a CHECK means rebuilding
the table, which for `puck_blocks` (history, key-guarded, referenced by
`block_versions` and `board_files`) risks history for no change in
behaviour, and a retired block's row still needs its type. No write makes
either value, and the database check refuses a `todos` block that isn't
removed, so import and `migrate verify` refuse one too.

Schema 9 (#392, 3.2) adds the record-link tables above, with indexes
`record_links_by_from (from_record, link_id)` and `record_links_by_to
(to_record, link_id)` for a record's paged links and counts,
`record_links_by_pair (from_record, to_record, type)` for the duplicate
check, and `link_events_by_link (link_id)`. Every released 3.0 and 3.1
signet is at schema 8 and upgrades by adding them; no stored row
changes. A 3.1 binary refuses a schema-9 signet, so rolling back means
restoring the `pre-v9` snapshot the upgrade took, which loses every link
and every other write made since.

### Mapping from every 2.x signet object

Every file in a format-2 signet, and the server state 2.x keeps beside it, has
a destination. Every signet file is also kept verbatim in `import_files`, so
nothing is lost even where a field has no column.

| 2.x object (path) | 3.0 destination |
| --- | --- |
| Manifest (`signet.json`): `id`, `name`, `schema_version` | `signet_meta` (`signet_id`, `name`); format 2 recorded in `migrations.from_format` |
| Device (`provenance/devices/<id>.json`) | `devices` |
| Format upgrade evidence (`provenance/upgrades/<id>.json`) | `import_files` only; it proves 2.x history, not 3.0 state |
| Revision (`memory/records/<record>/<revision>.json`), schema 1 or 2 | `records` (first revision's kind and scope), `revisions` (`schema_version` as `origin_schema`), `revision_parents` (`supersedes`), `revision_sources` (`evidence.source_refs`), `revision_visibility_refs` (`visibility_refs`; schema 1 has none, schema 2 an explicit, possibly empty list), `writes` (`authorship` with `session_id` as `transport_session`, and `recorded_at`) |
| Source evidence (`memory/sources/<id>.json`) | `evidence_sources` (with `external_origin` as JSON) and its own `writes` row (`device_id`, `recorded_at`, actor NULL) |
| Journal entry, unscoped (`memory/events/<y>/<m>/<id>.json`) | `journal_entries` with `scope` NULL |
| Journal entry, scoped (`memory/scopes/<kind>/<id>/events/…`) | `journal_entries` with its scope |
| Visibility event (`memory/visibility/<record>/<event>.json`) | `visibility_events`, `visibility_event_parents`, `visibility_event_observed` |
| Scope label (`memory/scopes/<kind>/<id>/labels/<label>.json`) | `bounty_labels`, `bounty_label_parents` |
| Record move (`memory/moves/<record>/<move>.json`) | `record_moves`, `record_move_parents`, `record_move_observed` |
| Scope (implicit: any scope a revision, entry, label or move names) | `scopes`; its `created_write` is the write of the earliest object (by time, then ID) that names it |
| Foundling registration (`foundlings/registrations/<foundling>/<revision>.json`), canon or legacy | Every revision, every field → `adoption_source_revisions` and its parents table (so a citation's `registration_revision_id` resolves); one `adoption_sources` row per foundling from its single head: adapter `signet2` for canon, `git` for a legacy `git` source, `folder` for a legacy `local` source; `branch`, `source_signet_id` (as `expected_signet_id`), `pin.algorithm` and `pin.value` copied. An `active` head maps to `active`, a `disconnected` head to `paused`, and several heads to `paused` until the owner picks one with `adopt`; an active registration the 2.x configuration didn't serve (its `canon` list or `legacy` map) is paused after verification ([migration](09-migration.md)) |
| Write intents (`.mandalore/` request intents) | Pending: the migration refuses. Completed: not migrated (see [migration](09-migration.md#request-keys)) |
| Canon snapshots and clone-local connections (`.mandalore/canon`, `.mandalore/foundlings/`) | Not migrated: machine-local caches; the first sync after cutover rebuilds adopted items |
| Server OAuth state (`state_dir/oauth.json`): clients, installations, grants, token hashes, owner passkeys | `server.db` ([server state](04-server-state.md)) |
| Client devices (`state_dir/signets/<slug>/devices.json`), keyed by installation ID, DCR client ID or `local` | `server.db` `client_devices`, key for key ([server state](04-server-state.md#from-2x)) |
| Backup state (`state_dir/signets/<slug>/backup.json`) | Read by the migration's preflight, then not migrated: it describes the Git backup 3.0 replaces |
| 2.0 cutover receipt (`state_dir/signets/<slug>/migration.json`) | Kept verbatim in `import_files` at path `state_dir/signets/<slug>/migration.json`; it records the 1.x → 2.0 cutover |
| Git history of the signet repository | Not migrated: every file's content is in the tables and `import_files`; commits added only transport. The untouched 2.x repository remains the record of them |

### Fields with no column of their own

Every field of every 2.x object above has a column, except these, which
are rebuilt exactly when the migration check turns rows back into 2.x JSON:

- `schema_version` of labels, visibility events, moves, source evidence and
  devices: always 1 in format 2. A journal entry's version follows from its
  scope (1 without, 2 with). The manifest's is `migrations.from_format`.
- `visibility_refs` presence: given by `origin_schema`.
- A revision's `scope`: its record's `saved_scope`, which 2.x requires every
  revision to keep.
- The order of ID lists (`supersedes`, `source_refs`, observed and parent
  heads): 2.x gives it no meaning, so the check compares them as sets; the
  original order is in `import_files`.

### Build decisions

Settled while building issue 1 (#283); each is a deviation from or a detail
under the tables above.

- **Driver.** `modernc.org/sqlite`, a pure-Go SQLite, because every release
  build is `CGO_ENABLED=0`. It includes FTS5 and the online backup API.
- **Kinds of database.** `PRAGMA application_id` marks each file
  (`signet.db` and `server.db` differ), so neither opens as the other, and
  a plain SQLite file with no schema version is refused.
- **No row is ever replaced.** Each history table, `blobs`,
  `chaincode_text` and `requests` has a `BEFORE INSERT` trigger that refuses
  a row whose primary key, any `UNIQUE` key or rowid already exists. It runs
  before conflict resolution, so a `REPLACE` is refused on any connection,
  whatever its settings. Mandalore's own connections also set
  `recursive_triggers`, so a `REPLACE`'s delete would fire the `DELETE`
  triggers too, as a second layer.
- **Schema upgrades** hold the write lock for both the snapshot and the
  steps, so no write lands between them, and a second process that finds
  the upgrade done carries on. The snapshot is `<file>.pre-v<N>-<time>`,
  created `0600` before any content is copied into it. A failed upgrade
  changes nothing and leaves the snapshot. A file that isn't this kind of
  database is refused before any setting can change it.
- **`blob_unreferenced (sha256, since)`**, a new derived table. The sweep
  marks a blob when it first finds it not live. Triggers clear the mark as
  soon as the blob is used again: storing it, an attachment version or
  chain code naming it, a board file naming it, or a board element that
  uses it becoming (or staying) not deleted. A mark is never updated and
  can't be dated more than a second in the future, but the 30-day age rule
  trusts the date a mark is inserted with: liveness, which protects
  content in use, is the part the database enforces fully. A swept blob
  keeps its mark,
  which records when it went unreferenced. Deleting the table only delays
  sweeps. A board element whose JSON is invalid names no file, so it can't
  block a sweep.
- **The database enforces the sweep.** `blobs` refuses `UPDATE`, and a
  `DELETE` unless the blob is not live and was marked more than 30 days
  before SQLite's own clock. The sweep checks, marks and deletes in one
  write transaction, and records a system write when it deletes.
  `chaincode_text` refuses `UPDATE`, and a `DELETE` unless the chain code
  already has a removal.
- **Narrow exceptions to append-only.** `probe_questions` allows only the
  one update that sets `retired_write`. `requests` allows deletes (pruning)
  but never an update, and its key guard refuses a `REPLACE`, so a stored
  receipt can't be rewritten; it can only be pruned.
- **`adoption_runs`** is a state table, not history as the comment above
  says: a run moves from `running` to an end state in place. Issue 5 fills
  it (#349 PR 1): `error` holds a generic code only, and `generation` is
  the full replace's, or for a batch the source's last committed one. A
  full replace's generation is its source's last run's plus one, so
  `adoption_sources` has no generation column; a run's deadline is its
  `started_at` plus the deadline configured when it began. Ended runs
  older than 90 days are pruned daily, keeping each source's latest
  (#349 PR 3).
- **`adopted_items.item_id`** is `adp-` and 26 lowercase hex digits of
  SHA-256 over `<len>:<source_id>:<len>:<external_id>`, as 2.x frames
  document names (#349 PR 1).
- **An adopted item's origin** in `evidence_sources.external_origin` is
  `{adoption_source_id, item_id, external_id, content_sha256, locator,
  original_author?, original_recorded_at?}`, written by the server from
  the item for `memory_save`'s `derived_from`; migrated 2.x foundling
  origins keep their shape and checks (#349 PR 5).
- **`adopted_items.generation`** is the generation that last changed an
  item, not the last that saw it: recording every sighting would rewrite
  every unchanged item on every sync (#349 PR 1).
- **3.0 settings revisions** of a source (`mandalore adopt`) are
  `adoption_source_revisions` rows with `schema_version` 3 and the adapter
  as `source_kind`, superseding every head of the source (#349 PR 1).
- **New signet IDs** are `signet-<ULID>`; migrated signets keep their 2.x
  ID.
- **The 2.x engine on `signet.db` (#283 PR 2).** Until issue 2 replaces the
  2.x tools, writes through them keep 2.x's ID shapes (`revision-<hex>`,
  `record-<hex>` and so on). They also record the MCP transport session in
  `writes.transport_session`, which the note above reserves for migrated
  rows, because the 2.x tools and their tests return it as
  `authorship.session_id`. Issue 2's tools leave it NULL as designed.
- **Times and lists, as stored.** Times are stored as UTC nanoseconds and
  read back as UTC RFC 3339. A time that wouldn't read back the same is
  refused, not rewritten (the engine always writes UTC; migrated rows keep
  their original strings in `import_files`). ID lists (`supersedes`,
  sources, observed and parent heads) come back sorted, since 2.x gives
  them no order.
- **`record_state.visibility`** is `withdrawn` for every state 2.x
  withholds except a visibility conflict (`conflict`). That includes 2.x's
  `unreviewed-content`: a record restored and then corrected by a clone
  that hadn't seen the restore. The table keeps the note's three values,
  and nothing withheld reads as visible.
- **A second writer waits.** Another process's write waits up to the
  connection's busy timeout (5 s) for the write lock, then gets the 2.x
  busy refusal. 2.x refused at once; this follows the admin CLI's
  `busy_timeout` rule above. The server's own tool writes wait 1 s, so a
  tool call never stalls long behind an admin command; the refusal is
  `store.busy`, retryable with the same `request_id`. Within the server,
  a write behind an adoption slice waits it out, up to 2 s, rather than
  being refused (#349 PR 1, note 08's build decisions).
- **Migration IDs** take the prefix `mig`.
- **The signet-wide scope of a migrated signet** is created by the
  creating write, not by its earliest 2.x object.
- **Local state.** A served `signet.db` keeps machine-local state, such as
  foundling connections and canon snapshots, in a directory beside it,
  `signet.db.local`. That state is never stored in the database. Adoption
  keeps its staging database (`adoption-staging.db`) there, and its Git
  stage repositories (#349). A legacy
  foundling's root may not overlap the folder holding `signet.db` or that
  local directory (#283 PR 5): a SQLite signet's root is its file, so the
  check protects the folder around it. The same rule holds for an
  adoption source's configured `root` (#349).
- **`server.db` hash columns** (`token_hash`, `link_hash`,
  `session_hash`, `csrf_hash`) carry a `CHECK` for 64 lowercase hex
  digits, so the database itself refuses a raw secret.
- **No backup configured.** A save receipt says `backup: "off"` when the
  server's configuration has no backup section. The three states above
  describe a configured backup; `pending` would promise a backup that never
  comes.
- **Owner sessions** keep only hashes: `session_hash` of the cookie, and
  `csrf_hash` of a CSRF token derived from the cookie (SHA-256 of
  `csrf`, a zero byte and the cookie). The server can render the token
  after a restart without storing it.
- **OAuth changes are counted.** `server.db` schema step 4 adds
  `oauth_meta` (one row, a version bumped by every OAuth save), so the
  server rereads the OAuth tables only after another process (the admin
  CLI) changed them.
- **Backup bookkeeping** (`backup_streams`, `backup_progress`,
  `backup_state`), with the upkeep schedule and health, is kept in
  `upkeep.db` beside `server.db`, a file of the same schema used only for
  those tables, rather than in `server.db` (04's table list). Recording an upload in `server.db`
  changes `server.db`, so its stream would ship its own bookkeeping every
  second, forever. The file isn't backed up; a restore starts a new
  generation anyway.
- **A stream that can't seal is failing.** When new commits can't be sealed
  (a full or unwritable spool, a failed snapshot), every destination is
  marked `failing` and nothing is reported shipped until a seal works.
- **Passkey enrolment times.** A passkey enrolled on 3.0 records its time;
  one migrated from 2.x has none, since 2.x kept none.
- **Every chain code has a capture (#330 PR 5).** Bookmarks and
  supplied files included, so `chaincode_captures` by URL finds every
  chain code. A capture with no `final_url` and no `http_status` is
  claimed (supplied or imported), not fetched. `CheckDB` checks both, and
  that a bookmark has no blob.
- **Context labels by owner (#330 PR 8).** `context_labels.owner_id` is
  a puck piece's block, an attachment piece's attachment version, or a
  chain-code piece's chain code: each is what its piece's text comes
  from, so an attachment's new version starts unlabelled.
- **Removed snapshots (#330 PR 8).** `/b/<sha256>` refuses a blob that a
  removed chain code names and nothing live does (410), from the
  removal's write on; the bytes stay in the database, exports and
  backups until the weekly sweep deletes them 30 days after marking.

## Reasons

- **SQLite** gives transactions across every kind of item, so a revision and
  its provenance, or an attachment and its blob, can never half-exist. 2.x
  could only promise "no exactly-once claim" across two files.
- **Keeping 2.x's graphs** (supersession, visibility, moves) costs little
  and is the only way to migrate conflicts and withdrawals with no loss.
  Under a single writer they rarely branch again.
- **One `writes` table** makes "every item carries provenance" a foreign key,
  not a convention each table must remember.
- **Linear version chains** for new item types (attachments, pucks,
  blocks): one server is the only writer, so branches can't arise and a
  `UNIQUE` parent proves it.
- **Typed tables, not one generic item table:** each type has its own
  constraints, and agents query them through tools, not SQL, so the schema
  can be strict without being a burden.

## Alternatives rejected

- **Blobs beside the database** as content-addressed files. Two stores can
  disagree after a crash, backups need two mechanisms and a restore must
  match them. Revisit only if signets grow past what the limits allow (see
  open questions).
- **Blobs in a second, attached SQLite file.** A WAL-mode transaction across
  attached databases is not atomic, which loses the main benefit.
- **One generic `items` table** with JSON payloads. Easier to extend, but it
  moves validation out of the database and makes migrations of item types
  harder to check.
- **Bitemporal records** (valid-from/valid-until). Settled by the requester:
  supersession only. 2.x's `effective_from` survives only as migrated data:
  every 3.0 save sets it to the write time and no tool accepts it, and a
  migrated revision with a future `effective_from` follows 2.x's rule
  unchanged.
- **Dropping the 2.x graphs** for a linear history per record. It can't
  represent the conflicts 2.x clones already made, so the migration would
  have to choose winners.
- **Storing the server state in `signet.db`.** See [server
  state](04-server-state.md).

## Open questions

- **Blob growth** (measured in #283 PR 8; the decision stays with issue 3,
  which adds attachments). At what signet size should blobs move out of the
  database? Measured on a developer machine with incompressible blobs
  (`TestMeasureBackupGranularityAndRestore`): the drill restored at about
  3.2 ms per MiB and compared at about 1.9 ms per MiB (a 256 MiB signet:
  0.8 s and 0.5 s), and a snapshot holds the write lock for about 5.5 ms
  per MiB (#283 PR 4). The lock was the first limit: at about 1 GiB a
  daily snapshot held saves for several seconds. Issue 3 moved the copy out
  of the lock (#312 PR 1): a daily snapshot, with the WAL already
  checkpointed, now holds it for about 0.3 ms on 64 and 256 MiB alike
  (otherwise the hold grows with the WAL, not the signet) ([history and
  portability](03-history-and-portability.md)), so the lock no longer
  forces blobs out of the database. The drill's restore time, recorded
  in health, is now the figure to watch as signets grow.
- **Board history compaction.** Freehand drawing writes many element
  versions. Should `board_changes` keep every version, or compact to one per
  element per hour after a month? Measure on real use first. The board
  merge's conflict check (#312 PR 5, bounded in #312 PR 6) scans a block's
  change log up to `base_seq` once per agent save that meets a newer change:
  about 12 ms at 100,000 logged changes. An index on `(block_id,
  element_id, seq)` would bound it; decide it with compaction.
- **Scope kinds.** 3.0 keeps `project`, `account` and `task` because 2.x has
  them. If nothing uses the distinction, a later schema version can fold
  them into one bounty kind.
