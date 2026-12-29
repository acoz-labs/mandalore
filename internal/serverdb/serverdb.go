// Package serverdb is the 3.0 server state store, server.db: OAuth,
// installations, passkeys, sessions, observations, backup state, health and
// the upkeep schedule (docs/design/3.0/04-server-state.md). It is never part
// of a signet export.
package serverdb

import (
	"context"
	"strings"

	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// ApplicationID marks a server.db ("MSRV").
const ApplicationID int32 = 0x4d535256

// sha256Hex constrains a column to a lowercase hex SHA-256, so a raw
// token, cookie or link secret can't be stored where its hash belongs. It
// tells them apart by shape only: secrets are 43-character base64url
// (secret() in internal/server/oauth_store.go). A secret format of 64 hex
// digits would pass this check; serverdb's tests pin the dependency.
func sha256Hex(column string) string {
	return "CHECK (length(" + column + ") = 64 AND " + column + " NOT GLOB '*[^0-9a-f]*')"
}

var tablesV1 = strings.NewReplacer(
	"{link_hash}", sha256Hex("link_hash"),
	"{session_hash}", sha256Hex("session_hash"),
	"{csrf_hash}", sha256Hex("csrf_hash"),
	"{token_hash}", sha256Hex("token_hash"),
).Replace(`
CREATE TABLE owner (
  id      INTEGER PRIMARY KEY CHECK (id = 1),
  user_id BLOB NOT NULL
) STRICT;

CREATE TABLE passkeys (
  credential_id BLOB PRIMARY KEY,
  credential    TEXT NOT NULL,
  enrolled_at   INTEGER
) STRICT;

CREATE TABLE owner_enrollments (
  link_hash  TEXT PRIMARY KEY {link_hash},
  expires_at INTEGER NOT NULL,
  replaces   INTEGER NOT NULL
) STRICT;

CREATE TABLE owner_sessions (
  session_hash TEXT PRIMARY KEY {session_hash},
  csrf_hash    TEXT NOT NULL {csrf_hash},
  created_at   INTEGER NOT NULL,
  expires_at   INTEGER NOT NULL
) STRICT;

CREATE TABLE oauth_clients (
  client_id         TEXT PRIMARY KEY,
  name              TEXT NOT NULL,
  kind              TEXT NOT NULL,
  redirect_uris     TEXT NOT NULL,
  metadata_document INTEGER NOT NULL,
  registered_at     INTEGER NOT NULL
) STRICT;

CREATE TABLE installations (
  installation_id TEXT PRIMARY KEY,
  client_id       TEXT NOT NULL REFERENCES oauth_clients ON DELETE CASCADE,
  first_seen      INTEGER NOT NULL,
  last_used       INTEGER NOT NULL,
  label           TEXT,
  hint            TEXT,
  role            TEXT NOT NULL CHECK (role IN ('agent','droid'))
) STRICT;

CREATE TABLE grants (
  installation_id TEXT NOT NULL REFERENCES installations ON DELETE CASCADE,
  signet_slug     TEXT NOT NULL,
  scope           TEXT NOT NULL CHECK (scope IN ('read','read-write')),
  PRIMARY KEY (installation_id, signet_slug)
) STRICT;

CREATE TABLE tokens (
  token_hash      TEXT PRIMARY KEY {token_hash},
  kind            TEXT NOT NULL CHECK (kind IN ('access','refresh')),
  client_id       TEXT NOT NULL REFERENCES oauth_clients ON DELETE CASCADE,
  installation_id TEXT REFERENCES installations ON DELETE CASCADE,
  signet_slug     TEXT NOT NULL,
  family          TEXT NOT NULL,
  scope           TEXT NOT NULL,
  expires_at      INTEGER NOT NULL,
  used            INTEGER NOT NULL
) STRICT;
CREATE INDEX tokens_by_family ON tokens(family);

CREATE TABLE client_devices (
  signet_slug TEXT NOT NULL,
  device_key  TEXT NOT NULL,
  device_id   TEXT NOT NULL,
  PRIMARY KEY (signet_slug, device_key)
) STRICT;

CREATE TABLE client_observations (
  installation_id TEXT NOT NULL,
  signet_slug     TEXT NOT NULL,
  day             TEXT NOT NULL,
  tool            TEXT NOT NULL,
  event           TEXT NOT NULL,
  calls           INTEGER NOT NULL,
  errors          INTEGER NOT NULL,
  PRIMARY KEY (installation_id, signet_slug, day, tool, event)
) STRICT;

CREATE TABLE installation_fit (
  installation_id TEXT NOT NULL,
  signet_slug     TEXT NOT NULL,
  creed_version   INTEGER,
  creed_read_at   INTEGER,
  PRIMARY KEY (installation_id, signet_slug)
) STRICT;

CREATE TABLE ingest_tokens (
  token_hash  TEXT PRIMARY KEY {token_hash},
  signet_slug TEXT NOT NULL,
  source_id   TEXT NOT NULL,
  created_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE backup_state (
  stream      TEXT NOT NULL,
  destination TEXT NOT NULL,
  last_segment INTEGER,
  last_snapshot_at INTEGER,
  last_drill_at INTEGER,
  state       TEXT NOT NULL CHECK (state IN ('shipped','pending','failing')),
  PRIMARY KEY (stream, destination)
) STRICT;

CREATE TABLE health (
  signet_slug TEXT NOT NULL,
  check_name  TEXT NOT NULL,
  state       TEXT NOT NULL CHECK (state IN ('ok','warn','fail')),
  since       INTEGER NOT NULL,
  last_ok_at  INTEGER,
  message     TEXT NOT NULL,
  PRIMARY KEY (signet_slug, check_name)
) STRICT;

CREATE TABLE jobs_schedule (
  task        TEXT NOT NULL,
  signet_slug TEXT NOT NULL,
  next_run_at INTEGER NOT NULL,
  PRIMARY KEY (task, signet_slug)
) STRICT;
`)

// tablesV2 records which 2.x state file a migration imported, by its
// SHA-256, so a later signet's migration can refuse a changed file
// (docs/changes/283-sqlite-storage/plan.md, PR 3).
const tablesV2 = `
CREATE TABLE state_imports (
  source TEXT PRIMARY KEY,
  sha256 TEXT NOT NULL,
  at     INTEGER NOT NULL
) STRICT;
`

// tablesV3 is the backup's own state (#283 PR 4): each stream's
// continuity record, and each destination's progress through the stream.
const tablesV3 = `
CREATE TABLE backup_streams (
  stream      TEXT PRIMARY KEY,
  generation  TEXT NOT NULL,
  next_seq    INTEGER NOT NULL,
  prev        TEXT NOT NULL,       -- SHA-256 of the last sealed object's plaintext
  salt1       INTEGER NOT NULL,
  salt2       INTEGER NOT NULL,
  frame       INTEGER NOT NULL,    -- WAL frames sealed
  checksum1   INTEGER NOT NULL,
  checksum2   INTEGER NOT NULL,
  page_size   INTEGER NOT NULL,
  marked      INTEGER NOT NULL,    -- 1: that WAL was fully sealed and checkpointed
  updated_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE backup_progress (
  stream      TEXT NOT NULL,
  destination TEXT NOT NULL,
  generation  TEXT NOT NULL,
  last_seq    INTEGER NOT NULL,    -- -1 none yet; -2 backlog dropped, waits for a later generation
  PRIMARY KEY (stream, destination)
) STRICT;
`

// tablesV4 (#283 PR 5) counts OAuth state changes, so a server and the
// admin CLI sharing server.db reload only when the other has written.
const tablesV4 = `
CREATE TABLE oauth_meta (
  id      INTEGER PRIMARY KEY CHECK (id = 1),
  version INTEGER NOT NULL
) STRICT;
`

// tablesV5 (#368) keeps when each installation last carried out each
// Creed duty on a signet, and whether a session's first prompt carried the
// session-start block for it.
const tablesV5 = `
CREATE TABLE installation_duties (
  installation_id  TEXT NOT NULL,
  signet_slug      TEXT NOT NULL,
  duty             TEXT NOT NULL,
  seen_at          INTEGER NOT NULL,
  via_first_prompt INTEGER NOT NULL CHECK (via_first_prompt IN (0, 1)),
  PRIMARY KEY (installation_id, signet_slug, duty)
) STRICT;
`

// Kind is server.db's schema history.
var Kind = sqlstore.Kind{
	Name:          "server",
	ApplicationID: ApplicationID,
	Steps:         []sqlstore.Step{sqlstore.Exec(tablesV1), sqlstore.Exec(tablesV2), sqlstore.Exec(tablesV3), sqlstore.Exec(tablesV4), sqlstore.Exec(tablesV5)},
}

// Store is one open server.db.
type Store struct{ DB *sqlstore.DB }

// Create makes a new, empty server.db at path.
func Create(ctx context.Context, path string) (*Store, error) {
	db, err := sqlstore.Create(ctx, path, Kind, nil)
	if err != nil {
		return nil, err
	}
	return &Store{DB: db}, nil
}

// Open opens an existing server.db, upgrading an older schema forward.
func Open(ctx context.Context, path string) (*Store, error) {
	db, err := sqlstore.Open(ctx, path, Kind)
	if err != nil {
		return nil, err
	}
	return &Store{DB: db}, nil
}

// OpenWithoutUpgrade opens an existing server.db or upkeep.db as Open does,
// but refuses an older schema (sqlstore.ErrOlderSchema).
func OpenWithoutUpgrade(ctx context.Context, path string) (*Store, error) {
	db, err := sqlstore.OpenWithoutUpgrade(ctx, path, Kind)
	if err != nil {
		return nil, err
	}
	return &Store{DB: db}, nil
}

// OpenReadOnly opens an existing server.db for reading only; it changes
// nothing, and an older schema is refused rather than upgraded.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	db, err := sqlstore.OpenReadOnly(ctx, path, Kind)
	if err != nil {
		return nil, err
	}
	return &Store{DB: db}, nil
}

// OpenReport opens server.db or upkeep.db for a command that only reports
// (sqlstore.OpenReport): name is the file in messages, record the server's
// record of its files.
func OpenReport(ctx context.Context, path, name, record string) (*Store, sqlstore.Log, error) {
	db, log, err := sqlstore.OpenReport(ctx, path, Kind, sqlstore.Report{Name: name, Record: record})
	if err != nil {
		return nil, log, err
	}
	return &Store{DB: db}, log, nil
}

// Close closes the store.
func (s *Store) Close() error { return s.DB.Close() }
