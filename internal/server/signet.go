package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acoz-labs/mandalore/internal/adoption"
	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// signet owns one signet.db. Its mutex serializes memory work; the backup
// loop runs outside it, so a slow destination never blocks reads or saves.
type signet struct {
	config SignetConfig
	// origin is the owner pages' origin, for the links tool results carry.
	origin string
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
	contexts contextSessions

	// handlersMu guards handlers alone. It is held only to look one up or
	// build it, never while a request is served, and mu is never taken
	// under it, so a request gets its handler while a tool call holds mu
	// (#483).
	handlersMu sync.Mutex
	handlers   map[string]http.Handler

	kick chan struct{}
	// inflight is the server's count of requests being served; lookups its
	// count of per-prompt lookups, which embedding yields to.
	inflight, lookups *atomic.Int64
	// last is the last write check's state (last_write.go).
	last lastWrite
	// cutOffs counts the prompt lookups that passed contextDeadline since
	// the server started (#476); signet_status reads it without mu.
	cutOffs atomic.Int64
	// matrix holds this signet's vectors for the configured model, which
	// embed runs (a supervisor with nothing configured when there is none).
	// triggers decide when each droid job is due; triggersMu holds them
	// for one upkeep run.
	triggers   droid.Triggers
	triggersMu sync.Mutex
	// stepAttempts counts, by proposal ID, the one-time step's failed
	// attempts at a proposal from before 3.4 (#415), under triggersMu; a
	// proposal lapses on its droid.MaxStepAttempts-th.
	stepAttempts map[string]int
	// linkQueueMu lets one link queue run at a time (#407): the upkeep
	// task waits for it, a claim only tries it.
	linkQueueMu sync.Mutex
	matrix      *embedder.Matrix
	embed       *embedder.Supervisor
	// gate is the meaning gate's state for this signet, nil unless the
	// server's gate is "meaning" (#478).
	gate *meaningGate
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

// openError is what an open that may upgrade the signet reports. A schema
// step's refusal names rows and IDs, never a path, and says which step and
// item stopped the upgrade (#441). Any other error may name the path,
// which the configuration keeps private. A recorded change to the database's
// files outranks the step, which may have failed because of it (#501).
func openError(slug string, err error) error {
	if step := (sqlstore.StepError{}); errors.As(err, &step) && !errors.Is(err, sqlstore.ErrFilesChanged) {
		return fmt.Errorf("signet %s: cannot upgrade its database: %v", slug, step)
	}
	return startupError(slug, err, fmt.Errorf("signet %s: cannot open its database", slug))
}

// registryError is a start's refusal when the client device registry, which
// is in server.db, can't be read (#501). With no change recorded, server.db
// may have gone while no connection to it was live, and the next start would
// make an empty one.
func registryError(err error) error {
	return startupError(roleServer, err, errors.New("server.db: its client device registry can't be read, so the server didn't start. If the file was moved or deleted, stop the server, then put it back, or restore a backup if you have one, before you start again. See docs/server.md."))
}

func openSignet(c Config, sc SignetConfig, state *serverdb.Store, logger *log.Logger, t timing) (*signet, error) {
	// Machine-local state (adoption staging, foundling connections) lives
	// beside the database, in signet.db.local.
	opts := memory.DBOptions{Via: signetdb.ViaMCP, WriteWait: serverWriteWait, SelfCheckpoint: c.selfCheckpoint()}
	// Opened for writing first, so an older schema is upgraded before the
	// server device is read.
	probe, err := memory.OpenDB(sc.Database, opts)
	if err != nil {
		return nil, openError(sc.Slug, err)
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
		return nil, startupError(sc.Slug, err, fmt.Errorf("signet %s: cannot open its database for serving", sc.Slug))
	}
	if m.ID() != sc.SignetID {
		m.Close()
		return nil, fmt.Errorf("signet %s: identity does not match signet_id", sc.Slug)
	}
	// The server is the signet's only writer, so reads may reuse the
	// validated graph between writes; a write by another process (the admin
	// CLI) is noticed by the store's version.
	m.CacheReads()
	s := &signet{config: sc, owner: c.Owner.Name, log: logger, timing: t, memory: m, state: state, origin: c.pagesOrigin(), device: device,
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
		return nil, registryError(err)
	}
	for rows.Next() {
		var key, id string
		if err := rows.Scan(&key, &id); err != nil {
			rows.Close()
			m.Close()
			return nil, registryError(err)
		}
		s.devices[key] = id
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		m.Close()
		return nil, registryError(err)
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

// authored is the signet's memory with c's authorship on its writes, and
// job's ID in them for a droid's report. A client's first write enrols its
// device: server.db names it first, so one that then can't reach signet.db
// is completed by a later write. A device signet.db lacks, as an older copy
// put back does, is added again under the same ID, so a retried request
// still finds its receipt (#511). Call it only for a client that may write,
// or that the owner is approving, holding s.mu.
func (s *signet) authored(c Client, job string) (_ *memory.Service, err error) {
	defer func() {
		// The client's answer names only the database; the log has the cause.
		if err != nil && !lockTimeout(err) {
			s.log.Printf("signet %s: cannot record a client's device: %v", s.config.Slug, err)
		}
	}()
	device, first := s.devices[c.device()], false
	if memory.ValidateDeviceID(device) != nil {
		if device, first, err = s.register(c.device()); err != nil {
			return nil, &enrolError{roleServer, err}
		}
		s.devices[c.device()] = device
	}
	author := memory.Authorship{DeviceID: device, Actor: s.owner, Harness: cmp.Or(c.Harness, c.Kind), JobID: job}
	m, err := s.memory.As(author)
	if errors.Is(err, memory.ErrUnknownDevice) {
		if err = s.memory.EnrollClientDevice(device, newDeviceLabel(c, first, time.Now())); err == nil {
			s.wrote()
			m, err = s.memory.As(author)
		}
	}
	if err != nil {
		return nil, &enrolError{"signet.db", err}
	}
	return m, nil
}

// register returns the device ID server.db keeps for a client on this
// signet, and whether the client had none until now. An ID no device can
// have is replaced; a good one never is.
func (s *signet) register(key string) (device string, first bool, err error) {
	replaced := false
	err = s.state.DB.Transact(bg, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(bg, "SELECT device_id FROM client_devices WHERE signet_slug = ? AND device_key = ?", s.config.Slug, key).Scan(&device)
		if first = errors.Is(err, sql.ErrNoRows); first {
			device = memory.NewID("device")
			_, err = tx.ExecContext(bg, "INSERT INTO client_devices (signet_slug, device_key, device_id) VALUES (?, ?, ?)", s.config.Slug, key, device)
			return err
		}
		if err != nil || memory.ValidateDeviceID(device) == nil {
			return err
		}
		invalid := device
		device, replaced = memory.NewID("device"), true
		_, err = tx.ExecContext(bg, "UPDATE client_devices SET device_id = ? WHERE signet_slug = ? AND device_key = ? AND device_id = ?", device, s.config.Slug, key, invalid)
		return err
	})
	if err == nil && replaced {
		s.log.Printf("signet %s: a client's device ID in server.db was invalid; replaced it with %s", s.config.Slug, device)
	}
	return device, first, err
}

// newDeviceLabel names a client's device in signet.db: when it was approved,
// or, for one recorded later than its approval, when it was recorded. A
// host too long for the label keeps its end.
func newDeviceLabel(c Client, first bool, now time.Time) string {
	when := "device record added "
	if first {
		when = "approved "
	}
	installation := ""
	if c.Installation != "" {
		installation = " installation " + c.Installation
	}
	name, end := cmp.Or(c.Name, c.ID), "), "+when+now.UTC().Format("2006-01-02")
	if len(name+installation+" ("+c.Kind+end) > memory.MaxDeviceLabelBytes {
		// A client with no name goes by its host, so both can be long.
		name = keepRight(name, 64)
		c.Kind = keepRight(c.Kind, memory.MaxDeviceLabelBytes-len(name+installation+" ("+end))
	}
	return name + installation + " (" + c.Kind + end
}

// enrolError is a client's device that couldn't be recorded, and the
// database that refused it.
type enrolError struct {
	database string
	err      error
}

func (e *enrolError) Error() string { return e.database + ": " + e.err.Error() }
func (e *enrolError) Unwrap() error { return e.err }

// lockTimeout reports whether err is either database's write lock, held by
// another writer for longer than the wait.
func lockTimeout(err error) bool {
	return errors.Is(err, memory.ErrWriterBusy) || signetdb.IsBusy(err)
}

// enrolFailure is a write's answer when authored fails. Nothing of the
// write itself was stored, whatever became of the device.
func enrolFailure(err error) api.Envelope {
	database := "the signet"
	if e := (*enrolError)(nil); errors.As(err, &e) {
		database = e.database
	}
	code, message := "store.unavailable", "Cannot record this client's device in "+database+"; nothing was saved. Retry with the same request_id; if it keeps failing, look at signet_status."
	switch {
	case errors.Is(err, memory.ErrInvalidDevice):
		return api.Failure("client.unenrolled", "This client's device record in signet.db is damaged; nothing was saved, and a retry won't help. Another program must have changed the file. The owner should keep the current file and restore a signet.db from before that change, even if it has fewer saves; saves made since that copy are only in the file it replaces.", false)
	case lockTimeout(err):
		code, message = "store.busy", "Lock timeout: another writer held the lock on "+database+" while this client's device was being recorded; nothing was saved. Retry with the same request_id."
	}
	out := api.Failure(code, message, false)
	out.Error.Retryable = true
	return out
}

// enroll records an approved client's device at approval, so provenance
// names it before its first write.
func (s *signet) enroll(c Client) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.authored(c, "")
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

// destinationLog logs each destination of a stream (#391). Its lines are
// bounded whatever the failures do: per destination, at most one failing
// line every logEvery (the first at once), one shipped-again line for each
// failing line, and one reconnect line every logEvery.
//   - A destination that starts failing is logged at once unless a
//     failing line was logged for it within logEvery; such a failure is
//     counted, and the next failing line says how many there were.
//   - While it fails, a change of class or detail is logged at most every
//     logEvery, with the attempts so far.
//   - It shipping again is logged only if its failure was.
//   - A reconnect after a dropped connection that then shipped is logged
//     the first time and then at most every logEvery, with the count.
type destinationLog struct {
	ship destinations
	logf func(string, ...any)
	now  func() time.Time
	dest map[string]*destinationLines
}

// destinationLines is what destinationLog remembers of one destination.
type destinationLines struct {
	shown    string    // the failure last logged; empty when none is
	failAt   time.Time // the last failing line
	last     backup.Failing
	unshown  int       // failures not logged since the last failing line
	counted  time.Time // the Since of the failure last counted in unshown
	retries  uint64
	retryAt  time.Time
	loggedAt bool // a reconnect line was logged
}

const logEvery = 10 * time.Minute

// destinations is what destinationLog reads of a shipper.
type destinations interface {
	Destinations() []backup.Destination
	Failing(dest string) (backup.Failing, bool)
	Retries(dest string) uint64
}

func newDestinationLog(ship destinations, logf func(string, ...any), now func() time.Time) *destinationLog {
	return &destinationLog{ship: ship, logf: logf, now: now, dest: map[string]*destinationLines{}}
}

func (l *destinationLog) observe() {
	now := l.now()
	for _, d := range l.ship.Destinations() {
		x := l.dest[d.Name]
		if x == nil {
			x = &destinationLines{}
			l.dest[d.Name] = x
		}
		f, failing := l.ship.Failing(d.Name)
		quiet := !x.failAt.IsZero() && now.Sub(x.failAt) < logEvery
		switch {
		case failing && x.shown == "" && !quiet:
			if x.counted.Equal(f.Since) && x.unshown > 0 {
				x.unshown-- // this failure, counted while quiet, is the one logged
			}
			more := ""
			if x.unshown > 0 {
				more = fmt.Sprintf(" (%d more %s since the last line)", x.unshown, plural(x.unshown, "failure", "failures"))
			}
			l.logf("backup: upload to %s (%s) failing: %s; retrying%s", d.Name, d.Kind, f.Failure.Summary(), more)
			x.shown, x.failAt, x.unshown = f.Failure.Summary(), now, 0
		case failing && x.shown == "":
			if !x.counted.Equal(f.Since) {
				x.unshown++
				x.counted = f.Since
			}
		case failing && x.shown != f.Failure.Summary() && !quiet:
			l.logf("backup: upload to %s (%s) still failing: %s after %d failed %s in %s; retrying", d.Name, d.Kind, f.Failure.Summary(),
				f.Attempts, plural(f.Attempts, "attempt", "attempts"), now.Sub(f.Since).Round(time.Second))
			x.shown, x.failAt = f.Failure.Summary(), now
		case !failing && x.shown != "":
			l.logf("backup: upload to %s (%s) shipped again after %d failed %s in %s", d.Name, d.Kind, x.last.Attempts,
				plural(x.last.Attempts, "attempt", "attempts"), now.Sub(x.last.Since).Round(time.Second))
			x.shown = ""
		}
		if failing {
			x.last = f
		}
		if r := l.ship.Retries(d.Name); r > x.retries {
			x.retries = r
			if !failing && (!x.loggedAt || now.Sub(x.retryAt) >= logEvery) {
				l.logf("backup: upload to %s (%s) reconnected after a dropped connection (%d since start)", d.Name, d.Kind, r)
				x.retryAt, x.loggedAt = now, true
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

// afterShipCheckpoint sees each checkpoint the backup loop runs; a test
// counts them.
var afterShipCheckpoint func(path string, complete bool)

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
				report("failing state", ship.MarkFailing(ctx, err))
				dests.observe()
			}
			return
		}
		if info, statErr := os.Stat(path + "-wal"); force || statErr == nil && info.Size() > walThreshold {
			complete, err := ship.Checkpoint(ctx)
			report("checkpoint", err)
			if afterShipCheckpoint != nil {
				afterShipCheckpoint(path, complete && err == nil)
			}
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
