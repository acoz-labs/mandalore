package sqlstore

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var ctx = context.Background()

func kind(steps ...Step) Kind {
	return Kind{Name: "test", ApplicationID: 0x54455354, Steps: steps}
}

var v1 = Exec("CREATE TABLE a (x INTEGER) STRICT")

func create(t *testing.T, k Kind) (*DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Create(ctx, path, k, nil)
	if err != nil {
		t.Fatal(err)
	}
	return d, path
}

func TestSettingsHoldOnEveryPooledConnection(t *testing.T) {
	d, _ := create(t, kind(v1))
	defer d.Close()
	want := map[string]string{"journal_mode": "wal", "synchronous": "2", "foreign_keys": "1", "busy_timeout": "5000", "recursive_triggers": "1", "wal_autocheckpoint": "0"}
	check := func(name string, c *sql.Conn, extra map[string]string) {
		for pragma, v := range extra {
			var got string
			if err := c.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil || got != v {
				t.Errorf("%s %s = %q, %v; want %q", name, pragma, got, err, v)
			}
		}
	}
	// Pin four reader connections at once, so each is a distinct one.
	var held []*sql.Conn
	for i := range 4 {
		c, err := d.Reader.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
		check("reader "+string(rune('0'+i)), c, want)
		check("reader", c, map[string]string{"query_only": "1"})
		if _, err := c.ExecContext(ctx, "INSERT INTO a VALUES (1)"); err == nil {
			t.Fatal("reader connection wrote")
		}
	}
	for _, c := range held {
		c.Close()
	}
	w, err := d.Writer.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	check("writer", w, want)
	w.Close()
}

func TestWriterTransactionsBeginImmediate(t *testing.T) {
	d, path := create(t, kind(v1))
	defer d.Close()
	tx, err := d.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// No statement has run in tx, so only BEGIN IMMEDIATE holds the lock.
	other, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Exec("BEGIN IMMEDIATE"); err == nil || !strings.Contains(err.Error(), "locked") && !strings.Contains(err.Error(), "busy") {
		t.Fatalf("a second writer got the lock: %v", err)
	}
}

func journalMode(t *testing.T, path string) string {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var mode string
	if err := raw.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	return mode
}

func TestRefusedFileIsLeftUnchanged(t *testing.T) {
	plain := filepath.Join(t.TempDir(), "plain.db")
	raw, err := sql.Open("sqlite", plain)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE TABLE t (x)"); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if _, err := Open(ctx, plain, kind(v1)); !errors.Is(err, ErrNotDatabase) {
		t.Fatalf("plain SQLite file: %v", err)
	}
	if mode := journalMode(t, plain); mode != "delete" {
		t.Fatalf("refused file's journal mode became %q", mode)
	}
}

func TestConcurrentUpgradesBothSucceedOnce(t *testing.T) {
	d, path := create(t, kind(v1))
	d.Close()
	v2 := kind(v1, Exec("CREATE TABLE b (x INTEGER) STRICT"))
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			d, err := Open(ctx, path, v2)
			if err == nil {
				d.Close()
			}
			errs <- err
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent upgrade: %v", err)
		}
	}
	if snaps := snapshots(t, path); len(snaps) != 1 {
		t.Fatalf("want one snapshot, got %v", snaps)
	}
}

func TestCreateRefusesExistingAndLeavesNothingOnFailure(t *testing.T) {
	d, path := create(t, kind(v1))
	d.Close()
	if _, err := Create(ctx, path, kind(v1), nil); !errors.Is(err, ErrExists) {
		t.Fatalf("existing path: %v", err)
	}
	dir := t.TempDir()
	failing := filepath.Join(dir, "fail.db")
	if _, err := Create(ctx, failing, kind(v1), func(context.Context, *sql.Tx) error { return errors.New("init failed") }); err == nil {
		t.Fatal("failed init created a database")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("failed create left %v", entries)
	}
}

// A WAL or shared-memory file beside the target is another database's;
// Create refuses rather than let SQLite replay it, and a panic in init
// leaves no staging file behind.
func TestCreateRefusesStaleSidecarsAndCleansUpAfterAPanic(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm"} {
		dir := t.TempDir()
		path := filepath.Join(dir, "new.db")
		if err := os.WriteFile(path+suffix, []byte("stale"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Create(ctx, path, kind(v1), nil); !errors.Is(err, ErrStaleSidecar) {
			t.Fatalf("%s beside the target: %v", suffix, err)
		}
	}
	dir := t.TempDir()
	func() {
		defer func() { _ = recover() }()
		Create(ctx, filepath.Join(dir, "panic.db"), kind(v1), func(context.Context, *sql.Tx) error { panic("synthetic") })
	}()
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("a panicking init left %v", entries)
	}
}

func TestOpenRefusesOtherKindsAndLinks(t *testing.T) {
	d, path := create(t, kind(v1))
	d.Close()
	other := Kind{Name: "other", ApplicationID: 1, Steps: []Step{v1}}
	if _, err := Open(ctx, path, other); !errors.Is(err, ErrNotDatabase) {
		t.Fatalf("other kind: %v", err)
	}
	link := filepath.Join(t.TempDir(), "link.db")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, link, kind(v1)); err == nil {
		t.Fatal("opened through a symlink")
	}
}

func TestNewerSchemaRefused(t *testing.T) {
	d, path := create(t, kind(v1, Exec("CREATE TABLE b (x INTEGER) STRICT")))
	d.Close()
	if _, err := Open(ctx, path, kind(v1)); !errors.Is(err, ErrNewerSchema) {
		t.Fatalf("newer schema: %v", err)
	}
}

func snapshots(t *testing.T, path string) []string {
	t.Helper()
	found, err := filepath.Glob(path + ".pre-v*")
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestUpgradeSnapshotsThenAppliesForward(t *testing.T) {
	d, path := create(t, kind(v1))
	if _, err := d.Writer.Exec("INSERT INTO a VALUES (7)"); err != nil {
		t.Fatal(err)
	}
	d.Close()
	d, err := Open(ctx, path, kind(v1, Exec("CREATE TABLE b (x INTEGER) STRICT")))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var version int
	if err := d.Reader.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 2 {
		t.Fatalf("version %d, %v", version, err)
	}
	if _, err := d.Writer.Exec("INSERT INTO b VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	snaps := snapshots(t, path)
	if len(snaps) != 1 || !strings.Contains(snaps[0], ".pre-v2-") {
		t.Fatalf("snapshots %v", snaps)
	}
	info, err := os.Stat(snaps[0])
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("snapshot mode %v, %v", info, err)
	}
	old, err := Open(ctx, snaps[0], kind(v1))
	if err != nil {
		t.Fatalf("snapshot isn't the old database: %v", err)
	}
	defer old.Close()
	var x int
	if err := old.Reader.QueryRow("SELECT x FROM a").Scan(&x); err != nil || x != 7 {
		t.Fatalf("snapshot content %d, %v", x, err)
	}
}

// vacuumHook runs before and after the copy's VACUUM INTO on the connection
// it wraps, or fails it.
type vacuumHook struct {
	*conn
	before, after func()
	fail          error
}

func (h vacuumHook) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if !strings.HasPrefix(query, "VACUUM INTO") {
		return h.conn.ExecContext(ctx, query, args)
	}
	if h.fail != nil {
		return nil, h.fail
	}
	h.before()
	defer h.after()
	return h.conn.ExecContext(ctx, query, args)
}

func (h vacuumHook) Close() error { return h.conn.Conn.Close() }

// The database replaced at each moment of the pre-upgrade copy, with five rows
// only in its WAL (#505). Before the copy's connection opens, and during that
// open, the copy is refused and leaves no file; once it is open it holds the
// old files, so the copy is whole and its close records the change. At every moment the old
// file with its WAL keeps the rows and the new file isn't touched. During the
// open that holds only for a readable database of the same kind, as here:
// conns.open names what it doesn't cover.
func TestPreUpgradeCopyOfAReplacedDatabase(t *testing.T) {
	for _, moment := range []string{"before it opens", "during its open", "while it is open", "at its close"} {
		t.Run(moment, func(t *testing.T) {
			d, path := create(t, kind(v1))
			insert(t, d, 5)
			other := filepath.Join(t.TempDir(), "other.db")
			o, err := Create(ctx, other, kind(v1), nil)
			if err != nil {
				t.Fatal(err)
			}
			o.Close()
			newFile, err := os.ReadFile(other)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := d.Writer.BeginTx(ctx, nil) // as the upgrade does
			if err != nil {
				t.Fatal(err)
			}
			swapped := false
			swap := func(at string) func() {
				return func() {
					if at == moment {
						swapped = true
						if err := errors.Join(os.Rename(path, path+".old"), os.Rename(other, path)); err != nil {
							t.Error(err)
						}
					}
				}
			}
			swap("before it opens")()
			orig := driverOpen
			driverOpen = func(dsn string) (driver.Conn, error) {
				raw, err := orig(dsn)
				if err != nil {
					return nil, err
				}
				return vacuumHook{conn: &conn{Conn: raw}, before: swap("while it is open"), after: swap("at its close")}, nil
			}
			beforeConnect = swap("during its open")
			t.Cleanup(func() { driverOpen, beforeConnect = orig, nil })
			copied := path + ".pre-v2-1"
			err = d.snapshot(ctx, copied)
			driverOpen, beforeConnect = orig, nil
			if !swapped {
				t.Error("the copy didn't open through the guard")
			}
			if moment == "before it opens" || moment == "during its open" {
				if !errors.Is(err, ErrFilesChanged) {
					t.Errorf("the copy: %v, want the guard's refusal", err)
				}
				if left := snapshots(t, path); len(left) != 0 {
					t.Errorf("the refused copy was left: %v", left)
				}
			} else {
				if n := rowsIfAny(copied); err != nil || n != 5 {
					t.Errorf("the copy holds %d of 5 rows, %v", n, err)
				}
				wantKept(t, d, 1)
			}
			if fs := d.changedFindings(); !slices.Equal(fs, []Finding{{FileDatabase, ChangeReplaced}}) {
				t.Errorf("recorded: %v", fs)
			}
			tx.Rollback()
			d.Close()
			if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, newFile) {
				t.Errorf("the new file was changed (%v)", err)
			}
			if err := os.Rename(path+"-wal", path+".old-wal"); err != nil {
				t.Errorf("the old WAL: %v", err)
			}
			if n := rowsIfAny(path + ".old"); n != 5 {
				t.Errorf("the old file with its WAL holds %d of 5 rows", n)
			}
		})
	}
}

// An upgrade whose files didn't change is never refused as if they had: a
// path lstat can't check stops nothing, and a copy that fails for another
// reason keeps its plain error and leaves no file.
func TestPreUpgradeCopyWithoutAChange(t *testing.T) {
	next := kind(v1, Exec("CREATE TABLE b (x INTEGER) STRICT"))
	t.Run("paths that can't be checked", func(t *testing.T) {
		d, path := create(t, kind(v1))
		insert(t, d, 5)
		d.Close()
		on := failLstat(t, func(string) bool { return true })
		up, err := Open(ctx, path, next)
		on()
		if err != nil {
			t.Fatal(err)
		}
		up.Close()
		if made := snapshots(t, path); len(made) != 1 || rowsIfAny(made[0]) != 5 {
			t.Errorf("copies %v, want one with 5 rows", made)
		}
	})
	t.Run("a copy that fails", func(t *testing.T) {
		d, path := create(t, kind(v1))
		insert(t, d, 5)
		d.Close()
		full := errors.New("database or disk is full (13)")
		orig := driverOpen
		t.Cleanup(func() { driverOpen = orig })
		driverOpen = func(dsn string) (driver.Conn, error) {
			raw, err := orig(dsn)
			if err != nil {
				return nil, err
			}
			return vacuumHook{conn: &conn{Conn: raw}, fail: full}, nil
		}
		_, err := Open(ctx, path, next)
		if !errors.Is(err, full) || errors.Is(err, ErrFilesChanged) {
			t.Errorf("%v, want the copy's own error alone", err)
		}
		if left := snapshots(t, path); len(left) != 0 {
			t.Errorf("the failed copy was left: %v", left)
		}
		if n := rowsIfAny(path); n != 5 {
			t.Errorf("the database holds %d of 5 rows", n)
		}
	})
}

func TestFailedUpgradeChangesNothing(t *testing.T) {
	d, path := create(t, kind(v1))
	d.Close()
	broken := kind(v1, Exec("CREATE TABLE b (x INTEGER) STRICT"), Exec("THIS IS NOT SQL"))
	if _, err := Open(ctx, path, broken); err == nil {
		t.Fatal("broken upgrade succeeded")
	}
	d, err := Open(ctx, path, kind(v1))
	if err != nil {
		t.Fatalf("database no longer opens at its old version: %v", err)
	}
	defer d.Close()
	var n int
	if err := d.Reader.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name = 'b'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("partial upgrade left table b: %d, %v", n, err)
	}
}

func TestOpenReadOnlyChangesNothing(t *testing.T) {
	d, path := create(t, kind(v1))
	d.Close()
	// An older schema is refused, not upgraded: no snapshot, no new table.
	if _, err := OpenReadOnly(ctx, path, kind(v1, Exec("CREATE TABLE b (x INTEGER) STRICT"))); err == nil {
		t.Fatal("read-only open accepted an older schema")
	}
	if snaps := snapshots(t, path); len(snaps) != 0 {
		t.Fatalf("read-only open snapshotted: %v", snaps)
	}
	r, err := OpenReadOnly(ctx, path, kind(v1))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.Transact(ctx, func(*sql.Tx) error { return nil }); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("write through a read-only database: %v", err)
	}
	if _, err := r.Reader.Exec("INSERT INTO a VALUES (1)"); err == nil {
		t.Fatal("read-only pool wrote")
	}
}

// CreateAt loads rows at an earlier step, then runs the later steps over
// them and finish, as one transaction: a later step that fails, or a
// finish that fails, leaves nothing behind.
func TestCreateAtRunsTheLaterStepsOverTheLoad(t *testing.T) {
	// Step 2 moves a's rows into b and drops a, as a step that converts
	// data does; it can see only rows that load wrote before it.
	k := kind(v1, Exec("CREATE TABLE b (x INTEGER) STRICT; INSERT INTO b SELECT x * 10 FROM a; DROP TABLE a"))
	load := func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO a VALUES (4)")
		return err
	}
	var finished int
	finish := func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT x FROM b").Scan(&finished)
	}
	path := filepath.Join(t.TempDir(), "at.db")
	d, err := CreateAt(ctx, path, k, 1, load, finish)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var version, x int
	if err := d.Reader.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 2 {
		t.Fatalf("version %d, %v", version, err)
	}
	if err := d.Reader.QueryRow("SELECT x FROM b").Scan(&x); err != nil || x != 40 || finished != 40 {
		t.Fatalf("b holds %d, finish saw %d (%v); want 40 from the loaded 4", x, finished, err)
	}
	if snaps := snapshots(t, path); len(snaps) != 0 {
		t.Fatalf("a create made snapshots %v", snaps)
	}
	failing := kind(v1, Exec("SELECT RAISE(ABORT, 'step failed')"))
	for name, call := range map[string]func(string) error{
		"a later step fails": func(p string) error {
			_, err := CreateAt(ctx, p, failing, 1, load, nil)
			if step := (StepError{}); !errors.As(err, &step) || step.Step != 2 {
				t.Errorf("a later step's failure: %v, want a StepError for step 2", err)
			}
			return err
		},
		"finish fails": func(p string) error {
			_, err := CreateAt(ctx, p, k, 1, load, func(context.Context, *sql.Tx) error { return errors.New("finish failed") })
			return err
		},
	} {
		dir := t.TempDir()
		if err := call(filepath.Join(dir, "fail.db")); err == nil {
			t.Fatalf("%s: created a database", name)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("%s: left %v", name, entries)
		}
	}
	for _, at := range []int{0, 3} {
		if _, err := CreateAt(ctx, filepath.Join(t.TempDir(), "bad.db"), k, at, nil, nil); err == nil {
			t.Fatalf("CreateAt at step %d of 2 succeeded", at)
		}
	}
}

func TestWriteWaitAndSelfCheckpointCombine(t *testing.T) {
	writer := func(d *DB) map[string]string {
		got := map[string]string{}
		for _, p := range []string{"busy_timeout", "wal_autocheckpoint", "journal_size_limit"} {
			var v string
			if err := d.Writer.QueryRowContext(ctx, "PRAGMA "+p).Scan(&v); err != nil {
				t.Fatal(err)
			}
			got[p] = v
		}
		return got
	}
	want := map[string]string{"busy_timeout": "250", "wal_autocheckpoint": "1000", "journal_size_limit": "4194304"}
	for _, order := range []string{"wait first", "self-checkpoint first"} {
		d, _ := create(t, kind(v1))
		steps := []func() error{func() error { return d.SetWriteWait(250 * time.Millisecond) }, d.SelfCheckpoint}
		if order != "wait first" {
			steps[0], steps[1] = steps[1], steps[0]
		}
		for _, step := range steps {
			if err := step(); err != nil {
				t.Fatal(err)
			}
		}
		if got := writer(d); !maps.Equal(got, want) {
			t.Errorf("%s: writer settings %v, want %v", order, got, want)
		}
		var auto string
		if err := d.Reader.QueryRowContext(ctx, "PRAGMA wal_autocheckpoint").Scan(&auto); err != nil || auto != "0" {
			t.Errorf("%s: reader wal_autocheckpoint = %q, %v; want 0", order, auto, err)
		}
		d.Close()
	}
}

// TransactWithin gives up after its own wait, works when nothing holds the
// lock, and leaves the writer its usual wait either way.
func TestTransactWithin(t *testing.T) {
	d, path := create(t, kind(v1))
	defer d.Close()
	waits := func() {
		t.Helper()
		var ms int
		if err := d.Writer.QueryRow("PRAGMA busy_timeout").Scan(&ms); err != nil || ms != int(busyTimeout/time.Millisecond) {
			t.Fatalf("the writer waits %d ms: %v", ms, err)
		}
	}
	other, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ran := false
	fn := func(*sql.Tx) error { ran = true; return nil }
	for _, wait := range []time.Duration{-time.Second, 50 * time.Millisecond} {
		began := time.Now()
		if err := d.TransactWithin(ctx, wait, fn); err == nil || ran {
			t.Fatalf("behind the lock: %v, ran %v", err, ran)
		}
		if took := time.Since(began); took > busyTimeout/2 {
			t.Fatalf("waited %s for %s", took, wait)
		}
		waits()
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := d.TransactWithin(ctx, 0, fn); err != nil || !ran {
		t.Fatalf("without the lock: %v, ran %v", err, ran)
	}
	fail := errors.New("fn failed")
	if err := d.TransactWithin(ctx, 0, func(*sql.Tx) error { return fail }); !errors.Is(err, fail) {
		t.Fatalf("fn's error: %v", err)
	}
	waits()
	done, cancel := context.WithCancel(ctx)
	cancel()
	if err := d.TransactWithin(done, 0, fn); err == nil {
		t.Fatal("ran after its context ended")
	}
	waits()
}
