package migrate2x

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"

	"github.com/acoz-labs/mandalore/internal/strictjson"
)

// twoXConfig is a 2.x server configuration, as 2.5.1 reads it. The 3.0
// server refuses this format, so the migration keeps its own reader.
type twoXConfig struct {
	Listen              string         `json:"listen"`
	PublicURL           string         `json:"public_url"`
	StateDir            string         `json:"state_dir"`
	Owner               map[string]any `json:"owner"`
	Auth                string         `json:"auth,omitempty"`
	LocalScope          string         `json:"local_scope,omitempty"`
	TestClients         []any          `json:"test_clients,omitempty"`
	CanonRefreshMinutes int            `json:"canon_refresh_minutes,omitempty"`
	Signets             []twoXSignet   `json:"signets"`
}

type twoXSignet struct {
	Slug     string            `json:"slug"`
	Root     string            `json:"root"`
	SignetID string            `json:"signet_id"`
	DeviceID string            `json:"device_id"`
	Remote   string            `json:"remote"`
	Canon    []string          `json:"canon,omitempty"`
	Legacy   map[string]string `json:"legacy,omitempty"`
}

var twoXSlug = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

func loadTwoXConfig(path string) (twoXConfig, error) {
	var c twoXConfig
	raw, err := os.ReadFile(path)
	if err != nil {
		return c, errors.New("2.x server configuration unavailable")
	}
	if err := strictjson.Decode(raw, &c, 65536); err != nil {
		return c, errors.New("not a 2.x server configuration: unknown, duplicate or mistyped field")
	}
	if !filepath.IsAbs(c.StateDir) || c.Listen == "" || len(c.Signets) == 0 {
		return c, errors.New("2.x server configuration needs listen, an absolute state_dir and signets")
	}
	for _, s := range c.Signets {
		if !twoXSlug.MatchString(s.Slug) || !filepath.IsAbs(s.Root) || s.SignetID == "" || s.DeviceID == "" || s.Remote == "" {
			return c, errors.New("each 2.x signet needs a slug, an absolute root, signet_id, device_id and remote")
		}
	}
	return c, nil
}
