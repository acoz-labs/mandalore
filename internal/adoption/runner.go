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

// Limits bound what one source may deliver (08-adopting-foundlings.md,
// Limits). They are operator configuration, within the hard maximums.
type Limits struct {
	ItemsPerSource int
	TextPerItem    int
	BytesPerRun    int64
	// PullDeadline bounds a pull from begin to commit; PushDeadline a
	// pushed full replace, which needs many requests.
	PullDeadline, PushDeadline time.Duration
	// PushPerMinute bounds a push source's batches a minute.
	PushPerMinute int
}

// DefaultLimits are note 08's defaults, with push's own deadline: at the
// defaults, 100,000 items in batches of 1,000 at 10 batches a minute take
// 102 requests, at least 10.2 minutes.
var DefaultLimits = Limits{ItemsPerSource: 100_000, TextPerItem: 256 << 10, BytesPerRun: 512 << 20,
	PullDeadline: 10 * time.Minute, PushDeadline: 30 * time.Minute, PushPerMinute: 10}

// MaxLimits are the hard maximums configuration can't exceed.
var MaxLimits = Limits{ItemsPerSource: 1_000_000, TextPerItem: 1 << 20, BytesPerRun: 2 << 30,
	PullDeadline: 60 * time.Minute, PushDeadline: 120 * time.Minute, PushPerMinute: 60}

// Check refuses limits outside (0, max].
func (l Limits) Check() error {
	if l.ItemsPerSource < 1 || l.ItemsPerSource > MaxLimits.ItemsPerSource || l.TextPerItem < 1 || l.TextPerItem > MaxLimits.TextPerItem ||
		l.BytesPerRun < 1 || l.BytesPerRun > MaxLimits.BytesPerRun || l.PullDeadline <= 0 || l.PullDeadline > MaxLimits.PullDeadline ||
		l.PushDeadline <= 0 || l.PushDeadline > MaxLimits.PushDeadline || l.PushPerMinute < 1 || l.PushPerMinute > MaxLimits.PushPerMinute {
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

// DefaultCommitWait bounds how long a commit or batch waits for another
// of its signet's to finish.
const DefaultCommitWait = time.Minute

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
	// SliceItems and SliceBytes bound a slice; tests lower them.
	SliceItems, SliceBytes int

	mu    sync.Mutex
	locks map[string]bool
	// committing lets one commit or batch of this signet apply at a time,
	// so tool writes wait out one adoption writer, not several. A pull
	// waits for it at most CommitWait, holding its slot meanwhile; past
	// that, its commit stays pending and resumes on the source's next
	// pull, freeing the slot.
	committing chan struct{}
	CommitWait time.Duration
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
		Retries: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}, SliceItems: SliceItems, SliceBytes: SliceBytes,
		committing: make(chan struct{}, 1), CommitWait: DefaultCommitWait,
		locks: map[string]bool{}}, nil
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

// Close closes the staging database.
func (r *Runner) Close() error { return r.stage.close() }

// Limits are the runner's limits.
func (r *Runner) Limits() Limits { return r.limits }

// Store is the signet the runner applies to.
func (r *Runner) Store() *memory.Store { return r.store }

// RunSource is the source of a run still staging; ErrNoRun when there is
// none.
func (r *Runner) RunSource(ctx context.Context, runID string) (string, error) {
	run, err := r.stage.run(ctx, runID)
	if errors.Is(err, errNoStagedRun) {
		return "", ErrNoRun
	}
	return run.SourceID, err
}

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
// push. A source with a commit to finish, or a run in progress, is refused.
func (r *Runner) Begin(ctx context.Context, sourceID string, push bool) (memory.AdoptionRun, error) {
	if _, pending, err := r.Pending(ctx, sourceID); err != nil || pending {
		if err == nil {
			err = ErrCommitPending
		}
		return memory.AdoptionRun{}, err
	}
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
		_ = r.end(run.RunID, "failed", CodeInternal, err)
		return run, err
	}
	return run, nil
}

// end ends a run in signet.db, retrying a busy writer, then drops its
// staging. If the end can't be written, the staging stays, so the run is
// still found and ended at the next open.
func (r *Runner) end(runID, state, code string, cause error) error {
	if cause != nil {
		r.log.Printf("adoption run %s %s: %v", runID, state, cause)
	}
	var err error
	for attempt := 0; ; attempt++ {
		if err = r.store.EndAdoptionRun(runID, state, nil, code, r.Now().UnixNano()); !errors.Is(err, memory.ErrWriterBusy) || attempt == len(r.Retries) {
			break
		}
		r.Sleep(r.Retries[attempt])
	}
	if err != nil {
		r.log.Printf("adoption run %s: ending it: %v", runID, err)
		return err
	}
	if err := r.stage.drop(context.Background(), runID); err != nil {
		r.log.Printf("adoption run %s: dropping its staging: %v", runID, err)
	}
	return nil
}

// live reads a staged run that may still take items: still running in
// signet.db (not aborted by a removal), not committing, and within its
// deadline (else the run is failed).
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
	state, err := r.store.AdoptionRunState(runID)
	if err != nil {
		return run, err
	}
	if state != "running" {
		if err := r.stage.drop(ctx, runID); err != nil {
			r.log.Printf("adoption run %s: dropping its staging: %v", runID, err)
		}
		return run, memory.ErrRunEnded
	}
	if r.Now().UnixNano() > run.Deadline {
		_ = r.end(runID, "failed", CodeDeadline, nil)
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
			_ = r.end(runID, "failed", CodeInternal, err)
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
		_ = r.end(runID, "failed", code, err)
		return err
	}
	return nil
}

// SetPin names the pin a running full replace read its source at, for a
// legacy source with none yet: the commit records it on the source.
func (r *Runner) SetPin(ctx context.Context, runID, alg, pin string) error {
	if _, err := r.live(ctx, runID); err != nil {
		return err
	}
	return r.stage.setPin(ctx, runID, alg, pin)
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
	return r.end(runID, state, code, cause)
}

// Commit applies a staged full replace: the items whose hash differs, then
// the deletion of every item the run didn't see. A change of at most one
// slice is one transaction; a larger one is applied in slices (upserts,
// then deletions), each retried on failure, with the writer left free
// between slices for as long as the slice held it. The staged items are
// kept until the run is marked done, so a commit that fails part way is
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

// finish runs, or resumes, a committing run: it plans the change against
// the source's items as they are now (so a resumed commit skips what an
// earlier attempt applied), applies the plan slice by slice, and marks the
// run done with the counts of the first plan.
func (r *Runner) finish(ctx context.Context, runID string) (memory.AdoptionCounts, error) {
	var total memory.AdoptionCounts
	if !r.takeCommit(ctx) {
		return total, ErrCommitPending // another commit holds the turn; this one resumes later
	}
	defer r.releaseCommit()
	run, err := r.stage.run(ctx, runID)
	if err != nil {
		return total, err
	}
	if err := r.stage.loadCurrent(ctx, runID, func(each func(id, sha string) error) error {
		return r.store.EachAdoptedHash(run.SourceID, each)
	}); err != nil {
		return total, err
	}
	if total, err = r.stage.plan(ctx, runID); err != nil {
		return total, err
	}
	n := 0
	apply := func(s memory.AdoptionSlice) error {
		started := r.Now()
		_, err := r.applySlice(n, s)
		n++
		if errors.Is(err, memory.ErrSourceInactive) || errors.Is(err, memory.ErrRunEnded) {
			// The source was removed or paused, or the run ended: nothing
			// more is stored for it.
			_ = r.end(runID, "aborted", CodeAborted, err)
			return err
		}
		if err != nil {
			r.log.Printf("adoption run %s: commit slice %d: %v", runID, n, err)
			return ErrCommitPending
		}
		r.Sleep(r.Now().Sub(started)) // leave the writer free as long as the slice held it
		if ctx.Err() != nil {
			return ErrCommitPending // the server is stopping; the commit resumes from staging
		}
		return nil
	}
	for _, op := range []string{"upsert", "delete"} {
		after := ""
		for {
			ids, err := r.stage.slice(ctx, runID, op, after, r.SliceItems, r.SliceBytes)
			if err != nil {
				return total, err
			}
			if len(ids) == 0 {
				break
			}
			after = ids[len(ids)-1]
			s := memory.AdoptionSlice{SourceID: run.SourceID, RunID: runID, Generation: run.Generation}
			if op == "upsert" {
				if s.Upserts, err = r.stage.items(ctx, runID, ids); err != nil {
					return total, err
				}
			} else {
				s.Deletes = ids
			}
			if err := apply(s); err != nil {
				return total, err
			}
		}
	}
	done := total
	if err := apply(memory.AdoptionSlice{SourceID: run.SourceID, RunID: runID, Generation: run.Generation, Done: &done,
		PinAlgorithm: run.PinAlgorithm, Pin: run.Pin}); err != nil {
		return total, err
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
		err = nil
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

// takeCommit waits for the signet's commit turn, at most CommitWait.
func (r *Runner) takeCommit(ctx context.Context) bool {
	t := time.NewTimer(r.CommitWait)
	defer t.Stop()
	select {
	case r.committing <- struct{}{}:
		return true
	case <-t.C:
		return false
	case <-ctx.Done():
		return false
	}
}

func (r *Runner) releaseCommit() { <-r.committing }

// Sweep fails every run still staging past its deadline (a push client
// that went away, a pull that never committed), unless its source's run
// lock is held: that run ends itself. Each run is read again under the
// lock: since the listing it may have ended, or started a commit and left
// it pending, which only its staging can finish (#434).
func (r *Runner) Sweep(ctx context.Context) error {
	runs, err := r.stage.runs(ctx)
	if err != nil {
		return err
	}
	now := r.Now().UnixNano()
	for _, run := range runs {
		if run.Committing || now <= run.Deadline {
			continue
		}
		unlock, ok := r.TryLock(run.SourceID)
		if !ok {
			continue
		}
		err := r.expire(ctx, run.RunID)
		unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// expire fails a run past its deadline, under its source's run lock,
// unless it has ended or is committing.
func (r *Runner) expire(ctx context.Context, runID string) error {
	run, err := r.stage.run(ctx, runID)
	if errors.Is(err, errNoStagedRun) || err == nil && run.Committing {
		return nil
	}
	if err != nil {
		return err
	}
	return r.end(runID, "failed", CodeDeadline, nil)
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
	committing, err := r.RecoverRuns(ctx)
	if err != nil {
		return err
	}
	r.FinishCommits(ctx, committing)
	return nil
}

// RecoverRuns is Recover's quick part, which must end before any new run
// starts: it fails every running run staging doesn't say was committing,
// drops staging no running run owns, and returns the committing runs. A
// committing run stays running, so its source takes no new run until
// FinishCommits (or the pull manager) finishes it.
func (r *Runner) RecoverRuns(ctx context.Context) ([]string, error) {
	running, err := r.store.RunningAdoptionRuns()
	if err != nil {
		return nil, err
	}
	staged, err := r.stage.runs(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[string]stagedRun{}
	for _, s := range staged {
		byID[s.RunID] = s
	}
	live := map[string]bool{}
	var committing []string
	for _, run := range running {
		live[run.RunID] = true
		if s, ok := byID[run.RunID]; ok && s.Committing {
			committing = append(committing, run.RunID)
			continue
		}
		if err := r.end(run.RunID, "failed", CodeInterrupted, nil); err != nil {
			return nil, err
		}
	}
	for _, s := range staged {
		if !live[s.RunID] {
			if err := r.stage.drop(ctx, s.RunID); err != nil {
				return nil, err
			}
		}
	}
	return committing, nil
}

// FinishCommits finishes committing runs from staging, as Recover does; a
// run that can't finish is logged and stays pending.
func (r *Runner) FinishCommits(ctx context.Context, runIDs []string) {
	for _, id := range runIDs {
		if _, err := r.finish(ctx, id); err != nil && !errors.Is(err, memory.ErrSourceInactive) && !errors.Is(err, memory.ErrRunEnded) {
			r.log.Printf("adoption run %s: finishing its commit at open: %v", id, err)
		}
	}
}

// Batch applies upserts and deletions outside a full replace, logged as a
// batch run: at most MaxBatchOps operations, applied in slices. Each
// operation is idempotent. Items over the per-item limit are refused and
// counted; a malformed item refuses the whole batch before anything is
// applied. A source with a commit to finish, or a run in progress, is
// refused.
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
		if err := checkExternalID(id); err != nil {
			return total, err
		}
	}
	if _, pending, err := r.Pending(ctx, sourceID); err != nil || pending {
		if err == nil {
			err = ErrCommitPending
		}
		return total, err
	}
	n, err := r.store.AdoptedCount(sourceID)
	if err != nil {
		return total, err
	}
	seen := map[string]bool{}
	for _, it := range ok {
		if seen[it.ExternalID] {
			continue
		}
		seen[it.ExternalID] = true
		sha, err := r.store.AdoptedHash(sourceID, it.ExternalID)
		if err != nil {
			return total, err
		}
		if sha == "" {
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
	if !r.takeCommit(ctx) {
		_ = r.end(run.RunID, "failed", CodeInternal, errors.New("another commit held the signet past the wait"))
		return total, ErrBusy
	}
	defer r.releaseCommit()
	var slices []memory.AdoptionSlice
	cur := memory.AdoptionSlice{SourceID: sourceID, RunID: run.RunID, Generation: run.Generation}
	bytes := 0
	for _, it := range ok {
		if len(cur.Upserts) > 0 && (len(cur.Upserts) == r.SliceItems || bytes+len(it.Body) > r.SliceBytes) {
			slices = append(slices, cur)
			cur, bytes = memory.AdoptionSlice{SourceID: sourceID, RunID: run.RunID, Generation: run.Generation}, 0
		}
		cur.Upserts = append(cur.Upserts, it)
		bytes += len(it.Body)
	}
	cur.Deletes = deletes
	slices = append(slices, cur)
	for n, s := range slices {
		counts, err := r.applySlice(n, s)
		if err != nil {
			code := CodeInternal
			if errors.Is(err, memory.ErrSourceInactive) || errors.Is(err, memory.ErrRunEnded) {
				code = CodeAborted
			}
			_ = r.end(run.RunID, "failed", code, err)
			return total, err
		}
		total = total.Add(counts)
	}
	var err2 error
	for attempt := 0; ; attempt++ {
		if err2 = r.store.EndAdoptionRun(run.RunID, "done", &total, "", r.Now().UnixNano()); !errors.Is(err2, memory.ErrWriterBusy) || attempt == len(r.Retries) {
			break
		}
		r.Sleep(r.Retries[attempt])
	}
	return total, err2
}
