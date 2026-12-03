package server

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/acoz-labs/mandalore/internal/foundlings"
)

// AdoptionConfig is a signet's adoption settings that stay on this server.
type AdoptionConfig struct {
	Sources map[string]AdoptionSourceConfig `json:"sources,omitempty"`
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
}

var envName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)

func (a *AdoptionConfig) validate(s SignetConfig) error {
	if a == nil {
		return nil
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
// folder or the state directory, not only its own signet's.
func (c Config) checkAdoptionRoots() error {
	dirs := []string{filepath.Clean(c.StateDir)}
	for _, s := range c.Signets {
		dirs = append(dirs, filepath.Dir(filepath.Clean(s.Database)))
	}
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
