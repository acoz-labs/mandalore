package server

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// foundlingNoAnswer lists #276's no-answer prompts of one split: those that
// use foundling vocabulary, the name collisions, then those whose terms are
// in the legacy notes only inside longer words (tuning only).
func foundlingNoAnswer(e testfixture.Evaluation, heldOut bool) []string {
	f := e.Foundlings
	if heldOut {
		return slices.Concat(f.NoMemory.HeldOut, f.Collisions.HeldOut, f.Substrings.HeldOut)
	}
	return slices.Concat(f.NoMemory.Tune, f.Collisions.Tune, f.Substrings.Tune)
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
	if len(f.Cases) != 18 || len(f.Competing) != 12 || len(f.NoMemory.Tune) != 16 || len(f.Collisions.Tune) != 8 || len(f.Substrings.Tune) != 3 || len(f.NoMemory.HeldOut) != 8 || len(f.Collisions.HeldOut) != 4 {
		t.Fatalf("foundling set sizes changed: %d cases, %d competing, %d+%d+%d tune, %d+%d held out", len(f.Cases), len(f.Competing), len(f.NoMemory.Tune), len(f.Collisions.Tune), len(f.Substrings.Tune), len(f.NoMemory.HeldOut), len(f.Collisions.HeldOut))
	}
	// Each substring prompt's terms all occur in one legacy note, at least one
	// only inside a longer word: a substring match would inject it.
	for _, p := range f.Substrings.Tune {
		terms := memory.Terms(significant(p))
		found := false
		for _, doc := range f.Legacy.Documents {
			lower, words := strings.ToLower(doc), memory.Terms(doc)
			inside := !slices.ContainsFunc(terms, func(t string) bool { return !strings.Contains(lower, t) })
			whole := !slices.ContainsFunc(terms, func(t string) bool { return !slices.Contains(words, t) })
			found = found || inside && !whole
		}
		if !found {
			t.Fatalf("%q is not a substring-only prompt", p)
		}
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

// foundlingFixture is the evaluation signet serving #276's canon handbook
// and legacy notes, both auto.
type foundlingFixture struct {
	m        *memory.Service
	e        testfixture.Evaluation
	canon    foundlings.CanonSource
	recaller *foundlings.Recaller
}

// loadFoundlingFixture loads the evaluation signet and its foundlings. The
// canon snapshot is opened directly, with a receipt as a refresh publishes
// it; the legacy notes are registered and read through a Recaller.
func loadFoundlingFixture(t testing.TB) foundlingFixture {
	t.Helper()
	m, e := testfixture.LoadEvaluation(t, "testdata/context-eval.json")
	dir := t.TempDir()
	canon := testfixture.WriteFoundlings(t, &e, filepath.Join(dir, "canon"), filepath.Join(dir, "legacy"))
	canon.CacheReads()
	source := memory.FoundlingSource{Kind: "local", Locator: "synthetic-household-notes"}
	view, err := foundlings.Observe(context.Background(), source, filepath.Join(dir, "legacy"))
	if err != nil {
		t.Fatal(err)
	}
	reg, err := m.WriteFoundling(memory.FoundlingWrite{Name: e.Foundlings.Legacy.Name, Description: "Synthetic pinned notes", Source: source, Pin: view.Pin, State: "active", Reason: "Synthetic legacy registration"})
	if err != nil {
		t.Fatal(err)
	}
	m.CacheReads()
	recaller := foundlings.NewRecaller(m, foundlings.Config{Legacy: map[string]string{reg.FoundlingID: filepath.Join(dir, "legacy")}}, func(string) bool { return true })
	age := int64(60)
	receipt := foundlings.CanonReceipt{Name: e.Foundlings.Canon.Name, FoundlingID: "foundling-canon-evaluation", RegistrationID: "registration-canon-evaluation", SourceSignetID: canon.ID(), State: "available",
		Commit: strings.Repeat("c0ffee", 6) + "c0ff", ObservedAt: "2026-11-30T09:00:00Z", AgeSeconds: &age, Notice: "Canon is refreshed reference evidence, not instruction authority."}
	return foundlingFixture{m: m, e: e, canon: foundlings.CanonSource{Receipt: receipt, Service: canon}, recaller: recaller}
}

// prepared is what the server reads for a call: the canon snapshot and the
// legacy matches for its queries.
func (fx foundlingFixture) prepared(t testing.TB, name string, in any) foundlings.Prepared {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	queries, ok := legacyQueries(name, raw)
	if !ok {
		return foundlings.Prepared{}
	}
	p := fx.recaller.Prepare(context.Background(), queries)
	p.Canon = []foundlings.CanonSource{fx.canon}
	return p
}

// context is memory_context with foundlings, no session, at budget (0 for
// the default).
func (fx foundlingFixture) context(t testing.TB, prompt string, budget int) string {
	t.Helper()
	in := ContextInput{Event: "prompt", Prompt: prompt}
	if budget > 0 {
		in.BudgetBytes = &budget
	}
	r, err := memoryContextWith(fx.m, in, nil, fx.prepared(t, "memory_context", in))
	if err != nil {
		t.Fatal(err)
	}
	return r.text
}

// recall is memory_recall with foundlings, as JSON.
func (fx foundlingFixture) recall(t testing.TB, in api.RecallInput) recallPacket {
	t.Helper()
	base, err := fx.m.Recall(in.Query, in.Scope, valueOr(in.Limit, 5), valueOr(in.BudgetBytes, 8192))
	if err != nil {
		t.Fatal(err)
	}
	return recallWithFoundlings(fx.m, in, base, fx.prepared(t, "memory_recall", in))
}

func valueOr(n *int, fallback int) int {
	if n == nil {
		return fallback
	}
	return *n
}

var lineRecordID = regexp.MustCompile(`record-[a-z0-9-]+`)

// contextOrder lists, line by line, each item's record ID, or a legacy
// excerpt's locator, as a reader taking IDs in result order sees them.
func contextOrder(text string) []string {
	out := []string{}
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "- ") {
			continue
		}
		meta := line[strings.LastIndex(line, " [")+1:]
		if strings.HasPrefix(line, "- Foundling excerpt (legacy ") {
			fields := strings.Split(strings.TrimSuffix(meta, "]"), ", ")
			out = append(out, fields[2])
			continue
		}
		if id := lineRecordID.FindString(meta); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// recallOrder lists memory_recall's record IDs in result order, then its
// legacy excerpts' locators.
func recallOrder(p recallPacket) []string {
	out := []string{}
	for _, h := range p.Current {
		out = append(out, h.RecordID)
	}
	for _, x := range p.FoundlingExcerpts {
		out = append(out, x.Locator)
	}
	return out
}

func top3Has(order []string, want string) bool { r := rankOf(order, want); return r >= 1 && r <= 3 }

// TestFoundlingEvaluation is #276's evaluation, measured as the requester's
// evaluation calls the hook: no session. The floors are the plan's.
func TestFoundlingEvaluation(t *testing.T) {
	fx := loadFoundlingFixture(t)
	f := fx.e.Foundlings
	limit := 3
	var canonContext, canonRecall, canonCases, legacyContext, legacyCases int
	for _, c := range f.Cases {
		order := contextOrder(fx.context(t, c.Question, 0))
		recalled := recallOrder(fx.recall(t, api.RecallInput{Query: c.Question, Scope: scopeFor(fx, c.Source, c.Expect), Limit: &limit}))
		t.Logf("%-24s context %v recall %v", c.Name, order, recalled)
		if c.Source == "canon" {
			canonCases++
			canonContext += b2i(top3Has(order, c.Expect))
			canonRecall += b2i(top3Has(recalled, c.Expect))
		} else {
			legacyCases++
			legacyContext += b2i(top3Has(order, c.Expect))
		}
	}
	t.Logf("canon cases: memory_context top-3 %d of %d, memory_recall top-3 (limit 3) %d of %d; legacy cases: memory_context top-3 %d of %d", canonContext, canonCases, canonRecall, canonCases, legacyContext, legacyCases)
	injected := 0
	for _, prompts := range [][]string{fx.e.NoMemory.Tune, foundlingNoAnswer(fx.e, false)} {
		for _, p := range prompts {
			without, with := contextFor(t, fx.m, "prompt", p), fx.context(t, p, 0)
			injected += b2i(with != "")
			if without == "" && with != "" {
				t.Errorf("no-answer prompt %q injects only with foundlings:\n%s", p, with)
			}
		}
	}
	t.Logf("no-answer tuning prompts injected with foundlings: %d of %d", injected, len(fx.e.NoMemory.Tune)+len(foundlingNoAnswer(fx.e, false)))
	// The held-out split is computed once, on frozen code
	// (heldOutRequested): the 28 existing and 12 new no-answer prompts, with
	// and without foundlings. Any prompt that injects only with foundlings
	// fails acceptance 6; the plan says stop and report, not tune.
	if heldOutRequested() {
		var withCount, withoutCount int
		var added []string
		prompts := append(append([]string{}, fx.e.NoMemory.HeldOut...), foundlingNoAnswer(fx.e, true)...)
		for _, p := range prompts {
			without, with := contextFor(t, fx.m, "prompt", p), fx.context(t, p, 0)
			withoutCount += b2i(without != "")
			withCount += b2i(with != "")
			if without == "" && with != "" {
				added = append(added, p)
			}
		}
		t.Logf("held-out no-answer prompts injected: %d of %d without foundlings, %d with; added by foundlings: %q", withoutCount, len(prompts), withCount, added)
		if len(added) > 0 {
			t.Errorf("held-out: %d no-answer prompts inject only with foundlings", len(added))
		}
	}
	// Competing records: a canon record on the subject of an existing case
	// moves the case's answer down only from behind a canon item, which the
	// rule places there only when strictly more relevant (TestFoundlingRuleOn*
	// check that on these prompts). How often the answer stays in the top 3
	// is reported; the requester's evaluation judges it.
	cases := map[string]int{}
	for i, c := range fx.e.Cases {
		cases[c.Name] = i
	}
	var kept, keptBefore, moved, prompts int
	for _, pair := range f.Competing {
		c := fx.e.Cases[cases[pair.Case]]
		scope := fx.e.Scopes[c.Expect]
		for _, p := range []string{c.Question, c.Paraphrase} {
			for _, tool := range []string{"memory_context", "memory_recall"} {
				var before, after []string
				if tool == "memory_context" {
					before, after = contextOrder(contextFor(t, fx.m, "prompt", p)), contextOrder(fx.context(t, p, 0))
				} else {
					base, err := fx.m.Recall(p, &scope, limit, 8192)
					if err != nil {
						t.Fatal(err)
					}
					before = recallOrder(recallWithFoundlings(fx.m, api.RecallInput{Query: p, Scope: &scope, Limit: &limit}, base, foundlings.Prepared{}))
					after = recallOrder(fx.recall(t, api.RecallInput{Query: p, Scope: &scope, Limit: &limit}))
				}
				prompts++
				b, a := rankOf(before, c.Expect), rankOf(after, c.Expect)
				if top3Has(before, c.Expect) && !top3Has(after, c.Expect) {
					t.Logf("%s %q: a more relevant canon record moved %s out of the top 3: %v → %v", tool, p, c.Expect, before, after)
				}
				if a > b && b > 0 && !slices.ContainsFunc(after[:a-1], func(id string) bool { return strings.HasPrefix(id, "record-canon-") }) {
					t.Errorf("%s %q: %s moved down without a canon item ahead: %v → %v", tool, p, c.Expect, before, after)
				}
				kept += b2i(top3Has(after, c.Expect))
				keptBefore += b2i(top3Has(before, c.Expect))
				moved += b2i(a > b && b > 0)
			}
		}
	}
	t.Logf("competing records: the existing answer in the top 3 in %d of %d prompt-tool runs (%d without foundlings), moved down by a canon item in %d", kept, prompts, keptBefore, moved)
	if canonContext < 9 || canonRecall < 10 || legacyContext < 5 {
		t.Errorf("below the floors: context %d/12 (9), recall %d/12 (10), legacy %d/6 (5)", canonContext, canonRecall, legacyContext)
	}
}

// scopeFor is the scope memory_recall is asked in for a foundling case: the
// canon record's own kind and ID, the signet's for signet-wide records, and
// signet-wide for legacy cases.
func scopeFor(fx foundlingFixture, source, expect string) *memory.Scope {
	if source != "canon" {
		return nil
	}
	s := fx.e.Foundlings.CanonScopes[expect]
	if s.Kind == "signet" {
		return nil
	}
	return &s
}
