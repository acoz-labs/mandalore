package adoption

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// plainOnly are the tests that assert wall-clock time, so they skip under
// the race detector and run in bin/ci's plain-build step.
var plainOnly = []string{"TestSliceHoldsTheWriterUnderASecond", "TestToolWritesDuringALargeCommit", "TestSliceCostDoesNotGrowWithSignet", "TestRemovalOfALargeSource"}

func plainBuildOnly(t *testing.T) {
	t.Helper()
	if !slices.Contains(plainOnly, t.Name()) {
		t.Fatalf("%s skips under -race but isn't in plainOnly", t.Name())
	}
	if raceEnabled {
		t.Skip("asserts wall-clock time: runs in bin/ci's plain-build step")
	}
}

func TestPlainStepRunsThePlainOnlyTests(t *testing.T) {
	ci, err := os.ReadFile("../../bin/ci")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`go test -count=1 -run '([^']+)' \./internal/adoption/`).FindSubmatch(ci)
	if m == nil {
		t.Fatal("bin/ci has no plain-build step for internal/adoption")
	}
	re := regexp.MustCompile(string(m[1]))
	for _, name := range plainOnly {
		if !re.MatchString(name) {
			t.Errorf("bin/ci's plain-build step doesn't run %s", name)
		}
	}
}

// sized are n items of about size bytes of text each.
func sized(prefix string, n, size int) []Item {
	out := make([]Item, n)
	for i := range out {
		body := fmt.Sprintf("%s item %d ", prefix, i)
		out[i] = doc(fmt.Sprintf("%s-%06d.md", prefix, i), body+strings.Repeat("lorem ipsum dolor sit amet ", (size-len(body))/27))
	}
	return out
}

// A slice at the limit, 1,000 items and 4 MiB of text, and a deletion
// slice of 1,000 items, each hold the signet's writer under a second, on
// a signet that already holds 10,000 adopted items.
func TestSliceHoldsTheWriterUnderASecond(t *testing.T) {
	plainBuildOnly(t)
	f := newFixture(t)
	f.fullReplace(t, "docs", sized("base", 10_000, 1024)...)
	upserts := make([]memory.AdoptedItem, 0, SliceItems)
	for _, it := range sized("slice", SliceItems, SliceBytes/SliceItems) {
		v, err := Validate("docs", it, DefaultLimits.TextPerItem)
		if err != nil {
			t.Fatal(err)
		}
		upserts = append(upserts, v)
	}
	run, err := f.store.BeginAdoptionRun("docs", "batch", time.Now().UnixNano())
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := f.store.ApplyAdoptionSlice(memory.AdoptionSlice{SourceID: "docs", RunID: run.RunID, Generation: run.Generation, Upserts: upserts, At: time.Now().UnixNano()}); err != nil {
		t.Fatal(err)
	}
	up := time.Since(start)
	deletes := make([]string, SliceItems)
	for i := range deletes {
		deletes[i] = fmt.Sprintf("base-%06d.md", i)
	}
	start = time.Now()
	c, err := f.store.ApplyAdoptionSlice(memory.AdoptionSlice{SourceID: "docs", RunID: run.RunID, Generation: run.Generation, Deletes: deletes, At: time.Now().UnixNano()})
	if err != nil || c.Deleted != SliceItems {
		t.Fatalf("%+v %v", c, err)
	}
	del := time.Since(start)
	t.Logf("an upsert slice (1,000 items, 4 MiB) held the writer %s; a deletion slice of 1,000 items %s", up, del)
	if up > time.Second || del > time.Second {
		t.Fatalf("a slice held the writer over 1 s: upserts %s, deletions %s", up, del)
	}
}

// While two 32 MiB first syncs commit in slices at once, saves keep working: a save
// that finds a slice holding the writer waits it out, so each succeeds
// within the wait's bound; a busy refusal would be retried, within three
// retries spaced by the slice bound.
func TestToolWritesDuringALargeCommit(t *testing.T) {
	plainBuildOnly(t)
	f := newFixture(t, "docs", "more")
	f.run.Sleep = time.Sleep // the real pause between slices
	// Two sources commit 32 MiB each at once: one commit per signet holds
	// or waits for the writer at a time, so tool writes compete with one
	// adoption writer, not several (#349 PR 3 review).
	var runs []string
	for _, source := range []string{"docs", "more"} {
		run, err := f.run.Begin(bg, source, false)
		if err != nil {
			t.Fatal(err)
		}
		items := sized(source, 8_192, 4096)
		for i := 0; i < len(items); i += 2000 {
			if err := f.run.Stage(bg, run.RunID, items[i:min(i+2000, len(items))], 0); err != nil {
				t.Fatal(err)
			}
		}
		runs = append(runs, run.RunID)
	}
	var done atomic.Int32
	errc := make(chan error, len(runs))
	for _, id := range runs {
		go func() {
			_, err := f.run.Commit(bg, id)
			done.Add(1)
			errc <- err
		}()
	}
	saves, busy := 0, 0
	var slowest time.Duration
	for n := 0; done.Load() < int32(len(runs)); n++ {
		in := memory.Write{Kind: "fact", Summary: fmt.Sprintf("Synthetic note %d", n), Body: "Saved during a large adoption commit.", Basis: "user-direction", Reason: "Synthetic test"}
		key := fmt.Sprintf("client-c1\x00save-during-commit-%04d", n)
		var err error
		started := time.Now()
		for attempt := 0; attempt <= 3; attempt++ {
			if _, err = f.svc.RememberIdempotent(key, in); !errors.Is(err, memory.ErrWriterBusy) {
				break
			}
			busy++
			time.Sleep(time.Second)
		}
		if err != nil {
			t.Fatalf("save %d after three retries: %v", n, err)
		}
		saves++
		slowest = max(slowest, time.Since(started))
		time.Sleep(50 * time.Millisecond)
	}
	for range runs {
		if err := <-errc; err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d saves during the commits, %d busy refusals retried, the slowest took %s", saves, busy, slowest)
	if slowest > 2*time.Second {
		t.Errorf("a save waited %s behind the commit", slowest)
	}
	if saves == 0 {
		t.Fatal("no save ran during the commit")
	}
	for _, source := range []string{"docs", "more"} {
		if n, _, err := f.store.AdoptionSummary(source); err != nil || n != 8_192 {
			t.Fatalf("%s: %d items: %v", source, n, err)
		}
	}
}

// A slice's cost doesn't grow with the signet: the same slice on a signet
// with 20 times the adopted items of another source, the runs, the records
// and the search rows costs at most twice as much.
func TestSliceCostDoesNotGrowWithSignet(t *testing.T) {
	plainBuildOnly(t)
	median := func(scale int) time.Duration {
		f := newFixture(t, "docs", "other")
		f.fullReplace(t, "other", sized("other", 500*scale, 512)...)
		for i := 0; i < 10*scale; i++ {
			if _, err := f.run.Batch(bg, "docs", []Item{doc("seed.md", fmt.Sprint("seed ", i))}, nil); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 25*scale; i++ {
			in := memory.Write{Kind: "fact", Summary: fmt.Sprintf("Synthetic record %d", i), Body: "Seeded beside adopted items.", Basis: "user-direction", Reason: "Synthetic test"}
			if _, err := f.svc.RememberIdempotent(fmt.Sprintf("client-c1\x00seed-%05d", i), in); err != nil {
				t.Fatal(err)
			}
		}
		f.fullReplace(t, "docs", sized("docs", 200, 512)...)
		var times []time.Duration
		for round := 0; round < 7; round++ {
			run, err := f.store.BeginAdoptionRun("docs", "batch", time.Now().UnixNano())
			if err != nil {
				t.Fatal(err)
			}
			var ups []memory.AdoptedItem
			for _, it := range sized(fmt.Sprint("round", round), 50, 512) {
				v, _ := Validate("docs", it, DefaultLimits.TextPerItem)
				ups = append(ups, v)
			}
			dels := make([]string, 50)
			for i := range dels {
				dels[i] = fmt.Sprintf("docs-%06d.md", round*25+i)
			}
			start := time.Now()
			if _, err := f.store.ApplyAdoptionSlice(memory.AdoptionSlice{SourceID: "docs", RunID: run.RunID, Generation: run.Generation, Upserts: ups, Deletes: dels, At: time.Now().UnixNano()}); err != nil {
				t.Fatal(err)
			}
			times = append(times, time.Since(start))
			if err := f.store.EndAdoptionRun(run.RunID, "done", nil, "", time.Now().UnixNano()); err != nil {
				t.Fatal(err)
			}
		}
		sort.Slice(times, func(a, b int) bool { return times[a] < times[b] })
		return times[len(times)/2]
	}
	small, large := median(1), median(20)
	ratio := float64(large) / float64(small)
	t.Logf("a slice on the larger signet costs %.2f× the smaller's (%s vs %s)", ratio, large, small)
	if ratio > 2 {
		t.Fatalf("a slice on the larger signet costs %.1f× (%s vs %s)", ratio, large, small)
	}
}

// Removal is one transaction (08-adopting-foundlings.md), so its time
// grows with the source; this measures it at 20,000 items of 2 KiB for
// docs/server.md, with a loose tripwire.
func TestRemovalOfALargeSource(t *testing.T) {
	plainBuildOnly(t)
	f := newFixture(t)
	f.fullReplace(t, "docs", sized("large", 20_000, 2048)...)
	start := time.Now()
	n, err := f.store.RemoveAdoptionSource("docs", owner)
	took := time.Since(start)
	if err != nil || n != 20_000 {
		t.Fatalf("%d: %v", n, err)
	}
	t.Logf("removing 20,000 items (40 MiB) held the writer %s", took)
	if took > 20*time.Second {
		t.Fatalf("removal took %s", took)
	}
}
