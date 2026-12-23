package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/testfixture"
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
	cctx, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	var n int
	if err := db.Writer.QueryRowContext(cctx, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) SELECT count(*) FROM c").Scan(&n); err == nil {
		t.Fatal("the endless statement wasn't interrupted")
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

// A WAL deleted while New opens a signet's database refuses the start with
// a message that names the file and says what to do, and the next start,
// with nothing else changing, succeeds with every record present: a
// service manager that restarts at once never loops (#459).
func TestStartRefusesAWALChangedDuringStartup(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	db := c.Signets[0].Database
	before := records(t, db)
	// New opens the signet's database through more than one handle in turn;
	// the fifth pool open is the first with another connection of the same
	// handle live (found by trying each), so a WAL
	// deleted there is a change to files a connection holds. Earlier, the
	// previous handle's last close has removed the WAL itself.
	opens := 0
	restore := sqlstore.SetBeforeConnect(func(path string) {
		if path != db {
			return
		}
		opens++
		if opens == 5 {
			os.Remove(path + "-wal")
		}
	})
	_, err := newServer(c, &syncBuffer{}, fastTiming)
	restore()
	if err == nil {
		t.Fatalf("the server started on a WAL deleted during startup (%d opens)", opens)
	}
	for _, part := range []string{"signet a's database", "write-ahead log was deleted while the server was starting", "didn't start", "saves made before are kept", "start the server again"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("the startup error lacks %q: %v", part, err)
		}
	}
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatalf("the next start: %v", err)
	}
	s.Close()
	if got := records(t, db); got != before {
		t.Fatalf("%d records after the restart, %d before", got, before)
	}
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
