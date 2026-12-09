// Package upkeep runs the server's mechanical upkeep on a schedule kept in
// its operational state (docs/design/3.0/10-upkeep.md): backup snapshots,
// restore drills, database checks, sweeps and health checks. A task that
// overlaps itself is skipped, not doubled; heavy tasks run one at a time and
// wait for tool calls to finish before they start.
package upkeep

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/acoz-labs/mandalore/internal/serverdb"
)

// Result is a task's health. A nil result leaves the task's health as it is
// (a task such as the drill records its own).
type Result struct {
	State, Message string
}

// Task is one scheduled job for one scope: a signet slug, or
// serverdb.HealthScopeServer.
type Task struct {
	Name  string
	Scope string
	Every time.Duration
	// Heavy tasks run one at a time and wait for tool calls to finish.
	Heavy bool
	Run   func(ctx context.Context) *Result
}

// Scheduler runs Tasks when jobs_schedule says they are due. A task with no
// row is due at once, so each runs at the first start.
type Scheduler struct {
	State *serverdb.Store
	Tasks []Task
	// Idle reports whether no tool call is in flight; nil means always idle.
	Idle func() bool
	// MaxYield bounds how long a heavy task waits for Idle; 0 takes 5 minutes.
	MaxYield time.Duration
	Now      func() time.Time
	Logf     func(format string, args ...any)
	// Tick is how often Due is called (Run sets it). A task is due once
	// its next run is within half a tick, so a check that wakes a little
	// sooner after its tick than the one before doesn't skip a run
	// (#425). Zero, for a direct Due, allows no slack.
	Tick time.Duration

	mu      sync.Mutex
	running map[string]bool
	heavy   sync.Mutex
	wg      sync.WaitGroup
}

const defaultMaxYield = 5 * time.Minute

// RetryFailed is how soon a task that failed runs again, when its interval
// is longer.
const RetryFailed = time.Hour

func key(t Task) string { return t.Name + "\x00" + t.Scope }

func (s *Scheduler) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Scheduler) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

// Run checks for due tasks every tick until ctx ends, then waits for the
// tasks it started.
func (s *Scheduler) Run(ctx context.Context, tick time.Duration) {
	s.Tick = tick
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		s.Due(ctx)
		select {
		case <-ctx.Done():
			s.Wait()
			return
		case <-t.C:
		}
	}
}

// Due starts every due task that isn't already running and returns without
// waiting for them. A task is due when its next run is within half a tick
// of now; each one started is next due Every after now, so a task with
// the tick's interval runs on every tick (#425: scheduled from its start,
// a few milliseconds after the tick, it waited for the tick after next).
func (s *Scheduler) Due(ctx context.Context) {
	now := s.now()
	slack := s.Tick / 2
	for _, t := range s.Tasks {
		next, err := s.nextRun(ctx, t)
		if err != nil {
			s.logf("upkeep: cannot read the schedule")
			return
		}
		if next > now.Add(slack).UnixNano() {
			continue
		}
		s.mu.Lock()
		if s.running == nil {
			s.running = map[string]bool{}
		}
		if s.running[key(t)] {
			s.mu.Unlock()
			continue // overlapping itself: skipped, not doubled
		}
		s.running[key(t)] = true
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.running, key(t))
				s.mu.Unlock()
			}()
			s.run(ctx, t, now)
		}()
	}
}

// Wait returns once every task Due started has finished.
func (s *Scheduler) Wait() { s.wg.Wait() }

// run runs a task found due at the check at due, and schedules it Every
// after that check.
func (s *Scheduler) run(ctx context.Context, t Task, due time.Time) {
	if t.Heavy {
		s.heavy.Lock()
		defer s.heavy.Unlock()
		s.yield(ctx)
	}
	if ctx.Err() != nil {
		return
	}
	r := s.call(ctx, t)
	if ctx.Err() != nil {
		return // stopped mid-task: it runs again at the next start
	}
	if r != nil {
		if err := s.State.SetHealth(ctx, t.Scope, t.Name, r.State, r.Message, s.now().UnixNano()); err != nil {
			s.logf("upkeep: cannot record %s health for %s", t.Name, t.Scope)
		}
	}
	next := due.Add(t.Every)
	if r != nil && r.State == serverdb.HealthFail && t.Every > RetryFailed {
		// A failure retries within the hour, not at the next day or week.
		next = due.Add(RetryFailed)
	}
	if err := schedule(ctx, s.State, t.Name, t.Scope, next); err != nil {
		s.logf("upkeep: cannot schedule %s for %s", t.Name, t.Scope)
	}
}

// call runs a task, turning a panic into a failure: upkeep fails open, so a
// task's bug never stops the server.
func (s *Scheduler) call(ctx context.Context, t Task) (r *Result) {
	defer func() {
		if recover() != nil {
			s.logf("upkeep: %s for %s panicked", t.Name, t.Scope)
			r = &Result{State: serverdb.HealthFail, Message: "the task stopped on an internal error"}
		}
	}()
	return t.Run(ctx)
}

// yield waits, up to MaxYield, until no tool call is in flight.
func (s *Scheduler) yield(ctx context.Context) {
	if s.Idle == nil {
		return
	}
	limit := s.MaxYield
	if limit == 0 {
		limit = defaultMaxYield
	}
	deadline := s.now().Add(limit)
	for !s.Idle() && s.now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Ran records that a task ran at the given time outside the scheduler, as
// the backup's start snapshot is that day's snapshot.
func (s *Scheduler) Ran(ctx context.Context, name, scope string, every time.Duration, at time.Time) error {
	return schedule(ctx, s.State, name, scope, at.Add(every))
}

// DueNow makes a task due at once, whatever its schedule said, as a
// signet's whole-graph check runs at every server start.
func (s *Scheduler) DueNow(ctx context.Context, name, scope string) error {
	return schedule(ctx, s.State, name, scope, s.now())
}

// First schedules a task's first run at the given time, unless it already
// has one, as a drill waits for something to have shipped.
func (s *Scheduler) First(ctx context.Context, name, scope string, at time.Time) error {
	_, err := s.State.DB.Writer.ExecContext(ctx, `INSERT INTO jobs_schedule (task, signet_slug, next_run_at) VALUES (?, ?, ?)
		ON CONFLICT (task, signet_slug) DO NOTHING`, name, scope, at.UnixNano())
	return err
}

func schedule(ctx context.Context, state *serverdb.Store, name, scope string, next time.Time) error {
	_, err := state.DB.Writer.ExecContext(ctx, `INSERT INTO jobs_schedule (task, signet_slug, next_run_at) VALUES (?, ?, ?)
		ON CONFLICT (task, signet_slug) DO UPDATE SET next_run_at = excluded.next_run_at`, name, scope, next.UnixNano())
	return err
}

func (s *Scheduler) nextRun(ctx context.Context, t Task) (int64, error) {
	var next int64
	err := s.State.DB.Reader.QueryRowContext(ctx, "SELECT next_run_at FROM jobs_schedule WHERE task = ? AND signet_slug = ?", t.Name, t.Scope).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return next, err
}
