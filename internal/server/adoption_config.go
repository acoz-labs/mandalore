package server

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/adoption"
	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/memory"
)

// AdoptionConfig is a signet's adoption settings that stay on this server.
type AdoptionConfig struct {
	Sources map[string]AdoptionSourceConfig `json:"sources,omitempty"`
	// Limits override note 08's defaults, within the hard maximums.
	Limits *AdoptionLimits `json:"limits,omitempty"`
}

// AdoptionLimits are a signet's adoption limits; a zero field keeps the
// default.
type AdoptionLimits struct {
	ItemsPerSource       int   `json:"items_per_source,omitempty"`
	TextBytesPerItem     int   `json:"text_bytes_per_item,omitempty"`
	BytesPerRun          int64 `json:"bytes_per_run,omitempty"`
	PullDeadlineMinutes  int   `json:"pull_deadline_minutes,omitempty"`
	PushDeadlineMinutes  int   `json:"push_deadline_minutes,omitempty"`
	PushBatchesPerMinute int   `json:"push_batches_per_minute,omitempty"`
}

// adoptionLimits are the signet's limits: the defaults with its overrides.
func (s SignetConfig) adoptionLimits() adoption.Limits {
	l := adoption.DefaultLimits
	if s.Adoption == nil || s.Adoption.Limits == nil {
		return l
	}
	o := s.Adoption.Limits
	if o.ItemsPerSource != 0 {
		l.ItemsPerSource = o.ItemsPerSource
	}
	if o.TextBytesPerItem != 0 {
		l.TextPerItem = o.TextBytesPerItem
	}
	if o.BytesPerRun != 0 {
		l.BytesPerRun = o.BytesPerRun
	}
	if o.PullDeadlineMinutes != 0 {
		l.PullDeadline = time.Duration(o.PullDeadlineMinutes) * time.Minute
	}
	if o.PushDeadlineMinutes != 0 {
		l.PushDeadline = time.Duration(o.PushDeadlineMinutes) * time.Minute
	}
	if o.PushBatchesPerMinute != 0 {
		l.PushPerMinute = o.PushBatchesPerMinute
	}
	return l
}

// adoptionLocal gives a signet's sources' local settings, as the adapters
// take them, with the directories no SSH file may resolve into.
func (c Config) adoptionLocal(s SignetConfig) func(id string) adoption.Local {
	protected := c.protectedDirectories()
	return func(id string) adoption.Local {
		src := s.adoptionSource(id)
		return adoption.Local{Root: src.Root, HTTPSTokenEnv: src.HTTPSTokenEnv, HTTPSTokenUser: src.HTTPSTokenUser,
			SSHKeyFile: src.SSHKeyFile, SSHKnownHosts: src.SSHKnownHosts, Protected: protected}
	}
}

// protectedDirectories are the server's own directories and every
// adoption root (configured or 2.x legacy): content a source or the
// server writes, so no SSH key or known-hosts file may live there.
func (c Config) protectedDirectories() []string {
	dirs := c.ownDirectories()
	for _, s := range c.Signets {
		for _, root := range s.Legacy {
			dirs = append(dirs, filepath.Clean(root))
		}
		if s.Adoption == nil {
			continue
		}
		for _, src := range s.Adoption.Sources {
			if src.Root != "" {
				dirs = append(dirs, src.Root)
			}
		}
	}
	return dirs
}

// Credential is a source's credential kind and the settings its locator
// needs that its configuration lacks (adopt list, signet_status).
func (s SignetConfig) credential(src memory.AdoptionSource) (string, []string) {
	c := s.adoptionSource(src.ID)
	return adoption.Credential(src, adoption.Local{Root: c.Root, HTTPSTokenEnv: c.HTTPSTokenEnv, SSHKeyFile: c.SSHKeyFile, SSHKnownHosts: c.SSHKnownHosts})
}

// AdoptionSourceConfig is one source's local settings.
type AdoptionSourceConfig struct {
	// Root is a folder source's directory, or a local Git repository a
	// git or signet2 source is read from instead of its locator.
	Root string `json:"root,omitempty"`
	// HTTPSTokenEnv names the environment variable holding an HTTPS token
	// for a Git locator; HTTPSTokenUser is the user sent with it.
	HTTPSTokenEnv  string `json:"https_token_env,omitempty"`
	HTTPSTokenUser string `json:"https_token_user,omitempty"`
	// SSHKeyFile is the private key (a deploy key) an SSH locator is
	// fetched with, SSHKnownHosts the only known-hosts file it trusts.
	SSHKeyFile    string `json:"ssh_key_file,omitempty"`
	SSHKnownHosts string `json:"ssh_known_hosts,omitempty"`
}

var envName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)

func (a *AdoptionConfig) validate(s SignetConfig) error {
	if a == nil {
		return nil
	}
	if o := a.Limits; o != nil && (o.ItemsPerSource < 0 || o.TextBytesPerItem < 0 || o.BytesPerRun < 0 || o.PullDeadlineMinutes < 0 || o.PushDeadlineMinutes < 0 || o.PushBatchesPerMinute < 0) {
		return fmt.Errorf("signet %s: adoption limits must be positive", s.Slug)
	}
	if err := s.adoptionLimits().Check(); err != nil {
		return fmt.Errorf("signet %s: %w (items_per_source ≤ 1,000,000; text_bytes_per_item ≤ 1 MiB; bytes_per_run ≤ 2 GiB; pull_deadline_minutes ≤ 60; push_deadline_minutes ≤ 120; push_batches_per_minute ≤ 60)", s.Slug, err)
	}
	if len(a.Sources) > 256 {
		return fmt.Errorf("signet %s allows at most 256 adoption sources", s.Slug)
	}
	for id, src := range a.Sources {
		if !foundlings.ValidID(id) {
			return fmt.Errorf("signet %s: adoption source IDs are lowercase letters, digits and hyphens, 3–128 long", s.Slug)
		}
		if src.Root != "" {
			if err := checkRoot(s, src.Root); err != nil {
				return fmt.Errorf("signet %s: adoption source %s: %w", s.Slug, id, err)
			}
		}
		if src.HTTPSTokenEnv != "" && !envName.MatchString(src.HTTPSTokenEnv) {
			return fmt.Errorf("signet %s: adoption source %s: https_token_env names an environment variable (A–Z, 0–9, _)", s.Slug, id)
		}
		if u := src.HTTPSTokenUser; u != "" && (src.HTTPSTokenEnv == "" || len(u) > 64 || strings.ContainsAny(u, ":") || strings.IndexFunc(u, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0) {
			return fmt.Errorf("signet %s: adoption source %s: https_token_user needs https_token_env and is at most 64 visible characters without a colon", s.Slug, id)
		}
		if (src.SSHKeyFile == "") != (src.SSHKnownHosts == "") {
			return fmt.Errorf("signet %s: adoption source %s: ssh_key_file and ssh_known_hosts are set together", s.Slug, id)
		}
		if src.SSHKeyFile != "" && src.HTTPSTokenEnv != "" {
			return fmt.Errorf("signet %s: adoption source %s: a source has https_token_env or ssh_key_file, not both", s.Slug, id)
		}
		for name, p := range map[string]string{adoption.SettingSSHKeyFile: src.SSHKeyFile, adoption.SettingSSHKnownHosts: src.SSHKnownHosts} {
			if p == "" {
				continue
			}
			if err := adoption.CheckSSHPath(p); err != nil {
				return fmt.Errorf("signet %s: adoption source %s: %s %v", s.Slug, id, name, err)
			}
		}
	}
	return nil
}

// checkRoot refuses a root that isn't a clean absolute path, or that
// overlaps the folder holding the signet's database (and so its local
// directory), as #283 PR 5 ruled for 2.x roots. Adapters check again on
// the resolved path at read time.
func checkRoot(s SignetConfig, root string) error {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return fmt.Errorf("root must be a clean absolute path")
	}
	dir := filepath.Dir(filepath.Clean(s.Database))
	if within(root, dir) || within(dir, root) {
		return fmt.Errorf("root may not overlap the folder holding the signet's database")
	}
	return nil
}

func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// adoptionSource is a source's local settings: its adoption entry, with a
// 2.x legacy root as the root when the entry has none.
func (s SignetConfig) adoptionSource(id string) AdoptionSourceConfig {
	var out AdoptionSourceConfig
	if s.Adoption != nil {
		out = s.Adoption.Sources[id]
	}
	if out.Root == "" {
		out.Root = s.Legacy[id]
	}
	return out
}

// checkAdoptionRoots refuses an adoption root that overlaps any signet's
// folder or the state directory, not only its own signet's, and an SSH
// file inside any of those or any adoption root. Adapters check the SSH
// files again, resolved, before each fetch.
func (c Config) checkAdoptionRoots() error {
	protected := c.protectedDirectories()
	for _, s := range c.Signets {
		if s.Adoption == nil {
			continue
		}
		for id, src := range s.Adoption.Sources {
			for name, p := range map[string]string{adoption.SettingSSHKeyFile: src.SSHKeyFile, adoption.SettingSSHKnownHosts: src.SSHKnownHosts} {
				for _, dir := range protected {
					if p != "" && within(p, dir) {
						return fmt.Errorf("signet %s: adoption source %s: %s may not be inside a signet's folder, the state directory or an adoption root", s.Slug, id, name)
					}
				}
			}
		}
	}
	dirs := c.ownDirectories()
	for _, s := range c.Signets {
		if s.Adoption == nil {
			continue
		}
		for id, src := range s.Adoption.Sources {
			if src.Root == "" {
				continue
			}
			for _, dir := range dirs {
				if within(src.Root, dir) || within(dir, src.Root) {
					return fmt.Errorf("signet %s: adoption source %s: root may not overlap a signet's folder or the state directory", s.Slug, id)
				}
			}
		}
	}
	return nil
}

// ownDirectories are the server's own directories no adoption root may
// overlap: every signet's folder (holding its local directory) and the
// state directory.
func (c Config) ownDirectories() []string {
	dirs := []string{filepath.Clean(c.StateDir)}
	for _, s := range c.Signets {
		dirs = append(dirs, filepath.Dir(filepath.Clean(s.Database)))
	}
	return dirs
}
