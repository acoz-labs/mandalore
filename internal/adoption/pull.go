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

	wg sync.WaitGroup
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
	// finished after they last changed.
	if row.LastDone != 0 && row.LastDone >= row.ChangedAt {
		return false
	}
	return row.LastStarted < row.ChangedAt || stale
}

// Tick starts a pull for every due source not already running, and
// returns without waiting for them. Wait waits.
func (m *Manager) Tick(ctx context.Context) {
	rows, err := m.Store.AdoptionSchedule()
	if err != nil {
		m.Log.Printf("adoption: cannot read the schedule: %v", err)
		return
	}
	now := m.Runner.Now()
	for _, row := range rows {
		if !m.due(row, now) {
			continue
		}
		unlock, ok := m.Runner.TryLock(row.Source.ID)
		if !ok {
			continue
		}
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer unlock()
			if _, err := m.pull(ctx, row.Source.ID); err != nil && !errors.Is(err, context.Canceled) {
				m.Log.Printf("adoption: source %s: %v", row.Source.ID, err)
			}
		}()
	}
}

// Wait waits for every pull Tick started.
func (m *Manager) Wait() { m.wg.Wait() }

// Sync pulls one source now, refusing at once (ErrBusy) if it has a run in
// progress.
func (m *Manager) Sync(ctx context.Context, sourceID string) (memory.AdoptionCounts, error) {
	unlock, ok := m.Runner.TryLock(sourceID)
	if !ok {
		return memory.AdoptionCounts{}, ErrBusy
	}
	defer unlock()
	return m.pull(ctx, sourceID)
}

// pull runs one source's pull under its run lock: it finishes a pending
// commit first, then reads the source into a new full replace and commits.
func (m *Manager) pull(ctx context.Context, sourceID string) (memory.AdoptionCounts, error) {
	var counts memory.AdoptionCounts
	select {
	case m.Slots <- struct{}{}:
		defer func() { <-m.Slots }()
	case <-ctx.Done():
		return counts, ctx.Err()
	}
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
	if err != nil {
		code := codeOf(err)
		if aerr := m.Runner.Abort(ctx, run.RunID, "failed", code, err); aerr != nil && !errors.Is(aerr, ErrNoRun) {
			m.Log.Printf("adoption: source %s: ending a failed run: %v", sourceID, aerr)
		}
		return counts, fmt.Errorf("%s: %w", code, err)
	}
	if src.Mode == "legacy" && src.Pin == "" && pin.Value != "" {
		if err := m.Runner.SetPin(ctx, run.RunID, pin.Algorithm, pin.Value); err != nil {
			return counts, err
		}
	}
	// Commit isn't bound by the read's deadline: once begun it finishes.
	return m.Runner.Commit(context.WithoutCancel(ctx), run.RunID)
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
