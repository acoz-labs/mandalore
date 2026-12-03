package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/acoz-labs/mandalore/internal/holotable/sanitize"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acoz-labs/mandalore/internal/adoption"
	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// signet owns one signet.db. Its mutex serializes memory work; the backup
// loop runs outside it, so a slow destination never blocks reads or saves.
type signet struct {
	config SignetConfig
	// origin is the server's public origin, for puck links; sanitizer
	// cuts puck HTML for this server.
	origin    string
	sanitizer *sanitize.Sanitizer
	// device is the signet's server device, the owner's page writes' device.
	device string
	owner  string
	auth   Authenticator
	// protected serves MCP behind OAuth bearer tokens; nil for local auth.
	protected http.Handler
	log       *log.Logger
	timing    timing
	memory    *memory.Service
	state     *serverdb.Store
	// ship backs this signet up, recording its progress in upkeep; nil when
	// the configuration has no backup.
	ship         *backup.Shipper
	upkeep       *serverdb.Store
	destinations []backup.Destination
	// foundlings serves the configured canon and legacy references; canon
	// refreshes them through its own read-only view, outside mu.
	foundlings foundlings.Config
	canon      *foundlings.Manager
	// adoption applies this signet's adoption runs; pulls schedules its
	// pulled sources (08-adopting-foundlings.md).
	adoption *adoption.Runner
	pulls    *adoption.Manager

	mu       sync.Mutex
	devices  map[string]string // Client.device() → enrolled device ID
	handlers map[string]http.Handler
	contexts contextSessions

	kick chan struct{}
	// inflight is the server's count of requests being served; lookups its
	// count of per-prompt lookups, which embedding yields to.
	inflight, lookups *atomic.Int64
	// matrix holds this signet's vectors for the configured model, which
	// embed runs (a supervisor with nothing configured when there is none).
	// triggers decide when each droid job is due; triggersMu holds them
	// for one upkeep run.
	triggers   droid.Triggers
	triggersMu sync.Mutex
	matrix     *embedder.Matrix
	embed      *embedder.Supervisor
	// server is the server serving this signet, for its health,
	// observations and embedder.
	server *Server
	// storageBytes is the signet's running chain-code storage total,
	// read from the signet until a read succeeds, then kept by each
	// capture.
	storageMu     sync.Mutex
	storageLoaded bool
	storageBytes  atomic.Int64
}

// timing is the backup loop's poll interval, canon's refresh interval and
// how often upkeep looks for due tasks.
type timing struct {
	debounce, canon, upkeep, embedIdle, observe time.Duration
	// adopt is how often the pull manager looks for due sources.
	adopt time.Duration
}

// canonTransport rewrites canon source locators to local test remotes. Only
// tests set it; production fetches the registered locator.
var canonTransport func(string) string

// serverWriteWait is how long a tool's write waits for another process's
// write lock (an admin command) before store.busy, which the client may
// retry with the same request_id. It is shorter than the admin CLI's 5 s so
// a tool call never stalls long behind one.
const serverWriteWait = time.Second

func openSignet(c Config, sc SignetConfig, state *serverdb.Store, logger *log.Logger, t timing) (*signet, error) {
	// Machine-local state (foundling connections, canon snapshots) lives
	// beside the database, in signet.db.local.
	opts := memory.DBOptions{Via: signetdb.ViaMCP, WriteWait: serverWriteWait}
	// Opened for writing first, so an older schema is upgraded before the
	// server device is read.
	probe, err := memory.OpenDB(sc.Database, opts)
	if err != nil {
		// The error may name the path, which the configuration keeps private.
		return nil, fmt.Errorf("signet %s: cannot open its database", sc.Slug)
	}
	device, err := probe.DB().Meta(bg, "server_device_id")
	probe.Close()
	if err != nil {
		return nil, fmt.Errorf("signet %s: database names no server device", sc.Slug)
	}
	m, err := memory.OpenServiceDB(sc.Database, memory.Authorship{DeviceID: device, Actor: c.Owner.Name, Harness: "mandalore-server"}, opts)
	if err != nil {
		if errors.Is(err, memory.ErrMigrationNotVerified) {
			return nil, fmt.Errorf("signet %s: its migration is not verified; run mandalore migrate verify", sc.Slug)
		}
		return nil, fmt.Errorf("signet %s: cannot open its database for serving", sc.Slug)
	}
	if m.ID() != sc.SignetID {
		m.Close()
		return nil, fmt.Errorf("signet %s: identity does not match signet_id", sc.Slug)
	}
	// The server is the signet's only writer, so reads may reuse the
	// validated graph between writes; a write by another process (the admin
	// CLI) is noticed by the store's version.
	m.CacheReads()
	sanitizer, err := sanitize.New(c.PublicURL)
	if err != nil {
		m.Close()
		return nil, err
	}
	s := &signet{config: sc, owner: c.Owner.Name, log: logger, timing: t, memory: m, state: state, origin: c.origin(), sanitizer: sanitizer, device: device,
		devices: map[string]string{}, handlers: map[string]http.Handler{}, contexts: contextSessions{now: time.Now}, kick: make(chan struct{}, 1)}
	switch c.auth() {
	case AuthLoopbackTrust:
		s.auth = loopbackTrust{scope: c.LocalScope}
	case AuthInsecureTest:
		s.auth = newTestAuthenticator(c.TestClients, sc.Slug)
	}
	rows, err := state.DB.Reader.QueryContext(bg, "SELECT device_key, device_id FROM client_devices WHERE signet_slug = ?", sc.Slug)
	if err != nil {
		m.Close()
		return nil, fmt.Errorf("signet %s: client device registry unreadable", sc.Slug)
	}
	for rows.Next() {
		var key, id string
		if err := rows.Scan(&key, &id); err != nil {
			rows.Close()
			m.Close()
			return nil, fmt.Errorf("signet %s: client device registry unreadable", sc.Slug)
		}
		s.devices[key] = id
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		m.Close()
		return nil, fmt.Errorf("signet %s: client device registry unreadable", sc.Slug)
	}
	s.foundlings = foundlingConfig(sc)
	if len(sc.Canon) > 0 {
		view, err := memory.OpenReadOnlyServiceDB(sc.Database, memory.DBOptions{})
		if err != nil {
			m.Close()
			return nil, fmt.Errorf("signet %s: cannot open a canon refresh view", sc.Slug)
		}
		s.canon = foundlings.NewConfigured(view, s.foundlings)
	}
	store, err := m.Store()
	if err == nil {
		s.adoption, err = adoption.Open(store, m.LocalDir(), sc.adoptionLimits(), logger)
	}
	if err != nil {
		if s.canon != nil {
			s.canon.Close()
		}
		m.Close()
		return nil, fmt.Errorf("signet %s: cannot open its adoption staging", sc.Slug)
	}
	s.pulls = &adoption.Manager{Runner: s.adoption, Store: store, Local: sc.local, CanonEvery: c.canonInterval(), Log: logger,
		Adapters: map[string]adoption.Adapter{"folder": adoption.Folder{Avoid: []string{filepath.Dir(sc.Database), m.LocalDir()}}}}
	for id, root := range sc.Legacy {
		if _, err := os.ReadDir(root); err != nil {
			logger.Printf("signet %s: legacy %s root unreadable; its reads report unavailable", sc.Slug, id)
		}
	}
	return s, nil
}

func foundlingConfig(sc SignetConfig) foundlings.Config {
	return foundlings.Config{Canon: sc.Canon, Legacy: sc.Legacy, Transport: canonTransport}
}

// refreshCanon refreshes the configured canon references now and then on
// every interval. A failed refresh keeps the last verified snapshot, which
// reads report stale; it never blocks serving.
func (s *signet) refreshCanon(ctx context.Context) {
	if s.canon == nil {
		return
	}
	tick := time.NewTicker(s.timing.canon)
	defer tick.Stop()
	for {
		receipts, err := s.canon.Refresh(ctx)
		if err != nil && ctx.Err() == nil {
			s.log.Printf("signet %s: canon refresh failed", s.config.Slug)
		}
		for _, r := range receipts {
			if r.State != "available" {
				s.log.Printf("signet %s: canon %s %s (%s)", s.config.Slug, r.FoundlingID, r.State, r.Reason)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func readState(path string, v any) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// writeState replaces a server state file atomically. Its temp file has a
// unique name, so one an interrupted write left behind cannot fail it. State
// never lives in the signet repository.
func writeState(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(raw, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// author resolves the client's device, enrolling one on its first write, and
// records the write's transport session, if any. The caller holds s.mu.
func (s *signet) author(c Client, session *string) (memory.Authorship, error) {
	device := s.devices[c.device()]
	if device == "" {
		var err error
		name := c.Name
		if name == "" {
			name = c.ID
		}
		if c.Installation != "" {
			name += " installation " + c.Installation
		}
		device, err = s.memory.EnrollClientDevice(fmt.Sprintf("%s (%s), approved %s", name, c.Kind, time.Now().UTC().Format("2006-01-02")))
		if err != nil {
			return memory.Authorship{}, err
		}
		if _, err := s.state.DB.Writer.ExecContext(bg, `INSERT INTO client_devices (signet_slug, device_key, device_id) VALUES (?, ?, ?)
			ON CONFLICT (signet_slug, device_key) DO UPDATE SET device_id = excluded.device_id`, s.config.Slug, c.device(), device); err != nil {
			return memory.Authorship{}, err
		}
		s.devices[c.device()] = device
	}
	return memory.Authorship{DeviceID: device, Actor: s.owner, Harness: cmp.Or(c.Harness, c.Kind), SessionID: session}, nil
}

// enroll records an approved client's device at approval, so provenance
// names it before its first write.
func (s *signet) enroll(c Client) error {
	s.mu.Lock()
	_, known := s.devices[c.device()]
	_, err := s.author(c, nil)
	s.mu.Unlock()
	if err == nil && !known {
		s.wrote()
	}
	return err
}

// Backup states a receipt reports: the write is committed, and its backup
// is pending or failing; "off" when the configuration has no backup. Only
// server status sees a stream shipped.
const (
	backupOff     = "off"
	backupPending = "pending"
	backupFailing = "failing"
)

// wrote nudges the backup loop after a commit and returns the backup state
// for the write's receipt. A failing backup never fails a save.
func (s *signet) wrote() string {
	// Open puck pages read what changed on their own puck.
	if s.server != nil && s.server.pages != nil {
		s.server.pages.Notify()
	}
	if s.ship == nil {
		return backupOff
	}
	select {
	case s.kick <- struct{}{}:
	default:
	}
	if streamFailing(s.upkeep, s.config.Slug, s.destinations) {
		return backupFailing
	}
	return backupPending
}

// streamFailing reports whether any configured destination of a stream is
// failing; a destination since removed from the configuration doesn't count.
func streamFailing(state *serverdb.Store, stream string, dests []backup.Destination) bool {
	var n int
	if err := state.DB.Reader.QueryRowContext(bg, "SELECT count(*) FROM backup_state WHERE stream = ? AND state = 'failing' AND destination IN (SELECT value FROM json_each(?))",
		stream, destinationNames(dests)).Scan(&n); err != nil {
		return true
	}
	return n > 0
}

// destinationNames is a JSON array of destination names, for json_each.
func destinationNames(dests []backup.Destination) string {
	names := []string{}
	for _, d := range dests {
		names = append(names, d.Name)
	}
	raw, _ := json.Marshal(names)
	return string(raw)
}

// walThreshold is the WAL size at which the backup loop checkpoints.
const walThreshold = 4 << 20

// deliver runs a stream's backup until ctx ends: it seals new commits
// within about a second of them (from this process or another), uploads,
// and checkpoints when the WAL passes walThreshold or every minute. PR 6's
// upkeep scheduler adds the daily snapshot and the drill.
func deliver(ctx context.Context, ship *backup.Shipper, path string, kick <-chan struct{}, logf func(string, ...any), t timing) {
	poll := time.NewTicker(t.debounce)
	defer poll.Stop()
	checkpoint := time.NewTicker(time.Minute)
	defer checkpoint.Stop()
	failing := map[string]bool{}
	// report logs a step when it starts failing, not on every retry.
	report := func(what string, err error) {
		if err != nil && !failing[what] && ctx.Err() == nil {
			logf("backup: %s failing; retrying", what)
		}
		failing[what] = err != nil
	}
	step := func(force bool) {
		_, err := ship.Poll(ctx)
		report("seal", err)
		if err != nil {
			// The upload would report the stream shipped while its commits
			// can't be sealed; the stream is failing until a seal works.
			if ctx.Err() == nil {
				report("failing state", ship.MarkFailing(ctx))
			}
			return
		}
		if info, statErr := os.Stat(path + "-wal"); force || statErr == nil && info.Size() > walThreshold {
			_, err := ship.Checkpoint(ctx)
			report("checkpoint", err)
		}
		report("upload", ship.Upload(ctx))
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-kick:
			step(false)
		case <-poll.C:
			step(false)
		case <-checkpoint.C:
			step(true)
		}
	}
}
