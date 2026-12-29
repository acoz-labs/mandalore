// Package sqlstore opens Mandalore's SQLite databases (signet.db and
// server.db) with the settings the 3.0 data model requires, and applies
// their schema versions forward only.
package sqlstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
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
	// ErrOlderSchema is a read-only open's refusal of a database this
	// binary would upgrade on its first writable open.
	ErrOlderSchema = errors.New("database schema is older than this binary; a writable open upgrades it")
	ErrNotDatabase = errors.New("not a Mandalore database of this kind")
	ErrExists      = errors.New("target already exists")
	// ErrStaleSidecar refuses a new database beside an old one's WAL or
	// shared-memory file.
	ErrStaleSidecar = errors.New("a stale -wal or -shm file sits beside the target; move it away first")
)

// DB is one open database: a single writer connection whose transactions
// begin IMMEDIATE, and a read-only pool.
type DB struct {
	Path   string
	Writer *sql.DB
	Reader *sql.DB
	// The writer's settings, kept so SetWriteWait and SelfCheckpoint
	// combine in either order.
	wait           time.Duration
	selfCheckpoint bool
	// files is the detection Arm starts (#451); nil until then. A later
	// attempt that arms replaces a watch whose arming failed (#459).
	files atomic.Pointer[watch]
	// conns is the guard's account of the pools' connections (#459).
	conns *conns
	// armMu serialises arming attempts; lastTry is the latest one's time.
	armMu   sync.Mutex
	lastTry time.Time
	// closeBy is when Close stops waiting for connections in use (unix
	// nanoseconds; 0: 10 s after Close begins).
	closeBy atomic.Int64
}

const busyTimeout = 5 * time.Second

// SelfCheckpoint's settings: a checkpoint once a commit leaves the WAL at
// 1,000 frames (SQLite's default; about 4 MB of 4 KiB pages), and the size
// a longer WAL is cut to when it next restarts. The limit sits just above
// the threshold, so normal running never cuts the file.
const (
	selfCheckpointPages = 1000
	selfCheckpointLimit = 4 << 20
)

func dsn(path string, readOnly bool, wait time.Duration, selfCheckpoint bool) string {
	q := url.Values{}
	// Read-write, never create: every caller opens an existing file, and a
	// connection opened once the live file was deleted or moved would
	// otherwise make an empty database at the path, which SQLite would pair
	// with the server's WAL there and checkpoint it into when it closed
	// (#451 code review H1).
	q.Set("mode", "rw")
	q.Add("_pragma", "busy_timeout("+strconv.Itoa(int(wait/time.Millisecond))+")")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_pragma", "foreign_keys(1)")
	// REPLACE deletes the conflicting row; only with recursive triggers do
	// those deletes fire the append-only DELETE triggers.
	q.Add("_pragma", "recursive_triggers(1)")
	// Only the backup shipper checkpoints, under the write lock, after it
	// has sealed every committed frame (internal/backup). A connection
	// closing last still checkpoints; the shipper starts a new generation
	// at every start, which covers that. A database with no shipper needs
	// SelfCheckpoint, or its WAL grows until the last connection closes.
	if selfCheckpoint {
		q.Add("_pragma", fmt.Sprintf("wal_autocheckpoint(%d)", selfCheckpointPages))
		q.Add("_pragma", fmt.Sprintf("journal_size_limit(%d)", selfCheckpointLimit))
	} else {
		q.Add("_pragma", "wal_autocheckpoint(0)")
	}
	if readOnly {
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Set("_txlock", "immediate")
	}
	return "file:" + (&url.URL{Path: path}).EscapedPath() + "?" + q.Encode()
}

// readerConns is the reader pool's size.
const readerConns = 4

func openPools(path string) (*DB, error) {
	d := &DB{Path: path, wait: busyTimeout, conns: newConns(path)}
	d.Writer = d.pool(dsn(path, false, busyTimeout, false))
	d.Writer.SetMaxOpenConns(1)
	d.Reader = d.pool(dsn(path, true, busyTimeout, false))
	// Arm opens every reader connection and the pool keeps them while they
	// stay usable. database/sql still drops one the driver reports broken,
	// as a statement interrupted by its context's end leaves it, and the
	// guard then decides whether a new one may open (#451).
	d.Reader.SetMaxOpenConns(readerConns)
	d.Reader.SetMaxIdleConns(readerConns)
	return d, nil
}

// pool opens a pool on d's file whose connections pass the guard.
func (d *DB) pool(dsn string) *sql.DB {
	return sql.OpenDB(guard{d: d, dsn: dsn})
}

// Guarded opens a pool of one connection on d's file for the backup shipper,
// with its own settings, through the same guard: opened by path alone after
// the database was replaced, it would write the server's WAL into the new
// file and delete the WAL as it closed (#506).
func (d *DB) Guarded(dsn string) *sql.DB {
	db := d.pool(dsn)
	db.SetMaxOpenConns(1)
	return db
}

// sqliteDriver is the driver registered as "sqlite".
var sqliteDriver = func() driver.Driver {
	db, err := sql.Open("sqlite", "")
	if err != nil {
		panic(err)
	}
	defer db.Close()
	return db.Driver()
}()

// beforeConnect, for tests, runs after the guard's look and before the
// connection opens.
var beforeConnect func()

// guard opens a pool's connections. It opens one only while the database
// file, its WAL and its shared-memory file at the path are the ones every
// live pool connection opened (and, once armed, the ones the detection
// connection holds), and records what the new one opened (conns.open). A
// connection opened after a WAL was deleted would make a new WAL at the
// path, fail every read and write through it with a short read, and,
// closing last, checkpoint that empty WAL instead of the deleted one's
// saves (#451 code review round 2, #459). While the database's files can't
// be checked, it first tries to arm again.
type guard struct {
	d   *DB
	dsn string
}

func (g guard) Connect(ctx context.Context) (driver.Conn, error) {
	g.d.retryArm(ctx)
	c, err := g.d.conns.open(g.d.Path, g.dsn)
	if errors.Is(err, ErrFilesChanged) {
		// Rebuilt from every latched finding, keeping the cause of a failed
		// open (#465).
		var cause error
		if fce := (*FilesChangedError)(nil); errors.As(err, &fce) {
			cause = fce.Cause
		}
		return nil, g.d.changedError(cause)
	}
	return c, err
}

func (guard) Driver() driver.Driver { return sqliteDriver }

// SetWriteWait replaces the writer pool with one that waits up to wait for
// another process's write lock, instead of the default 5 s. Call it right
// after opening, before any write. It keeps SelfCheckpoint if that is set.
func (d *DB) SetWriteWait(wait time.Duration) error {
	if d.Writer == nil {
		return ErrReadOnly
	}
	d.wait = wait
	return d.replaceWriter(dsn(d.Path, false, d.wait, d.selfCheckpoint))
}

// SelfCheckpoint replaces the writer pool with one that lets SQLite
// checkpoint on its own, for a database no backup shipper checkpoints
// (upkeep.db, #445). A WAL an earlier run left longer is cut back by
// SQLite, here or within the next writes. Never call it on a database with
// a shipper: a checkpoint the shipper didn't run breaks its generation.
// Call it right after opening, before any write. It keeps a write wait
// SetWriteWait set, and SetWriteWait keeps it.
func (d *DB) SelfCheckpoint() error {
	if d.Writer == nil {
		return ErrReadOnly
	}
	d.selfCheckpoint = true
	return d.replaceWriter(dsn(d.Path, false, d.wait, d.selfCheckpoint))
}

// replaceWriter swaps the writer pool for one opened with dsn. Closing the
// old one compares the files, and a change found by then is returned (#501),
// with d still usable and its Close still keeping a deleted WAL's saves.
func (d *DB) replaceWriter(dsn string) error {
	w := d.pool(dsn)
	w.SetMaxOpenConns(1)
	old := d.Writer
	d.Writer = w
	err := old.Close()
	if d.changedFindings() != nil {
		return d.changedError(err)
	}
	return err
}

// CloseBy sets when Close stops waiting for pool connections still in use,
// so a caller closing several databases can give them one deadline.
func (d *DB) CloseBy(deadline time.Time) { d.closeBy.Store(deadline.UnixNano()) }

// Close closes both pools, then the detection connection if it armed. That
// order matters when the WAL was deleted under the server: SQLite copies
// the deleted WAL into the database only when the last connection to close
// holds that WAL and can write. The detection connection does: it is opened
// at arming, writable, and never reopened.
//
// Each pool connection's close compares the files at the paths with what
// the connections opened, while it still counts as live, so a change since
// the last look is found before anything that holds the saves closes. Once
// a file has changed, the pools' closes are kept, and Close closes them
// itself, in an order that puts the saves' WAL last (conns.closeConns). It
// waits for connections in use until the CloseBy deadline (10 s by
// default), so the saves are in the database file when it returns.
func (d *DB) Close() error {
	deadline := time.Now().Add(10 * time.Second)
	if by := d.closeBy.Load(); by != 0 {
		deadline = time.Unix(0, by)
	}
	if d.conns == nil { // OpenReadOnly: no guard
		return d.Reader.Close()
	}
	d.armMu.Lock()
	defer d.armMu.Unlock()
	c := d.conns
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	var pools error
	if d.Writer == nil {
		pools = d.Reader.Close()
	} else {
		pools = errors.Join(d.Reader.Close(), d.Writer.Close())
	}
	errs := []error{pools, c.closeConns(deadline)}
	if w := d.files.Load(); w != nil {
		errs = append(errs, w.close())
	}
	return errors.Join(errs...)
}

// ErrReadOnly refuses a write through a database opened read-only.
var ErrReadOnly = errors.New("database opened read-only")

// OpenReadOnly opens a database of kind k for reading only. It changes
// nothing: no settings are applied to the file, no schema is upgraded, and a
// schema other than the newest is refused.
func OpenReadOnly(ctx context.Context, path string, k Kind) (*DB, error) {
	if err := regularFile(path); err != nil {
		return nil, err
	}
	if err := identify(ctx, path, k); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "busy_timeout("+strconv.Itoa(int(busyTimeout/time.Millisecond))+")")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "query_only(1)")
	r, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var version int
	if err := r.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		r.Close()
		return nil, err
	}
	if version != k.version() {
		r.Close()
		cause := ErrOlderSchema
		if version > k.version() {
			cause = ErrNewerSchema
		}
		return nil, schemaError{fmt.Sprintf("%s schema %d; this binary reads %d only after upgrading it, which its first writable open does (for a signet, mandalore serve at start)", k.Name, version, k.version()), cause}
	}
	return &DB{Path: path, Reader: r}, nil
}

// schemaError keeps a read-only open's message as it was and lets callers
// tell an older schema from a newer one.
type schemaError struct {
	message string
	cause   error
}

func (e schemaError) Error() string { return e.message }
func (e schemaError) Unwrap() error { return e.cause }

func regularFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("database path must be a regular file, not a link")
	}
	if info.Size() == 0 { // opening one makes SQLite delete the -wal beside it (#506)
		return fmt.Errorf("%w: the file is empty", ErrNotDatabase)
	}
	return nil
}

// Create makes a new database at path with the newest schema, then runs
// init in its own write transaction. The file appears at path only once
// both have committed; an existing path is refused.
func Create(ctx context.Context, path string, k Kind, init func(context.Context, *sql.Tx) error) (*DB, error) {
	return CreateAt(ctx, path, k, k.version(), init, nil)
}

// StepError is a schema step's failure, in an upgrade or over rows
// CreateAt loaded: Step is the step's number, counting from 1. A step gets
// only its transaction, never a path, so its text names rows and IDs, and
// a server may show it where it hides other open errors.
type StepError struct {
	Step int
	Err  error
}

func (e StepError) Error() string { return fmt.Sprintf("schema step %d: %v", e.Step, e.Err) }
func (e StepError) Unwrap() error { return e.Err }

// CreateAt is Create for data from an earlier schema: it creates the
// database at step at, runs load, then the remaining steps and finish, in
// one transaction after the schema's, so load's rows go through every
// later step as an upgrade would take them; a later step's failure is a
// StepError. Create is CreateAt at the latest step with no finish.
func CreateAt(ctx context.Context, path string, k Kind, at int, load, finish func(context.Context, *sql.Tx) error) (*DB, error) {
	if at < 1 || at > k.version() {
		return nil, fmt.Errorf("schema %d isn't one of %s's steps (1 to %d)", at, k.Name, k.version())
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return nil, ErrExists
	}
	// A WAL or shared-memory file left beside the target belongs to some
	// earlier database; SQLite would replay it into the new one.
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return nil, ErrStaleSidecar
		}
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
	// Even a panic in init leaves no staging file behind.
	defer cleanup()
	d, err := openPools(tmp)
	if err != nil {
		cleanup()
		return nil, err
	}
	err = d.transact(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id = %d", k.ApplicationID)); err != nil {
			return err
		}
		for _, step := range k.Steps[:at] {
			if err := step(ctx, tx); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", at))
		return err
	})
	if err == nil && (load != nil || finish != nil || at < k.version()) {
		err = d.transact(ctx, func(tx *sql.Tx) error {
			if load != nil {
				if err := load(ctx, tx); err != nil {
					return err
				}
			}
			for i, step := range k.Steps[at:] {
				if err := step(ctx, tx); err != nil {
					return StepError{Step: at + i + 1, Err: err}
				}
			}
			if at < k.version() {
				if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", k.version())); err != nil {
					return err
				}
			}
			if finish != nil {
				return finish(ctx, tx)
			}
			return nil
		})
	}
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		// Link refuses to replace a file that appeared meanwhile.
		err = os.Link(tmp, path)
	}
	cleanup()
	if err == nil {
		err = syncDir(filepath.Dir(path))
	}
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
	return open(ctx, path, k, true)
}

// OpenWithoutUpgrade opens an existing database of kind k for writing but
// refuses an older schema (ErrOlderSchema) instead of upgrading it, for a
// command run beside a server that may be older than it.
func OpenWithoutUpgrade(ctx context.Context, path string, k Kind) (*DB, error) {
	return open(ctx, path, k, false)
}

func open(ctx context.Context, path string, k Kind, upgrade bool) (*DB, error) {
	if err := regularFile(path); err != nil {
		return nil, err
	}
	// Identify the file before any setting can change it: the pools'
	// pragmas would turn a refused plain SQLite file into WAL mode.
	if err := identify(ctx, path, k); err != nil {
		return nil, err
	}
	d, err := openPools(path)
	if err != nil {
		return nil, err
	}
	if err := d.check(ctx, k, upgrade); err != nil {
		// Closing compares the files too. A change it or the check found is
		// why the open failed, or matters more than why it did (#501).
		d.Close()
		if d.changedFindings() != nil {
			return nil, d.changedError(err)
		}
		return nil, err
	}
	return d, nil
}

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func identify(ctx context.Context, path string, k Kind) error {
	probe, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro&_pragma=busy_timeout("+strconv.Itoa(int(busyTimeout/time.Millisecond))+")")
	if err != nil {
		return err
	}
	defer probe.Close()
	var app int32
	if err := probe.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app); err != nil {
		return err
	}
	if app != k.ApplicationID {
		return fmt.Errorf("%w (%s)", ErrNotDatabase, k.Name)
	}
	return nil
}

func (d *DB) check(ctx context.Context, k Kind, upgrade bool) error {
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
	case version < k.version() && !upgrade:
		return schemaError{fmt.Sprintf("%s schema %d; this binary reads %d only after upgrading it, which this open doesn't do", k.Name, version, k.version()), ErrOlderSchema}
	case version < k.version():
		return d.upgrade(ctx, k, version)
	}
	return nil
}

func (d *DB) upgrade(ctx context.Context, k Kind, from int) error {
	// Hold the write lock for the snapshot and the steps, so no write lands
	// between them and two processes can't both upgrade.
	tx, err := d.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == k.version() {
		return nil // another process upgraded first
	}
	if version != from {
		return fmt.Errorf("%s schema changed during upgrade", k.Name)
	}
	snapshot := fmt.Sprintf("%s.pre-v%d-%d", d.Path, k.version(), time.Now().UnixNano())
	if err := d.snapshot(ctx, snapshot); err != nil {
		return fmt.Errorf("snapshot before upgrade: %w", err)
	}
	for i, step := range k.Steps[from:] {
		if err := step(ctx, tx); err != nil {
			return StepError{Step: from + i + 1, Err: err}
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", k.version())); err != nil {
		return err
	}
	return tx.Commit()
}

// snapshot copies the committed database into a new file, created 0600
// before any content is written. It reads through its own connection while
// the caller holds the write lock. That connection passes the guard: opened
// by path alone after the database was replaced, it would be the only one on
// the new file, and its close would write the old WAL into that file and
// delete the WAL (#505).
func (d *DB) snapshot(ctx context.Context, path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	f.Close()
	err = func() error {
		r := d.pool(dsn(d.Path, false, busyTimeout, false))
		defer r.Close()
		_, err := r.ExecContext(ctx, "VACUUM INTO ?", path)
		return err
	}()
	if err == nil {
		// SQLite doesn't fsync a VACUUM INTO file; the snapshot is the only
		// way back, so it must be on disk before the upgrade commits.
		err = syncFile(path)
	}
	if err == nil {
		err = syncDir(filepath.Dir(path))
	}
	if err != nil {
		// This operation owns only the snapshot file it just created.
		os.Remove(path)
	}
	return err
}

// transact runs fn in one write transaction (BEGIN IMMEDIATE) and commits.
func (d *DB) transact(ctx context.Context, fn func(*sql.Tx) error) error {
	if d.Writer == nil {
		return ErrReadOnly
	}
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

// TransactWithin is Transact, but waits for another process's write lock for
// up to wait instead of the writer's own time. It keeps the writer's one
// connection for that long, so writes queued behind it wait less too.
func (d *DB) TransactWithin(ctx context.Context, wait time.Duration, fn func(*sql.Tx) error) (err error) {
	if d.Writer == nil {
		return ErrReadOnly
	}
	c, err := d.Writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, c.Close()) }()
	set := func(ctx context.Context, wait time.Duration) error {
		_, err := c.ExecContext(ctx, "PRAGMA busy_timeout("+strconv.Itoa(int(max(wait, 0)/time.Millisecond))+")")
		return err
	}
	if err := set(ctx, wait); err != nil {
		return err
	}
	// A connection the context's end made unusable is dropped, and its
	// replacement opens with the writer's own wait.
	defer func() {
		if e := set(context.WithoutCancel(ctx), d.wait); e != nil && !errors.Is(e, driver.ErrBadConn) {
			err = errors.Join(err, e)
		}
	}()
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}

// Exec returns a step that runs fixed DDL.
func Exec(ddl string) Step {
	return func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, ddl)
		return err
	}
}
