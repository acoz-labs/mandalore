package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// evalTrial is one prompt's outcome: the expected record's 1-based rank in
// memory_recall (scoped, tool defaults) and in memory_context's injected
// records, or 0 when it is absent.
type evalTrial struct {
	Case, Expect    string
	Form, Wrapper   string
	HeldOut         bool
	Recall, Context int
	// RecallTop is memory_recall's first record for the phrasing and
	// ContextHasTop whether memory_context injected it (acceptance 1).
	RecallTop     string
	ContextHasTop bool
	// Injected counts the records memory_context injected for the prompt.
	Injected int
}

// evalReport is everything one build measured on the evaluation set.
type evalReport struct {
	Trials []evalTrial
	// NoMemory holds the injected bytes for each prompt no record answers.
	NoMemory []struct {
		Prompt  string
		HeldOut bool
		Bytes   int
	}
	// Short holds memory_context's rank of the answer to each short question.
	Short []struct {
		Prompt  string
		Context int
	}
	// Collisions holds the injected bytes for each collision prompt.
	Collisions []struct {
		Prompt string
		Bytes  int
	}
	// Session holds the injected bytes for each turn of the scripted session.
	Session []int
	// Filler, Guard, Named, EitherOr: memory_context's rank of the answer to
	// each filler-wrapped short question, generic-word guard prompt, named
	// guard prompt and "X or Y?" limit prompt.
	Filler, Guard, Named, EitherOr []evalRank
	// Generic holds the injected bytes for each generic two-word prompt.
	Generic []struct {
		Prompt string
		Bytes  int
	}
	// Newer holds, for each query matching both of a pair of same-scope
	// decisions, both records' ranks in memory_recall and memory_context.
	Newer []struct {
		Prompt                                     string
		Recall, Context, OlderRecall, OlderContext int
	}
	// OlderOnly holds memory_recall's rank of the older decision for each
	// query only it answers.
	OlderOnly []evalRank
}

// evalRank is a prompt and its answer's rank, 0 when absent.
type evalRank struct {
	Prompt string
	Rank   int
}

// recallRanks lists memory_recall's record IDs for the prompt in the
// record's scope, with the tool's defaults.
func recallRanks(t *testing.T, m *memory.Service, e testfixture.Evaluation, prompt, record string) []string {
	t.Helper()
	scope := e.Scopes[record]
	if ftsRanker != nil {
		return ftsRanks(t, scope, prompt)
	}
	p, err := m.Recall(prompt, &scope, 5, 8192)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, h := range p.Current {
		ids = append(ids, h.RecordID)
	}
	return ids
}

// ftsRanker, when set (MANDALORE_EVAL_RANKER=fts5), is a migrated SQLite
// copy of the evaluation signet whose FTS5 keyword search ranks
// memory_recall's queries instead of 2.x's scorer (#296 PR 1's
// measurement). Nothing served uses that ranking yet.
var ftsRanker *sql.DB

// ftsRanks is the keyword search's record IDs for the prompt over the
// scope and signet-wide memory, as a scoped memory_recall searches, cut at
// memory_recall's default of 5.
func ftsRanks(t *testing.T, scope memory.Scope, prompt string) []string {
	t.Helper()
	// The SQLite copy has the evaluation's own signet ID.
	if scope.Kind == "signet" {
		scope.ID = evaluation.SignetID
	}
	scopes := []string{scope.Kind + ":" + scope.ID, "signet:" + evaluation.SignetID}
	hits, err := searchindex.Keyword(context.Background(), ftsRanker, prompt, searchindex.Filter{Scopes: scopes})
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, h := range hits {
		if !slices.Contains(ids, h.OwnerID) {
			ids = append(ids, h.OwnerID)
		}
	}
	return ids[:min(len(ids), 5)]
}

var contextRecordID = regexp.MustCompile(`, (record-[a-z0-9-]+), device `)

// contextRanks lists the record IDs memory_context injected, in order.
func contextRanks(text string) []string {
	ids := []string{}
	for _, line := range strings.Split(text, "\n") {
		if m := contextRecordID.FindStringSubmatch(line); strings.HasPrefix(line, "- ") && m != nil {
			ids = append(ids, m[1])
		}
	}
	return ids
}

func rankOf(ids []string, want string) int {
	for i, id := range ids {
		if id == want {
			return i + 1
		}
	}
	return 0
}

type evalWrapper struct {
	text    string
	heldOut bool
}

func evalWrappers(e testfixture.Evaluation) []evalWrapper {
	wrappers := []evalWrapper{{"{q}", false}}
	for _, w := range e.Wrappers.Tune {
		wrappers = append(wrappers, evalWrapper{w, false})
	}
	for _, w := range e.Wrappers.HeldOut {
		wrappers = append(wrappers, evalWrapper{w, true})
	}
	return wrappers
}

// evalPrompts calls each case's phrasings with every wrapper. A prompt is held
// out when it uses the variant phrasing or a held-out wrapper, which no
// tuning decision looked at.
func evalPrompts(e testfixture.Evaluation, each func(c int, form string, text string, w evalWrapper)) {
	for i, c := range e.Cases {
		for _, form := range []struct{ name, text string }{{"question", c.Question}, {"paraphrase", c.Paraphrase}, {"variant", c.Variant}} {
			for _, w := range evalWrappers(e) {
				each(i, form.name, form.text, w)
			}
		}
	}
}

// heldOutRequested reports whether a run may compute the held-out split. It is
// computed once, after the code is frozen (docs/retrieval.md#evaluation-set),
// so every other run, bin/ci's included, scores the tuning split alone.
func heldOutRequested() bool { return os.Getenv("MANDALORE_EVAL_HELDOUT") == "1" }

// runEvaluation scores testdata/context-eval.json: memory_recall on each
// case's phrasings in the record's scope, memory_context on each
// prompt, on the prompts no record answers and on the scripted session.
func runEvaluation(t *testing.T, m *memory.Service, e testfixture.Evaluation) evalReport {
	t.Helper()
	var report evalReport
	recalled := map[string][]string{}
	evalPrompts(e, func(i int, form, text string, w evalWrapper) {
		c := e.Cases[i]
		if (form == "variant" || w.heldOut) && !heldOutRequested() {
			return
		}
		if _, ok := recalled[text]; !ok {
			recalled[text] = recallRanks(t, m, e, text, c.Expect)
		}
		top := ""
		if r := recalled[text]; len(r) > 0 {
			top = r[0]
		}
		injected := contextRanks(contextFor(t, m, "prompt", strings.ReplaceAll(w.text, "{q}", text)))
		report.Trials = append(report.Trials, evalTrial{Case: c.Name, Expect: c.Expect, Form: form, Wrapper: w.text, HeldOut: form == "variant" || w.heldOut,
			Recall: rankOf(recalled[text], c.Expect), Context: rankOf(injected, c.Expect), RecallTop: top, ContextHasTop: top != "" && rankOf(injected, top) > 0, Injected: len(injected)})
	})
	for _, set := range []struct {
		prompts []string
		heldOut bool
	}{{e.NoMemory.Tune, false}, {e.NoMemory.HeldOut, true}} {
		if set.heldOut && !heldOutRequested() {
			continue
		}
		for _, prompt := range set.prompts {
			report.NoMemory = append(report.NoMemory, struct {
				Prompt  string
				HeldOut bool
				Bytes   int
			}{prompt, set.heldOut, len(contextFor(t, m, "prompt", prompt))})
		}
	}
	for _, s := range e.Short.Tune {
		report.Short = append(report.Short, struct {
			Prompt  string
			Context int
		}{s.Prompt, rankOf(contextRanks(contextFor(t, m, "prompt", s.Prompt)), s.Expect)})
	}
	for _, prompt := range e.Collisions.Tune {
		report.Collisions = append(report.Collisions, struct {
			Prompt string
			Bytes  int
		}{prompt, len(contextFor(t, m, "prompt", prompt))})
	}
	for _, prompt := range e.Session {
		report.Session = append(report.Session, len(contextFor(t, m, "prompt", prompt)))
	}
	for _, s := range e.FillerShort.Tune {
		prompt := strings.ReplaceAll(e.FillerShort.Wrapper, "{q}", s.Prompt)
		report.Filler = append(report.Filler, evalRank{prompt, rankOf(contextRanks(contextFor(t, m, "prompt", prompt)), s.Expect)})
	}
	for _, s := range e.GenericGuard.Tune {
		report.Guard = append(report.Guard, evalRank{s.Prompt, rankOf(contextRanks(contextFor(t, m, "prompt", s.Prompt)), s.Expect)})
	}
	for _, s := range e.NamedGuard.Tune {
		report.Named = append(report.Named, evalRank{s.Prompt, rankOf(contextRanks(contextFor(t, m, "prompt", s.Prompt)), s.Expect)})
	}
	for _, s := range e.EitherOrLimit.Tune {
		report.EitherOr = append(report.EitherOr, evalRank{s.Prompt, rankOf(contextRanks(contextFor(t, m, "prompt", s.Prompt)), s.Expect)})
	}
	for _, prompt := range e.GenericTwoWord.Tune {
		report.Generic = append(report.Generic, struct {
			Prompt string
			Bytes  int
		}{prompt, len(contextFor(t, m, "prompt", prompt))})
	}
	for _, q := range e.NewerDecisions.Tune {
		recalled, injected := recallRanks(t, m, e, q.Prompt, q.Expect), contextRanks(contextFor(t, m, "prompt", q.Prompt))
		report.Newer = append(report.Newer, struct {
			Prompt                                     string
			Recall, Context, OlderRecall, OlderContext int
		}{q.Prompt, rankOf(recalled, q.Expect), rankOf(injected, q.Expect), rankOf(recalled, q.Older), rankOf(injected, q.Older)})
	}
	for _, q := range e.NewerDecisions.OlderOnly {
		report.OlderOnly = append(report.OlderOnly, evalRank{q.Prompt, rankOf(recallRanks(t, m, e, q.Prompt, q.Expect), q.Expect)})
	}
	return report
}

// evalRates is one split's hit rates (percent) and prompt count.
type evalRates struct {
	Context1, Context3, Recall1, Recall3 float64
	Prompts, Queries                     int
}

func rates(trials []evalTrial, keep func(evalTrial) bool) evalRates {
	var r evalRates
	var c1, c3, r1, r3 int
	for _, tr := range trials {
		if !keep(tr) {
			continue
		}
		r.Prompts++
		c1 += b2i(tr.Context == 1)
		c3 += b2i(tr.Context >= 1 && tr.Context <= 3)
		// memory_recall is scored once per phrasing: on the bare prompt.
		if tr.Wrapper == "{q}" {
			r.Queries++
			r1 += b2i(tr.Recall == 1)
			r3 += b2i(tr.Recall >= 1 && tr.Recall <= 3)
		}
	}
	r.Context1, r.Context3 = pct(c1, r.Prompts), pct(c3, r.Prompts)
	r.Recall1, r.Recall3 = pct(r1, r.Queries), pct(r3, r.Queries)
	return r
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func pct(k, n int) float64 { return 100 * float64(k) / max(float64(n), 1) }

func average(bytes []int) float64 {
	total := 0
	for _, b := range bytes {
		total += b
	}
	return float64(total) / max(float64(len(bytes)), 1)
}

func shortHits(r evalReport) int {
	hits := 0
	for _, s := range r.Short {
		hits += b2i(s.Context >= 1 && s.Context <= 3)
	}
	return hits
}

// top3 counts the prompts whose answer is in the top 3.
func top3(ranks []evalRank) int {
	hits := 0
	for _, s := range ranks {
		hits += b2i(s.Rank >= 1 && s.Rank <= 3)
	}
	return hits
}

func genericInjected(r evalReport) int {
	injected := 0
	for _, g := range r.Generic {
		injected += b2i(g.Bytes > 0)
	}
	return injected
}

// newerFirst counts the pair queries where the newer decision ranks first in
// memory_recall and in memory_context.
func newerFirst(r evalReport) (recall, context int) {
	for _, n := range r.Newer {
		recall += b2i(n.Recall == 1)
		context += b2i(n.Context == 1)
	}
	return recall, context
}

func collisionsInjected(r evalReport) int {
	injected := 0
	for _, c := range r.Collisions {
		injected += b2i(c.Bytes > 0)
	}
	return injected
}

func logReport(t *testing.T, r evalReport) {
	t.Helper()
	for _, split := range []struct {
		name string
		keep func(evalTrial) bool
	}{{"tune", func(tr evalTrial) bool { return !tr.HeldOut }}, {"held-out", func(tr evalTrial) bool { return tr.HeldOut }}, {"all", func(evalTrial) bool { return true }}} {
		if split.name != "tune" && !heldOutRequested() {
			continue
		}
		x := rates(r.Trials, split.keep)
		t.Logf("%-8s memory_context top-1 %5.1f%% top-3 %5.1f%% (%d prompts); memory_recall top-1 %5.1f%% top-3 %5.1f%% (%d queries)",
			split.name, x.Context1, x.Context3, x.Prompts, x.Recall1, x.Recall3, x.Queries)
	}
	injected, heldOut, heldOutInjected := 0, 0, 0
	for _, n := range r.NoMemory {
		injected += b2i(n.Bytes > 0)
		if n.HeldOut {
			heldOut++
			heldOutInjected += b2i(n.Bytes > 0)
		}
	}
	t.Logf("false injection %d of %d no-memory prompts (%.1f%%; held out %d of %d)", injected, len(r.NoMemory), pct(injected, len(r.NoMemory)), heldOutInjected, heldOut)
	t.Logf("short questions: answer in memory_context's top 3 for %d of %d", shortHits(r), len(r.Short))
	t.Logf("collision prompts: injected on %d of %d", collisionsInjected(r), len(r.Collisions))
	t.Logf("filler-wrapped short questions: answer in memory_context's top 3 for %d of %d", top3(r.Filler), len(r.Filler))
	t.Logf("generic two-word prompts: injected on %d of %d; guard prompts: answer in the top 3 for %d of %d", genericInjected(r), len(r.Generic), top3(r.Guard), len(r.Guard))
	t.Logf("named guard prompts: answer in the top 3 for %d of %d", top3(r.Named), len(r.Named))
	t.Logf("\"X or Y?\" limit prompts: answer in the top 3 for %d of %d", top3(r.EitherOr), len(r.EitherOr))
	nr, nc := newerFirst(r)
	t.Logf("newer decisions: newer first in memory_recall %d of %d, in memory_context %d of %d; older-only queries find the older in recall's top 3 %d of %d", nr, len(r.Newer), nc, len(r.Newer), top3(r.OlderOnly), len(r.OlderOnly))
	maxBytes := 0
	for _, b := range r.Session {
		maxBytes = max(maxBytes, b)
	}
	t.Logf("scripted session: %.0f injected bytes per prompt on average over %d turns, at most %d", average(r.Session), len(r.Session), maxBytes)
}

// TestContextSelectionEvaluation is #227's checked-in evaluation (acceptance
// 1, 2 and 4). Set MANDALORE_EVAL_REPORT to a file to write the whole report
// as JSON for a per-case comparison between two builds.
func TestContextSelectionEvaluation(t *testing.T) {
	if raceEnabled {
		t.Skip("bin/ci runs the evaluation on a plain build; it is deterministic, and slow under the race detector")
	}
	m, e := testfixture.LoadEvaluation(t, "testdata/context-eval.json")
	m.CacheReads() // as the server does
	if os.Getenv("MANDALORE_EVAL_RANKER") == "fts5" {
		set := e
		db, err := evaluation.Build(&set, filepath.Join(t.TempDir(), "signet.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		store, err := db.Store()
		if err != nil {
			t.Fatal(err)
		}
		ftsRanker = store.DB().Reader()
		defer func() { ftsRanker = nil }()
	}
	r := runEvaluation(t, m, e)
	if path := os.Getenv("MANDALORE_EVAL_REPORT"); path != "" {
		data, _ := json.MarshalIndent(r, "", " ")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	logReport(t, r)
	if ftsRanker != nil {
		t.Log("MANDALORE_EVAL_RANKER=fts5: a measurement, not checked against the floors")
		return
	}
	assertEvaluation(t, r)
}
