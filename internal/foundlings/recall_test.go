package foundlings

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
)

func recallerFor(m *Manager, canon []string, legacy map[string]string) *Recaller {
	return NewRecaller(m.memory, Config{Canon: canon, Legacy: legacy, Transport: m.canonTransport}, func(string) bool { return true })
}

// The recaller opens a verified canon snapshot once per published receipt:
// the same service until a refresh publishes a new one.
func TestRecallerCachesCanonPerReceipt(t *testing.T) {
	m, source, reg, _, root := canonFixture(t)
	refreshTest(t, m)
	r := recallerFor(m, []string{reg.FoundlingID}, nil)
	first := r.Prepare(context.Background(), nil)
	second := r.Prepare(context.Background(), nil)
	if len(first.Canon) != 1 || len(first.Skipped) != 0 || second.Canon[0].Service != first.Canon[0].Service {
		t.Fatalf("not cached: %+v %+v", first, second)
	}
	if _, err := source.Remember(memory.Write{Kind: "fact", Summary: "Next color", Body: "Synthetic color green", Basis: "observation", Reason: "fixture"}); err != nil {
		t.Fatal(err)
	}
	gitTest(t, root, "add", ".")
	gitTest(t, root, "commit", "-m", "Next")
	refreshTest(t, m)
	third := r.Prepare(context.Background(), nil)
	if len(third.Canon) != 1 || third.Canon[0].Service == first.Canon[0].Service || len(r.cache) != 1 {
		t.Fatalf("a new receipt kept the old snapshot: %d cached", len(r.cache))
	}
	p, err := third.Canon[0].Service.Recall("green", nil, 5, 8192)
	if err != nil || len(p.Current) != 1 {
		t.Fatalf("the new snapshot lacks the new record: %+v %v", p.Current, err)
	}
}

// Past the byte cap the least recently used snapshot goes, never the one
// just opened.
func TestRecallerEvictsLeastRecentlyUsed(t *testing.T) {
	saved := maxCachedCanonBytes
	maxCachedCanonBytes = 250
	t.Cleanup(func() { maxCachedCanonBytes = saved })
	r := &Recaller{cache: map[string]*cachedCanon{"a": {bytes: 100, used: 1}, "b": {bytes: 100, used: 3}, "c": {bytes: 100, used: 2}}, cached: 300}
	r.evict("a")
	if _, ok := r.cache["c"]; ok || len(r.cache) != 2 || r.cached != 200 {
		t.Fatalf("%v %d", r.cache, r.cached)
	}
}

// A registration disconnected after the recaller cached the summaries is seen
// at once: a new registration file changes its directory.
func TestRecallerSeesRegistrationChanges(t *testing.T) {
	m, _, reg, _, _ := canonFixture(t)
	refreshTest(t, m)
	r := recallerFor(m, []string{reg.FoundlingID}, nil)
	if p := r.Prepare(context.Background(), nil); len(p.Canon) != 1 {
		t.Fatalf("%+v", p)
	}
	time.Sleep(10 * time.Millisecond) // a distinct directory modification time
	if _, err := m.memory.WriteFoundling(memory.FoundlingWrite{FoundlingID: reg.FoundlingID, Supersedes: []string{reg.ID}, Name: reg.Name, Description: reg.Description, Mode: "canon", Branch: "main", SourceSignetID: reg.SourceSignetID, Source: reg.Source, Pin: reg.Pin, State: "disconnected", Reason: "Synthetic disconnection"}); err != nil {
		t.Fatal(err)
	}
	if p := r.Prepare(context.Background(), nil); len(p.Canon) != 0 || len(p.Skipped) != 1 || p.Skipped[0].Reason != "changed" {
		t.Fatalf("a disconnected registration was still served: %+v", p)
	}
}

// The legacy guard needs every term, at least two, and every name in one
// document; record IDs in its text are masked.
func TestLegacyGuardAndMask(t *testing.T) {
	primary, err := memory.Create(filepath.Join(t.TempDir(), "primary"), "primary", "device-test", "Synthetic test")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := memory.OpenService(primary.Root, memory.Authorship{DeviceID: "device-test", Actor: "Synthetic actor", Harness: "test"})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "boat.md"), []byte("The dinghy Wren is moored at pontoon C, see record-0123456789abcdef0123456789abcdef.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	source := memory.FoundlingSource{Kind: "local", Locator: "synthetic-guard"}
	view, err := Observe(context.Background(), source, root)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := svc.WriteFoundling(memory.FoundlingWrite{Name: "Notes", Description: "Synthetic", Source: source, Pin: view.Pin, State: "active", Reason: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRecaller(svc, Config{Legacy: map[string]string{reg.FoundlingID: root}}, func(string) bool { return true })
	for _, c := range []struct {
		q    LegacyQuery
		want int
	}{
		{LegacyQuery{Terms: []string{"dinghy", "moored"}, Names: []string{"wren"}}, 1},
		{LegacyQuery{Terms: []string{"dinghy"}}, 0},
		{LegacyQuery{Terms: []string{"dinghy", "anchored"}}, 0},
		{LegacyQuery{Terms: []string{"dinghy", "moored"}, Names: []string{"heron"}}, 0},
	} {
		p := r.Prepare(context.Background(), []LegacyQuery{c.q})
		if len(p.Legacy) != c.want {
			t.Fatalf("%+v: %d matches", c.q, len(p.Legacy))
		}
		if c.want == 1 && (strings.Contains(p.Legacy[0].Text, "0123456789abcdef") || p.Legacy[0].Locator != "boat.md" || p.Legacy[0].Pin != view.Pin) {
			t.Fatalf("%+v", p.Legacy[0])
		}
	}
	if err := os.Remove(filepath.Join(root, "boat.md")); err != nil {
		t.Fatal(err)
	}
	if p := r.Prepare(context.Background(), []LegacyQuery{{Terms: []string{"dinghy", "moored"}}}); len(p.Legacy) != 0 || len(p.Skipped) != 1 || p.Skipped[0].Reason != "changed" {
		t.Fatalf("changed root: %+v", p)
	}

}

// The deadline covers the wait for another call's turn: concurrent calls
// behind a stalled one each return within the deadline, skipping.
func TestRecallerDeadlineCoversTheWait(t *testing.T) {
	primary, err := memory.Create(filepath.Join(t.TempDir(), "primary"), "primary", "device-test", "Synthetic test")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := memory.OpenService(primary.Root, memory.Authorship{DeviceID: "device-test", Actor: "Synthetic actor", Harness: "test"})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "boat.md"), []byte("The dinghy is moored at pontoon C.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	source := memory.FoundlingSource{Kind: "local", Locator: "synthetic-wait"}
	view, err := Observe(context.Background(), source, root)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := svc.WriteFoundling(memory.FoundlingWrite{Name: "Notes", Description: "Synthetic", Source: source, Pin: view.Pin, State: "active", Reason: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	stall := func(ctx context.Context) { <-ctx.Done() }
	r := NewRecaller(svc, Config{Legacy: map[string]string{reg.FoundlingID: root}, WalkHook: stall}, func(string) bool { return true })
	r.deadline = 200 * time.Millisecond
	took := make(chan time.Duration, 4)
	for range 4 {
		go func() {
			start := time.Now()
			p := r.Prepare(context.Background(), []LegacyQuery{{Terms: []string{"dinghy", "moored"}}})
			if len(p.Skipped) != 1 || p.Skipped[0].Reason != "timed out" {
				t.Errorf("%+v", p)
			}
			took <- time.Since(start)
		}()
	}
	for range 4 {
		if d := <-took; d > r.deadline+300*time.Millisecond {
			t.Fatalf("a call took %s past its %s deadline", d, r.deadline)
		}
	}
}

// The legacy guard matches whole words, plurals and tenses, never a term
// inside a longer word (code review round 1, medium 1).
func TestLegacyGuardMatchesWholeTerms(t *testing.T) {
	words := memory.Terms("The costume budget for the restart was approved in 2017; the larkspurs bloomed.")
	for _, c := range []struct {
		guard []string
		want  bool
	}{
		{[]string{"larkspur", "cost", "larkspur"}, false},
		{[]string{"art", "fair"}, false},
		{[]string{"larkspur", "bloom"}, true},
		{[]string{"costume", "restart"}, true},
		{[]string{"budget", "approve"}, true},
	} {
		if _, ok := legacyGuard(words, c.guard); ok != c.want {
			t.Errorf("%v: %v", c.guard, ok)
		}
	}
}
