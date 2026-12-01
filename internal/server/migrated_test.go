package server

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// import2x carries a 2.x server's state for one signet into c's server.db,
// as mandalore migrate from-2x does.
func import2x(t *testing.T, c Config, stateDir, slug string) {
	t.Helper()
	db, err := openServerDB(c)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.DB.Transact(bg, func(tx *sql.Tx) error {
		_, _, _, err := ImportMigrated2x(bg, tx, stateDir, slug)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// The plan's first proof: a client approved on a 2.x server keeps working
// after the migration. The synthetic 2.x oauth.json and devices.json are
// migrated with the signet; the fixture's access token, refresh token,
// installation and grant then reach the SQLite server without approving
// again, and its writes record the 2.x device it had.
func TestMigratedClientKeepsWorking(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	old := testfixture.NewTwoXServer(t, false, "a")
	two := old.Signets["a"]
	devices, err := readMigrated2xDevices(old.StateDir, "a")
	if err != nil {
		t.Fatal(err)
	}
	a := testfixture.MigrateCheckout(t, two.Root, two.DeviceID)
	c := oauthConfig(t, a)
	import2x(t, c, old.StateDir, "a")
	e := startOAuthConfig(t, c)

	if status := e.mcpStatus(t, "/mcp", "synthetic-access"); status != http.StatusOK {
		t.Fatalf("the 2.x access token: %d", status)
	}
	saved := receipt(t, mustCall(t, e.bearer(t, "/mcp", "synthetic-access"), "memory_remember", rememberArgs("migrated-client-0001", "Saved by a migrated client")))
	if got := authorOf(t, a, saved); got.DeviceID != devices["client-dcr-synthetic"] || got.DeviceID == "" {
		t.Fatalf("migrated client wrote as %+v, want its 2.x device %s", got, devices["client-dcr-synthetic"])
	}
	if n := len(clientDevices(t, c, "a")); n != len(devices) {
		t.Fatalf("client devices %d, want the %d from 2.x", n, len(devices))
	}
	resp, out := e.refresh(t, "client-dcr-synthetic", "synthetic-refresh")
	if resp.StatusCode != http.StatusOK || out["access_token"] == nil {
		t.Fatalf("the 2.x refresh token: %d %v", resp.StatusCode, out)
	}
	if e.mcpStatus(t, "/mcp", out["access_token"].(string)) != http.StatusOK || !canWrite(t, e, out["access_token"].(string)) {
		t.Fatal("the refreshed token can't write with the 2.x grant")
	}
	in := installationOf(t, c, "client-dcr-synthetic")
	if in.Installation != "inst-dcr-synthetic" || in.Label != "Synthetic laptop" || in.Grants["a"] != ScopeReadWrite {
		t.Fatalf("migrated installation %+v", in)
	}
}

// An owner session saved in server.db outlasts a restart: the owner's
// browser reaches the consent page without signing in again.
func TestOwnerSessionOutlastsRestart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	a := testfixture.NewServerSignet(t, "alpha")
	e := startOAuth(t, a)
	e.enrollOwner(t)
	redirect := "https://claude.ai/api/mcp/auth_callback"
	client := e.registerClient(t, "Synthetic", redirect)
	_, challenge := pkce()
	page := authorizeURL(client, redirect, challenge, publicURL+"/mcp", "")
	if status, body := authorizePage(t, e.browser, page); status != http.StatusOK || !strings.Contains(body, `name="csrf"`) {
		t.Fatalf("consent page before the restart: %d", status)
	}
	e.restart(t)
	if status, body := authorizePage(t, e.browser, page); status != http.StatusOK || !strings.Contains(body, `name="csrf"`) {
		t.Fatalf("consent page after the restart: %d", status)
	}
}

// The plan's second proof: a signet created on 3.0, which has no migration,
// is served; one whose migration never verified is refused.
func TestNewSignetIsServedAndAnUnverifiedMigrationIsNot(t *testing.T) {
	a := testfixture.NewServerSignet(t, "alpha")
	_, h, _ := startServer(t, testConfig(t, a))
	receipt(t, mustText(t, connect(t, h, "/mcp", writeToken), rememberArgs("new-signet-request-01", "Saved on a new signet")))

	b := testfixture.NewServerSignet(t, "beta")
	db, err := signetdb.Open(bg, b.Database, signetdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartMigration(bg, 2, "", nil); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := newServer(testConfig(t, b), &syncBuffer{}, fastTiming); err == nil || !strings.Contains(err.Error(), "not verified") {
		t.Fatalf("a signet with a running migration was served: %v", err)
	}
}
