// Package signetdb is the 3.0 signet store: one SQLite database,
// signet.db, per signet (docs/design/3.0/01-data-model.md).
package signetdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// ApplicationID marks a signet.db ("MSIG").
const ApplicationID int32 = 0x4d534947

// Kind is signet.db's schema history. Each schema change appends a step;
// a step never changes once merged.
var Kind = sqlstore.Kind{
	Name:          "signet",
	ApplicationID: ApplicationID,
	Steps:         []sqlstore.Step{sqlstore.Exec(tablesV1 + triggersV1())},
}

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

// Provenance is what one write transaction records in its writes row.
type Provenance struct {
	DeviceID         string
	Actor            *string // nil only for migrated 2.x source evidence
	Harness          string
	Model            string
	AgentSession     string
	TransportSession string // migrated rows only
	Via              Via
	SourceID         string
	JobID            string
	MigrationID      string
}

// Options tune a store; zero values take the defaults.
type Options struct {
	Now          func() time.Time
	MaxBlobBytes int64 // default 25 MiB, at most 100 MiB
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
	signetID := NewID("signet")
	at := probe.now().UnixNano()
	db, err := sqlstore.Create(ctx, path, Kind, func(ctx context.Context, tx *sql.Tx) error {
		for _, kv := range [][2]string{{"signet_id", signetID}, {"name", in.Name}, {"created_at", strconv.FormatInt(at, 10)}, {"server_device_id", in.DeviceID}} {
			if _, err := tx.ExecContext(ctx, "INSERT INTO signet_meta (key, value) VALUES (?, ?)", kv[0], kv[1]); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO devices (device_id, label, enrolled_at) VALUES (?, ?, ?)", in.DeviceID, in.DeviceLabel, at); err != nil {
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
	db, err := sqlstore.Open(ctx, path, Kind)
	if err != nil {
		return nil, err
	}
	s, err := o.store(db)
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the store.
func (s *Store) Close() error { return s.db.Close() }

// Reader is the read-only connection pool.
func (s *Store) Reader() *sql.DB { return s.db.Reader }

// Meta returns one signet_meta value.
func (s *Store) Meta(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.Reader.QueryRowContext(ctx, "SELECT value FROM signet_meta WHERE key = ?", key).Scan(&v)
	return v, err
}

// Tx is one write transaction. Its writes row is inserted first, and every
// row the transaction stores names WriteID.
type Tx struct {
	*sql.Tx
	ctx     context.Context
	store   *Store
	WriteID string
	At      int64 // Unix nanoseconds
}

// Write runs fn in one write transaction (BEGIN IMMEDIATE on the single
// writer connection), after inserting the transaction's writes row.
// Nothing fn stores survives an error.
func (s *Store) Write(ctx context.Context, p Provenance, fn func(*Tx) error) (string, error) {
	var id string
	err := s.db.Transact(ctx, func(tx *sql.Tx) error {
		w := &Tx{Tx: tx, ctx: ctx, store: s}
		if err := w.insertWrite(p, s.now().UnixNano()); err != nil {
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
	if p.TransportSession != "" && p.Via != ViaMigration {
		return errors.New("only migrated writes carry a transport session")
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
		w.WriteID, at, p.DeviceID, actor, nullable(p.Harness), nullable(p.Model), nullable(p.AgentSession),
		nullable(p.TransportSession), string(p.Via), nullable(p.SourceID), nullable(p.JobID), nullable(p.MigrationID))
	return err
}
