package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/retrieval"
)

// The fitted gate and its second stage (02-retrieval.md, the no-answer
// gate). Both are off unless configured; the rules gate is the default.

// GateConfig chooses the per-prompt gate.
type GateConfig struct {
	// Kind is "rules" (the default, 2.x's rules), "fitted", or "meaning"
	// (#478: embeddinggemma's score as a second check on the rules' picks,
	// meaning_gate.go).
	Kind string `json:"kind"`
	// SecondStage, with the fitted gate only, is the small relevance model
	// asked about prompts whose score falls in the band around the
	// threshold: supervised like the embedder, or a loopback or unix://
	// endpoint serving chat completions. Without it the threshold alone
	// decides.
	SecondStage *embedder.Config `json:"second_stage,omitempty"`
}

const (
	gateRules   = "rules"
	gateFitted  = "fitted"
	gateMeaning = "meaning"
)

// validate checks the gate against the embedder it needs: the fitted gate
// reads meaning search's scores, so it needs an embedder, and the model the
// shipped fit was made for.
func (g *GateConfig) validate(c Config) error {
	if g == nil {
		return nil
	}
	switch g.Kind {
	case gateRules:
		if g.SecondStage != nil {
			return errors.New("gate: second_stage needs the fitted gate")
		}
		return nil
	case gateMeaning:
		return validateMeaning(g, c)
	case gateFitted:
	default:
		return errors.New(`gate: kind must be "rules", "fitted" or "meaning"`)
	}
	fit, err := retrieval.Fitted()
	if err != nil {
		return fmt.Errorf("gate: %w", err)
	}
	switch {
	case c.Embedder == nil:
		return errors.New("gate: the fitted gate needs an embedder")
	case c.Embedder.Version() != fit.ModelVersion:
		return fmt.Errorf("gate: the fitted gate was fitted for %s, not this embedder's %s; it needs a refit", fit.ModelVersion, c.Embedder.Version())
	}
	if g.SecondStage != nil {
		if err := g.SecondStage.Validate(); err != nil {
			return fmt.Errorf("gate: second_stage: %w", err)
		}
	}
	return nil
}

// validateMeaning checks the meaning gate against its model: its
// thresholds were measured with embeddinggemma-300M Q8_0, so it takes only
// that model, supervised, identified by its pinned hash (checked against the
// file at every start). An endpoint's model can't be checked.
func validateMeaning(g *GateConfig, c Config) error {
	model := fmt.Sprintf("%s (model_sha256 %s)", embedder.EmbeddingGemma.Name, embedder.EmbeddingGemmaSHA256)
	switch {
	case g.SecondStage != nil:
		return errors.New("gate: second_stage needs the fitted gate")
	case c.Embedder == nil:
		return fmt.Errorf("gate: the meaning gate's thresholds were measured with %s; configure it as the embedder", model)
	case !c.Embedder.Supervised():
		return fmt.Errorf("gate: the meaning gate needs %s supervised by the server (binary, model and model_sha256), not an endpoint, whose model can't be checked", model)
	case !c.Embedder.IsEmbeddingGemma():
		return fmt.Errorf("gate: the meaning gate's thresholds were measured with %s; this embedder is %s", model, c.Embedder.Version())
	}
	return nil
}

// judgeDeadline bounds the second stage's answers for one prompt; past it
// an unanswered candidate counts as no.
const judgeDeadline = 150 * time.Millisecond

// judgeCandidates is how many of the best candidates the second stage is
// asked about.
const judgeCandidates = 3

// fittedGate is the fitted gate. Without meaning search's scores (no
// embedder, or it is down or missed its deadline) it is the rules gate, as
// 2.x was (02-retrieval.md, when the embedder is down).
type fittedGate struct {
	fit retrieval.FittedGate
	// judge answers whether a record answers the prompt; nil without a
	// second stage, when the threshold alone decides an unsure prompt.
	judge func(ctx context.Context, prompt, text string) (bool, error)
	// deadline is the second stage's, judgeDeadline unless a test or the
	// evaluation sets it.
	deadline time.Duration
	// judgeVersion names the second stage's model, so reports of two
	// second stages can be told apart.
	judgeVersion string
}

func (g fittedGate) Version() string {
	v := g.fit.Version
	if g.judge != nil {
		v += "+second-stage:" + g.judgeVersion
	}
	return v
}

// Leads: the fitted gate scores the prompt once; the rules' either-or
// leads are part of 2.x's rules, not of its signals. Where it falls back
// to the rules, it is the rules in full, either-or leads included.
func (g fittedGate) Leads(in gateInput) bool { return fallsBack(in) }

// fallsBack reports whether the fitted gate leaves a prompt to the rules:
// no meaning ranking, or no significant term.
func fallsBack(in gateInput) bool { return len(in.meaning.ids) == 0 || len(in.packets) == 0 }

func (g fittedGate) Choose(in gateInput) ([]memory.Revision, []memory.RevisionConflict) {
	if fallsBack(in) {
		return rulesGate{}.Choose(in)
	}
	score := g.fit.Score(signalsOf(in))
	decision := g.fit.Decide(score)
	if decision == retrieval.Unsure && g.judge == nil {
		// Nothing to ask: the threshold alone decides.
		decision = retrieval.Skip
		if score >= g.fit.Threshold {
			decision = retrieval.Inject
		}
	}
	switch decision {
	case retrieval.Skip:
		return nil, nil
	case retrieval.Inject:
		return g.candidates(in)
	}
	records, conflicts := g.candidates(in)
	kept := g.ask(in.prompt, records[:min(len(records), judgeCandidates)])
	if len(kept) == 0 {
		// Every answer was no, or none came in time: nothing, not even the
		// conflicts, so the hook stays quiet.
		return nil, nil
	}
	return kept, conflicts
}

// signalsOf is one prompt's signals: meaning search's best cosine and its
// lead over the second, and from the whole prompt's recall, the best
// record's strength and the share of terms in no record.
func signalsOf(in gateInput) retrieval.Signals {
	var s retrieval.Signals
	if c := in.meaning.cosines; len(c) > 0 {
		s.BestCosine, s.Lead = c[0], c[0]
		if len(c) > 1 {
			s.Lead = c[0] - c[1]
		}
	}
	whole := in.packets[0]
	for _, r := range whole.Current {
		s.Coverage = max(s.Coverage, whole.Strength[r.ID])
	}
	s.Unfound = whole.Unfound
	return s
}

// candidates are the records a passing prompt gets, best first: the whole
// prompt's keyword matches (not incidental ones) fused with meaning
// search's records that recall could show as current, then the newer of
// two records on one subject just ahead of the older, at most
// contextRecallLimit. Conflicts are those 2.x's rules would show.
func (g fittedGate) candidates(in gateInput) ([]memory.Revision, []memory.RevisionConflict) {
	whole := in.packets[0]
	byRecord := map[string]memory.Revision{}
	var keyword []string
	for _, r := range whole.Current {
		if whole.Strength[r.ID] > 0 && !whole.Incidental[r.ID] {
			keyword = append(keyword, r.RecordID)
			byRecord[r.RecordID] = r
		}
	}
	recallable, err := in.m.RecallableRecordsAll()
	if err != nil {
		recallable = nil
	}
	var vector []string
	for _, id := range in.meaning.ids {
		if r, ok := recallable[id]; ok {
			vector = append(vector, id)
			if _, seen := byRecord[id]; !seen {
				byRecord[id] = r
			}
		}
	}
	newer := map[string]string{}
	for _, r := range whole.Current {
		if n, ok := whole.Newer[r.ID]; ok && n.RecordID != r.RecordID {
			if _, in := byRecord[n.RecordID]; in {
				newer[r.RecordID] = n.RecordID
			}
		}
	}
	var out []memory.Revision
	for _, id := range retrieval.NewerFirst(retrieval.Fuse(keyword, vector), newer) {
		out = append(out, byRecord[id])
		if len(out) == contextRecallLimit {
			break
		}
	}
	_, conflicts := chooseRanked(in.packets, in.meaning.ids)
	return out, conflicts
}

// ask puts each candidate to the second stage at once and keeps those it
// answers yes for by the deadline, in order. A timeout or an error is no;
// the prompt never waits past the deadline, even for a judge that ignores
// its context.
func (g fittedGate) ask(prompt string, candidates []memory.Revision) []memory.Revision {
	deadline := g.deadline
	if deadline == 0 {
		deadline = judgeDeadline
	}
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	type answer struct {
		i   int
		yes bool
	}
	answers := make(chan answer, len(candidates))
	for i, r := range candidates {
		go func() {
			ok, err := g.judge(ctx, prompt, r.Summary+"\n"+r.Body)
			answers <- answer{i, err == nil && ok}
		}()
	}
	yes := make([]bool, len(candidates))
collect:
	for range candidates {
		select {
		case a := <-answers:
			yes[a.i] = a.yes
		case <-ctx.Done():
			break collect
		}
	}
	var out []memory.Revision
	for i, r := range candidates {
		if yes[i] {
			out = append(out, r)
		}
	}
	return out
}

// newGate is the gate a configuration chooses; judge is the second stage's
// client, when one is configured and up.
func newGate(c *GateConfig, judge func() *embedder.Client) (Gate, error) {
	if c == nil || c.Kind != gateFitted {
		return rulesGate{}, nil
	}
	fit, err := retrieval.Fitted()
	if err != nil {
		return nil, err
	}
	g := fittedGate{fit: fit}
	if c.SecondStage != nil {
		g.judgeVersion = c.SecondStage.Version()
		g.judge = func(ctx context.Context, prompt, text string) (bool, error) {
			client := judge()
			if client == nil {
				return false, embedder.ErrUnavailable
			}
			return client.Judge(ctx, prompt, text)
		}
	}
	return g, nil
}
