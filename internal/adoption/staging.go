package adoption

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"

	"github.com/acoz-labs/mandalore/internal/memory"
	_ "modernc.org/sqlite"
)

// staging holds full-replace runs' items until commit, in a database of
// the signet's local directory (signet.db.local/adoption-staging.db). It is
// machine-local working state: never exported, never backed up, and
// dropped run by run once a commit finishes or a run is abandoned.
type staging struct {
	db *sql.DB
}

const stagingSchema = `
CREATE TABLE IF NOT EXISTS runs (
  run_id     TEXT PRIMARY KEY,
  source_id  TEXT NOT NULL,
  generation INTEGER NOT NULL,
  deadline   INTEGER NOT NULL,  -- Unix nanoseconds; staging after it fails the run
  committing INTEGER NOT NULL DEFAULT 0,
  items      INTEGER NOT NULL DEFAULT 0,
  bytes      INTEGER NOT NULL DEFAULT 0,
  refused    INTEGER NOT NULL DEFAULT 0,
  skipped    INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE TABLE IF NOT EXISTS items (
  run_id      TEXT NOT NULL,
  external_id TEXT NOT NULL,
  item_id     TEXT NOT NULL,
  kind        TEXT NOT NULL,
  title       TEXT NOT NULL,
  body        TEXT NOT NULL,
  topic       TEXT NOT NULL,
  author      TEXT NOT NULL,
  at          INTEGER,
  locator     TEXT NOT NULL,
  sha256      TEXT NOT NULL,
  PRIMARY KEY (run_id, external_id)
) STRICT, WITHOUT ROWID;
`

// openStaging opens (creating) the staging database in dir.
func openStaging(dir string) (*staging, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_txlock", "immediate")
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "adoption-staging.db")+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer, and every read sees its writes
	if _, err := db.Exec(stagingSchema); err != nil {
		db.Close()
		return nil, err
	}
	return &staging{db: db}, nil
}

func (s *staging) close() error { return s.db.Close() }

type stagedRun struct {
	RunID, SourceID                string
	Generation, Deadline           int64
	Committing                     bool
	Items, Bytes, Refused, Skipped int64
}

func (s *staging) begin(ctx context.Context, r stagedRun) error {
	_, err := s.db.ExecContext(ctx, "INSERT INTO runs (run_id, source_id, generation, deadline) VALUES (?, ?, ?, ?)",
		r.RunID, r.SourceID, r.Generation, r.Deadline)
	return err
}

var errNoStagedRun = errors.New("no staged run")

func (s *staging) run(ctx context.Context, runID string) (stagedRun, error) {
	var r stagedRun
	err := s.db.QueryRowContext(ctx, `SELECT run_id, source_id, generation, deadline, committing, items, bytes, refused, skipped
		FROM runs WHERE run_id = ?`, runID).Scan(&r.RunID, &r.SourceID, &r.Generation, &r.Deadline, &r.Committing, &r.Items, &r.Bytes, &r.Refused, &r.Skipped)
	if errors.Is(err, sql.ErrNoRows) {
		return r, errNoStagedRun
	}
	return r, err
}

func (s *staging) runs(ctx context.Context) ([]stagedRun, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT run_id FROM runs ORDER BY run_id")
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var out []stagedRun
	for _, id := range ids {
		r, err := s.run(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// stage adds items to a run in one transaction, replacing an item staged
// earlier with the same external ID, and checks the run's totals against
// the limits before it commits. refused and skipped add to the run's counts.
func (s *staging) stage(ctx context.Context, runID string, items []memory.AdoptedItem, refused, skipped int, l Limits) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var nItems, nBytes int64
	if err := tx.QueryRowContext(ctx, "SELECT items, bytes FROM runs WHERE run_id = ?", runID).Scan(&nItems, &nBytes); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errNoStagedRun
		}
		return err
	}
	for _, it := range items {
		var old sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT length(CAST(body AS BLOB)) FROM items WHERE run_id = ? AND external_id = ?", runID, it.ExternalID).Scan(&old); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if old.Valid {
			nBytes -= old.Int64
		} else {
			nItems++
		}
		nBytes += int64(len(it.Body))
		if _, err := tx.ExecContext(ctx, `INSERT INTO items (run_id, external_id, item_id, kind, title, body, topic, author, at, locator, sha256)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (run_id, external_id) DO UPDATE SET item_id = excluded.item_id, kind = excluded.kind,
			title = excluded.title, body = excluded.body, topic = excluded.topic, author = excluded.author, at = excluded.at,
			locator = excluded.locator, sha256 = excluded.sha256`,
			runID, it.ExternalID, it.ItemID, it.Kind, it.Title, it.Body, it.Topic, it.Author, it.At, it.Locator, it.SHA256); err != nil {
			return err
		}
	}
	if nItems > int64(l.ItemsPerSource) {
		return &LimitError{"items per source"}
	}
	if nBytes > l.BytesPerRun {
		return &LimitError{"bytes per run"}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE runs SET items = ?, bytes = ?, refused = refused + ?, skipped = skipped + ? WHERE run_id = ?",
		nItems, nBytes, refused, skipped, runID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *staging) markCommitting(ctx context.Context, runID string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE runs SET committing = 1 WHERE run_id = ?", runID)
	return err
}

// hashes maps a run's staged external IDs to their content hashes.
func (s *staging) hashes(ctx context.Context, runID string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT external_id, sha256 FROM items WHERE run_id = ?", runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, sha string
		if err := rows.Scan(&id, &sha); err != nil {
			return nil, err
		}
		out[id] = sha
	}
	return out, rows.Err()
}

// items reads the staged items with these external IDs.
func (s *staging) items(ctx context.Context, runID string, ids []string) ([]memory.AdoptedItem, error) {
	out := make([]memory.AdoptedItem, 0, len(ids))
	for _, id := range ids {
		var it memory.AdoptedItem
		var at sql.NullInt64
		if err := s.db.QueryRowContext(ctx, `SELECT item_id, external_id, kind, title, body, topic, author, at, locator, sha256
			FROM items WHERE run_id = ? AND external_id = ?`, runID, id).Scan(&it.ItemID, &it.ExternalID, &it.Kind, &it.Title, &it.Body,
			&it.Topic, &it.Author, &at, &it.Locator, &it.SHA256); err != nil {
			return nil, err
		}
		if at.Valid {
			v := at.Int64
			it.At = &v
		}
		out = append(out, it)
	}
	return out, nil
}

// drop removes a run and its items.
func (s *staging) drop(ctx context.Context, runID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM items WHERE run_id = ?", runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM runs WHERE run_id = ?", runID); err != nil {
		return err
	}
	return tx.Commit()
}

// sizes are the text bytes of the staged items with these external IDs,
// in order.
func (s *staging) sizes(ctx context.Context, runID string, ids []string) ([]int, error) {
	out := make([]int, len(ids))
	for i, id := range ids {
		if err := s.db.QueryRowContext(ctx, "SELECT length(CAST(body AS BLOB)) FROM items WHERE run_id = ? AND external_id = ?", runID, id).Scan(&out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}
