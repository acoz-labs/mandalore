package adoption

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// Local is a source's settings that stay on this server (the configuration's
// adoption section): never in a signet or an export.
type Local struct {
	Root           string
	HTTPSTokenEnv  string
	HTTPSTokenUser string
	// SSHKeyFile and SSHKnownHosts are an SSH locator's deploy key and
	// known-hosts file.
	SSHKeyFile    string
	SSHKnownHosts string
	// Protected are the directories no SSH file may resolve into: every
	// signet's folder, the state directory and every adoption root.
	Protected []string
}

// Pull is what an adapter is given: the source's portable settings and its
// local ones.
type Pull struct {
	Source memory.AdoptionSource
	Local  Local
}

// Pin is what an adapter read: a commit, or a folder's digest.
type Pin struct{ Algorithm, Value string }

// Adapter reads a source and emits its items in batches. It reads only
// what the source's settings name, runs nothing from the source, and stops
// when ctx ends. emit stages a batch: items, and how many entries the
// adapter passed over.
type Adapter interface {
	Read(ctx context.Context, p Pull, emit func(items []Item, skipped int) error) (Pin, error)
}

// Adapter errors, by the generic code a run records.
var (
	// ErrUnavailable: the source can't be read now (missing, unreachable,
	// refused credentials). source.unavailable.
	ErrUnavailable = errors.New("the adoption source is unavailable")
	// ErrChanged: the source isn't what its settings pin, or holds what
	// the adapter refuses whole (a symlink in a folder). source.changed.
	ErrChanged = errors.New("the adoption source changed or holds refused content")
	// ErrBusy: the source has a run in progress, refused at once.
	ErrBusy = errors.New("the adoption source has a run in progress")
)

// MaxConcurrentPulls is how many sources pull at once, server-wide.
const MaxConcurrentPulls = 4

// Manager runs one signet's scheduled pulls: canon sources every
// CanonEvery, a legacy source once at its pin and again after its settings
// change, and a legacy source whose last full replace isn't done again
// every CanonEvery until one is. One run at a time per source; at most
// cap(Slots) pulls at once across every signet sharing Slots; each pull
// under the pull deadline, holding the signet's writer only to commit.
type Manager struct {
	Runner     *Runner
	Store      *memory.Store
	Adapters   map[string]Adapter
	Local      func(sourceID string) Local
	Slots      chan struct{}
	CanonEvery time.Duration
	Log        *log.Logger

	wg     sync.WaitGroup
	mu     sync.Mutex
	queued map[string]bool
}

// due says whether a source should pull now.
func (m *Manager) due(row memory.AdoptionScheduleRow, now time.Time) bool {
	if _, ok := m.Adapters[row.Source.Adapter]; !ok {
		return false
	}
	ns := now.UnixNano()
	stale := row.LastStarted == 0 || ns-row.LastStarted >= int64(m.CanonEvery)
	if row.Source.Mode == "canon" {
		return stale
	}
	// Legacy: synced at its current settings once a done full replace
	// began after they last changed, so a repin during a run reruns. A
	// change the run made itself (a legacy folder's first pin, recorded
	// by its commit) counts as synced once that run is done.
	if row.LastDone != 0 && (row.LastDoneStarted >= row.ChangedAt || row.ChangedByRun && row.LastDone >= row.ChangedAt) {
		return false
	}
	return row.LastStarted < row.ChangedAt || stale
}

// Tick fails expired runs, then starts a pull for every due source not
// already queued or running, and returns without waiting for them. A
// queued pull takes a slot before its source's run lock, so a source
// waiting for a slot isn't locked against a push or a manual sync. Wait
// waits.
func (m *Manager) Tick(ctx context.Context) {
	if err := m.Runner.Sweep(ctx); err != nil {
		m.Log.Printf("adoption: cannot sweep expired runs: %v", err)
	}
	rows, err := m.Store.AdoptionSchedule()
	if err != nil {
		m.Log.Printf("adoption: cannot read the schedule: %v", err)
		return
	}
	now := m.Runner.Now()
	for _, row := range rows {
		id := row.Source.ID
		if _, pulled := m.Adapters[row.Source.Adapter]; !pulled {
			// A push source has no pull, but a commit of its left part way
			// (a client gone mid-request) is finished here.
			m.finishPending(ctx, id)
			continue
		}
		if !m.due(row, now) || !m.queue(id) {
			continue
		}
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer m.dequeue(id)
			select {
			case m.Slots <- struct{}{}:
				defer func() { <-m.Slots }()
			case <-ctx.Done():
				return
			}
			unlock, ok := m.Runner.TryLock(id)
			if !ok {
				return // a push or a manual sync has it
			}
			defer unlock()
			if _, err := m.pull(ctx, id); err != nil && !errors.Is(err, context.Canceled) {
				m.Log.Printf("adoption: source %s: %v", id, err)
			}
		}()
	}
}

// finishPending finishes a source's pending commit, in the background,
// unless the source is busy or already queued.
func (m *Manager) finishPending(ctx context.Context, id string) {
	runID, pending, err := m.Runner.Pending(ctx, id)
	if err != nil || !pending || !m.queue(id) {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer m.dequeue(id)
		unlock, ok := m.Runner.TryLock(id)
		if !ok {
			return
		}
		defer unlock()
		if _, err := m.Runner.Finish(ctx, runID); err != nil && !errors.Is(err, context.Canceled) {
			m.Log.Printf("adoption: source %s: finishing a pending commit: %v", id, err)
		}
	}()
}

func (m *Manager) queue(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.queued == nil {
		m.queued = map[string]bool{}
	}
	if m.queued[id] {
		return false
	}
	m.queued[id] = true
	return true
}

func (m *Manager) dequeue(id string) {
	m.mu.Lock()
	delete(m.queued, id)
	m.mu.Unlock()
}

// Wait waits for every pull Tick started.
func (m *Manager) Wait() { m.wg.Wait() }

// Sync pulls one source now: it refuses at once (ErrBusy) if the source
// has a run in progress, then waits for a slot.
func (m *Manager) Sync(ctx context.Context, sourceID string) (memory.AdoptionCounts, error) {
	unlock, ok := m.Runner.TryLock(sourceID)
	if !ok {
		return memory.AdoptionCounts{}, ErrBusy
	}
	defer unlock()
	select {
	case m.Slots <- struct{}{}:
		defer func() { <-m.Slots }()
	case <-ctx.Done():
		return memory.AdoptionCounts{}, ctx.Err()
	}
	return m.pull(ctx, sourceID)
}

// pull runs one source's pull, holding a slot and its run lock: it
// finishes a pending commit first, then reads the source into a new full
// replace and commits. Every failure ends the run, so none is left running.
func (m *Manager) pull(ctx context.Context, sourceID string) (memory.AdoptionCounts, error) {
	var counts memory.AdoptionCounts
	if runID, pending, err := m.Runner.Pending(ctx, sourceID); err != nil {
		return counts, err
	} else if pending {
		return m.Runner.Finish(ctx, runID)
	}
	src, err := m.Store.AdoptionSourceByID(sourceID)
	if err != nil {
		return counts, err
	}
	adapter, ok := m.Adapters[src.Adapter]
	if !ok || src.State != "active" {
		return counts, fmt.Errorf("source %s has no pull to run", sourceID)
	}
	run, err := m.Runner.Begin(ctx, sourceID, false)
	if err != nil {
		return counts, err
	}
	fail := func(err error) (memory.AdoptionCounts, error) {
		code := codeOf(err)
		// Ended even when ctx has ended (a shutdown), so the run isn't
		// left running.
		if aerr := m.Runner.Abort(context.WithoutCancel(ctx), run.RunID, "failed", code, err); aerr != nil && !errors.Is(aerr, ErrNoRun) {
			m.Log.Printf("adoption: source %s: ending a failed run: %v", sourceID, aerr)
		}
		return counts, fmt.Errorf("%s: %w", code, err)
	}
	readCtx, cancel := context.WithTimeout(ctx, m.Runner.Limits().PullDeadline)
	defer cancel()
	pin, err := adapter.Read(readCtx, Pull{Source: src, Local: m.Local(sourceID)}, func(items []Item, skipped int) error {
		return m.Runner.Stage(readCtx, run.RunID, items, skipped)
	})
	if err == nil && src.Mode == "legacy" && src.Pin != "" && pin.Value != src.Pin {
		err = fmt.Errorf("%w: read %s, pinned %s", ErrChanged, pin.Value, src.Pin)
	}
	if err == nil && readCtx.Err() != nil {
		err = readCtx.Err()
	}
	if err == nil && src.Mode == "legacy" && src.Pin == "" && pin.Value != "" {
		err = m.Runner.SetPin(ctx, run.RunID, pin.Algorithm, pin.Value)
	}
	if err != nil {
		return fail(err)
	}
	// Commit isn't bound by the read's deadline: once begun it finishes,
	// stopping only between slices when the server stops (it resumes
	// from staging).
	counts, err = m.Runner.Commit(ctx, run.RunID)
	if err != nil && !errors.Is(err, ErrCommitPending) && !errors.Is(err, memory.ErrSourceInactive) && !errors.Is(err, memory.ErrRunEnded) {
		if _, pending, _ := m.Runner.Pending(context.WithoutCancel(ctx), sourceID); !pending {
			return fail(err)
		}
	}
	return counts, err
}

// codeOf is the generic code a failed pull records; the detail goes to the
// log only.
func codeOf(err error) string {
	var le *LimitError
	switch {
	case errors.As(err, &le):
		return CodeLimit
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, ErrDeadline):
		return CodeDeadline
	case errors.Is(err, context.Canceled):
		return CodeInterrupted
	case errors.Is(err, ErrChanged):
		return CodeChanged
	case errors.Is(err, ErrUnavailable):
		return CodeUnavailable
	}
	return CodeInternal
}
