package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

func init() { sqlstore.ConfirmDelay = 20 * time.Millisecond }

// runFiles runs the database files task for a scope as the scheduler
// does, recording its health row, and returns the result.
func runFiles(t *testing.T, s *Server, scope string) *upkeepResult {
	t.Helper()
	for _, task := range s.tasks() {
		if task.Name == taskDatabaseFiles && task.Scope == scope {
			r := task.Run(context.Background())
			if err := s.upkeep.SetHealth(context.Background(), scope, task.Name, r.State, r.Message, s.now().UnixNano()); err != nil {
				t.Fatal(err)
			}
			return &upkeepResult{r.State, r.Message}
		}
	}
	t.Fatalf("no database files task for %s", scope)
	return nil
}

type upkeepResult struct{ State, Message string }

func healthz(t *testing.T, h *httptest.Server) string {
	t.Helper()
	resp, err := http.Get(h.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return strings.TrimSpace(string(b))
}

func statusRow(t *testing.T, c Config, scope string) (serverdb.HealthRow, bool) {
	t.Helper()
	st, err := Status(context.Background(), c, nil)
	if err != nil {
		t.Fatalf("server status: %v", err)
	}
	for _, x := range st {
		if x.Slug == scope {
			for _, h := range x.Health {
				if h.Check == taskDatabaseFiles {
					return h, true
				}
			}
		}
	}
	return serverdb.HealthRow{}, false
}

// The message carries what the requester asked of it (#451).
func checkAdvice(t *testing.T, msg string) {
	t.Helper()
	for _, part := range []string{"Recent saves", "at risk", "Don't SIGKILL the server or reboot the machine", "Close every other program using the database", "A clean stop can't keep the saves if another program still has the database open",
		"SIGTERM", "allow 60 seconds", `"A deleted or replaced write-ahead log" in docs/server.md`} {
		if !strings.Contains(msg, part) {
			t.Errorf("the message lacks %q:\n%s", part, msg)
		}
	}
}

func noWAL(t *testing.T, path, after string) {
	t.Helper()
	if _, err := os.Lstat(path + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("a -wal is at the path after %s: %v", after, err)
	}
}

// The alarm on each database of a server with a backup: health and
// /healthz fail with the advice, backup health fails for a backed-up
// database only, server status shows it without making a new WAL, a session
// start carries it, and it latches when a WAL reappears.
func TestDatabaseFilesAlarm(t *testing.T) {
	for _, role := range []string{roleSignet, roleServer, roleUpkeep} {
		t.Run(role, func(t *testing.T) {
			c, s, h, _ := backedUp(t)
			path, scope, stream := c.Signets[0].Database, "a", "a"
			switch role {
			case roleServer:
				path, scope, stream = c.ServerDB(), serverdb.HealthScopeServer, serverdb.HealthScopeServer
			case roleUpkeep:
				path, scope, stream = c.UpkeepDB(), serverdb.HealthScopeServer, ""
			}
			if r := runFiles(t, s, scope); r.State != serverdb.HealthOK {
				t.Fatalf("before the change: %+v", r)
			}
			if role == roleUpkeep {
				// The first start made a table here (#502), which leaves the
				// first page in the WAL; without that WAL, SQLite refuses the
				// other program's open below.
				if _, err := s.upkeep.DB.Writer.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
					t.Fatal(err)
				}
			}
			os.Remove(path + "-wal")
			r := runFiles(t, s, scope)
			if r.State != serverdb.HealthFail || !strings.Contains(r.Message, "write-ahead log was deleted") {
				t.Fatalf("after the deletion: %+v", r)
			}
			checkAdvice(t, r.Message)
			if got := healthz(t, h); got != serverdb.HealthFail {
				t.Fatalf("/healthz says %q", got)
			}
			for _, st := range []string{"a", serverdb.HealthScopeServer} {
				b := s.backupHealth(context.Background(), st)
				if failed := b.State == serverdb.HealthFail && strings.Contains(b.Message, "database files"); failed != (st == stream) {
					t.Errorf("backup health for %s: %+v", st, b)
				}
			}
			// server status beside the server: the row, and no new WAL.
			row, ok := statusRow(t, c, scope)
			if !ok || row.State != serverdb.HealthFail || row.Message != r.Message {
				t.Fatalf("server status: %+v %v", row, ok)
			}
			checkAdvice(t, row.Message)
			noWAL(t, path, "server status")
			// A session start carries it, as the last line a cap would drop.
			session := connect(t, h, "/mcp", writeToken)
			_, start := call(t, session, "memory_context", map[string]any{"event": "session-start", "shape": "text"})
			if !strings.Contains(start, "Mandalore: database files failing since") || !strings.Contains(start, "Recent saves") {
				t.Fatalf("session start:\n%s", start)
			}
			// Another program makes a new WAL; the alarm stays everywhere.
			locktest.Open(t, path, "ro")
			for range 2 {
				if r := runFiles(t, s, scope); r.State != serverdb.HealthFail {
					t.Fatalf("after a WAL reappeared: %+v", r)
				}
			}
			if got := healthz(t, h); got != serverdb.HealthFail {
				t.Fatalf("/healthz says %q after a WAL reappeared", got)
			}
			if row, ok := statusRow(t, c, scope); !ok || row.State != serverdb.HealthFail {
				t.Fatalf("server status after a WAL reappeared: %+v %v", row, ok)
			}
		})
	}
}

// A WAL that reappears before the first check: the server still finds the
// file it holds deleted.
func TestDatabaseFilesBeforeConfirmation(t *testing.T) {
	c, s, _, _ := backedUp(t)
	db := c.Signets[0].Database
	os.Remove(db + "-wal")
	os.Remove(db + "-shm")
	locktest.Open(t, db, "ro")
	if r := runFiles(t, s, "a"); r.State != serverdb.HealthFail || !strings.Contains(r.Message, "write-ahead log was replaced") {
		t.Fatalf("%+v", r)
	}
}

// server status, in the minute before the server's own check: a WAL or
// database file missing beside a running server is reported with its
// advice, and status doesn't open the database.
func TestStatusSeesAMissingWALBeforeTheServer(t *testing.T) {
	for _, missing := range []string{"-wal", ""} {
		t.Run("missing="+sqlstoreFile(missing), func(t *testing.T) {
			c, s, _, _ := backedUp(t)
			runFiles(t, s, "a")                               // the status file, as each run writes it
			if err := os.Remove(c.liveSocket()); err != nil { // a server that can't be asked
				t.Fatal(err)
			}
			db := c.Signets[0].Database
			if err := os.Remove(db + missing); err != nil {
				t.Fatal(err)
			}
			row, ok := statusRow(t, c, "a")
			if !ok || row.State != serverdb.HealthFail || !strings.Contains(row.Message, "Recent saves to this signet's database are at risk: at ") {
				t.Fatalf("server status: %+v %v", row, ok)
			}
			if missing == "-wal" {
				checkAdvice(t, row.Message)
				noWAL(t, db, "server status")
				return
			}
			if !strings.Contains(row.Message, "its database file isn't at its path now (deleted or moved)") || !strings.HasSuffix(row.Message, missingAdvice+dbSection) {
				t.Fatalf("server status: %s", row.Message)
			}
			if _, err := os.Lstat(db); !os.IsNotExist(err) {
				t.Fatalf("server status made a database at the path: %v", err)
			}
			// Only a database the running server holds is reported missing:
			// a signet it doesn't hold (added to the configuration since it
			// started, say) isn't.
			lc, ok := freshRecord(c)
			if !ok {
				t.Fatal("no status file")
			}
			lc.Held = slices.DeleteFunc(lc.Held, func(h liveFinding) bool { return h.Role == roleSignet })
			if err := writeState(c.liveCheckFile(), lc); err != nil {
				t.Fatal(err)
			}
			if _, err := Status(context.Background(), c, nil); err == nil || !strings.Contains(err.Error(), "database unreadable") {
				t.Fatalf("server status for a database the server doesn't hold: %v", err)
			}
		})
	}
}

func sqlstoreFile(suffix string) string {
	if suffix == "" {
		return "database"
	}
	return "wal"
}

func freshRecord(c Config) (liveCheck, bool) {
	lc, _, ok := loadLiveCheck(c)
	return lc, ok && lc.fresh(time.Now())
}

// A status file left by a server that has since stopped is read as the
// server's report at its time, and a stale one is only the last check.
func TestStatusReadsTheReportAsOfItsTime(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	at := time.Now().Add(-time.Minute)
	lc := liveCheck{WrittenAt: at.UnixNano(), Findings: []liveFinding{{Scope: "a", Role: roleSignet, Findings: []sqlstore.Finding{{File: sqlstore.FileWAL, Change: sqlstore.ChangeDeleted}}}}}
	if err := writeState(c.liveCheckFile(), lc); err != nil {
		t.Fatal(err)
	}
	row, ok := statusRow(t, c, "a")
	if !ok || !strings.Contains(row.Message, "The server reported at "+at.UTC().Format(time.RFC3339)) {
		t.Fatalf("server status: %+v %v", row, ok)
	}
	// A check that couldn't run found nothing, but status doesn't say so.
	unchecked := liveCheck{WrittenAt: at.Add(-liveCheckFresh).UnixNano(), Held: []liveFinding{{Scope: "a", Role: roleSignet}}, Findings: []liveFinding{{Scope: "a", Role: roleSignet, Findings: []sqlstore.Finding{{File: sqlstore.FileDatabase, Change: sqlstore.ChangeNotChecked}}}}}
	if err := writeState(c.liveCheckFile(), unchecked); err != nil {
		t.Fatal(err)
	}
	if row, _ := statusRow(t, c, "a"); row.State != serverdb.HealthWarn || !strings.Contains(row.Message, "recorded something this command can't show") {
		t.Fatalf("a check that couldn't run: %+v", row)
	}
	lc.WrittenAt = time.Now().Add(-liveCheckFresh - time.Minute).UnixNano()
	if err := writeState(c.liveCheckFile(), lc); err != nil {
		t.Fatal(err)
	}
	// A stale one is only the last check, which status names (#508).
	if row, ok := statusRow(t, c, "a"); !ok || strings.Contains(row.Message, "The server reported at") || !strings.HasPrefix(row.Message, "Not checked for this answer: ") ||
		!strings.Contains(row.Message, "The last check recorded, at "+time.Unix(0, lc.WrittenAt).UTC().Format(time.RFC3339)+", found a problem") {
		t.Fatalf("a stale status file: %+v %v", row, ok)
	}
	// Entries of another shape, or for a scope not configured, are dropped.
	lc.WrittenAt = time.Now().UnixNano()
	good := lc.Findings[0]
	lc.Findings = []liveFinding{
		{Scope: "a", Role: roleSignet, Findings: []sqlstore.Finding{{File: "<script>", Change: sqlstore.ChangeDeleted}}},
		{Scope: "a", Role: roleSignet, Findings: []sqlstore.Finding{{File: sqlstore.FileWAL, Change: "planted"}}},
		{Scope: "a", Role: roleServer, Findings: good.Findings},
		{Scope: "elsewhere", Role: roleSignet, Findings: good.Findings},
		{Scope: "a", Role: roleSignet},
	}
	if err := writeState(c.liveCheckFile(), lc); err != nil {
		t.Fatal(err)
	}
	if got, ok := freshRecord(c); !ok || len(got.Findings) != 0 {
		t.Fatalf("entries of another shape were kept: %+v %v", got.Findings, ok)
	}
	// A server that is made but never started (a second serve, failing
	// beside a running one) leaves the running server's report; a started
	// one removes a previous server's (#451 code review L2).
	lc.Findings = []liveFinding{good}
	if err := writeState(c.liveCheckFile(), lc); err != nil {
		t.Fatal(err)
	}
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got, ok := freshRecord(c); !ok || got.WrittenAt != lc.WrittenAt || len(got.Findings) != 1 {
		t.Fatalf("a server that never started removed the running one's report: %+v %v", got, ok)
	}
	s, err = newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	startUntilCleanup(t, context.Background(), s)
	if got, ok := freshRecord(c); ok && (got.WrittenAt == lc.WrittenAt || len(got.Findings) != 0) {
		t.Fatalf("a started server kept the previous server's report: %+v", got)
	}
}

// records counts a signet's records from a closed database.
func records(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM records").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Every clean stop keeps the saves in a deleted WAL: the detection
// connections close after the pools, through each path the server stops
// by, with a backup and without: a stop, a listener that fails after saves
// (Serve's error ends the server as a taken port's does), and a listener
// that fails at once.

// failingListener accepts nothing; Accept fails once fail is closed.
type failingListener struct {
	net.Listener
	fail chan struct{}
}

func (l failingListener) Accept() (net.Conn, error) {
	<-l.fail
	return nil, errors.New("synthetic listener failure")
}
func TestCleanStopsKeepTheSavesOfADeletedWAL(t *testing.T) {
	for _, backedUpServer := range []bool{true, false} {
		for _, path := range []string{"stop", "failed serve", "failed listener"} {
			t.Run(fmt.Sprintf("backup=%v/%s", backedUpServer, path), func(t *testing.T) {
				c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
				if backedUpServer {
					c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
					if err := os.Mkdir(c.Backup.Destinations[0].Path, 0700); err != nil {
						t.Fatal(err)
					}
				}
				db := c.Signets[0].Database
				before := records(t, db)
				s, err := newServer(c, &syncBuffer{}, fastTiming)
				if err != nil {
					t.Fatal(err)
				}
				h := httptest.NewServer(s.Handler())
				defer h.Close()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				fail := make(chan struct{})
				switch path {
				case "failed listener":
					listener.Close() // Serve fails at once, after Start
				case "failed serve":
					listener = failingListener{listener, fail}
				}
				done := make(chan error, 1)
				go func() { done <- s.serveOn(ctx, listener, nil) }()
				eventually(t, 10*time.Second, "armed", s.files.armed)
				session := connect(t, h, "/mcp", writeToken)
				// Every save is acknowledged: arming keeps every pool
				// connection open, so none reads a WAL made after the
				// deletion (a short-read refusal before it did).
				save := func(n int) {
					t.Helper()
					receipt(t, mustText(t, session, rememberArgs(fmt.Sprintf("clean-stop-save-%03d", n), fmt.Sprintf("Saved %d", n))))
				}
				if path != "failed listener" {
					for i := range 3 {
						save(i)
					}
					if err := os.Remove(db + "-wal"); err != nil {
						t.Fatal(err)
					}
					for i := 3; i < 8; i++ {
						save(i)
					}
					if path == "stop" {
						cancel()
					} else {
						close(fail)
					}
				}
				err = <-done
				if (err == nil) != (path == "stop") {
					t.Fatalf("serveOn returned %v", err)
				}
				if path != "failed listener" {
					if got := records(t, db) - before; got != 8 {
						t.Fatalf("%d of 8 saves after a clean stop", got)
					}
				} else if got := records(t, db); got != before {
					t.Fatalf("%d records after a failed start, %d before", got, before)
				}
			})
		}
	}
}

// A stop cancels the context the server's own work runs with. A statement
// it interrupts leaves its pool connection broken, and database/sql drops
// it; after a WAL deletion, a new connection would open a new WAL by path.
// Each database's writer is interrupted that way, then written again, then
// the server stops cleanly: every save made before the interruption is kept
// (#451 code review round 2).
func TestACancelledWriterThenACleanStopKeepsTheSaves(t *testing.T) {
	for _, role := range []string{roleSignet, roleServer, roleUpkeep} {
		t.Run(role, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			s, err := newServer(c, &syncBuffer{}, fastTiming)
			if err != nil {
				t.Fatal(err)
			}
			h := httptest.NewServer(s.Handler())
			defer h.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- s.serveOn(ctx, listener, nil) }()
			eventually(t, 10*time.Second, "armed", s.files.armed)
			var db *sqlstore.DB
			for _, l := range s.liveDBs() {
				if l.role == role {
					db = l.db
				}
			}
			session := connect(t, h, "/mcp", writeToken)
			// save is an acknowledged write to this database: a record for
			// the signet, a row in a table of the test's own otherwise.
			save := func(n int) error {
				if role == roleSignet {
					r, text := call(t, session, "memory_save", rememberArgs(fmt.Sprintf("cancelled-writer-save-%03d", n), fmt.Sprintf("Saved %d", n)))
					if r.IsError {
						return errors.New(text)
					}
					return nil
				}
				_, err := db.Writer.Exec("INSERT INTO cancel_probe VALUES (?)", n)
				return err
			}
			count := func() int {
				if role == roleSignet {
					return records(t, db.Path)
				}
				return probeRows(t, db.Path)
			}
			if role != roleSignet {
				if _, err := db.Writer.Exec("CREATE TABLE cancel_probe (n)"); err != nil {
					t.Fatal(err)
				}
			}
			before := 0
			if role == roleSignet {
				before = records(t, db.Path)
			}
			for i := range 3 {
				if err := save(i); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Remove(db.Path + "-wal"); err != nil {
				t.Fatal(err)
			}
			for i := 3; i < 8; i++ {
				if err := save(i); err != nil {
					t.Fatal(err)
				}
			}
			interrupt(t, db)
			// The writer's connection is gone; the next write needs a new one.
			if err := save(8); err == nil {
				t.Error("a write after the interruption succeeded through a connection opened after the WAL deletion")
			}
			// Nothing opened the database by path since: a new connection
			// would have made a new WAL there, and could close last.
			if _, err := os.Lstat(db.Path + "-wal"); !os.IsNotExist(err) {
				t.Errorf("a connection opened after the WAL deletion made a WAL at the path: %v", err)
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("serveOn returned %v", err)
			}
			if got := count() - before; got != 8 {
				t.Fatalf("%d of 8 saves after a clean stop", got)
			}
		})
	}
}

// probeRows counts the test's own rows in a server database.
func probeRows(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM cancel_probe").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// No false alarm across a server's life, with a backup and without: start,
// saves, the snapshot and drill tasks, server status, a restart, and a
// server on a restored signet. Each run of the check also leaves the WAL
// free to checkpoint completely (#446).
func TestDatabaseFilesNoFalseAlarm(t *testing.T) {
	for _, withBackup := range []bool{true, false} {
		t.Run(fmt.Sprintf("backup=%v", withBackup), func(t *testing.T) {
			var c Config
			var s *Server
			var h *httptest.Server
			if withBackup {
				c, s, h, _ = backedUp(t)
			} else {
				c = testConfig(t, testfixture.NewServerSignet(t, "alpha"))
				s, h, _ = startServer(t, c)
			}
			ok := func(s *Server, after string) {
				t.Helper()
				for _, scope := range []string{"a", serverdb.HealthScopeServer} {
					if r := runFiles(t, s, scope); r.State != serverdb.HealthOK {
						t.Fatalf("%s after %s: %+v", scope, after, r)
					}
				}
				// Nothing holds the WAL back: a complete checkpoint runs. A
				// backed-up database is checkpointed only by its shipper.
				for _, l := range s.liveDBs() {
					if ship := s.shipperOf(l.scope); ship != nil && l.role != roleUpkeep {
						if complete, err := ship.Checkpoint(context.Background()); err != nil || !complete {
							t.Fatalf("%s after %s: the shipper's checkpoint: %v %v", l.role, after, complete, err)
						}
						continue
					}
					var busy, log, done int
					if err := l.db.Writer.QueryRow("PRAGMA wal_checkpoint(FULL)").Scan(&busy, &log, &done); err != nil {
						t.Fatal(err)
					}
					if busy != 0 || log != done {
						t.Fatalf("%s after %s: checkpoint busy %d, %d of %d frames", l.role, after, busy, done, log)
					}
				}
			}
			ok(s, "start")
			session := connect(t, h, "/mcp", writeToken)
			for i := range 5 {
				receipt(t, mustText(t, session, rememberArgs(fmt.Sprintf("no-alarm-save-%03d", i), fmt.Sprintf("Saved %d", i))))
			}
			ok(s, "saves")
			if withBackup {
				for _, task := range s.tasks() {
					if task.Name == taskSnapshot || task.Name == taskDrill {
						if r := task.Run(context.Background()); r.State != serverdb.HealthOK {
							t.Fatalf("%s for %s: %+v", task.Name, task.Scope, r)
						}
						ok(s, task.Name)
					}
				}
			}
			if _, err := Status(context.Background(), c, nil); err != nil {
				t.Fatal(err)
			}
			ok(s, "server status")
			if withBackup {
				// A server on a restored signet.
				store, err := c.Backup.Destinations[0].Open()
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				restored := filepath.Join(t.TempDir(), "restored.db")
				if _, err := backup.Restore(context.Background(), store, "a", s.keys, backup.Target{}, restored); err != nil {
					t.Fatal(err)
				}
				c2 := testConfig(t, testfixture.ServerSignet{Database: restored, SignetID: c.Signets[0].SignetID})
				s2, _, _ := startServer(t, c2)
				ok(s2, "a start on a restored signet")
			}
		})
	}
}

// A restart: the server starts again on the same folders and its check is
// clean.
func TestDatabaseFilesCleanAfterARestart(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
	if err := os.Mkdir(c.Backup.Destinations[0].Path, 0700); err != nil {
		t.Fatal(err)
	}
	// The server unsets the key variables once it has read them.
	keys := map[string]string{}
	for _, v := range []string{c.Backup.IdentityEnv, c.Backup.SigningKeyEnv} {
		keys[v] = os.Getenv(v)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s, _, _ := startServerUntil(t, ctx, c)
	if err := os.Remove(c.Signets[0].Database + "-wal"); err != nil {
		t.Fatal(err)
	}
	if r := runFiles(t, s, "a"); r.State != serverdb.HealthFail {
		t.Fatalf("%+v", r)
	}
	cancel()
	s.wait()
	s.Close()
	if _, err := os.Lstat(c.liveCheckFile()); !os.IsNotExist(err) {
		t.Fatalf("the status file outlived the stop: %v", err)
	}
	for v, value := range keys {
		t.Setenv(v, value)
	}
	s2, h2, _ := startServer(t, c)
	for _, scope := range []string{"a", serverdb.HealthScopeServer} {
		if r := runFiles(t, s2, scope); r.State != serverdb.HealthOK {
			t.Fatalf("%s after a restart: %+v", scope, r)
		}
	}
	// The old server's last rows (its backup check failed at the change)
	// clear once the start-time runs of the backup and database checks end.
	eventually(t, 10*time.Second, "/healthz clear after a restart", func() bool { return healthz(t, h2) != serverdb.HealthFail })
}

// A start that fails inside New, after server.db, upkeep.db and a signet
// opened, closes them through the same Close; nothing was armed, and the
// signet keeps every record.
func TestAFailedNewKeepsTheRecords(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"), testfixture.NewServerSignet(t, "beta"))
	db := c.Signets[0].Database
	before := records(t, db)
	c.Signets[1].SignetID = "not-this-signet"
	if _, err := newServer(c, &syncBuffer{}, fastTiming); err == nil {
		t.Fatal("New started with a wrong signet_id")
	}
	if got := records(t, db); got != before {
		t.Fatalf("%d records after a failed New, %d before", got, before)
	}
	if _, err := os.Lstat(c.liveCheckFile()); !os.IsNotExist(err) {
		t.Fatalf("a failed New left a status file: %v", err)
	}
}

// A restart clears the alarm at once: the check runs at every start, so the
// old failing row doesn't outlast the stop by up to a minute (#451's end to
// end run found it did).
func TestARestartClearsTheAlarmAtStart(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
	if err := os.Mkdir(c.Backup.Destinations[0].Path, 0700); err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{}
	for _, v := range []string{c.Backup.IdentityEnv, c.Backup.SigningKeyEnv} {
		keys[v] = os.Getenv(v)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s, _, _ := startServerUntil(t, ctx, c)
	if err := os.Remove(c.Signets[0].Database + "-wal"); err != nil {
		t.Fatal(err)
	}
	if r := runFiles(t, s, "a"); r.State != serverdb.HealthFail {
		t.Fatalf("%+v", r)
	}
	b := s.backupHealth(context.Background(), "a")
	if err := s.upkeep.SetHealth(context.Background(), "a", taskBackup, b.State, b.Message, s.now().UnixNano()); err != nil || b.State != serverdb.HealthFail {
		t.Fatalf("backup health: %+v %v", b, err)
	}
	cancel()
	s.wait()
	s.Close()
	for v, value := range keys {
		t.Setenv(v, value)
	}
	s2, err := newServer(c, &syncBuffer{}, timing{debounce: time.Hour, upkeep: time.Hour, embedIdle: time.Hour, observe: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	// Mark the tasks as run a moment ago, as a server stopped mid-minute
	// leaves them; the start must still run them.
	if _, err := s2.upkeep.DB.Writer.Exec(`UPDATE jobs_schedule SET next_run_at = ? WHERE task IN (?, ?)`, time.Now().Add(time.Hour).UnixNano(), taskDatabaseFiles, taskBackup); err != nil {
		t.Fatal(err)
	}
	startUntilCleanup(t, context.Background(), s2)
	h := httptest.NewServer(s2.Handler())
	defer h.Close()
	eventually(t, 10*time.Second, "the alarm cleared at start", func() bool { return healthz(t, h) != serverdb.HealthFail })
}

// A full cap drops a database files line last: after the other failing
// lines, even one that comes after them (#451).
func TestFitNoticesKeepsDatabaseFilesLast(t *testing.T) {
	failing := notice{text: strings.Repeat("f", 100), health: true, rank: rankFailing}
	files := notice{text: strings.Repeat("d", 100), health: true, rank: rankFilesFailing}
	all := []notice{failing, files, {text: "c"}}
	kept := fitNotices(all, noticeBytes(all)-1)
	var first []string
	for _, n := range kept {
		first = append(first, n.text[:1])
	}
	if got := strings.Join(first, ""); got != "dMc" {
		t.Fatalf("kept %q, want the database files line, the pointer and the other line", got)
	}
}

// A session start beside a full cap of failing checks keeps both database
// files lines, at their real length, within the cap.
func TestStartNoticesKeepDatabaseFilesLines(t *testing.T) {
	s, g := firstPromptServer(t, "files-notices")
	ctx := context.Background()
	long := strings.Repeat("x", 200)
	// Named to come before "database files", so a cap that cut from the
	// last failing line would cut the database files lines first.
	for i := range 40 {
		s.upkeep.SetHealth(ctx, serverdb.HealthScopeServer, fmt.Sprintf("a synthetic check %02d", i), serverdb.HealthFail, long, s.now().UnixNano())
	}
	signetMsg := filesMessage([]liveFinding{{Scope: g.config.Slug, Role: roleSignet, Findings: []sqlstore.Finding{{File: sqlstore.FileWAL, Change: sqlstore.ChangeDeleted}, {File: sqlstore.FileSHM, Change: sqlstore.ChangeReplaced}}}})
	serverMsg := filesMessage([]liveFinding{
		{Scope: serverdb.HealthScopeServer, Role: roleServer, Findings: []sqlstore.Finding{{File: sqlstore.FileWAL, Change: sqlstore.ChangeMoved}}},
		{Scope: serverdb.HealthScopeServer, Role: roleUpkeep, Findings: []sqlstore.Finding{{File: sqlstore.FileDatabase, Change: sqlstore.ChangeUnchecked}}}})
	s.upkeep.SetHealth(ctx, g.config.Slug, taskDatabaseFiles, serverdb.HealthFail, signetMsg, s.now().UnixNano())
	s.upkeep.SetHealth(ctx, serverdb.HealthScopeServer, taskDatabaseFiles, serverdb.HealthFail, serverMsg, s.now().UnixNano())
	text := contextText(t, g, writer, map[string]any{"event": "session-start", "shape": "text"})
	if len(text) > contextStartMaxBytes || strings.Count(text, "Mandalore: database files failing since") != 2 ||
		!strings.Contains(text, "this signet's database") || !strings.Contains(text, "upkeep.db") || !strings.Contains(text, "didn't fit") {
		t.Fatalf("%d bytes:\n%s", len(text), text)
	}
}

// A database file deleted under a backed-up server: the backup keeps
// shipping the server's saves, its check stays ok so the owner can see it
// current, the alarm says a clean stop won't keep them, the tasks that open
// the database by path skip it, and a restore holds every acknowledged
// save. Replaced instead, the backup stops at the change and holds the
// saves up to it. A WAL deleted stops the backup, and its check fails
// before the database files check has run (#451 code review H1 and L1).
func TestADatabaseFileGoneKeepsTheBackup(t *testing.T) {
	for _, change := range []string{"deleted", "replaced", "wal deleted"} {
		t.Run(change, func(t *testing.T) {
			c, s, h, _ := backedUp(t)
			db := c.Signets[0].Database
			before := records(t, db)
			session := connect(t, h, "/mcp", writeToken)
			saved := 0
			save := func() {
				t.Helper()
				receipt(t, mustText(t, session, rememberArgs(fmt.Sprintf("gone-file-save-%06d", saved), fmt.Sprintf("Saved %d", saved))))
				saved++
			}
			for range 3 {
				save()
			}
			ship := s.shipperOf("a")
			if _, err := ship.Poll(context.Background()); err != nil {
				t.Fatal(err)
			}
			atChange := saved
			switch change {
			case "deleted":
				if err := os.Remove(db); err != nil {
					t.Fatal(err)
				}
			case "replaced":
				if err := os.WriteFile(db+".old", nil, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(db+".old", db); err != nil {
					t.Fatal(err)
				}
			case "wal deleted":
				if err := os.Remove(db + "-wal"); err != nil {
					t.Fatal(err)
				}
				if b := s.backupHealth(context.Background(), "a"); b.State != serverdb.HealthFail || b.Message != backupStoppedMessage(sqlstore.FileWAL) || !strings.Contains(b.Message, "write-ahead log changed") {
					t.Fatalf("the backup check before the database files check ran: %+v", b)
				}
				return
			}
			for range 4 {
				save()
			}
			r := runFiles(t, s, "a")
			if r.State != serverdb.HealthFail || !strings.Contains(r.Message, "its database was "+change) {
				t.Fatalf("database files: %+v", r)
			}
			checkGoneAdvice(t, r.Message, change == "replaced")
			for _, task := range s.tasks() {
				if task.Scope == "a" && (task.Name == taskDatabaseCheck || task.Name == taskDrill) {
					if got := task.Run(context.Background()); got.State != serverdb.HealthWarn || !strings.HasPrefix(got.Message, "skipped") {
						t.Errorf("%s with changed files: %+v", task.Name, got)
					}
				}
			}
			want := atChange
			if change == "deleted" {
				// A checkpoint, and saves into the WAL restarted after it.
				if complete, err := ship.Checkpoint(context.Background()); err != nil || !complete {
					t.Fatalf("checkpoint: %v %v", complete, err)
				}
				for range 3 {
					save()
				}
				eventually(t, 10*time.Second, "the backup current", func() bool {
					if _, err := ship.Poll(context.Background()); err != nil {
						t.Fatal(err)
					}
					if err := ship.Upload(context.Background()); err != nil {
						t.Fatal(err)
					}
					b := s.backupHealth(context.Background(), "a")
					return b.State == serverdb.HealthOK && b.Message == "every destination is current"
				})
				want = saved
			} else {
				if b := s.backupHealth(context.Background(), "a"); b.State != serverdb.HealthFail || !strings.Contains(b.Message, "has stopped: another file is, or was, at the database file's path") {
					t.Fatalf("the backup check after a replacement: %+v", b)
				}
				ship.Upload(context.Background())
			}
			store, err := c.Backup.Destinations[0].Open()
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			restored := filepath.Join(t.TempDir(), "restored.db")
			if _, err := backup.Restore(context.Background(), store, "a", s.keys, backup.Target{}, restored); err != nil {
				t.Fatal(err)
			}
			if got := records(t, restored) - before; got != want {
				t.Fatalf("the restore holds %d saves, want %d of %d", got, want, saved)
			}
		})
	}
}

// A database file moved away: moved back while the server runs, a clean
// stop keeps every save, a deleted WAL's too.
func TestAMovedDatabaseFileKeepsItsSaves(t *testing.T) {
	for _, walToo := range []bool{false, true} {
		t.Run(fmt.Sprintf("wal deleted too=%v", walToo), func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			db := c.Signets[0].Database
			before := records(t, db)
			ctx, cancel := context.WithCancel(context.Background())
			s, h, _ := startServerUntil(t, ctx, c)
			session := connect(t, h, "/mcp", writeToken)
			for i := range 6 {
				if i == 2 {
					if err := os.Rename(db, db+".moved"); err != nil {
						t.Fatal(err)
					}
					if walToo {
						if err := os.Remove(db + "-wal"); err != nil {
							t.Fatal(err)
						}
					}
				}
				receipt(t, mustText(t, session, rememberArgs(fmt.Sprintf("moved-file-save-%06d", i), fmt.Sprintf("Saved %d", i))))
			}
			r := runFiles(t, s, "a")
			if r.State != serverdb.HealthFail || !strings.Contains(r.Message, "its database was moved away") {
				t.Fatalf("database files: %+v", r)
			}
			for _, part := range []string{"Move the database file back to its path now, while the server still runs", "stop the server cleanly", "allow 60 seconds", `"A deleted, replaced or moved database file" in docs/server.md`} {
				if !strings.Contains(r.Message, part) {
					t.Errorf("the message lacks %q:\n%s", part, r.Message)
				}
			}
			if err := os.Rename(db+".moved", db); err != nil {
				t.Fatal(err)
			}
			cancel()
			s.wait()
			s.Close()
			if got := records(t, db) - before; got != 6 {
				t.Fatalf("%d of 6 saves after the file moved back and a clean stop", got)
			}
		})
	}
}

// checkGoneAdvice checks a deleted or replaced database file's advice.
func checkGoneAdvice(t *testing.T, msg string, replacedFile bool) {
	t.Helper()
	parts := []string{"Recent saves", "at risk", "A clean stop won't keep them", "SIGKILL", "reboot the machine", "allowing 60 seconds", "mandalore backup restore", `"A deleted, replaced or moved database file" in docs/server.md`}
	if replacedFile {
		parts = append(parts, "the backup stopped at the change", "Don't open the database with any program", "move the file now at the path aside")
	} else {
		parts = append(parts, "Don't stop the server yet", "every destination current", "Without a backup")
	}
	for _, part := range parts {
		if !strings.Contains(msg, part) {
			t.Errorf("the message lacks %q:\n%s", part, msg)
		}
	}
	if strings.Contains(msg, "write-ahead log\" in docs") {
		t.Errorf("a database file's message points to the WAL section:\n%s", msg)
	}
}

// Each scope's findings get their own advice, the most serious first.
func TestFilesAdviceFollowsTheFile(t *testing.T) {
	f := func(role, file, change string) liveFinding {
		return liveFinding{Role: role, Findings: []sqlstore.Finding{{File: file, Change: change}}}
	}
	sig, up := roleSignet, roleUpkeep
	db, wal, shm := sqlstore.FileDatabase, sqlstore.FileWAL, sqlstore.FileSHM
	for _, c := range []struct {
		found []liveFinding
		want  string
	}{
		{[]liveFinding{f(sig, wal, sqlstore.ChangeDeleted)}, stopAdvice + walSection},
		{[]liveFinding{f(sig, shm, sqlstore.ChangeReplaced)}, stopAdvice + walSection},
		{[]liveFinding{f(sig, db, sqlstore.ChangeUnchecked)}, stopAdvice + walSection},
		{[]liveFinding{f(sig, db, sqlstore.ChangeDeleted)}, goneAdvice + dbSection},
		{[]liveFinding{f(sig, db, sqlstore.ChangeReplaced)}, replaced + dbSection},
		{[]liveFinding{f(sig, db, sqlstore.ChangeMoved)}, movedAdvice + dbSection},
		{[]liveFinding{f(sig, wal, sqlstore.ChangeDeleted), f(sig, db, sqlstore.ChangeMoved)}, movedAdvice + dbSection},
		{[]liveFinding{f(sig, wal, sqlstore.ChangeDeleted), f(sig, db, sqlstore.ChangeDeleted)}, goneStopped + dbSection},
		{[]liveFinding{f(sig, db, sqlstore.ChangeMoved), f(sig, db, sqlstore.ChangeReplaced)}, replaced + dbSection},
		{[]liveFinding{f(up, db, sqlstore.ChangeDeleted)}, stopAdvice + upkeepNote + dbSection},
		{[]liveFinding{f(up, wal, sqlstore.ChangeDeleted)}, stopAdvice + walSection},
		{[]liveFinding{f(roleServer, db, sqlstore.ChangeDeleted), f(up, db, sqlstore.ChangeMoved)}, goneAdvice + upkeepNote + dbSection},
		// upkeep.db's WAL doesn't stop server.db's backup, and a passing
		// "unchecked" doesn't stop a backup at all.
		{[]liveFinding{f(roleServer, db, sqlstore.ChangeDeleted), f(up, wal, sqlstore.ChangeDeleted)}, goneAdvice + dbSection},
		{[]liveFinding{{Role: sig, Findings: []sqlstore.Finding{{File: db, Change: sqlstore.ChangeDeleted}, {File: db, Change: sqlstore.ChangeUnchecked}}}}, goneAdvice + dbSection},
		{[]liveFinding{{Role: sig, Findings: []sqlstore.Finding{{File: db, Change: sqlstore.ChangeDeleted}, {File: shm, Change: sqlstore.ChangeDeleted}}}}, goneStopped + dbSection},
		{[]liveFinding{f(sig, db, changeMissing)}, missingAdvice + dbSection},
	} {
		if got := filesAdvice(c.found); got != c.want {
			t.Errorf("filesAdvice(%v) =\n%q, want\n%q", c.found, got, c.want)
		}
	}
}

// A file put at the path of a database already found deleted stops the
// backup, and the alarm then gives the replaced file's advice.
func TestAFileAtADeletedDatabasesPathStopsTheBackup(t *testing.T) {
	c, s, _, _ := backedUp(t)
	db := c.Signets[0].Database
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if r := runFiles(t, s, "a"); !strings.Contains(r.Message, "its database was deleted") || !strings.HasSuffix(r.Message, goneAdvice+dbSection) {
		t.Fatalf("after the deletion: %+v", r)
	}
	if err := os.WriteFile(db, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.shipperOf("a").Poll(context.Background()); err == nil {
		t.Fatal("the shipper polled with another file at the database's path")
	}
	r := runFiles(t, s, "a")
	if !strings.Contains(r.Message, "its database was replaced") {
		t.Fatalf("after a file was put at the path: %+v", r)
	}
	checkGoneAdvice(t, r.Message, true)
	if b := s.backupHealth(context.Background(), "a"); b.State != serverdb.HealthFail || b.Message != backupStoppedMessage(sqlstore.FileDatabase) {
		t.Fatalf("backup health: %+v", b)
	}
}
