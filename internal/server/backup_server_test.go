package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// backedUp starts a server on one signet with a backup to a directory and
// waits until both streams have shipped.
func backedUp(t *testing.T) (Config, *Server, *httptest.Server, string) {
	t.Helper()
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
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
	st, err := Status(context.Background(), c)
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
	if _, err := os.Lstat(c.BackupState()); err != nil {
		t.Fatalf("no backup bookkeeping beside server.db: %v", err)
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

// The backup's secrets leave the process environment once loaded, so no
// child process (canon refresh's git and ssh) inherits them.
func TestBackupSecretsLeaveTheEnvironment(t *testing.T) {
	c, _, _, _ := backedUp(t)
	for _, name := range []string{c.Backup.IdentityEnv, c.Backup.SigningKeyEnv} {
		if _, ok := os.LookupEnv(name); ok {
			t.Errorf("%s is still in the environment", name)
		}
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
