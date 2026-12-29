package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// governingWrite says, for each signet.db history table, which write a row
// belongs to: the SQL for its write_id, given the row as T. "" means the
// table has no write and compares whole (signet_meta, devices,
// import_files, blobs). The drill hashes rows at or before the restored
// newest write; history rows never change, so the live rows up to that
// write are exactly what the backup must hold.
var governingWrite = map[string]string{
	"signet_meta": "", "devices": "", "import_files": "", "blobs": "",
	"writes":                           "T.write_id",
	"scopes":                           "T.created_write",
	"bounty_labels":                    "T.write_id",
	"bounty_label_parents":             "(SELECT write_id FROM bounty_labels x WHERE x.label_id = T.label_id)",
	"records":                          "T.created_write",
	"revisions":                        "T.write_id",
	"revision_parents":                 "(SELECT write_id FROM revisions x WHERE x.revision_id = T.revision_id)",
	"evidence_sources":                 "T.write_id",
	"revision_sources":                 "(SELECT write_id FROM revisions x WHERE x.revision_id = T.revision_id)",
	"visibility_events":                "T.write_id",
	"visibility_event_parents":         "(SELECT write_id FROM visibility_events x WHERE x.event_id = T.event_id)",
	"visibility_event_observed":        "(SELECT write_id FROM visibility_events x WHERE x.event_id = T.event_id)",
	"revision_visibility_refs":         "(SELECT write_id FROM revisions x WHERE x.revision_id = T.revision_id)",
	"record_moves":                     "T.write_id",
	"record_move_parents":              "(SELECT write_id FROM record_moves x WHERE x.move_id = T.move_id)",
	"record_move_observed":             "(SELECT write_id FROM record_moves x WHERE x.move_id = T.move_id)",
	"journal_entries":                  "T.write_id",
	"attachments":                      "T.created_write",
	"attachment_versions":              "T.write_id",
	"attachment_text":                  "(SELECT write_id FROM attachment_versions x WHERE x.version_id = T.version_id)",
	"chaincodes":                       "T.created_write",
	"chaincode_text":                   "(SELECT created_write FROM chaincodes x WHERE x.chaincode_id = T.chaincode_id)",
	"chaincode_captures":               "T.write_id",
	"chaincode_removals":               "T.write_id",
	"citations":                        "T.write_id",
	"adoption_source_revisions":        "T.write_id",
	"adoption_source_revision_parents": "(SELECT write_id FROM adoption_source_revisions x WHERE x.revision_id = T.revision_id)",
	"context_labels":                   "T.write_id",
	"probe_questions":                  "T.write_id",
	"record_links":                     "T.write_id",
	"link_events":                      "T.write_id",
	"chaincode_hides":                  "T.write_id",
}

// stateTables change in place (state and mirror tables); the drill
// compares them only when nothing was written since the restored point.
var stateTables = []string{"migrations", "adoption_sources", "adoption_runs", "droid_jobs", "proposals", "adopted_items", "requests"}

// DrillResult is one drill's outcome; health records its state and
// message, which carry no signet content.
type DrillResult struct {
	Stream       string        `json:"stream"`
	Destination  string        `json:"destination"`
	Point        Point         `json:"point"`
	Shipped      Point         `json:"shipped"`
	TablesHashed int           `json:"tables_hashed"`
	Mismatches   []string      `json:"mismatches"`
	StateTables  string        `json:"state_tables"` // compared, or not comparable
	Restore      time.Duration `json:"restore_ns"`
	Compare      time.Duration `json:"compare_ns"`
	OK           bool          `json:"ok"`
	Error        string        `json:"error,omitempty"`
	err          error
}

// Drill restores the latest point of a stream from one destination into a
// private temporary directory, checks it, compares it with the live
// database, records the result in server.db's health and backup state, and
// deletes the copy. signet is set for a signet.db stream. maxObject bounds
// each object as Target.MaxObject does; zero means ObjectLimit(live).
func Drill(ctx context.Context, cfg Config, keys Keys, state *serverdb.Store, dest Destination, stream, live string, signet bool, maxObject int64) DrillResult {
	if maxObject <= 0 {
		maxObject = ObjectLimit(live)
	}
	if !signet {
		return drill(ctx, cfg, keys, state, dest, stream, nil, maxObject)
	}
	return drill(ctx, cfg, keys, state, dest, stream, func() (*sql.DB, func() error, error) {
		db, err := readOnly(live)
		if err != nil {
			return nil, nil, err
		}
		return db, db.Close, nil
	}, maxObject)
}

// DrillSignet is Drill for a live signet.db the caller has open, so what is
// compared is what the caller checked (#514).
func DrillSignet(ctx context.Context, cfg Config, keys Keys, state *serverdb.Store, dest Destination, stream string, live *sql.DB, maxObject int64) DrillResult {
	return drill(ctx, cfg, keys, state, dest, stream, func() (*sql.DB, func() error, error) {
		return live, func() error { return nil }, nil
	}, maxObject)
}

// openLive opens a stream's live signet.db to compare with, and returns how
// to close it; nil for the server's own stream, which isn't compared.
type openLive func() (live *sql.DB, closeLive func() error, err error)

func drill(ctx context.Context, cfg Config, keys Keys, state *serverdb.Store, dest Destination, stream string, live openLive, maxObject int64) DrillResult {
	r := DrillResult{Stream: stream, Destination: dest.Name, Mismatches: []string{}}
	err := func() error {
		store, err := openStore(dest, keys)
		if err != nil {
			return err
		}
		defer store.Close()
		// The plaintext copy lives beside the spool, never in it (the spool
		// holds ciphertext only); a crash's leftover is swept here.
		parent := filepath.Dir(cfg.SpoolDir)
		if err := os.MkdirAll(parent, 0700); err != nil {
			return err
		}
		// Only a leftover older than a day is a crash's: the server's own
		// drill and an operator's may run at once.
		if leftovers, err := filepath.Glob(filepath.Join(parent, drillPrefix+"*")); err == nil {
			for _, l := range leftovers {
				if info, err := os.Lstat(l); err == nil && time.Since(info.ModTime()) > staleDrill {
					os.RemoveAll(l) // only directories this code names with drillPrefix
				}
			}
		}
		dir, err := os.MkdirTemp(parent, drillPrefix) // 0700
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if afterDrillDir != nil {
			afterDrillDir(dir)
		}
		// The destination may hide the newest objects; the server knows what
		// it shipped there. Read before restoring, so an upload that lands
		// meanwhile only moves the restore further.
		var gen string
		var seq int64
		if err := state.DB.Reader.QueryRowContext(ctx, "SELECT generation, last_seq FROM backup_progress WHERE stream = ? AND destination = ?", stream, dest.Name).Scan(&gen, &seq); err != nil {
			return errors.New("no shipped point recorded")
		}
		start := time.Now()
		r.Point, err = Restore(ctx, store, stream, keys, Target{MaxObject: maxObject}, filepath.Join(dir, "restored.db"))
		r.Restore = time.Since(start)
		if err != nil {
			return err
		}
		r.Shipped = Point{Generation: gen}
		if seq >= 0 {
			r.Shipped.Seq = uint64(seq)
			if r.Point.Generation < gen || r.Point.Generation == gen && r.Point.Seq < uint64(seq) {
				r.Mismatches = append(r.Mismatches, fmt.Sprintf("restored generation %s object %d, short of the shipped generation %s object %d", r.Point.Generation, r.Point.Seq, gen, seq))
			}
		}
		start = time.Now()
		if live != nil {
			if err := r.compareSignet(ctx, live, filepath.Join(dir, "restored.db")); err != nil {
				return err
			}
		}
		r.Compare = time.Since(start)
		return nil
	}()
	if err != nil {
		r.Error = err.Error()
	}
	r.OK = err == nil && len(r.Mismatches) == 0
	r.err = err
	recordDrill(ctx, state, r)
	return r
}

const drillPrefix = ".mandalore-drill-"

// staleDrill is the age at which a drill's leftover directory is a crash's.
const staleDrill = 24 * time.Hour

// recordDrill sets the drill's health. Its message carries the point, the
// timings and a kind of failure, never an error's text: that can hold a
// local path.
func recordDrill(ctx context.Context, state *serverdb.Store, r DrillResult) {
	now := time.Now().UnixNano()
	timings := fmt.Sprintf("restore %s, compare %s", r.Restore.Round(time.Millisecond), r.Compare.Round(time.Millisecond))
	health, msg := "ok", fmt.Sprintf("restore drill passed at generation %s object %d (%s)", r.Point.Generation, r.Point.Seq, timings)
	if !r.OK {
		health, msg = "fail", "restore drill failed: "
		switch {
		case r.Error == "":
			msg += fmt.Sprintf("%d mismatches", len(r.Mismatches))
		case errors.Is(r.err, ErrTampered):
			msg += "a backup object failed verification"
		case errors.Is(r.err, ErrGap):
			msg += "the backup stream has a gap"
		default:
			msg += "the restore didn't complete"
		}
		msg += " (" + timings + ")"
	}
	// Scopes are signet slugs, and serverdb.HealthScopeServer for server.db,
	// which is also its stream's name.
	_ = state.SetHealth(ctx, r.Stream, "backup drill "+r.Destination, health, msg, now)
	_, _ = state.DB.Writer.ExecContext(ctx, `INSERT INTO backup_state (stream, destination, last_drill_at, state) VALUES (?, ?, ?, 'pending')
		ON CONFLICT (stream, destination) DO UPDATE SET last_drill_at = excluded.last_drill_at`, r.Stream, r.Destination, now)
}

// CheckOfflineKey records a warning while no recipient but the server's own
// identity can decrypt the backups: restoring after losing the server would
// need one.
func CheckOfflineKey(ctx context.Context, state *serverdb.Store, keys Keys) error {
	if keys.OnlyServer {
		return state.SetHealth(ctx, serverdb.HealthScopeServer, "backup offline key", serverdb.HealthWarn, "only the server's own identity can decrypt backups; add the owner's offline recipient", time.Now().UnixNano())
	}
	return state.SetHealth(ctx, serverdb.HealthScopeServer, "backup offline key", serverdb.HealthOK, "an offline recipient can decrypt backups", time.Now().UnixNano())
}

// compareSignet compares a restored signet.db with the live one: history
// rows up to the restored newest write, derived tables rebuilt from the
// restored history, and state tables when nothing was written since.
func (r *DrillResult) compareSignet(ctx context.Context, open openLive, restoredPath string) error {
	// A point shipped before a schema upgrade lacks the tables later steps
	// add: refuse it by its schema, as the database check would, before
	// the table comparison reads a table it doesn't have (#392).
	if db, err := sqlstore.OpenReadOnly(ctx, restoredPath, signetdb.Kind); err != nil {
		return err
	} else if err := db.Close(); err != nil {
		return err
	}
	live, closeLive, err := open()
	if err != nil {
		return err
	}
	defer closeLive()
	restored, err := readOnly(restoredPath)
	if err != nil {
		return err
	}
	defer restored.Close()
	// One snapshot of each, for the whole comparison.
	lt, err := live.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer lt.Rollback()
	rt, err := restored.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer rt.Rollback()
	var newestID string
	var newest int64
	if err := rt.QueryRowContext(ctx, "SELECT rowid, write_id FROM writes ORDER BY rowid DESC LIMIT 1").Scan(&newest, &newestID); err != nil {
		return fmt.Errorf("restored signet has no writes: %w", err)
	}
	var liveRow, liveNewest int64
	if err := lt.QueryRowContext(ctx, "SELECT rowid FROM writes WHERE write_id = ?", newestID).Scan(&liveRow); err != nil || liveRow != newest {
		r.Mismatches = append(r.Mismatches, "the restored newest write isn't the live write at that place")
		return nil
	}
	if err := lt.QueryRowContext(ctx, "SELECT max(rowid) FROM writes").Scan(&liveNewest); err != nil {
		return err
	}
	tables := make([]string, 0, len(governingWrite))
	for t := range governingWrite {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	for _, table := range tables {
		lr, err := tableRows(ctx, lt, table, governingWrite[table], newest)
		if err != nil {
			return err
		}
		rr, err := tableRows(ctx, rt, table, governingWrite[table], newest)
		if err != nil {
			return err
		}
		r.TablesHashed++
		// A table with no governing write can't be cut at the restored
		// write: the live one may have grown since, so it must hold every
		// restored row, and equal it only when nothing was written since.
		whole := governingWrite[table] == ""
		for row := range lr {
			if !rr[row] && (!whole || liveNewest == newest) {
				r.Mismatches = append(r.Mismatches, table+": a live row is missing from the restore")
				break
			}
		}
		for row := range rr {
			if lr[row] {
				continue
			}
			if explained, err := removedSince(ctx, lt, table, row); err != nil {
				return err
			} else if !explained {
				r.Mismatches = append(r.Mismatches, table+": a restored row isn't in the live signet")
				break
			}
		}
	}
	// Derived tables, rebuilt from the restored history.
	check, err := memory.CheckDB(restoredPath)
	if err != nil {
		return err
	}
	if len(check.RecordState) > 0 || len(check.ItemIDs) > 0 || check.Validation != "" {
		r.Mismatches = append(r.Mismatches, "derived tables don't rebuild from the restored history")
	}
	if liveNewest != newest {
		r.StateTables = "not comparable: written since the restored point"
		return nil
	}
	for _, table := range stateTables {
		lr, err := tableRows(ctx, lt, table, "", 0)
		if err != nil {
			return err
		}
		rr, err := tableRows(ctx, rt, table, "", 0)
		if err != nil {
			return err
		}
		if len(lr) != len(rr) {
			r.Mismatches = append(r.Mismatches, table+": state rows differ")
			continue
		}
		for row := range lr {
			if !rr[row] {
				r.Mismatches = append(r.Mismatches, table+": state rows differ")
				break
			}
		}
	}
	r.StateTables = "compared"
	return nil
}

// tableRows returns a table's rows in a canonical encoding: every column's
// type and value, a BLOB as its SHA-256. With a governing write, only rows
// whose write is at or before newest count. The first column of each
// encoding is the row's key part used by removedSince.
func tableRows(ctx context.Context, tx *sql.Tx, table, write string, newest int64) (map[string]bool, error) {
	query := "SELECT * FROM " + table + " T"
	if write != "" {
		query = "SELECT T.* FROM " + table + " T WHERE (SELECT rowid FROM writes WHERE write_id = " + write + ") <= ?"
	}
	if table == "probe_questions" {
		// Retiring a probe sets retired_write later, in place.
		query = strings.Replace(query, "T.*", "T.probe_id, T.record_id, T.question, T.write_id", 1)
	}
	var rows *sql.Rows
	var err error
	if write != "" {
		rows, err = tx.QueryContext(ctx, query, newest)
	} else {
		rows, err = tx.QueryContext(ctx, query)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		var b strings.Builder
		for _, v := range vals {
			switch x := v.(type) {
			case []byte:
				sum := sha256.Sum256(x)
				fmt.Fprintf(&b, "b:%s\x1f", hex.EncodeToString(sum[:]))
			case nil:
				b.WriteString("n\x1f")
			default:
				fmt.Fprintf(&b, "%T:%v\x1f", x, x)
			}
		}
		out[b.String()] = true
	}
	return out, rows.Err()
}

// removedSince explains a restored row missing from the live signet: a
// blob the sweep deleted (its unreferenced mark stays), or chain-code text
// a removal deleted.
func removedSince(ctx context.Context, live *sql.Tx, table, row string) (bool, error) {
	key, _, _ := strings.Cut(row, "\x1f")
	_, key, _ = strings.Cut(key, ":")
	var n int
	switch table {
	case "blobs":
		err := live.QueryRowContext(ctx, "SELECT count(*) FROM blob_unreferenced WHERE sha256 = ?", key).Scan(&n)
		return n > 0, err
	case "chaincode_text":
		err := live.QueryRowContext(ctx, "SELECT count(*) FROM chaincode_removals WHERE chaincode_id = ?", key).Scan(&n)
		return n > 0, err
	}
	return false, nil
}
