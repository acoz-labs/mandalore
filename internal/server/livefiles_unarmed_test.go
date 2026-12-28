package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/sqlstore/interrupttest"
	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// serving starts s through serveOn, as mandalore serve does, and returns
// its handler, the stop and serveOn's result.
func serving(t *testing.T, s *Server) (*httptest.Server, context.CancelFunc, <-chan error) {
	t.Helper()
	h := httptest.NewServer(s.Handler())
	t.Cleanup(h.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.serveOn(ctx, listener, nil) }()
	eventually(t, 10*time.Second, "armed", s.files.armed)
	return h, cancel, done
}

// interrupt cancels a statement on db's writer, as a client disconnecting
// mid-save does: database/sql then drops the connection.
func interrupt(t *testing.T, db *sqlstore.DB) {
	t.Helper()
	if err := interrupttest.Drop(db.Writer); err != nil {
		t.Fatal(err)
	}
}

func dbOf(s *Server, role string) *sqlstore.DB {
	for _, l := range s.liveDBs() {
		if l.role == role {
			return l.db
		}
	}
	return nil
}

// A server whose databases can't be armed (no descriptor listing) and whose
// files are untouched: the database files check fails with its own
// "couldn't be checked" message, not a deletion's advice; the backup input
// says stopped; server status shows it; and saves keep working, including
// after a client's save is interrupted mid-statement (#459).
func TestUnarmedServerReportsAndKeepsServing(t *testing.T) {
	defer sqlstore.FailDescriptorListing()()
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	db := c.Signets[0].Database
	before := records(t, db)
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	h, cancel, done := serving(t, s)
	for _, scope := range []string{"a", serverdb.HealthScopeServer} {
		r := runFiles(t, s, scope)
		if r.State != serverdb.HealthFail || !strings.Contains(r.Message, "couldn't arm its check") || !strings.Contains(r.Message, "Nothing is known to be wrong") || strings.Contains(r.Message, "Don't SIGKILL") {
			t.Fatalf("%s: %+v", scope, r)
		}
	}
	if _, stopped := s.backupStopped("a"); !stopped {
		t.Error("the backup isn't stopped for a database that couldn't be checked")
	}
	if row, ok := statusRow(t, c, "a"); !ok || row.State != serverdb.HealthFail || !strings.Contains(row.Message, "Nothing is known to be wrong") {
		t.Fatalf("server status: %+v %v", row, ok)
	}
	session := connect(t, h, "/mcp", writeToken)
	save := func(n int) {
		t.Helper()
		receipt(t, mustText(t, session, rememberArgs(fmt.Sprintf("unarmed-save-%03d", n), fmt.Sprintf("Saved %d", n))))
	}
	for i := range 3 {
		save(i)
	}
	for i := 3; i < 6; i++ {
		interrupt(t, dbOf(s, roleSignet))
		save(i)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serveOn returned %v", err)
	}
	if got := records(t, db) - before; got != 6 {
		t.Fatalf("%d of 6 saves after a clean stop", got)
	}
}

// The backup, stopped while the files couldn't be checked, starts again
// once a later attempt arms: the check's next run arms, and the snapshot
// task's run begins a new generation (its failure retry does this within
// the hour).
func TestUnarmedBackupStartsAgainAfterALaterArming(t *testing.T) {
	restore := sqlstore.FailDescriptorListing()
	defer restore()
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
	if err := os.Mkdir(c.Backup.Destinations[0].Path, 0700); err != nil {
		t.Fatal(err)
	}
	s, _, _ := startServer(t, c)
	if b := s.backupHealth(context.Background(), "a"); b.State != serverdb.HealthFail {
		t.Fatalf("backup health while unchecked: %+v", b)
	}
	restore()
	if r := runFiles(t, s, "a"); r.State != serverdb.HealthOK {
		t.Fatalf("the check after the listing works again: %+v", r)
	}
	for _, task := range s.tasks() {
		if task.Name == taskSnapshot && task.Scope == "a" {
			if r := task.Run(context.Background()); r.State != serverdb.HealthOK {
				t.Fatalf("snapshot after a later arming: %+v", r)
			}
		}
	}
	eventually(t, 10*time.Second, "the stream ships", func() bool { return streamState(t, c, "a") == "shipped" })
	if b := s.backupHealth(context.Background(), "a"); b.State != serverdb.HealthOK {
		t.Fatalf("backup health after a later arming: %+v", b)
	}
}

// The reported case on each database through the real stop path: a
// connection held from before Start, the WAL deleted before Start, so
// arming finds the change; saves; an interrupted writer statement; a
// write, refused; a clean stop keeps every save acknowledged before the
// interruption, and the check names the deleted WAL, not "couldn't be
// checked" (#459).
func TestUnarmedReportedCaseKeepsTheSaves(t *testing.T) {
	for _, role := range []string{roleSignet, roleServer, roleUpkeep} {
		t.Run(role, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			s, err := newServer(c, &syncBuffer{}, fastTiming)
			if err != nil {
				t.Fatal(err)
			}
			db := dbOf(s, role)
			acked := 0
			count := func() int { return records(t, db.Path) }
			save := func(session func(int) error, n int) {
				if session(n) == nil {
					acked++
				}
			}
			var direct func(int) error
			if role != roleSignet {
				if _, err := db.Writer.Exec("CREATE TABLE cancel_probe (n)"); err != nil {
					t.Fatal(err)
				}
				direct = func(n int) error { _, err := db.Writer.Exec("INSERT INTO cancel_probe VALUES (?)", n); return err }
				count = func() int { return probeRows(t, db.Path) }
				for i := range 3 {
					save(direct, i)
				}
			}
			before := 0
			if role == roleSignet {
				before = count()
			}
			// A reader held from before Start, as the pools hold one.
			held, err := db.Reader.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(db.Path + "-wal"); err != nil {
				t.Fatal(err)
			}
			h, cancel, done := serving(t, s)
			fs := db.FileFindings()
			if len(fs) == 0 || fs[0] != (sqlstore.Finding{File: sqlstore.FileWAL, Change: sqlstore.ChangeDeleted}) {
				t.Fatalf("findings after arming = %v", fs)
			}
			if role == roleSignet {
				session := connect(t, h, "/mcp", writeToken)
				direct = func(n int) error {
					r, text := call(t, session, "memory_save", rememberArgs(fmt.Sprintf("reported-%03d", n), fmt.Sprintf("Saved %d", n)))
					if r.IsError {
						return errors.New(text)
					}
					return nil
				}
			}
			for i := 3; i < 6; i++ {
				save(direct, i)
			}
			interrupt(t, db)
			if direct(9) == nil {
				t.Error("a write after the interruption was served on changed files")
			}
			held.Close()
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("serveOn returned %v", err)
			}
			if got := count() - before; got < acked {
				t.Fatalf("a clean stop kept %d of %d acknowledged saves", got, acked)
			}
		})
	}
}

// server.db or upkeep.db deleted, moved or replaced after New, while the
// server holds it open and before Start arms the check: the server runs, its
// log and its failed check name that database and what happened to it, and
// the rows saved before are where the message implies. The connection held
// here reads them throughout, as the server's own open ones do. A moved file
// put back while the server runs, as the message says, has them after a
// clean stop; a deleted one is gone, and a replacement doesn't have them,
// though the file it displaced does (#480).
func TestStartNamesAHeldDatabasesChange(t *testing.T) {
	const saved = 5
	for _, role := range []string{roleServer, roleUpkeep} {
		for _, change := range []string{sqlstore.ChangeDeleted, sqlstore.ChangeMoved, sqlstore.ChangeReplaced} {
			t.Run(role+"/"+change, func(t *testing.T) {
				c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
				s, err := newServer(c, &syncBuffer{}, fastTiming)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := dbOf(s, role).Writer.Exec("CREATE TABLE cancel_probe (n)"); err != nil {
					t.Fatal(err)
				}
				for n := range saved {
					if _, err := dbOf(s, role).Writer.Exec("INSERT INTO cancel_probe VALUES (?)", n); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}

				logs := &syncBuffer{}
				if s, err = newServer(c, logs, fastTiming); err != nil {
					t.Fatal(err)
				}
				db := dbOf(s, role)
				held, err := db.Reader.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer held.Close()
				aside := db.Path + ".aside"
				if change == sqlstore.ChangeDeleted {
					err = os.Remove(db.Path)
				} else {
					err = os.Rename(db.Path, aside)
				}
				if err != nil {
					t.Fatal(err)
				}
				if change == sqlstore.ChangeReplaced {
					other, err := serverdb.Create(context.Background(), filepath.Join(t.TempDir(), "other.db"))
					if err != nil {
						t.Fatal(err)
					}
					if err := other.Close(); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(other.DB.Path, db.Path); err != nil {
						t.Fatal(err)
					}
				}

				_, cancel, done := serving(t, s)
				if want := "server: " + role + ": its files changed before the server could check them"; !strings.Contains(logs.String(), want) {
					t.Errorf("the start's log lacks %q:\n%s", want, logs.String())
				}
				want := "Recent saves to " + role + " are at risk: its database was " + change + " while the server held it open."
				if r := s.filesHealth(context.Background(), serverdb.HealthScopeServer); r.State != serverdb.HealthFail || !strings.HasPrefix(r.Message, want) {
					t.Errorf("the check after the start: %+v, want a failure beginning %q", r, want)
				}
				if row, ok := statusRow(t, c, serverdb.HealthScopeServer); !ok || row.State != serverdb.HealthFail || !strings.Contains(row.Message, want) {
					t.Errorf("server status: %+v %v, want a failure saying %q", row, ok, want)
				}
				var n int
				if err := held.QueryRowContext(context.Background(), "SELECT count(*) FROM cancel_probe").Scan(&n); err != nil || n != saved {
					t.Errorf("the running server's open connection reads %d of %d rows: %v", n, saved, err)
				}
				if change == sqlstore.ChangeMoved {
					if err := os.Rename(aside, db.Path); err != nil {
						t.Fatal(err)
					}
				}
				held.Close()
				cancel()
				if err := <-done; err != nil {
					t.Fatalf("serveOn returned %v", err)
				}
				switch change {
				case sqlstore.ChangeMoved:
					if n := probeRows(t, db.Path); n != saved {
						t.Errorf("the file put back has %d of %d rows after a clean stop", n, saved)
					}
				case sqlstore.ChangeDeleted:
					if _, err := os.Lstat(db.Path); !os.IsNotExist(err) {
						t.Errorf("a file is at the deleted database's path after the stop: %v", err)
					}
				case sqlstore.ChangeReplaced:
					if n := probeRows(t, aside); n != saved {
						t.Errorf("the displaced file has %d of %d rows", n, saved)
					}
					after, err := serverdb.OpenReadOnly(context.Background(), db.Path)
					if err != nil {
						t.Fatal(err)
					}
					defer after.Close()
					if err := after.DB.Reader.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name = 'cancel_probe'").Scan(&n); err != nil || n != 0 {
						t.Errorf("the replacement holds the saved rows' table: %d %v", n, err)
					}
				}
			})
		}
	}
}

// The words New refuses with when the guard finds a file changed, for each
// database (#465). This is not an end-to-end test: a real start can give
// only a signet's (TestStartRefusesAWALChangedDuringStartup and
// TestStartRefusesASignetsDatabaseChangedDuringStartup), and startupError
// says why it can't give the other two.
func TestStartupErrorNamesTheDatabase(t *testing.T) {
	plain := errors.New("plain")
	for role, whose := range map[string]string{roleServer: "server.db", roleUpkeep: "upkeep.db", "a": "signet a's database"} {
		for change, says := range map[string]string{
			sqlstore.ChangeDeleted:  "its database was deleted",
			sqlstore.ChangeMoved:    "its database was moved away",
			sqlstore.ChangeReplaced: "its database was replaced",
		} {
			refusal := &sqlstore.FilesChangedError{Findings: []sqlstore.Finding{{File: sqlstore.FileDatabase, Change: change}}, Cause: errors.New("/private/example")}
			got := startupError(role, fmt.Errorf("open: %w", refusal), plain).Error()
			want := whose + ": " + says + " while the server was starting, so it didn't start; the saves made before are kept."
			if !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "then start the server again") || strings.Contains(got, "/private/example") {
				t.Errorf("%s %s: %q, want it to begin %q and end with the advice, without the cause", role, change, got, want)
			}
		}
		if got := startupError(role, errors.New("other"), plain); got != plain {
			t.Errorf("%s: an error with no change gave %v", role, got)
		}
	}
}

// A stop while arming keeps failing (no listing, every new connection
// retrying) returns promptly and keeps the saves.
func TestUnarmedStopIsPrompt(t *testing.T) {
	defer sqlstore.FailDescriptorListing()()
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	db := c.Signets[0].Database
	before := records(t, db)
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	h, cancel, done := serving(t, s)
	session := connect(t, h, "/mcp", writeToken)
	for i := range 3 {
		receipt(t, mustText(t, session, rememberArgs(fmt.Sprintf("prompt-stop-save-%03d", i), "Saved")))
	}
	start := time.Now()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serveOn returned %v", err)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Fatalf("the stop took %v", took)
	}
	if got := records(t, db) - before; got != 3 {
		t.Fatalf("%d of 3 saves after the stop", got)
	}
}

// A WAL deleted while New opens a signet's database refuses the start, and
// the next start, with nothing else changing, succeeds with every save
// present: a service manager that restarts at once never loops (#459). Five
// saves start in a crash-left WAL, as a killed server leaves them, and are
// checked by content after the next start (#464).
//
// New opens the signet's database through two handles in turn: opens 1 and
// 2 are the upgrade probe (its writer's check, then a reader for Meta), and
// opens 3 to 5 the service handle (writer check, reader for Meta, then the
// writer ensureIndex opens while that reader is live). Each handle closes
// its check connection when signetdb.Open replaces the writer pool
// (SetWriteWait), before its reader opens, so the fifth open is the first
// with another connection of the same handle live, and a WAL deleted there
// is a change to files a connection holds; the test deletes it there.
//
//   - literal: as the issue words it. The probe's check connection closes
//     last, before open 2, so it copies the crash-left WAL into the
//     database file and removes it; the WAL deleted at the fifth open is
//     the service handle's own, empty one. This case checks the refusal's
//     message.
//   - held: a connection of the test's own, opened before New and closed
//     right after the deletion, keeps that close from being the last, so
//     the deleted WAL still holds the five saves and only the refused
//     start's close can copy them in. This case is the one that
//     catches a save lost on the refusal path, and it checks the deleted
//     WAL really held them. Its fifth open fails inside SQLite (a short
//     read); the guard still sees the deleted WAL and reports it, so this
//     case checks the same message (#465).
func TestStartRefusesAWALChangedDuringStartup(t *testing.T) {
	for _, held := range []bool{false, true} {
		name := map[bool]string{false: "literal", true: "held"}[held]
		t.Run(name, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			db := c.Signets[0].Database
			before := records(t, db)
			saved := crashLeftSaves(t, c, 5)
			var hold *sql.DB
			if held {
				var err error
				if hold, err = sql.Open("sqlite", "file:"+(&url.URL{Path: db}).EscapedPath()+"?mode=rw"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { hold.Close() })
				if n := countIn(t, hold); n != before+len(saved) {
					t.Fatalf("the held connection reads %d records, want %d", n, before+len(saved))
				}
			}
			opens, walAtFirstOpen := 0, int64(0)
			// The database file as it stood when the WAL was deleted, copied
			// by another process (opening it here would drop SQLite's locks,
			// #450): it must lack the saves, or an earlier checkpoint copied
			// them in and the case catches no lost save (#466's review).
			atDeletion := t.TempDir()
			restore := sqlstore.SetBeforeConnect(func(path string) {
				if path != db {
					return
				}
				opens++
				if fi, err := os.Lstat(path + "-wal"); opens == 1 && err == nil {
					walAtFirstOpen = fi.Size()
				}
				if opens == 5 {
					if out, err := exec.Command("cp", path, atDeletion).CombinedOutput(); err != nil {
						t.Errorf("cp: %v %s", err, out)
					}
					os.Remove(path + "-wal")
					if hold != nil {
						hold.Close()
					}
				}
			})
			t.Cleanup(restore)
			var failed []error
			restoreFailed := sqlstore.SetAfterFailedOpen(func(path string, err error) {
				if path == db {
					failed = append(failed, err)
				}
			})
			t.Cleanup(restoreFailed)
			s, err := newServer(c, &syncBuffer{}, fastTiming)
			restore()
			restoreFailed()
			if err == nil {
				s.Close()
				t.Fatalf("the server started on a WAL deleted during startup (%d opens)", opens)
			}
			if s != nil {
				t.Fatal("a refused start returned a server")
			}
			if walAtFirstOpen == 0 {
				t.Fatal("the refused start's first open found no crash-left WAL")
			}
			if opens < 5 {
				t.Fatalf("the refused start made %d opens; the WAL is deleted at the fifth", opens)
			}
			if held {
				// The fifth open must fail inside SQLite with a short read, or
				// this case no longer covers the guard's failed-open path.
				var se *sqlite.Error
				if len(failed) != 1 || !errors.As(failed[0], &se) || se.Code() != sqlite3.SQLITE_IOERR_SHORT_READ {
					t.Errorf("SQLite's failed opens in the refused start: %v, want one short read", failed)
				}
				// The held connection kept SQLite from checkpointing at the
				// earlier opens' closes, so the deleted WAL held the saves.
				if got := records(t, filepath.Join(atDeletion, filepath.Base(db))); got != before {
					t.Fatalf("the database file at the deletion held %d records, want %d: the saves weren't only in the deleted WAL", got, before)
				}
			}
			// In the held case the fifth open fails inside SQLite (a short
			// read); the guard still reports the deleted WAL (#465).
			for _, part := range []string{"signet a's database", "write-ahead log was deleted while the server was starting", "didn't start", "saves made before are kept", "start the server again"} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("the startup error lacks %q: %v", part, err)
				}
			}
			if strings.Contains(err.Error(), filepath.Dir(db)) {
				t.Errorf("the startup error names the database's folder: %v", err)
			}
			s, err = newServer(c, &syncBuffer{}, fastTiming)
			if err != nil {
				t.Fatalf("the next start: %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			bodies := recordBodies(t, db)
			for id, body := range saved {
				if bodies[id] != body {
					t.Errorf("after the next start, record %s has body %q, want %q", id, bodies[id], body)
				}
			}
			if got := records(t, db); got != before+len(saved) {
				t.Errorf("%d records after the next start, want %d (%d before, %d saved)", got, before+len(saved), before, len(saved))
			}
		})
	}
}

// signet.db deleted, moved or replaced by another signet's while New opens
// it, at the first open made beside a live connection: the start is refused,
// and the error names the signet and the change (#465, #480). The hook finds
// that open by the lock a live connection holds on the file, not by counting
// opens. The records saved before are in the file moved or displaced, and a
// file moved back serves them at the next start. A deleted file's records
// are gone, though the error says the saves made before are kept; the test
// asserts nothing about that sentence there.
func TestStartRefusesASignetsDatabaseChangedDuringStartup(t *testing.T) {
	for _, change := range []string{sqlstore.ChangeDeleted, sqlstore.ChangeMoved, sqlstore.ChangeReplaced} {
		t.Run(change, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			db := c.Signets[0].Database
			other := testfixture.NewServerSignet(t, "beta").Database
			saved := savedThenStopped(t, c, 5)
			aside := db + ".aside"
			changed := false
			restore := sqlstore.SetBeforeConnect(func(path string) {
				if path != db || changed || !locktest.Held(t, db) {
					return
				}
				changed = true
				err := os.Rename(db, aside)
				if err == nil && change == sqlstore.ChangeReplaced {
					err = os.Rename(other, db)
				}
				if err == nil && change == sqlstore.ChangeDeleted {
					err = os.Remove(aside)
				}
				if err != nil {
					t.Error(err)
				}
			})
			t.Cleanup(restore)
			s, err := newServer(c, &syncBuffer{}, fastTiming)
			restore()
			if !changed {
				t.Fatal("no open of the signet's database was made beside a live connection")
			}
			if err == nil {
				s.Close()
				t.Fatal("the server started on a database changed during startup")
			}
			want := "signet a's database: its database was " + change + " while the server was starting, so it didn't start;"
			if !strings.HasPrefix(err.Error(), want) || !strings.HasSuffix(err.Error(), "then start the server again") {
				t.Errorf("the startup error: %v, want it to begin %q and end with the advice", err, want)
			}
			holds := func(path string, want int) {
				t.Helper()
				bodies, found := recordBodies(t, path), 0
				for id, body := range saved {
					if bodies[id] == body {
						found++
					}
				}
				if found != want {
					t.Errorf("%s holds %d of the %d saved records, want %d", filepath.Base(path), found, len(saved), want)
				}
			}
			switch change {
			case sqlstore.ChangeDeleted:
				if _, err := os.Lstat(db); !os.IsNotExist(err) {
					t.Errorf("the refused start left a file at the deleted database's path: %v", err)
				}
			case sqlstore.ChangeReplaced:
				holds(aside, len(saved))
				holds(db, 0)
			case sqlstore.ChangeMoved:
				if err := os.Rename(aside, db); err != nil {
					t.Fatal(err)
				}
				if s, err = newServer(c, &syncBuffer{}, fastTiming); err != nil {
					t.Fatalf("the next start, the file moved back: %v", err)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				holds(db, len(saved))
			}
		})
	}
}

// savedThenStopped makes n saves through a server and stops it cleanly, so
// they are in the signet's database file. It returns each saved record's body
// by record ID.
func savedThenStopped(t *testing.T, c Config, n int) map[string]string {
	t.Helper()
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s.Handler())
	t.Cleanup(func() { h.Close(); s.Close() })
	session := connect(t, h, "/mcp", writeToken)
	saved := map[string]string{}
	for i := range n {
		body := fmt.Sprintf("Save %d before the change", i)
		saved[receipt(t, mustText(t, session, rememberArgs(fmt.Sprintf("before-change-save-%03d", i), body))).RecordID] = body
	}
	session.Close()
	h.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return saved
}

// crashLeftSaves makes n saves through a server and leaves them only in the
// signet's WAL, as a server killed mid-run does: the database file and WAL
// are copied by another process while the server holds them (opening them
// here would drop SQLite's locks, #450), and put back after it closes. It
// returns each saved record's body by record ID.
func crashLeftSaves(t *testing.T, c Config, n int) map[string]string {
	t.Helper()
	db := c.Signets[0].Database
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s.Handler())
	t.Cleanup(func() { h.Close(); s.Close() })
	session := connect(t, h, "/mcp", writeToken)
	saved := map[string]string{}
	for i := range n {
		body := fmt.Sprintf("Crash-left save %d", i)
		saved[receipt(t, mustText(t, session, rememberArgs(fmt.Sprintf("crash-left-save-%03d", i), body))).RecordID] = body
	}
	copies := t.TempDir()
	if out, err := exec.Command("cp", db, db+"-wal", copies).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	session.Close()
	h.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	base := filepath.Base(db)
	alone := filepath.Join(t.TempDir(), base)
	if out, err := exec.Command("cp", filepath.Join(copies, base), alone).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	if got, want := records(t, alone), records(t, db)-n; got != want {
		t.Fatalf("the database file alone holds %d records, want %d: the saves aren't only in the WAL", got, want)
	}
	if out, err := exec.Command("cp", filepath.Join(copies, base), filepath.Join(copies, base+"-wal"), filepath.Dir(db)).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	return saved
}

func countIn(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM records").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// recordBodies reads the body of every record in the records table, by
// record ID, from a closed database.
func recordBodies(t *testing.T, path string) map[string]string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT record_id, v.body FROM records JOIN revisions v USING (record_id)")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	bodies := map[string]string{}
	for rows.Next() {
		var id, body string
		if err := rows.Scan(&id, &body); err != nil {
			t.Fatal(err)
		}
		bodies[id] = body
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return bodies
}

// A start whose upkeep.db can't be opened is refused, without a panic, and
// closes what it opened: the stop's deadlines skip the databases a failed
// start never opened (the second code attacker review: a nil upkeep state
// panicked, and server.db was never closed).
func TestAFailedUpkeepOpenClosesCleanly(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	if err := os.MkdirAll(filepath.Dir(c.UpkeepDB()), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.UpkeepDB(), []byte(strings.Repeat("not a database ", 20)), 0600); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("newServer panicked: %v", r)
			}
		}()
		if _, err := newServer(c, &syncBuffer{}, fastTiming); err == nil {
			t.Fatal("the server started with an unreadable upkeep.db")
		}
	}()
	// server.db's last connection closed: its close removed the WAL.
	if _, err := os.Lstat(c.ServerDB() + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("server.db was left open: %v", err)
	}
}
