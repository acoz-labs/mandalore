package memory

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// sqliteStore keeps a signet in signet.db (docs/design/3.0/01-data-model.md)
// under the same 2.x rules: the engine's rules and ranking run unchanged on
// the objects it rebuilds from rows.
//
// Inside a write, the engine reads through the reader pool. The write's
// transaction holds SQLite's write lock from its start, so the committed
// state it reads is exactly the transaction's own view until its first
// insert, and every 2.x write path reads before it writes.
type sqliteStore struct {
	db    *signetdb.Store
	path  string
	local string
	via   signetdb.Via

	mu sync.Mutex // one write at a time in this process
	tx *signetdb.Tx
	// adopting is 1 while an adoption write holds mu. A write that finds
	// mu held by one waits it out (adoptionWait) instead of failing at
	// once: an adoption slice holds the writer at most about a second
	// (08-adopting-foundlings.md), and a client retrying in step with the
	// slices could otherwise be refused every time.
	adopting atomic.Int32

	// migration is set while ImportFrom2x maps a 2.x signet: writes rows
	// come one per 2.x authorship and time (migrationWrites), tagged with
	// the migration, and 2.x's original time strings are kept as instants.
	migration       string
	migrationWrites map[string]string
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

var bg = context.Background()

// DBOptions open a signet.db.
type DBOptions struct {
	// Via names how writes arrive: signetdb.ViaCLI (the default) or ViaMCP.
	Via signetdb.Via
	// LocalDir holds machine-local state (foundling connections and canon
	// snapshots). The default is the database path with ".local" appended.
	LocalDir string
	// ReadOnly opens without changing anything: no schema upgrade, and
	// every write refused.
	ReadOnly bool
	// WriteWait is how long a write waits for another process's write
	// lock before ErrWriterBusy; 0 keeps the default 5 s.
	WriteWait time.Duration
	// NoUpgrade refuses an older schema instead of upgrading it: a command
	// run beside a server never upgrades the server's signet.
	NoUpgrade bool
	// SelfCheckpoint lets SQLite checkpoint the WAL itself: only for a
	// signet no backup shipper checkpoints (signetdb.Options).
	SelfCheckpoint bool
}

// CreateDBInput names a new SQLite signet and its server device.
type CreateDBInput struct {
	SignetID    string // empty makes a new ID
	Name        string
	DeviceID    string
	DeviceLabel string
}

// CreateDB creates a new SQLite signet with the server's own device.
func CreateDB(path string, in CreateDBInput) (*Store, error) {
	s, err := signetdb.Create(bg, path, signetdb.CreateInput{SignetID: in.SignetID, Name: in.Name, DeviceID: in.DeviceID, DeviceLabel: in.DeviceLabel}, signetdb.Options{})
	if err != nil {
		return nil, err
	}
	s.Close()
	return OpenDB(path, DBOptions{})
}

// OpenDB opens a SQLite signet. It behaves as a format 2 signet.
func OpenDB(path string, o DBOptions) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	open := signetdb.Open
	if o.ReadOnly {
		open = signetdb.OpenReadOnly
	}
	db, err := open(bg, abs, signetdb.Options{WriteWait: o.WriteWait, NoUpgrade: o.NoUpgrade, SelfCheckpoint: o.SelfCheckpoint})
	if err != nil {
		return nil, err
	}
	return newDBStore(db, abs, o)
}

// OpenReportDB opens a SQLite signet for a command that only reports: it
// changes nothing, and checks whose a leftover -wal is (sqlstore.OpenReport).
// name is the signet's database in messages; record is the server's record
// of its files, or "".
func OpenReportDB(path, name, record string) (*Store, sqlstore.Log, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, sqlstore.Log{}, err
	}
	db, log, err := signetdb.OpenReport(bg, abs, name, record, signetdb.Options{})
	if err != nil {
		return nil, log, err
	}
	s, err := newDBStore(db, abs, DBOptions{ReadOnly: true})
	return s, log, err
}

func newDBStore(db *signetdb.Store, abs string, o DBOptions) (*Store, error) {
	b := &sqliteStore{db: db, path: abs, local: o.LocalDir, via: o.Via}
	if b.via == "" {
		b.via = signetdb.ViaCLI
	}
	if b.local == "" {
		b.local = abs + ".local"
	}
	s := &Store{Root: abs, Signet: Signet{Version: 2}, db: b}
	var err error
	if s.Signet.ID, err = db.Meta(bg, "signet_id"); err == nil {
		s.Signet.Name, err = db.Meta(bg, "name")
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close releases a SQLite signet's connections; a file signet holds none.
func (s *Store) Close() error {
	if s.db == nil {
		return nil
	}
	return s.db.db.Close()
}

// IsDB reports whether the store is a SQLite signet.
func (s *Store) IsDB() bool { return s.db != nil }

// committed describes a write transaction for the read cache: the
// signet's version when the write took the write lock, the write's own
// version, and the records it touched.
type committed struct {
	before, after int64
	wrote         bool // a writes row was stored
	whole         bool // the write may touch any record (a migration)
	touched       recordSet
	any           bool // touched names at least one record
}

// lock runs fn as one write transaction. A second write in this process
// gets ErrWriterBusy, as a second 2.x writer does.
func (b *sqliteStore) lock(fn func() error) (committed, error) {
	return b.lockAs(fn, false)
}

// lockAs is lock; an adoption write counts itself in adopting while it
// holds mu, so other writes wait it out. An adoption write waits for mu up
// to adoptionWait behind any write (several sources sync at once), but
// counts only once it holds mu.
func (b *sqliteStore) lockAs(fn func() error, adoption bool) (committed, error) {
	var c committed
	if adoption {
		if !b.mu.TryLock() && !b.waitFor(adoptionWait) {
			return c, ErrWriterBusy
		}
		b.adopting.Add(1)
		defer func() { b.mu.Unlock(); b.adopting.Add(-1) }()
	} else {
		if !b.mu.TryLock() && !b.waitOutAdoption() {
			return c, ErrWriterBusy
		}
		defer b.mu.Unlock()
	}
	err := b.db.Transact(bg, func(tx *signetdb.Tx) error {
		b.tx = tx
		defer func() { b.tx = nil }()
		// The transaction holds the write lock from its start, so this is
		// the version the write builds on.
		if err := tx.QueryRowContext(bg, "SELECT coalesce(max(rowid), 0) FROM writes").Scan(&c.before); err != nil {
			return err
		}
		if err := fn(); err != nil {
			return err
		}
		if tx.WriteID == "" {
			return nil
		}
		c.wrote, c.whole = true, b.migration != ""
		if err := tx.QueryRowContext(bg, "SELECT rowid FROM writes WHERE write_id = ?", tx.WriteID).Scan(&c.after); err != nil {
			return err
		}
		if !c.whole {
			var err error
			if c.touched, c.any, err = touchedBy(tx, tx.WriteID); err != nil {
				return err
			}
		}
		return b.refreshDerived(tx, c)
	})
	if signetdb.IsBusy(err) {
		// Another process held the write lock past the busy timeout: the
		// same refusal a second 2.x writer gets.
		return c, ErrWriterBusy
	}
	return c, err
}

// adoptionWait bounds how long a write waits out adoption writes: longer
// than one slice's bound, so a write never fails behind a single slice.
const adoptionWait = 2 * time.Second

// waitOutAdoption takes mu once the adoption writes holding it are done,
// within adoptionWait. A write behind anything else (a nested write, a
// tool write) still fails at once.
func (b *sqliteStore) waitOutAdoption() bool {
	deadline := time.Now().Add(adoptionWait)
	for {
		if b.mu.TryLock() {
			return true
		}
		if b.adopting.Load() == 0 || time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

// waitFor takes mu within d.
func (b *sqliteStore) waitFor(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for !b.mu.TryLock() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return true
}

// readTx runs a loader's queries in one read transaction, so they all see
// one committed snapshot.
func readTx[T any](b *sqliteStore, load func(querier) (T, error)) (T, error) {
	var zero T
	tx, err := b.db.Reader().BeginTx(bg, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	return load(tx)
}

func (b *sqliteStore) writing() (*signetdb.Tx, error) {
	if b.tx == nil {
		return nil, errors.New("signet write outside the writer lock")
	}
	return b.tx, nil
}

// version changes with every committed write, so a sole writer's read
// cache can tell when another process wrote.
func (b *sqliteStore) version() (int64, error) {
	var v sql.NullInt64
	err := b.db.Reader().QueryRowContext(bg, "SELECT max(rowid) FROM writes").Scan(&v)
	return v.Int64, err
}

// Times are stored as Unix nanoseconds and read back in UTC RFC 3339, which
// is how the engine writes them. A time that wouldn't read back the same is
// refused rather than silently rewritten.
func nanos(value string) (int64, error) {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return 0, err
	}
	if formatNanos(t.UnixNano()) != value {
		return 0, fmt.Errorf("time %q must be UTC RFC 3339 to store in signet.db", value)
	}
	return t.UnixNano(), nil
}

func formatNanos(ns int64) string { return time.Unix(0, ns).UTC().Format(time.RFC3339Nano) }

func scopeKey(s Scope) string { return s.Kind + ":" + s.ID }

// ScopeKey is a scope's key in signet.db's scopes table ("project:garden").
func ScopeKey(s Scope) string { return scopeKey(s) }

func parseScope(key string) (Scope, error) {
	kind, id, ok := strings.Cut(key, ":")
	if !ok {
		return Scope{}, fmt.Errorf("invalid stored scope %q", key)
	}
	return Scope{Kind: kind, ID: id}, nil
}

func text(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func textPtr(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

func ptr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

// ---- provenance --------------------------------------------------------

type writeRow struct {
	at        int64
	device    string
	actor     sql.NullString
	harness   sql.NullString
	model     sql.NullString
	transport sql.NullString
}

func (w writeRow) authorship() Authorship {
	return Authorship{DeviceID: w.device, Actor: w.actor.String, Harness: w.harness.String, Model: ptr(w.model), SessionID: ptr(w.transport)}
}

func loadWrites(q querier) (map[string]writeRow, error) { return loadWritesWhere(q, "") }

// loadWritesWhere reads the writes rows that match a condition on
// write_id, or every row for "".
func loadWritesWhere(q querier, cond string, args ...any) (map[string]writeRow, error) {
	query := "SELECT write_id, at, device_id, actor, harness, model, transport_session FROM writes"
	if cond != "" {
		query += " WHERE " + cond
	}
	rows, err := q.QueryContext(bg, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]writeRow{}
	for rows.Next() {
		var id string
		var w writeRow
		if err := rows.Scan(&id, &w.at, &w.device, &w.actor, &w.harness, &w.model, &w.transport); err != nil {
			return nil, err
		}
		out[id] = w
	}
	return out, rows.Err()
}

// record inserts (or reuses) the transaction's writes row for an author
// and time.
func (b *sqliteStore) record(tx *signetdb.Tx, a Authorship, at string) error {
	ns, err := b.ns(at)
	if err != nil {
		return err
	}
	actor := a.Actor
	if b.migration != "" {
		return b.migrationRecord(tx, signetdb.Provenance{DeviceID: a.DeviceID, Actor: &actor, Harness: a.Harness, Model: a.Model, TransportSession: a.SessionID}, ns)
	}
	via := b.via
	if a.Via != "" {
		via = a.Via
	}
	return tx.Record(signetdb.Provenance{DeviceID: a.DeviceID, Actor: &actor, Harness: a.Harness, Model: a.Model, TransportSession: a.SessionID, Via: via, JobID: a.JobID}, ns)
}

// ns parses a stored time: strictly UTC for new writes, any RFC 3339 for a
// migration, whose original strings stay in import_files.
func (b *sqliteStore) ns(value string) (int64, error) {
	if b.migration == "" {
		return nanos(value)
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	return t.UnixNano(), err
}

// migrationRecord points the transaction at the writes row for one 2.x
// authorship and time, inserting it the first time.
func (b *sqliteStore) migrationRecord(tx *signetdb.Tx, p signetdb.Provenance, ns int64) error {
	p.Via, p.MigrationID = signetdb.ViaMigration, b.migration
	raw, err := json.Marshal([]any{p, ns})
	if err != nil {
		return err
	}
	key := string(raw)
	id, ok := b.migrationWrites[key]
	if !ok {
		if id, err = tx.MigrationWrite(p, ns); err != nil {
			return err
		}
		b.migrationWrites[key] = id
	}
	tx.WriteID, tx.At = id, ns
	return nil
}

func derefOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (b *sqliteStore) systemRecord(tx *signetdb.Tx) error {
	device, err := b.db.Meta(bg, "server_device_id")
	if err != nil {
		return err
	}
	actor := signetdb.SystemActor
	return tx.Record(signetdb.Provenance{DeviceID: device, Actor: &actor, Via: signetdb.ViaSystem}, time.Now().UnixNano())
}

func ensureScope(tx *signetdb.Tx, s Scope) error {
	_, err := tx.ExecContext(bg, `INSERT INTO scopes (scope, kind, id, created_write) SELECT ?, ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM scopes WHERE scope = ?1)`, scopeKey(s), s.Kind, s.ID, tx.WriteID)
	return err
}

func itemID(tx *signetdb.Tx, id, kind string) error {
	_, err := tx.ExecContext(bg, "INSERT INTO item_ids (id, type) VALUES (?, ?) ON CONFLICT DO NOTHING", id, kind)
	return err
}

func link(tx *signetdb.Tx, table, a, bcol, id string, ids []string) error {
	for _, other := range ids {
		if _, err := tx.ExecContext(bg, fmt.Sprintf("INSERT INTO %s (%s, %s) VALUES (?, ?)", table, a, bcol), id, other); err != nil {
			return err
		}
	}
	return nil
}

// links reads a two-column link table into lists by the first column,
// sorted: 2.x gives these lists no order.
func links(q querier, table, a, bcol string) (map[string][]string, error) {
	return linksWhere(q, table, a, bcol, "")
}

// linksWhere is links for the rows whose first column matches a condition,
// or every row for "".
func linksWhere(q querier, table, a, bcol, cond string, args ...any) (map[string][]string, error) {
	where := ""
	if cond != "" {
		where = " WHERE " + cond
	}
	rows, err := q.QueryContext(bg, fmt.Sprintf("SELECT %s, %s FROM %s%s ORDER BY %[1]s, %[2]s", a, bcol, table, where), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var x, y string
		if err := rows.Scan(&x, &y); err != nil {
			return nil, err
		}
		out[x] = append(out[x], y)
	}
	return out, rows.Err()
}

func list(m map[string][]string, id string) []string {
	if v := m[id]; v != nil {
		return v
	}
	return []string{}
}

// ---- devices and sources ---------------------------------------------

func (b *sqliteStore) device(q querier, id string) (Device, error) {
	d := Device{Version: 1, ID: id}
	err := q.QueryRowContext(bg, "SELECT label FROM devices WHERE device_id = ?", id).Scan(&d.Label)
	if errors.Is(err, sql.ErrNoRows) {
		return d, fmt.Errorf("%w %s: %w", ErrUnknownDevice, id, os.ErrNotExist)
	}
	return d, err
}

func (b *sqliteStore) deviceIDs() ([]string, error) {
	rows, err := b.db.Reader().QueryContext(bg, "SELECT device_id FROM devices ORDER BY device_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// putDevice adds a device, and leaves one already there as it is.
func (b *sqliteStore) putDevice(d Device) error {
	tx, err := b.writing()
	if err != nil {
		return err
	}
	var at any // 2.x device files hold no time
	if b.migration == "" {
		at = time.Now().UnixNano()
	}
	r, err := tx.ExecContext(bg, `INSERT INTO devices (device_id, label, enrolled_at) SELECT ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM devices WHERE device_id = ?1)`, d.ID, d.Label, at)
	if err != nil || b.migration != "" {
		return err
	}
	if n, err := r.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return b.systemRecord(tx)
}

const sourceColumns = "s.source_ref, s.kind, s.summary, s.external_origin, w.device_id, w.at FROM evidence_sources s JOIN writes w ON w.write_id = s.write_id"

func scanSource(row interface{ Scan(...any) error }) (Source, error) {
	src := Source{Version: 1}
	var origin sql.NullString
	var at int64
	if err := row.Scan(&src.ID, &src.Kind, &src.Summary, &origin, &src.DeviceID, &at); err != nil {
		return src, err
	}
	src.RecordedAt = formatNanos(at)
	if origin.Valid {
		src.ExternalOrigin = &ExternalOrigin{}
		if err := strictDecode([]byte(origin.String), src.ExternalOrigin); err != nil {
			return src, err
		}
		// Only the form putSource writes: foundling promotion finds origins
		// by SQLite's json_extract, which reads keys and duplicates
		// differently from Go, so another form could hide a withheld
		// record from it. Import and the database check read sources here,
		// so they refuse such a row (#320 review).
		canonical, err := json.Marshal(src.ExternalOrigin)
		if err != nil {
			return src, err
		}
		if string(canonical) != origin.String {
			return src, fmt.Errorf("source %s: stored external origin isn't in its canonical form", src.ID)
		}
	}
	return src, nil
}

func (b *sqliteStore) source(id string) (Source, error) {
	src, err := scanSource(b.db.Reader().QueryRowContext(bg, "SELECT "+sourceColumns+" WHERE s.source_ref = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return src, fmt.Errorf("source %s: %w", id, os.ErrNotExist)
	}
	return src, err
}

func (b *sqliteStore) sources() ([]Source, error) { return readTx(b, loadSources) }

func loadSources(q querier) ([]Source, error) {
	rows, err := q.QueryContext(bg, "SELECT "+sourceColumns+" ORDER BY s.source_ref")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Source{}
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	return out, rows.Err()
}

// putSource stores evidence under the transaction's writes row, which a
// revision saved with it has already recorded with the same device and time.
func (b *sqliteStore) putSource(src Source) error {
	tx, err := b.writing()
	if err != nil {
		return err
	}
	if b.migration != "" {
		// 2.x source evidence recorded no actor (the note's mapping).
		ns, err := b.ns(src.RecordedAt)
		if err != nil {
			return err
		}
		if err := b.migrationRecord(tx, signetdb.Provenance{DeviceID: src.DeviceID}, ns); err != nil {
			return err
		}
	} else if tx.WriteID == "" {
		actor := signetdb.SystemActor
		ns, err := nanos(src.RecordedAt)
		if err != nil {
			return err
		}
		if err := tx.Record(signetdb.Provenance{DeviceID: src.DeviceID, Actor: &actor, Via: b.via}, ns); err != nil {
			return err
		}
	} else if ns, err := nanos(src.RecordedAt); err != nil || ns != tx.At || src.DeviceID != tx.DeviceID() {
		return errors.New("evidence and its revision must share one write")
	}
	var origin any
	if src.ExternalOrigin != nil {
		raw, err := json.Marshal(src.ExternalOrigin)
		if err != nil {
			return err
		}
		origin = string(raw)
	}
	if _, err := tx.ExecContext(bg, "INSERT INTO evidence_sources (source_ref, kind, summary, external_origin, write_id) VALUES (?, ?, ?, ?, ?)",
		src.ID, src.Kind, src.Summary, origin, tx.WriteID); err != nil {
		return err
	}
	return itemID(tx, src.ID, "source")
}

func strictDecode(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	d.UseNumber()
	return d.Decode(out)
}

// ---- revisions ----------------------------------------------------------

func (b *sqliteStore) revisions() ([]Revision, error) { return readTx(b, loadRevisions) }

func loadRevisions(q querier) ([]Revision, error) { return loadRevisionsOf(q, recordSet{}) }

// recordSet narrows a history loader to some records: a condition on a
// record_id column and its arguments. The zero value loads every record.
type recordSet struct {
	cond string
	args []any
}

// oneRecord is the history of one record.
func oneRecord(id string) recordSet { return recordSet{"record_id = ?", []any{id}} }

// on is the set's condition on an owner table's key column: the rows of
// table whose record is in the set, or "" for every row.
func (r recordSet) on(key, table string) string {
	if r.cond == "" {
		return ""
	}
	return fmt.Sprintf("%s IN (SELECT %[1]s FROM %s WHERE %s)", key, table, r.cond)
}

func loadRevisionsOf(q querier, set recordSet) ([]Revision, error) {
	parents, err := linksWhere(q, "revision_parents", "revision_id", "parent_id", set.on("revision_id", "revisions"), set.args...)
	if err != nil {
		return nil, err
	}
	sources, err := linksWhere(q, "revision_sources", "revision_id", "source_ref", set.on("revision_id", "revisions"), set.args...)
	if err != nil {
		return nil, err
	}
	refs, err := linksWhere(q, "revision_visibility_refs", "revision_id", "event_id", set.on("revision_id", "revisions"), set.args...)
	if err != nil {
		return nil, err
	}
	writes, err := loadWritesWhere(q, set.on("write_id", "revisions"), set.args...)
	if err != nil {
		return nil, err
	}
	where := ""
	if set.cond != "" {
		where = "WHERE r." + set.cond
	}
	rows, err := q.QueryContext(bg, `SELECT r.revision_id, r.record_id, rec.kind, rec.saved_scope, r.summary, r.body, r.sensitivity,
		r.volatility, r.basis, r.confidence, r.effective_from, r.last_verified_at, r.change_reason, r.extensions, r.origin_schema, r.write_id
		FROM revisions r JOIN records rec ON rec.record_id = r.record_id `+where+` ORDER BY r.record_id, r.revision_id`, set.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Revision{}
	for rows.Next() {
		work.revisions.Add(1)
		var r Revision
		var scope, writeID string
		var effective int64
		var verified sql.NullInt64
		var ext sql.NullString
		if err := rows.Scan(&r.ID, &r.RecordID, &r.Kind, &scope, &r.Summary, &r.Body, &r.Sensitivity, &r.Volatility,
			&r.Evidence.Basis, &r.Evidence.Confidence, &effective, &verified, &r.ChangeReason, &ext, &r.Version, &writeID); err != nil {
			return nil, err
		}
		if r.Scope, err = parseScope(scope); err != nil {
			return nil, err
		}
		w := writes[writeID]
		r.RecordedAt, r.Authorship = formatNanos(w.at), w.authorship()
		r.EffectiveFrom = formatNanos(effective)
		if verified.Valid {
			v := formatNanos(verified.Int64)
			r.LastVerifiedAt = &v
		}
		if ext.Valid {
			if err := strictDecode([]byte(ext.String), &r.Extensions); err != nil {
				return nil, err
			}
		}
		r.Supersedes, r.Evidence.SourceRefs = list(parents, r.ID), list(sources, r.ID)
		if r.Version >= 2 {
			v := list(refs, r.ID)
			r.VisibilityRefs = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (b *sqliteStore) revision(recordID, id string) (Revision, error) {
	all, err := b.revisions()
	if err != nil {
		return Revision{}, err
	}
	for _, r := range all {
		if r.ID == id && r.RecordID == recordID {
			return r, nil
		}
	}
	return Revision{}, fmt.Errorf("revision %s: %w", id, os.ErrNotExist)
}

func (b *sqliteStore) putRevision(r Revision) error {
	tx, err := b.writing()
	if err != nil {
		return err
	}
	if err := b.record(tx, r.Authorship, r.RecordedAt); err != nil {
		return err
	}
	effective, err := b.ns(r.EffectiveFrom)
	if err != nil {
		return err
	}
	var verified any
	if r.LastVerifiedAt != nil {
		v, err := b.ns(*r.LastVerifiedAt)
		if err != nil {
			return err
		}
		verified = v
	}
	var ext any
	if r.Extensions != nil {
		raw, err := json.Marshal(r.Extensions)
		if err != nil {
			return err
		}
		ext = string(raw)
	}
	if (r.Version >= 2) != (r.VisibilityRefs != nil) {
		return errors.New("visibility references follow the revision schema")
	}
	if err := ensureScope(tx, r.Scope); err != nil {
		return err
	}
	if _, err := tx.ExecContext(bg, `INSERT INTO records (record_id, kind, saved_scope, created_write) SELECT ?, ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM records WHERE record_id = ?1)`, r.RecordID, r.Kind, scopeKey(r.Scope), tx.WriteID); err != nil {
		return err
	}
	// A revision keeps its record's kind and saved scope; the row holds them
	// once, so a revision that disagrees would be rewritten on read.
	var kind, saved string
	if err := tx.QueryRowContext(bg, "SELECT kind, saved_scope FROM records WHERE record_id = ?", r.RecordID).Scan(&kind, &saved); err != nil {
		return err
	}
	if kind != r.Kind || saved != scopeKey(r.Scope) {
		return fmt.Errorf("revision %s changes its record's kind or scope", r.ID)
	}
	if _, err := tx.ExecContext(bg, `INSERT INTO revisions (revision_id, record_id, summary, body, sensitivity, volatility, basis,
		confidence, effective_from, last_verified_at, change_reason, extensions, origin_schema, write_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, r.ID, r.RecordID, r.Summary, r.Body, r.Sensitivity, r.Volatility,
		r.Evidence.Basis, r.Evidence.Confidence, effective, verified, r.ChangeReason, ext, r.Version, tx.WriteID); err != nil {
		return err
	}
	if err := link(tx, "revision_parents", "revision_id", "parent_id", r.ID, r.Supersedes); err != nil {
		return err
	}
	if err := link(tx, "revision_sources", "revision_id", "source_ref", r.ID, r.Evidence.SourceRefs); err != nil {
		return err
	}
	if r.VisibilityRefs != nil {
		if err := link(tx, "revision_visibility_refs", "revision_id", "event_id", r.ID, *r.VisibilityRefs); err != nil {
			return err
		}
	}
	if err := itemID(tx, r.RecordID, "record"); err != nil {
		return err
	}
	if r.cite != nil {
		from := r.Supersedes
		if r.cite.carryFrom != nil {
			from = r.cite.carryFrom
		}
		parents := make([]citeOwner, len(from))
		for i, p := range from {
			parents[i] = citeOwner{revision: p}
		}
		dropped, err := putCitations(tx, citeOwner{revision: r.ID}, r.cite.cites, parents)
		if err != nil {
			return err
		}
		r.cite.dropped = dropped
	}
	if r.link != nil && len(r.link.links) > 0 {
		ids, err := putLinks(tx, r.RecordID, r.link.links)
		if err != nil {
			return err
		}
		r.link.ids = ids
	}
	return itemID(tx, r.ID, "revision")
}

// putSourced stores a revision and its evidence in one write.
func (b *sqliteStore) putSourced(r Revision, src Source) error {
	tx, err := b.writing()
	if err != nil {
		return err
	}
	if err := b.record(tx, r.Authorship, r.RecordedAt); err != nil {
		return err
	}
	if err := b.putSource(src); err != nil {
		return err
	}
	return b.putRevision(r)
}

// ---- visibility and moves ---------------------------------------------

func (b *sqliteStore) visibilityEvents() ([]VisibilityEvent, error) {
	return readTx(b, loadVisibilityEvents)
}

func loadVisibilityEvents(q querier) ([]VisibilityEvent, error) {
	return loadVisibilityEventsOf(q, recordSet{})
}

func loadVisibilityEventsOf(q querier, set recordSet) ([]VisibilityEvent, error) {
	parents, err := linksWhere(q, "visibility_event_parents", "event_id", "parent_id", set.on("event_id", "visibility_events"), set.args...)
	if err != nil {
		return nil, err
	}
	observed, err := linksWhere(q, "visibility_event_observed", "event_id", "revision_id", set.on("event_id", "visibility_events"), set.args...)
	if err != nil {
		return nil, err
	}
	writes, err := loadWritesWhere(q, set.on("write_id", "visibility_events"), set.args...)
	if err != nil {
		return nil, err
	}
	where := ""
	if set.cond != "" {
		where = " WHERE " + set.cond
	}
	rows, err := q.QueryContext(bg, "SELECT event_id, record_id, action, reason, write_id FROM visibility_events"+where+" ORDER BY event_id", set.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []VisibilityEvent{}
	for rows.Next() {
		work.events.Add(1)
		e := VisibilityEvent{Version: 1}
		var writeID string
		if err := rows.Scan(&e.ID, &e.RecordID, &e.Action, &e.Reason, &writeID); err != nil {
			return nil, err
		}
		w := writes[writeID]
		e.RecordedAt, e.Authorship = formatNanos(w.at), w.authorship()
		e.Observed, e.Parents = list(observed, e.ID), list(parents, e.ID)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (b *sqliteStore) putVisibility(e VisibilityEvent) error {
	tx, err := b.writing()
	if err != nil {
		return err
	}
	if err := b.record(tx, e.Authorship, e.RecordedAt); err != nil {
		return err
	}
	if _, err := tx.ExecContext(bg, "INSERT INTO visibility_events (event_id, record_id, action, reason, write_id) VALUES (?, ?, ?, ?, ?)",
		e.ID, e.RecordID, e.Action, e.Reason, tx.WriteID); err != nil {
		return err
	}
	if err := link(tx, "visibility_event_parents", "event_id", "parent_id", e.ID, e.Parents); err != nil {
		return err
	}
	if err := link(tx, "visibility_event_observed", "event_id", "revision_id", e.ID, e.Observed); err != nil {
		return err
	}
	if e.Action == "restore" {
		// The restored heads cite again: a hidden chain code they cite is
		// served again (#415).
		heads, err := json.Marshal(e.Observed)
		if err != nil {
			return err
		}
		if err := unhideQuery(tx, sqlCitedByRevisions, string(heads)); err != nil {
			return err
		}
	}
	return itemID(tx, e.ID, "visibility")
}

func (b *sqliteStore) moves() ([]RecordMove, error) { return readTx(b, loadMoves) }

func loadMoves(q querier) ([]RecordMove, error) { return loadMovesOf(q, recordSet{}) }

func loadMovesOf(q querier, set recordSet) ([]RecordMove, error) {
	parents, err := linksWhere(q, "record_move_parents", "move_id", "parent_id", set.on("move_id", "record_moves"), set.args...)
	if err != nil {
		return nil, err
	}
	observed, err := linksWhere(q, "record_move_observed", "move_id", "revision_id", set.on("move_id", "record_moves"), set.args...)
	if err != nil {
		return nil, err
	}
	writes, err := loadWritesWhere(q, set.on("write_id", "record_moves"), set.args...)
	if err != nil {
		return nil, err
	}
	where := ""
	if set.cond != "" {
		where = " WHERE " + set.cond
	}
	rows, err := q.QueryContext(bg, "SELECT move_id, record_id, to_scope, reason, write_id FROM record_moves"+where+" ORDER BY move_id", set.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RecordMove{}
	for rows.Next() {
		work.moves.Add(1)
		m := RecordMove{Version: 1}
		var scope, writeID string
		if err := rows.Scan(&m.ID, &m.RecordID, &scope, &m.Reason, &writeID); err != nil {
			return nil, err
		}
		if m.Scope, err = parseScope(scope); err != nil {
			return nil, err
		}
		w := writes[writeID]
		m.RecordedAt, m.Authorship = formatNanos(w.at), w.authorship()
		m.Observed, m.Parents = list(observed, m.ID), list(parents, m.ID)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (b *sqliteStore) putMove(m RecordMove) error {
	tx, err := b.writing()
	if err != nil {
		return err
	}
	if err := b.record(tx, m.Authorship, m.RecordedAt); err != nil {
		return err
	}
	if err := ensureScope(tx, m.Scope); err != nil {
		return err
	}
	if _, err := tx.ExecContext(bg, "INSERT INTO record_moves (move_id, record_id, to_scope, reason, write_id) VALUES (?, ?, ?, ?, ?)",
		m.ID, m.RecordID, scopeKey(m.Scope), m.Reason, tx.WriteID); err != nil {
		return err
	}
	if err := link(tx, "record_move_parents", "move_id", "parent_id", m.ID, m.Parents); err != nil {
		return err
	}
	if err := link(tx, "record_move_observed", "move_id", "revision_id", m.ID, m.Observed); err != nil {
		return err
	}
	return itemID(tx, m.ID, "move")
}

// ---- labels and journal -------------------------------------------------

func (b *sqliteStore) labels() ([]ScopeLabel, error) { return readTx(b, loadLabels) }

func loadLabels(q querier) ([]ScopeLabel, error) {
	parents, err := links(q, "bounty_label_parents", "label_id", "parent_id")
	if err != nil {
		return nil, err
	}
	writes, err := loadWrites(q)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(bg, "SELECT label_id, scope, name, description, change_reason, write_id FROM bounty_labels ORDER BY scope, label_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ScopeLabel{}
	for rows.Next() {
		l := ScopeLabel{Version: 1}
		var scope, writeID string
		if err := rows.Scan(&l.ID, &scope, &l.Name, &l.Description, &l.ChangeReason, &writeID); err != nil {
			return nil, err
		}
		if l.Scope, err = parseScope(scope); err != nil {
			return nil, err
		}
		w := writes[writeID]
		l.RecordedAt, l.Authorship = formatNanos(w.at), w.authorship()
		l.Supersedes = list(parents, l.ID)
		out = append(out, l)
	}
	return out, rows.Err()
}

func (b *sqliteStore) putLabel(l ScopeLabel) error {
	tx, err := b.writing()
	if err != nil {
		return err
	}
	if err := b.record(tx, l.Authorship, l.RecordedAt); err != nil {
		return err
	}
	if err := ensureScope(tx, l.Scope); err != nil {
		return err
	}
	if _, err := tx.ExecContext(bg, "INSERT INTO bounty_labels (label_id, scope, name, description, change_reason, write_id) VALUES (?, ?, ?, ?, ?, ?)",
		l.ID, scopeKey(l.Scope), l.Name, l.Description, l.ChangeReason, tx.WriteID); err != nil {
		return err
	}
	if err := link(tx, "bounty_label_parents", "label_id", "parent_id", l.ID, l.Supersedes); err != nil {
		return err
	}
	return itemID(tx, l.ID, "label")
}

func (b *sqliteStore) journal() ([]JournalEntry, error) { return readTx(b, loadJournal) }

func loadJournal(q querier) ([]JournalEntry, error) {
	writes, err := loadWrites(q)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(bg, "SELECT entry_id, scope, kind, summary, write_id FROM journal_entries ORDER BY entry_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []JournalEntry{}
	for rows.Next() {
		e := JournalEntry{Version: 1}
		var scope sql.NullString
		var writeID string
		if err := rows.Scan(&e.ID, &scope, &e.Kind, &e.Summary, &writeID); err != nil {
			return nil, err
		}
		if scope.Valid {
			s, err := parseScope(scope.String)
			if err != nil {
				return nil, err
			}
			e.Version, e.Scope = 2, &s
		}
		w := writes[writeID]
		e.RecordedAt, e.Authorship = formatNanos(w.at), w.authorship()
		out = append(out, e)
	}
	return out, rows.Err()
}

func (b *sqliteStore) putJournal(e JournalEntry) error {
	tx, err := b.writing()
	if err != nil {
		return err
	}
	if err := b.record(tx, e.Authorship, e.RecordedAt); err != nil {
		return err
	}
	var scope any
	if e.Scope != nil {
		if err := ensureScope(tx, *e.Scope); err != nil {
			return err
		}
		scope = scopeKey(*e.Scope)
	}
	if _, err := tx.ExecContext(bg, "INSERT INTO journal_entries (entry_id, scope, kind, summary, write_id) VALUES (?, ?, ?, ?, ?)",
		e.ID, scope, e.Kind, e.Summary, tx.WriteID); err != nil {
		return err
	}
	if err := searchindex.IndexJournal(bg, tx, e.ID); err != nil {
		return err
	}
	return itemID(tx, e.ID, "journal")
}

// ---- foundling registrations ---------------------------------------------

func (b *sqliteStore) registrations() ([]FoundlingRegistration, error) {
	return readTx(b, loadRegistrations)
}

func loadRegistrations(q querier) ([]FoundlingRegistration, error) {
	parents, err := links(q, "adoption_source_revision_parents", "revision_id", "parent_id")
	if err != nil {
		return nil, err
	}
	writes, err := loadWrites(q)
	if err != nil {
		return nil, err
	}
	// 3.0 settings revisions (schema version 3, `mandalore adopt`) aren't
	// 2.x registrations; the 2.x foundling tools see only those.
	rows, err := q.QueryContext(bg, `SELECT revision_id, source_id, schema_version, name, description, mode, branch, source_signet_id,
		source_kind, locator, pin_algorithm, pin, state, change_reason, write_id FROM adoption_source_revisions
		WHERE schema_version < 3 ORDER BY revision_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FoundlingRegistration{}
	for rows.Next() {
		work.registrations.Add(1)
		var r FoundlingRegistration
		var mode, branch, signet, kind, locator, alg, pin sql.NullString
		var writeID string
		if err := rows.Scan(&r.ID, &r.FoundlingID, &r.Version, &r.Name, &r.Description, &mode, &branch, &signet,
			&kind, &locator, &alg, &pin, &r.State, &r.ChangeReason, &writeID); err != nil {
			return nil, err
		}
		r.Mode, r.Branch, r.SourceSignetID = mode.String, branch.String, signet.String
		r.Source = FoundlingSource{Kind: kind.String, Locator: locator.String}
		r.Pin = SourcePin{Algorithm: alg.String, Value: pin.String}
		w := writes[writeID]
		r.RecordedAt, r.Authorship = formatNanos(w.at), w.authorship()
		r.Supersedes = list(parents, r.ID)
		out = append(out, r)
	}
	return out, rows.Err()
}

// putRegistration stores a registration revision and keeps the foundling's
// adoption source in step with its heads (docs/design/3.0/01-data-model.md,
// "Mapping"): one head gives the source its settings, several pause it.
func (b *sqliteStore) putRegistration(r FoundlingRegistration, existing []FoundlingRegistration) error {
	tx, err := b.writing()
	if err != nil {
		return err
	}
	// A source `mandalore adopt` has changed or removed is the 3.0
	// commands' now: a 2.x registration must not set it back.
	var adopted int
	if err := tx.QueryRowContext(bg, `SELECT count(*) FROM adoption_source_revisions WHERE source_id = ? AND schema_version >= 3`, r.FoundlingID).Scan(&adopted); err != nil {
		return err
	}
	if adopted > 0 {
		return ErrAdoptManaged
	}
	if err := b.record(tx, r.Authorship, r.RecordedAt); err != nil {
		return err
	}
	superseded := map[string]bool{}
	mine := []FoundlingRegistration{}
	for _, item := range append(append([]FoundlingRegistration{}, existing...), r) {
		if item.FoundlingID != r.FoundlingID {
			continue
		}
		mine = append(mine, item)
		for _, p := range item.Supersedes {
			superseded[p] = true
		}
	}
	heads := []FoundlingRegistration{}
	for _, item := range mine {
		if !superseded[item.ID] {
			heads = append(heads, item)
		}
	}
	head := heads[0]
	state := map[string]string{"active": "active", "disconnected": "paused"}[head.State]
	if len(heads) > 1 || state == "" {
		state = "paused"
	}
	adapter := "signet2"
	if head.EffectiveMode() != "canon" {
		adapter = map[string]string{"git": "git", "local": "folder"}[head.Source.Kind]
	}
	if _, err := tx.ExecContext(bg, `INSERT INTO adoption_sources (source_id, name, description, adapter, mode, locator, branch,
		expected_signet_id, pin_algorithm, pin, in_context, state, created_write, updated_write)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)
		ON CONFLICT (source_id) DO UPDATE SET name = excluded.name, description = excluded.description, adapter = excluded.adapter,
		mode = excluded.mode, locator = excluded.locator, branch = excluded.branch, expected_signet_id = excluded.expected_signet_id,
		pin_algorithm = excluded.pin_algorithm, pin = excluded.pin, state = excluded.state, updated_write = excluded.updated_write`,
		r.FoundlingID, head.Name, head.Description, adapter, head.EffectiveMode(), text(head.Source.Locator), text(head.Branch),
		text(head.SourceSignetID), text(head.Pin.Algorithm), text(head.Pin.Value), state, tx.WriteID, tx.WriteID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(bg, `INSERT INTO adoption_source_revisions (revision_id, source_id, schema_version, name, description,
		mode, branch, source_signet_id, source_kind, locator, pin_algorithm, pin, state, change_reason, write_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, r.ID, r.FoundlingID, r.Version, r.Name, r.Description,
		text(r.Mode), text(r.Branch), text(r.SourceSignetID), text(r.Source.Kind), text(r.Source.Locator),
		text(r.Pin.Algorithm), text(r.Pin.Value), r.State, r.ChangeReason, tx.WriteID); err != nil {
		return err
	}
	if err := link(tx, "adoption_source_revision_parents", "revision_id", "parent_id", r.ID, r.Supersedes); err != nil {
		return err
	}
	return itemID(tx, r.ID, "registration")
}

// ---- request receipts ---------------------------------------------------

// request reads a stored idempotency intent by its key's name.
func (b *sqliteStore) request(name string, out *writeIntent) error {
	var raw string
	err := b.db.Reader().QueryRowContext(bg, "SELECT result FROM requests WHERE request_key = ?", name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("request %s: %w", name, os.ErrNotExist)
	}
	if err != nil {
		return err
	}
	return strictDecode([]byte(raw), out)
}

func (b *sqliteStore) putRequest(name, tool string, intent writeIntent) error {
	tx, err := b.writing()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(bg, "INSERT INTO requests (request_key, tool, digest, result, at) VALUES (?, ?, ?, ?, ?)",
		name, tool, intent.Digest, string(raw), time.Now().UnixNano())
	return err
}

// ---- derived tables -----------------------------------------------------

type stateRow struct {
	heads         string
	scope         sql.NullString
	visibility    string
	content, move bool
}

// deriveStates computes record_state from history through q, with the 2.x
// rules the engine reads by.
func deriveStates(q querier, signetID string) (map[string]stateRow, error) {
	return deriveStatesOf(q, signetID, recordSet{})
}

// deriveStatesOf derives record_state for a set of records only. A record's
// state depends on its own revisions, events and moves alone.
func deriveStatesOf(q querier, signetID string, set recordSet) (map[string]stateRow, error) {
	records, err := loadRevisionsOf(q, set)
	if err != nil {
		return nil, err
	}
	events, err := loadVisibilityEventsOf(q, set)
	if err != nil {
		return nil, err
	}
	moves, err := loadMovesOf(q, set)
	if err != nil {
		return nil, err
	}
	device := func(id string) error {
		var n int
		if err := q.QueryRowContext(bg, "SELECT count(*) FROM devices WHERE device_id = ?", id).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("unknown device %s", id)
		}
		return nil
	}
	states, err := ResolveVisibility(records, events, memoizeDeviceValidation(device))
	if err != nil {
		return nil, err
	}
	placements, err := ResolvePlacements(records, moves, signetID, memoizeDeviceValidation(device))
	if err != nil {
		return nil, err
	}
	out := map[string]stateRow{}
	for id, st := range states {
		st.Placement = placements[id]
		out[id] = stateRowFor(st)
	}
	return out, nil
}

// stateRowFor is a record's record_state row from its 2.x state.
func stateRowFor(st VisibilityState) stateRow {
	heads := append([]string{}, st.ContentHeads...)
	sort.Strings(heads)
	raw, _ := json.Marshal(heads)
	row := stateRow{heads: string(raw), visibility: "visible", content: len(heads) > 1}
	switch {
	case st.State == "visibility-conflict":
		row.visibility = "conflict"
	case visibilityWithheld(st.State):
		// withdrawn, unreviewed content after a restore, and anything
		// unknown: withheld, as 2.x withholds them.
		row.visibility = "withdrawn"
	}
	row.move = st.Placement.Conflicted()
	if !row.move {
		row.scope = sql.NullString{String: scopeKey(st.Placement.Scope), Valid: true}
	}
	return row
}

func storedStates(q querier) (map[string]stateRow, error) { return storedStatesOf(q, recordSet{}) }

func storedStatesOf(q querier, set recordSet) (map[string]stateRow, error) {
	where := ""
	if set.cond != "" {
		where = " WHERE " + set.cond
	}
	rows, err := q.QueryContext(bg, "SELECT record_id, heads, current_scope, visibility, content_conflict, move_conflict FROM record_state"+where, set.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]stateRow{}
	for rows.Next() {
		work.stateRows.Add(1)
		var id string
		var r stateRow
		if err := rows.Scan(&id, &r.heads, &r.scope, &r.visibility, &r.content, &r.move); err != nil {
			return nil, err
		}
		out[id] = r
	}
	return out, rows.Err()
}

// originCitations is what foundling promotion's withheld-origin check
// reads by: each record citing a source whose external origin has a content
// hash, with that origin. It repeats the origin index's expression and
// condition, so SQLite reads it through evidence_sources_by_origin_content
// and revision_sources_by_source (#320).
const originCitations = `SELECT DISTINCT r.record_id, s.external_origin FROM evidence_sources s
	JOIN revision_sources rs ON rs.source_ref = s.source_ref
	JOIN revisions r ON r.revision_id = rs.revision_id
	WHERE json_valid(s.external_origin) AND json_extract(s.external_origin, '$.content_sha256') = ?`

// originCitation is a record citing a source with an external origin.
type originCitation struct {
	recordID string
	origin   ExternalOrigin
}

// promotionCandidates reads, in one snapshot, the records citing a source
// whose origin has this content hash, with those origins, and the history
// of those records and of target (a correction's record, or "").
func (b *sqliteStore) promotionCandidates(target, contentSHA256 string) (recordHistory, []originCitation, error) {
	type result struct {
		h     recordHistory
		cites []originCitation
	}
	r, err := readTx(b, func(q querier) (result, error) {
		var out result
		rows, err := q.QueryContext(bg, originCitations, contentSHA256)
		if err != nil {
			return out, err
		}
		defer rows.Close()
		ids := map[string]bool{}
		if target != "" {
			ids[target] = true
		}
		for rows.Next() {
			work.origins.Add(1)
			var c originCitation
			var raw string
			if err := rows.Scan(&c.recordID, &raw); err != nil {
				return out, err
			}
			if err := json.Unmarshal([]byte(raw), &c.origin); err != nil {
				return out, fmt.Errorf("stored external origin: %w", err)
			}
			out.cites = append(out.cites, c)
			ids[c.recordID] = true
		}
		if err := rows.Err(); err != nil {
			return out, err
		}
		if len(ids) == 0 {
			return out, nil
		}
		set := recordSet{cond: "record_id IN (?" + strings.Repeat(", ?", len(ids)-1) + ")"}
		for id := range ids {
			set.args = append(set.args, id)
		}
		if out.h.revisions, err = loadRevisionsOf(q, set); err != nil {
			return out, err
		}
		if out.h.events, err = loadVisibilityEventsOf(q, set); err != nil {
			return out, err
		}
		out.h.moves, err = loadMovesOf(q, set)
		return out, err
	})
	return r.h, r.cites, err
}

// touchedBy is the set of records a write stored revisions, visibility
// events or moves for: the only records whose state the write can change.
// It is read from the rows under the write's ID (indexed), so no insert has
// to register its record. ok is false when the write touched none.
func touchedBy(q querier, writeID string) (set recordSet, ok bool, err error) {
	const touched = `SELECT record_id FROM revisions WHERE write_id = ?
		UNION SELECT record_id FROM visibility_events WHERE write_id = ? UNION SELECT record_id FROM record_moves WHERE write_id = ?`
	args := []any{writeID, writeID, writeID}
	var one int
	switch err := q.QueryRowContext(bg, "SELECT 1 FROM ("+touched+") LIMIT 1", args...).Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return set, false, nil
	case err != nil:
		return set, false, err
	}
	return recordSet{"record_id IN (" + touched + ")", args}, true, nil
}

// refreshDerived brings record_state, and the search index of every record
// whose state changed, up to date inside the write's transaction, so
// neither disagrees with committed history. Only the records the write
// touched can change, so only they are derived (#301).
func (b *sqliteStore) refreshDerived(tx *signetdb.Tx, c committed) error {
	set := recordSet{} // a migration's rows come under many writes rows
	if !c.whole {
		if !c.any {
			return nil
		}
		set = c.touched
	}
	signetID, err := b.db.Meta(bg, "signet_id")
	if err != nil {
		return err
	}
	want, err := deriveStatesOf(tx, signetID, set)
	if err != nil {
		return err
	}
	have, err := storedStatesOf(tx, set)
	if err != nil {
		return err
	}
	for id, row := range want {
		work.derived.Add(1)
		if have[id] == row {
			continue
		}
		if _, err := tx.ExecContext(bg, `INSERT INTO record_state (record_id, heads, current_scope, visibility, content_conflict, move_conflict)
			VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (record_id) DO UPDATE SET heads = excluded.heads, current_scope = excluded.current_scope,
			visibility = excluded.visibility, content_conflict = excluded.content_conflict, move_conflict = excluded.move_conflict`,
			id, row.heads, row.scope, row.visibility, row.content, row.move); err != nil {
			return err
		}
		if err := searchindex.IndexRecord(bg, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// RebuildDerived fills a SQLite signet's derived tables (record_state,
// item_ids and the search index) from its history, inside the caller's
// transaction, as an import does after loading the history rows.
func RebuildDerived(ctx context.Context, tx *sql.Tx, signetID string) error {
	if err := RebuildRecordState(ctx, tx, signetID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM item_ids"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO item_ids (id, type) "+derivedItemIDs); err != nil {
		return err
	}
	return searchindex.Rebuild(ctx, tx)
}

// RebuildRecordState fills record_state alone from the history, inside
// the caller's transaction. It reads only revisions, visibility events,
// moves and devices, which every schema import takes has, so an import
// can run it before the later schema steps that read record_state.
func RebuildRecordState(ctx context.Context, tx *sql.Tx, signetID string) error {
	want, err := deriveStates(tx, signetID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM record_state"); err != nil {
		return err
	}
	for id, row := range want {
		if _, err := tx.ExecContext(ctx, `INSERT INTO record_state (record_id, heads, current_scope, visibility, content_conflict, move_conflict)
			VALUES (?, ?, ?, ?, ?, ?)`, id, row.heads, row.scope, row.visibility, row.content, row.move); err != nil {
			return err
		}
	}
	return nil
}

// ---- check --------------------------------------------------------------

// DBCheck is what `mandalore signet check` reports: SQLite's own checks,
// the 2.x validation of every object, and the derived tables rebuilt from
// history and compared with what is stored.
type DBCheck struct {
	Integrity   []string `json:"integrity"`
	ForeignKeys int      `json:"foreign_key_violations"`
	Validation  string   `json:"validation,omitempty"`
	RecordState []string `json:"record_state_mismatches"`
	ItemIDs     []string `json:"item_id_mismatches"`
	// Items are broken item rules (item_checks.go).
	Items []string `json:"item_rule_violations"`
}

// OK reports a clean check.
func (c DBCheck) OK() bool {
	return len(c.Integrity) == 0 && c.ForeignKeys == 0 && c.Validation == "" && len(c.RecordState) == 0 && len(c.ItemIDs) == 0 && len(c.Items) == 0
}

const derivedItemIDs = `SELECT record_id, 'record' FROM records UNION SELECT revision_id, 'revision' FROM revisions
	UNION SELECT source_ref, 'source' FROM evidence_sources UNION SELECT entry_id, 'journal' FROM journal_entries
	UNION SELECT label_id, 'label' FROM bounty_labels UNION SELECT event_id, 'visibility' FROM visibility_events
	UNION SELECT move_id, 'move' FROM record_moves UNION SELECT revision_id, 'registration' FROM adoption_source_revisions
	UNION SELECT attachment_id, 'attachment' FROM attachments
	UNION SELECT chaincode_id, 'chaincode' FROM chaincodes UNION SELECT item_id, 'adopted' FROM adopted_items`

// checkBetweenReads runs between CheckDB's derived and stored reads; a
// test sets it to write there.
var checkBetweenReads = func() {}

// CheckDB checks a SQLite signet without changing it.
func CheckDB(path string) (DBCheck, error) {
	s, err := OpenDB(path, DBOptions{ReadOnly: true})
	if err != nil {
		return newDBCheck(), err
	}
	defer s.Close()
	return s.Check()
}

func newDBCheck() DBCheck {
	return DBCheck{Integrity: []string{}, RecordState: []string{}, ItemIDs: []string{}, Items: []string{}}
}

// Check is CheckDB on an open SQLite signet.
func (s *Store) Check() (DBCheck, error) {
	c := newDBCheck()
	// One read transaction, so every comparison reads one snapshot: a
	// write landing between reading derived and stored state would
	// otherwise show as a mismatch (#347's bin/ci, a server's start-time
	// check racing a save).
	tx, err := s.db.db.Reader().BeginTx(bg, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return c, err
	}
	defer func() { _ = tx.Rollback() }()
	q := tx
	rows, err := q.QueryContext(bg, "PRAGMA integrity_check")
	if err != nil {
		return c, err
	}
	for rows.Next() {
		var msg string
		if err := rows.Scan(&msg); err != nil {
			rows.Close()
			return c, err
		}
		if msg != "ok" {
			c.Integrity = append(c.Integrity, msg)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return c, err
	}
	rows, err = q.QueryContext(bg, "PRAGMA foreign_key_check")
	if err != nil {
		return c, err
	}
	for rows.Next() {
		c.ForeignKeys++
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return c, err
	}
	if err := s.Validate(); err != nil {
		c.Validation = err.Error()
	}
	want, err := deriveStates(q, s.Signet.ID)
	if err != nil {
		// An invalid graph has no states to compare; Validation says why.
		c.RecordState = append(c.RecordState, "cannot derive: "+err.Error())
		want = map[string]stateRow{}
	}
	checkBetweenReads()
	have, err := storedStates(q)
	if err != nil {
		return c, err
	}
	for id, row := range want {
		if got, ok := have[id]; !ok || got != row {
			c.RecordState = append(c.RecordState, id)
		}
	}
	for id := range have {
		if _, ok := want[id]; !ok {
			c.RecordState = append(c.RecordState, id)
		}
	}
	derived, err := pairs(q, derivedItemIDs)
	if err != nil {
		return c, err
	}
	stored, err := pairs(q, "SELECT id, type FROM item_ids")
	if err != nil {
		return c, err
	}
	for p := range derived {
		if !stored[p] {
			c.ItemIDs = append(c.ItemIDs, "missing "+p)
		}
	}
	for p := range stored {
		if !derived[p] {
			c.ItemIDs = append(c.ItemIDs, "extra "+p)
		}
	}
	if c.Items, err = checkItems(bg, q); err != nil {
		return c, err
	}
	sort.Strings(c.RecordState)
	sort.Strings(c.ItemIDs)
	return c, nil
}

func pairs(q querier, query string) (map[string]bool, error) {
	rows, err := q.QueryContext(bg, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id, kind string
		if err := rows.Scan(&id, &kind); err != nil {
			return nil, err
		}
		out[kind+" "+id] = true
	}
	return out, rows.Err()
}
