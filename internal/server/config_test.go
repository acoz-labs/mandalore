package server

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func validConfig() Config {
	return Config{Listen: "127.0.0.1:8730", PublicURL: "http://127.0.0.1:8730", StateDir: "/state", Owner: Owner{Name: "Owner"}, Auth: AuthInsecureTest,
		Signets:     []SignetConfig{{Slug: "a", Database: "/signets/a/signet.db", SignetID: "signet-a"}},
		TestClients: []TestClient{{ID: "c1", Kind: "test", Scope: ScopeRead, Token: "token-0123456789ab", Signets: []string{"a"}}}}
}

func TestConfigValidation(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatal(err)
	}
	tuned := validConfig()
	tuned.Upkeep = &UpkeepConfig{BackupWarnMinutes: 5, BackupFailMinutes: 30, DiskWarnPercent: 15, DiskFailPercent: 5}
	if err := tuned.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Config){
		"unknown auth":              func(c *Config) { c.Auth = "oauth" },
		"local scope without trust": func(c *Config) { c.LocalScope = ScopeRead },
		"trust without local scope": func(c *Config) { c.Auth, c.TestClients = AuthLoopbackTrust, nil },
		"test clients without test": func(c *Config) { c.Auth, c.LocalScope = AuthLoopbackTrust, ScopeRead },
		"short token":               func(c *Config) { c.TestClients[0].Token = "short" },
		"client for unknown signet": func(c *Config) { c.TestClients[0].Signets = []string{"b"} },
		"duplicate slug":            func(c *Config) { c.Signets = append(c.Signets, c.Signets[0]) },
		"shared database": func(c *Config) {
			c.Signets = append(c.Signets, SignetConfig{Slug: "b", Database: "/signets/a/./signet.db", SignetID: "s"})
		},
		"relative database":            func(c *Config) { c.Signets[0].Database = "signet.db" },
		"database is server.db":        func(c *Config) { c.Signets[0].Database = "/state/server.db" },
		"slug server":                  func(c *Config) { c.Signets[0].Slug = "server" },
		"missing signet id":            func(c *Config) { c.Signets[0].SignetID = "" },
		"invalid backup":               func(c *Config) { c.Backup = &backup.Config{SpoolDir: "spool"} },
		"backup warn after its fail":   func(c *Config) { c.Upkeep = &UpkeepConfig{BackupWarnMinutes: 90} },
		"disk fail above its warn":     func(c *Config) { c.Upkeep = &UpkeepConfig{DiskFailPercent: 20} },
		"negative upkeep threshold":    func(c *Config) { c.Upkeep = &UpkeepConfig{SnapshotFailHours: -1} },
		"overflowing upkeep threshold": func(c *Config) { c.Upkeep = &UpkeepConfig{BackupFailMinutes: 1 << 50} },
		"snapshot threshold too long":  func(c *Config) { c.Upkeep = &UpkeepConfig{SnapshotFailHours: 365*24 + 1} },
		"bad slug":                     func(c *Config) { c.Signets[0].Slug = "A/B" },
		"relative state":               func(c *Config) { c.StateDir = "state" },
		"no owner":                     func(c *Config) { c.Owner.Name = " " },
		"no signets":                   func(c *Config) { c.Signets = nil },
		"listen without host":          func(c *Config) { c.Listen = ":8730" },
		"non-loopback test listener":   func(c *Config) { c.Listen = "192.0.2.1:8730" },
		"public URL with credentials":  func(c *Config) { c.PublicURL = "https://user@memory.example.com" },
		"invalid canon ID":             func(c *Config) { c.Signets[0].Canon = []string{"Not An ID"} },
		"duplicate canon ID":           func(c *Config) { c.Signets[0].Canon = []string{"foundling-a", "foundling-a"} },
		"canon and legacy share an ID": func(c *Config) {
			c.Signets[0].Canon, c.Signets[0].Legacy = []string{"foundling-a"}, map[string]string{"foundling-a": "/history"}
		},
		"relative legacy root":      func(c *Config) { c.Signets[0].Legacy = map[string]string{"foundling-a": "history"} },
		"unclean legacy root":       func(c *Config) { c.Signets[0].Legacy = map[string]string{"foundling-a": "/history/../etc"} },
		"canon refresh below 1 min": func(c *Config) { c.CanonRefreshMinutes = -1 },
		"canon refresh above a day": func(c *Config) { c.CanonRefreshMinutes = 1441 },
		"loopback trust behind a public URL": func(c *Config) {
			c.Auth, c.TestClients, c.LocalScope, c.PublicURL = AuthLoopbackTrust, nil, ScopeReadWrite, "https://memory.example.com"
		},
	} {
		c := validConfig()
		c.TestClients = append([]TestClient{}, c.TestClients...)
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestCanonRefreshInterval(t *testing.T) {
	c := validConfig()
	c.Signets[0].Canon = []string{"foundling-a"}
	c.Signets[0].Legacy = map[string]string{"foundling-b": "/history"}
	if err := c.Validate(); err != nil || c.canonInterval() != 10*time.Minute {
		t.Fatal(c.canonInterval(), err)
	}
	c.CanonRefreshMinutes = 1
	if err := c.Validate(); err != nil || c.canonInterval() != time.Minute {
		t.Fatal(c.canonInterval(), err)
	}
}

func TestInsecureTestNeedsATestBuild(t *testing.T) {
	saved := newTestAuthenticator
	t.Cleanup(func() { newTestAuthenticator = saved })
	newTestAuthenticator = nil
	if err := validConfig().Validate(); err == nil || !strings.Contains(err.Error(), "test builds") {
		t.Fatalf("insecure-test accepted outside a test build: %v", err)
	}
}

func TestSignetRoutes(t *testing.T) {
	c := validConfig()
	if c.mcpPath("a") != "/mcp" {
		t.Fatal("single signet is not at /mcp")
	}
	c.Signets = append(c.Signets, SignetConfig{Slug: "b", Database: "/signets/b/signet.db", SignetID: "signet-b"})
	if c.mcpPath("a") != "/s/a/mcp" || c.mcpPath("b") != "/s/b/mcp" {
		t.Fatal("several signets are not at /s/<slug>/mcp")
	}
	if !strings.HasPrefix(c.origin(), "http://127.0.0.1:8730") {
		t.Fatal(c.origin())
	}
}

// A 2.x configuration is refused with the way forward; a 3.0 one with a
// backup section loads.
func TestLoadConfigRefusesA2xConfiguration(t *testing.T) {
	dir := t.TempDir()
	write := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "server.json")
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	base := map[string]any{"listen": "127.0.0.1:8730", "public_url": "https://memory.example.com", "state_dir": "/state", "owner": map[string]any{"name": "Owner"}}
	twoX := maps.Clone(base)
	twoX["signets"] = []any{map[string]any{"slug": "a", "root": "/signets/a", "signet_id": "signet-a", "device_id": "device-a", "remote": "file:///remotes/a.git"}}
	if _, err := LoadConfig(write(twoX)); err == nil || !strings.Contains(err.Error(), "mandalore migrate from-2x") {
		t.Fatalf("2.x configuration: %v", err)
	}
	threeX := maps.Clone(base)
	threeX["signets"] = []any{map[string]any{"slug": "a", "database": "/signets/a/signet.db", "signet_id": "signet-a"}}
	threeX["backup"] = backupConfig(t, filepath.Join(dir, "backup"))
	c, err := LoadConfig(write(threeX))
	if err != nil || c.Backup == nil || c.Signets[0].Database != "/signets/a/signet.db" {
		t.Fatalf("3.0 configuration: %+v %v", c, err)
	}
	threeX["signets"] = []any{map[string]any{"slug": "a", "database": "/signets/a/signet.db", "signet_id": "signet-a", "unknown": true}}
	if _, err := LoadConfig(write(threeX)); err == nil || strings.Contains(err.Error(), "from-2x") {
		t.Fatalf("unknown field: %v", err)
	}
}

// Status validates a staged configuration and changes nothing: before the
// server's first start it creates no server.db.
func TestStatusChangesNothing(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	st, err := Status(context.Background(), c, nil)
	if err != nil || len(st) != 2 || st[0].Slug != "a" || st[1].Slug != "server" || len(st[0].Backup) != 0 {
		t.Fatalf("status %+v: %v", st, err)
	}
	if _, err := os.Lstat(c.ServerDB()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("status created server.db: %v", err)
	}
}

// pages_url takes only the form a browser sends as Origin, and pages_listen
// only a loopback port of its own (#433).
func TestPagesSettingsValidation(t *testing.T) {
	valid := func() Config {
		c := validConfig()
		c.Auth, c.TestClients, c.LocalScope = AuthLoopbackTrust, nil, ScopeReadWrite
		c.PublicURL = "http://localhost:8730"
		c.PagesURL, c.PagesListen = "https://host.tailnet.example", "127.0.0.1:8731"
		return c
	}
	for name, mutate := range map[string]func(*Config){
		"both":                     func(*Config) {},
		"neither":                  func(c *Config) { c.PagesURL, c.PagesListen = "", "" },
		"another https port":       func(c *Config) { c.PagesURL = "https://host.tailnet.example:8443" },
		"a punycode name":          func(c *Config) { c.PagesURL = "https://xn--bcher-kva.example" },
		"digits in a label":        func(c *Config) { c.PagesURL = "https://1.2.3.4.example" },
		"an IP public_url":         func(c *Config) { c.PublicURL = "http://127.0.0.1:8730" },
		"public_url with no port":  func(c *Config) { c.PublicURL = "http://localhost" },
		"pages_listen on ::1":      func(c *Config) { c.PagesListen = "[::1]:8731" },
		"pages_listen, localhost":  func(c *Config) { c.PagesListen = "localhost:8731" },
		"the highest port":         func(c *Config) { c.PagesURL, c.PagesListen = "https://host.example:65535", "127.0.0.1:65535" },
		"a 63-character DNS label": func(c *Config) { c.PagesURL = "https://" + strings.Repeat("a", 63) + ".example" },
	} {
		c := valid()
		mutate(&c)
		if err := c.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	const form, port, own, mode = "pages_url must be", "pages_listen requires", "port of its own", "need auth loopback-trust"
	type refusal struct {
		mutate func(*Config)
		want   string
	}
	refused := map[string]refusal{
		"pages_url alone":    {func(c *Config) { c.PagesListen = "" }, "set together"},
		"pages_listen alone": {func(c *Config) { c.PagesURL = "" }, "set together"},
		"oauth": {func(c *Config) {
			c.Auth, c.LocalScope = AuthOAuth, ""
		}, mode},
		"the default auth": {func(c *Config) { c.Auth, c.LocalScope = "", "" }, mode},
		"insecure-test": {func(c *Config) {
			c.Auth, c.LocalScope, c.TestClients = AuthInsecureTest, "", validConfig().TestClients
		}, mode},
	}
	for _, u := range []string{
		"http://host.tailnet.example", "HTTPS://host.tailnet.example", "host.tailnet.example", "wss://host.tailnet.example",
		"https://host.tailnet.example/", "https://host.tailnet.example/pages", "https://host.tailnet.example?", "https://host.tailnet.example?a=b",
		"https://host.tailnet.example#", "https://user@host.tailnet.example", "https://user:pass@host.tailnet.example",
		"https://127.0.0.1", "https://192.0.2.1", "https://127.1", "https://2130706433", "https://0x7f.1", "https://0x7f.0x1", "https://[::1]", "https://[::ffff:192.0.2.1]",
		"https://localhost", "https://localhost:8731", "https://pages.localhost", "https://host", "https://",
		"https://Host.tailnet.example", "https://host.tailnet.example.", "https://*.tailnet.example", "https://host..example", "https://-host.example", "https://host-.example", "https://ho_st.example",
		"https://bücher.example", "https://host.tailnet.example\n", " https://host.tailnet.example", "https://host.tailnet.example\\",
		"https://host.tailnet.example:", "https://host.tailnet.example:443", "https://host.tailnet.example:0", "https://host.tailnet.example:65536", "https://host.tailnet.example:08443", "https://host.tailnet.example:https",
		"https://" + strings.Repeat("a", 64) + ".example", "https://" + strings.Repeat("a.", 125) + "example",
	} {
		refused["pages_url "+u] = refusal{func(c *Config) { c.PagesURL = u }, form}
	}
	for _, l := range []string{"8731", ":8731", "127.0.0.1", "127.0.0.1:", "127.0.0.1:0", "127.0.0.1:08731", "127.0.0.1:65536", "127.0.0.1:http", "127.0.0.1:+8731",
		"0.0.0.0:8731", "[::]:8731", "192.0.2.1:8731", "host.tailnet.example:8731"} {
		refused["pages_listen "+l] = refusal{func(c *Config) { c.PagesListen = l }, port}
	}
	for name, mutate := range map[string]func(*Config){
		"listen's address":     func(c *Config) { c.PagesListen = "127.0.0.1:8730" },
		"listen's port on ::1": func(c *Config) { c.PagesListen = "[::1]:8730" },
		"listen's port, public_url off": func(c *Config) {
			c.Listen, c.PublicURL, c.PagesListen = "127.0.0.1:8732", "http://localhost", "127.0.0.1:8732"
		},
		"listen's port by its name": func(c *Config) {
			c.Listen, c.PublicURL, c.PagesListen = "127.0.0.1:http", "http://localhost:8730", "127.0.0.1:80"
		},
		"public_url's port":                  func(c *Config) { c.PublicURL = "http://localhost:8731" },
		"public_url's port, a leading zero":  func(c *Config) { c.PublicURL = "http://localhost:08731" },
		"public_url's default port":          func(c *Config) { c.PublicURL, c.PagesListen = "http://localhost", "127.0.0.1:80" },
		"public_url's default port on https": func(c *Config) { c.PublicURL, c.PagesListen = "https://localhost", "127.0.0.1:443" },
	} {
		refused[name] = refusal{mutate, own}
	}
	for name, r := range refused {
		c := valid()
		r.mutate(&c)
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), r.want) {
			t.Errorf("%s: %v, want %q", name, err, r.want)
		}
	}
}
