package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func validConfig() Config {
	return Config{Listen: "127.0.0.1:8730", PublicURL: "http://127.0.0.1:8730", StateDir: "/state", Owner: Owner{Name: "Owner"}, Auth: AuthInsecureTest,
		Signets:     []SignetConfig{{Slug: "a", Root: "/signets/a", SignetID: "signet-a", DeviceID: "device-a", Remote: "file:///remotes/a.git"}},
		TestClients: []TestClient{{ID: "c1", Kind: "test", Scope: ScopeRead, Token: "token-0123456789ab", Signets: []string{"a"}}}}
}

func TestConfigValidation(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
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
		"shared root": func(c *Config) {
			c.Signets = append(c.Signets, SignetConfig{Slug: "b", Root: "/signets/a/", SignetID: "s", DeviceID: "d", Remote: "r"})
		},
		"missing remote":              func(c *Config) { c.Signets[0].Remote = "" },
		"bad slug":                    func(c *Config) { c.Signets[0].Slug = "A/B" },
		"relative state":              func(c *Config) { c.StateDir = "state" },
		"no owner":                    func(c *Config) { c.Owner.Name = " " },
		"no signets":                  func(c *Config) { c.Signets = nil },
		"listen without host":         func(c *Config) { c.Listen = ":8730" },
		"non-loopback test listener":  func(c *Config) { c.Listen = "192.0.2.1:8730" },
		"public URL with credentials": func(c *Config) { c.PublicURL = "https://user@memory.example.com" },
		"invalid canon ID":            func(c *Config) { c.Signets[0].Canon = []string{"Not An ID"} },
		"duplicate canon ID":          func(c *Config) { c.Signets[0].Canon = []string{"foundling-a", "foundling-a"} },
		"canon and legacy share an ID": func(c *Config) {
			c.Signets[0].Canon, c.Signets[0].Legacy = []string{"foundling-a"}, map[string]string{"foundling-a": "/history"}
		},
		"relative legacy root": func(c *Config) { c.Signets[0].Legacy = map[string]string{"foundling-a": "history"} },
		"unclean legacy root":  func(c *Config) { c.Signets[0].Legacy = map[string]string{"foundling-a": "/history/../etc"} },
		"recall for an unserved reference": func(c *Config) {
			c.Signets[0].Canon, c.Signets[0].FoundlingRecall = []string{"foundling-a"}, map[string]string{"foundling-b": "consult"}
		},
		"unknown recall setting": func(c *Config) {
			c.Signets[0].Canon, c.Signets[0].FoundlingRecall = []string{"foundling-a"}, map[string]string{"foundling-a": "never"}
		},
		"too many recall settings": func(c *Config) {
			c.Signets[0].FoundlingRecall = map[string]string{}
			for i := range 129 {
				c.Signets[0].FoundlingRecall[fmt.Sprintf("foundling-%03d", i)] = "auto"
			}
		},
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

// #276: each served reference's recall is auto unless the config says
// consult, so a config without foundling_recall keeps working and gets auto.
func TestFoundlingRecallSetting(t *testing.T) {
	c := validConfig()
	c.Signets[0].Canon = []string{"foundling-a"}
	c.Signets[0].Legacy = map[string]string{"foundling-b": "/history", "foundling-c": "/notes"}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := c.Signets[0].foundlingRecall(); !maps.Equal(got, map[string]string{"foundling-a": "auto", "foundling-b": "auto", "foundling-c": "auto"}) {
		t.Fatal(got)
	}
	c.Signets[0].FoundlingRecall = map[string]string{"foundling-b": "consult", "foundling-a": "auto"}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := c.Signets[0].foundlingRecall(); !maps.Equal(got, map[string]string{"foundling-a": "auto", "foundling-b": "consult", "foundling-c": "auto"}) {
		t.Fatal(got)
	}
	if validConfig().Signets[0].foundlingRecall() != nil {
		t.Fatal("a signet without references lists recall settings")
	}
	// The strict decoder accepts the field from a file.
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "server.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfig(path)
	if err != nil || loaded.Signets[0].recall("foundling-b") != RecallConsult {
		t.Fatal(loaded.Signets[0].FoundlingRecall, err)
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
	c.Signets = append(c.Signets, SignetConfig{Slug: "b", Root: "/signets/b", SignetID: "signet-b", DeviceID: "device-b", Remote: "file:///remotes/b.git"})
	if c.mcpPath("a") != "/s/a/mcp" || c.mcpPath("b") != "/s/b/mcp" {
		t.Fatal("several signets are not at /s/<slug>/mcp")
	}
	if !strings.HasPrefix(c.origin(), "http://127.0.0.1:8730") {
		t.Fatal(c.origin())
	}
}
