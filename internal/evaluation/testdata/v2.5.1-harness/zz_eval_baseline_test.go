package server

// bin/eval-baseline copies this file and evaluation.go beside it, with
// internal/evaluation's set.go and run.go, into a v2.5.1 worktree. It runs
// v2.5.1's own memory_recall and memory_context code, unchanged, over every
// question of the grown set file and writes one JSON line per question.

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

func TestEvaluationBaselineRun(t *testing.T) {
	out := os.Getenv("MANDALORE_BASELINE_OUT")
	if out == "" {
		t.Skip("set MANDALORE_BASELINE_OUT")
	}
	m, _ := testfixture.LoadEvaluation(t, "testdata/context-eval.json")
	m.CacheReads() // as the server does
	set, err := evaluation.Load("testdata/context-eval.json")
	if err != nil {
		t.Fatal(err)
	}
	set.Revisions(m.ID())
	results, err := evaluation.Run(EvaluationEngine(m), evaluation.Questions(&set, true))
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, r := range results {
		if err := enc.Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(out, b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
}
