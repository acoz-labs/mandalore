package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/upkeep"
)

// UpkeepConfig overrides the health thresholds of
// docs/design/3.0/10-upkeep.md. A zero field takes the note's default.
type UpkeepConfig struct {
	// Backup segments unshipped this long warn, then fail.
	BackupWarnMinutes int `json:"backup_warn_minutes,omitempty"`
	BackupFailMinutes int `json:"backup_fail_minutes,omitempty"`
	// No shipped snapshot for this long fails.
	SnapshotFailHours int `json:"snapshot_fail_hours,omitempty"`
	// Free space below either warn threshold warns; below the fail one fails.
	DiskWarnPercent int `json:"disk_warn_percent,omitempty"`
	DiskWarnGiB     int `json:"disk_warn_gib,omitempty"`
	DiskFailPercent int `json:"disk_fail_percent,omitempty"`
}

type thresholds struct {
	backupWarn, backupFail, snapshotFail time.Duration
	diskWarnPercent, diskFailPercent     float64
	diskWarnBytes                        uint64
}

func (u *UpkeepConfig) thresholds() thresholds {
	var c UpkeepConfig
	if u != nil {
		c = *u
	}
	or := func(v, d int) int {
		if v > 0 {
			return v
		}
		return d
	}
	return thresholds{
		backupWarn:      time.Duration(or(c.BackupWarnMinutes, 10)) * time.Minute,
		backupFail:      time.Duration(or(c.BackupFailMinutes, 60)) * time.Minute,
		snapshotFail:    time.Duration(or(c.SnapshotFailHours, 36)) * time.Hour,
		diskWarnPercent: float64(or(c.DiskWarnPercent, 10)),
		diskFailPercent: float64(or(c.DiskFailPercent, 2)),
		diskWarnBytes:   uint64(or(c.DiskWarnGiB, 5)) << 30,
	}
}

func (u *UpkeepConfig) validate() error {
	if u == nil {
		return nil
	}
	for _, v := range []int{u.BackupWarnMinutes, u.BackupFailMinutes, u.SnapshotFailHours, u.DiskWarnPercent, u.DiskWarnGiB, u.DiskFailPercent} {
		if v < 0 {
			return errors.New("upkeep thresholds can't be negative")
		}
	}
	// Upper bounds keep every threshold well inside time.Duration and
	// meaningful: a week of unshipped data, a year without a snapshot.
	limits := []struct{ v, max int }{{u.BackupWarnMinutes, 7 * 24 * 60}, {u.BackupFailMinutes, 7 * 24 * 60}, {u.SnapshotFailHours, 365 * 24},
		{u.DiskWarnPercent, 99}, {u.DiskFailPercent, 99}, {u.DiskWarnGiB, 1 << 20}}
	for _, l := range limits {
		if l.v > l.max {
			return fmt.Errorf("an upkeep threshold is above its limit of %d", l.max)
		}
	}
	t := u.thresholds()
	if t.backupWarn >= t.backupFail || t.diskFailPercent >= t.diskWarnPercent || t.diskWarnPercent >= 100 {
		return errors.New("each upkeep warn threshold must come before its fail threshold")
	}
	return nil
}

// Upkeep intervals (docs/design/3.0/10-upkeep.md, What runs on its own).
const (
	hourly = time.Hour
	daily  = 24 * time.Hour
	weekly = 7 * daily
)

// taskSnapshot is the daily snapshot's task name; the start snapshot
// records itself under it.
const taskSnapshot = "backup snapshot"

// taskDrill is the weekly restore drill; a server's first one runs
// firstDrill after its first start.
const (
	taskDrill  = "restore drill"
	firstDrill = time.Hour
)

// taskDatabaseCheck is a database's integrity check. A signet's also
// validates its whole graph, which a save no longer does (#301), so it runs
// daily and at every server start.
const taskDatabaseCheck = "database check"

// taskBackup checks each stream's backup against the thresholds.
const taskBackup = "backup"

// adoptionRunDays is how long ended adoption runs are kept; each source's
// latest ended run stays whatever its age.
const adoptionRunDays = 90

// adoptionFailRuns is how many runs in a row a canon source fails before
// its signet's adoption-sources check warns (10-upkeep.md, thresholds).
const adoptionFailRuns = 3

// taskAdoptionSources is the per-signet check on canon sources.
const taskAdoptionSources = "adoption sources"

// observationDays is how long client observation rows are kept.
const observationDays = 90

// tasks is this build's upkeep. Embedding itself runs in its own worker
// (embedding.go), and adoption pulls in their own loop (adoption.go).
func (s *Server) tasks() []upkeep.Task {
	var out []upkeep.Task
	add := func(name, scope string, every time.Duration, heavy bool, run func(context.Context) *upkeep.Result) {
		out = append(out, upkeep.Task{Name: name, Scope: scope, Every: every, Heavy: heavy, Run: run})
	}
	type stream struct {
		name, path string
		ship       *backup.Shipper
		signet     bool
	}
	var streams []stream
	for _, g := range s.signets {
		g := g
		store, err := g.memory.Store()
		if err != nil {
			continue
		}
		db := store.DB()
		slug := g.config.Slug
		add("request keys", slug, daily, false, func(ctx context.Context) *upkeep.Result {
			n, err := db.PruneRequests(ctx, s.now().UTC().AddDate(0, 0, -signetdb.RequestKeyDays))
			if err != nil {
				return &upkeep.Result{State: serverdb.HealthWarn, Message: "old request keys could not be pruned"}
			}
			return &upkeep.Result{State: serverdb.HealthOK, Message: fmt.Sprintf("pruned %d request keys older than %d days", n, signetdb.RequestKeyDays)}
		})
		add("blob sweep", slug, weekly, false, func(ctx context.Context) *upkeep.Result {
			r, err := db.SweepBlobs(ctx)
			if err != nil {
				return &upkeep.Result{State: serverdb.HealthWarn, Message: "the blob sweep failed"}
			}
			return &upkeep.Result{State: serverdb.HealthOK, Message: fmt.Sprintf("marked %d, cleared %d, deleted %d blobs", r.Marked, r.Cleared, r.Deleted)}
		})
		add("search index", slug, daily, true, func(ctx context.Context) *upkeep.Result { return s.indexUpkeep(ctx, g) })
		add("droid", slug, hourly, false, func(ctx context.Context) *upkeep.Result { return s.droidUpkeep(ctx, g) })
		add("adoption runs", slug, daily, false, func(ctx context.Context) *upkeep.Result {
			n, err := store.PruneAdoptionRuns(s.now().UTC().AddDate(0, 0, -adoptionRunDays).UnixNano())
			if err != nil {
				return &upkeep.Result{State: serverdb.HealthWarn, Message: "old adoption runs could not be pruned"}
			}
			return &upkeep.Result{State: serverdb.HealthOK, Message: fmt.Sprintf("pruned %d adoption runs older than %d days, keeping each source's latest", n, adoptionRunDays)}
		})
		add(taskAdoptionSources, slug, time.Minute, false, func(context.Context) *upkeep.Result { return s.adoptionHealth(g, store) })
		add(taskDatabaseFiles, slug, time.Minute, false, func(ctx context.Context) *upkeep.Result { return s.filesHealth(ctx, slug) })
		add(taskLastWrite, slug, time.Minute, false, func(ctx context.Context) *upkeep.Result { return s.lastWriteHealth(ctx, g) })
		add(taskLeftover, slug, hourly, false, func(context.Context) *upkeep.Result { return s.leftoverHealth(slug) })
		path := g.config.Database
		add(taskDatabaseCheck, slug, daily, true, func(ctx context.Context) *upkeep.Result {
			if s.filesChanged(slug) {
				return filesSkip
			}
			c, err := memory.CheckDB(path)
			switch {
			case err != nil:
				return &upkeep.Result{State: serverdb.HealthFail, Message: "the database couldn't be checked"}
			case !c.OK():
				// The validation error can quote signet content, so the
				// message only counts it.
				invalid := 0
				if c.Validation != "" {
					invalid = 1
				}
				return &upkeep.Result{State: serverdb.HealthFail, Message: fmt.Sprintf("integrity errors: %d, foreign-key violations: %d, derived-state mismatches: %d, graph validation failures: %d; see mandalore signet check",
					len(c.Integrity), c.ForeignKeys, len(c.RecordState)+len(c.ItemIDs), invalid)}
			}
			return &upkeep.Result{State: serverdb.HealthOK, Message: "integrity, foreign keys, graph validation and derived state check clean"}
		})
		if g.ship != nil {
			streams = append(streams, stream{slug, path, g.ship, true})
		}
	}
	server := serverdb.HealthScopeServer
	add(taskDatabaseCheck, server, weekly, true, func(ctx context.Context) *upkeep.Result {
		n, err := integrityErrors(ctx, s.state.DB.Reader)
		switch {
		case err != nil:
			return &upkeep.Result{State: serverdb.HealthFail, Message: "server.db couldn't be checked"}
		case n > 0:
			return &upkeep.Result{State: serverdb.HealthFail, Message: fmt.Sprintf("server.db failed its integrity or foreign-key check (%d problems)", n)}
		}
		return &upkeep.Result{State: serverdb.HealthOK, Message: "server.db integrity and foreign keys check clean"}
	})
	add("observations", server, daily, false, func(ctx context.Context) *upkeep.Result {
		cutoff := s.now().UTC().AddDate(0, 0, -observationDays).Format(time.DateOnly)
		if _, err := s.state.DB.Writer.ExecContext(ctx, "DELETE FROM client_observations WHERE day < ?", cutoff); err != nil {
			return &upkeep.Result{State: serverdb.HealthWarn, Message: "old client observations could not be pruned"}
		}
		if err := s.observations.pruneDuties(ctx, s.state, s.now().AddDate(0, 0, -observationDays).UnixNano()); err != nil {
			return &upkeep.Result{State: serverdb.HealthWarn, Message: "old client observations could not be pruned"}
		}
		return &upkeep.Result{State: serverdb.HealthOK, Message: fmt.Sprintf("client observations older than %d days pruned", observationDays)}
	})
	if s.oauth != nil {
		add("oauth sweep", server, hourly, false, func(ctx context.Context) *upkeep.Result {
			// Every OAuth save prunes expired tokens, installations and
			// enrollments; the sweep saves only when something expired.
			saved, err := s.oauth.store.sweep()
			if err != nil {
				return &upkeep.Result{State: serverdb.HealthWarn, Message: "the OAuth sweep could not save"}
			}
			if !saved {
				return &upkeep.Result{State: serverdb.HealthOK, Message: "nothing had expired"}
			}
			return &upkeep.Result{State: serverdb.HealthOK, Message: "expired tokens and installations pruned"}
		})
	}
	add("disk space", server, hourly, false, func(context.Context) *upkeep.Result { return s.diskHealth() })
	add(taskDatabaseFiles, server, time.Minute, false, func(ctx context.Context) *upkeep.Result { return s.filesHealth(ctx, server) })
	add(taskLeftover, server, hourly, false, func(context.Context) *upkeep.Result { return s.leftoverHealth(roleServer, roleUpkeep) })
	add("embedder", server, time.Minute, false, func(ctx context.Context) *upkeep.Result {
		r := embedderHealth(s.embed.Status(), s.now(), s.embedBacklog(ctx), s.unembeddableCount())
		r.Message += s.gateHealth()
		return r
	})
	if s.serverShip != nil {
		streams = append(streams, stream{server, s.config.ServerDB(), s.serverShip, false})
	}
	for _, st := range streams {
		st := st
		add(taskSnapshot, st.name, daily, true, func(ctx context.Context) *upkeep.Result {
			// A new generation: its snapshot, then retention prunes old ones.
			if err := st.ship.Start(ctx); err != nil {
				return &upkeep.Result{State: serverdb.HealthFail, Message: "the daily snapshot failed; it retries within the hour"}
			}
			return &upkeep.Result{State: serverdb.HealthOK, Message: "daily snapshot taken; generations past retention pruned"}
		})
		add(taskDrill, st.name, weekly, true, func(ctx context.Context) *upkeep.Result {
			// Each destination's drill records its own health; this result
			// sums them up, and a failure retries within the hour.
			if s.filesChanged(st.name) {
				return filesSkip
			}
			failed := 0
			for _, d := range s.config.Backup.Destinations {
				if !backup.Drill(ctx, *s.config.Backup, s.keys, s.upkeep, d, st.name, st.path, st.signet, 0).OK {
					failed++
				}
			}
			if failed > 0 {
				return &upkeep.Result{State: serverdb.HealthFail, Message: fmt.Sprintf("%d of %d destinations failed the drill; see each backup drill check", failed, len(s.config.Backup.Destinations))}
			}
			return &upkeep.Result{State: serverdb.HealthOK, Message: "every destination passed the drill"}
		})
		add(taskBackup, st.name, time.Minute, false, func(ctx context.Context) *upkeep.Result { return s.backupHealth(ctx, st.name) })
	}
	return out
}

// checks lists every health check the server can now produce, by scope and
// name: its tasks, each stream's drill per destination, and the offline-key
// check. Rows for anything else (a removed signet, destination or backup
// section) are stale.
func (s *Server) checks(tasks []upkeep.Task) map[[2]string]bool {
	out := map[[2]string]bool{}
	for _, t := range tasks {
		out[[2]string{t.Scope, t.Name}] = true
		if t.Name == taskDrill {
			for _, d := range s.config.Backup.Destinations {
				out[[2]string{t.Scope, "backup drill " + d.Name}] = true
			}
		}
	}
	if s.config.Backup != nil {
		out[[2]string{serverdb.HealthScopeServer, "backup offline key"}] = true
	}
	return out
}

// dropStale deletes health and schedule rows no current check or task
// produces, so a configuration change can't leave a warning that nothing
// will ever clear.
func (s *Server) dropStale(ctx context.Context, tasks []upkeep.Task) error {
	// Backup bookkeeping for a stream or destination no longer configured:
	// it would keep a removed destination failing in receipts and status.
	var streams, dests []string
	if s.config.Backup != nil {
		for _, g := range s.signets {
			streams = append(streams, g.config.Slug)
		}
		streams = append(streams, serverdb.HealthScopeServer)
		for _, d := range s.config.Backup.Destinations {
			dests = append(dests, d.Name)
		}
	}
	streamList, _ := json.Marshal(append([]string{}, streams...))
	destList, _ := json.Marshal(append([]string{}, dests...))
	for _, q := range []string{
		"DELETE FROM backup_state WHERE stream NOT IN (SELECT value FROM json_each(?1)) OR destination NOT IN (SELECT value FROM json_each(?2))",
		"DELETE FROM backup_progress WHERE stream NOT IN (SELECT value FROM json_each(?1)) OR destination NOT IN (SELECT value FROM json_each(?2))",
		"DELETE FROM backup_streams WHERE stream NOT IN (SELECT value FROM json_each(?1))",
	} {
		if _, err := s.upkeep.DB.Writer.ExecContext(ctx, q, string(streamList), string(destList)); err != nil {
			return err
		}
	}
	keep := s.checks(tasks)
	rows, err := s.upkeep.Health(ctx)
	if err != nil {
		return err
	}
	for _, h := range rows {
		if !keep[[2]string{h.Scope, h.Check}] {
			if _, err := s.upkeep.DB.Writer.ExecContext(ctx, "DELETE FROM health WHERE signet_slug = ? AND check_name = ?", h.Scope, h.Check); err != nil {
				return err
			}
			continue
		}
		// 3.x's droid row counts a removed piece class and would show it
		// until the hourly droid next ran. It goes with its schedule row,
		// so the droid is due at once and rewrites it on the first tick.
		if h.Check == "droid" && signetdb.Is3xDroidHealth(h.Message) {
			for _, q := range []string{"DELETE FROM health WHERE signet_slug = ? AND check_name = ?", "DELETE FROM jobs_schedule WHERE signet_slug = ? AND task = ?"} {
				if _, err := s.upkeep.DB.Writer.ExecContext(ctx, q, h.Scope, h.Check); err != nil {
					return err
				}
			}
		}
	}
	scheduled, err := s.upkeep.DB.Reader.QueryContext(ctx, "SELECT task, signet_slug FROM jobs_schedule")
	if err != nil {
		return err
	}
	var stale [][2]string
	for scheduled.Next() {
		var task, scope string
		if err := scheduled.Scan(&task, &scope); err != nil {
			scheduled.Close()
			return err
		}
		if !keep[[2]string{scope, task}] {
			stale = append(stale, [2]string{scope, task})
		}
	}
	if err := errors.Join(scheduled.Err(), scheduled.Close()); err != nil {
		return err
	}
	for _, k := range stale {
		if _, err := s.upkeep.DB.Writer.ExecContext(ctx, "DELETE FROM jobs_schedule WHERE signet_slug = ? AND task = ?", k[0], k[1]); err != nil {
			return err
		}
	}
	return nil
}

// integrityErrors runs SQLite's integrity and foreign-key checks.
func integrityErrors(ctx context.Context, db *sql.DB) (int, error) {
	n := 0
	for _, q := range []string{"PRAGMA integrity_check", "PRAGMA foreign_key_check"} {
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var first any
			cols, _ := rows.Columns()
			vals := make([]any, len(cols))
			vals[0] = &first
			for i := 1; i < len(vals); i++ {
				vals[i] = new(any)
			}
			if err := rows.Scan(vals...); err != nil {
				rows.Close()
				return 0, err
			}
			if s, ok := first.(string); !ok || s != "ok" {
				n++
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// unshipped tracks, in memory, since when each stream's destination has had
// something unshipped. A restart starts a new generation, so it starts over.
type unshipped struct {
	mu    sync.Mutex
	since map[string]time.Time
}

// shipperOf is a stream's shipper: a signet's by slug, server.db's as
// "server"; nil without a backup.
func (s *Server) shipperOf(stream string) *backup.Shipper {
	if stream == serverdb.HealthScopeServer {
		return s.serverShip
	}
	for _, g := range s.signets {
		if g.config.Slug == stream {
			return g.ship
		}
	}
	return nil
}

// backupHealth checks a stream against the thresholds: something unshipped
// for backupWarn warns and for backupFail fails, and no shipped snapshot for
// snapshotFail fails.
func (s *Server) backupHealth(ctx context.Context, stream string) *upkeep.Result {
	t := s.config.Upkeep.thresholds()
	now := s.now()
	rows, err := s.upkeep.DB.Reader.QueryContext(ctx, "SELECT destination, state, coalesce(last_snapshot_at, 0) FROM backup_state WHERE stream = ? ORDER BY destination", stream)
	if err != nil {
		return &upkeep.Result{State: serverdb.HealthFail, Message: "backup state unreadable"}
	}
	defer rows.Close()
	// A WAL or shared-memory file that changed under the server, or another
	// file at the database's path, stops the shipper, so the backup can't be
	// current (#451). A database file deleted or moved doesn't: the backup
	// keeps shipping, and this check is how the owner sees it current before
	// a restore.
	if file, stopped := s.backupStopped(stream); stopped {
		return &upkeep.Result{State: serverdb.HealthFail, Message: backupStoppedMessage(file)}
	}
	worst := &upkeep.Result{State: serverdb.HealthOK, Message: "every destination is current"}
	set := func(state, msg string) {
		if state == serverdb.HealthFail || worst.State == serverdb.HealthOK {
			worst = &upkeep.Result{State: state, Message: msg}
		}
	}
	seen, configured := map[string]bool{}, map[string]bool{}
	for _, d := range s.config.Backup.Destinations {
		configured[d.Name] = true
	}
	s.pending.mu.Lock()
	defer s.pending.mu.Unlock()
	if s.pending.since == nil {
		s.pending.since = map[string]time.Time{}
	}
	for rows.Next() {
		var dest, state string
		var snap int64
		if err := rows.Scan(&dest, &state, &snap); err != nil {
			return &upkeep.Result{State: serverdb.HealthFail, Message: "backup state unreadable"}
		}
		if !configured[dest] {
			continue // a destination since removed from the configuration
		}
		seen[dest] = true
		k := stream + "\x00" + dest
		if state == "shipped" {
			delete(s.pending.since, k)
		} else if _, ok := s.pending.since[k]; !ok {
			s.pending.since[k] = now
		}
		if since, ok := s.pending.since[k]; ok {
			msg := fmt.Sprintf("backup to %s %s for %s", dest, state, now.Sub(since).Round(time.Minute))
			// The destination's latest failure, by class: never its text.
			if ship := s.shipperOf(stream); ship != nil {
				if f, failing := ship.Failing(dest); failing {
					msg += ": " + f.Failure.Summary()
				}
			}
			switch age := now.Sub(since); {
			case age >= t.backupFail:
				set(serverdb.HealthFail, msg)
			case age >= t.backupWarn:
				set(serverdb.HealthWarn, msg)
			}
		}
		last := s.started
		if snap > 0 {
			last = time.Unix(0, snap)
		}
		if now.Sub(last) >= t.snapshotFail {
			set(serverdb.HealthFail, fmt.Sprintf("no snapshot shipped to %s for %s", dest, now.Sub(last).Round(time.Hour)))
		}
	}
	if err := rows.Err(); err != nil {
		return &upkeep.Result{State: serverdb.HealthFail, Message: "backup state unreadable"}
	}
	for _, d := range s.config.Backup.Destinations {
		if !seen[d.Name] && now.Sub(s.started) >= t.backupWarn {
			set(serverdb.HealthWarn, fmt.Sprintf("nothing shipped to %s yet", d.Name))
		}
	}
	return worst
}

// statfs reports a directory's free and total bytes; tests replace it.
var statfs = func(dir string) (free, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), uint64(st.Blocks) * uint64(st.Bsize), nil
}

// diskHealth checks free space where the server writes: state_dir, each
// signet's folder and the backup spool. Messages name the role, never a
// path.
func (s *Server) diskHealth() *upkeep.Result {
	t := s.config.Upkeep.thresholds()
	places := []struct{ role, dir string }{{"state_dir", s.config.StateDir}}
	for _, sc := range s.config.Signets {
		places = append(places, struct{ role, dir string }{"signet " + sc.Slug, filepath.Dir(sc.Database)})
	}
	if s.config.Backup != nil {
		places = append(places, struct{ role, dir string }{"backup spool", s.config.Backup.SpoolDir})
	}
	worst := &upkeep.Result{State: serverdb.HealthOK, Message: "free space above the thresholds everywhere"}
	for _, p := range places {
		free, total, err := statfs(p.dir)
		if err != nil || total == 0 {
			return &upkeep.Result{State: serverdb.HealthFail, Message: "free space unreadable for " + p.role}
		}
		percent := float64(free) * 100 / float64(total)
		msg := fmt.Sprintf("%s has %.0f%% (%d GiB) free", p.role, percent, free>>30)
		switch {
		case percent < t.diskFailPercent:
			return &upkeep.Result{State: serverdb.HealthFail, Message: msg}
		case percent < t.diskWarnPercent || free < t.diskWarnBytes:
			if worst.State == serverdb.HealthOK {
				worst = &upkeep.Result{State: serverdb.HealthWarn, Message: msg}
			}
		}
	}
	return worst
}

// droidUpkeep runs the droid's queue for one signet (11-droid.md): lapsed
// leases back to the queue (or failed after the third), proposals whose
// target changed lapsed, tidy queued where a bounty has new records. It
// warns while a job failed in the last week.
func (s *Server) droidUpkeep(ctx context.Context, g *signet) *upkeep.Result {
	now := s.now()
	// The scan only reads, so it runs outside the signet's lock; the
	// queue's writes take it, one writer at a time with the tool calls.
	g.triggersMu.Lock()
	defer g.triggersMu.Unlock()
	if err := g.triggers.Scan(g.memory); err != nil {
		return &upkeep.Result{State: serverdb.HealthWarn, Message: "new writes could not be scanned for droid jobs"}
	}
	// The one-time step (#415): proposals still open from before 3.4 are
	// applied or lapse, one transaction each, each under the signet's
	// lock and releasing it between them, so tool writes wait for one
	// proposal, not the whole step. With none open it is one count query.
	// A proposal that fails doesn't stop the others, and jobs are still
	// queued; one that fails droid.MaxStepAttempts times lapses (#415
	// code review round 1, M2).
	if g.stepAttempts == nil {
		g.stepAttempts = map[string]int{}
	}
	step, stepErr := droid.ApplyOpenUnder(g.memory, now, &g.mu, g.stepAttempts)
	if step.Applied > 0 || step.Lapsed > 0 {
		g.wrote()
	}
	if stepErr != nil {
		s.log.Printf("droid %s: the one-time step for proposals from before 3.4: %v", g.config.Slug, stepErr)
	}
	queued, res := func() (droid.Queued, *upkeep.Result) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if err := droid.Expire(g.memory, now); err != nil {
			return nil, &upkeep.Result{State: serverdb.HealthWarn, Message: "the droid's queue could not be checked"}
		}
		// The queue's time is read after the scan, under the lock tool
		// writes take, so every write it scanned is older than the jobs
		// it queues, and a done job spends it (#413 self-review L2).
		queued, err := g.triggers.Queue(g.memory, s.config.Droid.limits(), s.now())
		if err != nil {
			return nil, &upkeep.Result{State: serverdb.HealthWarn, Message: "droid jobs could not be queued"}
		}
		return queued, nil
	}()
	if res != nil {
		return res
	}
	// Link jobs build their inputs with no server lock, so prompt lookups
	// and every other tool go on meanwhile (#407); a stopping server ends
	// the build.
	links, err := g.queueLinks(ctx, false)
	if err != nil {
		return &upkeep.Result{State: serverdb.HealthWarn, Message: "link jobs could not be queued"}
	}
	fresh := links
	for _, n := range queued {
		fresh += n
	}
	b, err := droid.Queue(g.memory, now)
	if err != nil {
		return &upkeep.Result{State: serverdb.HealthWarn, Message: "the droid's queue could not be read"}
	}
	open := ""
	if b.Open > 0 {
		// Only until the one-time step has run (#415).
		open = fmt.Sprintf(", %d proposals open", b.Open)
	}
	msg := fmt.Sprintf("%d jobs queued (%d new), %d leased%s, %d attachment pieces unlabelled, %d chain-code pieces unlabelled",
		b.Queued, fresh, b.Leased, open, b.UnlabelledByClass["attachment"], b.UnlabelledByClass["chaincode"])
	if b.LinkHeldBack > 0 {
		msg += fmt.Sprintf(", %d records held back from link jobs after two failed jobs", b.LinkHeldBack)
	}
	switch {
	case stepErr != nil:
		return &upkeep.Result{State: serverdb.HealthWarn, Message: fmt.Sprintf("%d proposals from before 3.4 failed to apply and stay open, to be tried again at the next upkeep; %d lapsed after %d failed attempts; the server log has the errors; %s",
			step.Failed, step.GaveUp, droid.MaxStepAttempts, msg)}
	case b.Failed > 0:
		return &upkeep.Result{State: serverdb.HealthWarn, Message: fmt.Sprintf("%d droid jobs failed this week (not reported in three leases, or released on the third); %s", b.Failed, msg)}
	case b.Unclaimed > 0 && s.hasDroid():
		return &upkeep.Result{State: serverdb.HealthWarn, Message: fmt.Sprintf("%d droid jobs unclaimed for 3 days: is a droid installation running?; %s", b.Unclaimed, msg)}
	}
	return &upkeep.Result{State: serverdb.HealthOK, Message: msg}
}

// hasDroid reports whether any installation is marked as the droid: until
// one is, queued jobs waiting is expected, not a fault.
func (s *Server) hasDroid() bool {
	for _, c := range s.config.TestClients {
		if c.Role == RoleDroid {
			return true
		}
	}
	var n int
	if s.state.DB.Reader.QueryRowContext(bg, "SELECT count(*) FROM installations WHERE role = 'droid'").Scan(&n) != nil {
		return true // can't tell: say so, as a fault would
	}
	return n > 0
}

// adoptionHealth warns while any canon source the server pulls has failed
// its last adoptionFailRuns runs. The message counts them and names no
// source or content; which sources and their codes go to the log, once
// each time the set changes, and to signet_status's adoption_sources.
func (s *Server) adoptionHealth(g *signet, store *memory.Store) *upkeep.Result {
	failing, err := store.FailingCanonSources(adoptionFailRuns)
	if err != nil {
		s.log.Printf("adoption %s: cannot read adoption runs for health: %v", g.config.Slug, err)
		return &upkeep.Result{State: serverdb.HealthWarn, Message: "adoption runs couldn't be read"}
	}
	var ids, detail []string
	for _, f := range failing {
		ids = append(ids, f.SourceID)
		detail = append(detail, f.SourceID+" ("+strings.Join(f.Codes, ", ")+")")
	}
	// Logged when the set of sources changes, not at each new failure.
	// Only this task reads and writes failingLogged, and a task never
	// overlaps itself.
	if now := strings.Join(ids, " "); now != g.failingLogged {
		if now != "" {
			s.log.Printf("adoption %s: canon sources failing their last %d runs: %s", g.config.Slug, adoptionFailRuns, strings.Join(detail, "; "))
		} else {
			s.log.Printf("adoption %s: no canon source is failing now", g.config.Slug)
		}
		g.failingLogged = now
	}
	if n := len(failing); n > 0 {
		what := fmt.Sprintf("%d canon sources failed their", n)
		if n == 1 {
			what = "1 canon source failed its"
		}
		return &upkeep.Result{State: serverdb.HealthWarn, Message: fmt.Sprintf("%s last %d runs; signet_status lists each source's last run", what, adoptionFailRuns)}
	}
	return &upkeep.Result{State: serverdb.HealthOK, Message: fmt.Sprintf("no canon source has failed its last %d runs", adoptionFailRuns)}
}

// backupStoppedMessage is the backup check's message once the shipper
// refuses the database's files, naming the file that stopped it.
func backupStoppedMessage(file string) string {
	cause := "the server can no longer check that the database's files are its own"
	switch file {
	case sqlstore.FileDatabase:
		cause = "another file is, or was, at the database file's path"
	case sqlstore.FileWAL, sqlstore.FileSHM:
		cause = "the database's " + file + " changed under the server"
	}
	return "the backup isn't current and has stopped: " + cause + "; see the database files check"
}
