// Package sqlstore opens Mandalore's SQLite databases (signet.db and
// server.db) with the settings the 3.0 data model requires, and applies
// their schema versions forward only.
package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	_ "modernc.org/sqlite" // Pure Go: every build is CGO_ENABLED=0.
)

// Step upgrades a database from one schema version to the next inside the
// upgrade's transaction. Steps[0] creates version 1.
type Step func(ctx context.Context, tx *sql.Tx) error

// Kind describes one kind of Mandalore database.
type Kind struct {
	Name          string // for messages: "signet" or "server"
	ApplicationID int32  // PRAGMA application_id, so one kind never opens as another
	Steps         []Step
}

func (k Kind) version() int { return len(k.Steps) }

var (
	ErrNewerSchema = errors.New("database schema is newer than this binary supports")
	ErrNotDatabase = errors.New("not a Mandalore database of this kind")
	ErrExists      = errors.New("target already exists")
)

// DB is one open database: a single writer connection whose transactions
// begin IMMEDIATE, and a read-only pool.
type DB struct {
	Path   string
	Writer *sql.DB
	Reader *sql.DB
}

const busyTimeout = 5 * time.Second

func dsn(path string, readOnly bool) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout("+strconv.Itoa(int(busyTimeout/time.Millisecond))+")")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_pragma", "foreign_keys(1)")
	if readOnly {
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Set("_txlock", "immediate")
	}
	return "file:" + (&url.URL{Path: path}).EscapedPath() + "?" + q.Encode()
}

func openPools(path string) (*DB, error) {
	w, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	r, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(4)
	return &DB{Path: path, Writer: w, Reader: r}, nil
}

// Close closes both pools.
func (d *DB) Close() error {
	return errors.Join(d.Reader.Close(), d.Writer.Close())
}

func regularFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("database path must be a regular file, not a link")
	}
	return nil
}

// Create makes a new database at path with the newest schema, then runs
// init in its own write transaction. The file appears at path only once
// both have committed; an existing path is refused.
func Create(ctx context.Context, path string, k Kind, init func(context.Context, *sql.Tx) error) (*DB, error) {
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return nil, ErrExists
	}
	staging, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".create-")
	if err != nil {
		return nil, err
	}
	tmp := staging.Name()
	staging.Close()
	// This operation owns only its staging file and that file's WAL.
	cleanup := func() {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			os.Remove(tmp + suffix)
		}
	}
	d, err := openPools(tmp)
	if err != nil {
		cleanup()
		return nil, err
	}
	err = d.transact(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id = %d", k.ApplicationID)); err != nil {
			return err
		}
		for _, step := range k.Steps {
			if err := step(ctx, tx); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", k.version()))
		return err
	})
	if err == nil && init != nil {
		err = d.transact(ctx, func(tx *sql.Tx) error { return init(ctx, tx) })
	}
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		// Link refuses to replace a file that appeared meanwhile.
		err = os.Link(tmp, path)
	}
	cleanup()
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, ErrExists
		}
		return nil, err
	}
	return Open(ctx, path, k)
}

// Open opens an existing database of kind k. A database at an older schema
// version is upgraded forward in one transaction, after a VACUUM INTO
// snapshot beside it; a newer one is refused.
func Open(ctx context.Context, path string, k Kind) (*DB, error) {
	if err := regularFile(path); err != nil {
		return nil, err
	}
	d, err := openPools(path)
	if err != nil {
		return nil, err
	}
	if err := d.check(ctx, k); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func (d *DB) check(ctx context.Context, k Kind) error {
	var app int32
	var version int
	if err := d.Writer.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app); err != nil {
		return err
	}
	if err := d.Writer.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch {
	case app != k.ApplicationID || version < 1:
		return fmt.Errorf("%w (%s)", ErrNotDatabase, k.Name)
	case version > k.version():
		return fmt.Errorf("%w: %s schema %d, supported %d", ErrNewerSchema, k.Name, version, k.version())
	case version < k.version():
		return d.upgrade(ctx, k, version)
	}
	return nil
}

func (d *DB) upgrade(ctx context.Context, k Kind, from int) error {
	snapshot := fmt.Sprintf("%s.pre-v%d-%d", d.Path, k.version(), time.Now().UnixNano())
	if _, err := os.Lstat(snapshot); !errors.Is(err, os.ErrNotExist) {
		return ErrExists
	}
	if _, err := d.Writer.ExecContext(ctx, "VACUUM INTO ?", snapshot); err != nil {
		return fmt.Errorf("snapshot before upgrade: %w", err)
	}
	if err := os.Chmod(snapshot, 0600); err != nil {
		return err
	}
	return d.transact(ctx, func(tx *sql.Tx) error {
		// Recheck inside the write lock: another process may have upgraded.
		var version int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version != from {
			return fmt.Errorf("%s schema changed during upgrade", k.Name)
		}
		for _, step := range k.Steps[from:] {
			if err := step(ctx, tx); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", k.version()))
		return err
	})
}

// transact runs fn in one write transaction (BEGIN IMMEDIATE) and commits.
func (d *DB) transact(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := d.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}

// Transact runs fn in one write transaction (BEGIN IMMEDIATE) and commits.
func (d *DB) Transact(ctx context.Context, fn func(*sql.Tx) error) error {
	return d.transact(ctx, fn)
}

// Exec returns a step that runs fixed DDL.
func Exec(ddl string) Step {
	return func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, ddl)
		return err
	}
}
