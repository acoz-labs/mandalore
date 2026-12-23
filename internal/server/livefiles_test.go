package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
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
	st, err := Status(context.Background(), c)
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
	for _, part := range []string{"Recent saves", "at risk", "Don't SIGKILL the server or reboot the machine", "Close every other program using the database",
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
			if !ok || row.State != serverdb.HealthFail || !strings.Contains(row.Message, "The server reported at") {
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

// server status, in the minute before the server's own check: a WAL missing
// beside a running server is reported, and status doesn't open the database.
func TestStatusSeesAMissingWALBeforeTheServer(t *testing.T) {
	c, s, _, _ := backedUp(t)
	runFiles(t, s, "a") // the status file, as each run writes it
	db := c.Signets[0].Database
	os.Remove(db + "-wal")
	row, ok := statusRow(t, c, "a")
	if !ok || row.State != serverdb.HealthFail || !strings.Contains(row.Message, "Recent saves to this signet's database are at risk: at ") {
		t.Fatalf("server status: %+v %v", row, ok)
	}
	checkAdvice(t, row.Message)
	noWAL(t, db, "server status")
}

// A status file left by a server that has since stopped is read as the
// server's report at its time, and a stale one is ignored.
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
	lc.WrittenAt = time.Now().Add(-liveCheckFresh - time.Minute).UnixNano()
	if err := writeState(c.liveCheckFile(), lc); err != nil {
		t.Fatal(err)
	}
	if row, ok := statusRow(t, c, "a"); ok {
		t.Fatalf("a stale status file was read: %+v", row)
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
	if got, ok := readLiveCheck(c, time.Now()); !ok || len(got.Findings) != 0 {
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
	if got, ok := readLiveCheck(c, time.Now()); !ok || got.WrittenAt != lc.WrittenAt || len(got.Findings) != 1 {
		t.Fatalf("a server that never started removed the running one's report: %+v %v", got, ok)
	}
	s, err = newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	startUntilCleanup(t, context.Background(), s)
	if got, ok := readLiveCheck(c, time.Now()); ok && (got.WrittenAt == lc.WrittenAt || len(got.Findings) != 0) {
		t.Fatalf("a started server kept the previous server's report: %+v", got)
	}
}

// ackedSave saves a record, trying again while the server refuses with
// nothing saved, and reports whether it was acknowledged. After a WAL is
// deleted, a reader connection the pool opens then reads the new, short
// WAL by the old one's index, and SQLite refuses that read (a short read,
// 522), so some saves fail safely: what a clean stop must keep is every
// acknowledged one, which the caller counts.
func ackedSave(t *testing.T, session *sdk.ClientSession, id, body string) bool {
	t.Helper()
	for range 3 {
		var v struct {
			OK    bool `json:"ok"`
			Error struct {
				Code                 string `json:"code"`
				WriteMayHaveOccurred bool   `json:"write_may_have_occurred"`
			} `json:"error"`
		}
		text := mustText(t, session, rememberArgs(id, body))
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			t.Fatalf("%v: %s", err, text)
		}
		if v.OK {
			return true
		}
		if v.Error.WriteMayHaveOccurred {
			t.Fatalf("a save may have written without an acknowledgement: %s", text)
		}
	}
	return false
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
// connections close before the pools, through each path the server stops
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
				acked := 0
				save := func(n int) {
					t.Helper()
					if ackedSave(t, session, fmt.Sprintf("clean-stop-save-%03d", n), fmt.Sprintf("Saved %d", n)) {
						acked++
					}
				}
				if path != "failed listener" {
					for i := range 3 {
						save(i)
					}
					if acked != 3 {
						t.Fatalf("%d of 3 saves acknowledged before the deletion", acked)
					}
					if err := os.Remove(db + "-wal"); err != nil {
						t.Fatal(err)
					}
					for i := 3; i < 8; i++ {
						save(i)
					}
					if acked < 6 {
						t.Fatalf("%d of 5 saves acknowledged after the deletion; the test needs most to land", acked-3)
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
					if got := records(t, db) - before; got != acked {
						t.Fatalf("%d saves after a clean stop, %d acknowledged", got, acked)
					}
				} else if got := records(t, db); got != before {
					t.Fatalf("%d records after a failed start, %d before", got, before)
				}
			})
		}
	}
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
			if _, err := Status(context.Background(), c); err != nil {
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
	if got := healthz(t, h2); got == serverdb.HealthFail {
		t.Fatal("/healthz still fails after a restart")
	}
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

// A database file deleted or replaced under a backed-up server: the backup
// keeps shipping the server's saves, its check stays ok so the owner can
// see it current, the alarm says a clean stop won't keep them, and a
// restore holds every acknowledged save. A WAL deleted instead stops the
// backup, and its check fails before the database files check has run
// (#451 code review H1 and L1).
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
				if b := s.backupHealth(context.Background(), "a"); b.State != serverdb.HealthFail || !strings.Contains(b.Message, "has stopped") {
					t.Fatalf("the backup check before the database files check ran: %+v", b)
				}
				return
			}
			for range 4 {
				save()
			}
			// A checkpoint, and saves into the WAL restarted after it.
			ship := s.shipperOf("a")
			if _, err := ship.Poll(context.Background()); err != nil {
				t.Fatal(err)
			}
			if complete, err := ship.Checkpoint(context.Background()); err != nil || !complete {
				t.Fatalf("checkpoint: %v %v", complete, err)
			}
			for range 3 {
				save()
			}
			r := runFiles(t, s, "a")
			if r.State != serverdb.HealthFail || !strings.Contains(r.Message, "its database was "+change) {
				t.Fatalf("database files: %+v", r)
			}
			checkGoneAdvice(t, r.Message)
			save()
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
			store, err := c.Backup.Destinations[0].Open()
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			restored := filepath.Join(t.TempDir(), "restored.db")
			if _, err := backup.Restore(context.Background(), store, "a", s.keys, backup.Target{}, restored); err != nil {
				t.Fatal(err)
			}
			if got := records(t, restored) - before; got != saved {
				t.Fatalf("the restore holds %d of %d saves", got, saved)
			}
		})
	}
}

// A database file moved away: a clean stop leaves every save in the moved
// file, which the advice says to move back before a restart.
func TestAMovedDatabaseFileKeepsItsSaves(t *testing.T) {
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
		}
		receipt(t, mustText(t, session, rememberArgs(fmt.Sprintf("moved-file-save-%06d", i), fmt.Sprintf("Saved %d", i))))
	}
	r := runFiles(t, s, "a")
	if r.State != serverdb.HealthFail || !strings.Contains(r.Message, "its database was moved away") {
		t.Fatalf("database files: %+v", r)
	}
	for _, part := range []string{"stop the server cleanly", "allow 60 seconds", "move the file back to that path", "leaving the -wal and -shm files", `"A deleted, replaced or moved database file" in docs/server.md`} {
		if !strings.Contains(r.Message, part) {
			t.Errorf("the message lacks %q:\n%s", part, r.Message)
		}
	}
	cancel()
	s.wait()
	s.Close()
	// SQLite doesn't checkpoint into a moved file at the last close, so the
	// saves since the last checkpoint stay in the WAL at the path, and the
	// file moved back takes them up at the next open.
	if _, err := os.Lstat(db); !os.IsNotExist(err) {
		t.Fatalf("a file at the vacated path after the stop: %v", err)
	}
	if err := os.Rename(db+".moved", db); err != nil {
		t.Fatal(err)
	}
	s2, _, _ := startServer(t, c)
	if r := runFiles(t, s2, "a"); r.State != serverdb.HealthOK {
		t.Fatalf("after the file moved back: %+v", r)
	}
	if got := records(t, db) - before; got != 6 {
		t.Fatalf("the moved file, moved back, holds %d of 6 saves", got)
	}
}

// checkGoneAdvice checks a deleted or replaced database file's advice: no
// clean stop until the backup is current, then a restore.
func checkGoneAdvice(t *testing.T, msg string) {
	t.Helper()
	for _, part := range []string{"Recent saves", "at risk", "A clean stop won't keep them", "Don't stop the server yet", "don't SIGKILL it or reboot the machine",
		"every destination current", "allowing 60 seconds", "mandalore backup restore", "Without a backup", `"A deleted, replaced or moved database file" in docs/server.md`} {
		if !strings.Contains(msg, part) {
			t.Errorf("the message lacks %q:\n%s", part, msg)
		}
	}
	if strings.Contains(msg, "write-ahead log\" in docs") {
		t.Errorf("a database file's message points to the WAL section:\n%s", msg)
	}
}

// Each set of findings gets its own file's advice, the most serious first.
func TestFilesAdviceFollowsTheFile(t *testing.T) {
	f := func(file, change string) sqlstore.Finding { return sqlstore.Finding{File: file, Change: change} }
	for _, c := range []struct {
		findings []sqlstore.Finding
		want     string
	}{
		{[]sqlstore.Finding{f(sqlstore.FileWAL, sqlstore.ChangeDeleted)}, stopAdvice + walSection},
		{[]sqlstore.Finding{f(sqlstore.FileSHM, sqlstore.ChangeReplaced)}, stopAdvice + walSection},
		{[]sqlstore.Finding{f(sqlstore.FileDatabase, sqlstore.ChangeUnchecked)}, stopAdvice + walSection},
		{[]sqlstore.Finding{f(sqlstore.FileDatabase, sqlstore.ChangeDeleted)}, goneAdvice + dbSection},
		{[]sqlstore.Finding{f(sqlstore.FileDatabase, sqlstore.ChangeReplaced)}, goneAdvice + dbSection},
		{[]sqlstore.Finding{f(sqlstore.FileDatabase, sqlstore.ChangeMoved)}, stopAdvice + moveBack + dbSection},
		{[]sqlstore.Finding{f(sqlstore.FileWAL, sqlstore.ChangeDeleted), f(sqlstore.FileDatabase, sqlstore.ChangeMoved)}, stopAdvice + moveBack + dbSection},
		{[]sqlstore.Finding{f(sqlstore.FileDatabase, sqlstore.ChangeMoved), f(sqlstore.FileDatabase, sqlstore.ChangeDeleted)}, goneAdvice + dbSection},
	} {
		if got := filesAdvice(c.findings); got != c.want {
			t.Errorf("filesAdvice(%v) = %q, want %q", c.findings, got, c.want)
		}
	}
}
