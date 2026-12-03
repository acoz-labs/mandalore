package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// Adoption's storage (docs/design/3.0/08-adopting-foundlings.md): sources
// and their settings revisions, runs, and adopted items. Items are a
// mirror, replaced by each sync; every change to them goes through
// AdoptionSlice, one write transaction under the signet's writer lock, so
// tool writes and adoption share one writer. internal/adoption validates
// items and decides what each slice holds.

// AdoptedItem is one item to store, already validated, with its ID and
// content hash computed by internal/adoption.
type AdoptedItem struct {
	ItemID, ExternalID, Kind, Title, Body string
	Topic, Author, Locator                string
	At                                    *int64 // Unix nanoseconds, when the source knows it
	SHA256                                string
}

// AdoptionSource is an adoption source's settings (adoption_sources).
type AdoptionSource struct {
	ID               string `json:"source_id"`
	Name             string `json:"name"`
	Description      string `json:"description"`
	Adapter          string `json:"adapter"`
	Mode             string `json:"mode"`
	Locator          string `json:"locator,omitempty"`
	Branch           string `json:"branch,omitempty"`
	ExpectedSignetID string `json:"expected_signet_id,omitempty"`
	PinAlgorithm     string `json:"pin_algorithm,omitempty"`
	Pin              string `json:"pin,omitempty"`
	InContext        bool   `json:"in_context"`
	State            string `json:"state"`
}

// AdoptionCounts are a run's counts, stored as adoption_runs.counts.
type AdoptionCounts struct {
	Upserted  int `json:"upserted"`
	Unchanged int `json:"unchanged"`
	Deleted   int `json:"deleted"`
	Refused   int `json:"refused"`
	Skipped   int `json:"skipped"`
}

// Add sums two counts.
func (c AdoptionCounts) Add(o AdoptionCounts) AdoptionCounts {
	return AdoptionCounts{c.Upserted + o.Upserted, c.Unchanged + o.Unchanged, c.Deleted + o.Deleted, c.Refused + o.Refused, c.Skipped + o.Skipped}
}

// AdoptionRun is one adoption_runs row.
type AdoptionRun struct {
	RunID, SourceID, Kind, State string
	Generation                   int64
	StartedAt                    int64
}

// AdoptionSlice is one write transaction of a run: upserts, then deletions
// by external ID, then, when Done is set, the run marked done with Done as
// its final counts. A slice is idempotent: an upsert whose item already has its hash,
// or a deletion of an item already gone, changes nothing.
type AdoptionSlice struct {
	SourceID   string
	RunID      string
	Generation int64
	Upserts    []AdoptedItem
	Deletes    []string
	Done       *AdoptionCounts
	At         int64
	// Pin, with Done, records the pin a legacy source was first read at
	// (a folder's digest), when the source has none yet.
	PinAlgorithm, Pin string
}

var (
	// ErrSourceInactive: the source is paused, removed or unknown, so
	// nothing is stored for it.
	ErrSourceInactive = errors.New("adoption source isn't active")
	// ErrRunEnded: the run isn't running any more (aborted, failed or
	// done), so its slice is refused.
	ErrRunEnded = errors.New("adoption run has ended")
	// ErrRunActive: the source has a run still running (or a commit to
	// finish), so a second one isn't begun.
	ErrRunActive = errors.New("the adoption source has a run in progress")
	// ErrAdoptManaged: a 2.x registration for a source `mandalore adopt`
	// manages, which only those commands change.
	ErrAdoptManaged = errors.New("this foundling is now an adoption source managed by mandalore adopt; it takes no further 2.x registration")
	// ErrSourceExists: adopt add named a source ID the signet has, or had.
	ErrSourceExists = errors.New("an adoption source with this ID exists or existed; choose a new ID")
)

// The queries a sync runs read one source's rows by an index:
// adopted_items' UNIQUE (source_id, external_id), and adoption_runs by
// (source_id, started_at) from schema step 6 (query_plan_test.go).
const (
	sqlAdoptedHash     = "SELECT content_sha256 FROM adopted_items WHERE source_id = ? AND external_id = ?"
	sqlAdoptedID       = "SELECT item_id FROM adopted_items WHERE source_id = ? AND external_id = ?"
	sqlAdoptedHashes   = "SELECT external_id, content_sha256 FROM adopted_items WHERE source_id = ? ORDER BY external_id"
	sqlAdoptedCount    = "SELECT count(*) FROM adopted_items WHERE source_id = ?"
	sqlAdoptedOfSource = "SELECT item_id FROM adopted_items WHERE source_id = ? ORDER BY item_id"
	sqlLastGeneration  = "SELECT coalesce(max(generation), 0) FROM adoption_runs WHERE source_id = ?"
	sqlDoneGeneration  = "SELECT coalesce(max(generation), 0) FROM adoption_runs WHERE source_id = ? AND kind = 'full-replace' AND state = 'done'"
	sqlRunningRuns     = "SELECT count(*) FROM adoption_runs WHERE source_id = ? AND state = 'running'"
	sqlRunState        = "SELECT state FROM adoption_runs WHERE run_id = ?"
	sqlLastFullStart   = "SELECT coalesce(max(started_at), 0) FROM adoption_runs WHERE source_id = ? AND kind = 'full-replace'"
	sqlLastFullDone    = `SELECT coalesce(max(started_at), 0), coalesce(max(finished_at), 0) FROM adoption_runs
		WHERE source_id = ? AND kind = 'full-replace' AND state = 'done'`
	sqlLastRun = `SELECT run_id, kind, state, coalesce(generation, 0), started_at, finished_at, counts, error
		FROM adoption_runs WHERE source_id = ? ORDER BY started_at DESC, run_id DESC LIMIT 1`
)

const sqlAdoptionSource = `SELECT source_id, name, description, adapter, mode, coalesce(locator, ''), coalesce(branch, ''),
	coalesce(expected_signet_id, ''), coalesce(pin_algorithm, ''), coalesce(pin, ''), in_context, state FROM adoption_sources`

func scanAdoptionSource(row interface{ Scan(...any) error }) (AdoptionSource, error) {
	var s AdoptionSource
	err := row.Scan(&s.ID, &s.Name, &s.Description, &s.Adapter, &s.Mode, &s.Locator, &s.Branch, &s.ExpectedSignetID,
		&s.PinAlgorithm, &s.Pin, &s.InContext, &s.State)
	return s, err
}

// AdoptionSources lists every source, removed ones included, by ID.
func (s *Store) AdoptionSources() ([]AdoptionSource, error) {
	if s.db == nil {
		return nil, errors.New("adoption needs a signet.db signet")
	}
	return readTx(s.db, func(q querier) ([]AdoptionSource, error) {
		rows, err := q.QueryContext(bg, sqlAdoptionSource+" ORDER BY source_id")
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []AdoptionSource{}
		for rows.Next() {
			src, err := scanAdoptionSource(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, src)
		}
		return out, rows.Err()
	})
}

// AdoptionSourceByID reads one source; sql.ErrNoRows when there is none.
func (s *Store) AdoptionSourceByID(id string) (AdoptionSource, error) {
	if s.db == nil {
		return AdoptionSource{}, errors.New("adoption needs a signet.db signet")
	}
	return readTx(s.db, func(q querier) (AdoptionSource, error) {
		return scanAdoptionSource(q.QueryRowContext(bg, sqlAdoptionSource+" WHERE source_id = ?", id))
	})
}

// putSourceRevision records a settings revision (schema version 3, with
// the adapter as source_kind) for src that supersedes every current head
// of its source.
func putSourceRevision(tx *signetdb.Tx, src AdoptionSource, reason string) error {
	rows, err := tx.QueryContext(bg, `SELECT r.revision_id FROM adoption_source_revisions r WHERE r.source_id = ?
		AND NOT EXISTS (SELECT 1 FROM adoption_source_revision_parents p WHERE p.parent_id = r.revision_id)`, src.ID)
	if err != nil {
		return err
	}
	var heads []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		heads = append(heads, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	id := signetdb.NewID("asr")
	if _, err := tx.ExecContext(bg, `INSERT INTO adoption_source_revisions (revision_id, source_id, schema_version, name, description,
		mode, branch, source_signet_id, source_kind, locator, pin_algorithm, pin, state, change_reason, write_id)
		VALUES (?, ?, 3, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, src.ID, src.Name, src.Description, src.Mode, text(src.Branch),
		text(src.ExpectedSignetID), src.Adapter, text(src.Locator), text(src.PinAlgorithm), text(src.Pin), src.State,
		reason, tx.WriteID); err != nil {
		return err
	}
	if err := link(tx, "adoption_source_revision_parents", "revision_id", "parent_id", id, heads); err != nil {
		return err
	}
	return itemID(tx, id, "registration")
}

// AddAdoptionSource registers a new source (`mandalore adopt add`). A
// source ID the signet has, or had, is refused.
func (s *Store) AddAdoptionSource(src AdoptionSource, a Authorship) error {
	if s.db == nil {
		return errors.New("adoption needs a signet.db signet")
	}
	return s.withLock(func() error {
		tx, err := s.db.writing()
		if err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(bg, "SELECT count(*) FROM adoption_sources WHERE source_id = ?", src.ID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrSourceExists
		}
		if err := s.db.record(tx, a, formatNanos(time.Now().UnixNano())); err != nil {
			return err
		}
		if _, err := tx.ExecContext(bg, `INSERT INTO adoption_sources (source_id, name, description, adapter, mode, locator, branch,
			expected_signet_id, pin_algorithm, pin, in_context, state, created_write, updated_write)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, src.ID, src.Name, src.Description, src.Adapter, src.Mode, text(src.Locator),
			text(src.Branch), text(src.ExpectedSignetID), text(src.PinAlgorithm), text(src.Pin), src.InContext, src.State,
			tx.WriteID, tx.WriteID); err != nil {
			return err
		}
		return putSourceRevision(tx, src, "adopt add")
	})
}

// MigrationPauseReason is the change reason of the settings revision with
// which migrate from-2x pauses a source the 2.x server didn't serve.
const MigrationPauseReason = "not served by the 2.x server"

// SourceChange is what `mandalore adopt repin` changes: a new pin, resuming
// a paused source, or whether its items may join per-prompt context.
type SourceChange struct {
	PinAlgorithm, Pin *string
	Resume            bool
	// Pause pauses an active source (the migration, for a source the 2.x
	// server didn't serve).
	Pause     bool
	InContext *bool
	// Reason is the settings revision's change reason; empty takes
	// "adopt repin".
	Reason string
}

// ChangeAdoptionSource applies a change to a source that isn't removed, as
// one settings revision superseding every head of its source.
func (s *Store) ChangeAdoptionSource(id string, change SourceChange, a Authorship) (AdoptionSource, error) {
	var out AdoptionSource
	if s.db == nil {
		return out, errors.New("adoption needs a signet.db signet")
	}
	err := s.withLock(func() error {
		tx, err := s.db.writing()
		if err != nil {
			return err
		}
		src, err := scanAdoptionSource(tx.QueryRowContext(bg, sqlAdoptionSource+" WHERE source_id = ?", id))
		if err != nil {
			return err
		}
		if src.State == "removed" {
			return ErrSourceInactive
		}
		if change.Pin != nil {
			src.Pin, src.PinAlgorithm = *change.Pin, *change.PinAlgorithm
		}
		if change.Resume {
			src.State = "active"
		}
		if change.Pause {
			src.State = "paused"
		}
		if change.InContext != nil {
			src.InContext = *change.InContext
		}
		if err := s.db.record(tx, a, formatNanos(time.Now().UnixNano())); err != nil {
			return err
		}
		if _, err := tx.ExecContext(bg, `UPDATE adoption_sources SET pin_algorithm = ?, pin = ?, state = ?, in_context = ?, updated_write = ?
			WHERE source_id = ?`, text(src.PinAlgorithm), text(src.Pin), src.State, src.InContext, tx.WriteID, id); err != nil {
			return err
		}
		out = src
		reason := change.Reason
		if reason == "" {
			reason = "adopt repin"
		}
		return putSourceRevision(tx, src, reason)
	})
	return out, err
}

// RemoveAdoptionSource marks a source removed and deletes every item it
// delivered, with their search and ID rows, in one transaction. Records
// saved from its items keep their own copies and evidence rows. It ends a
// running run as aborted, so the run's next slice is refused.
func (s *Store) RemoveAdoptionSource(id string, a Authorship) (int, error) {
	if s.db == nil {
		return 0, errors.New("adoption needs a signet.db signet")
	}
	deleted := 0
	err := s.withLock(func() error {
		tx, err := s.db.writing()
		if err != nil {
			return err
		}
		src, err := scanAdoptionSource(tx.QueryRowContext(bg, sqlAdoptionSource+" WHERE source_id = ?", id))
		if err != nil {
			return err
		}
		if src.State == "removed" {
			return ErrSourceInactive
		}
		if err := s.db.record(tx, a, formatNanos(time.Now().UnixNano())); err != nil {
			return err
		}
		if deleted, err = deleteSource(tx, id); err != nil {
			return err
		}
		src.State = "removed"
		if _, err := tx.ExecContext(bg, "UPDATE adoption_sources SET state = 'removed', updated_write = ? WHERE source_id = ?", tx.WriteID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(bg, `UPDATE adoption_runs SET state = 'aborted', finished_at = ?, error = 'aborted'
			WHERE source_id = ? AND state = 'running'`, time.Now().UnixNano(), id); err != nil {
			return err
		}
		return putSourceRevision(tx, src, "adopt remove")
	})
	return deleted, err
}

// withAdoptionLock is withLock for the server's adoption writes: other
// writes wait them out rather than failing (sqliteStore.adopting).
func (s *Store) withAdoptionLock(fn func() error) error {
	return s.withDBLock(fn, true)
}

func stringColumn(q querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(bg, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// deleteSource deletes every item of a source with the same rows
// deleteAdopted removes, set by set rather than item by item, so removing
// a large source costs a few statements, not several per item.
func deleteSource(tx *signetdb.Tx, sourceID string) (int, error) {
	var n int
	if err := tx.QueryRowContext(bg, sqlAdoptedCount, sourceID).Scan(&n); err != nil {
		return 0, err
	}
	owners := "SELECT item_id FROM adopted_items WHERE source_id = ?"
	if searchindex.Embedded(searchindex.ClassAdopted) {
		// As replace does for one owner: the worker drops each piece from
		// its in-memory matrix.
		if _, err := tx.ExecContext(bg, `INSERT INTO embed_queue (item_id, model_version, priority, enqueued_at)
			SELECT item_id, ?, 0, ? FROM search_items WHERE class = 'adopted' AND owner_id IN (`+owners+`)
			ON CONFLICT (item_id, model_version) DO UPDATE SET priority = 0, enqueued_at = excluded.enqueued_at`,
			searchindex.AnyModel, time.Now().UnixNano(), sourceID); err != nil {
			return 0, err
		}
	}
	for _, q := range []string{
		`INSERT INTO search_fts (search_fts, rowid, summary, body, identifiers, label)
			SELECT 'delete', rowid, summary, body, identifiers, label FROM search_items WHERE class = 'adopted' AND owner_id IN (` + owners + `)`,
		"DELETE FROM embeddings WHERE item_id IN (SELECT item_id FROM search_items WHERE class = 'adopted' AND owner_id IN (" + owners + "))",
		"DELETE FROM search_items WHERE class = 'adopted' AND owner_id IN (" + owners + ")",
		"DELETE FROM item_ids WHERE type = 'adopted' AND id IN (" + owners + ")",
		"DELETE FROM adopted_items WHERE source_id = ?",
	} {
		work.adopted.Add(1)
		if _, err := tx.ExecContext(bg, q, sourceID); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// deleteAdopted is the one way an adopted item is deleted: its row, then
// its search pieces (search_items, search_fts and, for an embedded class,
// its vectors) and its item_ids row.
func deleteAdopted(tx *signetdb.Tx, itemID string) error {
	work.adopted.Add(1)
	if _, err := tx.ExecContext(bg, "DELETE FROM adopted_items WHERE item_id = ?", itemID); err != nil {
		return err
	}
	if err := searchindex.IndexAdopted(bg, tx, itemID); err != nil {
		return err
	}
	_, err := tx.ExecContext(bg, "DELETE FROM item_ids WHERE id = ? AND type = 'adopted'", itemID)
	return err
}

// BeginAdoptionRun starts a run for an active source: kind "batch" or
// "full-replace". A full replace takes the next generation; a batch writes
// at the source's current one.
func (s *Store) BeginAdoptionRun(sourceID, kind string, now int64) (AdoptionRun, error) {
	run := AdoptionRun{RunID: signetdb.NewID("run"), SourceID: sourceID, Kind: kind, State: "running", StartedAt: now}
	if s.db == nil {
		return run, errors.New("adoption needs a signet.db signet")
	}
	if kind != "batch" && kind != "full-replace" {
		return run, fmt.Errorf("unknown run kind %q", kind)
	}
	err := s.withAdoptionLock(func() error {
		tx, err := s.db.writing()
		if err != nil {
			return err
		}
		if err := activeSource(tx, sourceID); err != nil {
			return err
		}
		var running int
		if err := tx.QueryRowContext(bg, sqlRunningRuns, sourceID).Scan(&running); err != nil {
			return err
		}
		if running > 0 {
			return ErrRunActive
		}
		if err := tx.QueryRowContext(bg, sqlDoneGeneration, sourceID).Scan(&run.Generation); err != nil {
			return err
		}
		if kind == "full-replace" {
			var last int64 // never reuse a generation, even an aborted run's
			if err := tx.QueryRowContext(bg, sqlLastGeneration, sourceID).Scan(&last); err != nil {
				return err
			}
			run.Generation = last + 1
		}
		_, err = tx.ExecContext(bg, `INSERT INTO adoption_runs (run_id, source_id, kind, generation, started_at, state)
			VALUES (?, ?, ?, ?, ?, 'running')`, run.RunID, sourceID, kind, run.Generation, now)
		return err
	})
	return run, err
}

func activeSource(tx *signetdb.Tx, sourceID string) error {
	var state string
	err := tx.QueryRowContext(bg, "SELECT state FROM adoption_sources WHERE source_id = ?", sourceID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) || err == nil && state != "active" {
		return ErrSourceInactive
	}
	return err
}

// EndAdoptionRun ends a running run: state "failed" or "aborted" with a
// generic code, or "done" with counts. A run that has already ended is
// left as it is.
func (s *Store) EndAdoptionRun(runID, state string, counts *AdoptionCounts, code string, now int64) error {
	if s.db == nil {
		return errors.New("adoption needs a signet.db signet")
	}
	if state != "failed" && state != "aborted" && state != "done" {
		return fmt.Errorf("unknown end state %q", state)
	}
	var raw any
	if counts != nil {
		b, err := json.Marshal(counts)
		if err != nil {
			return err
		}
		raw = string(b)
	}
	return s.withAdoptionLock(func() error {
		tx, err := s.db.writing()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(bg, `UPDATE adoption_runs SET state = ?, finished_at = ?, counts = coalesce(?, counts), error = ?
			WHERE run_id = ? AND state = 'running'`, state, now, raw, text(code), runID)
		return err
	})
}

// RunningAdoptionRuns lists the runs still marked running.
func (s *Store) RunningAdoptionRuns() ([]AdoptionRun, error) {
	if s.db == nil {
		return nil, errors.New("adoption needs a signet.db signet")
	}
	return readTx(s.db, func(q querier) ([]AdoptionRun, error) {
		rows, err := q.QueryContext(bg, `SELECT run_id, source_id, kind, state, coalesce(generation, 0), started_at FROM adoption_runs
			WHERE state = 'running' ORDER BY started_at, run_id`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []AdoptionRun
		for rows.Next() {
			var r AdoptionRun
			if err := rows.Scan(&r.RunID, &r.SourceID, &r.Kind, &r.State, &r.Generation, &r.StartedAt); err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, rows.Err()
	})
}

// EachAdoptedHash streams a source's items' external IDs and content
// hashes in external ID order, from one read snapshot, without holding
// them all: what a commit compares its staged items with.
func (s *Store) EachAdoptedHash(sourceID string, fn func(externalID, sha string) error) error {
	if s.db == nil {
		return errors.New("adoption needs a signet.db signet")
	}
	_, err := readTx(s.db, func(q querier) (struct{}, error) {
		rows, err := q.QueryContext(bg, sqlAdoptedHashes, sourceID)
		if err != nil {
			return struct{}{}, err
		}
		defer rows.Close()
		for rows.Next() {
			var id, sha string
			if err := rows.Scan(&id, &sha); err != nil {
				return struct{}{}, err
			}
			if err := fn(id, sha); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, rows.Err()
	})
	return err
}

// AdoptedCount is how many items a source has.
func (s *Store) AdoptedCount(sourceID string) (int, error) {
	if s.db == nil {
		return 0, errors.New("adoption needs a signet.db signet")
	}
	return readTx(s.db, func(q querier) (int, error) {
		var n int
		err := q.QueryRowContext(bg, sqlAdoptedCount, sourceID).Scan(&n)
		return n, err
	})
}

// AdoptedHash is one item's content hash, "" when the source has none.
func (s *Store) AdoptedHash(sourceID, externalID string) (string, error) {
	if s.db == nil {
		return "", errors.New("adoption needs a signet.db signet")
	}
	return readTx(s.db, func(q querier) (string, error) {
		var sha string
		err := q.QueryRowContext(bg, sqlAdoptedHash, sourceID, externalID).Scan(&sha)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return sha, err
	})
}

// AdoptionRunState is a run's state; sql.ErrNoRows when there is none.
func (s *Store) AdoptionRunState(runID string) (string, error) {
	if s.db == nil {
		return "", errors.New("adoption needs a signet.db signet")
	}
	return readTx(s.db, func(q querier) (string, error) {
		var state string
		err := q.QueryRowContext(bg, sqlRunState, runID).Scan(&state)
		return state, err
	})
}

// ApplyAdoptionSlice runs one slice as one write transaction under the
// signet's writer lock. The source must be active and the run running.
func (s *Store) ApplyAdoptionSlice(sl AdoptionSlice) (AdoptionCounts, error) {
	var counts AdoptionCounts
	if s.db == nil {
		return counts, errors.New("adoption needs a signet.db signet")
	}
	device, err := s.db.db.Meta(bg, "server_device_id")
	if err != nil {
		return counts, err
	}
	err = s.withAdoptionLock(func() error {
		counts = AdoptionCounts{}
		tx, err := s.db.writing()
		if err != nil {
			return err
		}
		if err := activeSource(tx, sl.SourceID); err != nil {
			return err
		}
		var state string
		if err := tx.QueryRowContext(bg, "SELECT state FROM adoption_runs WHERE run_id = ? AND source_id = ?", sl.RunID, sl.SourceID).Scan(&state); err != nil {
			return err
		}
		if state != "running" {
			return ErrRunEnded
		}
		recorded := false
		record := func() error {
			if recorded {
				return nil
			}
			recorded = true
			actor := signetdb.SystemActor
			return tx.Record(signetdb.Provenance{DeviceID: device, Actor: &actor, Via: signetdb.ViaAdoption, SourceID: sl.SourceID}, sl.At)
		}
		for _, it := range sl.Upserts {
			work.adopted.Add(1)
			var have string
			err := tx.QueryRowContext(bg, sqlAdoptedHash, sl.SourceID, it.ExternalID).Scan(&have)
			if err == nil && have == it.SHA256 {
				counts.Unchanged++
				continue
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err := record(); err != nil {
				return err
			}
			var at any
			if it.At != nil {
				at = *it.At
			}
			if _, err := tx.ExecContext(bg, `INSERT INTO adopted_items (item_id, source_id, external_id, kind, title, body, source_scope,
				original_author, original_at, locator, content_sha256, generation, write_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (source_id, external_id) DO UPDATE SET kind = excluded.kind, title = excluded.title, body = excluded.body,
				source_scope = excluded.source_scope, original_author = excluded.original_author, original_at = excluded.original_at,
				locator = excluded.locator, content_sha256 = excluded.content_sha256, generation = excluded.generation, write_id = excluded.write_id`,
				it.ItemID, sl.SourceID, it.ExternalID, it.Kind, it.Title, it.Body, text(it.Topic), text(it.Author), at, text(it.Locator),
				it.SHA256, sl.Generation, tx.WriteID); err != nil {
				return err
			}
			if err := searchindex.IndexAdopted(bg, tx, it.ItemID); err != nil {
				return err
			}
			if err := itemID(tx, it.ItemID, "adopted"); err != nil {
				return err
			}
			counts.Upserted++
		}
		for _, ext := range sl.Deletes {
			work.adopted.Add(1)
			var id string
			err := tx.QueryRowContext(bg, sqlAdoptedID, sl.SourceID, ext).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if err := record(); err != nil {
				return err
			}
			if err := deleteAdopted(tx, id); err != nil {
				return err
			}
			counts.Deleted++
		}
		if sl.Done != nil && sl.Pin != "" {
			src, err := scanAdoptionSource(tx.QueryRowContext(bg, sqlAdoptionSource+" WHERE source_id = ?", sl.SourceID))
			if err != nil {
				return err
			}
			if src.Pin == "" {
				if err := record(); err != nil {
					return err
				}
				src.Pin, src.PinAlgorithm = sl.Pin, sl.PinAlgorithm
				if _, err := tx.ExecContext(bg, "UPDATE adoption_sources SET pin_algorithm = ?, pin = ?, updated_write = ? WHERE source_id = ?",
					src.PinAlgorithm, src.Pin, tx.WriteID, sl.SourceID); err != nil {
					return err
				}
				if err := putSourceRevision(tx, src, "first sync's pin"); err != nil {
					return err
				}
			}
		}
		if sl.Done != nil {
			b, err := json.Marshal(sl.Done)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(bg, "UPDATE adoption_runs SET state = 'done', finished_at = ?, counts = ? WHERE run_id = ?", sl.At, string(b), sl.RunID); err != nil {
				return err
			}
		}
		return nil
	})
	return counts, err
}

// AdoptionRunSummary is a run as `mandalore adopt list` and signet_status
// show it; Error is only ever a generic code.
type AdoptionRunSummary struct {
	RunID      string          `json:"run_id"`
	Kind       string          `json:"kind"`
	State      string          `json:"state"`
	Generation int64           `json:"generation"`
	StartedAt  string          `json:"started_at"`
	FinishedAt string          `json:"finished_at,omitempty"`
	Counts     *AdoptionCounts `json:"counts,omitempty"`
	Error      string          `json:"error,omitempty"`
}

// AdoptionSummary is a source's item count and its latest run.
func (s *Store) AdoptionSummary(sourceID string) (int, *AdoptionRunSummary, error) {
	if s.db == nil {
		return 0, nil, errors.New("adoption needs a signet.db signet")
	}
	type result struct {
		n   int
		run *AdoptionRunSummary
	}
	r, err := readTx(s.db, func(q querier) (result, error) {
		var out result
		if err := q.QueryRowContext(bg, sqlAdoptedCount, sourceID).Scan(&out.n); err != nil {
			return out, err
		}
		var run AdoptionRunSummary
		var started int64
		var finished sql.NullInt64
		var counts, code sql.NullString
		err := q.QueryRowContext(bg, sqlLastRun, sourceID).Scan(
			&run.RunID, &run.Kind, &run.State, &run.Generation, &started, &finished, &counts, &code)
		if errors.Is(err, sql.ErrNoRows) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		run.StartedAt, run.Error = formatNanos(started), code.String
		if finished.Valid {
			run.FinishedAt = formatNanos(finished.Int64)
		}
		if counts.Valid {
			run.Counts = &AdoptionCounts{}
			if err := json.Unmarshal([]byte(counts.String), run.Counts); err != nil {
				return out, err
			}
		}
		out.run = &run
		return out, nil
	})
	return r.n, r.run, err
}

// AdoptionScheduleRow is what the pull manager decides by: an active
// source, when it last began a full replace, when one last finished done,
// and when its settings last changed.
type AdoptionScheduleRow struct {
	Source      AdoptionSource
	LastStarted int64 // 0: never
	// LastDoneStarted and LastDone are when the last done full replace
	// began and finished; 0: never.
	LastDoneStarted, LastDone int64
	ChangedAt                 int64 // the time of the source's updated_write
	// ChangedByRun: that write was a run's own (a legacy folder's first
	// pin), not the owner's.
	ChangedByRun bool
}

// AdoptionSchedule lists every active source with its schedule.
func (s *Store) AdoptionSchedule() ([]AdoptionScheduleRow, error) {
	if s.db == nil {
		return nil, errors.New("adoption needs a signet.db signet")
	}
	return readTx(s.db, func(q querier) ([]AdoptionScheduleRow, error) {
		rows, err := q.QueryContext(bg, sqlAdoptionSource+" WHERE state = 'active' ORDER BY source_id")
		if err != nil {
			return nil, err
		}
		var out []AdoptionScheduleRow
		for rows.Next() {
			src, err := scanAdoptionSource(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, AdoptionScheduleRow{Source: src})
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		for i := range out {
			id := out[i].Source.ID
			if err := q.QueryRowContext(bg, sqlLastFullStart, id).Scan(&out[i].LastStarted); err != nil {
				return nil, err
			}
			if err := q.QueryRowContext(bg, sqlLastFullDone, id).Scan(&out[i].LastDoneStarted, &out[i].LastDone); err != nil {
				return nil, err
			}
			var via string
			if err := q.QueryRowContext(bg, "SELECT w.at, w.via FROM adoption_sources s JOIN writes w ON w.write_id = s.updated_write WHERE s.source_id = ?", id).Scan(&out[i].ChangedAt, &via); err != nil {
				return nil, err
			}
			out[i].ChangedByRun = via == string(signetdb.ViaAdoption)
		}
		return out, nil
	})
}

// PruneAdoptionRuns deletes runs that ended before cutoff and have a later
// ended run of their source, so each source keeps its latest ended run,
// and says how many it deleted.
func (s *Store) PruneAdoptionRuns(cutoff int64) (int, error) {
	if s.db == nil {
		return 0, errors.New("adoption needs a signet.db signet")
	}
	n := 0
	err := s.withAdoptionLock(func() error {
		tx, err := s.db.writing()
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(bg, `DELETE FROM adoption_runs WHERE state != 'running' AND finished_at < ?
			AND EXISTS (SELECT 1 FROM adoption_runs later WHERE later.source_id = adoption_runs.source_id AND later.state != 'running'
				AND (later.started_at > adoption_runs.started_at OR later.started_at = adoption_runs.started_at AND later.run_id > adoption_runs.run_id))`, cutoff)
		if err != nil {
			return err
		}
		m, err := res.RowsAffected()
		n = int(m)
		return err
	})
	return n, err
}

// AdoptableHead is one current, visible head of a 2.x signet's record, as
// the signet2 adapter adopts it: Topic is its bounty's name when the bounty
// has exactly one current name, else the bounty's ID.
type AdoptableHead struct {
	Revision
	Topic    string
	Conflict bool // the record has several content heads
}

// AdoptableHeads lists a 2.x signet's current, visible record heads: one
// per head, so a record in content conflict gives one per head. Withdrawn
// records, history and journals aren't included.
func (s *Service) AdoptableHeads() ([]AdoptableHead, error) {
	records, states, err := s.store.graph()
	if err != nil {
		return nil, err
	}
	labels, err := s.store.ScopeLabels()
	if err != nil {
		return nil, err
	}
	names := map[Scope]string{}
	for scope, heads := range labelHeads(labels) {
		if len(heads) == 1 {
			names[scope] = heads[0].Name
		}
	}
	var out []AdoptableHead
	for _, heads := range RecallableHeads(records, states, time.Now()) {
		for _, h := range heads {
			topic := names[h.Scope]
			if topic == "" {
				topic = h.Scope.ID
			}
			out = append(out, AdoptableHead{Revision: h, Topic: topic, Conflict: len(heads) > 1})
		}
	}
	return out, nil
}

// AdoptionRunByID reads one run: its source, state and summary;
// sql.ErrNoRows when there is none.
func (s *Store) AdoptionRunByID(runID string) (string, AdoptionRunSummary, error) {
	if s.db == nil {
		return "", AdoptionRunSummary{}, errors.New("adoption needs a signet.db signet")
	}
	type result struct {
		source string
		run    AdoptionRunSummary
	}
	r, err := readTx(s.db, func(q querier) (result, error) {
		var out result
		var started int64
		var finished sql.NullInt64
		var counts, code sql.NullString
		err := q.QueryRowContext(bg, `SELECT source_id, run_id, kind, state, coalesce(generation, 0), started_at, finished_at, counts, error
			FROM adoption_runs WHERE run_id = ?`, runID).Scan(&out.source, &out.run.RunID, &out.run.Kind, &out.run.State, &out.run.Generation,
			&started, &finished, &counts, &code)
		if err != nil {
			return out, err
		}
		out.run.StartedAt, out.run.Error = formatNanos(started), code.String
		if finished.Valid {
			out.run.FinishedAt = formatNanos(finished.Int64)
		}
		if counts.Valid {
			out.run.Counts = &AdoptionCounts{}
			if err := json.Unmarshal([]byte(counts.String), out.run.Counts); err != nil {
				return out, err
			}
		}
		return out, nil
	})
	return r.source, r.run, err
}

// RunningAdoptionRun is a source's run still running, if any.
func (s *Store) RunningAdoptionRun(sourceID string) (string, bool, error) {
	if s.db == nil {
		return "", false, errors.New("adoption needs a signet.db signet")
	}
	return func() (string, bool, error) {
		id, err := readTx(s.db, func(q querier) (string, error) {
			var id string
			err := q.QueryRowContext(bg, "SELECT run_id FROM adoption_runs WHERE source_id = ? AND state = 'running' ORDER BY started_at DESC LIMIT 1", sourceID).Scan(&id)
			return id, err
		})
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return id, err == nil, err
	}()
}

// FailingSource is a canon source whose last runs all failed, with their
// generic codes, newest first.
type FailingSource struct {
	SourceID string
	Codes    []string
}

// FailingCanonSources lists the active canon sources the server pulls
// (not push sources) whose last n counted runs all failed (10-upkeep.md,
// health). A run that is still running, was aborted, or failed as
// interrupted (a server stop) or aborted (the source paused or removed
// under its commit) counts neither way: it says nothing about the source. Each source's runs are read newest first by the
// (source_id, started_at) index.
func (s *Store) FailingCanonSources(n int) ([]FailingSource, error) {
	if s.db == nil {
		return nil, errors.New("adoption needs a signet.db signet")
	}
	return readTx(s.db, func(q querier) ([]FailingSource, error) {
		ids, err := stringColumn(q, "SELECT source_id FROM adoption_sources WHERE state = 'active' AND mode = 'canon' AND adapter != 'push' ORDER BY source_id")
		if err != nil {
			return nil, err
		}
		var out []FailingSource
		for _, id := range ids {
			rows, err := q.QueryContext(bg, sqlCountedRuns, id, adoptionInterrupted, adoptionAborted, n)
			if err != nil {
				return nil, err
			}
			f := FailingSource{SourceID: id}
			failed := 0
			for rows.Next() {
				var state, code string
				if err := rows.Scan(&state, &code); err != nil {
					rows.Close()
					return nil, err
				}
				if state == "failed" {
					failed++
					f.Codes = append(f.Codes, code)
				}
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return nil, err
			}
			if failed == n {
				out = append(out, f)
			}
		}
		return out, nil
	})
}

// adoptionInterrupted and adoptionAborted are the codes of a run a server
// stop ended, and of a commit whose source was paused or removed under it
// (adoption.CodeInterrupted, adoption.CodeAborted).
const (
	adoptionInterrupted = "interrupted"
	adoptionAborted     = "aborted"
)

// sqlCountedRuns reads a source's last counted runs, newest first, by the
// (source_id, started_at) index; rowid breaks a tie in start time.
const sqlCountedRuns = `SELECT state, coalesce(error, '') FROM adoption_runs
	WHERE source_id = ? AND state IN ('done', 'failed') AND NOT (state = 'failed' AND coalesce(error, '') IN (?, ?))
	ORDER BY started_at DESC, rowid DESC LIMIT ?`
