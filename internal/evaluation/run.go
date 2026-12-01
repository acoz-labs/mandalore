package evaluation

import (
	"fmt"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// Engine is the retrieval under test. Search ranks record IDs for a query
// in a scope, as explicit search does; Context returns the record IDs the
// per-prompt context injected, in order, and its size in bytes.
type Engine interface {
	Search(query string, scope memory.Scope) ([]string, error)
	Context(prompt string) (ids []string, bytes int, err error)
}

// Set names. A case's trials split into tuning and held-out by phrasing and
// wrapper; no_memory splits by its own lists; every other group is tuning
// only (docs/changes/296-mcp-surface-creed/plan.md, acceptance 2).
const (
	SetCasesTune       = "cases.tune"
	SetCasesHeldOut    = "cases.held_out"
	SetNoMemoryTune    = "no_memory.tune"
	SetNoMemoryHeldOut = "no_memory.held_out"
	SetShort           = "short"
	SetCollisions      = "collisions"
	SetFillerShort     = "filler_short"
	SetGenericTwoWord  = "generic_two_word"
	SetGenericGuard    = "generic_guard"
	SetNamedGuard      = "named_guard"
	SetEitherOrLimit   = "either_or_limit"
	SetEitherOrChoice  = "either_or_choice"
	SetNewerDecisions  = "newer_decisions"
	SetOlderOnly       = "older_only"
	SetSession         = "session"
)

// HeldOut reports whether a set is part of the held-out split, computed
// once per release on frozen code and never tuned on.
func HeldOut(set string) bool { return strings.HasSuffix(set, ".held_out") }

// Question is one prompt of a set. Its ID is stable for a given set file,
// so a corrections log can name it.
type Question struct {
	ID, Set string
	Prompt  string
	// Expect is the record that answers it; empty when none should.
	Expect string
	// Older is the older decision of a newer_decisions pair.
	Older string
	// Query and Scope, when Query is set, are also run through Search.
	Query string
	Scope memory.Scope
}

// Result is one question's outcome, one line of questions.jsonl.
type Result struct {
	ID     string `json:"id"`
	Set    string `json:"set"`
	Expect string `json:"expect,omitempty"`
	Older  string `json:"older,omitempty"`
	// Search is the ranked record IDs explicit search returned, when the
	// set measures search.
	Search []string `json:"search,omitempty"`
	// Context is the record IDs the per-prompt context injected, in order.
	Context   []string `json:"context"`
	Injected  bool     `json:"injected"`
	Bytes     int      `json:"bytes"`
	LatencyMS float64  `json:"latency_ms"`
}

// Questions lists every question of the set, held-out ones only when
// heldOut is true. Call it after Build (or Revisions), which records each
// record's scope for the search questions.
func Questions(s *Set, heldOut bool) []Question {
	var out []Question
	add := func(q Question) {
		if !HeldOut(q.Set) || heldOut {
			out = append(out, q)
		}
	}
	type wrapper struct {
		id, text string
		heldOut  bool
	}
	wrappers := []wrapper{{"bare", "{q}", false}}
	for i, w := range s.Wrappers.Tune {
		wrappers = append(wrappers, wrapper{fmt.Sprintf("tune-%d", i), w, false})
	}
	for i, w := range s.Wrappers.HeldOut {
		wrappers = append(wrappers, wrapper{fmt.Sprintf("held-out-%d", i), w, true})
	}
	for _, c := range s.Cases {
		for _, form := range []struct{ name, text string }{{"question", c.Question}, {"paraphrase", c.Paraphrase}, {"variant", c.Variant}} {
			for _, w := range wrappers {
				set := SetCasesTune
				if form.name == "variant" || w.heldOut {
					set = SetCasesHeldOut
				}
				q := Question{ID: "cases/" + c.Name + "/" + form.name + "/" + w.id, Set: set, Prompt: strings.ReplaceAll(w.text, "{q}", form.text), Expect: c.Expect}
				// Search is scored once per phrasing, on the bare prompt.
				if w.id == "bare" {
					q.Query, q.Scope = form.text, s.Scopes[c.Expect]
				}
				add(q)
			}
		}
	}
	plain := func(set string, prompts []string) {
		for i, p := range prompts {
			add(Question{ID: fmt.Sprintf("%s/%d", set, i), Set: set, Prompt: p})
		}
	}
	// Every answered question is also searched, bare, in its record's
	// scope, so a search regression shows on every set that has answers.
	answered := func(set string, prompts []Prompt, wrap string) {
		for i, p := range prompts {
			add(Question{ID: fmt.Sprintf("%s/%d", set, i), Set: set, Prompt: strings.ReplaceAll(wrap, "{q}", p.Prompt), Expect: p.Expect, Query: p.Prompt, Scope: s.Scopes[p.Expect]})
		}
	}
	plain(SetNoMemoryTune, s.NoMemory.Tune)
	plain(SetNoMemoryHeldOut, s.NoMemory.HeldOut)
	answered(SetShort, s.Short.Tune, "{q}")
	plain(SetCollisions, s.Collisions.Tune)
	answered(SetFillerShort, s.FillerShort.Tune, s.FillerShort.Wrapper)
	plain(SetGenericTwoWord, s.GenericTwoWord.Tune)
	answered(SetGenericGuard, s.GenericGuard.Tune, "{q}")
	answered(SetNamedGuard, s.NamedGuard.Tune, "{q}")
	answered(SetEitherOrLimit, s.EitherOrLimit.Tune, "{q}")
	answered(SetEitherOrChoice, s.EitherOrChoice.Tune, "{q}")
	for i, p := range s.NewerDecisions.Tune {
		add(Question{ID: fmt.Sprintf("%s/%d", SetNewerDecisions, i), Set: SetNewerDecisions, Prompt: p.Prompt, Expect: p.Expect, Older: p.Older, Query: p.Prompt, Scope: s.Scopes[p.Expect]})
	}
	for i, p := range s.NewerDecisions.OlderOnly {
		add(Question{ID: fmt.Sprintf("%s/%d", SetOlderOnly, i), Set: SetOlderOnly, Prompt: p.Prompt, Expect: p.Expect, Query: p.Prompt, Scope: s.Scopes[p.Expect]})
	}
	plain(SetSession, s.Session)
	return out
}

// Run asks the engine every question. Search results for one query are
// reused across the wrappers that share it.
func Run(e Engine, questions []Question) ([]Result, error) {
	searched := map[string][]string{}
	out := make([]Result, 0, len(questions))
	for _, q := range questions {
		r := Result{ID: q.ID, Set: q.Set, Expect: q.Expect, Older: q.Older}
		if q.Query != "" {
			key := q.Scope.Kind + ":" + q.Scope.ID + "\x00" + q.Query
			ids, ok := searched[key]
			if !ok {
				var err error
				if ids, err = e.Search(q.Query, q.Scope); err != nil {
					return nil, fmt.Errorf("%s: search: %w", q.ID, err)
				}
				searched[key] = ids
			}
			r.Search = append([]string{}, ids...)
		}
		start := time.Now()
		ids, bytes, err := e.Context(q.Prompt)
		if err != nil {
			return nil, fmt.Errorf("%s: context: %w", q.ID, err)
		}
		r.LatencyMS = float64(time.Since(start).Microseconds()) / 1000
		r.Context, r.Bytes, r.Injected = append([]string{}, ids...), bytes, bytes > 0
		out = append(out, r)
	}
	return out, nil
}

// RankOf is id's 1-based rank in ids, or 0 when absent.
func RankOf(ids []string, id string) int {
	for i, x := range ids {
		if x == id {
			return i + 1
		}
	}
	return 0
}
