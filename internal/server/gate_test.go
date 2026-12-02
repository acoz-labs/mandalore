package server

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/retrieval"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// The gate is the rules gate unless configured; the fitted gate needs an
// embedder of the model its fit was made for, and a second stage needs the
// fitted gate.
func TestGateConfig(t *testing.T) {
	fit, err := retrieval.Fitted()
	if err != nil {
		t.Fatal(err)
	}
	sig := testfixture.NewServerSignet(t, "gateconfig")
	matching := &embedder.Config{Endpoint: "http://127.0.0.1:9", ModelVersion: fit.ModelVersion}
	other := &embedder.Config{Endpoint: "http://127.0.0.1:9", ModelVersion: "another-model"}
	judge := &embedder.Config{Endpoint: "http://127.0.0.1:10", ModelVersion: "synthetic-judge"}
	for _, c := range []struct {
		name    string
		embed   *embedder.Config
		gate    *GateConfig
		refusal string
	}{
		{"no gate", nil, nil, ""},
		{"rules", nil, &GateConfig{Kind: "rules"}, ""},
		{"fitted", matching, &GateConfig{Kind: "fitted"}, ""},
		{"fitted with a second stage", matching, &GateConfig{Kind: "fitted", SecondStage: judge}, ""},
		{"an unknown kind", matching, &GateConfig{Kind: "learned"}, "kind must be"},
		{"rules with a second stage", matching, &GateConfig{Kind: "rules", SecondStage: judge}, "needs the fitted gate"},
		{"fitted without an embedder", nil, &GateConfig{Kind: "fitted"}, "needs an embedder"},
		{"fitted for another model", other, &GateConfig{Kind: "fitted"}, "needs a refit"},
		{"a bad second stage", matching, &GateConfig{Kind: "fitted", SecondStage: &embedder.Config{Endpoint: "http://192.0.2.1:1"}}, "second_stage"},
	} {
		cfg := testConfig(t, sig)
		cfg.Embedder, cfg.Gate = c.embed, c.gate
		err := cfg.Validate()
		if c.refusal == "" && err != nil || c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal)) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// gateSignet is a signet with three records, and a gate input for prompt
// with the given meaning ranking.
func gateSignet(t *testing.T) (*memory.Service, []string) {
	t.Helper()
	sig := testfixture.NewServerSignet(t, "gate")
	m := openSignetService(t, sig)
	t.Cleanup(func() { m.Close() })
	ids := rememberAll(t, m,
		synthWrite("Cedar raised beds", "The garden beds are cedar."),
		synthWrite("Orchard ladder", "The orchard ladder hangs in the shed."),
		synthWrite("Compost rota", "Turn the compost on Sundays."))
	return m, ids
}

func gateInputFor(t *testing.T, m *memory.Service, prompt string, ids []string, cosines []float64) gateInput {
	t.Helper()
	packets, _, _, err := recallPrompt(m, prompt)
	if err != nil {
		t.Fatal(err)
	}
	return gateInput{m: m, prompt: prompt, packets: packets, meaning: meaning{ids: ids, cosines: cosines}}
}

// byCosine scores only the best cosine: 0.9 injects, 0.1 skips, 0.5 is
// unsure (the band is 0.1 around 0.5).
var byCosine = retrieval.FittedGate{Version: "fitted-test", ModelVersion: "synthetic", Weights: [4]float64{10, 0, 0, 0}, Bias: -5, Threshold: 0.5, Band: 0.1}

func recordIDs(rs []memory.Revision) []string {
	out := []string{}
	for _, r := range rs {
		out = append(out, r.RecordID)
	}
	return out
}

// The fitted gate decides on its score alone: a high score injects, with
// meaning search adding a record keyword search didn't match; a low one
// gives nothing even where the rules would inject; without a meaning
// ranking it is the rules gate.
func TestFittedGateDecides(t *testing.T) {
	m, ids := gateSignet(t)
	cedar, ladder := ids[0], ids[1]
	g := fittedGate{fit: byCosine}
	in := gateInputFor(t, m, "Which garden beds are cedar?", []string{cedar, ladder}, []float64{0.9, 0.3})
	got, _ := g.Choose(in)
	if r := recordIDs(got); len(r) != 2 || r[0] != cedar || r[1] != ladder {
		t.Errorf("inject: %v", r)
	}
	in.meaning.cosines = []float64{0.1, 0.05}
	if got, conflicts := g.Choose(in); len(got) != 0 || len(conflicts) != 0 {
		t.Errorf("skip: %v %v", recordIDs(got), conflicts)
	}
	if rules, _ := (rulesGate{}).Choose(in); len(rules) == 0 {
		t.Fatal("the rules would inject here; the skip shows nothing")
	}
	in.meaning = meaning{}
	rules, _ := (rulesGate{}).Choose(in)
	if got, _ := g.Choose(in); !slices.Equal(recordIDs(got), recordIDs(rules)) {
		t.Errorf("no meaning ranking: %v, rules %v", recordIDs(got), recordIDs(rules))
	}
	// A prompt with no significant term gets nothing, as under the rules.
	if got, _ := g.Choose(gateInputFor(t, m, "ok thanks", []string{cedar}, []float64{0.9})); len(got) != 0 {
		t.Errorf("no terms: %v", recordIDs(got))
	}
}

// An unsure score: without a second stage the threshold decides; with one,
// the top three candidates are asked at once and only those it answers yes
// for in time are kept; any error or a timeout is no.
func TestFittedGateSecondStage(t *testing.T) {
	m, ids := gateSignet(t)
	cedar, ladder, compost := ids[0], ids[1], ids[2]
	prompt := "Which garden beds are cedar?"
	unsure := func(c float64) gateInput {
		return gateInputFor(t, m, prompt, []string{cedar, ladder, compost}, []float64{c, 0.2})
	}
	plain := fittedGate{fit: byCosine}
	if got, _ := plain.Choose(unsure(0.52)); len(got) == 0 {
		t.Error("just over the threshold, without a second stage: nothing")
	}
	if got, _ := plain.Choose(unsure(0.48)); len(got) != 0 {
		t.Errorf("just under the threshold, without a second stage: %v", recordIDs(got))
	}
	var asked atomic.Int32
	judge := func(answer func(text string) (bool, error)) fittedGate {
		return fittedGate{fit: byCosine, deadline: 100 * time.Millisecond, judge: func(_ context.Context, p, text string) (bool, error) {
			asked.Add(1)
			if p != prompt {
				t.Errorf("asked about %q", p)
			}
			return answer(text)
		}}
	}
	yesToCedar := judge(func(text string) (bool, error) { return strings.Contains(text, "cedar"), nil })
	if got, _ := yesToCedar.Choose(unsure(0.48)); !slices.Equal(recordIDs(got), []string{cedar}) {
		t.Errorf("second stage yes to one: %v", recordIDs(got))
	}
	if n := asked.Load(); n != 3 {
		t.Errorf("asked about %d candidates, want 3", n)
	}
	// A clear inject asks nothing.
	asked.Store(0)
	if yesToCedar.Choose(unsure(0.9)); asked.Load() != 0 {
		t.Error("a clear score asked the second stage")
	}
	failing := judge(func(string) (bool, error) { return true, errors.New("synthetic failure") })
	if got, conflicts := failing.Choose(unsure(0.52)); len(got) != 0 || len(conflicts) != 0 {
		t.Errorf("errors count as no: %v", recordIDs(got))
	}
	slow := judge(func(string) (bool, error) { time.Sleep(300 * time.Millisecond); return true, nil })
	start := time.Now()
	if got, _ := slow.Choose(unsure(0.52)); len(got) != 0 {
		t.Errorf("a timeout counts as no: %v", recordIDs(got))
	}
	if time.Since(start) > 2*time.Second {
		t.Error("the second stage held the prompt past its deadline")
	}
}

// memory_context uses the configured gate with meaning search's scores:
// one that always skips gives nothing where the rules inject, one that
// always injects gives the record.
func TestMemoryContextUsesTheConfiguredGate(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "gatecontext")
	m := openSignetService(t, sig)
	rememberAll(t, m, synthWrite("Cedar raised beds", "The garden beds are cedar."))
	m.Close()
	f := newFakeEndpoint(t)
	// The gate is switched through one installed before the server starts,
	// so no handler reads a field the test writes.
	s, err := newServer(embedConfig(t, f, "synthetic-v1", sig), io.Discard, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	sw := &switchGate{}
	sw.set(rulesGate{})
	s.gate = sw
	startUntilCleanup(t, context.Background(), s)
	h := httptest.NewServer(s.Handler())
	t.Cleanup(h.Close)
	eventually(t, 30*time.Second, "vectors", func() bool { v, _ := vectorCount(t, s, "synthetic-v1"); return v == 1 })
	session := connect(t, h, "/mcp", writeToken)
	ask := func() string {
		_, text := call(t, session, "memory_context", map[string]any{"event": "prompt", "prompt": "Which garden beds are cedar?", "shape": "text"})
		return text
	}
	if !strings.Contains(ask(), "Cedar raised beds") {
		t.Fatal("the rules gate injects nothing")
	}
	never := byCosine
	never.Weights, never.Bias, never.Band = [4]float64{}, -10, 0
	sw.set(fittedGate{fit: never})
	if text := ask(); text != "" {
		t.Errorf("a gate that always skips: %q", text)
	}
	always := never
	always.Bias = 10
	sw.set(fittedGate{fit: always})
	if !strings.Contains(ask(), "Cedar raised beds") {
		t.Error("a gate that always injects: nothing")
	}
}

// switchGate is a gate a test can change while the server runs.
type switchGate struct{ g atomic.Pointer[Gate] }

func (s *switchGate) set(g Gate)      { s.g.Store(&g) }
func (s *switchGate) Version() string { return (*s.g.Load()).Version() }
func (s *switchGate) Leads() bool     { return (*s.g.Load()).Leads() }
func (s *switchGate) Choose(in gateInput) ([]memory.Revision, []memory.RevisionConflict) {
	return (*s.g.Load()).Choose(in)
}

// The evaluation's fitted engine reports its gate, decides with it, and
// reads a prompt's signals for the fitting run.
func TestEvaluationEngineFitted(t *testing.T) {
	m, _ := gateSignet(t)
	f := newFakeEndpoint(t)
	client, err := embedder.EndpointClient(f.URL)
	if err != nil {
		t.Fatal(err)
	}
	e, err := EvaluationEngineFitted(context.Background(), m, client, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	fit, _ := retrieval.Fitted()
	if v := e.(interface{ GateVersion() string }).GateVersion(); v != fit.Version {
		t.Errorf("gate version %s", v)
	}
	s, ok, err := e.(evalEngine).PromptSignals("Which garden beds are cedar?")
	if err != nil || !ok || s.BestCosine <= 0 || s.Coverage <= 0 {
		t.Errorf("signals %+v %v %v", s, ok, err)
	}
	if _, ok, _ := e.(evalEngine).PromptSignals("ok thanks"); ok {
		t.Error("signals for a prompt the fitted gate leaves to the rules")
	}
	if _, _, err := e.Context("Which garden beds are cedar?"); err != nil {
		t.Fatal(err)
	}
	if rules, _ := EvaluationEngineHybrid(context.Background(), m, client); rules.(interface{ GateVersion() string }).GateVersion() != EvaluationGateVersion {
		t.Error("the hybrid engine isn't the rules gate's")
	}
}
