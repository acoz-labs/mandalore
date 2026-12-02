package adoption

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// Limits bound what one source may deliver (08-adopting-foundlings.md,
// Limits). They are operator configuration, within the hard maximums.
type Limits struct {
	ItemsPerSource int
	TextPerItem    int
	BytesPerRun    int64
	// PullDeadline bounds a pull from begin to commit; PushDeadline a
	// pushed full replace, which needs many requests.
	PullDeadline, PushDeadline time.Duration
}

// DefaultLimits are note 08's defaults, with push's own deadline: at the
// defaults, 100,000 items in batches of 1,000 at 10 batches a minute take
// 102 requests, at least 10.2 minutes.
var DefaultLimits = Limits{ItemsPerSource: 100_000, TextPerItem: 256 << 10, BytesPerRun: 512 << 20,
	PullDeadline: 10 * time.Minute, PushDeadline: 30 * time.Minute}

// MaxLimits are the hard maximums configuration can't exceed.
var MaxLimits = Limits{ItemsPerSource: 1_000_000, TextPerItem: 1 << 20, BytesPerRun: 2 << 30,
	PullDeadline: 60 * time.Minute, PushDeadline: 120 * time.Minute}

// Check refuses limits outside (0, max].
func (l Limits) Check() error {
	if l.ItemsPerSource < 1 || l.ItemsPerSource > MaxLimits.ItemsPerSource || l.TextPerItem < 1 || l.TextPerItem > MaxLimits.TextPerItem ||
		l.BytesPerRun < 1 || l.BytesPerRun > MaxLimits.BytesPerRun || l.PullDeadline <= 0 || l.PullDeadline > MaxLimits.PullDeadline ||
		l.PushDeadline <= 0 || l.PushDeadline > MaxLimits.PushDeadline {
		return errors.New("adoption limits must be positive and within the hard maximums")
	}
	return nil
}

// Slice bounds: a commit's change set at most this size is one transaction;
// a larger one is applied in slices of this size, each holding the
// signet's writer for at most about a second.
const (
	SliceItems = 1000
	SliceBytes = 4 << 20
	// MaxBatchOps bounds one batch of operations.
	MaxBatchOps = 1000
)

// LimitError is a run or batch over a limit.
type LimitError struct{ Limit string }

func (e *LimitError) Error() string { return "over the " + e.Limit + " limit" }

// Codes are the generic errors a run records (adoption_runs.error), which
// signet_status shows; the detail goes to the server log only.
const (
	CodeUnavailable = "source.unavailable"
	CodeChanged     = "source.changed"
	CodeLimit       = "limit.exceeded"
	CodeDeadline    = "deadline"
	CodeAborted     = "aborted"
	CodeInterrupted = "interrupted"
	CodeInternal    = "internal"
)

var (
	// ErrDeadline: the run passed its deadline before commit; it has been
	// failed and its staged items dropped.
	ErrDeadline = errors.New("the adoption run passed its deadline")
	// ErrCommitPending: the run's commit failed after retries; it stays
	// committing, and Finish completes it later.
	ErrCommitPending = errors.New("the adoption commit is unfinished; it will be finished from staging")
	// ErrNoRun: no staged run with that ID (never begun, or already ended).
	ErrNoRun = errors.New("no such running adoption run")
)

// Runner applies runs to one signet. Callers serialize runs per source
// (TryLock); Runner itself holds no lock across a run.
type Runner struct {
	store  *memory.Store
	stage  *staging
	limits Limits
	log    *log.Logger
	// Now, Sleep and SliceFault are test seams.
	Now        func() time.Time
	Sleep      func(time.Duration)
	SliceFault func(n int) error
	// Retries are the waits before each retry of a failed slice.
	Retries []time.Duration

	mu    sync.Mutex
	locks map[string]bool
}

// Open opens a signet's runner with its staging database in localDir (the
// signet's signet.db.local).
func Open(store *memory.Store, localDir string, limits Limits, logger *log.Logger) (*Runner, error) {
	if err := limits.Check(); err != nil {
		return nil, err
	}
	st, err := openStaging(localDir)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = log.New(nopWriter{}, "", 0)
	}
	return &Runner{store: store, stage: st, limits: limits, log: logger, Now: time.Now, Sleep: time.Sleep,
		Retries: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}, locks: map[string]bool{}}, nil
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

// Close closes the staging database.
func (r *Runner) Close() error { return r.stage.close() }

// Limits are the runner's limits.
func (r *Runner) Limits() Limits { return r.limits }

// TryLock takes a source's run lock without waiting: a pull, a push
// request and a pending commit of one source never run at once, and a
// second comes back refused at once rather than queued.
func (r *Runner) TryLock(sourceID string) (unlock func(), ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.locks[sourceID] {
		return nil, false
	}
	r.locks[sourceID] = true
	return func() {
		r.mu.Lock()
		delete(r.locks, sourceID)
		r.mu.Unlock()
	}, true
}

// Begin starts a full replace for an active source: a running run with
// the next generation, and its staging, with the deadline for a pull or a
// push.
func (r *Runner) Begin(ctx context.Context, sourceID string, push bool) (memory.AdoptionRun, error) {
	now := r.Now()
	run, err := r.store.BeginAdoptionRun(sourceID, "full-replace", now.UnixNano())
	if err != nil {
		return run, err
	}
	deadline := r.limits.PullDeadline
	if push {
		deadline = r.limits.PushDeadline
	}
	if err := r.stage.begin(ctx, stagedRun{RunID: run.RunID, SourceID: sourceID, Generation: run.Generation, Deadline: now.Add(deadline).UnixNano()}); err != nil {
		r.end(run.RunID, "failed", CodeInternal, err)
		return run, err
	}
	return run, nil
}

// end ends a run in signet.db and drops its staging; errors are logged.
func (r *Runner) end(runID, state, code string, cause error) {
	if cause != nil {
		r.log.Printf("adoption run %s %s: %v", runID, state, cause)
	}
	if err := r.store.EndAdoptionRun(runID, state, nil, code, r.Now().UnixNano()); err != nil {
		r.log.Printf("adoption run %s: ending it: %v", runID, err)
	}
	if err := r.stage.drop(context.Background(), runID); err != nil {
		r.log.Printf("adoption run %s: dropping its staging: %v", runID, err)
	}
}

// live reads a staged run that may still take items: not committing, and
// within its deadline (else the run is failed).
func (r *Runner) live(ctx context.Context, runID string) (stagedRun, error) {
	run, err := r.stage.run(ctx, runID)
	if errors.Is(err, errNoStagedRun) {
		return run, ErrNoRun
	}
	if err != nil {
		return run, err
	}
	if run.Committing {
		return run, ErrCommitPending
	}
	if r.Now().UnixNano() > run.Deadline {
		r.end(runID, "failed", CodeDeadline, nil)
		return run, ErrDeadline
	}
	return run, nil
}

// Stage adds items to a running full replace. An item over the per-item
// text limit is refused and counted; skipped counts items the adapter
// passed over (non-text files, symlinks). A malformed item, or a run over
// a limit, fails the whole run.
func (r *Runner) Stage(ctx context.Context, runID string, items []Item, skipped int) error {
	run, err := r.live(ctx, runID)
	if err != nil {
		return err
	}
	ok := make([]memory.AdoptedItem, 0, len(items))
	refused := 0
	for _, it := range items {
		v, err := Validate(run.SourceID, it, r.limits.TextPerItem)
		if errors.Is(err, ErrTooLarge) {
			refused++
			continue
		}
		if err != nil {
			r.end(runID, "failed", CodeInternal, err)
			return err
		}
		ok = append(ok, v)
	}
	if err := r.stage.stage(ctx, runID, ok, refused, skipped, r.limits); err != nil {
		code := CodeInternal
		var le *LimitError
		if errors.As(err, &le) {
			code = CodeLimit
		}
		r.end(runID, "failed", code, err)
		return err
	}
	return nil
}

// Abort ends a full replace before commit: "aborted" for an explicit
// abort, "failed" with a code for an error or timeout. The previous
// generation stays as it was. A run already committing can't be aborted.
func (r *Runner) Abort(ctx context.Context, runID, state, code string, cause error) error {
	run, err := r.stage.run(ctx, runID)
	if errors.Is(err, errNoStagedRun) {
		return ErrNoRun
	}
	if err != nil {
		return err
	}
	if run.Committing {
		return ErrCommitPending
	}
	r.end(runID, state, code, cause)
	return nil
}

// Commit applies a staged full replace: the items whose hash differs, then
// the deletion of every item the run didn't see. A change of at most one
// slice is one transaction; a larger one is applied in slices (upserts,
// then deletions), each retried on failure, with the writer left free
// between slices for as long as the slice held it. The staged items are
// kept until the last slice commits, so a commit that fails part way is
// finished from staging (ErrCommitPending), never left half applied at
// rest. Once begun, a commit isn't cancelled by the deadline or an abort.
func (r *Runner) Commit(ctx context.Context, runID string) (memory.AdoptionCounts, error) {
	if _, err := r.live(ctx, runID); err != nil {
		return memory.AdoptionCounts{}, err
	}
	if err := r.stage.markCommitting(ctx, runID); err != nil {
		return memory.AdoptionCounts{}, err
	}
	return r.finish(ctx, runID)
}

// finish runs, or resumes, a committing run's slices.
func (r *Runner) finish(ctx context.Context, runID string) (memory.AdoptionCounts, error) {
	var total memory.AdoptionCounts
	run, err := r.stage.run(ctx, runID)
	if err != nil {
		return total, err
	}
	staged, err := r.stage.hashes(ctx, runID)
	if err != nil {
		return total, err
	}
	have, err := r.store.AdoptedHashes(run.SourceID)
	if err != nil {
		return total, err
	}
	var changed, unseen []string
	for id, sha := range staged {
		if have[id] != sha {
			changed = append(changed, id)
		}
	}
	for id := range have {
		if _, ok := staged[id]; !ok {
			unseen = append(unseen, id)
		}
	}
	sort.Strings(changed)
	sort.Strings(unseen)
	total.Unchanged = len(staged) - len(changed)
	total.Refused, total.Skipped = int(run.Refused), int(run.Skipped)

	// Upsert slices by item count and text bytes, then deletion slices.
	type slice struct {
		upserts, deletes []string
	}
	var slices []slice
	var cur slice
	bytes := 0
	sizes, err := r.stage.sizes(ctx, runID, changed)
	if err != nil {
		return total, err
	}
	for i, id := range changed {
		if len(cur.upserts) > 0 && (len(cur.upserts) == SliceItems || bytes+sizes[i] > SliceBytes) {
			slices = append(slices, cur)
			cur, bytes = slice{}, 0
		}
		cur.upserts = append(cur.upserts, id)
		bytes += sizes[i]
	}
	if len(cur.upserts) > 0 {
		slices = append(slices, cur)
	}
	for i := 0; i < len(unseen); i += SliceItems {
		slices = append(slices, slice{deletes: unseen[i:min(i+SliceItems, len(unseen))]})
	}
	if len(slices) == 0 {
		slices = append(slices, slice{}) // a commit with no change still marks the run done
	}
	for n, sl := range slices {
		items, err := r.stage.items(ctx, runID, sl.upserts)
		if err != nil {
			return total, err
		}
		s := memory.AdoptionSlice{SourceID: run.SourceID, RunID: runID, Generation: run.Generation, Upserts: items, Deletes: sl.deletes}
		last := n == len(slices)-1
		if last {
			done := total
			s.Done = &done
		}
		started := r.Now()
		counts, err := r.applySlice(n, s)
		if errors.Is(err, memory.ErrSourceInactive) || errors.Is(err, memory.ErrRunEnded) {
			// The source was removed or paused, or the run ended: nothing
			// more is stored for it.
			r.end(runID, "aborted", CodeAborted, err)
			return total, err
		}
		if err != nil {
			r.log.Printf("adoption run %s: commit slice %d of %d: %v", runID, n+1, len(slices), err)
			return total, ErrCommitPending
		}
		total = total.Add(counts)
		if !last {
			r.Sleep(r.Now().Sub(started)) // leave the writer free as long as the slice held it
		}
	}
	if err := r.stage.drop(ctx, runID); err != nil {
		r.log.Printf("adoption run %s: dropping its staging: %v", runID, err)
	}
	return total, nil
}

// applySlice applies one slice, retrying a failure after each of Retries.
func (r *Runner) applySlice(n int, s memory.AdoptionSlice) (memory.AdoptionCounts, error) {
	var err error
	for attempt := 0; ; attempt++ {
		s.At = r.Now().UnixNano()
		if r.SliceFault != nil {
			err = r.SliceFault(n)
		}
		if err == nil {
			var counts memory.AdoptionCounts
			if counts, err = r.store.ApplyAdoptionSlice(s); err == nil {
				return counts, nil
			}
		}
		if errors.Is(err, memory.ErrSourceInactive) || errors.Is(err, memory.ErrRunEnded) || attempt == len(r.Retries) {
			return memory.AdoptionCounts{}, err
		}
		r.Sleep(r.Retries[attempt])
	}
}

// Pending reports whether a source has a commit to finish.
func (r *Runner) Pending(ctx context.Context, sourceID string) (string, bool, error) {
	runs, err := r.stage.runs(ctx)
	if err != nil {
		return "", false, err
	}
	for _, run := range runs {
		if run.SourceID == sourceID && run.Committing {
			return run.RunID, true, nil
		}
	}
	return "", false, nil
}

// Finish completes a committing run from staging (after a failed slice).
func (r *Runner) Finish(ctx context.Context, runID string) (memory.AdoptionCounts, error) {
	run, err := r.stage.run(ctx, runID)
	if errors.Is(err, errNoStagedRun) {
		return memory.AdoptionCounts{}, ErrNoRun
	}
	if err != nil {
		return memory.AdoptionCounts{}, err
	}
	if !run.Committing {
		return memory.AdoptionCounts{}, fmt.Errorf("run %s isn't committing", runID)
	}
	return r.finish(ctx, runID)
}

// Recover runs at signet open, before any new run: a run staging says was
// committing is finished from staging; every other run still marked
// running is failed as interrupted, and staging with no running run behind
// it is dropped.
func (r *Runner) Recover(ctx context.Context) error {
	running, err := r.store.RunningAdoptionRuns()
	if err != nil {
		return err
	}
	staged, err := r.stage.runs(ctx)
	if err != nil {
		return err
	}
	byID := map[string]stagedRun{}
	for _, s := range staged {
		byID[s.RunID] = s
	}
	live := map[string]bool{}
	for _, run := range running {
		live[run.RunID] = true
		if s, ok := byID[run.RunID]; ok && s.Committing {
			if _, err := r.finish(ctx, run.RunID); err != nil && !errors.Is(err, memory.ErrSourceInactive) && !errors.Is(err, memory.ErrRunEnded) {
				r.log.Printf("adoption run %s: finishing its commit at open: %v", run.RunID, err)
			}
			continue
		}
		r.end(run.RunID, "failed", CodeInterrupted, nil)
	}
	for _, s := range staged {
		if !live[s.RunID] {
			if err := r.stage.drop(ctx, s.RunID); err != nil {
				return err
			}
		}
	}
	return nil
}

// Batch applies upserts and deletions outside a full replace, logged as a
// batch run: at most MaxBatchOps operations, applied in slices. Each
// operation is idempotent. Items over the per-item limit are refused and
// counted; a malformed item refuses the whole batch before anything is
// applied.
func (r *Runner) Batch(ctx context.Context, sourceID string, upserts []Item, deletes []string) (memory.AdoptionCounts, error) {
	var total memory.AdoptionCounts
	if len(upserts)+len(deletes) > MaxBatchOps {
		return total, &LimitError{"operations per batch"}
	}
	ok := make([]memory.AdoptedItem, 0, len(upserts))
	for _, it := range upserts {
		v, err := Validate(sourceID, it, r.limits.TextPerItem)
		if errors.Is(err, ErrTooLarge) {
			total.Refused++
			continue
		}
		if err != nil {
			return total, err
		}
		ok = append(ok, v)
	}
	for _, id := range deletes {
		if err := line("external_id", id, MaxExternalID, true); err != nil {
			return total, err
		}
	}
	have, err := r.store.AdoptedHashes(sourceID)
	if err != nil {
		return total, err
	}
	n := len(have)
	for _, it := range ok {
		if _, ok := have[it.ExternalID]; !ok {
			n++
		}
	}
	if n > r.limits.ItemsPerSource {
		return total, &LimitError{"items per source"}
	}
	run, err := r.store.BeginAdoptionRun(sourceID, "batch", r.Now().UnixNano())
	if err != nil {
		return total, err
	}
	var slices []memory.AdoptionSlice
	cur := memory.AdoptionSlice{SourceID: sourceID, RunID: run.RunID, Generation: run.Generation}
	bytes := 0
	for _, it := range ok {
		if len(cur.Upserts) > 0 && (len(cur.Upserts) == SliceItems || bytes+len(it.Body) > SliceBytes) {
			slices = append(slices, cur)
			cur, bytes = memory.AdoptionSlice{SourceID: sourceID, RunID: run.RunID, Generation: run.Generation}, 0
		}
		cur.Upserts = append(cur.Upserts, it)
		bytes += len(it.Body)
	}
	cur.Deletes = deletes
	slices = append(slices, cur)
	for n, s := range slices {
		if n == len(slices)-1 {
			done := total
			s.Done = &done
		}
		counts, err := r.applySlice(n, s)
		if err != nil {
			code := CodeInternal
			if errors.Is(err, memory.ErrSourceInactive) || errors.Is(err, memory.ErrRunEnded) {
				code = CodeAborted
			}
			r.end(run.RunID, "failed", code, err)
			return total, err
		}
		total = total.Add(counts)
	}
	return total, nil
}
