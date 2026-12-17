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
  skipped    INTEGER NOT NULL DEFAULT 0,
  planned    INTEGER NOT NULL DEFAULT 0,  -- 1 once commit's first plan set the counts below
  upserts    INTEGER NOT NULL DEFAULT 0,
  deletes    INTEGER NOT NULL DEFAULT 0,
  unchanged  INTEGER NOT NULL DEFAULT 0,
  pin_algorithm TEXT NOT NULL DEFAULT '',  -- a legacy source's first pin, recorded at commit
  pin        TEXT NOT NULL DEFAULT ''
) STRICT;
-- current is a committing run's copy of the source's item hashes, and plan
-- what commit applies: both rebuilt each time commit starts or resumes, so
-- neither is ever held in memory whole.
CREATE TABLE IF NOT EXISTS current (
  run_id      TEXT NOT NULL,
  external_id TEXT NOT NULL,
  sha256      TEXT NOT NULL,
  PRIMARY KEY (run_id, external_id)
) STRICT, WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS plan (
  run_id      TEXT NOT NULL,
  op          TEXT NOT NULL,  -- 'upsert' or 'delete'
  external_id TEXT NOT NULL,
  bytes       INTEGER NOT NULL,
  PRIMARY KEY (run_id, op, external_id)
) STRICT, WITHOUT ROWID;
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
	// FULL, as signet.db: under NORMAL a power loss can roll back the
	// committing mark while slices already in signet.db survive, and the
	// run would then be failed with a mix at rest.
	q.Add("_pragma", "synchronous(FULL)")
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
	PinAlgorithm, Pin              string
}

func (s *staging) begin(ctx context.Context, r stagedRun) error {
	_, err := s.db.ExecContext(ctx, "INSERT INTO runs (run_id, source_id, generation, deadline) VALUES (?, ?, ?, ?)",
		r.RunID, r.SourceID, r.Generation, r.Deadline)
	return err
}

var errNoStagedRun = errors.New("no staged run")

const stagedRunColumns = "run_id, source_id, generation, deadline, committing, items, bytes, refused, skipped, pin_algorithm, pin"

func scanStagedRun(scan func(...any) error) (stagedRun, error) {
	var r stagedRun
	err := scan(&r.RunID, &r.SourceID, &r.Generation, &r.Deadline, &r.Committing, &r.Items, &r.Bytes, &r.Refused, &r.Skipped,
		&r.PinAlgorithm, &r.Pin)
	return r, err
}

func (s *staging) run(ctx context.Context, runID string) (stagedRun, error) {
	r, err := scanStagedRun(s.db.QueryRowContext(ctx, "SELECT "+stagedRunColumns+" FROM runs WHERE run_id = ?", runID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return r, errNoStagedRun
	}
	return r, err
}

// runs lists the staged runs in one query: other sources' runs end at any
// time, and one that ends during the listing must not fail it (#434).
func (s *staging) runs(ctx context.Context) ([]stagedRun, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+stagedRunColumns+" FROM runs ORDER BY run_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []stagedRun
	for rows.Next() {
		r, err := scanStagedRun(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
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

func (s *staging) setPin(ctx context.Context, runID, alg, pin string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE runs SET pin_algorithm = ?, pin = ? WHERE run_id = ?", alg, pin, runID)
	return err
}

func (s *staging) markCommitting(ctx context.Context, runID string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE runs SET committing = 1 WHERE run_id = ?", runID)
	return err
}

// loadCurrent copies the source's item hashes into current, in batches,
// from the stream read gives (the store's snapshot).
func (s *staging) loadCurrent(ctx context.Context, runID string, read func(each func(id, sha string) error) error) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM current WHERE run_id = ?", runID); err != nil {
		return err
	}
	var tx *sql.Tx
	n := 0
	flush := func() error {
		if tx == nil {
			return nil
		}
		err := tx.Commit()
		tx = nil
		return err
	}
	err := read(func(id, sha string) error {
		if tx == nil {
			var err error
			if tx, err = s.db.BeginTx(ctx, nil); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO current (run_id, external_id, sha256) VALUES (?, ?, ?)", runID, id, sha); err != nil {
			return err
		}
		if n++; n%5000 == 0 {
			return flush()
		}
		return nil
	})
	if err != nil {
		if tx != nil {
			tx.Rollback()
		}
		return err
	}
	return flush()
}

// plan writes what commit applies: staged items whose hash differs from
// the source's, and the source's items the run didn't stage. The first
// plan of a run records its counts, which a resumed commit reports.
func (s *staging) plan(ctx context.Context, runID string) (memory.AdoptionCounts, error) {
	var c memory.AdoptionCounts
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return c, err
	}
	defer tx.Rollback()
	for _, q := range []string{
		"DELETE FROM plan WHERE run_id = ?1",
		`INSERT INTO plan (run_id, op, external_id, bytes) SELECT i.run_id, 'upsert', i.external_id, length(CAST(i.body AS BLOB))
			FROM items i LEFT JOIN current c ON c.run_id = i.run_id AND c.external_id = i.external_id
			WHERE i.run_id = ?1 AND (c.sha256 IS NULL OR c.sha256 != i.sha256)`,
		`INSERT INTO plan (run_id, op, external_id, bytes) SELECT c.run_id, 'delete', c.external_id, 0 FROM current c
			WHERE c.run_id = ?1 AND NOT EXISTS (SELECT 1 FROM items i WHERE i.run_id = c.run_id AND i.external_id = c.external_id)`,
		"DELETE FROM current WHERE run_id = ?1",
		`UPDATE runs SET planned = 1,
			upserts = (SELECT count(*) FROM plan WHERE run_id = ?1 AND op = 'upsert'),
			deletes = (SELECT count(*) FROM plan WHERE run_id = ?1 AND op = 'delete'),
			unchanged = items - (SELECT count(*) FROM plan WHERE run_id = ?1 AND op = 'upsert')
			WHERE run_id = ?1 AND planned = 0`,
	} {
		if _, err := tx.ExecContext(ctx, q, runID); err != nil {
			return c, err
		}
	}
	if err := tx.QueryRowContext(ctx, "SELECT upserts, deletes, unchanged, refused, skipped FROM runs WHERE run_id = ?", runID).Scan(
		&c.Upserted, &c.Deleted, &c.Unchanged, &c.Refused, &c.Skipped); err != nil {
		return c, err
	}
	return c, tx.Commit()
}

// slice is the next slice of the plan after an external ID: at most
// maxItems IDs and maxBytes of text (always at least one item).
func (s *staging) slice(ctx context.Context, runID, op, after string, maxItems, maxBytes int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT external_id, bytes FROM plan WHERE run_id = ? AND op = ? AND external_id > ? ORDER BY external_id LIMIT ?",
		runID, op, after, maxItems)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	total := 0
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		if len(out) > 0 && total+n > maxBytes {
			break
		}
		out, total = append(out, id), total+n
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
	for _, table := range []string{"items", "current", "plan"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE run_id = ?", runID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM runs WHERE run_id = ?", runID); err != nil {
		return err
	}
	return tx.Commit()
}
