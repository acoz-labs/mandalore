package upkeep

import (
	"context"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/serverdb"
)

func newState(t *testing.T) *serverdb.Store {
	t.Helper()
	s, err := serverdb.Create(context.Background(), filepath.Join(t.TempDir(), "upkeep.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// A task runs at the first pass, not again until its interval has passed,
// and records its health; the schedule outlives the scheduler.
func TestTasksRunWhenDue(t *testing.T) {
	ctx := context.Background()
	state := newState(t)
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	var runs atomic.Int32
	task := Task{Name: "request keys", Scope: "a", Every: 24 * time.Hour, Run: func(context.Context) *Result {
		runs.Add(1)
		return &Result{State: serverdb.HealthOK, Message: "pruned"}
	}}
	s := &Scheduler{State: state, Tasks: []Task{task}, Now: c.now}
	s.Due(ctx)
	s.Wait()
	c.advance(23 * time.Hour)
	s.Due(ctx)
	s.Wait()
	if runs.Load() != 1 {
		t.Fatalf("ran %d times within its interval", runs.Load())
	}
	// A new scheduler (a restart) reads the same schedule.
	s = &Scheduler{State: state, Tasks: []Task{task}, Now: c.now}
	c.advance(2 * time.Hour)
	s.Due(ctx)
	s.Wait()
	if runs.Load() != 2 {
		t.Fatalf("ran %d times once due", runs.Load())
	}
	h, err := state.Health(ctx)
	if err != nil || len(h) != 1 || h[0].Scope != "a" || h[0].Check != "request keys" || h[0].State != serverdb.HealthOK || h[0].LastOK == nil {
		t.Fatalf("health %+v: %v", h, err)
	}
}

// A task still running when it is due again is skipped, not doubled.
func TestOverlappingRunIsSkipped(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	release, entered := make(chan struct{}), make(chan struct{}, 4)
	var runs atomic.Int32
	s := &Scheduler{State: newState(t), Now: c.now, Tasks: []Task{{Name: "slow", Scope: "server", Every: time.Minute, Run: func(context.Context) *Result {
		runs.Add(1)
		entered <- struct{}{}
		<-release
		return nil
	}}}}
	s.Due(ctx)
	<-entered
	c.advance(time.Hour)
	s.Due(ctx)
	close(release)
	s.Wait()
	if runs.Load() != 1 {
		t.Fatalf("an overlapping run started: %d runs", runs.Load())
	}
}

// Heavy tasks run one at a time, and each waits for tool calls to finish.
// No sleeps: the tool call ends once the scheduler has polled Idle while it
// was busy, and the tasks release one by one.
func TestHeavyTasksRunOneAtATimeAfterToolCalls(t *testing.T) {
	ctx := context.Background()
	var busy atomic.Bool
	busy.Store(true)
	var polls, inside, most atomic.Int32
	release := make(chan struct{})
	heavy := func(context.Context) *Result {
		if busy.Load() {
			t.Error("a heavy task started during a tool call")
		}
		n := inside.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		<-release
		inside.Add(-1)
		return nil
	}
	s := &Scheduler{State: newState(t), Idle: func() bool { polls.Add(1); return !busy.Load() }, Tasks: []Task{
		{Name: "backup snapshot", Scope: "a", Every: time.Hour, Heavy: true, Run: heavy},
		{Name: "restore drill", Scope: "a", Every: time.Hour, Heavy: true, Run: heavy},
		{Name: "database check", Scope: "a", Every: time.Hour, Heavy: true, Run: heavy},
	}}
	s.Due(ctx)
	for polls.Load() < 3 {
		runtime.Gosched()
	}
	if inside.Load() != 0 {
		t.Fatal("a heavy task ran while a tool call was in flight")
	}
	busy.Store(false)
	for range 3 {
		release <- struct{}{}
	}
	s.Wait()
	if most.Load() != 1 {
		t.Fatalf("%d heavy tasks ran at once", most.Load())
	}
}

// A heavy task waits for tool calls at most MaxYield.
func TestHeavyTaskYieldIsBounded(t *testing.T) {
	var ran atomic.Bool
	s := &Scheduler{State: newState(t), Idle: func() bool { return false }, MaxYield: 100 * time.Millisecond, Tasks: []Task{
		{Name: "backup snapshot", Scope: "a", Every: time.Hour, Heavy: true, Run: func(context.Context) *Result { ran.Store(true); return nil }},
	}}
	s.Due(context.Background())
	s.Wait()
	if !ran.Load() {
		t.Fatal("the heavy task never ran")
	}
}

// A task stopped by the server's shutdown isn't rescheduled, so it runs at
// the next start.
func TestStoppedTaskRunsAgainAtStart(t *testing.T) {
	state := newState(t)
	ctx, cancel := context.WithCancel(context.Background())
	s := &Scheduler{State: state, Tasks: []Task{{Name: "backup snapshot", Scope: "a", Every: time.Hour, Run: func(ctx context.Context) *Result {
		cancel()
		return &Result{State: serverdb.HealthFail, Message: "stopped"}
	}}}}
	s.Due(ctx)
	s.Wait()
	next, err := s.nextRun(context.Background(), s.Tasks[0])
	if err != nil || next != 0 {
		t.Fatalf("a stopped task was rescheduled: %d %v", next, err)
	}
	if h, _ := state.Health(context.Background()); len(h) != 0 {
		t.Fatalf("a stopped task recorded health %+v", h)
	}
}

// A failed task retries within the hour, not at its next day or week; an
// ok one waits its interval.
func TestFailedTaskRetriesWithinTheHour(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	state := "fail"
	task := Task{Name: "backup snapshot", Scope: "a", Every: 24 * time.Hour, Run: func(context.Context) *Result { return &Result{State: state, Message: "x"} }}
	s := &Scheduler{State: newState(t), Tasks: []Task{task}, Now: c.now}
	s.Due(ctx)
	s.Wait()
	if next, _ := s.nextRun(ctx, task); next != c.now().Add(RetryFailed).UnixNano() {
		t.Fatalf("a failure was rescheduled at %d", next)
	}
	state = serverdb.HealthOK
	c.advance(RetryFailed)
	s.Due(ctx)
	s.Wait()
	if next, _ := s.nextRun(ctx, task); next != c.now().Add(24*time.Hour).UnixNano() {
		t.Fatalf("a success was rescheduled at %d", next)
	}
}

// A task that panics fails its check and leaves the server running.
func TestPanickingTaskFails(t *testing.T) {
	state := newState(t)
	s := &Scheduler{State: state, Tasks: []Task{{Name: "blob sweep", Scope: "a", Every: time.Hour, Run: func(context.Context) *Result { panic("synthetic") }}}}
	s.Due(context.Background())
	s.Wait()
	h, err := state.Health(context.Background())
	if err != nil || len(h) != 1 || h[0].State != serverdb.HealthFail {
		t.Fatalf("health %+v: %v", h, err)
	}
}

// ticks drives a scheduler as Run does, one Due a tick, each check waking
// delay(k) after its tick, and returns when each run of the named task
// was found due.
func ticks(t *testing.T, s *Scheduler, c *clock, start time.Time, n int, delay func(k int) time.Duration) {
	t.Helper()
	for k := range n {
		c.mu.Lock()
		c.t = start.Add(time.Duration(k)*s.Tick + delay(k))
		c.mu.Unlock()
		s.Due(context.Background())
		s.Wait()
	}
}

// A minute task runs on every minute tick, whichever way the checks'
// wake-up delays move (#425 plan review H1): a check that wakes sooner
// after its tick than the one before used to find it just short of due.
func TestMinuteTaskRunsEveryTick(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	for name, delay := range map[string]func(int) time.Duration{
		"sooner each tick": func(k int) time.Duration { return time.Duration(5000-k) * time.Millisecond },
		"later each tick":  func(k int) time.Duration { return time.Duration(k) * time.Millisecond },
		"alternating":      func(k int) time.Duration { return time.Duration(k%2) * 3 * time.Second },
		"random to 20 s": func(k int) time.Duration {
			return time.Duration((k*7919)%20_000) * time.Millisecond
		},
	} {
		c := &clock{t: start}
		var runs atomic.Int32
		s := &Scheduler{State: newState(t), Now: c.now, Tick: time.Minute, Tasks: []Task{{Name: "minute task", Scope: "a", Every: time.Minute,
			Run: func(context.Context) *Result { runs.Add(1); return nil }}}}
		ticks(t, s, c, start, 1000, delay)
		if runs.Load() != 1000 {
			t.Errorf("%s: ran %d times in 1,000 ticks", name, runs.Load())
		}
	}
}

// Work that a minute task takes up 30 s after an event is done within
// 100 s of the event (#425 acceptance 7, which bounded the text of a
// drawing 4.0 removed): the next run of the task after the 30 s does it.
// Simulated over 1,000 ticks with checks waking up to 5 s late (real
// checks wake within milliseconds), events at every second of the minute.
func TestSettledWorkBoundHolds(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	c := &clock{t: start}
	var mu sync.Mutex
	var ranAt []time.Time
	s := &Scheduler{State: newState(t), Now: c.now, Tick: time.Minute, Tasks: []Task{{Name: "minute task", Scope: "a", Every: time.Minute,
		Run: func(context.Context) *Result { mu.Lock(); ranAt = append(ranAt, c.now()); mu.Unlock(); return nil }}}}
	ticks(t, s, c, start, 1000, func(k int) time.Duration { return time.Duration((k*7919)%5_000) * time.Millisecond })
	const settle, bound = 30 * time.Second, 100 * time.Second
	worst := time.Duration(0)
	for e := start.Add(time.Minute); e.Before(start.Add(900 * time.Minute)); e = e.Add(time.Second) {
		i := 0
		for i < len(ranAt) && ranAt[i].Before(e.Add(settle)) {
			i++
		}
		worst = max(worst, ranAt[i].Sub(e))
	}
	// 30 s settle, up to a minute to the next tick, up to 5 s late.
	if worst > settle+time.Minute+5*time.Second || worst >= bound {
		t.Fatalf("an edit waited %v to be built; the bound is %v", worst, bound)
	}
	t.Logf("the longest wait for an edit's text: %v", worst)
}

// A minute task slower than a minute is never run twice at once, runs
// again at the first tick after it ends, and the other tasks keep their
// schedule meanwhile (#425 plan review L5).
func TestSlowTaskKeepsOthersOnTime(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	c := &clock{t: start}
	release := make(chan struct{})
	var slow, fast atomic.Int32
	s := &Scheduler{State: newState(t), Now: c.now, Tick: time.Minute, Tasks: []Task{
		{Name: "slow", Scope: "a", Every: time.Minute, Run: func(context.Context) *Result {
			if slow.Add(1) == 1 {
				<-release
			}
			return nil
		}},
		{Name: "fast", Scope: "a", Every: time.Minute, Run: func(context.Context) *Result { fast.Add(1); return nil }},
	}}
	for k := range 3 {
		c.mu.Lock()
		c.t = start.Add(time.Duration(k) * time.Minute)
		c.mu.Unlock()
		s.Due(context.Background())
		// Until the fast run has finished, its schedule written.
		for deadline := time.Now().Add(10 * time.Second); ; runtime.Gosched() {
			s.mu.Lock()
			busy := s.running[key(s.Tasks[1])]
			s.mu.Unlock()
			if fast.Load() == int32(k+1) && !busy {
				break
			}
			if time.Now().After(deadline) {
				close(release)
				t.Fatalf("tick %d: fast ran %d times", k, fast.Load())
			}
		}
	}
	if slow.Load() != 1 {
		t.Fatalf("the slow task started %d times while running", slow.Load())
	}
	close(release)
	s.Wait()
	c.mu.Lock()
	c.t = start.Add(3 * time.Minute)
	c.mu.Unlock()
	s.Due(context.Background())
	s.Wait()
	if slow.Load() != 2 || fast.Load() != 4 {
		t.Fatalf("after the slow run: slow %d, fast %d", slow.Load(), fast.Load())
	}
}
