package server

import (
	"errors"
	"fmt"
	"os"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// The opens of commands that only report (#514). They run in a command's own
// process, never the server's: finding out whether a server runs would drop
// its locks (#450).

// SignetName is how messages name a signet's database.
func SignetName(slug string) string { return "signet " + slug + "'s signet.db" }

// openReport opens a configured signet to report from. A refusal says what
// to do; any other error is the caller's to word.
func (c Config) openReport(sc SignetConfig) (*memory.Store, sqlstore.Log, error) {
	return memory.OpenReportDB(sc.Database, SignetName(sc.Slug), c.leftRecord(sc.Slug))
}

// OpenLiveSignet opens a configured signet.db for `mandalore backup drill` to
// compare a restore with.
func OpenLiveSignet(c Config, slug string, w *sqlstore.Warnings) (*memory.Store, error) {
	sc, err := signetFor(c, slug)
	if err != nil {
		return nil, err
	}
	store, log, err := c.openReport(sc)
	if err != nil {
		return nil, reportText(err, "signet "+slug+": cannot open its database")
	}
	w.Add(log)
	return store, nil
}

// reportText returns err when it is a report's own refusal, which names no
// path, and otherwise instead.
func reportText(err error, instead string) error {
	var refused *sqlstore.ReportError
	if errors.As(err, &refused) {
		return refused
	}
	return errors.New(instead)
}

// reportService opens a configured signet's service to read from, as the
// owner on the signet's server device.
func reportService(c Config, sc SignetConfig, w *sqlstore.Warnings) (*memory.Service, sqlstore.Log, error) {
	store, log, err := c.openReport(sc)
	if err != nil {
		var refused *sqlstore.ReportError
		if errors.As(err, &refused) {
			return nil, log, refused
		}
		return nil, log, fmt.Errorf("signet %s: cannot open its database: %w", sc.Slug, err)
	}
	if store.Signet.ID != sc.SignetID {
		store.Close()
		return nil, log, fmt.Errorf("signet %s: identity does not match signet_id", sc.Slug)
	}
	device, err := store.DB().Meta(bg, "server_device_id")
	if err != nil {
		store.Close()
		return nil, log, fmt.Errorf("signet %s: database names no server device", sc.Slug)
	}
	m := memory.ReportService(store, memory.Authorship{DeviceID: device, Actor: c.Owner.Name, Harness: CLIHarness})
	if err := m.CheckMigration(); err != nil {
		m.Close()
		if errors.Is(err, memory.ErrMigrationNotVerified) {
			return nil, log, fmt.Errorf("signet %s: its migration is not verified; run mandalore migrate verify", sc.Slug)
		}
		return nil, log, fmt.Errorf("signet %s: cannot open its database: %w", sc.Slug, err)
	}
	w.Add(log)
	return m, log, nil
}

// OpenCLIReport opens a configured signet for one of `mandalore call`'s
// reading operations. Only memory_compile reads the search index, which
// indexed names: a stale one is warned about.
func OpenCLIReport(c Config, slug string, indexed bool, w *sqlstore.Warnings) (*memory.Service, error) {
	sc, err := signetFor(c, slug)
	if err != nil {
		return nil, err
	}
	m, log, err := reportService(c, sc, w)
	if err != nil || !indexed {
		return m, err
	}
	stale, err := m.IndexStale()
	if err != nil {
		m.Close()
		return nil, fmt.Errorf("signet %s: search index: %w", sc.Slug, err)
	}
	if stale {
		w.Say(log.StaleIndex())
	}
	return m, nil
}

// reportServerDB opens server.db to report from. A missing one is refused:
// it must not read as one without clients.
func reportServerDB(c Config, w *sqlstore.Warnings) (*serverdb.Store, error) {
	if _, err := os.Lstat(c.ServerDB()); errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("server.db doesn't exist, so there are no clients to list. Nothing was created. " +
			"If this server has run before, check state_dir; otherwise its first start creates the file.")
	}
	db, log, err := serverdb.OpenReport(bg, c.ServerDB(), "server.db", c.leftRecord(roleServer))
	if err != nil {
		return nil, reportText(err, "server.db: cannot open it")
	}
	w.Add(log)
	return db, nil
}
