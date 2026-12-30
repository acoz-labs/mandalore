package server

import (
	"context"
	"database/sql"
	"errors"
	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/upkeep"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// backedUp starts a server on one signet with a backup to a directory and
// waits until both streams have shipped.
func backedUp(t *testing.T) (Config, *Server, *httptest.Server, string) {
	t.Helper()
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	c.StateDir = filepath.Join(embedtest.ShortDir(t), "state") // server status asks over a socket there
	c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
	dest := c.Backup.Destinations[0].Path
	if err := os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	s, h, _ := startServer(t, c)
	for _, stream := range []string{"a", "server"} {
		eventually(t, 5*time.Second, stream+" ships", func() bool { return streamState(t, c, stream) == "shipped" })
	}
	return c, s, h, dest
}

func streamState(t *testing.T, c Config, stream string) string {
	t.Helper()
	st, err := Status(context.Background(), c, nil)
	if err != nil {
		return ""
	}
	for _, x := range st {
		if x.Slug == stream && len(x.Backup) == 1 {
			return x.Backup[0].State
		}
	}
	return ""
}

func objects(t *testing.T, dest, stream string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(filepath.Join(dest, stream), func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// An idle server ships nothing: recording an upload must not be a change
// to the database being backed up (review round 0, finding 1). Twenty polls
// pass with no tool call.
func TestIdleServerShipsNothing(t *testing.T) {
	c, _, _, dest := backedUp(t)
	before := map[string]int{"a": objects(t, dest, "a"), "server": objects(t, dest, "server")}
	time.Sleep(20 * fastTiming.debounce)
	for stream, n := range before {
		if got := objects(t, dest, stream); got != n {
			t.Errorf("idle %s stream shipped %d new objects", stream, got-n)
		}
	}
	if _, err := os.Lstat(c.UpkeepDB()); err != nil {
		t.Fatalf("no upkeep state beside server.db: %v", err)
	}
}

// When new commits can't be sealed (here an unwritable spool), receipts and
// status say failing, never shipped or pending (finding 2); saves still work.
func TestSealFailureIsFailing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into the read-only spool this test uses to fail the seal")
	}
	c, s, h, _ := backedUp(t)
	gen := filepath.Join(c.Backup.SpoolDir, "a", s.signets["/mcp"].ship.Generation())
	if err := os.Chmod(gen, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(gen, 0700) })
	session := connect(t, h, "/mcp", writeToken)
	receipt(t, mustText(t, session, rememberArgs("seal-failure-request1", "Saved while sealing fails")))
	eventually(t, 5*time.Second, "status reports failing", func() bool { return streamState(t, c, "a") == "failing" })
	if got := receipt(t, mustText(t, session, rememberArgs("seal-failure-request2", "Saved again"))); got.Backup != "failing" || !got.Durable {
		t.Fatalf("receipt while sealing fails %+v", got)
	}
	if err := os.Chmod(gen, 0700); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "the stream recovers", func() bool { return streamState(t, c, "a") == "shipped" })
}

// The backup's secrets, a remote destination's credentials included, leave
// the process environment once loaded, so no child process (canon
// refresh's git and ssh) inherits them; the server keeps them to reopen a
// store.
func TestBackupSecretsLeaveTheEnvironment(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
	if err := os.Mkdir(c.Backup.Destinations[0].Path, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_REMOTE_ACCESS", "synthetic-access-key")
	t.Setenv("TEST_REMOTE_SECRET", "synthetic-secret-key")
	c.Backup.Destinations = append(c.Backup.Destinations, backup.Destination{Name: "remote", Kind: "s3", Endpoint: "http://127.0.0.1:9",
		Bucket: "synthetic-backups", Region: "us-east-1", AccessKeyEnv: "TEST_REMOTE_ACCESS", SecretKeyEnv: "TEST_REMOTE_SECRET"})
	s, _, _ := startServer(t, c)
	for _, name := range c.Backup.SecretVariables() {
		if _, ok := os.LookupEnv(name); ok {
			t.Errorf("%s is still in the environment", name)
		}
	}
	if s.keys.Lookup("TEST_REMOTE_SECRET") != "synthetic-secret-key" {
		t.Fatal("the server didn't keep the destination's credentials")
	}
}

// A save keeps an installation's stored role, which the 2.x model doesn't
// carry (finding 4).
func TestOAuthSaveKeepsInstallationRoles(t *testing.T) {
	c := oauthConfig(t, testfixture.NewServerSignet(t, "alpha"))
	db, err := openServerDB(c)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.DB.Writer.Exec(`INSERT INTO oauth_clients (client_id, name, kind, redirect_uris, metadata_document, registered_at) VALUES ('client-synthetic', 'Synthetic', 'claude.ai', '[]', 0, 1);
		INSERT INTO installations (installation_id, client_id, first_seen, last_used, role) VALUES ('inst-synthetic', 'client-synthetic', 1, 1, 'droid')`); err != nil {
		t.Fatal(err)
	}
	store, err := openOAuthStore(db, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.update(func(st *oauthState) error { st.Installations["inst-synthetic"].Label = "Synthetic desk"; return nil }); err != nil {
		t.Fatal(err)
	}
	var role string
	if err := db.DB.Reader.QueryRow("SELECT role FROM installations WHERE installation_id = 'inst-synthetic'").Scan(&role); err != nil || role != "droid" {
		t.Fatalf("role after a save: %q %v", role, err)
	}
}

// A request's server.db write waits the server's write wait for an admin
// command's lock, then fails as the store's failure with nothing changed.
func TestServerDBWriteWaitsBriefly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	e := startOAuth(t, testfixture.NewServerSignet(t, "alpha"))
	e.enrollOwner(t)
	redirect := "https://claude.ai/api/mcp/auth_callback"
	client := e.registerClient(t, "Synthetic", redirect)
	tok := e.tokens(t, client, redirect, "/mcp", "", ScopeReadWrite)
	admin, err := sql.Open("sqlite", "file:"+e.config.ServerDB()+"?_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	tx, err := admin.Begin()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	resp, out := e.postForm(t, e.agent, "/revoke", url.Values{"client_id": {client}, "token": {tok["refresh_token"].(string)}})
	waited := time.Since(start)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || out["error"] != "temporarily_unavailable" {
		t.Fatalf("revoke behind an admin lock: %d %v", resp.StatusCode, out)
	}
	if waited < serverWriteWait || waited > 4*time.Second {
		t.Fatalf("waited %s, want about %s", waited, serverWriteWait)
	}
	if liveTokens(t, e.config, client) != 2 {
		t.Fatal("a failed revocation revoked tokens")
	}
}

// A sign-in that finishes after a replacement removed its passkey gets no
// session: the passkey is checked in the session's own transaction.
func TestReplacedPasskeyGetsNoSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	e := startOAuth(t, testfixture.NewServerSignet(t, "alpha"))
	e.enrollOwner(t)
	before := count(t, e.config.ServerDB(), "owner_sessions")
	w := httptest.NewRecorder()
	if err := e.server.oauth.startSession(w, []byte("synthetic-replaced-credential")); !errors.Is(err, errPasskeyGone) {
		t.Fatalf("session for a replaced passkey: %v", err)
	}
	if count(t, e.config.ServerDB(), "owner_sessions") != before || len(w.Result().Cookies()) != 0 {
		t.Fatal("a replaced passkey got a session")
	}
}

func healthOf(t *testing.T, c Config) map[string]serverdb.HealthRow {
	t.Helper()
	st, err := Status(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]serverdb.HealthRow{}
	for _, x := range st {
		for _, h := range x.Health {
			out[h.Scope+"/"+h.Check] = h
		}
	}
	return out
}

// At its first start the server runs every upkeep task once (the drill
// once something has shipped) and records its health: sweeps, database
// checks, disk space, the backup check and a restore drill per stream, all
// ok; /healthz says ok.
func TestUpkeepRunsAtStartAndRecordsHealth(t *testing.T) {
	c, s, h, _ := backedUp(t)
	// The first drill waits an hour after the first start; run it now.
	if _, err := s.upkeep.DB.Writer.Exec("UPDATE jobs_schedule SET next_run_at = 0 WHERE task = ?", taskDrill); err != nil {
		t.Fatal(err)
	}
	want := []string{"a/request keys", "a/blob sweep", "a/database check", "a/backup", "a/backup drill local",
		"server/database check", "server/observations", "server/disk space", "server/backup", "server/backup drill local", "server/backup offline key"}
	eventually(t, 10*time.Second, "every check recorded", func() bool {
		got := healthOf(t, c)
		for _, k := range want {
			if _, ok := got[k]; !ok {
				return false
			}
		}
		return true
	})
	for k, row := range healthOf(t, c) {
		if row.State != serverdb.HealthOK {
			t.Errorf("%s: %s %q", k, row.State, row.Message)
		}
	}
	resp, err := http.Get(h.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "ok\n" {
		t.Fatalf("/healthz %q", body)
	}
}

// A daily snapshot that comes due starts a new generation; the start
// snapshot counted as the first day's, so the next is a day away.
func TestDailySnapshotStartsAGeneration(t *testing.T) {
	c, s, _, _ := backedUp(t)
	g := s.signets["/mcp"]
	first := g.ship.Generation()
	var next int64
	if err := s.upkeep.DB.Reader.QueryRow("SELECT next_run_at FROM jobs_schedule WHERE task = ? AND signet_slug = 'a'", taskSnapshot).Scan(&next); err != nil ||
		time.Until(time.Unix(0, next)) < 23*time.Hour {
		t.Fatalf("the start snapshot didn't count as the day's: next run %v %v", time.Unix(0, next), err)
	}
	if _, err := s.upkeep.DB.Writer.Exec("UPDATE jobs_schedule SET next_run_at = 0 WHERE task = ? AND signet_slug = 'a'", taskSnapshot); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "a new generation", func() bool { return g.ship.Generation() != first })
	eventually(t, 5*time.Second, "its health", func() bool { return healthOf(t, c)["a/"+taskSnapshot].State == serverdb.HealthOK })
}

// Unshipped backups warn after the warn threshold and fail after the fail
// threshold, and a missing snapshot fails; shipping again is ok.
func TestBackupHealthThresholds(t *testing.T) {
	c, s, h, _ := backedUp(t)
	var mu sync.Mutex
	now := time.Now()
	s.clock = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	ctx := context.Background()
	if r := s.backupHealth(ctx, "a"); r.State != serverdb.HealthOK {
		t.Fatalf("shipped: %+v", r)
	}
	dest := c.Backup.Destinations[0].Path
	if err := os.Rename(dest, dest+".away"); err != nil {
		t.Fatal(err)
	}
	receipt(t, mustText(t, connect(t, h, "/mcp", writeToken), rememberArgs("threshold-request-001", "Unshipped")))
	eventually(t, 5*time.Second, "failing", func() bool { return streamState(t, c, "a") == "failing" })
	if r := s.backupHealth(ctx, "a"); r.State != serverdb.HealthOK {
		t.Fatalf("just failing: %+v", r)
	}
	advance(11 * time.Minute)
	if r := s.backupHealth(ctx, "a"); r.State != serverdb.HealthWarn || !strings.Contains(r.Message, "local failing for 11m") {
		t.Fatalf("after 11 minutes: %+v", r)
	}
	advance(50 * time.Minute)
	if r := s.backupHealth(ctx, "a"); r.State != serverdb.HealthFail {
		t.Fatalf("after an hour: %+v", r)
	}
	advance(36 * time.Hour)
	if r := s.backupHealth(ctx, "a"); r.State != serverdb.HealthFail {
		t.Fatalf("after 36 hours: %+v", r)
	}
	if err := os.Rename(dest+".away", dest); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "shipped again", func() bool { return streamState(t, c, "a") == "shipped" })
	mu.Lock()
	now = time.Now()
	mu.Unlock()
	if r := s.backupHealth(ctx, "a"); r.State != serverdb.HealthOK {
		t.Fatalf("shipped again: %+v", r)
	}
}

// Free space below the thresholds warns, then fails, naming the place by
// role, never by path.
func TestDiskHealth(t *testing.T) {
	c, s, _, _ := backedUp(t)
	saved := statfs
	t.Cleanup(func() { statfs = saved })
	for _, tc := range []struct {
		free, total uint64
		want        string
	}{{50 << 30, 100 << 30, serverdb.HealthOK}, {8 << 30, 100 << 30, serverdb.HealthWarn}, {4 << 30, 20 << 30, serverdb.HealthWarn}, {1 << 30, 100 << 30, serverdb.HealthFail}} {
		statfs = func(dir string) (uint64, uint64, error) {
			if dir == c.Backup.SpoolDir {
				return tc.free, tc.total, nil
			}
			return 50 << 30, 100 << 30, nil
		}
		r := s.diskHealth()
		if r.State != tc.want || strings.Contains(r.Message, c.StateDir) || strings.Contains(r.Message, c.Backup.SpoolDir) {
			t.Errorf("%d of %d free: %+v", tc.free, tc.total, r)
		}
		if tc.want != serverdb.HealthOK && !strings.HasPrefix(r.Message, "backup spool has ") {
			t.Errorf("message %q doesn't name the place", r.Message)
		}
	}
}

// With every destination current, no snapshot shipped for the threshold
// still fails.
func TestSnapshotThresholdFailsWhileShipped(t *testing.T) {
	_, s, _, _ := backedUp(t)
	var mu sync.Mutex
	now := time.Now()
	s.clock = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	if r := s.backupHealth(context.Background(), "a"); r.State != serverdb.HealthOK {
		t.Fatalf("fresh: %+v", r)
	}
	mu.Lock()
	now = now.Add(37 * time.Hour)
	mu.Unlock()
	if r := s.backupHealth(context.Background(), "a"); r.State != serverdb.HealthFail || !strings.Contains(r.Message, "no snapshot shipped to local") {
		t.Fatalf("37 hours on: %+v", r)
	}
}

// A destination nothing has reached by the warn threshold warns; one since
// removed from the configuration is ignored, whatever its last state.
func TestDestinationsNotReachedOrRemoved(t *testing.T) {
	c, s, _, _ := backedUp(t)
	if _, err := s.upkeep.DB.Writer.Exec(`INSERT INTO backup_state (stream, destination, state, last_snapshot_at) VALUES ('a', 'removed', 'failing', 1)`); err != nil {
		t.Fatal(err)
	}
	if r := s.backupHealth(context.Background(), "a"); r.State != serverdb.HealthOK {
		t.Fatalf("a removed destination counted: %+v", r)
	}
	c.Backup.Destinations = append(c.Backup.Destinations, backup.Destination{Name: "added", Kind: "directory", Path: "/unused"})
	s.config.Backup = c.Backup
	s.clock = func() time.Time { return s.started.Add(11 * time.Minute) }
	if r := s.backupHealth(context.Background(), "a"); r.State != serverdb.HealthWarn || r.Message != "nothing shipped to added yet" {
		t.Fatalf("a destination nothing reached: %+v", r)
	}
}

// At start, health and schedule rows no current task or check produces are
// dropped, so a removed signet, destination or auth mode can't leave a
// warning nothing clears.
func TestStaleUpkeepRowsAreDropped(t *testing.T) {
	_, s, _, _ := backedUp(t)
	ctx := context.Background()
	for _, row := range [][2]string{{"gone", "backup"}, {"a", "backup drill old"}, {"server", "oauth sweep"}} {
		if err := s.upkeep.SetHealth(ctx, row[0], row[1], serverdb.HealthFail, "stale", 1); err != nil {
			t.Fatal(err)
		}
		if _, err := s.upkeep.DB.Writer.Exec("INSERT INTO jobs_schedule (task, signet_slug, next_run_at) VALUES (?, ?, 0)", row[1], row[0]); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.dropStale(ctx, s.tasks()); err != nil {
		t.Fatal(err)
	}
	rows, err := s.upkeep.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range rows {
		if h.Message == "stale" {
			t.Errorf("stale health row kept: %+v", h)
		}
	}
	if len(rows) == 0 {
		t.Fatal("current health rows were dropped too")
	}
	var n int
	if err := s.upkeep.DB.Reader.QueryRow("SELECT count(*) FROM jobs_schedule WHERE signet_slug = 'gone' OR task IN ('backup drill old', 'oauth sweep')").Scan(&n); err != nil || n != 0 {
		t.Fatalf("stale schedule rows: %d %v", n, err)
	}
}

// The first drill waits an hour after the first start, so something has
// shipped; a later start keeps the schedule it finds.
func TestFirstDrillWaitsAnHour(t *testing.T) {
	_, s, _, _ := backedUp(t)
	var next int64
	if err := s.upkeep.DB.Reader.QueryRow("SELECT next_run_at FROM jobs_schedule WHERE task = ? AND signet_slug = 'a'", taskDrill).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if wait := time.Unix(0, next).Sub(s.started); wait < 59*time.Minute || wait > 61*time.Minute {
		t.Fatalf("first drill %s after the start", wait)
	}
}

// A database check fails on a signet whose derived state disagrees with
// its history, and on server.db with a foreign-key violation.
func TestDatabaseCheckFails(t *testing.T) {
	a := testfixture.NewServerSignet(t, "alpha")
	c := testConfig(t, a)
	s, h, _ := startServer(t, c)
	receipt(t, mustText(t, connect(t, h, "/mcp", writeToken), rememberArgs("check-request-000001", "A record to check")))
	eventually(t, 5*time.Second, "first checks", func() bool {
		got := healthOf(t, c)
		return got["a/database check"].State == serverdb.HealthOK && got["server/database check"].State == serverdb.HealthOK
	})
	raw, err := sql.Open("sqlite", "file:"+a.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("UPDATE record_state SET visibility = 'withdrawn'"); err != nil {
		t.Fatalf("tamper with derived state: %v", err)
	}
	if _, err := s.state.DB.Writer.Exec("PRAGMA foreign_keys = OFF; INSERT INTO grants (installation_id, signet_slug, scope) VALUES ('inst-missing', 'a', 'read'); PRAGMA foreign_keys = ON"); err != nil {
		t.Fatalf("break a foreign key: %v", err)
	}
	runAgain(t, s, taskDatabaseCheck, "a")
	runAgain(t, s, taskDatabaseCheck, serverdb.HealthScopeServer)
	eventually(t, 10*time.Second, "both checks fail", func() bool {
		got := healthOf(t, c)
		return got["a/database check"].State == serverdb.HealthFail && got["server/database check"].State == serverdb.HealthFail
	})
	if msg := healthOf(t, c)["a/database check"].Message; !strings.Contains(msg, "derived-state mismatches") {
		t.Fatalf("message %q", msg)
	}
}

// /healthz answers 200 with the worst state. The server isn't started, so
// the only rows are the test's own: a started server's first upkeep runs
// can finish after a planted row and overwrite it with their own result
// (#341: the start-time database check turned a planted fail into ok).
func TestHealthzReportsTheWorstState(t *testing.T) {
	s, err := newServer(testConfig(t, testfixture.NewServerSignet(t, "alpha")), io.Discard, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	h := httptest.NewServer(s.Handler())
	t.Cleanup(h.Close)
	get := func() string {
		resp, err := http.Get(h.URL + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("/healthz %d", resp.StatusCode)
		}
		return string(body)
	}
	set := func(scope, check, state string) {
		t.Helper()
		if err := s.upkeep.SetHealth(context.Background(), scope, check, state, "synthetic", time.Now().UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	if got := get(); got != "ok\n" {
		t.Fatalf("with no checks: %q", got)
	}
	// Ok rows sort before and after the warning, so neither the first
	// nor the last row read is the worst one.
	set("a", "blob sweep", serverdb.HealthOK)
	set("server", "disk space", serverdb.HealthWarn)
	set("server", "embedder", serverdb.HealthOK)
	if got := get(); got != "warn\n" {
		t.Fatalf("with a warning: %q", got)
	}
	set("a", "database check", serverdb.HealthFail)
	if got := get(); got != "fail\n" {
		t.Fatalf("with a failure: %q", got)
	}
}

// A request being served counts as a tool call in flight, which heavy
// upkeep waits for: here a POST whose body hasn't arrived yet.
func TestRequestsInFlightAreCounted(t *testing.T) {
	_, s, h, _ := backedUp(t)
	body, send := io.Pipe()
	req, err := http.NewRequest(http.MethodPost, h.URL+"/mcp", body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := httpClient(t, writeToken).Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	// The body is closed however the test ends, so the server can stop.
	defer func() { send.Close(); <-done }()
	eventually(t, 5*time.Second, "the request counted", func() bool { return s.inflight.Load() == 1 })
	send.Close()
	<-done
	eventually(t, 5*time.Second, "the count drops", func() bool { return s.inflight.Load() == 0 })
}

// The OAuth sweep saves only when something expired, so an idle server's
// hourly sweep writes nothing to server.db.
func TestIdleOAuthSweepWritesNothing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	e := startOAuth(t, testfixture.NewServerSignet(t, "alpha"))
	e.enrollOwner(t)
	store := e.server.oauth.store
	_, _ = store.sweep()
	version, err := oauthVersion(e.server.state.DB.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if saved, err := store.sweep(); err != nil || saved {
		t.Fatalf("an idle sweep saved: %v %v", saved, err)
	}
	if after, _ := oauthVersion(e.server.state.DB.Reader); after != version {
		t.Fatal("an idle sweep wrote server.db")
	}
	e.clock.advance(enrollmentTTL + time.Second)
	if _, _, err := EnrollOwner(e.config, false); err != nil {
		t.Fatal(err)
	}
	e.clock.advance(enrollmentTTL + time.Second)
	if saved, err := store.sweep(); err != nil || !saved {
		t.Fatalf("an expired enrollment wasn't swept: %v %v", saved, err)
	}
}

// A destination removed from the configuration while failing leaves rows
// in upkeep.db. Start drops them, and until then receipts and status ignore
// them: a save after the start isn't "failing", and status lists only the
// configured destination.
func TestRemovedDestinationIsForgottenAtStart(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
	if err := os.Mkdir(c.Backup.Destinations[0].Path, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := openUpkeep(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO backup_state (stream, destination, state, last_snapshot_at) VALUES ('a', 'removed', 'failing', 1)",
		"INSERT INTO backup_progress (stream, destination, generation, last_seq) VALUES ('a', 'removed', 'g00000000000000000001-0000000000000000', 3)",
		"INSERT INTO backup_state (stream, destination, state) VALUES ('gone', 'local', 'failing')",
	} {
		if _, err := db.DB.Writer.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	_, h, _ := startServer(t, c)
	if got := receipt(t, mustText(t, connect(t, h, "/mcp", writeToken), rememberArgs("removed-dest-request01", "Saved after the removal"))); got.Backup == "failing" {
		t.Fatalf("receipt %+v", got)
	}
	st, err := Status(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range st {
		for _, b := range x.Backup {
			if b.Destination != "local" {
				t.Fatalf("status lists %s for %s", b.Destination, x.Slug)
			}
		}
	}
	var n int
	if err := rows(t, c.UpkeepDB()).QueryRow("SELECT (SELECT count(*) FROM backup_state WHERE destination = 'removed' OR stream = 'gone') + (SELECT count(*) FROM backup_progress WHERE destination = 'removed')").Scan(&n); err != nil || n != 0 {
		t.Fatalf("leftover rows after the start: %d %v", n, err)
	}
}

// A failed drill fails the restore drill task, which retries within the
// hour rather than a week later.
func TestFailedDrillRetriesWithinTheHour(t *testing.T) {
	c, s, _, dest := backedUp(t)
	if err := os.Rename(dest, dest+".away"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(dest+".away", dest) })
	if _, err := s.upkeep.DB.Writer.Exec("UPDATE jobs_schedule SET next_run_at = 0 WHERE task = ? AND signet_slug = 'a'", taskDrill); err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "the drill fails", func() bool { return healthOf(t, c)["a/"+taskDrill].State == serverdb.HealthFail })
	var next int64
	eventually(t, 10*time.Second, "the next drill scheduled", func() bool { // written after the health
		if err := s.upkeep.DB.Reader.QueryRow("SELECT next_run_at FROM jobs_schedule WHERE task = ? AND signet_slug = 'a'", taskDrill).Scan(&next); err != nil {
			t.Fatal(err)
		}
		return next != 0
	})
	if wait := time.Until(time.Unix(0, next)); wait < 50*time.Minute || wait > upkeep.RetryFailed {
		t.Fatalf("a failed drill retries in %s", wait)
	}
}
