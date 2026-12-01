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
