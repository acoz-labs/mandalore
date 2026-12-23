package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/retrieval"
)

// EvaluationEngine is the server's retrieval as `mandalore eval` and the
// evaluation tests measure it: explicit search is a search in the record's
// scope with 2.x memory_recall's defaults, as v2.5.1's baseline measured
// it, and the per-prompt context is
// memory_context's prompt event with a fresh session.
func EvaluationEngine(m *memory.Service) evaluation.Engine { return evalEngine{m: m} }

// EvaluationGateVersion names the gate a report measured: 2.x's rules,
// deciding which records are relevant, over hybrid ranking when an
// embedder is given.
const EvaluationGateVersion = "rules-2.x"

// EvaluationModelVersion is the model version a keyword-only report
// records.
const EvaluationModelVersion = "none"

type evalEngine struct {
	m *memory.Service
	// vectors ranks records by meaning; nil keeps ranking keyword-only.
	vectors func(query string, allow func(scope string) bool) []string
	// scored is vectors with each record's cosine; gate is the per-prompt
	// gate (the rules gate when nil).
	scored func(query string, allow func(scope string) bool) meaning
	gate   Gate
	// fallbacks counts queries meaning search couldn't rank (the embedder
	// failed or missed evalVectorDeadline), which then ranked keyword-only.
	fallbacks *atomic.Int64
}

// Fallbacks is how many queries fell back to keyword-only ranking; a
// report records it, so a hybrid figure never silently mixes in keyword-only
// answers.
func (e evalEngine) Fallbacks() int {
	if e.fallbacks == nil {
		return 0
	}
	return int(e.fallbacks.Load())
}

// evalVectorDeadline is the evaluation's deadline for one query's
// embedding: generous, unlike a prompt's 150 ms, so a slow machine measures
// the same ranking as a fast one.
const evalVectorDeadline = 30 * time.Second

func (e evalEngine) Search(query string, scope memory.Scope) ([]string, error) {
	return hybridSearch(e.m, e.vectors, query, scope, 5, 8192)
}

// EvaluationEngineHybrid is EvaluationEngine with meaning search: every
// piece of m's signet is embedded through client into a fresh matrix
// first. The caller runs the embedder (internal/embedder.Supervisor).
func EvaluationEngineHybrid(ctx context.Context, m *memory.Service, client *embedder.Client) (evaluation.Engine, error) {
	e, err := hybridEvalEngine(ctx, m, client)
	return e, err
}

func hybridEvalEngine(ctx context.Context, m *memory.Service, client *embedder.Client) (evalEngine, error) {
	store, err := m.Store()
	if err != nil {
		return evalEngine{}, err
	}
	db := store.DB().Reader()
	matrix := embedder.NewMatrix(client.Model().Dimensions)
	if err := embedAll(ctx, client, matrix, db); err != nil {
		return evalEngine{}, err
	}
	fallbacks := &atomic.Int64{}
	scored := func(query string, allow func(string) bool) meaning {
		v, err := rankByMeaningScored(ctx, client, matrix, db, query, allow, evalVectorDeadline)
		if err != nil {
			fallbacks.Add(1)
		}
		return v
	}
	return evalEngine{m: m, fallbacks: fallbacks, scored: scored, vectors: func(query string, allow func(string) bool) []string {
		return scored(query, allow).ids
	}}, nil
}

// EvaluationEngineFitted is EvaluationEngineHybrid with the shipped fitted
// gate deciding the per-prompt context, and judge, when not nil, as its
// second stage with deadline (the evaluation's own, generous like its
// embedding deadline, or judgeDeadline when zero). Explicit search has no
// gate and ranks as EvaluationEngineHybrid's does.
func EvaluationEngineFitted(ctx context.Context, m *memory.Service, client, judge *embedder.Client, judgeVersion string, deadline time.Duration) (evaluation.Engine, error) {
	e, err := hybridEvalEngine(ctx, m, client)
	if err != nil {
		return nil, err
	}
	fit, err := retrieval.Fitted()
	if err != nil {
		return nil, err
	}
	g := fittedGate{fit: fit, deadline: deadline, judgeVersion: judgeVersion}
	if judge != nil {
		g.judge = judge.Judge
	}
	e.gate = g
	return e, nil
}

// GateVersion is the gate a report measured.
func (e evalEngine) GateVersion() string {
	if e.gate == nil {
		return EvaluationGateVersion
	}
	return e.gate.Version()
}

// PromptSignals are the fitted gate's signals for prompt, and false when
// the gate would leave it to the rules: no meaning ranking, or no
// significant term. The fitting run reads them.
func (e evalEngine) PromptSignals(prompt string) (retrieval.Signals, bool, error) {
	if e.scored == nil {
		return retrieval.Signals{}, false, nil
	}
	packets, _, _, err := recallPrompt(e.m, prompt)
	if err != nil {
		return retrieval.Signals{}, false, err
	}
	vec := e.scored(prompt, func(string) bool { return true })
	if len(packets) == 0 || len(vec.ids) == 0 {
		return retrieval.Signals{}, false, nil
	}
	return signalsOf(gateInput{packets: packets, meaning: vec}), true, nil
}

// hybridSearch ranks record IDs for an explicit search in one scope, at
// most limit. Callers apply budget to what they return. Without meaning search it is 2.x's recall exactly (its own
// limit and byte budget); with it, 2.x's whole ranking in the scope is the
// keyword list, fused with meaning search's by reciprocal rank fusion,
// then the newer of two records on one subject goes just ahead of the older
// (retrieval.NewerFirst), as 2.5 does.
func hybridSearch(m *memory.Service, vectors func(query string, allow func(string) bool) []string, query string, scope memory.Scope, limit, budget int) ([]string, error) {
	return hybridSearchIn(m, vectors, query, &scope, limit, budget)
}

// hybridSearchIn is hybridSearch in one scope, or in every scope ranked
// together when scope is nil (search's all_scopes, #393).
func hybridSearchIn(m *memory.Service, vectors func(query string, allow func(string) bool) []string, query string, scope *memory.Scope, limit, budget int) ([]string, error) {
	var vector []string
	if vectors != nil {
		allow := func(string) bool { return true }
		if scope != nil {
			key := scope.Kind + ":" + scope.ID
			allow = func(s string) bool { return s == key }
		}
		vector = vectors(query, allow)
	}
	recall := func() (memory.RecallPacket, error) {
		if scope == nil {
			return m.RecallEvery(query, limit, budget)
		}
		return m.Recall(query, scope, limit, budget)
	}
	if len(vector) == 0 {
		p, err := recall()
		if err != nil {
			return nil, err
		}
		ids := []string{}
		for _, h := range p.Current {
			ids = append(ids, h.RecordID)
		}
		return ids, nil
	}
	// Recall's own limits, so both paths refuse the same input.
	if limit < 1 || limit > 50 || budget < 1024 || budget > 32768 {
		return nil, errors.New("search requires limit 1–50 and budget_bytes 1024–32768")
	}
	var p memory.Packet
	var err error
	if scope == nil {
		p, err = m.RecallScopeEvery(query)
	} else {
		p, err = m.RecallScope(query, scope)
	}
	if err != nil {
		return nil, err
	}
	// A record meaning search alone found must be one recall could show as
	// current in this scope: no conflict, no head waiting to take effect
	// (memory.RecallableRecords). The index's own checks (still indexed,
	// in scope, unchanged text) already ran in rankByMeaning.
	var recallable map[string]memory.Revision
	if scope == nil {
		recallable, err = m.RecallableRecordsAll()
	} else {
		recallable, err = m.RecallableRecords(scope)
	}
	if err != nil {
		return nil, err
	}
	vector = slices.DeleteFunc(vector, func(id string) bool { _, ok := recallable[id]; return !ok })
	keyword := make([]string, 0, len(p.Current))
	matching := map[string]bool{}
	for _, r := range p.Current {
		keyword = append(keyword, r.RecordID)
		matching[r.RecordID] = true
	}
	// As in 2.x's recall, the newer of a pair moves ahead only when it
	// matches the query too: meaning search bringing it in isn't enough,
	// or a question only the older answers would lose its answer.
	newer := map[string]string{}
	for _, r := range p.Current {
		if n, ok := p.Newer[r.ID]; ok && n.RecordID != r.RecordID && matching[n.RecordID] {
			newer[r.RecordID] = n.RecordID
		}
	}
	ids := retrieval.NewerFirst(retrieval.Fuse(keyword, vector), newer)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	return ids, nil
}

// injectedRecord finds a context line's record ID: each line names the
// record, then its device.
var injectedRecord = regexp.MustCompile(`, ([a-z][a-z0-9-]{2,127}), device `)

func (e evalEngine) Context(prompt string) ([]string, int, error) {
	var scored func(string) meaning
	if e.scored != nil {
		scored = func(p string) meaning { return e.scored(p, func(string) bool { return true }) }
	}
	gate := e.gate
	if gate == nil {
		gate = defaultGate
	}
	r, err := memoryContextGated(e.m, ContextInput{Event: "prompt", Prompt: prompt}, nil, scored, gate)
	if err != nil {
		return nil, 0, err
	}
	return injectedRecords(r.text), len(r.text), nil
}

// injectedRecords lists the record IDs a context text injected, in order.
func injectedRecords(text string) []string {
	ids := []string{}
	for _, line := range strings.Split(text, "\n") {
		if m := injectedRecord.FindStringSubmatch(line); strings.HasPrefix(line, "- ") && m != nil {
			ids = append(ids, m[1])
		}
	}
	return ids
}

// Probe sets in a signet's own report (11-droid.md, the signet's own gate
// test).
const (
	SetSignetProbes   = "signet.probes"
	SetSignetNoAnswer = "signet.unanswered"
)

// SignetProbes are a signet's current probe questions as evaluation
// questions: each one a record answers, asked in context and searched in
// the record's current scope, and each no-answer probe, which nothing
// should answer. A probe whose record recall can't show (withdrawn,
// conflicted) is left out. The digest names the probes, as a set file's
// SHA-256 does: question IDs ("probe/<probe ID>") refer to it.
func SignetProbes(m *memory.Service) ([]evaluation.Question, string, error) {
	store, err := m.Store()
	if err != nil {
		return nil, "", err
	}
	recallable, err := m.RecallableRecordsAll()
	if err != nil {
		return nil, "", err
	}
	rows, err := store.DB().Reader().Query("SELECT probe_id, COALESCE(record_id, ''), question FROM probe_questions WHERE retired_write IS NULL ORDER BY probe_id")
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	h := sha256.New()
	var out []evaluation.Question
	for rows.Next() {
		var id, record, question string
		if err := rows.Scan(&id, &record, &question); err != nil {
			return nil, "", err
		}
		q := evaluation.Question{ID: "probe/" + id, Set: SetSignetNoAnswer, Prompt: question}
		if record != "" {
			r, ok := recallable[record]
			if !ok {
				continue
			}
			q.Set, q.Expect, q.Query, q.Scope = SetSignetProbes, record, question, r.Scope
		}
		fmt.Fprintf(h, "%s\x00%s\x00%s\n", id, record, question)
		out = append(out, q)
	}
	return out, hex.EncodeToString(h.Sum(nil)), rows.Err()
}
