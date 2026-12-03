package adoption

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// repinning reads its source, and while it reads, the owner re-pins it.
type repinning struct {
	store *memory.Store
	t     *testing.T
}

func (a repinning) Read(ctx context.Context, p Pull, emit func([]Item, int) error) (Pin, error) {
	alg, pin := "git-sha1", strings.Repeat("b", 40)
	if _, err := a.store.ChangeAdoptionSource(p.Source.ID, memory.SourceChange{Pin: &pin, PinAlgorithm: &alg}, owner); err != nil {
		a.t.Error(err)
	}
	return Pin{Algorithm: "git-sha1", Value: p.Source.Pin}, emit([]Item{doc("a.md", "read at the old pin")}, 0)
}

// A legacy source re-pinned while a pull reads it runs again at the new
// pin: the done run began before the change (#349 PR 3 review).
func TestRepinDuringAPullRunsAgain(t *testing.T) {
	f := newFixture(t, "unused")
	f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: "https://git.example.com/docs.git",
		PinAlgorithm: "git-sha1", Pin: strings.Repeat("a", 40)})
	m := f.manager(t, map[string]Adapter{"git": repinning{f.store, t}}, nil)
	if _, err := m.Sync(bg, "docs"); err != nil {
		t.Fatal(err)
	}
	rows, err := f.store.AdoptionSchedule()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Source.ID == "docs" && !m.due(r, time.Now().Add(100*m.CanonEvery)) {
			t.Fatal("a source re-pinned during its pull counts as synced at the new pin")
		}
	}
}

// Pruning keeps each source's latest ended run, deletes older ended runs
// past the cutoff, and isn't stopped by a source with no ended run (#349
// PR 3 review).
func TestPruneAdoptionRuns(t *testing.T) {
	f := newFixture(t, "docs", "quiet")
	for i := 0; i < 3; i++ {
		f.fullReplace(t, "docs", doc("a.md", strings.Repeat("v", i+1)))
	}
	if _, err := f.store.BeginAdoptionRun("quiet", "full-replace", time.Now().UnixNano()); err != nil { // running, never ended
		t.Fatal(err)
	}
	n, err := f.store.PruneAdoptionRuns(time.Now().Add(time.Hour).UnixNano())
	if err != nil || n != 2 {
		t.Fatalf("pruned %d: %v", n, err)
	}
	var left int
	if err := f.store.DB().Reader().QueryRow("SELECT count(*) FROM adoption_runs").Scan(&left); err != nil || left != 2 {
		t.Fatalf("%d runs left: %v", left, err)
	}
	if _, last, _ := f.store.AdoptionSummary("docs"); last == nil || last.State != "done" {
		t.Fatalf("the latest run went: %+v", last)
	}
	if n, err := f.store.PruneAdoptionRuns(time.Now().Add(-time.Hour).UnixNano()); err != nil || n != 0 {
		t.Fatalf("pruned %d before the cutoff: %v", n, err)
	}
}

// More folder rows: a special file, text that isn't UTF-8 or holds a NUL
// fail the run as source.changed; a folder over 2.x's bounds as
// limit.exceeded; a name 3.0 can't carry is skipped and counted.
func TestFolderRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, root string)
		code  string
	}{
		{"FIFO", func(t *testing.T, root string) {
			if err := syscall.Mkfifo(filepath.Join(root, "pipe.md"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, CodeChanged},
		{"not UTF-8", func(t *testing.T, root string) { write(t, root, "latin.md", "caf\xe9") }, CodeChanged},
		{"NUL byte", func(t *testing.T, root string) { write(t, root, "nul.txt", "a\x00b") }, CodeChanged},
		{"over 4 MiB", func(t *testing.T, root string) { write(t, root, "huge.md", strings.Repeat("x", 4<<20+1)) }, CodeLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "unused")
			root := t.TempDir()
			write(t, root, "ok.md", "an ordinary note")
			tc.setup(t, root)
			f.addSource(t, memory.AdoptionSource{ID: "notes", Adapter: "folder", Mode: "canon"})
			m := f.manager(t, folderAdapters(f), map[string]string{"notes": root})
			if _, err := m.Sync(bg, "notes"); err == nil {
				t.Fatal("synced")
			}
			if _, last, _ := f.store.AdoptionSummary("notes"); last == nil || last.State != "failed" || last.Error != tc.code {
				t.Fatalf("run: %+v", last)
			}
			if n, _ := f.store.AdoptedCount("notes"); n != 0 {
				t.Fatalf("%d items stored", n)
			}
		})
	}
	t.Run("names 3.0 can't carry", func(t *testing.T) {
		f := newFixture(t, "unused")
		root := t.TempDir()
		write(t, root, "ok.md", "an ordinary note")
		write(t, root, "zero​width.md", "a hidden character in the name")
		f.addSource(t, memory.AdoptionSource{ID: "notes", Adapter: "folder", Mode: "canon"})
		m := f.manager(t, folderAdapters(f), map[string]string{"notes": root})
		c, err := m.Sync(bg, "notes")
		if err != nil || c.Upserted != 1 || c.Skipped != 1 {
			t.Fatalf("%+v %v", c, err)
		}
	})
}

// A root containing the server's directories, or reaching one through a
// symlinked alias, is refused when read.
func TestFolderOverlapsAreRefused(t *testing.T) {
	f := newFixture(t, "unused")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Dir(f.path), alias); err != nil {
		t.Fatal(err)
	}
	for name, root := range map[string]string{
		"the signet's folder":       filepath.Dir(f.path),
		"a folder holding it":       filepath.Dir(filepath.Dir(f.path)),
		"its local directory":       f.path + ".local",
		"through a symlinked alias": filepath.Join(alias, "."),
	} {
		t.Run(name, func(t *testing.T) {
			id := "notes-" + strings.ReplaceAll(strings.ReplaceAll(name, " ", "-"), "'", "")
			f.addSource(t, memory.AdoptionSource{ID: id, Adapter: "folder", Mode: "canon"})
			m := f.manager(t, folderAdapters(f), map[string]string{id: root})
			if _, err := m.Sync(bg, id); !errors.Is(err, ErrChanged) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// The manager fails a run left staging past its deadline, so its source
// isn't blocked until a restart.
func TestSweepFailsExpiredRuns(t *testing.T) {
	f := newFixture(t)
	run, err := f.run.Begin(bg, "docs", true)
	if err != nil {
		t.Fatal(err)
	}
	m := f.manager(t, nil, nil)
	m.Tick(bg)
	if state, _ := f.runState(t, run.RunID); state != "running" {
		t.Fatalf("a run within its deadline was swept: %s", state)
	}
	now := time.Now().Add(DefaultLimits.PushDeadline + time.Minute)
	f.run.Now = func() time.Time { return now }
	m.Tick(bg)
	if state, code := f.runState(t, run.RunID); state != "failed" || code != CodeDeadline {
		t.Fatalf("an expired run: %s %s", state, code)
	}
	if _, err := f.run.Begin(bg, "docs", true); err != nil {
		t.Fatalf("the source is still blocked: %v", err)
	}
}

// Stopping the server mid-pull ends the run and frees its slot and lock.
func TestShutdownEndsAPull(t *testing.T) {
	f := newFixture(t)
	b := &blocking{release: make(chan struct{})}
	m := f.manager(t, map[string]Adapter{"push": b}, nil)
	ctx, cancel := context.WithCancel(bg)
	m.Tick(ctx)
	for b.running.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	m.Wait()
	if len(m.Slots) != 0 {
		t.Fatalf("%d slots still held", len(m.Slots))
	}
	if _, last, _ := f.store.AdoptionSummary("docs"); last == nil || last.State != "failed" || last.Error != CodeInterrupted {
		t.Fatalf("run: %+v", last)
	}
	unlock, ok := f.run.TryLock("docs")
	if !ok {
		t.Fatal("the source's run lock is still held")
	}
	unlock()
}

// A source queued for a slot isn't locked: a push or a manual sync can
// still take it.
func TestQueuedSourcesAreNotLocked(t *testing.T) {
	ids := []string{"s-one", "s-two", "s-three", "s-four", "s-five"}
	f := newFixture(t, ids...)
	b := &blocking{release: make(chan struct{})}
	m := f.manager(t, map[string]Adapter{"push": b}, nil)
	m.Tick(bg)
	for b.running.Load() < MaxConcurrentPulls {
		time.Sleep(5 * time.Millisecond)
	}
	free := 0
	for _, id := range ids {
		if unlock, ok := f.run.TryLock(id); ok {
			free++
			unlock()
		}
	}
	close(b.release)
	m.Wait()
	if free != 1 {
		t.Fatalf("%d sources unlocked while four pulled and one queued, want 1", free)
	}
}

func TestLimitsCheck(t *testing.T) {
	if err := DefaultLimits.Check(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Limits){
		"items":     func(l *Limits) { l.ItemsPerSource = MaxLimits.ItemsPerSource + 1 },
		"text":      func(l *Limits) { l.TextPerItem = 0 },
		"bytes":     func(l *Limits) { l.BytesPerRun = MaxLimits.BytesPerRun + 1 },
		"pull":      func(l *Limits) { l.PullDeadline = MaxLimits.PullDeadline + time.Second },
		"push":      func(l *Limits) { l.PushDeadline = -time.Second },
		"push rate": func(l *Limits) { l.PushPerMinute = MaxLimits.PushPerMinute + 1 },
	} {
		l := DefaultLimits
		mutate(&l)
		if l.Check() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A commit waits for its signet's commit turn at most CommitWait: past it
// the commit stays pending (resumed later from staging) and a batch is
// refused, so no pull holds a slot without a bound (#356 review).
func TestCommitTurnWaitIsBounded(t *testing.T) {
	f := newFixture(t)
	f.run.CommitWait = 50 * time.Millisecond
	run, err := f.run.Begin(bg, "docs", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.run.Stage(bg, run.RunID, []Item{doc("a.md", "apple")}, 0); err != nil {
		t.Fatal(err)
	}
	f.run.committing <- struct{}{} // another commit holds the turn
	if _, err := f.run.Commit(bg, run.RunID); !errors.Is(err, ErrCommitPending) {
		t.Fatalf("got %v", err)
	}
	<-f.run.committing
	if c, err := f.run.Finish(bg, run.RunID); err != nil || c.Upserted != 1 {
		t.Fatalf("finish: %+v %v", c, err)
	}
	f.run.committing <- struct{}{}
	if _, err := f.run.Batch(bg, "docs", []Item{doc("b.md", "birch")}, nil); !errors.Is(err, ErrBusy) {
		t.Fatalf("batch: %v", err)
	}
	<-f.run.committing
	if _, last, _ := f.store.AdoptionSummary("docs"); last.State != "failed" {
		t.Fatalf("the refused batch's run: %+v", last)
	}
}

// A push source has no pull, but its commit left part way (a client gone,
// a failed slice) is finished by the manager's tick.
func TestTickFinishesAPushSourcesPendingCommit(t *testing.T) {
	f := newFixture(t) // "docs" is a push source
	f.run.SliceItems = 1
	run, err := f.run.Begin(bg, "docs", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.run.Stage(bg, run.RunID, []Item{doc("a.md", "apple"), doc("b.md", "birch")}, 0); err != nil {
		t.Fatal(err)
	}
	f.run.SliceFault = func(n int) error {
		if n == 1 {
			return errors.New("injected slice failure")
		}
		return nil
	}
	if _, err := f.run.Commit(bg, run.RunID); !errors.Is(err, ErrCommitPending) {
		t.Fatalf("got %v", err)
	}
	f.run.SliceFault = nil
	m := f.manager(t, map[string]Adapter{}, nil)
	m.Tick(bg)
	m.Wait()
	if _, pending, _ := f.run.Pending(bg, "docs"); pending {
		t.Fatal("the tick left the commit pending")
	}
	if n, _ := f.store.AdoptedCount("docs"); n != 2 {
		t.Fatalf("%d items", n)
	}
}
