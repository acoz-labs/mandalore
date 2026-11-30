package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// foundlingLatency is #276's latency fixture (plan.md, (b)): the 1,000-record
// primary signet, the 250-record evaluation signet served as canon, and
// 1,000 legacy documents, both auto; prompts are the evaluation's tuning
// prompts and one a legacy document answers.
type foundlingLatency struct {
	m        *memory.Service
	recaller *foundlings.Recaller
	prompts  []string
}

func newFoundlingLatency(tb testing.TB) foundlingLatency {
	tb.Helper()
	f := testfixture.New(tb, large)
	dir := tb.TempDir()
	canonRoot := filepath.Join(dir, "canon")
	canon, e := testfixture.WriteEvaluation(tb, "testdata/context-eval.json", canonRoot)
	testfixture.Git(tb, canonRoot, "init", "-q", "-b", "main")
	testfixture.Git(tb, canonRoot, "add", "-A")
	testfixture.Git(tb, canonRoot, "commit", "-q", "-m", "Publish the evaluation signet")
	head := testfixture.Git(tb, canonRoot, "rev-parse", "HEAD")
	root := filepath.Join(dir, "legacy")
	if err := os.MkdirAll(root, 0700); err != nil {
		tb.Fatal(err)
	}
	for i := range 1000 {
		data := fmt.Sprintf("signal-%06d. %s", i, strings.Repeat("Archived synthetic reference evidence. ", 12))
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("note-%06d.md", i)), []byte(data), 0600); err != nil {
			tb.Fatal(err)
		}
	}
	source := memory.FoundlingSource{Kind: "local", Locator: "synthetic-latency-notes"}
	view, err := foundlings.Observe(context.Background(), source, root)
	if err != nil {
		tb.Fatal(err)
	}
	reg, err := f.Service.WriteFoundling(memory.FoundlingWrite{Name: "Synthetic archive", Description: "Latency fixture", Source: source, Pin: view.Pin, State: "active", Reason: "Synthetic legacy registration"})
	if err != nil {
		tb.Fatal(err)
	}
	// The canon is registered, refreshed once and served through the
	// recaller, as the server does.
	creg, err := f.Service.WriteFoundling(memory.FoundlingWrite{Name: "Synthetic evaluation canon", Description: "Latency fixture", Mode: "canon", Branch: "main", SourceSignetID: canon.ID(),
		Source: memory.FoundlingSource{Kind: "git", Locator: "https://git.example.com/synthetic/evaluation.git"}, Pin: memory.SourcePin{Algorithm: "git-sha1", Value: head}, State: "active", Reason: "Synthetic canon registration"})
	if err != nil {
		tb.Fatal(err)
	}
	config := foundlings.Config{Canon: []string{creg.FoundlingID}, Legacy: map[string]string{reg.FoundlingID: root}, Transport: func(string) string { return canonRoot }}
	if receipts, err := foundlings.NewConfigured(f.Service, config).Refresh(context.Background()); err != nil || len(receipts) != 1 || receipts[0].State != "available" {
		tb.Fatalf("canon refresh: %+v %v", receipts, err)
	}
	f.Service.CacheReads()
	recallView, err := memory.OpenReadOnlyService(f.Service.Root())
	if err != nil {
		tb.Fatal(err)
	}
	fl := foundlingLatency{m: f.Service, recaller: foundlings.NewRecaller(recallView, config, func(string) bool { return true }),
		prompts: []string{"Where is the archived reference evidence for signal-000001?"}}
	evalPrompts(e, func(_ int, form, text string, w evalWrapper) {
		if form != "variant" && !w.heldOut {
			fl.prompts = append(fl.prompts, strings.ReplaceAll(w.text, "{q}", text))
		}
	})
	// Warm both read caches, as a running server's are.
	contextFor(tb, fl.m, "prompt", "warm the read cache")
	fl.call(tb, "warm the canon read cache", true)
	return fl
}

// call answers a prompt as the server does: read the auto references, then
// build the context, with or without them.
func (fl foundlingLatency) call(tb testing.TB, prompt string, with bool) string {
	tb.Helper()
	in := ContextInput{Event: "prompt", Prompt: prompt}
	var f foundlings.Prepared
	if with {
		raw, _ := json.Marshal(in)
		queries, _ := legacyQueries("memory_context", raw)
		f = fl.recaller.Prepare(context.Background(), queries)
		// The race detector slows the legacy walk past the 500 ms deadline,
		// which then skips it, as it should; only plain builds, which
		// bin/ci measures, must read every reference.
		if !raceEnabled && (len(f.Canon) != 1 || len(f.Skipped) != 0) {
			tb.Fatalf("the references weren't read: %+v", f.Skipped)
		}
	}
	r, err := memoryContextWith(fl.m, in, nil, f)
	if err != nil {
		tb.Fatal(err)
	}
	return r.text
}

// #276 acceptance 7: with two served references, memory_context's p95 stays
// under the spec's 300 ms warm-path bound on plain builds, which bin/ci
// runs. The plan's bound, p95 at most 100 ms over the run without them, is
// measured by BenchmarkMemoryContextFoundlings and posted on the PR; here a
// loose tripwire, 500 ms, guards it.
func TestMemoryContextFoundlingLatency(t *testing.T) {
	fl := newFoundlingLatency(t)
	var none, two []time.Duration
	canon, legacy := 0, 0
	samples := 200
	if raceEnabled {
		samples = 20 // bin/ci measures on a plain build; this checks it runs
	}
	for _, p := range fl.prompts[:min(len(fl.prompts), samples)] {
		start := time.Now()
		fl.call(t, p, false)
		none = append(none, time.Since(start))
		start = time.Now()
		text := fl.call(t, p, true)
		two = append(two, time.Since(start))
		canon += strings.Count(text, "\n- Foundling (canon ")
		legacy += strings.Count(text, "\n- Foundling excerpt (legacy ")
	}
	slices.Sort(none)
	slices.Sort(two)
	p95 := func(s []time.Duration) time.Duration { return s[len(s)*95/100-1] }
	t.Logf("memory_context p95 over %d prompts: %s without references, %s with two (race detector: %v); %d canon and %d legacy lines", len(two), p95(none), p95(two), raceEnabled, canon, legacy)
	if canon == 0 || legacy == 0 && !raceEnabled {
		t.Fatalf("the references added %d canon and %d legacy lines; the run must include them", canon, legacy)
	}
	if !raceEnabled && (p95(two) >= 300*time.Millisecond || p95(two)-p95(none) >= 500*time.Millisecond) {
		t.Fatalf("p95 %s with two references (%s without)", p95(two), p95(none))
	}
}

// BenchmarkMemoryContextFoundlings is plan.md's (b): p95 with two served
// references at most 100 ms over the run without them. Run with
// -benchtime 200x or more; two-references fails unless its prompts drew
// canon and legacy lines.
func BenchmarkMemoryContextFoundlings(b *testing.B) {
	fl := newFoundlingLatency(b)
	for _, run := range []struct {
		name string
		with bool
	}{{"none", false}, {"two-references", true}} {
		b.Run(run.name, func(b *testing.B) {
			i, canon, legacy := 0, 0, 0
			testfixture.Measure(b, func() ([]byte, error) {
				text := fl.call(b, fl.prompts[i%len(fl.prompts)], run.with)
				i++
				canon += strings.Count(text, "\n- Foundling (canon ")
				legacy += strings.Count(text, "\n- Foundling excerpt (legacy ")
				return []byte(text), nil
			})
			if run.with && b.N >= 20 && (canon == 0 || legacy == 0) {
				b.Fatalf("two-references drew %d canon and %d legacy lines", canon, legacy)
			}
		})
	}
}
