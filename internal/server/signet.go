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
	// adoption applies this signet's adoption runs; pulls schedules its
	// pulled sources (08-adopting-foundlings.md).
	adoption *adoption.Runner
	pulls    *adoption.Manager
	// failingLogged is the failing canon sources the adoption-sources
	// check last logged (upkeep.go); only that task touches it.
	failingLogged string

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
	debounce, upkeep, embedIdle, observe time.Duration
	// adopt is how often the pull manager looks for due sources.
	adopt time.Duration
}

// serverWriteWait is how long a tool's write waits for another process's
// write lock (an admin command) before store.busy, which the client may
// retry with the same request_id. It is shorter than the admin CLI's 5 s so
// a tool call never stalls long behind one.
const serverWriteWait = time.Second

func openSignet(c Config, sc SignetConfig, state *serverdb.Store, logger *log.Logger, t timing) (*signet, error) {
	// Machine-local state (adoption staging, foundling connections) lives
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
	store, err := m.Store()
	if err == nil {
		s.adoption, err = adoption.Open(store, m.LocalDir(), sc.adoptionLimits(), logger)
	}
	if err != nil {
		m.Close()
		return nil, fmt.Errorf("signet %s: cannot open its adoption staging", sc.Slug)
	}
	s.pulls = &adoption.Manager{Runner: s.adoption, Store: store, Local: c.adoptionLocal(sc), CanonEvery: c.canonInterval(), Log: logger,
		Adapters: adapters(c, sc, m.LocalDir(), logger)}
	for id, root := range sc.Legacy {
		if _, err := os.ReadDir(root); err != nil {
			logger.Printf("signet %s: legacy %s root unreadable; its reads report unavailable", sc.Slug, id)
		}
	}
	return s, nil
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

// destinationLog logs each destination of a stream (#391): once when it
// starts failing, again only when its failure's class or detail changes,
// and once when it ships again. A reconnect after a dropped connection
// that then shipped is logged the first time and then at most every
// reconnectLogEvery per destination, with the running count.
type destinationLog struct {
	ship    destinations
	logf    func(string, ...any)
	now     func() time.Time
	shown   map[string]string // the failure last logged
	last    map[string]backup.Failing
	retries map[string]uint64
	retryAt map[string]time.Time
}

const reconnectLogEvery = 10 * time.Minute

// destinations is what destinationLog reads of a shipper.
type destinations interface {
	Destinations() []backup.Destination
	Failing(dest string) (backup.Failing, bool)
	Retries(dest string) uint64
}

func newDestinationLog(ship destinations, logf func(string, ...any), now func() time.Time) *destinationLog {
	return &destinationLog{ship: ship, logf: logf, now: now, shown: map[string]string{}, last: map[string]backup.Failing{},
		retries: map[string]uint64{}, retryAt: map[string]time.Time{}}
}

func (l *destinationLog) observe() {
	for _, d := range l.ship.Destinations() {
		f, failing := l.ship.Failing(d.Name)
		switch {
		case failing && l.shown[d.Name] != f.Failure.Summary():
			l.logf("backup: upload to %s (%s) failing: %s; retrying", d.Name, d.Kind, f.Failure.Summary())
			l.shown[d.Name] = f.Failure.Summary()
		case !failing && l.shown[d.Name] != "":
			prev := l.last[d.Name]
			l.logf("backup: upload to %s (%s) shipped again after %d failed %s in %s", d.Name, d.Kind, prev.Attempts,
				plural(prev.Attempts, "attempt", "attempts"), l.now().Sub(prev.Since).Round(time.Second))
			delete(l.shown, d.Name)
		}
		if failing {
			l.last[d.Name] = f
		}
		if r := l.ship.Retries(d.Name); r > l.retries[d.Name] {
			l.retries[d.Name] = r
			if at, ok := l.retryAt[d.Name]; !failing && (!ok || l.now().Sub(at) >= reconnectLogEvery) {
				l.logf("backup: upload to %s (%s) reconnected after a dropped connection (%d since start)", d.Name, d.Kind, r)
				l.retryAt[d.Name] = l.now()
			}
		}
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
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
	dests := newDestinationLog(ship, logf, time.Now)
	step := func(force bool) {
		_, err := ship.Poll(ctx)
		report("seal", err)
		if err != nil {
			// The upload would report the stream shipped while its commits
			// can't be sealed; the stream is failing until a seal works.
			if ctx.Err() == nil {
				report("failing state", ship.MarkFailing(ctx))
				dests.observe()
			}
			return
		}
		if info, statErr := os.Stat(path + "-wal"); force || statErr == nil && info.Size() > walThreshold {
			_, err := ship.Checkpoint(ctx)
			report("checkpoint", err)
		}
		err = ship.Upload(ctx)
		// A destination's own failure is logged per destination; anything
		// else (the spool, the backup state) is the shipper's own.
		var own error
		if err != nil && len(backup.Failures(err)) == 0 {
			own = err
		}
		report("upload", own)
		if ctx.Err() == nil {
			dests.observe()
		}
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
