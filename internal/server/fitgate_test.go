package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/retrieval"
	"github.com/acoz-labs/mandalore/internal/strictjson"
)

// fittedBand is the half-width around the threshold where a configured
// second stage is asked.
const fittedBand = 0.05

// TestFitGate is the opt-in fitting run (docs/development.md), never in
// bin/ci: the public tuning split's prompts, each prompt's signals from the
// real embedding model, fitted to whether the prompt has an answer. The
// threshold keeps false injections within what the rules gate makes on
// the same prompts with the same ranking. MANDALORE_FIT_GATE_EMBEDDER names
// a file holding an "embedder" object; MANDALORE_FIT_GATE_OUT, when set,
// is where the parameters are written (internal/retrieval/fitted-gate.json
// to ship them).
func TestFitGate(t *testing.T) {
	file := os.Getenv("MANDALORE_FIT_GATE_EMBEDDER")
	if file == "" {
		t.Skip("set MANDALORE_FIT_GATE_EMBEDDER to an embedder object file to fit the gate")
	}
	// Its own signet, not evalSignet's: this run is opt-in, so bin/ci's
	// plain-build step has nothing to run.
	set, err := evaluation.Load(evalSetPath)
	if err != nil {
		t.Fatal(err)
	}
	m, err := evaluation.Build(&set, filepath.Join(t.TempDir(), "signet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	m.CacheReads()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var cfg embedder.Config
	if err := strictjson.Decode(raw, &cfg, 1<<16); err != nil {
		t.Fatal(err)
	}
	sup, err := embedder.NewSupervisor(&cfg, embedtest.ShortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	sup.Start()
	t.Cleanup(sup.Stop)
	for deadline := time.Now().Add(3 * time.Minute); !sup.Status().Up; time.Sleep(100 * time.Millisecond) {
		if st := sup.Status(); st.Refused || time.Now().After(deadline) {
			t.Fatalf("embedder not up: %s", st.Message)
		}
	}
	e, err := hybridEvalEngine(context.Background(), m, sup.Client())
	if err != nil {
		t.Fatal(err)
	}
	var examples []retrieval.Example
	rulesFalse, skipped := 0, 0
	for _, q := range evaluation.Questions(&set, false) {
		if q.Set == evaluation.SetSession {
			continue
		}
		s, ok, err := e.PromptSignals(q.Prompt)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			// The fitted gate leaves this prompt to the rules.
			skipped++
			continue
		}
		answer := q.Expect != ""
		if !answer {
			if _, bytes, err := e.Context(q.Prompt); err != nil {
				t.Fatal(err)
			} else if bytes > 0 {
				rulesFalse++
			}
		}
		examples = append(examples, retrieval.Example{Signals: s, Answer: answer})
	}
	if e.Fallbacks() > 0 {
		t.Fatalf("%d prompts fell back to keyword-only; the fit needs every prompt ranked by meaning", e.Fallbacks())
	}
	fit, err := retrieval.Fit(examples, rulesFalse, fittedBand)
	if err != nil {
		t.Fatal(err)
	}
	fit.Version, fit.ModelVersion, fit.SetSHA256 = "fitted-1", sup.Version(), set.SHA256
	if err := fit.Validate(); err != nil {
		t.Fatal(err)
	}
	answered, answerless, kept, falseInj := 0, 0, 0, 0
	for _, ex := range examples {
		in := fit.Score(ex.Signals) >= fit.Threshold
		if ex.Answer {
			answered++
			if in {
				kept++
			}
		} else {
			answerless++
			if in {
				falseInj++
			}
		}
	}
	t.Logf("%d prompts (%d with answers, %d without; %d left to the rules); rules gate false injections %d; fitted gate passes %d answered, %d false",
		len(examples), answered, answerless, skipped, rulesFalse, kept, falseInj)
	curve, _ := json.Marshal(retrieval.Curve(fit, examples))
	t.Logf("curve: %s", curve)
	out, err := json.MarshalIndent(fit, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("parameters: %s", out)
	if path := os.Getenv("MANDALORE_FIT_GATE_OUT"); path != "" {
		if err := os.WriteFile(path, append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
