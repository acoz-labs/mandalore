package signetdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// The DDL follows docs/design/3.0/01-data-model.md: its types, keys and
// constraints are binding. Byte limits there are tool input limits, not
// table constraints, so they are not checked here.
const tablesV1 = `
CREATE TABLE signet_meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
) STRICT;

CREATE TABLE devices (
  device_id   TEXT PRIMARY KEY,
  label       TEXT NOT NULL,
  enrolled_at INTEGER
) STRICT;

CREATE TABLE writes (
  write_id      TEXT PRIMARY KEY,
  at            INTEGER NOT NULL,
  device_id     TEXT NOT NULL REFERENCES devices,
  actor         TEXT,
  harness       TEXT,
  model         TEXT,
  agent_session TEXT,
  transport_session TEXT,
  via           TEXT NOT NULL CHECK (via IN ('mcp','page','cli','adoption','migration','system')),
  source_id     TEXT REFERENCES adoption_sources,
  job_id        TEXT REFERENCES droid_jobs,
  migration_id  TEXT REFERENCES migrations
) STRICT;

CREATE TABLE scopes (
  scope         TEXT PRIMARY KEY,
  kind          TEXT NOT NULL CHECK (kind IN ('signet','project','account','task')),
  id            TEXT NOT NULL,
  created_write TEXT NOT NULL REFERENCES writes,
  UNIQUE (kind, id)
) STRICT;

CREATE TABLE bounty_labels (
  label_id      TEXT PRIMARY KEY,
  scope         TEXT NOT NULL REFERENCES scopes,
  name          TEXT NOT NULL,
  description   TEXT NOT NULL,
  change_reason TEXT NOT NULL,
  write_id      TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE bounty_label_parents (
  label_id  TEXT NOT NULL REFERENCES bounty_labels,
  parent_id TEXT NOT NULL REFERENCES bounty_labels,
  PRIMARY KEY (label_id, parent_id)
) STRICT;

CREATE TABLE records (
  record_id     TEXT PRIMARY KEY,
  kind          TEXT NOT NULL CHECK (kind IN ('fact','preference','decision',
                  'procedure','project-state','entity','commitment','research-claim')),
  saved_scope   TEXT NOT NULL REFERENCES scopes,
  created_write TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE revisions (
  revision_id      TEXT PRIMARY KEY,
  record_id        TEXT NOT NULL REFERENCES records,
  summary          TEXT NOT NULL,
  body             TEXT NOT NULL,
  sensitivity      TEXT NOT NULL CHECK (sensitivity IN ('public','private','sensitive','restricted')),
  volatility       TEXT NOT NULL CHECK (volatility IN ('stable','drift-prone','live-state')),
  basis            TEXT NOT NULL CHECK (basis IN ('user-direction','observation','inference','import')),
  confidence       TEXT NOT NULL CHECK (confidence IN ('low','medium','high')),
  effective_from   INTEGER NOT NULL,
  last_verified_at INTEGER,
  change_reason    TEXT NOT NULL,
  extensions       TEXT,
  origin_schema    INTEGER NOT NULL,
  write_id         TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE revision_parents (
  revision_id TEXT NOT NULL REFERENCES revisions,
  parent_id   TEXT NOT NULL REFERENCES revisions,
  PRIMARY KEY (revision_id, parent_id)
) STRICT;

CREATE TABLE evidence_sources (
  source_ref      TEXT PRIMARY KEY,
  kind            TEXT NOT NULL,
  summary         TEXT NOT NULL,
  external_origin TEXT,
  write_id        TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE revision_sources (
  revision_id TEXT NOT NULL REFERENCES revisions,
  source_ref  TEXT NOT NULL REFERENCES evidence_sources,
  PRIMARY KEY (revision_id, source_ref)
) STRICT;

CREATE TABLE visibility_events (
  event_id  TEXT PRIMARY KEY,
  record_id TEXT NOT NULL REFERENCES records,
  action    TEXT NOT NULL CHECK (action IN ('withdraw','restore')),
  reason    TEXT NOT NULL,
  write_id  TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE visibility_event_parents (
  event_id  TEXT NOT NULL REFERENCES visibility_events,
  parent_id TEXT NOT NULL REFERENCES visibility_events,
  PRIMARY KEY (event_id, parent_id)
) STRICT;

CREATE TABLE visibility_event_observed (
  event_id    TEXT NOT NULL REFERENCES visibility_events,
  revision_id TEXT NOT NULL REFERENCES revisions,
  PRIMARY KEY (event_id, revision_id)
) STRICT;

CREATE TABLE revision_visibility_refs (
  revision_id TEXT NOT NULL REFERENCES revisions,
  event_id    TEXT NOT NULL REFERENCES visibility_events,
  PRIMARY KEY (revision_id, event_id)
) STRICT;

CREATE TABLE record_moves (
  move_id   TEXT PRIMARY KEY,
  record_id TEXT NOT NULL REFERENCES records,
  to_scope  TEXT NOT NULL REFERENCES scopes,
  reason    TEXT NOT NULL,
  write_id  TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE record_move_parents (
  move_id   TEXT NOT NULL REFERENCES record_moves,
  parent_id TEXT NOT NULL REFERENCES record_moves,
  PRIMARY KEY (move_id, parent_id)
) STRICT;

CREATE TABLE record_move_observed (
  move_id     TEXT NOT NULL REFERENCES record_moves,
  revision_id TEXT NOT NULL REFERENCES revisions,
  PRIMARY KEY (move_id, revision_id)
) STRICT;

CREATE TABLE record_state (
  record_id        TEXT PRIMARY KEY REFERENCES records,
  heads            TEXT NOT NULL,
  current_scope    TEXT REFERENCES scopes,
  visibility       TEXT NOT NULL CHECK (visibility IN ('visible','withdrawn','conflict')),
  content_conflict INTEGER NOT NULL,
  move_conflict    INTEGER NOT NULL
) STRICT;

CREATE TABLE journal_entries (
  entry_id TEXT PRIMARY KEY,
  scope    TEXT REFERENCES scopes,
  kind     TEXT NOT NULL,
  summary  TEXT NOT NULL,
  write_id TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE blobs (
  sha256     TEXT PRIMARY KEY,
  size       INTEGER NOT NULL,
  data       BLOB NOT NULL,
  created_at INTEGER NOT NULL
) STRICT;

CREATE TABLE blob_unreferenced (
  sha256 TEXT PRIMARY KEY,
  since  INTEGER NOT NULL
) STRICT;

CREATE TABLE attachments (
  attachment_id TEXT PRIMARY KEY,
  scope         TEXT NOT NULL REFERENCES scopes,
  created_write TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE attachment_versions (
  version_id    TEXT PRIMARY KEY,
  attachment_id TEXT NOT NULL REFERENCES attachments,
  parent_id     TEXT UNIQUE REFERENCES attachment_versions,
  name          TEXT NOT NULL,
  media_type    TEXT NOT NULL,
  blob_sha256   TEXT,
  note          TEXT,
  write_id      TEXT NOT NULL REFERENCES writes
) STRICT;
CREATE INDEX attachment_versions_by_blob ON attachment_versions(blob_sha256);

CREATE TABLE todos (
  todo_id       TEXT PRIMARY KEY,
  scope         TEXT NOT NULL REFERENCES scopes,
  created_write TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE todo_versions (
  version_id TEXT PRIMARY KEY,
  todo_id    TEXT NOT NULL REFERENCES todos,
  parent_id  TEXT UNIQUE REFERENCES todo_versions,
  title      TEXT NOT NULL,
  notes      TEXT,
  state      TEXT NOT NULL CHECK (state IN ('open','done','dropped')),
  position   TEXT NOT NULL,
  write_id   TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE pucks (
  puck_id       TEXT PRIMARY KEY,
  scope         TEXT NOT NULL REFERENCES scopes,
  created_write TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE puck_versions (
  version_id TEXT PRIMARY KEY,
  puck_id    TEXT NOT NULL REFERENCES pucks,
  parent_id  TEXT UNIQUE REFERENCES puck_versions,
  title      TEXT NOT NULL,
  archived   INTEGER NOT NULL,
  write_id   TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE puck_blocks (
  block_id      TEXT PRIMARY KEY,
  puck_id       TEXT NOT NULL REFERENCES pucks,
  type          TEXT NOT NULL CHECK (type IN ('html','board','record','todos')),
  created_write TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE block_versions (
  version_id TEXT PRIMARY KEY,
  block_id   TEXT NOT NULL REFERENCES puck_blocks,
  parent_id  TEXT UNIQUE REFERENCES block_versions,
  position   TEXT NOT NULL,
  html       TEXT,
  record_id  TEXT REFERENCES records,
  removed    INTEGER NOT NULL,
  seq        INTEGER NOT NULL,
  write_id   TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE puck_sequences (
  puck_id TEXT PRIMARY KEY REFERENCES pucks,
  seq     INTEGER NOT NULL
) STRICT;

CREATE TABLE puck_refs (
  revision_id TEXT NOT NULL REFERENCES revisions,
  puck_id     TEXT NOT NULL REFERENCES pucks,
  block_id    TEXT REFERENCES puck_blocks,
  PRIMARY KEY (revision_id, puck_id)
) STRICT;

CREATE TABLE board_elements (
  block_id      TEXT NOT NULL REFERENCES puck_blocks,
  element_id    TEXT NOT NULL,
  version       INTEGER NOT NULL,
  version_nonce INTEGER NOT NULL,
  is_deleted    INTEGER NOT NULL,
  element       TEXT NOT NULL,
  seq           INTEGER NOT NULL,
  PRIMARY KEY (block_id, element_id)
) STRICT;

CREATE TABLE board_changes (
  block_id   TEXT NOT NULL REFERENCES puck_blocks,
  seq        INTEGER NOT NULL,
  element_id TEXT NOT NULL,
  version    INTEGER NOT NULL,
  element    TEXT NOT NULL,
  write_id   TEXT NOT NULL REFERENCES writes,
  PRIMARY KEY (block_id, seq, element_id)
) STRICT;

CREATE TABLE board_files (
  block_id    TEXT NOT NULL REFERENCES puck_blocks,
  file_id     TEXT NOT NULL,
  blob_sha256 TEXT NOT NULL,
  PRIMARY KEY (block_id, file_id)
) STRICT;
CREATE INDEX board_files_by_blob ON board_files(blob_sha256);

CREATE TABLE chaincodes (
  chaincode_id  TEXT PRIMARY KEY,
  kind          TEXT NOT NULL CHECK (kind IN ('page','file','pdf','image','bookmark')),
  title         TEXT NOT NULL,
  origin_url    TEXT,
  origin        TEXT NOT NULL CHECK (origin IN ('fetched','supplied','imported')),
  media_type    TEXT,
  blob_sha256   TEXT,
  created_write TEXT NOT NULL REFERENCES writes
) STRICT;
CREATE INDEX chaincodes_by_content ON chaincodes(blob_sha256);

CREATE TABLE chaincode_text (
  chaincode_id TEXT PRIMARY KEY REFERENCES chaincodes,
  text         TEXT NOT NULL
) STRICT;

CREATE TABLE chaincode_captures (
  capture_id   TEXT PRIMARY KEY,
  chaincode_id TEXT NOT NULL REFERENCES chaincodes,
  url          TEXT,
  final_url    TEXT,
  http_status  INTEGER,
  write_id     TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE chaincode_removals (
  chaincode_id TEXT PRIMARY KEY REFERENCES chaincodes,
  reason       TEXT NOT NULL,
  proposal_id  TEXT REFERENCES proposals,
  write_id     TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE citations (
  citation_id      TEXT PRIMARY KEY,
  chaincode_id     TEXT NOT NULL REFERENCES chaincodes,
  revision_id      TEXT REFERENCES revisions,
  block_version_id TEXT REFERENCES block_versions,
  locator          TEXT NOT NULL,
  quote            TEXT,
  write_id         TEXT NOT NULL REFERENCES writes,
  CHECK ((revision_id IS NULL) <> (block_version_id IS NULL))
) STRICT;

CREATE TABLE adoption_sources (
  source_id    TEXT PRIMARY KEY,
  name         TEXT NOT NULL,
  description  TEXT NOT NULL,
  adapter      TEXT NOT NULL CHECK (adapter IN ('signet2','git','folder','push')),
  mode         TEXT NOT NULL CHECK (mode IN ('canon','legacy')),
  locator      TEXT,
  branch       TEXT,
  expected_signet_id TEXT,
  pin_algorithm TEXT CHECK (pin_algorithm IN ('git-sha1','git-sha256','sha256')),
  pin          TEXT,
  in_context   INTEGER NOT NULL,
  state        TEXT NOT NULL CHECK (state IN ('active','paused','removed')),
  created_write TEXT NOT NULL REFERENCES writes,
  updated_write TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE adopted_items (
  item_id        TEXT PRIMARY KEY,
  source_id      TEXT NOT NULL REFERENCES adoption_sources,
  external_id    TEXT NOT NULL,
  kind           TEXT NOT NULL,
  title          TEXT NOT NULL,
  body           TEXT NOT NULL,
  source_scope   TEXT,
  original_author TEXT,
  original_at    INTEGER,
  locator        TEXT,
  content_sha256 TEXT NOT NULL,
  generation     INTEGER NOT NULL,
  write_id       TEXT NOT NULL REFERENCES writes,
  UNIQUE (source_id, external_id)
) STRICT;

CREATE TABLE adoption_source_revisions (
  revision_id    TEXT PRIMARY KEY,
  source_id      TEXT NOT NULL REFERENCES adoption_sources,
  schema_version INTEGER NOT NULL,
  name           TEXT NOT NULL,
  description    TEXT NOT NULL,
  mode           TEXT,
  branch         TEXT,
  source_signet_id TEXT,
  source_kind    TEXT,
  locator        TEXT,
  pin_algorithm  TEXT,
  pin            TEXT,
  state          TEXT NOT NULL,
  change_reason  TEXT NOT NULL,
  write_id       TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE TABLE adoption_source_revision_parents (
  revision_id TEXT NOT NULL REFERENCES adoption_source_revisions,
  parent_id   TEXT NOT NULL REFERENCES adoption_source_revisions,
  PRIMARY KEY (revision_id, parent_id)
) STRICT;

CREATE TABLE adoption_runs (
  run_id      TEXT PRIMARY KEY,
  source_id   TEXT NOT NULL REFERENCES adoption_sources,
  kind        TEXT NOT NULL CHECK (kind IN ('batch','full-replace')),
  generation  INTEGER,
  started_at  INTEGER NOT NULL,
  finished_at INTEGER,
  state       TEXT NOT NULL CHECK (state IN ('running','done','failed','aborted')),
  counts      TEXT,
  error       TEXT
) STRICT;

CREATE TABLE droid_jobs (
  job_id      TEXT PRIMARY KEY,
  type        TEXT NOT NULL,
  scope       TEXT REFERENCES scopes,
  inputs      TEXT NOT NULL,
  state       TEXT NOT NULL CHECK (state IN ('queued','leased','done','failed','expired')),
  leased_by   TEXT,
  lease_count INTEGER NOT NULL,
  lease_until INTEGER,
  created_at  INTEGER NOT NULL,
  finished_at INTEGER,
  outcome     TEXT
) STRICT;

CREATE TABLE proposals (
  proposal_id   TEXT PRIMARY KEY,
  job_id        TEXT REFERENCES droid_jobs,
  scope         TEXT REFERENCES scopes,
  action        TEXT NOT NULL,
  rationale     TEXT NOT NULL,
  state         TEXT NOT NULL CHECK (state IN ('open','accepted','declined','lapsed')),
  created_write TEXT NOT NULL REFERENCES writes,
  decided_write TEXT REFERENCES writes
) STRICT;

CREATE TABLE context_labels (
  owner_id TEXT NOT NULL,
  chunk    INTEGER NOT NULL,
  label    TEXT NOT NULL,
  write_id TEXT NOT NULL REFERENCES writes,
  PRIMARY KEY (owner_id, chunk, write_id)
) STRICT;

CREATE TABLE probe_questions (
  probe_id      TEXT PRIMARY KEY,
  record_id     TEXT REFERENCES records,
  question      TEXT NOT NULL,
  write_id      TEXT NOT NULL REFERENCES writes,
  retired_write TEXT REFERENCES writes
) STRICT;

CREATE TABLE requests (
  request_key TEXT PRIMARY KEY,
  tool        TEXT NOT NULL,
  digest      TEXT NOT NULL,
  result      TEXT NOT NULL,
  at          INTEGER NOT NULL
) STRICT;

CREATE TABLE item_ids (
  id   TEXT NOT NULL,
  type TEXT NOT NULL,
  PRIMARY KEY (id, type)
) STRICT;

CREATE TABLE search_items (
  item_id      TEXT PRIMARY KEY,
  owner_id     TEXT NOT NULL,
  class        TEXT NOT NULL CHECK (class IN ('record','journal','adopted','puck','attachment','chaincode','todo')),
  scope        TEXT,
  kind         TEXT,
  chunk        INTEGER NOT NULL,
  heading_path TEXT,
  label        TEXT,
  summary      TEXT NOT NULL,
  body         TEXT NOT NULL,
  identifiers  TEXT NOT NULL
) STRICT;
CREATE VIRTUAL TABLE search_fts USING fts5(
  summary, body, identifiers, label,
  content='search_items', content_rowid='rowid',
  tokenize='porter unicode61'
);

CREATE TABLE embeddings (
  item_id        TEXT NOT NULL,
  model_version  TEXT NOT NULL,
  content_sha256 TEXT NOT NULL,
  vector         BLOB NOT NULL,
  PRIMARY KEY (item_id, model_version)
) STRICT;

CREATE TABLE embed_queue (
  item_id       TEXT NOT NULL,
  model_version TEXT NOT NULL,
  priority      INTEGER NOT NULL,
  enqueued_at   INTEGER NOT NULL,
  PRIMARY KEY (item_id, model_version)
) STRICT;

CREATE TABLE migrations (
  migration_id  TEXT PRIMARY KEY,
  from_format   INTEGER NOT NULL,
  source_commit TEXT NOT NULL,
  at            INTEGER NOT NULL,
  state         TEXT NOT NULL CHECK (state IN ('running','verified','failed')),
  receipt       TEXT
) STRICT;

CREATE TABLE import_files (
  migration_id TEXT NOT NULL REFERENCES migrations,
  path         TEXT NOT NULL,
  sha256       TEXT NOT NULL,
  bytes        BLOB NOT NULL,
  PRIMARY KEY (migration_id, path)
) STRICT;
`

// historyTablesV1 are step 1's history tables, which accept INSERT only: a
// trigger raises on UPDATE and DELETE. blobs, chaincode_text and
// probe_questions are history tables with one narrow, database-enforced
// exception each (see their triggers below). Step 1 reads this list, so it
// never changes; step 7 drops todos and todo_versions (#366).
var historyTablesV1 = []string{
	"signet_meta", "devices", "writes", "scopes", "bounty_labels", "bounty_label_parents",
	"records", "revisions", "revision_parents", "evidence_sources", "revision_sources",
	"visibility_events", "visibility_event_parents", "visibility_event_observed", "revision_visibility_refs",
	"record_moves", "record_move_parents", "record_move_observed", "journal_entries",
	"attachments", "attachment_versions", "todos", "todo_versions",
	"pucks", "puck_versions", "puck_blocks", "block_versions", "puck_refs", "board_changes", "board_files",
	"chaincodes", "chaincode_captures", "chaincode_removals", "citations",
	"adoption_source_revisions", "adoption_source_revision_parents",
	"context_labels", "import_files",
}

// nowNanos is SQLite's own clock in Unix nanoseconds.
const nowNanos = `CAST(unixepoch('subsec') * 1000000000 AS INTEGER)`

// blobSweepAge is how long a blob must stay unreferenced before the sweep
// may delete it: 30 days, in nanoseconds.
const blobSweepAge = int64(30 * 24 * 60 * 60 * 1_000_000_000)

// liveBlob is true while anything that can name a blob does: an attachment
// version, a chain code without a removal, or a board file used by an
// element that isn't a tombstone. It is the single definition the sweep and
// the delete trigger share.
func liveBlob(hash string) string {
	return fmt.Sprintf(`(EXISTS (SELECT 1 FROM attachment_versions a WHERE a.blob_sha256 = %[1]s)
 OR EXISTS (SELECT 1 FROM chaincodes c WHERE c.blob_sha256 = %[1]s
   AND NOT EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id))
 OR EXISTS (SELECT 1 FROM board_files f JOIN board_elements e
   ON e.block_id = f.block_id AND e.is_deleted = 0 AND %[2]s = f.file_id
   WHERE f.blob_sha256 = %[1]s))`, hash, elementFileID("e"))
}

// elementFileID is a board element's Excalidraw fileId, or NULL when the
// mirror row isn't valid JSON, so one bad row can't block every sweep.
func elementFileID(e string) string {
	return fmt.Sprintf("(CASE WHEN json_valid(%[1]s.element) THEN json_extract(%[1]s.element, '$.fileId') END)", e)
}

// appendOnlyTrigger is a history table's trigger refusing an UPDATE or a
// DELETE (event "update" or "delete"), as step 1 creates it.
func appendOnlyTrigger(table, event string) string {
	return fmt.Sprintf("CREATE TRIGGER %[1]s_no_%[2]s BEFORE %[3]s ON %[1]s BEGIN SELECT RAISE(ABORT, '%[1]s is append-only'); END;\n",
		table, event, strings.ToUpper(event))
}

// blobsSweepOnly is the trigger that lets the sweep alone delete a blob,
// and only one unreferenced for 30 days, with live as its liveness test.
func blobsSweepOnly(live string) string {
	return fmt.Sprintf(`CREATE TRIGGER blobs_sweep_only BEFORE DELETE ON blobs
WHEN %s OR NOT EXISTS (SELECT 1 FROM blob_unreferenced u WHERE u.sha256 = OLD.sha256 AND u.since <= %s - %d)
BEGIN SELECT RAISE(ABORT, 'blobs: only a blob unreferenced for 30 days may be deleted'); END;
`, live, nowNanos, blobSweepAge)
}

func triggersV1() string {
	var b strings.Builder
	for _, t := range historyTablesV1 {
		b.WriteString(appendOnlyTrigger(t, "update"))
		b.WriteString(appendOnlyTrigger(t, "delete"))
	}
	// blobs: never updated; deleted only when dead for more than 30 days
	// by SQLite's clock. The sweep is the only code that deletes.
	b.WriteString("CREATE TRIGGER blobs_no_update BEFORE UPDATE ON blobs BEGIN SELECT RAISE(ABORT, 'blobs is append-only'); END;\n")
	b.WriteString(blobsSweepOnly(liveBlob("OLD.sha256")))
	// A blob that becomes live again loses its unreferenced mark at once, in
	// the database, so a sweep can't act on a mark older than the blob's
	// last use. Storing the bytes again also clears it.
	b.WriteString(`CREATE TRIGGER blobs_clear_mark AFTER INSERT ON blobs
BEGIN DELETE FROM blob_unreferenced WHERE sha256 = NEW.sha256; END;
CREATE TRIGGER attachment_versions_clear_mark AFTER INSERT ON attachment_versions WHEN NEW.blob_sha256 IS NOT NULL
BEGIN DELETE FROM blob_unreferenced WHERE sha256 = NEW.blob_sha256; END;
CREATE TRIGGER chaincodes_clear_mark AFTER INSERT ON chaincodes WHEN NEW.blob_sha256 IS NOT NULL
BEGIN DELETE FROM blob_unreferenced WHERE sha256 = NEW.blob_sha256; END;
CREATE TRIGGER board_files_clear_mark AFTER INSERT ON board_files
BEGIN DELETE FROM blob_unreferenced WHERE sha256 = NEW.blob_sha256; END;
`)
	for _, event := range []string{"INSERT", "UPDATE"} {
		fmt.Fprintf(&b, `CREATE TRIGGER board_elements_clear_mark_%[1]s AFTER %[1]s ON board_elements WHEN NEW.is_deleted = 0
BEGIN DELETE FROM blob_unreferenced WHERE sha256 IN
  (SELECT f.blob_sha256 FROM board_files f WHERE f.block_id = NEW.block_id AND f.file_id = %[2]s); END;
`, strings.ToLower(event), elementFileID("NEW"))
	}
	// chaincode_text: never updated; deleted only by a removal, whose row
	// the removal's transaction inserts first.
	b.WriteString(`CREATE TRIGGER chaincode_text_no_update BEFORE UPDATE ON chaincode_text BEGIN SELECT RAISE(ABORT, 'chaincode_text is append-only'); END;
CREATE TRIGGER chaincode_text_removal_only BEFORE DELETE ON chaincode_text
WHEN NOT EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = OLD.chaincode_id)
BEGIN SELECT RAISE(ABORT, 'chaincode_text: only a removed chain code loses its text'); END;
`)
	// probe_questions: never deleted; the one update sets retired_write once.
	b.WriteString(`CREATE TRIGGER probe_questions_no_delete BEFORE DELETE ON probe_questions BEGIN SELECT RAISE(ABORT, 'probe_questions is append-only'); END;
CREATE TRIGGER probe_questions_retire_only BEFORE UPDATE ON probe_questions
WHEN NOT (OLD.retired_write IS NULL AND NEW.retired_write IS NOT NULL
  AND NEW.probe_id IS OLD.probe_id AND NEW.record_id IS OLD.record_id
  AND NEW.question IS OLD.question AND NEW.write_id IS OLD.write_id)
BEGIN SELECT RAISE(ABORT, 'probe_questions: only retiring a probe changes it'); END;
`)
	// requests: pruned after 30 days, never rewritten.
	b.WriteString("CREATE TRIGGER requests_no_update BEFORE UPDATE ON requests BEGIN SELECT RAISE(ABORT, 'requests are never rewritten'); END;\n")
	// blob_unreferenced: a mark is set once, never moved, and never dated in
	// the future (beyond a second: SQLite's clock has millisecond precision), so a write can't make a fresh mark look old by moving it.
	// The sweep's age rule still trusts the date a mark is inserted with.
	fmt.Fprintf(&b, `CREATE TRIGGER blob_unreferenced_no_update BEFORE UPDATE ON blob_unreferenced BEGIN SELECT RAISE(ABORT, 'blob_unreferenced marks are never moved'); END;
CREATE TRIGGER blob_unreferenced_not_future BEFORE INSERT ON blob_unreferenced WHEN NEW.since > %s + 1000000000
BEGIN SELECT RAISE(ABORT, 'blob_unreferenced: a mark cannot be dated in the future'); END;
`, nowNanos)
	return b.String()
}

// HistoryTables lists every history table of the current schema: step
// 1's append-only ones less the to-do tables step 7 drops, the three with
// one database-enforced exception each, attachment_text, which step 5
// adds with its own triggers, step 9's link tables, step 10's hides and
// step 12's element refs.
func HistoryTables() []string {
	var out []string
	for _, t := range historyTablesV1 {
		if !slices.Contains(droppedTodoTables, t) {
			out = append(out, t)
		}
	}
	out = append(append(out, "blobs", "chaincode_text", "probe_questions", "attachment_text"), linkTables...)
	return append(append(out, hideTables...), refElementTables...)
}

// guardedTablesV1 refuse an INSERT whose key already exists, whatever the
// connection's settings: a REPLACE would otherwise delete the old row
// without firing DELETE triggers unless recursive triggers are on, and
// requests allows deletes for pruning. These are the tables schema step 1
// guards; a later step guards its own (attachment_text in step 5).
func guardedTablesV1() []string {
	return append(append([]string{}, historyTablesV1...), "blobs", "chaincode_text", "probe_questions", "requests")
}

// schemaV1 creates the tables, then the key guards, then the other
// triggers.
func schemaV1(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, tablesV1); err != nil {
		return err
	}
	for _, table := range guardedTablesV1() {
		if err := AddKeyGuard(ctx, tx, table); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, triggersV1())
	return err
}

// schemaV2 indexes the columns a single write reads by, so a write's cost
// doesn't grow with the signet (#301): one record's history by record_id,
// the records a write touched by write_id, and a record's search entries by
// owner_id. Indexes hold no data of their own.
func schemaV2(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
CREATE INDEX revisions_by_record ON revisions(record_id);
CREATE INDEX revisions_by_write ON revisions(write_id);
CREATE INDEX visibility_events_by_record ON visibility_events(record_id);
CREATE INDEX visibility_events_by_write ON visibility_events(write_id);
CREATE INDEX record_moves_by_record ON record_moves(record_id);
CREATE INDEX record_moves_by_write ON record_moves(write_id);
CREATE INDEX search_items_by_owner ON search_items(owner_id);
`)
	return err
}

// schemaV3 indexes the columns a puck save and a puck read join by, so
// their cost doesn't grow with the signet's pucks (#312 PR 3 review): a
// puck's versions, blocks and takeaways by puck_id, a block's versions by
// block_id, a bounty's pucks and to-dos by scope, and a to-do's versions
// by todo_id (the puck page's to-do block, #312 PR 4).
func schemaV3(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
CREATE INDEX puck_versions_by_puck ON puck_versions(puck_id);
CREATE INDEX puck_blocks_by_puck ON puck_blocks(puck_id);
CREATE INDEX block_versions_by_block ON block_versions(block_id);
CREATE INDEX puck_refs_by_puck ON puck_refs(puck_id);
CREATE INDEX pucks_by_scope ON pucks(scope);
CREATE INDEX todos_by_scope ON todos(scope);
CREATE INDEX todo_versions_by_todo ON todo_versions(todo_id);
`)
	return err
}

// schemaOriginIndexes (step 4) indexes what foundling promotion looks up,
// so its cost doesn't grow with the signet (#320): the sources whose stored
// external origin has a content hash, and the revisions that cite a source.
// The origin index covers only valid JSON, so a malformed origin can't fail
// an insert or the upgrade; the database check still refuses such a row.
// The step is permanent: the indexes outlive the 2.x foundling tools until
// a later step drops them.
func schemaOriginIndexes(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
CREATE INDEX evidence_sources_by_origin_content ON evidence_sources(json_extract(external_origin, '$.content_sha256')) WHERE json_valid(external_origin);
CREATE INDEX revision_sources_by_source ON revision_sources(source_ref);
`)
	return err
}

// schemaAttachments (#330 PR 2) adds attachment_text, the extracted text
// of an attachment's content, stored once per attachment and blob: the
// version that first stored those bytes writes it, and a rename, a note
// change or a return to earlier bytes reads the same row. Search is
// derived from it, never re-extracted. It also indexes the columns
// attachment, chain-code and citation reads join by.
func schemaAttachments(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
CREATE TABLE attachment_text (
  attachment_id TEXT NOT NULL REFERENCES attachments,
  blob_sha256   TEXT NOT NULL,
  version_id    TEXT NOT NULL REFERENCES attachment_versions,
  text          TEXT NOT NULL,
  PRIMARY KEY (attachment_id, blob_sha256)
) STRICT;
CREATE TRIGGER attachment_text_no_update BEFORE UPDATE ON attachment_text BEGIN SELECT RAISE(ABORT, 'attachment_text is append-only'); END;
CREATE TRIGGER attachment_text_no_delete BEFORE DELETE ON attachment_text BEGIN SELECT RAISE(ABORT, 'attachment_text is append-only'); END;
CREATE INDEX attachments_by_scope ON attachments(scope);
CREATE INDEX attachment_versions_by_attachment ON attachment_versions(attachment_id);
CREATE INDEX chaincodes_by_origin_url ON chaincodes(origin_url);
CREATE INDEX chaincode_captures_by_chaincode ON chaincode_captures(chaincode_id);
CREATE INDEX chaincode_captures_by_url ON chaincode_captures(url);
CREATE INDEX citations_by_chaincode ON citations(chaincode_id);
CREATE INDEX citations_by_revision ON citations(revision_id);
CREATE INDEX citations_by_block_version ON citations(block_version_id);
`); err != nil {
		return err
	}
	return AddKeyGuard(ctx, tx, "attachment_text")
}

// schemaAdoption (#349 PR 1) indexes adoption_runs by source and start
// time: a run's generation, a source's last sync and the run log's pruning
// read one source's runs (08-adopting-foundlings.md).
func schemaAdoption(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "CREATE INDEX adoption_runs_by_source ON adoption_runs(source_id, started_at)")
	return err
}

// schemaBoardChangesByElement (step 8, #357) indexes a board's change log
// by element, so reading an element as it stood at an agent's base_seq
// seeks its last change there instead of walking the board's history.
func schemaBoardChangesByElement(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "CREATE INDEX board_changes_by_element ON board_changes(block_id, element_id, seq)")
	return err
}

// linkTables are the history tables step 9 adds (#392).
var linkTables = []string{"record_links", "link_events"}

// schemaRecordLinks (step 9, #392) adds typed links between records, as
// history: record_links names a link from one record to another, and
// link_events withdraws or restores it, one chain per link (parent_id
// names the link's previous event; one server writes, so no link has two
// heads). A link names records, not revisions, so it outlives corrections
// of either end. The type has no CHECK: the code and the database check
// hold the five types, so a sixth is a code change rather than a rebuild
// of a guarded history table. The first two indexes order a record's
// outgoing links and backlinks by link_id, for get's cursor; the third
// finds a link equal to a new one.
func schemaRecordLinks(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
CREATE TABLE record_links (
  link_id     TEXT PRIMARY KEY,
  from_record TEXT NOT NULL REFERENCES records,
  to_record   TEXT NOT NULL REFERENCES records,
  type        TEXT NOT NULL,
  note        TEXT,
  write_id    TEXT NOT NULL REFERENCES writes,
  created_at  INTEGER NOT NULL,
  CHECK (from_record <> to_record)
) STRICT;
CREATE TABLE link_events (
  event_id  TEXT PRIMARY KEY,
  link_id   TEXT NOT NULL REFERENCES record_links,
  parent_id TEXT UNIQUE REFERENCES link_events,
  action    TEXT NOT NULL CHECK (action IN ('withdraw','restore')),
  reason    TEXT NOT NULL,
  write_id  TEXT NOT NULL REFERENCES writes
) STRICT;
CREATE INDEX record_links_by_from ON record_links(from_record, link_id);
CREATE INDEX record_links_by_to ON record_links(to_record, link_id);
CREATE INDEX record_links_by_pair ON record_links(from_record, to_record, type);
CREATE INDEX link_events_by_link ON link_events(link_id);
`); err != nil {
		return err
	}
	for _, t := range linkTables {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER %[1]s_no_update BEFORE UPDATE ON %[1]s BEGIN SELECT RAISE(ABORT, '%[1]s is append-only'); END;
CREATE TRIGGER %[1]s_no_delete BEFORE DELETE ON %[1]s BEGIN SELECT RAISE(ABORT, '%[1]s is append-only'); END;`, t)); err != nil {
			return err
		}
		if err := AddKeyGuard(ctx, tx, t); err != nil {
			return err
		}
	}
	return nil
}

// hideTables are the history tables step 10 adds (#415).
var hideTables = []string{"chaincode_hides"}

// schemaChaincodeHides (step 10, #415) adds chain-code hides, as history:
// the droid's organisation-audit hides an uncited chain code instead of
// removing it, so its text and snapshot stay and a revert unhides it.
// chaincode_hides is one chain of events per chain code (parent_id names
// the previous one); a chain code is hidden while its newest event is a
// hide. Nothing here deletes text: a hide writes no chaincode_removals
// row, so the text and blob triggers treat a hidden chain code as live.
//
// It also indexes the droid's writes by job and by time (partial: only
// writes with a job ID), and the write ID of every table a droid job
// writes to that had no such index, so revert by job and the changes
// listing read only the job's rows.
func schemaChaincodeHides(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
CREATE TABLE chaincode_hides (
  event_id     TEXT PRIMARY KEY,
  chaincode_id TEXT NOT NULL REFERENCES chaincodes,
  parent_id    TEXT UNIQUE REFERENCES chaincode_hides,
  action       TEXT NOT NULL CHECK (action IN ('hide','unhide')),
  reason       TEXT NOT NULL,
  write_id     TEXT NOT NULL REFERENCES writes
) STRICT;
CREATE INDEX chaincode_hides_by_chaincode ON chaincode_hides(chaincode_id);
CREATE INDEX chaincode_hides_by_write ON chaincode_hides(write_id);
CREATE INDEX writes_by_job ON writes(job_id) WHERE job_id IS NOT NULL;
CREATE INDEX writes_by_droid_time ON writes(at) WHERE job_id IS NOT NULL;
CREATE INDEX bounty_labels_by_write ON bounty_labels(write_id);
CREATE INDEX record_links_by_write ON record_links(write_id);
CREATE INDEX link_events_by_write ON link_events(write_id);
CREATE INDEX context_labels_by_write ON context_labels(write_id);
CREATE INDEX probe_questions_by_write ON probe_questions(write_id);
CREATE INDEX journal_entries_by_write ON journal_entries(write_id);
`); err != nil {
		return err
	}
	for _, t := range hideTables {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER %[1]s_no_update BEFORE UPDATE ON %[1]s BEGIN SELECT RAISE(ABORT, '%[1]s is append-only'); END;
CREATE TRIGGER %[1]s_no_delete BEFORE DELETE ON %[1]s BEGIN SELECT RAISE(ABORT, '%[1]s is append-only'); END;`, t)); err != nil {
			return err
		}
		if err := AddKeyGuard(ctx, tx, t); err != nil {
			return err
		}
	}
	return nil
}

// refElementTables are the history tables step 12 adds (#419).
var refElementTables = []string{"puck_ref_elements"}

// schemaFramesAndRefs (#419, step 12) adds puck_ref_elements, the board
// element (a frame or any element) a takeaway came from, beside its
// puck_refs row, which is guarded history and an import checks by its
// exact columns; and board_text_dirty, derived, the boards whose text
// changed since their search pieces were built: upkeep rebuilds them once
// their edits settle (BoardTextSettle in internal/searchindex). Every
// board starts marked: step 11 dropped the html pieces, and an unmarked
// board without pieces would make the next index check rebuild the whole
// index rather than the boards.
func schemaFramesAndRefs(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
CREATE TABLE puck_ref_elements (
  revision_id TEXT NOT NULL REFERENCES revisions,
  puck_id     TEXT NOT NULL REFERENCES pucks,
  element_id  TEXT NOT NULL,
  PRIMARY KEY (revision_id, puck_id),
  FOREIGN KEY (revision_id, puck_id) REFERENCES puck_refs (revision_id, puck_id)
) STRICT;
CREATE TABLE board_text_dirty (
  block_id TEXT PRIMARY KEY REFERENCES puck_blocks,
  since    INTEGER NOT NULL
) STRICT;
CREATE INDEX board_text_dirty_by_since ON board_text_dirty(since);
INSERT INTO board_text_dirty (block_id, since) SELECT block_id, 0 FROM puck_blocks WHERE type = 'board';
`); err != nil {
		return err
	}
	for _, t := range refElementTables {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER %[1]s_no_update BEFORE UPDATE ON %[1]s BEGIN SELECT RAISE(ABORT, '%[1]s is append-only'); END;
CREATE TRIGGER %[1]s_no_delete BEFORE DELETE ON %[1]s BEGIN SELECT RAISE(ABORT, '%[1]s is append-only'); END;`, t)); err != nil {
			return err
		}
		if err := AddKeyGuard(ctx, tx, t); err != nil {
			return err
		}
	}
	return nil
}

// tablesAddedBy are the tables each schema step after 8 adds, so an
// import can take an archive from an earlier released schema (#392).
var tablesAddedBy = map[int][]string{9: linkTables, 10: hideTables, 12: append(append([]string{}, refElementTables...), "board_text_dirty")}

// TablesAddedAfter lists the tables the steps after version add: those an
// archive exported at that version can't carry.
func TablesAddedAfter(version int) []string {
	var out []string
	for n := version + 1; n <= len(Kind.Steps); n++ {
		out = append(out, tablesAddedBy[n]...)
	}
	return out
}

// droppedTodoTables are the to-do tables step 7 drops, child first.
var droppedTodoTables = []string{"todo_versions", "todos"}

// schemaDropTodos (#366) removes to-dos, which 3.0 doesn't ship. A todos
// puck block still current is retired as an owner's removal would be: a
// removal version under one system write, the puck's sequence advanced
// once, so history stays append-only. The derived to-do rows (search,
// embeddings, the embed queue, item_ids) and todo_save's stored receipts
// go (a receipt no longer decodes, so a reused request_id would fail
// rather than save), then the to-do tables' triggers, indexes and tables. The CHECK constraints that admit 'todos'
// blocks and 'todo' search rows stay: rebuilding puck_blocks or
// search_items would risk history for no change in behaviour, and a
// retired block's row still needs its type (plan.md).
func schemaDropTodos(ctx context.Context, tx *sql.Tx) error {
	if err := retireTodoBlocks(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO search_fts (search_fts, rowid, summary, body, identifiers, label)
  SELECT 'delete', rowid, summary, body, identifiers, label FROM search_items WHERE class = 'todo';
DELETE FROM embeddings WHERE item_id IN (SELECT item_id FROM search_items WHERE class = 'todo');
DELETE FROM embed_queue WHERE item_id IN (SELECT item_id FROM search_items WHERE class = 'todo');
DELETE FROM search_items WHERE class = 'todo';
DELETE FROM item_ids WHERE type = 'todo';
DELETE FROM requests WHERE tool = 'todo';
DROP INDEX todos_by_scope;
DROP INDEX todo_versions_by_todo;
`); err != nil {
		return err
	}
	for _, table := range droppedTodoTables {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DROP TRIGGER %[1]s_no_update;
DROP TRIGGER %[1]s_no_delete;
DROP TRIGGER %[1]s_no_replace;
DROP TABLE %[1]s;`, table)); err != nil {
			return err
		}
	}
	return nil
}

// retireTodoBlocks appends a removal version to every todos block whose
// current version isn't removed, recording one system write only when
// there is one.
func retireTodoBlocks(ctx context.Context, tx *sql.Tx) error {
	type live struct{ puckID, blockID, versionID, position string }
	rows, err := tx.QueryContext(ctx, `SELECT b.puck_id, b.block_id, v.version_id, v.position FROM puck_blocks b
		JOIN block_versions v ON v.block_id = b.block_id
		  AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)
		WHERE b.type = 'todos' AND v.removed = 0 ORDER BY b.puck_id, b.block_id`)
	if err != nil {
		return err
	}
	var blocks []live
	for rows.Next() {
		var l live
		if err := rows.Scan(&l.puckID, &l.blockID, &l.versionID, &l.position); err != nil {
			rows.Close()
			return err
		}
		blocks = append(blocks, l)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(blocks) == 0 {
		return err
	}
	var device string
	if err := tx.QueryRowContext(ctx, "SELECT value FROM signet_meta WHERE key = 'server_device_id'").Scan(&device); err != nil {
		return fmt.Errorf("server_device_id: %w", err)
	}
	writeID := NewID("wr")
	if _, err := tx.ExecContext(ctx, "INSERT INTO writes (write_id, at, device_id, actor, via) VALUES (?, ?, ?, ?, ?)",
		writeID, time.Now().UnixNano(), device, SystemActor, string(ViaSystem)); err != nil {
		return err
	}
	seq := map[string]int64{}
	for _, b := range blocks {
		if _, ok := seq[b.puckID]; !ok {
			if _, err := tx.ExecContext(ctx, "UPDATE puck_sequences SET seq = seq + 1 WHERE puck_id = ?", b.puckID); err != nil {
				return err
			}
			var n int64
			if err := tx.QueryRowContext(ctx, "SELECT seq FROM puck_sequences WHERE puck_id = ?", b.puckID).Scan(&n); err != nil {
				return err
			}
			seq[b.puckID] = n
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO block_versions (version_id, block_id, parent_id, position, html, record_id, removed, seq, write_id)
			VALUES (?, ?, ?, ?, NULL, NULL, 1, ?, ?)`, NewID("bv"), b.blockID, b.versionID, b.position, seq[b.puckID], writeID); err != nil {
			return err
		}
	}
	return nil
}

// AddKeyGuard gives a table the BEFORE INSERT trigger that refuses a row
// whose primary key, any UNIQUE key or rowid already exists. It reads the
// keys from the table as created, so it covers every one. A schema step
// that adds a history table must call it (docs/repository.md); a guarded
// table then refuses REPLACE, INSERT OR IGNORE and ON CONFLICT DO NOTHING
// alike, so writers skip an existing row with INSERT ... SELECT ... WHERE
// NOT EXISTS instead.
func AddKeyGuard(ctx context.Context, tx *sql.Tx, table string) error {
	keys, err := tableKeys(ctx, tx, table)
	if err != nil {
		return err
	}
	conds := []string{"EXISTS (SELECT 1 FROM " + table + " WHERE rowid = NEW.rowid)"}
	for _, cols := range keys {
		match := make([]string, len(cols))
		for i, c := range cols {
			match[i] = c + " = NEW." + c
		}
		conds = append(conds, "EXISTS (SELECT 1 FROM "+table+" WHERE "+strings.Join(match, " AND ")+")")
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf("CREATE TRIGGER %[1]s_no_replace BEFORE INSERT ON %[1]s WHEN %[2]s BEGIN SELECT RAISE(ABORT, '%[1]s: a stored row is never replaced'); END;",
		table, strings.Join(conds, " OR ")))
	return err
}

// tableKeys lists a table's primary key and each UNIQUE key, as columns.
func tableKeys(ctx context.Context, tx *sql.Tx, table string) ([][]string, error) {
	var keys [][]string
	var pk []string
	rows, err := tx.QueryContext(ctx, "SELECT name FROM pragma_table_info(?) WHERE pk > 0 ORDER BY pk", table)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return nil, err
		}
		pk = append(pk, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(pk) == 0 {
		return nil, fmt.Errorf("%s has no primary key", table)
	}
	keys = append(keys, pk)
	var unique []string
	rows, err = tx.QueryContext(ctx, "SELECT name FROM pragma_index_list(?) WHERE \"unique\" AND origin = 'u'", table)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		unique = append(unique, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for _, index := range unique {
		var cols []string
		rows, err := tx.QueryContext(ctx, "SELECT name FROM pragma_index_info(?) ORDER BY seqno", index)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				rows.Close()
				return nil, err
			}
			cols = append(cols, c)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		keys = append(keys, cols)
	}
	return keys, nil
}
