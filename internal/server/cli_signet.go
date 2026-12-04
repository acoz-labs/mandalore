package server

import (
	"errors"
	"fmt"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// CLIHarness is the harness `mandalore call` writes as.
const CLIHarness = "mandalore-cli"

// ErrSchemaNotUpgraded refuses a signet the CLI would have to upgrade: the
// server upgrades a schema at start, never a command run beside it.
var ErrSchemaNotUpgraded = errors.New("this signet's schema is older than this binary: start the server on this binary first, which upgrades it")

// OpenCLISignet opens a configured signet for `mandalore call`, as the
// configured owner on the signet's server device, with writes recorded as
// via 'cli'. slug may be empty when the configuration has one signet. It
// first reads the file without changing it, refusing an older schema or a
// signet other than the configured one, and its writable open refuses an
// older schema too, so a new binary never upgrades a schema under an older
// server and never touches a signet it wasn't pointed at.
func OpenCLISignet(c Config, slug string) (*memory.Service, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	var sc *SignetConfig
	for i := range c.Signets {
		if c.Signets[i].Slug == slug || slug == "" && len(c.Signets) == 1 {
			sc = &c.Signets[i]
		}
	}
	if sc == nil {
		return nil, fmt.Errorf("name the signet with --signet: one of the configuration's slugs")
	}
	probe, err := signetdb.OpenReadOnly(bg, sc.Database, signetdb.Options{})
	if errors.Is(err, sqlstore.ErrOlderSchema) {
		return nil, ErrSchemaNotUpgraded
	}
	if err != nil {
		return nil, fmt.Errorf("signet %s: cannot open its database: %w", sc.Slug, err)
	}
	id, idErr := probe.Meta(bg, "signet_id")
	device, err := probe.Meta(bg, "server_device_id")
	probe.Close()
	if idErr != nil || id != sc.SignetID {
		return nil, fmt.Errorf("signet %s: identity does not match signet_id", sc.Slug)
	}
	if err != nil {
		return nil, fmt.Errorf("signet %s: database names no server device", sc.Slug)
	}
	opts := memory.DBOptions{Via: signetdb.ViaCLI, WriteWait: serverWriteWait, NoUpgrade: true}
	m, err := memory.OpenServiceDB(sc.Database, memory.Authorship{DeviceID: device, Actor: c.Owner.Name, Harness: CLIHarness}, opts)
	if errors.Is(err, sqlstore.ErrOlderSchema) {
		return nil, ErrSchemaNotUpgraded
	}
	if errors.Is(err, memory.ErrMigrationNotVerified) {
		return nil, fmt.Errorf("signet %s: its migration is not verified; run mandalore migrate verify", sc.Slug)
	}
	if err != nil {
		return nil, fmt.Errorf("signet %s: cannot open its database: %w", sc.Slug, err)
	}
	if m.ID() != sc.SignetID {
		m.Close()
		return nil, fmt.Errorf("signet %s: identity does not match signet_id", sc.Slug)
	}
	return m, nil
}
