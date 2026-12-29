package sqlstore

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/sqlstore/interrupttest"
	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
)

func TestLockChild(t *testing.T) { locktest.Child(t) }

func init() { ConfirmDelay = 20 * time.Millisecond }

// armed opens a test database the way the server runs one: a writer with
// automatic checkpoints off (a shipper's) or self-checkpointing, a few
// commits, then Arm.
func armed(t *testing.T, self bool) (*DB, string) {
	t.Helper()
	d, path := create(t, kind(v1))
	if self {
		if err := d.SelfCheckpoint(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { d.Close() })
	insert(t, d, 3)
	if err := d.Arm(ctx); err != nil {
		t.Fatal(err)
	}
	return d, path
}

func insert(t *testing.T, d *DB, n int) {
	t.Helper()
	for range n {
		if _, err := d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)"); err != nil {
			t.Fatal(err)
		}
	}
}

func rows(t *testing.T, path string) int {
	t.Helper()
	d, err := Open(ctx, path, kind(v1))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var n int
	if err := d.Reader.QueryRowContext(ctx, "SELECT count(*) FROM a").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// replace puts a new file at path, as a program that writes a file and
// renames it into place does.
func replace(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path+".new", []byte("not the server's"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func TestCheckFilesFindsEachChange(t *testing.T) {
	changes := []struct {
		name string
		do   func(t *testing.T, path string)
		want string
	}{
		{"deleted", func(t *testing.T, p string) { os.Remove(p) }, ChangeDeleted},
		{"replaced", replace, ChangeReplaced},
		{"moved away", func(t *testing.T, p string) { os.Rename(p, p+".moved") }, ChangeMoved},
		{"moved away and replaced", func(t *testing.T, p string) { os.Rename(p, p+".moved"); replace(t, p) }, ChangeMoved},
	}
	for _, self := range []bool{false, true} {
		for _, file := range []struct{ suffix, name string }{{"", FileDatabase}, {"-wal", FileWAL}, {"-shm", FileSHM}} {
			for _, c := range changes {
				t.Run(fmt.Sprintf("self=%v/%s/%s", self, file.name, c.name), func(t *testing.T) {
					d, path := armed(t, self)
					if fs := d.CheckFiles(ctx); len(fs) != 0 {
						t.Fatalf("before the change: %v", fs)
					}
					c.do(t, path+file.suffix)
					want := []Finding{{file.name, c.want}}
					if file.name == FileDatabase && c.name == "moved away and replaced" {
						// Another file at the database's path, whatever came
						// before it: the backup stops for it.
						want = []Finding{{file.name, ChangeReplaced}}
					}
					if fs := d.CheckFiles(ctx); !slices.Equal(fs, want) {
						t.Fatalf("CheckFiles = %v, want %v", fs, want)
					}
					// The shipper stops for a WAL or shared-memory file that isn't
					// the server's, or another file at the database's path, which
					// another program could pair with the server's WAL; not for a
					// database file deleted or moved away, whose saves the backup
					// then holds the only other copy of (#451 review H1).
					err := d.Verify(nil)
					if file.name == FileDatabase && (c.name == "deleted" || c.name == "moved away") {
						if err != nil {
							t.Fatalf("Verify = %v after a database file finding", err)
						}
						size, mod, err := d.DatabaseStamp()
						if err != nil || size == 0 || mod == 0 {
							t.Fatalf("DatabaseStamp = %d %d %v, want the held file's", size, mod, err)
						}
					} else if err != ErrFilesChanged {
						t.Fatalf("Verify = %v after a finding", err)
					}
				})
			}
		}
	}
}

// A real SQLite deletes the WAL, as in #450's step 0: the server's lock is
// dropped in-process, then an SQLite without the 3.51 guard closes last.
func TestCheckFilesFindsAnUnguardedSQLiteDeletion(t *testing.T) {
	d, path := armed(t, false)
	dropLocks(t, path)
	if out := locktest.UnguardedClose(t, path); out != "" {
		t.Fatalf("the unguarded closer was refused: %s", out)
	}
	if _, err := os.Lstat(path + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("the unguarded closer left the WAL: %v", err)
	}
	// It deletes the WAL; whether it also unlinks the shared-memory file
	// depends on its version.
	if fs := d.CheckFiles(ctx); !slices.Contains(fs, Finding{FileWAL, ChangeDeleted}) {
		t.Fatalf("CheckFiles = %v, want the WAL deleted", fs)
	}
}

// dropLocks opens and closes the database file in this process, which
// drops every POSIX lock the process holds on it: #450's bug.
func dropLocks(t *testing.T, path string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if locktest.Held(t, path) {
		t.Fatal("the control didn't drop the lock")
	}
}

func TestCheckFilesKeepsTheLocks(t *testing.T) {
	for _, self := range []bool{false, true} {
		d, path := armed(t, self)
		if !locktest.Held(t, path) {
			t.Fatal("arming dropped the lock")
		}
		for range 3 {
			if fs := d.CheckFiles(ctx); len(fs) != 0 {
				t.Fatalf("CheckFiles = %v", fs)
			}
		}
		if !locktest.Held(t, path) {
			t.Fatal("a check dropped the lock")
		}
		// A check that finds something looks twice, and still opens nothing.
		os.Rename(path+"-wal", path+"-wal.moved")
		if fs := d.CheckFiles(ctx); len(fs) != 1 {
			t.Fatalf("CheckFiles = %v", fs)
		}
		if !locktest.Held(t, path) {
			t.Fatal("a check that found a change dropped the lock")
		}
		// The control: the probe sees a dropped lock.
		dropLocks(t, path)
	}
}

func TestFindingsLatch(t *testing.T) {
	t.Run("after confirmation", func(t *testing.T) {
		d, path := armed(t, false)
		os.Remove(path + "-wal")
		os.Remove(path + "-shm")
		if fs := d.CheckFiles(ctx); len(fs) == 0 {
			t.Fatal("no finding")
		}
		// Another program makes a new WAL and shared-memory file at the paths.
		locktest.Open(t, path, "rw")
		insert(t, d, 2)
		want := []Finding{{FileWAL, ChangeDeleted}, {FileSHM, ChangeDeleted}}
		for range 3 {
			if fs := d.CheckFiles(ctx); !slices.Equal(fs, want) {
				t.Fatalf("CheckFiles = %v after the files reappeared, want %v", fs, want)
			}
		}
		if fs := d.FileFindings(); !slices.Equal(fs, want) {
			t.Fatalf("FileFindings = %v", fs)
		}
	})
	t.Run("replaced between the scans", func(t *testing.T) {
		d, path := armed(t, false)
		os.Remove(path + "-wal")
		betweenScans = func() { locktest.Open(t, path, "ro") }
		t.Cleanup(func() { betweenScans = nil })
		want := []Finding{{FileWAL, ChangeDeleted}}
		if fs := d.CheckFiles(ctx); !slices.Equal(fs, want) {
			t.Fatalf("CheckFiles = %v, want %v", fs, want)
		}
	})
	t.Run("before confirmation", func(t *testing.T) {
		d, path := armed(t, false)
		os.Remove(path + "-wal")
		os.Remove(path + "-shm")
		locktest.Open(t, path, "ro")
		if _, err := os.Lstat(path + "-wal"); err != nil {
			t.Fatalf("the other program left no WAL: %v", err)
		}
		want := []Finding{{FileWAL, ChangeReplaced}, {FileSHM, ChangeReplaced}}
		if fs := d.CheckFiles(ctx); !slices.Equal(fs, want) {
			t.Fatalf("CheckFiles = %v, want %v", fs, want)
		}
	})
}

// Every pool connection closes after the deletion: the detection
// connection still holds the deleted WAL, so the evidence and the saves
// stay.
func TestTheDetectionConnectionHoldsTheEvidence(t *testing.T) {
	d, path := armed(t, false)
	os.Remove(path + "-wal")
	insert(t, d, 2)
	d.Reader.SetMaxIdleConns(0)
	if err := d.replaceWriter(dsn(d.Path, false, d.wait, d.selfCheckpoint)); !errors.Is(err, ErrFilesChanged) {
		t.Fatal(err)
	}
	if fs := d.CheckFiles(ctx); !slices.Contains(fs, Finding{FileWAL, ChangeDeleted}) {
		t.Fatalf("CheckFiles = %v after the pools closed", fs)
	}
}

// A WAL deleted before arming is a finding, and the close still keeps every
// save: the detection connection, opened by path after the deletion onto a
// new WAL, is closed when arming fails, so the pools' connections, which
// hold the deleted WAL, close last.
func TestArmingAfterADeletionIsAFinding(t *testing.T) {
	d, path := create(t, kind(v1))
	insert(t, d, 3)
	if err := d.warm(ctx); err != nil {
		t.Fatal(err)
	}
	insert(t, d, 2)
	os.Remove(path + "-wal")
	if err := d.Arm(ctx); err == nil {
		t.Fatal("arming succeeded after the WAL was deleted")
	}
	// The pools' connections opened the WAL that is gone: a change, named
	// (#459), not "couldn't be checked".
	want := []Finding{{FileWAL, ChangeDeleted}}
	if fs := d.CheckFiles(ctx); !slices.Equal(fs, want) {
		t.Fatalf("CheckFiles = %v, want %v", fs, want)
	}
	if err := d.Verify(nil); err != ErrFilesChanged {
		t.Fatalf("Verify = %v", err)
	}
	insert(t, d, 6)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	os.Remove(path + "-wal")
	os.Remove(path + "-shm")
	if n := rows(t, path); n != 11 {
		t.Fatalf("%d of 11 saves after the close", n)
	}
}

func TestCloseKeepsTheSavesOfADeletedWAL(t *testing.T) {
	for _, self := range []bool{false, true} {
		t.Run(fmt.Sprintf("self=%v", self), func(t *testing.T) {
			d, path := armed(t, self)
			os.Remove(path + "-wal")
			insert(t, d, 5)
			if err := d.Close(); err != nil {
				t.Fatal(err)
			}
			if n := rows(t, path); n != 8 {
				t.Fatalf("%d of 8 saves after the close", n)
			}
		})
	}
	t.Run("pools last", func(t *testing.T) {
		// Pool connections opened before the deletion can checkpoint it too.
		d, path := armed(t, false)
		os.Remove(path + "-wal")
		insert(t, d, 5)
		d.files.Load().close()
		d.Reader.Close()
		d.Writer.Close()
		// The pools' closes compare the files first (#459) and so hand
		// their connections to the ordered close rather than closing them.
		d.conns.closeConns(time.Now())
		if n := rows(t, path); n != 8 {
			t.Fatalf("%d of 8 saves after the pools closed last", n)
		}
	})
	t.Run("control: a read-only connection last", func(t *testing.T) {
		// What the order guards against, so this test can tell the orders
		// apart: a mode=ro connection closing last can't checkpoint.
		d, path := create(t, kind(v1))
		insert(t, d, 3)
		ro, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := ro.QueryRow("SELECT count(*) FROM a").Scan(&n); err != nil {
			t.Fatal(err)
		}
		os.Remove(path + "-wal")
		insert(t, d, 5)
		d.Close()
		ro.Close()
		if n := rowsIfAny(path); n == 8 {
			t.Fatal("a read-only connection closing last kept the deleted WAL's saves; the test can't tell the orders apart")
		}
	})
}

// rowsIfAny counts rows, or 0 when even the table is gone.
func rowsIfAny(path string) int {
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro")
	if err != nil {
		return 0
	}
	defer db.Close()
	var n int
	if db.QueryRow("SELECT count(*) FROM a").Scan(&n) != nil {
		return 0
	}
	return n
}

// The detection connection holds no read transaction between checks, so
// the WAL still restarts (#446).
func TestChecksLeaveTheWALFreeToRestart(t *testing.T) {
	for _, self := range []bool{false, true} {
		t.Run(fmt.Sprintf("self=%v", self), func(t *testing.T) {
			d, path := armed(t, self)
			for round := range 3 {
				insert(t, d, 50)
				if fs := d.CheckFiles(ctx); len(fs) != 0 {
					t.Fatalf("CheckFiles = %v", fs)
				}
				var busy, log, done int
				if err := d.Writer.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &done); err != nil {
					t.Fatal(err)
				}
				if busy != 0 || log != 0 {
					t.Fatalf("round %d: the checkpoint after a check was held back (busy %d, %d frames left)", round, busy, log)
				}
				if n := FramesInUse(path); n != 0 {
					t.Fatalf("round %d: %d frames in use after a TRUNCATE checkpoint", round, n)
				}
			}
		})
	}
}

// No false alarm across what a server does to its databases.
func TestNoFindingInNormalRunning(t *testing.T) {
	for _, self := range []bool{false, true} {
		t.Run(fmt.Sprintf("self=%v", self), func(t *testing.T) {
			d, path := armed(t, self)
			check := func(what string) {
				t.Helper()
				if fs := d.CheckFiles(ctx); len(fs) != 0 {
					t.Fatalf("after %s: %v", what, fs)
				}
			}
			check("arming")
			for _, mode := range []string{"PASSIVE", "FULL", "RESTART", "TRUNCATE"} {
				insert(t, d, 20)
				if _, err := d.Writer.ExecContext(ctx, "PRAGMA wal_checkpoint("+mode+")"); err != nil {
					t.Fatal(err)
				}
				check(mode + " checkpoint")
			}
			// Past the self-checkpointing limit: SQLite checkpoints and cuts
			// the WAL itself.
			if _, err := d.Writer.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS big (x BLOB)"); err != nil {
				t.Fatal(err)
			}
			for range 1500 {
				if _, err := d.Writer.ExecContext(ctx, "INSERT INTO big VALUES (randomblob(4000))"); err != nil {
					t.Fatal(err)
				}
			}
			check("a large WAL")
			// Reader pool churn past its idle limit.
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					var n int
					d.Reader.QueryRowContext(ctx, "SELECT count(*) FROM a, (SELECT 1 UNION SELECT 2)").Scan(&n)
				})
			}
			wg.Wait()
			d.Reader.SetMaxIdleConns(0)
			d.Reader.SetMaxIdleConns(2)
			check("reader churn")
			// A second open and close in the process: the daily check's pattern.
			other, err := Open(ctx, path, kind(v1))
			if err != nil {
				t.Fatal(err)
			}
			insert(t, other, 1)
			other.Close()
			check("a second open in the process")
			// Other processes: a read-only open, a read-write one, a write.
			for _, mode := range []string{"ro", "rw", "write"} {
				locktest.Open(t, path, mode)
				check("another process's " + mode + " open")
			}
			if err := d.Verify(nil); err != nil {
				t.Fatalf("Verify = %v in normal running", err)
			}
			// A restart: close, open, arm.
			d.Close()
			d2, err := Open(ctx, path, kind(v1))
			if err != nil {
				t.Fatal(err)
			}
			defer d2.Close()
			if err := d2.Arm(ctx); err != nil {
				t.Fatal(err)
			}
			if fs := d2.CheckFiles(ctx); len(fs) != 0 {
				t.Fatalf("after a restart: %v", fs)
			}
		})
	}
}

// Checks while saves, checkpoints and unrelated file opens run, for the
// race detector and for descriptor reuse mid-scan.
func TestNoFindingUnderLoad(t *testing.T) {
	d, path := armed(t, false)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (1)")
			d.Writer.ExecContext(ctx, "PRAGMA wal_checkpoint(RESTART)")
		}
	})
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			// Unrelated opens and closes, and the shipper's own reads of the
			// WAL, reuse descriptor numbers under the scan.
			if f, err := os.Open(os.Args[0]); err == nil {
				f.Close()
			}
			FramesInUse(path)
		}
	})
	for i := range 200 {
		if fs := d.CheckFiles(ctx); len(fs) != 0 {
			close(stop)
			wg.Wait()
			t.Fatalf("check %d: %v", i, fs)
		}
		if err := d.Verify(nil); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("check %d: Verify = %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
}

func TestVerifyComparesTheOpenedWAL(t *testing.T) {
	d, path := armed(t, false)
	f, err := os.Open(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := d.Verify(f); err != nil {
		t.Fatalf("Verify = %v for the server's own WAL", err)
	}
	other, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := d.Verify(other); err != ErrFilesChanged {
		t.Fatalf("Verify = %v for another file", err)
	}
	var unarmed DB
	if err := unarmed.Verify(other); err != nil {
		t.Fatalf("an unarmed database's Verify = %v", err)
	}
}

// A check whose listing fails reports the database unchecked for that run
// only: it latches nothing, and the shipper's Verify still passes.
func TestAFailedListingDoesntLatch(t *testing.T) {
	d, _ := armed(t, false)
	saved := fdDir
	fdDir = t.TempDir() + "/missing"
	fs := d.CheckFiles(ctx)
	fdDir = saved
	if want := []Finding{{FileDatabase, ChangeUnchecked}}; !slices.Equal(fs, want) {
		t.Fatalf("CheckFiles = %v with the listing failing, want %v", fs, want)
	}
	if fs := d.CheckFiles(ctx); len(fs) != 0 {
		t.Fatalf("CheckFiles = %v once the listing works again", fs)
	}
	if err := d.Verify(nil); err != nil {
		t.Fatalf("Verify after a failed listing: %v", err)
	}
}

// A connection opened once the live file is gone fails rather than making
// an empty database at the path, which SQLite would pair with the server's
// WAL there and checkpoint it into at its close (#451 code review H1).
func TestANewConnectionNeverCreatesAVacatedDatabase(t *testing.T) {
	for _, change := range []string{"deleted", "moved away"} {
		t.Run(change, func(t *testing.T) {
			d, path := armed(t, false)
			if change == "deleted" {
				os.Remove(path)
			} else {
				os.Rename(path, path+".moved")
			}
			for _, readOnly := range []bool{true, false} {
				db, err := sql.Open("sqlite", dsn(path, readOnly, busyTimeout, false))
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Ping(); err == nil {
					t.Errorf("readOnly=%v: a new connection opened a vacated path", readOnly)
				}
				db.Close()
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("readOnly=%v: a file at the vacated path: %v", readOnly, err)
				}
			}
			// The server's own connections still work.
			if _, err := d.Writer.Exec("CREATE TABLE after_the_change (x)"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Arming opens every pool connection and the pools keep them, so after a
// WAL is deleted, reads through all of them at once still work, and none
// makes a new WAL at the path (#451).
func TestArmedPoolsOpenNoWALByPathLater(t *testing.T) {
	d, path := armed(t, false)
	if _, err := d.Writer.Exec("CREATE TABLE before_the_deletion (x)"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	conns := make([]*sql.Conn, 0, readerConns)
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	for i := range readerConns {
		c, err := d.Reader.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
		var n int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name = 'before_the_deletion'").Scan(&n); err != nil || n != 1 {
			t.Fatalf("reader %d after the deletion: %d %v", i, n, err)
		}
	}
	if _, err := os.Lstat(path + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("a pool connection made a WAL at the path: %v", err)
	}
}

// A file put at the database's path after a deletion or a move makes the
// latched finding "replaced", whether the check or the shipper's Verify saw
// it first, and stays so once the file is gone again.
func TestAFileAtTheDatabasesPathUpgradesTheFinding(t *testing.T) {
	for _, first := range []string{ChangeDeleted, ChangeMoved} {
		for _, seenBy := range []string{"check", "verify"} {
			t.Run(first+"/"+seenBy, func(t *testing.T) {
				d, path := armed(t, false)
				if first == ChangeDeleted {
					os.Remove(path)
				} else {
					os.Rename(path, path+".moved")
				}
				if fs := d.CheckFiles(ctx); !slices.Equal(fs, []Finding{{FileDatabase, first}}) {
					t.Fatalf("after the %s: %v", first, fs)
				}
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
				if seenBy == "verify" {
					if err := d.Verify(nil); err != ErrFilesChanged {
						t.Fatalf("Verify = %v", err)
					}
					os.Remove(path)
				}
				if fs := d.CheckFiles(ctx); !slices.Equal(fs, []Finding{{FileDatabase, ChangeReplaced}}) {
					t.Fatalf("after a file was put at the path: %v", fs)
				}
				os.Remove(path)
				if fs := d.CheckFiles(ctx); !slices.Equal(fs, []Finding{{FileDatabase, ChangeReplaced}}) {
					t.Fatalf("once it was gone again: %v", fs)
				}
				if d.Verify(nil) != ErrFilesChanged {
					t.Fatal("Verify passed once the file was gone again")
				}
			})
		}
	}
}

// cancelStatement interrupts a statement running on p, which leaves the
// connection broken: database/sql then drops it, and the pool's next use
// opens a new one (#451 code review round 2). It fails unless p dropped it.
func cancelStatement(t *testing.T, p *sql.DB) {
	t.Helper()
	before := p.Stats().OpenConnections
	if err := interrupttest.Drop(p); err != nil {
		t.Fatal(err)
	}
	if after := p.Stats().OpenConnections; after != before-1 {
		t.Fatalf("the pool had %d connections before the interrupted statement and has %d after it, want one fewer", before, after)
	}
}

// After a WAL deletion, a pool connection a cancelled statement dropped
// isn't replaced: the guard refuses the new connection, so no WAL appears
// at the path, and the pools' kept connections and the detection connection
// still hold the deleted WAL's saves.
func TestACancelledStatementReopensNothingByPath(t *testing.T) {
	for _, pool := range []string{"writer", "reader"} {
		t.Run(pool, func(t *testing.T) {
			d, path := armed(t, false)
			insert(t, d, 8)
			if err := os.Remove(path + "-wal"); err != nil {
				t.Fatal(err)
			}
			var err error
			if pool == "writer" {
				cancelStatement(t, d.Writer)
				_, err = d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (2)")
			} else {
				cancelStatement(t, d.Reader)
				// Every reader at once, so the pool must replace the dropped one.
				conns := make([]*sql.Conn, 0, readerConns)
				for range readerConns {
					c, cerr := d.Reader.Conn(ctx)
					if cerr != nil {
						err = cerr
						break
					}
					conns = append(conns, c)
				}
				for _, c := range conns {
					c.Close()
				}
			}
			if !errors.Is(err, ErrFilesChanged) {
				t.Fatalf("a use needing a new connection: %v, want the files-changed refusal", err)
			}
			if _, err := os.Lstat(path + "-wal"); !os.IsNotExist(err) {
				t.Fatalf("a new connection made a WAL at the path: %v", err)
			}
			if err := d.Close(); err != nil {
				t.Fatal(err)
			}
			if n := rows(t, path); n != 11 {
				t.Fatalf("%d of 11 saves after the close", n)
			}
		})
	}
}

// A writer reopened in the guard's window, after its look and before the
// open, while the WAL is deleted, makes a new WAL at the path. It must not
// be the last connection to close: the detection connection, which holds
// the deleted WAL and is never reopened, closes after the pools and copies
// the saves in.
func TestAWriterReopenedInTheGuardsWindowDoesntCloseLast(t *testing.T) {
	d, path := armed(t, false)
	insert(t, d, 8)
	cancelStatement(t, d.Writer)
	var once sync.Once
	beforeConnect = func() { once.Do(func() { os.Remove(path + "-wal") }) }
	t.Cleanup(func() { beforeConnect = nil })
	d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (2)") // fails: a short read of the new WAL
	beforeConnect = nil
	if _, err := os.Lstat(path + "-wal"); err != nil {
		t.Fatalf("the test needs the reopened writer's new WAL at the path: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Logf("close: %v", err)
	}
	os.Remove(path + "-wal")
	os.Remove(path + "-shm")
	if n := rows(t, path); n != 11 {
		t.Fatalf("%d of 11 saves after the close", n)
	}
}

// The guard looks where a new connection would open: through the path as
// the pools hold it, symlinked folder unresolved. Repointing the folder's
// link at another database's folder refuses a reopen there.
func TestTheGuardLooksThroughTheFoldersLink(t *testing.T) {
	real := t.TempDir()
	if _, err := Create(ctx, filepath.Join(real, "test.db"), kind(v1), nil); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	o, err := Create(ctx, filepath.Join(other, "test.db"), kind(v1), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	if _, err := o.Writer.Exec("INSERT INTO a VALUES (1)"); err != nil { // its -wal and -shm
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "data")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	d, err := Open(ctx, filepath.Join(link, "test.db"), kind(v1))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	insert(t, d, 3)
	if err := d.Arm(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	cancelStatement(t, d.Writer)
	if _, err := d.Writer.ExecContext(ctx, "INSERT INTO a VALUES (2)"); !errors.Is(err, ErrFilesChanged) {
		t.Fatalf("a reopen through the repointed link: %v, want the files-changed refusal", err)
	}
}
