package server

import (
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// foundlingNoAnswer lists #276's no-answer prompts of one split: those that
// use foundling vocabulary, then the name collisions.
func foundlingNoAnswer(e testfixture.Evaluation, heldOut bool) []string {
	f := e.Foundlings
	if heldOut {
		return append(append([]string{}, f.NoMemory.HeldOut...), f.Collisions.HeldOut...)
	}
	return append(append([]string{}, f.NoMemory.Tune...), f.Collisions.Tune...)
}

// injectedWithout counts the prompts memory_context injects on with no
// foundlings, as the requester's evaluation calls it: no session.
func injectedWithout(t *testing.T, m *memory.Service, prompts []string) (injected []string) {
	t.Helper()
	for _, p := range prompts {
		if contextFor(t, m, "prompt", p) != "" {
			injected = append(injected, p)
		}
	}
	return injected
}

// TestFoundlingEvaluationBaseline records, on the primary signet alone, what
// #276's prompts get before foundlings exist: no foundling case can be
// answered, and the no-answer prompts' injection count without foundlings.
func TestFoundlingEvaluationBaseline(t *testing.T) {
	m, e := testfixture.LoadEvaluation(t, "testdata/context-eval.json")
	m.CacheReads()
	f := e.Foundlings
	if len(f.Cases) != 18 || len(f.Competing) != 12 || len(f.NoMemory.Tune) != 16 || len(f.Collisions.Tune) != 8 || len(f.NoMemory.HeldOut) != 8 || len(f.Collisions.HeldOut) != 4 {
		t.Fatalf("foundling set sizes changed: %d cases, %d competing, %d+%d tune, %d+%d held out", len(f.Cases), len(f.Competing), len(f.NoMemory.Tune), len(f.Collisions.Tune), len(f.NoMemory.HeldOut), len(f.Collisions.HeldOut))
	}
	old := injectedWithout(t, m, e.NoMemory.Tune)
	added := injectedWithout(t, m, foundlingNoAnswer(e, false))
	t.Logf("without foundlings: existing no-memory tuning prompts injected %d of %d; foundling no-answer tuning prompts injected %d of %d %q", len(old), len(e.NoMemory.Tune), len(added), len(foundlingNoAnswer(e, false)), added)
	for _, c := range f.Cases {
		for _, p := range []string{c.Question, c.Paraphrase} {
			if ranks := contextRanks(contextFor(t, m, "prompt", p)); rankOf(ranks, c.Expect) != 0 {
				t.Fatalf("%s: the primary signet answers a foundling case", c.Name)
			}
		}
	}
}
