package server

import (
	"context"
	"regexp"
	"strings"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/retrieval"
)

// EvaluationEngine is the server's retrieval as `mandalore eval` and the
// evaluation tests measure it: explicit search is memory_recall in the
// record's scope with its defaults, and the per-prompt context is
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
}

func (e evalEngine) Search(query string, scope memory.Scope) ([]string, error) {
	return hybridSearch(e.m, e.vectors, query, scope, 5, 8192)
}

// EvaluationEngineHybrid is EvaluationEngine with meaning search: every
// piece of m's signet is embedded through client into a fresh matrix
// first. The caller runs the embedder (internal/embedder.Supervisor).
func EvaluationEngineHybrid(ctx context.Context, m *memory.Service, client *embedder.Client) (evaluation.Engine, error) {
	store, err := m.Store()
	if err != nil {
		return nil, err
	}
	db := store.DB().Reader()
	matrix := embedder.NewMatrix()
	if err := embedAll(ctx, client, matrix, db); err != nil {
		return nil, err
	}
	return evalEngine{m: m, vectors: func(query string, allow func(string) bool) []string {
		return rankByMeaning(ctx, client, matrix, db, query, allow)
	}}, nil
}

// hybridSearch ranks record IDs for an explicit search in one scope, at
// most limit. Without meaning search it is 2.x's recall exactly (its own
// limit and byte budget); with it, 2.x's whole ranking in the scope is the
// keyword list, fused with meaning search's by reciprocal rank fusion,
// then the newer of two records on one subject goes just ahead of the older
// (retrieval.NewerFirst), as 2.5 does.
func hybridSearch(m *memory.Service, vectors func(query string, allow func(string) bool) []string, query string, scope memory.Scope, limit, budget int) ([]string, error) {
	var vector []string
	if vectors != nil {
		key := scope.Kind + ":" + scope.ID
		vector = vectors(query, func(s string) bool { return s == key })
	}
	if len(vector) == 0 {
		p, err := m.Recall(query, &scope, limit, budget)
		if err != nil {
			return nil, err
		}
		ids := []string{}
		for _, h := range p.Current {
			ids = append(ids, h.RecordID)
		}
		return ids, nil
	}
	p, err := m.RecallScope(query, &scope)
	if err != nil {
		return nil, err
	}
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
	var vectors func(string) []string
	if e.vectors != nil {
		vectors = func(p string) []string { return e.vectors(p, func(string) bool { return true }) }
	}
	r, err := memoryContextRanked(e.m, ContextInput{Event: "prompt", Prompt: prompt}, nil, vectors)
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
