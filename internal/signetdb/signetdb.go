// Package signetdb is the 3.0 signet store: one SQLite database,
// signet.db, per signet (docs/design/3.0/01-data-model.md).
package signetdb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ApplicationID marks a signet.db ("MSIG").
const ApplicationID int32 = 0x4d534947

// Kind is signet.db's schema history. Each schema change appends a step;
// a step never changes once merged.
var Kind = sqlstore.Kind{
	Name:          "signet",
	ApplicationID: ApplicationID,
	Steps:         []sqlstore.Step{schemaV1, schemaV2, schemaV3, schemaOriginIndexes, schemaAttachments, schemaAdoption, schemaDropTodos, schemaBoardChangesByElement, schemaRecordLinks, schemaChaincodeHides, schemaOneCanvas, schemaFramesAndRefs, schemaRemoveCanvas},
}

// OriginMigration is signet_meta's "origin" for a signet a migration made.
const OriginMigration = "2.x migration"

// Via names the path a write came in by.
type Via string

const (
	ViaMCP       Via = "mcp"
	ViaPage      Via = "page"
	ViaCLI       Via = "cli"
	ViaAdoption  Via = "adoption"
	ViaMigration Via = "migration"
	ViaSystem    Via = "system"
)

// SystemActor is the actor of writes with no client or owner behind them.
const SystemActor = "Mandalore"

// SystemHarness is the harness of a system write whose rows are read back
// as authored items, such as step 13's journal entries, which need one.
const SystemHarness = "mandalore"

// Provenance is what one write transaction records in its writes row.
type Provenance struct {
	DeviceID         string
	Actor            *string // nil only for migrated 2.x source evidence
	Harness          string
	Model            *string // nil: none; 2.x may record an empty string
	AgentSession     string
	TransportSession *string // migrated rows, and 2.x tools' MCP writes
	Via              Via
	SourceID         string
	JobID            string
	MigrationID      string
}

// Options tune a store; zero values take the defaults.
type Options struct {
	Now          func() time.Time
	MaxBlobBytes int64 // default 25 MiB, at most 100 MiB
	// WriteWait is how long a write waits for another process's write
	// lock; 0 keeps the default 5 s.
	WriteWait time.Duration
	// NoUpgrade refuses an older schema (sqlstore.ErrOlderSchema) instead
	// of upgrading it on a writable open.
	NoUpgrade bool
	// SelfCheckpoint lets SQLite checkpoint the WAL itself
	// (sqlstore.DB.SelfCheckpoint): only for a signet no backup shipper
	// checkpoints.
	SelfCheckpoint bool
}

const (
	DefaultMaxBlobBytes = 25 << 20
	MaxBlobBytesCeiling = 100 << 20
)

// Store is one open signet.db.
type Store struct {
	db           *sqlstore.DB
	now          func() time.Time
	maxBlobBytes int64
}

var identifier = regexp.MustCompile(`^[a-z][a-z0-9-]{2,127}$`)

func (o Options) store(db *sqlstore.DB) (*Store, error) {
	s := &Store{db: db, now: o.Now, maxBlobBytes: o.MaxBlobBytes}
	if s.now == nil {
		s.now = time.Now
	}
	if s.maxBlobBytes == 0 {
		s.maxBlobBytes = DefaultMaxBlobBytes
	}
	if s.maxBlobBytes < 0 || s.maxBlobBytes > MaxBlobBytesCeiling {
		return nil, fmt.Errorf("blob size limit must be at most %d bytes", MaxBlobBytesCeiling)
	}
	return s, nil
}

// CreateInput names a new signet and its server device.
type CreateInput struct {
	// SignetID keeps an existing signet's ID (a migrated 2.x signet);
	// empty makes a new one.
	SignetID string
	// Migrated marks a signet converted from 2.x: its server device was
	// enrolled in 2.x, which recorded no time.
	Migrated    bool
	Name        string
	DeviceID    string
	DeviceLabel string
}

func oneLine(s string, max int) bool {
	return s != "" && len(s) <= max && !strings.ContainsAny(s, "\r\n  ")
}

// Create makes a new, empty signet at path: its metadata, the server's own
// device, and the signet-wide scope, all in the creating write.
func Create(ctx context.Context, path string, in CreateInput, o Options) (*Store, error) {
	if !oneLine(in.Name, 256) {
		return nil, errors.New("signet name must be one nonempty line, at most 256 bytes")
	}
	if !identifier.MatchString(in.DeviceID) || !oneLine(in.DeviceLabel, 256) {
		return nil, errors.New("valid device ID and one-line label required")
	}
	probe, err := o.store(nil)
	if err != nil {
		return nil, err
	}
	signetID := in.SignetID
	if signetID == "" {
		signetID = NewID("signet")
	} else if !identifier.MatchString(signetID) {
		return nil, errors.New("invalid signet ID")
	}
	at := probe.now().UnixNano()
	db, err := sqlstore.Create(ctx, path, Kind, func(ctx context.Context, tx *sql.Tx) error {
		meta := [][2]string{{"signet_id", signetID}, {"name", in.Name}, {"created_at", strconv.FormatInt(at, 10)}, {"server_device_id", in.DeviceID}}
		if in.Migrated {
			// Set in the creating write, so a crash before the migration is
			// recorded still leaves a signet nothing will serve.
			meta = append(meta, [2]string{"origin", OriginMigration})
		}
		for _, kv := range meta {
			if _, err := tx.ExecContext(ctx, "INSERT INTO signet_meta (key, value) VALUES (?, ?)", kv[0], kv[1]); err != nil {
				return err
			}
		}
		var enrolled any = at
		if in.Migrated {
			enrolled = nil
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO devices (device_id, label, enrolled_at) VALUES (?, ?, ?)", in.DeviceID, in.DeviceLabel, enrolled); err != nil {
			return err
		}
		actor := SystemActor
		w := &Tx{Tx: tx, ctx: ctx}
		if err := w.insertWrite(Provenance{DeviceID: in.DeviceID, Actor: &actor, Via: ViaSystem}, at); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO scopes (scope, kind, id, created_write) VALUES (?, 'signet', ?, ?)", "signet:"+signetID, signetID, w.WriteID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return o.store(db)
}

// Open opens an existing signet.db, upgrading an older schema forward.
func Open(ctx context.Context, path string, o Options) (*Store, error) {
	open := sqlstore.Open
	if o.NoUpgrade {
		open = sqlstore.OpenWithoutUpgrade
	}
	db, err := open(ctx, path, Kind)
	if err != nil {
		return nil, err
	}
	if o.WriteWait > 0 {
		if err := db.SetWriteWait(o.WriteWait); err != nil {
			db.Close()
			return nil, err
		}
	}
	if o.SelfCheckpoint {
		if err := db.SelfCheckpoint(); err != nil {
			db.Close()
			return nil, err
		}
	}
	s, err := o.store(db)
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// OpenReadOnly opens an existing signet.db without changing it; an older
// schema is refused rather than upgraded.
func OpenReadOnly(ctx context.Context, path string, o Options) (*Store, error) {
	db, err := sqlstore.OpenReadOnly(ctx, path, Kind)
	if err != nil {
		return nil, err
	}
	return o.store(db)
}

// RequestKeyDays is how long a request key is kept, so a client's retry
// with the same request_id returns the original receipt
// (docs/design/3.0/01-data-model.md, requests).
const RequestKeyDays = 30

// PruneRequests deletes request keys recorded before cutoff. The server
// runs it at each start; a retry older than that is a new request.
func (s *Store) PruneRequests(ctx context.Context, cutoff time.Time) (int64, error) {
	var n int64
	err := s.Transact(ctx, func(tx *Tx) error {
		res, err := tx.ExecContext(ctx, "DELETE FROM requests WHERE at < ?", cutoff.UnixNano())
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}

// IsBusy reports whether err is SQLite's busy or locked refusal: another
// connection held the write lock past the busy timeout. The guard's refusal
// (sqlstore.ErrFilesChanged) never is, though it may carry SQLite's error
// from a failed open as its cause (#465).
func IsBusy(err error) bool {
	var se *sqlite.Error
	if errors.Is(err, sqlstore.ErrFilesChanged) || !errors.As(err, &se) {
		return false
	}
	code := se.Code() & 0xff
	return code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED
}

// IsEnvironment reports whether err came from the environment rather than
// the data: a cancelled or expired context, or SQLite's busy, locked, full,
// I/O, memory, open, read-only or interrupt refusal. The guard's refusal is
// judged by itself, not by the SQLite error it may carry (#465).
func IsEnvironment(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var se *sqlite.Error
	if errors.Is(err, sqlstore.ErrFilesChanged) || !errors.As(err, &se) {
		return false
	}
	switch se.Code() & 0xff {
	case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED, sqlite3.SQLITE_FULL, sqlite3.SQLITE_IOERR, sqlite3.SQLITE_NOMEM,
		sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_READONLY, sqlite3.SQLITE_INTERRUPT:
		return true
	}
	return false
}

// Close closes the store.
func (s *Store) Close() error { return s.db.Close() }

// Writer is the single-writer pool. A transaction on it holds the
// database's write lock; the backup shipper takes it to seal and
// checkpoint.
func (s *Store) Writer() *sql.DB { return s.db.Writer }

// Reader is the read-only connection pool.
func (s *Store) Reader() *sql.DB { return s.db.Reader }

// Files is the database itself, for the server's check that its files are
// still the ones it holds open (#451): arming, checking and verifying.
func (s *Store) Files() *sqlstore.DB { return s.db }

// Meta returns one signet_meta value.
func (s *Store) Meta(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.Reader.QueryRowContext(ctx, "SELECT value FROM signet_meta WHERE key = ?", key).Scan(&v)
	return v, err
}

// Tx is one write transaction. It inserts at most one writes row, and every
// row the transaction stores names WriteID.
type Tx struct {
	*sql.Tx
	ctx     context.Context
	store   *Store
	WriteID string
	At      int64 // Unix nanoseconds
	prov    Provenance
}

// Write runs fn in one write transaction (BEGIN IMMEDIATE on the single
// writer connection), after inserting the transaction's writes row.
// Nothing fn stores survives an error.
func (s *Store) Write(ctx context.Context, p Provenance, fn func(*Tx) error) (string, error) {
	var id string
	err := s.Transact(ctx, func(w *Tx) error {
		if err := w.Record(p, s.now().UnixNano()); err != nil {
			return err
		}
		id = w.WriteID
		return fn(w)
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// Transact runs fn in one write transaction whose writes row fn inserts
// with Record before storing anything, when it stores anything. A
// transaction that stores nothing inserts no writes row.
func (s *Store) Transact(ctx context.Context, fn func(*Tx) error) error {
	return s.db.Transact(ctx, func(tx *sql.Tx) error {
		return fn(&Tx{Tx: tx, ctx: ctx, store: s})
	})
}

// Record inserts the transaction's writes row, once. A second call with
// the same provenance and time reuses it; anything else is refused, because
// one transaction is one write.
func (w *Tx) Record(p Provenance, at int64) error {
	if w.WriteID != "" {
		if !sameProvenance(w.prov, p) || w.At != at {
			return errors.New("one write transaction records one provenance")
		}
		return nil
	}
	if err := w.insertWrite(p, at); err != nil {
		w.WriteID = ""
		return err
	}
	w.prov = p
	return nil
}

func sameProvenance(a, b Provenance) bool {
	actor := func(p *string) string {
		if p == nil {
			return "\x00nil"
		}
		return *p
	}
	ac, bc := a, b
	ac.Actor, bc.Actor, ac.Model, bc.Model, ac.TransportSession, bc.TransportSession = nil, nil, nil, nil, nil, nil
	return ac == bc && actor(a.Actor) == actor(b.Actor) && actor(a.Model) == actor(b.Model) && actor(a.TransportSession) == actor(b.TransportSession)
}

// MigrationWrite inserts one more writes row for migrated 2.x objects and
// returns its ID. A migration maps a whole 2.x signet in one transaction,
// with one writes row per distinct 2.x authorship and time, so it is the
// one caller that records several; only migration writes may.
func (w *Tx) MigrationWrite(p Provenance, at int64) (string, error) {
	if p.Via != ViaMigration {
		return "", errors.New("only a migration records several writes in one transaction")
	}
	saved, savedAt := w.WriteID, w.At
	defer func() { w.WriteID, w.At = saved, savedAt }()
	if err := w.insertWrite(p, at); err != nil {
		return "", err
	}
	return w.WriteID, nil
}

// DeviceID is the device the transaction's writes row names, once recorded.
func (w *Tx) DeviceID() string { return w.prov.DeviceID }

// RequestKey derives an idempotency request key from its parts, each
// length-prefixed (4-byte big-endian) so different splits of the same bytes
// can't collide.
func RequestKey(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(p)))
		h.Write(n[:])
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// optional stores nil as NULL and keeps an empty string as one.
func optional(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (w *Tx) insertWrite(p Provenance, at int64) error {
	if p.Via == "" || p.DeviceID == "" {
		return errors.New("provenance needs a device and a path")
	}
	if p.Actor == nil && p.Via != ViaMigration {
		return errors.New("only migrated writes may omit the actor")
	}
	if p.TransportSession != nil && p.Via != ViaMigration && p.Via != ViaMCP {
		// 2.x tools record their MCP transport session until issue 2 retires them.
		return errors.New("only migrated and MCP writes carry a transport session")
	}
	if (p.Via == ViaMigration) != (p.MigrationID != "") || (p.Via == ViaAdoption) != (p.SourceID != "") {
		return errors.New("migration and adoption writes must name their migration or source, and only they may")
	}
	w.WriteID, w.At = NewID("wr"), at
	var actor any
	if p.Actor != nil {
		actor = *p.Actor
	}
	_, err := w.ExecContext(w.ctx, `INSERT INTO writes (write_id, at, device_id, actor, harness, model, agent_session,
		transport_session, via, source_id, job_id, migration_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		w.WriteID, at, p.DeviceID, actor, nullable(p.Harness), optional(p.Model), nullable(p.AgentSession),
		optional(p.TransportSession), string(p.Via), nullable(p.SourceID), nullable(p.JobID), nullable(p.MigrationID))
	return err
}
