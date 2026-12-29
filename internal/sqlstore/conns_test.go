package sqlstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/sqlstore/interrupttest"
)

func init() { retryEvery = 20 * time.Millisecond }

// saves counts acknowledged saves: an INSERT that returned without error.
type saves struct{ acked, refused int }

func (s *saves) save(t *testing.T, d *DB, n int) {
	t.Helper()
	for range n {
		if _, err := d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)"); err != nil {
			s.refused++
			if !errors.Is(err, ErrFilesChanged) {
				t.Logf("a refused save: %v", err)
			}
			continue
		}
		s.acked++
	}
}

// kept closes d (removing what its close leaves at the paths) and fails
// unless every acknowledged save is in the file.
func (s *saves) kept(t *testing.T, d *DB, path string) {
	t.Helper()
	if err := d.Close(); err != nil {
		t.Logf("close: %v", err)
	}
	os.Remove(path + "-wal")
	os.Remove(path + "-shm")
	if n := rowsIfAny(path); n < s.acked {
		t.Fatalf("a clean stop kept %d of %d acknowledged saves", n, s.acked)
	}
}

// unarmed is a test database whose arming failed for want of a descriptor
// listing, with its pools warmed and 3 saves.
func unarmed(t *testing.T) (*DB, string) {
	t.Helper()
	d, path := create(t, kind(v1))
	t.Cleanup(func() { d.Close() })
	insert(t, d, 3)
	if err := d.warm(ctx); err != nil {
		t.Fatal(err)
	}
	listingFails.Store(true)
	defer listingFails.Store(false)
	if err := d.Arm(ctx); err == nil || errors.Is(err, ErrFilesChanged) {
		t.Fatalf("arming without a listing: %v", err)
	}
	return d, path
}

// The reported case (#459): the WAL deleted after warm-up, so arming finds a
// change; a cancelled writer statement; more writes, refused with the
// files-changed error; a clean stop keeps every save acknowledged before the
// cancel. On main none was kept.
func TestAFailedArmingKeepsTheSavesBeforeACancel(t *testing.T) {
	d, path := create(t, kind(v1))
	s := saves{}
	s.save(t, d, 3)
	if err := d.warm(ctx); err != nil {
		t.Fatal(err)
	}
	s.save(t, d, 2)
	if err := os.Remove(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	if err := d.Arm(ctx); !errors.Is(err, ErrFilesChanged) {
		t.Fatalf("arming after the WAL was deleted: %v", err)
	}
	if want := []Finding{{FileWAL, ChangeDeleted}}; !slices.Equal(d.CheckFiles(ctx), want) {
		t.Fatalf("CheckFiles = %v, want %v", d.CheckFiles(ctx), want)
	}
	before := s.acked
	cancelStatement(t, d.Writer)
	s.save(t, d, 6)
	if s.acked != before || s.refused != 6 {
		t.Fatalf("after the cancel: %d acknowledged, %d refused; want 0 and 6", s.acked-before, s.refused)
	}
	s.kept(t, d, path)
}

// A WAL renamed away holds the pools' saves under another name; nothing at
// the WAL path is a change, before arming and while the database can't be
// checked, and no later attempt arms onto a new WAL (review 1's H1: on main
// arming succeeded and the stop kept none).
func TestAMovedWALIsAChange(t *testing.T) {
	t.Run("before arming", func(t *testing.T) {
		d, path := create(t, kind(v1))
		s := saves{}
		s.save(t, d, 3)
		if err := d.warm(ctx); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+"-wal", path+"-moved"); err != nil {
			t.Fatal(err)
		}
		if err := d.Arm(ctx); !errors.Is(err, ErrFilesChanged) {
			t.Fatalf("arming after the WAL moved: %v", err)
		}
		if _, err := os.Lstat(path + "-wal"); !os.IsNotExist(err) {
			t.Fatalf("the detection connection opened and made a WAL: %v", err)
		}
		s.save(t, d, 6)
		s.kept(t, d, path)
	})
	t.Run("while unchecked", func(t *testing.T) {
		d, path := unarmed(t)
		s := saves{acked: 3}
		s.save(t, d, 2)
		if err := os.Rename(path+"-wal", path+"-moved"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * retryEvery)
		cancelStatement(t, d.Writer)
		s.save(t, d, 2) // the reopen's attempt finds the change
		if d.Armed() {
			t.Fatal("an attempt armed over a moved WAL")
		}
		if fs := d.CheckFiles(ctx); !slices.Contains(fs, Finding{FileWAL, ChangeDeleted}) || d.Armed() {
			t.Fatalf("CheckFiles = %v, armed %v", fs, d.Armed())
		}
		s.kept(t, d, path)
	})
}

// The guard's invariant: every connection it serves opened the same files
// as the live ones. A change inside an open (the WAL deleted between the
// look and SQLite's open, which then makes a new one) keeps that connection
// aside, unserved, and refuses; the next reopens are refused too, so no
// served connection is ever on another WAL (the reviewer's R7 and R8).
func TestAChangeDuringAnOpenIsNeverServed(t *testing.T) {
	for _, c := range []struct {
		armedFirst bool
		files      []string
	}{{true, []string{"-wal"}}, {false, []string{"-wal"}}, {true, []string{"-wal", "-shm"}}, {false, []string{"-wal", "-shm"}}} {
		armedFirst := c.armedFirst
		t.Run(fmt.Sprintf("armed=%v/%s", armedFirst, strings.Join(c.files, ",")), func(t *testing.T) {
			var d *DB
			var path string
			if armedFirst {
				d, path = armed(t, false)
			} else {
				d, path = unarmed(t)
			}
			s := saves{acked: 3}
			s.save(t, d, 5)
			var once sync.Once
			beforeConnect = func() {
				once.Do(func() {
					for _, f := range c.files {
						os.Remove(path + f)
					}
				})
			}
			t.Cleanup(func() { beforeConnect = nil })
			cancelStatement(t, d.Writer)
			for range 3 {
				before := s.refused
				s.save(t, d, 1)
				if s.refused == before {
					t.Fatal("a save after a change inside an open was served")
				}
			}
			beforeConnect = nil
			d.conns.mu.Lock()
			aside := len(d.conns.aside)
			var ids []pathIDs
			for l := range d.conns.live {
				ids = append(ids, l.ids)
			}
			d.conns.mu.Unlock()
			if aside != 1 {
				t.Fatalf("%d connections kept aside, want 1", aside)
			}
			for _, x := range ids {
				if x != ids[0] {
					t.Fatalf("served connections on different files: %v", ids)
				}
			}
			s.kept(t, d, path)
		})
	}
}

// A WAL deleted between two opens before arming (a writer on the old WAL, a
// reader that would make a new one) is a change at the second open, which
// is refused; the writer is kept and closes last (the attacker's 0 of 7 on
// main).
func TestADeletionBetweenOpensKeepsTheSaves(t *testing.T) {
	d, path := create(t, kind(v1))
	s := saves{}
	s.save(t, d, 2)
	if err := os.Remove(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Reader.Conn(ctx); !errors.Is(err, ErrFilesChanged) {
		t.Fatalf("a reader opened after the deletion: %v", err)
	}
	var fce *FilesChangedError
	if _, err := d.Reader.Conn(ctx); !errors.As(err, &fce) || !slices.Equal(fce.Findings, []Finding{{FileWAL, ChangeDeleted}}) {
		t.Fatalf("the refusal names %v", err)
	}
	s.save(t, d, 5)
	cancelStatement(t, d.Writer)
	wantKept(t, d, 1)
	s.save(t, d, 1)
	s.kept(t, d, path)
}

// Each kind of change is named by its file and what happened to it.
func TestEachChangeIsNamed(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(path string)
		want   []Finding
	}{
		{"WAL deleted", func(p string) { os.Remove(p + "-wal") }, []Finding{{FileWAL, ChangeDeleted}}},
		{"database replaced, WAL and shared memory deleted", func(p string) {
			os.Remove(p + "-wal")
			os.Remove(p + "-shm")
			replace(t, p)
		}, []Finding{{FileDatabase, ChangeReplaced}, {FileWAL, ChangeDeleted}, {FileSHM, ChangeDeleted}}},
		{"all three deleted", func(p string) {
			for _, x := range []string{"", "-wal", "-shm"} {
				os.Remove(p + x)
			}
		}, []Finding{{FileDatabase, ChangeDeleted}, {FileWAL, ChangeDeleted}, {FileSHM, ChangeDeleted}}},
		{"database moved away", func(p string) { os.Rename(p, p+".moved") }, []Finding{{FileDatabase, ChangeMoved}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, path := create(t, kind(v1))
			t.Cleanup(func() { d.Close() })
			insert(t, d, 2)
			c.change(path)
			if err := d.Arm(ctx); !errors.Is(err, ErrFilesChanged) {
				t.Fatalf("Arm = %v", err)
			}
			if fs := d.CheckFiles(ctx); !slices.Equal(fs, c.want) {
				t.Fatalf("CheckFiles = %v, want %v", fs, c.want)
			}
			if _, err := d.Reader.Conn(ctx); !errors.Is(err, ErrFilesChanged) {
				t.Fatalf("a new connection after the change: %v", err)
			}
		})
	}
}

// A change after the comparison and before the detection connection opens
// is found after its open: the attempt closes that connection, which may
// hold a new WAL, so it never closes last. A deletion shows in the
// descriptor listing; a rename doesn't (the descriptor's file is still
// linked, under another name), and only the live connections' records
// catch it.
func TestAChangeFoundAfterTheDetectionOpenClosesIt(t *testing.T) {
	for name, change := range map[string]func(path string){
		"deleted": func(p string) { os.Remove(p + "-wal") },
		"renamed": func(p string) { os.Rename(p+"-wal", p+"-moved") },
	} {
		t.Run(name, func(t *testing.T) {
			d, path := create(t, kind(v1))
			s := saves{}
			s.save(t, d, 3)
			if err := d.warm(ctx); err != nil {
				t.Fatal(err)
			}
			beforeDetection = func() { change(path) }
			t.Cleanup(func() { beforeDetection = nil })
			if err := d.Arm(ctx); !errors.Is(err, ErrFilesChanged) {
				t.Fatalf("Arm = %v", err)
			}
			beforeDetection = nil
			if w := d.files.Load(); w.conn != nil || d.Armed() {
				t.Fatal("the detection connection was kept after a change")
			}
			s.save(t, d, 4)
			s.kept(t, d, path)
		})
	}
}

// No false change on a healthy database: its last pool connection opening
// and closing in a loop, beside another connection outside the pools that
// also opens and closes (and so sometimes closes last), the check and
// arming attempts.
func TestFirstOpensAndLastClosesAreNoChange(t *testing.T) {
	d, path := unarmed(t)
	d.Reader.SetMaxIdleConns(0)
	d.Writer.SetMaxIdleConns(0)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			other, err := sql.Open("sqlite", dsn(path, true, busyTimeout, false))
			if err == nil {
				var n int
				other.QueryRow("SELECT count(*) FROM a").Scan(&n)
				other.Close()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			d.CheckFiles(ctx)
		}
	}()
	for i := range 1500 {
		var n int
		if err := d.Reader.QueryRowContext(ctx, "SELECT count(*) FROM a").Scan(&n); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("round %d: a healthy read refused: %v", i, err)
		}
		if i%10 == 0 {
			insert(t, d, 1)
		}
	}
	close(stop)
	wg.Wait()
	if fs := d.changedFindings(); len(fs) > 0 {
		t.Fatalf("a false change: %v", fs)
	}
}

// With the files untouched and arming failed (a cancelled start context, a
// failing listing that stays failed), open connections keep serving, and a
// client's save cancelled mid-statement doesn't stop later saves.
func TestUntouchedFilesKeepServingWithArmingFailed(t *testing.T) {
	for _, how := range []string{"cancelled start", "listing fails"} {
		t.Run(how, func(t *testing.T) {
			d, path := create(t, kind(v1))
			s := saves{}
			s.save(t, d, 3)
			if err := d.warm(ctx); err != nil {
				t.Fatal(err)
			}
			if how == "cancelled start" {
				cctx, cancel := context.WithCancel(ctx)
				cancel()
				if err := d.Arm(cctx); err == nil {
					t.Fatal("arming with a cancelled context succeeded")
				}
			} else {
				listingFails.Store(true)
				t.Cleanup(func() { listingFails.Store(false) })
				if err := d.Arm(ctx); err == nil {
					t.Fatal("arming without a listing succeeded")
				}
			}
			if fs := d.FileFindings(); !slices.Equal(fs, []Finding{{FileDatabase, ChangeNotChecked}}) {
				t.Fatalf("FileFindings = %v", fs)
			}
			if err := d.Verify(nil); err == nil {
				t.Fatal("the backup verified a database that couldn't be checked")
			}
			s.save(t, d, 2)
			for range 3 {
				cancelStatement(t, d.Writer)
				time.Sleep(2 * retryEvery)
				s.save(t, d, 2)
			}
			if s.refused > 0 {
				t.Fatalf("%d saves refused with the files untouched", s.refused)
			}
			listingFails.Store(false)
			s.kept(t, d, path)
		})
	}
}

// A later attempt arms once the listing works again, made by the next new
// connection, with other connections opening meanwhile; from then the
// database is checked as if armed at start.
func TestALaterAttemptArms(t *testing.T) {
	d, path := unarmed(t)
	s := saves{acked: 3}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				// Background noise: no test event waits on this timeout.
				cctx, cancel := context.WithTimeout(ctx, time.Millisecond)
				var n int
				d.Reader.QueryRowContext(cctx, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c LIMIT 100000) SELECT count(*) FROM c").Scan(&n)
				cancel()
			}
		}()
	}
	time.Sleep(2 * retryEvery)
	cancelStatement(t, d.Writer)
	s.save(t, d, 2)
	deadline := time.Now().Add(5 * time.Second)
	for !d.Armed() && time.Now().Before(deadline) {
		time.Sleep(retryEvery)
		cancelStatement(t, d.Writer)
		s.save(t, d, 1)
	}
	close(stop)
	wg.Wait()
	if !d.Armed() {
		t.Fatal("no later attempt armed")
	}
	if fs := d.CheckFiles(ctx); len(fs) > 0 {
		t.Fatalf("CheckFiles after the later arming = %v", fs)
	}
	if err := d.Verify(nil); err != nil {
		t.Fatalf("Verify after the later arming: %v", err)
	}
	s.save(t, d, 3)
	os.Remove(path + "-wal")
	cancelStatement(t, d.Writer)
	before := s.acked
	s.save(t, d, 2)
	if s.acked != before {
		t.Fatal("a save after the deletion was served")
	}
	s.kept(t, d, path)
}

// A warm-up that can't open every connection leaves the database armed.
func TestAFailedWarmUpLeavesItArmed(t *testing.T) {
	d, _ := create(t, kind(v1))
	t.Cleanup(func() { d.Close() })
	insert(t, d, 2)
	d.Reader.SetMaxOpenConns(1)
	held, err := d.Reader.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	arming := make(chan error, 1)
	go func() { arming <- d.Arm(cctx) }()
	eventually(t, func() bool { return d.Reader.Stats().WaitCount > 0 }) // the warm-up wants the held connection
	cancel()
	if err := <-arming; !errors.Is(err, ErrWarmUp) {
		t.Fatalf("Arm = %v", err)
	}
	held.Close()
	if !d.Armed() {
		t.Fatal("a warm-up failure left the database unarmed")
	}
}

// A WAL deleted while the database couldn't be checked, with no look
// since, and a connection in use interrupted during the stop and returned
// after the others closed: the pools' closes find the change, the returned
// connection is kept, its interrupt cleared, and it closes in order.
func TestCloseFindsAChangeAndClosesInOrder(t *testing.T) {
	d, path := unarmed(t)
	s := saves{acked: 3}
	s.save(t, d, 5)
	c, err := d.Reader.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- d.Close() }()
	eventually(t, func() bool { // the pools' idle connections close first
		d.conns.mu.Lock()
		defer d.conns.mu.Unlock()
		return d.conns.closing && len(d.conns.live) == 1
	})
	interruptOn(t, c)
	c.Close()
	if err := <-closed; err != nil {
		t.Logf("close: %v", err)
	}
	os.Remove(path + "-wal")
	os.Remove(path + "-shm")
	if n := rowsIfAny(path); n < s.acked {
		t.Fatalf("kept %d of %d", n, s.acked)
	}
}

// An open after Close begins is refused.
func TestCloseRefusesLaterOpens(t *testing.T) {
	d, _ := create(t, kind(v1))
	d.Close()
	if _, err := d.conns.open(d.Path, dsn(d.Path, true, busyTimeout, false)); !errors.Is(err, ErrClosed) {
		t.Fatalf("an open after Close: %v", err)
	}
}

// The wrapper forwards exactly the optional interfaces the driver's
// connection implements: database/sql picks behaviour by type assertion, so
// one the wrapper hid would change it silently.
func TestTheConnectionWrapperKeepsTheDriversInterfaces(t *testing.T) {
	d, path := create(t, kind(v1))
	defer d.Close()
	raw, err := sqliteDriver.Open(dsn(path, false, busyTimeout, false))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	ifaces := []reflect.Type{
		reflect.TypeFor[driver.Pinger](), reflect.TypeFor[driver.Execer](), reflect.TypeFor[driver.ExecerContext](), //nolint:staticcheck
		reflect.TypeFor[driver.Queryer](), reflect.TypeFor[driver.QueryerContext](), reflect.TypeFor[driver.ConnPrepareContext](), //nolint:staticcheck
		reflect.TypeFor[driver.ConnBeginTx](), reflect.TypeFor[driver.SessionResetter](), reflect.TypeFor[driver.Validator](),
		reflect.TypeFor[driver.NamedValueChecker](), reflect.TypeFor[driver.Conn](), /* sentinel */
	}
	wrapped := reflect.TypeFor[*conn]()
	for _, i := range ifaces {
		if reflect.TypeOf(raw).Implements(i) != wrapped.Implements(i) {
			t.Errorf("%v: driver %v, wrapper %v", i, reflect.TypeOf(raw).Implements(i), wrapped.Implements(i))
		}
	}
}

// A connection's open alone creates the WAL and shared-memory file it
// records (review 2's L3): with no connection open, a fresh writer and a
// fresh reader connection, with no statement run, leave both at their
// paths. If a driver or settings change delayed the WAL's open, a record
// would say "no WAL" and the next open would read a change on a healthy
// database.
func TestAnOpenAloneCreatesTheWALItRecords(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		d, path := create(t, kind(v1))
		insert(t, d, 1)
		d.Close()
		if _, err := os.Lstat(path + "-wal"); !os.IsNotExist(err) {
			t.Fatalf("the WAL outlived the last close: %v", err)
		}
		raw, err := sqliteDriver.Open(dsn(path, readOnly, busyTimeout, false))
		if err != nil {
			t.Fatal(err)
		}
		p := statPaths(path)
		raw.Close()
		if !p.ok[1] || !p.ok[2] {
			t.Fatalf("readOnly=%v: after the open alone, WAL %v and shared memory %v at their paths", readOnly, p.ok[1], p.ok[2])
		}
	}
}

// The comparison runs while the database can't be checked: a WAL deleted
// then shows in the check within one run, as a change, and new connections
// are refused.
func TestTheCheckComparesWhileUnchecked(t *testing.T) {
	d, path := unarmed(t)
	listingFails.Store(true)
	t.Cleanup(func() { listingFails.Store(false) })
	os.Remove(path + "-wal")
	if fs := d.CheckFiles(ctx); !slices.Equal(fs, []Finding{{FileWAL, ChangeDeleted}}) {
		t.Fatalf("CheckFiles = %v", fs)
	}
	// Warm-up left every reader idle; one more must open.
	d.Reader.SetMaxOpenConns(readerConns + 1)
	var conns []*sql.Conn
	var err error
	for range readerConns + 1 {
		var c *sql.Conn
		if c, err = d.Reader.Conn(ctx); err != nil {
			break
		}
		conns = append(conns, c)
	}
	for _, c := range conns {
		c.Close()
	}
	if !errors.Is(err, ErrFilesChanged) {
		t.Fatalf("a new connection after the change: %v", err)
	}
}

// An interrupted kept connection that closes last still copies its WAL in:
// Close clears the interrupt first (without it, 0 kept).
func TestAnInterruptedKeptConnectionClosesClean(t *testing.T) {
	d, path := unarmed(t)
	d.Reader.SetMaxIdleConns(0) // only the writer holds the WAL
	s := saves{acked: 3}
	s.save(t, d, 5)
	os.Remove(path + "-wal")
	if fs := d.CheckFiles(ctx); !slices.Contains(fs, Finding{FileWAL, ChangeDeleted}) {
		t.Fatalf("CheckFiles = %v", fs)
	}
	cancelStatement(t, d.Writer)
	wantKept(t, d, 1) // the writer, interrupted
	s.kept(t, d, path)
}

// After a change, statements interrupted on every pool connection, and then
// more, never keep more connections than the pools held: later uses are
// refused, and the process's descriptors don't grow.
func TestKeptConnectionsAreBounded(t *testing.T) {
	d, path := armed(t, false)
	if err := d.warm(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := descriptors()
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(path + "-wal")
	d.CheckFiles(ctx)
	cancelStatement(t, d.Writer)
	for range readerConns {
		cancelStatement(t, d.Reader)
	}
	for range 50 {
		for _, p := range []*sql.DB{d.Writer, d.Reader} {
			if err := interrupttest.Drop(p); !errors.Is(err, ErrFilesChanged) {
				t.Fatalf("a statement with the pools empty: %v", err)
			}
		}
	}
	d.conns.mu.Lock()
	kept, live := len(d.conns.kept), len(d.conns.live)
	d.conns.mu.Unlock()
	if kept+live > 1+readerConns {
		t.Fatalf("%d kept and %d live, more than the pools hold", kept, live)
	}
	after, err := descriptors()
	if err != nil {
		t.Fatal(err)
	}
	if len(after) > len(before) {
		t.Fatalf("descriptors grew from %d to %d", len(before), len(after))
	}
	if _, err := d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)"); !errors.Is(err, ErrFilesChanged) {
		t.Fatalf("a save with the pools empty: %v", err)
	}
}

// interruptOn interrupts a statement running on c, a connection in use.
func interruptOn(t *testing.T, c *sql.Conn) {
	t.Helper()
	s, err := interrupttest.Start(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Interrupt(); err != nil {
		t.Fatal(err)
	}
}

// wantKept fails unless the guard keeps n connections the pools dropped.
func wantKept(t *testing.T, d *DB, n int) {
	t.Helper()
	d.conns.mu.Lock()
	kept := len(d.conns.kept)
	d.conns.mu.Unlock()
	if kept != n {
		t.Fatalf("the guard keeps %d dropped connections open, want %d", kept, n)
	}
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(time.Millisecond)
	}
}

// Once a change latched, new connections stay refused even if the file is
// put back: the server may have written into the moved file meanwhile, and
// connections kept since hold it.
func TestAChangeLatchesForTheGuard(t *testing.T) {
	d, path := armed(t, false)
	if err := os.Rename(path+"-wal", path+"-moved"); err != nil {
		t.Fatal(err)
	}
	d.CheckFiles(ctx)
	if err := os.Rename(path+"-moved", path+"-wal"); err != nil {
		t.Fatal(err)
	}
	cancelStatement(t, d.Writer)
	if _, err := d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)"); !errors.Is(err, ErrFilesChanged) {
		t.Fatalf("a new connection after the WAL came back: %v", err)
	}
}

// With no connection of ours live, the files changing during an open are
// another program's last close (which removes the WAL and shared memory),
// not a change: our saves are all in the database file by then.
func TestAnotherLastCloseDuringOurFirstOpenIsNoChange(t *testing.T) {
	d, path := unarmed(t)
	d.Reader.SetMaxIdleConns(0)
	d.Writer.SetMaxIdleConns(0)
	other, err := sql.Open("sqlite", dsn(path, true, busyTimeout, false))
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := other.QueryRow("SELECT count(*) FROM a").Scan(&n); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	beforeConnect = func() { once.Do(func() { other.Close() }) }
	t.Cleanup(func() { beforeConnect = nil })
	if err := d.Reader.QueryRowContext(ctx, "SELECT count(*) FROM a").Scan(&n); err != nil {
		t.Fatalf("a read after another program's last close: %v", err)
	}
	if fs := d.changedFindings(); len(fs) > 0 {
		t.Fatalf("a false change: %v", fs)
	}
}

// A connection coming back compares the files first: with arming failed
// there is no detection connection, so after a WAL deletion that nothing
// looked at yet, closing an interrupted connection at once could be the last
// close of the deleted WAL (the code attacker review: 0 of 8 kept, and later
// saves went on, unreported, into a new WAL). Once alone, then with every
// pool connection in use and all their requests cancelled together.
func TestAReturnedConnectionComparesFirst(t *testing.T) {
	t.Run("writer alone", func(t *testing.T) {
		d, path := unarmed(t)
		d.Reader.SetMaxIdleConns(0)
		s := saves{acked: 3}
		s.save(t, d, 5)
		os.Remove(path + "-wal")
		cancelStatement(t, d.Writer)
		if fs := d.changedFindings(); !slices.Equal(fs, []Finding{{FileWAL, ChangeDeleted}}) {
			t.Fatalf("findings after the return = %v", fs)
		}
		before := s.acked
		s.save(t, d, 4)
		if s.acked != before {
			t.Fatal("saves after the deletion were served")
		}
		s.kept(t, d, path)
	})
	t.Run("every connection cancelled", func(t *testing.T) {
		d, path := unarmed(t)
		s := saves{acked: 3}
		s.save(t, d, 5)
		var cs []*sql.Conn
		for i := range 1 + readerConns {
			p := d.Reader
			if i == 0 {
				p = d.Writer
			}
			c, err := p.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cs = append(cs, c)
		}
		os.Remove(path + "-wal")
		var running []*interrupttest.Statement
		for _, c := range cs {
			s, err := interrupttest.Start(c)
			if err != nil {
				t.Fatal(err)
			}
			running = append(running, s)
		}
		var wg sync.WaitGroup
		for i, c := range cs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := running[i].Interrupt(); err != nil {
					t.Error(err)
				}
				c.Close()
			}()
		}
		wg.Wait()
		wantKept(t, d, len(cs))
		s.kept(t, d, path)
	})
}

// A connection in use past Close's deadline whose statement is interrupted
// afterwards closes last; its interrupt is cleared first, so its close
// copies the saves in (the code attacker review: 0 of 8 without).
func TestALateInterruptedCloseKeepsTheSaves(t *testing.T) {
	d, path := armed(t, false)
	if err := d.warm(ctx); err != nil {
		t.Fatal(err)
	}
	s := saves{acked: 3}
	s.save(t, d, 5)
	os.Remove(path + "-wal")
	d.CheckFiles(ctx)
	c, err := d.Writer.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d.CloseBy(time.Now().Add(100 * time.Millisecond))
	d.Close()
	interruptOn(t, c)
	c.Close()
	os.Remove(path + "-wal")
	os.Remove(path + "-shm")
	if got := rowsIfAny(path); got < s.acked {
		t.Fatalf("kept %d of %d", got, s.acked)
	}
}

// A valid database put at the path during a pool connection's open: that
// connection, on the other file, is kept aside and never closed. SQLite
// tracks its locks apart from the server's connections, so its close would
// count as last and copy the server's WAL into the other file, then delete
// the WAL (the second code attacker review: 8 rows written into the other
// file). The server's saves stay in the WAL at the path, as when the file is
// replaced between opens, and the other file gets nothing.
func TestADatabaseReplacedDuringAnOpenIsNotWritten(t *testing.T) {
	other := filepath.Join(t.TempDir(), "other.db")
	o, err := Create(ctx, other, kind(v1), nil)
	if err != nil {
		t.Fatal(err)
	}
	o.Close()
	d, path := armed(t, false)
	s := saves{acked: 3}
	s.save(t, d, 5)
	var once sync.Once
	beforeConnect = func() {
		once.Do(func() {
			if err := os.Rename(path, path+".moved"); err != nil {
				t.Error(err)
			}
			if err := os.Rename(other, path); err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(func() { beforeConnect = nil })
	cancelStatement(t, d.Writer)
	s.save(t, d, 1)
	beforeConnect = nil
	d.conns.mu.Lock()
	foreign := len(d.conns.foreign)
	d.conns.mu.Unlock()
	if foreign != 1 {
		t.Fatalf("%d connections on the other file kept, want 1", foreign)
	}
	d.Close()
	if _, err := os.Lstat(path + "-wal"); err != nil {
		t.Fatalf("the server's WAL at the path: %v", err)
	}
	os.Remove(path + "-wal")
	os.Remove(path + "-shm")
	if n := rowsIfAny(path); n != 0 {
		t.Fatalf("the other file at the path got %d rows", n)
	}
}

// Close waits for a connection in use, so the saves are in the database
// file when it returns: the process exits after it, and a connection still
// open then never copies its WAL in. The file is read through a copy made
// by another process, as opening it here would drop the locks SQLite holds.
func TestCloseWaitsForAConnectionInUse(t *testing.T) {
	d, path := unarmed(t)
	s := saves{acked: 3}
	s.save(t, d, 5)
	c, err := d.Writer.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(path + "-wal")
	go func() {
		time.Sleep(100 * time.Millisecond)
		c.Close()
	}()
	d.CloseBy(time.Now().Add(5 * time.Second))
	d.Close()
	cp := filepath.Join(t.TempDir(), "copy.db")
	if out, err := exec.Command("cp", path, cp).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	if n := rowsIfAny(cp); n < s.acked {
		t.Fatalf("when Close returned, the database file held %d of %d", n, s.acked)
	}
}

// failOpen makes the guard's SQLite open fail with cause, after running
// change once, until restore is called.
func failOpen(t *testing.T, cause error, change func()) (restore func()) {
	t.Helper()
	orig := driverOpen
	var once sync.Once
	driverOpen = func(string) (driver.Conn, error) {
		if change != nil {
			once.Do(change)
		}
		return nil, cause
	}
	restore = func() { driverOpen = orig }
	t.Cleanup(restore)
	return restore
}

// failedOpenAfterAWALChange makes a writer save, with no writer connection
// in the pool (the caller sees to that), open a new connection whose
// SQLite open fails with cause after the WAL was deleted and a new one made
// at its path, as SQLite's own failed open makes it (#465: a short read on
// the refused start's fifth open). It returns the save's error.
func failedOpenAfterAWALChange(t *testing.T, d *DB, path string, cause error) error {
	t.Helper()
	if n := d.Writer.Stats().OpenConnections; n != 0 {
		t.Fatalf("the writer pool holds %d connections, so a save opens none", n)
	}
	restore := failOpen(t, cause, func() {
		os.Remove(path + "-wal")
		if err := os.WriteFile(path+"-wal", nil, 0o644); err != nil {
			t.Error(err)
		}
	})
	defer restore()
	_, err := d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)")
	return err
}

// When SQLite's open fails and the guard can see a file changed, the
// connector's error (the one Writer and Reader calls return) reports the
// change and carries SQLite's error, and the change latches for the running
// alarm and every later open (#465).
func TestAFailedOpenReportsAChangeItCanSee(t *testing.T) {
	d, path := armed(t, false)
	s := saves{acked: 3}
	s.save(t, d, 2)
	cause := errors.New("disk I/O error (522)")
	cancelStatement(t, d.Writer)
	err := failedOpenAfterAWALChange(t, d, path, cause)
	want := []Finding{{FileWAL, ChangeDeleted}}
	var fce *FilesChangedError
	if !errors.As(err, &fce) || !slices.Equal(fce.Findings, want) {
		t.Fatalf("the failed open's error: %v, want a refusal naming %v", err, want)
	}
	if !errors.Is(err, cause) {
		t.Errorf("the refusal dropped SQLite's error: %v", err)
	}
	if fs := d.changedFindings(); !slices.Equal(fs, want) {
		t.Fatalf("the alarm's view after the failed open: %v, want %v", fs, want)
	}
	if _, err := d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)"); !errors.Is(err, ErrFilesChanged) {
		t.Fatalf("the next open: %v", err)
	}
	// The armed check words the WAL by the descriptor it holds, so it may
	// say "replaced"; either way the alarm names the WAL.
	if fs := d.CheckFiles(ctx); !slices.ContainsFunc(fs, func(f Finding) bool { return f.File == FileWAL }) {
		t.Fatalf("CheckFiles = %v", fs)
	}
	s.kept(t, d, path)
}

// With no pool connection live, the armed detection connection alone holds
// the files, and a failed open's change is still a change.
func TestAFailedOpenOnAnArmedDatabaseWithNoneLiveReportsTheChange(t *testing.T) {
	d, path := armed(t, false)
	d.Writer.SetMaxIdleConns(0)
	d.Reader.SetMaxIdleConns(0)
	d.conns.mu.Lock()
	live, armedFiles := len(d.conns.live), d.conns.armed != nil
	d.conns.mu.Unlock()
	if live > 0 || !armedFiles {
		t.Fatalf("%d connections live, armed %v; want none live, armed", live, armedFiles)
	}
	cause := errors.New("disk I/O error (522)")
	err := failedOpenAfterAWALChange(t, d, path, cause)
	want := []Finding{{FileWAL, ChangeDeleted}}
	var fce *FilesChangedError
	if !errors.As(err, &fce) || !slices.Equal(fce.Findings, want) || !errors.Is(err, cause) {
		t.Fatalf("the failed open's error: %v, want a refusal naming %v with its cause", err, want)
	}
	if fs := d.changedFindings(); !slices.Equal(fs, want) {
		t.Fatalf("the alarm's view: %v, want %v", fs, want)
	}
}

// The refusal's text holds fixed words only: SQLite's error, which may name
// a path, is reachable through errors.Is and errors.As, never in the text.
func TestAFailedOpensRefusalNamesNoPath(t *testing.T) {
	d, path := armed(t, false)
	cause := errors.New("unable to open /private/example/signet.db")
	cancelStatement(t, d.Writer)
	err := failedOpenAfterAWALChange(t, d, path, cause)
	if !errors.Is(err, ErrFilesChanged) || !errors.Is(err, cause) {
		t.Fatalf("the failed open's error: %v", err)
	}
	for _, p := range []string{"/private/example", path, filepath.Dir(path)} {
		if strings.Contains(err.Error(), p) {
			t.Errorf("the refusal's text names %q: %v", p, err)
		}
	}
}

// An open that fails with every file untouched is no change: SQLite's
// error comes back as it is, nothing latches, and the next open is served.
func TestAFailedOpenWithNothingChangedPassesItsError(t *testing.T) {
	d, _ := armed(t, false)
	cause := errors.New("database is locked (5)")
	cancelStatement(t, d.Writer)
	restore := failOpen(t, cause, nil)
	_, err := d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)")
	restore()
	if !errors.Is(err, cause) || errors.Is(err, ErrFilesChanged) {
		t.Fatalf("the failed open's error: %v, want SQLite's alone", err)
	}
	if fs := d.changedFindings(); fs != nil {
		t.Fatalf("a failed open with nothing changed latched %v", fs)
	}
	insert(t, d, 1)
	if fs := d.CheckFiles(ctx); len(fs) > 0 {
		t.Fatalf("CheckFiles = %v", fs)
	}
}

// With no connection of ours live and nothing armed, a first open that
// fails after a file vanished is no change, as on the successful path:
// nothing of ours holds the file (SQLite's own failure here: the database
// file is gone).
func TestAFailedFirstOpenIsNoChange(t *testing.T) {
	d, path := create(t, kind(v1))
	t.Cleanup(func() { d.Close() })
	insert(t, d, 2)
	d.Writer.SetMaxIdleConns(0)
	d.Reader.SetMaxIdleConns(0)
	d.conns.mu.Lock()
	live, armedFiles := len(d.conns.live), d.conns.armed != nil
	d.conns.mu.Unlock()
	if live > 0 || armedFiles {
		t.Fatalf("%d connections live, armed %v; want none", live, armedFiles)
	}
	var once sync.Once
	beforeConnect = func() { once.Do(func() { os.Remove(path) }) }
	t.Cleanup(func() { beforeConnect = nil })
	_, err := d.Reader.Conn(ctx)
	beforeConnect = nil
	if err == nil || errors.Is(err, ErrFilesChanged) {
		t.Fatalf("a first open after the database file vanished: %v, want SQLite's error", err)
	}
	if fs := d.changedFindings(); fs != nil {
		t.Fatalf("a first open's failure latched %v", fs)
	}
}

// An lstat that fails other than "not found" after a failed open is a check
// that couldn't run, not a change (#459's rule): SQLite's error comes back
// and nothing latches.
func TestAFailedOpenWithAnUncheckableFileIsNoChange(t *testing.T) {
	t.Run("lstat seam", func(t *testing.T) {
		d, _ := armed(t, false)
		cause := errors.New("disk I/O error (10)")
		cancelStatement(t, d.Writer)
		restore := failOpen(t, cause, func() {
			lstatFile = func(string) (fileID, error) { return fileID{}, os.ErrPermission }
		})
		t.Cleanup(func() { lstatFile = lstatID })
		_, err := d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)")
		restore()
		lstatFile = lstatID
		if !errors.Is(err, cause) || errors.Is(err, ErrFilesChanged) {
			t.Fatalf("the failed open's error: %v, want SQLite's alone", err)
		}
		if fs := d.changedFindings(); fs != nil {
			t.Fatalf("an uncheckable file latched %v", fs)
		}
	})
	t.Run("directory search permission off", func(t *testing.T) {
		d, path := armed(t, false)
		dir := filepath.Dir(path)
		t.Cleanup(func() { os.Chmod(dir, 0o700) })
		if err := os.Chmod(dir, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := lstatID(path)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(err, os.ErrPermission) {
			t.Skipf("lstat with the folder's search permission off: %v, not a permission error (root ignores it); the lstat seam covers this", err)
		}
		cancelStatement(t, d.Writer)
		var once sync.Once
		beforeConnect = func() { once.Do(func() { os.Chmod(dir, 0o600) }) }
		t.Cleanup(func() { beforeConnect = nil })
		_, err = d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)")
		beforeConnect = nil
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err == nil || errors.Is(err, ErrFilesChanged) {
			t.Fatalf("an open in a folder without search permission: %v, want SQLite's error", err)
		}
		if fs := d.changedFindings(); fs != nil {
			t.Fatalf("an uncheckable file latched %v", fs)
		}
	})
}

// A failed open names what happened to the database file as the successful
// path does: moved away while our connections still hold it, or replaced.
func TestAFailedOpenNamesTheDatabaseFilesChange(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(t *testing.T, path string)
		want   Finding
	}{
		{"moved away", func(t *testing.T, p string) {
			if err := os.Rename(p, p+".moved"); err != nil {
				t.Error(err)
			}
		}, Finding{FileDatabase, ChangeMoved}},
		{"replaced", func(t *testing.T, p string) { replace(t, p) }, Finding{FileDatabase, ChangeReplaced}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, path := armed(t, false)
			cancelStatement(t, d.Writer)
			restore := failOpen(t, errors.New("disk I/O error (522)"), func() { c.change(t, path) })
			_, err := d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)")
			restore()
			var fce *FilesChangedError
			if !errors.As(err, &fce) || !slices.Equal(fce.Findings, []Finding{c.want}) {
				t.Fatalf("the failed open's error: %v, want a refusal naming %v", err, c.want)
			}
			if fs := d.changedFindings(); !slices.Equal(fs, []Finding{c.want}) {
				t.Fatalf("the alarm's view: %v", fs)
			}
		})
	}
}

// searchOff takes away the search permission of the database's folder, so
// lstat on its paths fails with a permission error, not "not found" (#469),
// and returns the function that gives it back. It skips where lstat still
// works (root ignores the permission).
func searchOff(t *testing.T, path string) (on func()) {
	t.Helper()
	dir := filepath.Dir(path)
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	on = func() {
		t.Helper()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := lstatID(path); !errors.Is(err, os.ErrPermission) {
		on()
		t.Skipf("lstat with the folder's search permission off: %v, not a permission error", err)
	}
	return on
}

// failLstat makes the guard's and the check's lstat (lstatFile) fail with a
// permission error on the paths match picks, until on is called.
func failLstat(t *testing.T, match func(name string) bool) (on func()) {
	t.Helper()
	t.Cleanup(func() { lstatFile = lstatID })
	lstatFile = func(name string) (fileID, error) {
		if match(name) {
			return fileID{}, &os.PathError{Op: "lstat", Path: name, Err: os.ErrPermission}
		}
		return lstatID(name)
	}
	return func() { lstatFile = lstatID }
}

// uncheckable forces an lstat error other than "not found" on every path,
// both ways: the folder's search permission off, and the lstat hook.
var uncheckable = []struct {
	name  string
	force func(t *testing.T, path string) (on func())
}{
	{"search permission off", searchOff},
	{"lstat hook", func(t *testing.T, _ string) func() { return failLstat(t, func(string) bool { return true }) }},
}

// onlyUnchecked fails unless every finding says the files couldn't be
// checked: an lstat error other than "not found" is never a change.
func onlyUnchecked(t *testing.T, what string, fs []Finding) {
	t.Helper()
	for _, f := range fs {
		if f.Change != ChangeUnchecked && f.Change != ChangeNotChecked {
			t.Fatalf("%s = %v: an lstat that couldn't run read as a change", what, fs)
		}
	}
}

// backupRuns fails if the backup shipper would refuse the armed d.
func backupRuns(t *testing.T, d *DB) {
	t.Helper()
	if file, stopped := d.StopsBackup(); stopped {
		t.Fatalf("the backup stays stopped (%q) once lstat works", file)
	}
}

// An lstat error other than "not found" before a pool connection's open is
// a check that couldn't run (#469): the guard refuses nothing on it (the
// open goes on; with the folder unsearchable SQLite's own open fails),
// latches nothing, the next open is served once lstat works, and the backup
// runs. A WAL deleted afterwards is still a change, named alone. On main
// the guard read the error as all three files gone, latched it, refused
// every later open and stopped the backup until a restart.
func TestAnUncheckableFileBeforeAnOpenRefusesNothing(t *testing.T) {
	for _, u := range uncheckable {
		t.Run(u.name, func(t *testing.T) {
			d, path := armed(t, false)
			s := saves{acked: 3}
			cancelStatement(t, d.Writer)
			on := u.force(t, path)
			_, err := d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)")
			on()
			if errors.Is(err, ErrFilesChanged) {
				t.Fatalf("an open with lstat failing was refused: %v", err)
			}
			if err == nil {
				s.acked++
			}
			if fs := d.changedFindings(); fs != nil {
				t.Fatalf("an lstat that couldn't run latched %v", fs)
			}
			backupRuns(t, d)
			s.save(t, d, 2)
			if s.refused > 0 {
				t.Fatalf("%d saves refused once lstat worked", s.refused)
			}
			d.Reader.SetMaxIdleConns(0)
			cancelStatement(t, d.Writer)
			os.Remove(path + "-wal")
			if _, err := d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)"); !errors.Is(err, ErrFilesChanged) {
				t.Fatalf("an open after the WAL was deleted: %v", err)
			}
			if want := []Finding{{FileWAL, ChangeDeleted}}; !slices.Equal(d.changedFindings(), want) {
				t.Fatalf("findings after the deletion = %v, want %v", d.changedFindings(), want)
			}
			s.kept(t, d, path)
		})
	}
}

// An open whose look couldn't check the WAL, deleted meanwhile, goes on,
// and SQLite makes a new WAL at the path; that connection is never served,
// as it would read the saves' pages without their frames: the guard takes
// the WAL to be the live connections' and sees the new one after the open.
func TestAnOpenAfterAnUncheckedLookServesNoNewWAL(t *testing.T) {
	d, path := armed(t, false)
	s := saves{acked: 3}
	s.save(t, d, 2)
	cancelStatement(t, d.Writer)
	os.Remove(path + "-wal")
	failLstat(t, func(name string) bool { return name == path+"-wal" })
	beforeConnect = func() { lstatFile = lstatID } // only the look before the open fails
	t.Cleanup(func() { beforeConnect = nil })
	_, err := d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)")
	beforeConnect = nil
	if !errors.Is(err, ErrFilesChanged) {
		t.Fatalf("an open onto a new WAL: %v", err)
	}
	if want := []Finding{{FileWAL, ChangeDeleted}}; !slices.Equal(d.changedFindings(), want) {
		t.Fatalf("findings = %v, want %v", d.changedFindings(), want)
	}
	s.kept(t, d, path)
}

// The minute check (CheckFiles) with lstat failing other than "not found"
// reports at most that it couldn't check, latches nothing, and the next
// check that works reports nothing, with the backup running; a real change
// found after it is named alone and latches, and stays through another
// check that couldn't run, and after the file is put back (#469). Armed, both the guard's comparison and
// the descriptor check look at the paths; on main the first read the error
// as the files deleted and the second as moved away, and both latched until
// a restart. Not armed, the arming attempt's comparison looks.
func TestAnUncheckableFileInTheCheckLatchesNothing(t *testing.T) {
	ConfirmDelay = 10 * time.Millisecond
	t.Cleanup(func() { ConfirmDelay = time.Second })
	for _, u := range uncheckable {
		for _, c := range []struct {
			name   string
			open   func(t *testing.T) (*DB, string)
			change func(t *testing.T, path string)
			undo   func(path string) // puts the file back, if it can be
			want   []Finding
		}{
			{"armed, WAL deleted", func(t *testing.T) (*DB, string) { return armed(t, false) },
				func(t *testing.T, p string) { os.Remove(p + "-wal") }, nil, []Finding{{FileWAL, ChangeDeleted}}},
			{"armed, database moved away", func(t *testing.T) (*DB, string) { return armed(t, false) },
				func(t *testing.T, p string) { os.Rename(p, p+".moved") },
				func(p string) { os.Rename(p+".moved", p) }, []Finding{{FileDatabase, ChangeMoved}}},
			{"not armed, WAL deleted", unarmed,
				func(t *testing.T, p string) { os.Remove(p + "-wal") }, nil, []Finding{{FileWAL, ChangeDeleted}}},
		} {
			t.Run(u.name+"/"+c.name, func(t *testing.T) {
				d, path := c.open(t)
				wasArmed := d.Armed()
				s := saves{acked: 3}
				on := u.force(t, path)
				fs := d.CheckFiles(ctx)
				file, stopped := d.StopsBackup()
				on()
				if wasArmed && (file != "" || !stopped) {
					t.Fatalf("the backup with lstat failing: stopped %v, naming %q; want stopped, naming nothing", stopped, file)
				}
				if len(fs) == 0 {
					t.Fatal("a check whose lstat failed reported nothing")
				}
				onlyUnchecked(t, "the check with lstat failing", fs)
				if got := d.changedFindings(); got != nil {
					t.Fatalf("the guard latched %v", got)
				}
				if fs := d.CheckFiles(ctx); fs != nil {
					t.Fatalf("the next check, lstat working = %v, want nothing", fs)
				}
				backupRuns(t, d)
				s.save(t, d, 2)
				if s.refused > 0 {
					t.Fatalf("%d saves refused after the check", s.refused)
				}
				c.change(t, path)
				if fs := d.CheckFiles(ctx); !slices.Equal(fs, c.want) {
					t.Fatalf("CheckFiles after the change = %v, want %v", fs, c.want)
				}
				on = u.force(t, path)
				d.CheckFiles(ctx)
				on()
				if c.undo != nil {
					c.undo(path)
				}
				if fs := d.CheckFiles(ctx); !slices.Equal(fs, c.want) || !slices.Equal(d.FileFindings(), c.want) {
					t.Fatalf("after a check that couldn't run and the file put back: CheckFiles = %v, FileFindings = %v, want %v", fs, d.FileFindings(), c.want)
				}
				// Each latch holds it, the guard's and the descriptor
				// check's, as either alone would hide the other's loss.
				if fs := d.changedFindings(); !slices.Equal(fs, c.want) {
					t.Fatalf("the guard's latch = %v, want %v", fs, c.want)
				}
				if w := d.files.Load(); wasArmed && !slices.Equal(w.findings(), c.want) {
					t.Fatalf("the descriptor check's latch = %v, want %v", w.findings(), c.want)
				}
			})
		}
	}
}

// A WAL deleted while lstat can't check its path is still found by the
// armed check: the server's descriptors show the file it holds unlinked.
func TestADeletedWALIsFoundWhileItsPathCantBeChecked(t *testing.T) {
	ConfirmDelay = 10 * time.Millisecond
	t.Cleanup(func() { ConfirmDelay = time.Second })
	d, path := armed(t, false)
	os.Remove(path + "-wal")
	failLstat(t, func(name string) bool { return strings.HasSuffix(name, "-wal") })
	fs := d.CheckFiles(ctx)
	if want := []Finding{{FileWAL, ChangeDeleted}}; !slices.Equal(d.files.Load().findings(), want) {
		t.Fatalf("the descriptor check latched %v, want %v (CheckFiles = %v)", d.files.Load().findings(), want, fs)
	}
}

// A connection opened while lstat fails on its WAL after the open records
// the WAL it found before the open, so its later close still compares it.
func TestAnOpenRecordsAFileItCouldntCheckAfterwards(t *testing.T) {
	d, path := armed(t, false)
	cancelStatement(t, d.Writer)
	beforeConnect = func() { failLstat(t, func(name string) bool { return name == path+"-wal" }) }
	t.Cleanup(func() { beforeConnect = nil })
	insert(t, d, 1)
	beforeConnect = nil
	lstatFile = lstatID
	d.conns.mu.Lock()
	defer d.conns.mu.Unlock()
	for l := range d.conns.live {
		if !l.ids.ok[1] {
			t.Fatal("a live connection records no WAL")
		}
	}
}

// A file lstat can't check hides no change to another in the same look:
// with the shared-memory file uncheckable and the WAL deleted, both the
// guard's comparison and the descriptor check latch the WAL, and the check
// adds that it couldn't check the rest.
func TestAnUncheckableFileHidesNoOtherChange(t *testing.T) {
	ConfirmDelay = 10 * time.Millisecond
	t.Cleanup(func() { ConfirmDelay = time.Second })
	d, path := armed(t, false)
	os.Remove(path + "-wal")
	w := d.files.Load()
	failLstat(t, func(name string) bool { return strings.HasSuffix(name, "-shm") })
	fs := d.CheckFiles(ctx)
	want := []Finding{{FileWAL, ChangeDeleted}}
	if !slices.Equal(d.changedFindings(), want) || !slices.Equal(w.findings(), want) {
		t.Fatalf("the guard latched %v and the descriptor check %v, want %v for each", d.changedFindings(), w.findings(), want)
	}
	if !slices.Contains(fs, Finding{FileDatabase, ChangeUnchecked}) {
		t.Fatalf("CheckFiles = %v, without that it couldn't check", fs)
	}
}

// A pool connection closed while lstat fails other than "not found" is
// kept open, the safe side (it may hold a deleted WAL's saves), but nothing
// latches and the next open is served (#469; on main it latched all three
// files gone and refused every later open). Afterwards the close path
// still keeps the connection that holds a deleted WAL's saves, its only
// holder here (not armed, readers closed), and a clean stop keeps every
// acknowledged save.
func TestAnUncheckableFileAtACloseKeepsItWithoutLatching(t *testing.T) {
	for _, u := range uncheckable {
		t.Run(u.name, func(t *testing.T) {
			d, path := unarmed(t)
			d.Reader.SetMaxIdleConns(0)
			s := saves{acked: 3}
			s.save(t, d, 2)
			on := u.force(t, path)
			cancelStatement(t, d.Writer) // the writer is dropped while lstat fails
			on()
			d.conns.mu.Lock()
			kept, changed := len(d.conns.kept), d.conns.changed
			d.conns.mu.Unlock()
			if kept != 1 || changed != nil {
				t.Fatalf("after a close with lstat failing: %d kept, latched %v; want the writer kept, nothing latched", kept, changed)
			}
			s.save(t, d, 2)
			if s.refused > 0 {
				t.Fatalf("%d saves refused after the close", s.refused)
			}
			os.Remove(path + "-wal")
			cancelStatement(t, d.Writer)
			if want := []Finding{{FileWAL, ChangeDeleted}}; !slices.Equal(d.changedFindings(), want) {
				t.Fatalf("findings after the WAL was deleted = %v, want %v", d.changedFindings(), want)
			}
			d.conns.mu.Lock()
			kept = len(d.conns.kept)
			d.conns.mu.Unlock()
			if kept != 2 {
				t.Fatalf("%d kept after the deletion, want both writers", kept)
			}
			before := s.acked
			s.save(t, d, 3)
			if s.acked != before {
				t.Fatal("saves after the deletion were served")
			}
			s.kept(t, d, path)
		})
	}
}

// Replacing the writer, and an open that fails, report a change the guard
// recorded meanwhile (#501). Before, the first returned nothing and the
// second the step's own error.
func TestAnOpenReturnsTheChangeItRecorded(t *testing.T) {
	want := []Finding{{FileWAL, ChangeDeleted}}
	check := func(t *testing.T, err error) {
		t.Helper()
		var fce *FilesChangedError
		if !errors.As(err, &fce) || !slices.Equal(fce.Findings, want) {
			t.Fatalf("%v, want a refusal naming %v", err, want)
		}
	}
	for name, replace := range map[string]func(*DB) error{
		"SetWriteWait":   func(d *DB) error { return d.SetWriteWait(time.Second) },
		"SelfCheckpoint": (*DB).SelfCheckpoint,
	} {
		t.Run(name, func(t *testing.T) {
			d, path := create(t, kind(v1))
			s := saves{}
			s.save(t, d, 3)
			if err := os.Remove(path + "-wal"); err != nil {
				t.Fatal(err)
			}
			check(t, replace(d))
			s.kept(t, d, path)
		})
	}
	t.Run("a failed open", func(t *testing.T) {
		d, path := create(t, kind(v1))
		insert(t, d, 3)
		d.Close()
		step := errors.New("the step failed")
		_, err := Open(ctx, path, kind(v1, func(context.Context, *sql.Tx) error {
			return errors.Join(os.Remove(path+"-wal"), step)
		}))
		check(t, err)
		if !errors.Is(err, step) || strings.Contains(err.Error(), step.Error()) {
			t.Errorf("the step's error should be the cause and not in the text: %v", err)
		}
		if n := rowsIfAny(path); n != 3 {
			t.Errorf("%d rows after the refused open, want 3", n)
		}
	})
}

// With the files untouched, or not checkable, neither reports a change: a
// replaced writer works and a failed open keeps its own error.
func TestAnOpenErrorWithoutAChangeStaysPlain(t *testing.T) {
	for _, u := range append(slices.Clone(uncheckable), struct {
		name  string
		force func(t *testing.T, path string) (on func())
	}{"untouched files", func(*testing.T, string) func() { return func() {} }}) {
		t.Run("replacing the writer, "+u.name, func(t *testing.T) {
			d, path := create(t, kind(v1))
			defer d.Close()
			insert(t, d, 3)
			on := u.force(t, path)
			err := d.SetWriteWait(time.Second)
			on()
			if err != nil || d.changedFindings() != nil {
				t.Fatalf("%v, recorded %v", err, d.changedFindings())
			}
			insert(t, d, 1)
		})
		t.Run("a failed open, "+u.name, func(t *testing.T) {
			d, path := create(t, kind(v1))
			d.Close()
			on := func() {}
			_, err := Open(ctx, path, kind(v1, func(ctx context.Context, tx *sql.Tx) error {
				on = u.force(t, path)
				_, err := tx.ExecContext(ctx, "INSERT INTO missing VALUES (1)")
				return err
			}))
			on()
			var step StepError
			if err == nil || errors.Is(err, ErrFilesChanged) || !errors.As(err, &step) {
				t.Fatalf("the failed open: %v, want the step's error alone", err)
			}
		})
	}
	t.Run("replacing the writer, its close fails", func(t *testing.T) {
		d, _ := create(t, kind(v1))
		defer d.Close()
		insert(t, d, 1)
		cause := errors.New("disk I/O error (10)")
		d.conns.mu.Lock()
		for l := range d.conns.live {
			l.Conn = failingClose{l.Conn, cause}
		}
		d.conns.mu.Unlock()
		if err := d.SetWriteWait(time.Second); !errors.Is(err, cause) || errors.Is(err, ErrFilesChanged) {
			t.Fatalf("%v, want SQLite's error alone", err)
		}
	})
}

type failingClose struct {
	driver.Conn
	err error
}

func (f failingClose) Close() error { return errors.Join(f.Conn.Close(), f.err) }
