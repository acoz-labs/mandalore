// This is internal/server/evaluation.go as of #296 PR 2, frozen for
// bin/eval-baseline: it compiles against v2.5.1, where the server's own
// adapter moves on with 3.0's ranking. It runs v2.5.1's memory_recall
// and memory_context unchanged.

package server

import (
	"regexp"
	"strings"

	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
)

// EvaluationEngine is the server's retrieval as `mandalore eval` and the
// evaluation tests measure it: explicit search is memory_recall in the
// record's scope with its defaults, and the per-prompt context is
// memory_context's prompt event with a fresh session.
func EvaluationEngine(m *memory.Service) evaluation.Engine { return evalEngine{m} }

// Versions a report records. Until the embedder and the gate interface
// arrive (#296 PRs 3 and 4), ranking is 2.x's keyword scorer and the gate
// is 2.x's rules.
const (
	EvaluationModelVersion = "none"
	EvaluationGateVersion  = "rules-2.x"
)

type evalEngine struct{ m *memory.Service }

func (e evalEngine) Search(query string, scope memory.Scope) ([]string, error) {
	p, err := e.m.Recall(query, &scope, 5, 8192)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, h := range p.Current {
		ids = append(ids, h.RecordID)
	}
	return ids, nil
}

// injectedRecord finds a context line's record ID: each line names the
// record, then its device.
var injectedRecord = regexp.MustCompile(`, ([a-z][a-z0-9-]{2,127}), device `)

func (e evalEngine) Context(prompt string) ([]string, int, error) {
	r, err := memoryContext(e.m, ContextInput{Event: "prompt", Prompt: prompt}, nil)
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
