// Package server is Mandalore's single-writer MCP server. It owns one or more
// signets, each a signet.db, serves each over Streamable HTTP, keeps its own
// state in server.db, and backs both up with internal/backup.
package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/strictjson"
)

const maxConfigBytes = 65536

type Config struct {
	Listen    string `json:"listen"`
	PublicURL string `json:"public_url"`
	// PagesURL is the private https origin that serves the owner's pages to
	// other devices, and PagesListen the loopback address its proxy relays
	// to. They go together, and only with loopback-trust (#433).
	PagesURL    string `json:"pages_url,omitempty"`
	PagesListen string `json:"pages_listen,omitempty"`
	StateDir    string `json:"state_dir"`
	Owner       Owner  `json:"owner"`
	// Auth selects the authenticator: oauth (the default), or loopback-trust
	// on a loopback listener. insecure-test is accepted only by test builds.
	Auth        string       `json:"auth,omitempty"`
	LocalScope  Scope        `json:"local_scope,omitempty"`
	TestClients []TestClient `json:"test_clients,omitempty"`
	// CanonRefreshMinutes is the canon refresh interval: default 10, minimum 1.
	CanonRefreshMinutes int            `json:"canon_refresh_minutes,omitempty"`
	Signets             []SignetConfig `json:"signets"`
	// Backup, when set, backs up every signet.db and server.db
	// (docs/design/3.0/03-history-and-portability.md). Its secrets come from
	// the environment variables it names.
	Backup *backup.Config `json:"backup,omitempty"`
	// Upkeep overrides the health thresholds; see UpkeepConfig.
	Upkeep *UpkeepConfig `json:"upkeep,omitempty"`
	// Embedder is meaning search's model (docs/server.md); without it the
	// server runs keyword-only.
	Embedder *embedder.Config `json:"embedder,omitempty"`
	// Droid sets the droid's limits (docs/server.md); without it, the
	// design's.
	Droid *DroidConfig `json:"droid,omitempty"`
	// Gate chooses the per-prompt gate (docs/server.md); without it, 2.x's
	// rules.
	Gate *GateConfig `json:"gate,omitempty"`
	// ChainCodes sets chain-code capture's limits (docs/server.md); without
	// it, note 12's defaults.
	ChainCodes *ChainCodeConfig `json:"chain_codes,omitempty"`
	// ExtractBuild is the running binary's build string, which its
	// extraction child must match (internal/extract). `mandalore serve`
	// sets it at start; it isn't read from the file.
	ExtractBuild string `json:"-"`
	// ExtractWarm compiles PDFium into its cache at start (`mandalore
	// serve` sets it); tests leave it off, since a race-built child takes
	// minutes to compile it.
	ExtractWarm bool `json:"-"`
}

// ExtractCacheDir is where PDFium's compiled code is kept: under
// state_dir, mode 0700 (the 3.0.0 release notes, "Size and bounds").
func (c Config) ExtractCacheDir() string { return filepath.Join(c.StateDir, "cache", "pdfium") }

// ServerDB is the server's own state database, in state_dir, where
// `mandalore migrate from-2x` writes it.
func (c Config) ServerDB() string { return filepath.Join(c.StateDir, "server.db") }

// selfCheckpoint is the one decision of who checkpoints server.db and each
// signet.db: SQLite itself when there is no backup section, the backup
// shipper otherwise (newServer builds shippers on the same condition, and
// NewShipper refuses a writer that checkpoints itself). Never both, or a
// checkpoint could pass frames the shipper hasn't sealed (#446).
func (c Config) selfCheckpoint() bool { return c.Backup == nil }

// UpkeepDB is the server's operational state, in state_dir beside server.db:
// the backup's bookkeeping (each stream's position, each destination's
// progress and state), the upkeep schedule, health and the last write served
// for each signet (last_write.go). It isn't backed up:
// recording an upload in server.db would itself be the next thing to ship,
// a restore starts a new generation, and the schedule and health rebuild
// themselves. The last writes don't: a start without them can't tell whether a
// signet.db is an older copy.
func (c Config) UpkeepDB() string { return filepath.Join(c.StateDir, "upkeep.db") }

type Owner struct {
	Name string `json:"name"`
}

type SignetConfig struct {
	Slug string `json:"slug"`
	// Database is the signet's signet.db. The server's own device is
	// recorded inside it (signet_meta's server_device_id).
	Database string `json:"database"`
	SignetID string `json:"signet_id"`
	// Canon lists the canon foundlings to refresh and serve; each must be
	// registered in the signet. Legacy maps legacy foundlings to local roots
	// the server can read.
	Canon  []string          `json:"canon,omitempty"`
	Legacy map[string]string `json:"legacy,omitempty"`
	// Adoption holds adoption sources' local settings, keyed by source ID
	// (docs/design/3.0/08-adopting-foundlings.md): what never enters the
	// signet, such as a folder's path or the name of a token's variable.
	Adoption *AdoptionConfig `json:"adoption,omitempty"`
}

// TestClient is a static bearer token for the insecure-test authenticator.
type TestClient struct {
	ID      string   `json:"id"`
	Kind    string   `json:"kind"`
	Scope   Scope    `json:"scope"`
	Token   string   `json:"token"`
	Signets []string `json:"signets"`
	// Role is "droid" for a droid test client; empty or "agent" otherwise.
	Role string `json:"role,omitempty"`
}

const (
	AuthOAuth         = "oauth"
	AuthLoopbackTrust = "loopback-trust"
	AuthInsecureTest  = "insecure-test"
)

var slugPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// LoadConfig strictly decodes a configuration file and refuses unknown fields.
func LoadConfig(path string) (Config, error) {
	var c Config
	f, err := os.Open(path)
	if err != nil {
		return c, errors.New("server configuration unavailable")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return c, errors.New("server configuration unavailable")
	}
	if err := strictjson.Decode(raw, &c, maxConfigBytes); err != nil {
		if twoX(raw) {
			return c, errors.New("this is a 2.x server configuration (a signet with root and remote); migrate it with mandalore migrate from-2x and configure each signet's database")
		}
		return c, errors.New("invalid server configuration: unknown, duplicate or mistyped field")
	}
	return c, c.Validate()
}

// twoX reports a 2.x configuration: a signet entry with root or remote.
func twoX(raw []byte) bool {
	var probe struct {
		Signets []map[string]json.RawMessage `json:"signets"`
	}
	if json.Unmarshal(raw, &probe) != nil {
		return false
	}
	for _, s := range probe.Signets {
		if _, ok := s["root"]; ok {
			return true
		}
		if _, ok := s["remote"]; ok {
			return true
		}
	}
	return false
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c Config) Validate() error {
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil || host == "" || port == "" {
		return errors.New("listen requires an explicit host and port")
	}
	u, err := url.Parse(c.PublicURL)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("public_url must be a bare origin such as https://memory.example.com")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopbackHost(u.Hostname())) {
		return errors.New("public_url must use HTTPS unless it is loopback")
	}
	if !filepath.IsAbs(c.StateDir) {
		return errors.New("state_dir must be an absolute path")
	}
	if strings.TrimSpace(c.Owner.Name) == "" || len(c.Owner.Name) > 256 {
		return errors.New("owner.name requires 1–256 bytes")
	}
	switch c.auth() {
	case AuthOAuth:
		if !c.passkeyHost() {
			return errors.New("auth oauth needs a public_url host name, such as http://localhost:8730 on loopback")
		}
	case AuthLoopbackTrust, AuthInsecureTest:
		if !loopbackHost(host) {
			return fmt.Errorf("auth %q is refused on a non-loopback listener", c.Auth)
		}
	default:
		return errors.New("auth must be oauth or loopback-trust")
	}
	if c.Auth == AuthInsecureTest && newTestAuthenticator == nil {
		return errors.New("auth insecure-test exists only in test builds")
	}
	// A non-loopback public URL means a proxy or tunnel relays requests, and a
	// relayed request must never become the trusted local client.
	if c.Auth == AuthLoopbackTrust && !loopbackHost(u.Hostname()) {
		return errors.New("auth loopback-trust requires a loopback public_url")
	}
	if (c.Auth == AuthLoopbackTrust) != c.LocalScope.valid() {
		return errors.New("local_scope (read or read-write) is required with loopback-trust and only there")
	}
	if err := c.validatePages(); err != nil {
		return err
	}
	if len(c.Signets) == 0 || len(c.Signets) > 16 {
		return errors.New("signets requires 1–16 entries")
	}
	slugs, dbs := map[string]bool{}, map[string]bool{}
	for _, s := range c.Signets {
		if !slugPattern.MatchString(s.Slug) || slugs[s.Slug] || s.Slug == "server" {
			return errors.New("each signet needs a unique lowercase slug other than server")
		}
		db := filepath.Clean(s.Database)
		if !filepath.IsAbs(s.Database) || dbs[db] || db == filepath.Clean(c.ServerDB()) {
			return errors.New("each signet needs a unique absolute database path")
		}
		if s.SignetID == "" {
			return fmt.Errorf("signet %s requires signet_id", s.Slug)
		}
		if err := s.validateFoundlings(); err != nil {
			return err
		}
		if err := s.Adoption.validate(s); err != nil {
			return err
		}
		slugs[s.Slug], dbs[db] = true, true
	}
	if err := c.checkAdoptionRoots(); err != nil {
		return err
	}
	if c.Backup != nil {
		if err := c.Backup.Validate(); err != nil {
			return fmt.Errorf("backup: %w", err)
		}
	}
	if err := c.Upkeep.validate(); err != nil {
		return err
	}
	if c.Embedder != nil {
		if err := c.Embedder.Validate(); err != nil {
			return fmt.Errorf("embedder: %w", err)
		}
		if c.Embedder.Supervised() {
			if _, err := embedder.SocketPath(c.StateDir); err != nil {
				return fmt.Errorf("embedder: %w", err)
			}
		}
	}
	if err := c.Droid.validate(); err != nil {
		return err
	}
	if err := c.ChainCodes.validate(); err != nil {
		return err
	}
	if err := c.Gate.validate(c); err != nil {
		return err
	}
	if c.CanonRefreshMinutes != 0 && (c.CanonRefreshMinutes < 1 || c.CanonRefreshMinutes > 1440) {
		return errors.New("canon_refresh_minutes requires 1–1440")
	}
	if (c.Auth == AuthInsecureTest) != (len(c.TestClients) > 0) {
		return errors.New("test_clients are required with insecure-test and only there")
	}
	ids, tokens := map[string]bool{}, map[string]bool{}
	for _, t := range c.TestClients {
		if t.ID == "" || ids[t.ID] || strings.TrimSpace(t.Kind) == "" || !t.Scope.valid() || len(t.Token) < 16 || tokens[t.Token] || len(t.Signets) == 0 {
			return errors.New("each test client needs a unique id, a kind, a scope, a unique token of 16+ bytes and signets")
		}
		if t.Role != "" && t.Role != RoleAgent && t.Role != RoleDroid {
			return fmt.Errorf("test client %s: role must be agent or droid", t.ID)
		}
		for _, slug := range t.Signets {
			if !slugs[slug] {
				return fmt.Errorf("test client %s names unknown signet %s", t.ID, slug)
			}
		}
		ids[t.ID], tokens[t.Token] = true, true
	}
	return nil
}

// pagesURLForm is pages_url's one accepted form, the one browsers send as
// Origin: lower case, a name with a dot, no path, and no :443. A last label
// that starts with a letter is never part of an IPv4 address.
var (
	pagesURLForm = regexp.MustCompile(`^https://((?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?)(?::([1-9][0-9]{0,4}))?$`)
	portForm     = regexp.MustCompile(`^[1-9][0-9]{0,4}$`)
)

func (c Config) validatePages() error {
	if c.PagesURL == "" && c.PagesListen == "" {
		return nil
	}
	if c.PagesURL == "" || c.PagesListen == "" {
		return errors.New("pages_url and pages_listen are set together")
	}
	if c.Auth != AuthLoopbackTrust {
		return errors.New("pages_url and pages_listen need auth loopback-trust")
	}
	m := pagesURLForm.FindStringSubmatch(c.PagesURL)
	if m == nil || len(m[1]) > 253 || strings.HasSuffix(m[1], ".localhost") || m[2] == "443" || !validPort(m[2]) {
		return errors.New("pages_url must be an https origin as a browser writes it, such as https://pages.example.com: a lower-case host name, not an IP address or localhost, with no path, trailing slash or :443")
	}
	host, port, err := net.SplitHostPort(c.PagesListen)
	if err != nil || !loopbackHost(host) || !portForm.MatchString(port) || !validPort(port) {
		return errors.New("pages_listen requires an explicit loopback host and port, such as 127.0.0.1:8731")
	}
	// By port alone: the same port on another loopback address would be easy
	// to mistake for this one, and listen serves MCP without a token.
	_, listen, _ := net.SplitHostPort(c.Listen)
	taken, _ := net.LookupPort("tcp", listen)
	public, _ := url.Parse(c.PublicURL)
	// A URL with no port uses its scheme's: http's 80, https's 443.
	named, _ := net.LookupPort("tcp", cmp.Or(public.Port(), public.Scheme))
	if own, _ := strconv.Atoi(port); own == taken || own == named {
		return errors.New("pages_listen needs a port of its own, not the one in listen or public_url")
	}
	return nil
}

// validPort reports whether a run of digits is a port, or empty.
func validPort(digits string) bool {
	n, err := strconv.Atoi(digits)
	return digits == "" || (err == nil && n <= 65535)
}

func (c Config) auth() string {
	if c.Auth == "" {
		return AuthOAuth
	}
	return c.Auth
}

func (s SignetConfig) validateFoundlings() error {
	if len(s.Canon) > 64 || len(s.Legacy) > 64 {
		return fmt.Errorf("signet %s allows at most 64 canon and 64 legacy foundlings", s.Slug)
	}
	seen := map[string]bool{}
	for _, id := range s.Canon {
		if !foundlings.ValidID(id) || seen[id] {
			return fmt.Errorf("signet %s: canon needs unique foundling IDs", s.Slug)
		}
		seen[id] = true
	}
	for id, root := range s.Legacy {
		if !foundlings.ValidID(id) || seen[id] {
			return fmt.Errorf("signet %s: legacy needs foundling IDs not listed as canon", s.Slug)
		}
		if !filepath.IsAbs(root) || filepath.Clean(root) != root {
			return fmt.Errorf("signet %s: legacy %s needs a clean absolute root", s.Slug, id)
		}
	}
	return nil
}

func (c Config) canonInterval() time.Duration {
	if c.CanonRefreshMinutes == 0 {
		return 10 * time.Minute
	}
	return time.Duration(c.CanonRefreshMinutes) * time.Minute
}

// mcpPath is the signet's route: /mcp alone, /s/<slug>/mcp among several.
func (c Config) mcpPath(slug string) string {
	if len(c.Signets) == 1 {
		return "/mcp"
	}
	return "/s/" + slug + "/mcp"
}

// passkeyHost reports whether the owner's origin can hold a passkey, which
// binds to a host name, never to an IP address.
func (c Config) passkeyHost() bool {
	u, _ := url.Parse(c.pagesOrigin())
	return net.ParseIP(u.Hostname()) == nil
}

// localhostURL is public_url with its IP address replaced by localhost,
// which can hold a passkey.
func (c Config) localhostURL() string {
	u, _ := url.Parse(c.PublicURL)
	if u.Port() == "" {
		return u.Scheme + "://localhost"
	}
	return u.Scheme + "://localhost:" + u.Port()
}

// pagesOrigin is the owner's one origin: their pages, passkey and session.
func (c Config) pagesOrigin() string {
	if c.PagesURL != "" {
		return c.PagesURL
	}
	return c.origin()
}

func (c Config) origin() string {
	u, _ := url.Parse(c.PublicURL)
	return u.Scheme + "://" + u.Host
}
