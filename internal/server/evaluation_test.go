package server

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
)

const (
	evalSetPath      = "testdata/context-eval.json"
	evalBaselinePath = "../evaluation/testdata/baseline-2.5.1.json"
)

func evalSignet(t *testing.T) (*memory.Service, evaluation.Set) {
	t.Helper()
	plainBuildOnly(t)
	set, err := evaluation.Load(evalSetPath)
	if err != nil {
		t.Fatal(err)
	}
	m, err := evaluation.Build(&set, filepath.Join(t.TempDir(), "signet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	m.CacheReads() // as the server does
	return m, set
}

func evalBaseline(t *testing.T) evaluation.Baseline {
	t.Helper()
	b, err := evaluation.ReadBaseline(evalBaselinePath)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(evalSetPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != b.SetSHA256 {
		t.Fatal("the public set changed since the baseline was written; run bin/eval-baseline and commit the result")
	}
	// The harness decides which questions exist and what they measure, so
	// a baseline written with another harness compares different things.
	h := sha256.New()
	for _, f := range []string{"set.go", "run.go", "testdata/v2.5.1-harness/evaluation.go", "testdata/v2.5.1-harness/zz_eval_baseline_test.go"} {
		data, err := os.ReadFile(filepath.Join("..", "evaluation", f))
		if err != nil {
			t.Fatal(err)
		}
		h.Write(data)
	}
	if hex.EncodeToString(h.Sum(nil)) != b.HarnessSHA256 {
		t.Fatal("the evaluation harness changed since the baseline was written; run bin/eval-baseline and commit the result")
	}
	return b
}

// Acceptance 2's check in bin/ci: on every tuning set of the public
// evaluation, the server's retrieval meets or beats v2.5.1's results
// (docs/changes/296-mcp-surface-creed/plan.md, "Acceptance 2: sets,
// baseline and rules"). The held-out split is computed once per release,
// with mandalore eval --held-out, not here.
func TestEvaluationMeetsTheBaseline(t *testing.T) {
	b := evalBaseline(t)
	m, set := evalSignet(t)
	results, err := evaluation.Run(EvaluationEngine(m), evaluation.Questions(&set, false))
	if err != nil {
		t.Fatal(err)
	}
	got := evaluation.Summarize(results)
	for name, s := range got {
		t.Logf("%-18s hook top-1 %4d top-3 %4d of %4d; search top-1 %3d top-3 %3d of %3d; false injections %d; %d bytes; p95 %.1f ms",
			name, s.HookTop1, s.HookTop3, s.Answered, s.SearchTop1, s.SearchTop3, s.SearchQueries, s.FalseInjections, s.InjectedBytes, s.P95LatencyMS)
	}
	// With no embedder, ranking is 2.x's exactly: every tuning question's
	// search and per-prompt context match v2.5.1's, not only its counts.
	base := map[string]evaluation.Result{}
	for _, q := range b.Questions {
		base[q.ID] = q
	}
	for _, r := range results {
		want := base[r.ID]
		if !slices.Equal(r.Search, want.Search) || !slices.Equal(r.Context, want.Context) {
			t.Errorf("keyword-only %s differs from v2.5.1: search %v context %v, want %v and %v", r.ID, r.Search, r.Context, want.Search, want.Context)
		}
	}
	tuning := evaluation.Tuning(b.Sets)
	if len(tuning) == 0 || len(evaluation.Tuning(got)) != len(tuning) {
		t.Fatalf("sets: %d run, %d in the baseline", len(evaluation.Tuning(got)), len(tuning))
	}
	for _, w := range evaluation.Compare(tuning, got) {
		t.Errorf("worse than v2.5.1: %s", w)
	}
}

// weakened is a ranking that loses each prompt's best record, so the check
// above must fail on it.
type weakened struct{ evaluation.Engine }

func (w weakened) Search(query string, scope memory.Scope) ([]string, error) {
	ids, err := w.Engine.Search(query, scope)
	if len(ids) > 0 {
		ids = ids[1:]
	}
	return ids, err
}

func (w weakened) Context(prompt string) ([]string, int, error) {
	ids, bytes, err := w.Engine.Context(prompt)
	if len(ids) > 0 {
		ids = ids[1:]
	}
	return ids, bytes, err
}

func TestEvaluationCheckFailsAWeakerRanking(t *testing.T) {
	b := evalBaseline(t)
	m, set := evalSignet(t)
	var questions []evaluation.Question
	for _, q := range evaluation.Questions(&set, false) {
		if q.Set == evaluation.SetShort || q.Set == evaluation.SetNewerDecisions {
			questions = append(questions, q)
		}
	}
	results, err := evaluation.Run(weakened{EvaluationEngine(m)}, questions)
	if err != nil {
		t.Fatal(err)
	}
	got := evaluation.Summarize(results)
	worse := evaluation.Compare(map[string]evaluation.SetSummary{evaluation.SetShort: b.Sets[evaluation.SetShort], evaluation.SetNewerDecisions: b.Sets[evaluation.SetNewerDecisions]}, got)
	if len(worse) < 2 {
		t.Fatalf("a weakened ranking passed: %v", worse)
	}
}
