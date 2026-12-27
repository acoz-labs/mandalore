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
// most limit. Callers apply budget to what they return. Without meaning
// search it is 2.x's recall exactly (its own limit and byte budget); with
// it, 2.x's whole ranking in the scope is the keyword list, fused with
// meaning search's by reciprocal rank fusion, then the newer of two records
// on one subject goes just ahead of the older (retrieval.NewerFirst), as
// 2.5 does. A query with a dotted name is ranked twice (searchRecords).
func hybridSearch(m *memory.Service, vectors func(query string, allow func(string) bool) []string, query string, scope memory.Scope, limit, budget int) ([]string, error) {
	return hybridSearchIn(m, vectors, query, &scope, limit, budget)
}

// hybridSearchIn is hybridSearch in one scope, or in every scope ranked
// together when scope is nil (search's all_scopes, #393).
func hybridSearchIn(m *memory.Service, vectors func(query string, allow func(string) bool) []string, query string, scope *memory.Scope, limit, budget int) ([]string, error) {
	a, err := searchRecords(m, vectors, query, scope, limit, budget, func(a recordAnswer) ([]string, error) {
		out := newSearchResult(m)
		err := out.packRecords(m, a, scope, limit, budget)
		return hitIDs(out.Records), err
	})
	return a.ids, err
}

// recordAnswer is an explicit search's records, ranked and cut to its
// limit. The caller packs them, in order, into its own answer.
type recordAnswer struct {
	// packet is recall's own answer: its conflicts, some of the hits, and
	// whether anything was left out.
	packet memory.RecallPacket
	ids    []string
	// late are conflicts only a dotted name's main part matched (#473).
	// They are packed after the first kept records.
	late []memory.Conflict
	kept int
}

// searchRecords is hybridSearchIn with the conflicts. A query with a dotted
// name is ranked twice, as typed and with main parts (#473): the answer is
// today's through the last record it shows that holds a whole name, then
// the main parts' ranking. shown packs an answer as the caller will and
// returns the records that fit.
func searchRecords(m *memory.Service, vectors func(query string, allow func(string) bool) []string, query string, scope *memory.Scope, limit, budget int, shown func(recordAnswer) ([]string, error)) (recordAnswer, error) {
	if limit < 1 || limit > 50 || budget < 1024 || budget > 32768 {
		return recordAnswer{}, errors.New("search requires limit 1–50 and budget_bytes 1024–32768")
	}
	both, err := m.RecallMainParts(query, scope)
	if err != nil {
		return recordAnswer{}, err
	}
	var today recordAnswer
	switch {
	case both != nil:
		today.packet = m.PackRecall(both.Typed, limit, budget)
	case scope == nil:
		today.packet, err = m.RecallEvery(query, limit, budget)
	default:
		today.packet, err = m.Recall(query, scope, limit, budget)
	}
	if err != nil {
		return recordAnswer{}, err
	}
	today.ids = hitIDs(today.packet.Current)
	vector, err := meaningRanks(m, vectors, query, scope)
	if err != nil {
		return recordAnswer{}, err
	}
	if both == nil {
		if len(vector) == 0 {
			return today, nil
		}
		var p memory.Packet
		if scope == nil {
			p, err = m.RecallScopeEvery(query)
		} else {
			p, err = m.RecallScope(query, scope)
		}
		if err != nil {
			return recordAnswer{}, err
		}
		today.ids = firstIDs(fusedOrder(p, vector), limit)
		return today, nil
	}
	typed, main := fusedOrder(both.Typed, vector), fusedOrder(both.Main, vector)
	if len(vector) > 0 {
		today.ids = firstIDs(typed, limit)
	}
	seen, err := shown(today)
	if err != nil {
		return recordAnswer{}, err
	}
	last, kept := "", 0
	for _, id := range seen {
		if both.Whole[id] {
			last, kept = id, slices.Index(today.ids, id)+1
		}
	}
	joined := joinPackets(both.Typed, both.Main, last)
	late := joined.Conflicts[len(both.Typed.Conflicts):]
	if last != "" {
		joined.Conflicts = both.Typed.Conflicts
	}
	out := recordAnswer{packet: m.PackRecall(joined, limit, budget), kept: kept}
	fitted := hitIDs(out.packet.Current)
	// The kept records' hits: a longer count can cost packet the last.
	out.packet.Current = append(out.packet.Current, today.packet.Current...)
	if last != "" || len(out.packet.Conflicts) < len(today.packet.Conflicts) {
		out.packet.Conflicts = today.packet.Conflicts
	}
	if last != "" {
		for _, c := range late {
			out.late = append(out.late, memory.ConflictOf(c))
		}
	}
	if len(vector) > 0 {
		out.ids = firstIDs(retrieval.JoinAfter(typed, main, last), limit)
	} else {
		out.ids = firstIDs(retrieval.JoinAfter(today.ids[:kept], fitted, last), limit)
	}
	return out, nil
}

// joinPackets is typed's records and main's joined after last, with
// typed's conflicts and then those only main has.
func joinPackets(typed, main memory.Packet, last string) memory.Packet {
	out := typed
	byID := map[string]memory.Revision{}
	for _, r := range append(slices.Clone(typed.Current), main.Current...) {
		byID[r.RecordID] = r
	}
	out.Current = nil
	for _, id := range retrieval.JoinAfter(revisionOwners(typed.Current), revisionOwners(main.Current), last) {
		out.Current = append(out.Current, byID[id])
	}
	out.Conflicts = slices.Clone(typed.Conflicts)
	for _, c := range main.Conflicts {
		if !slices.ContainsFunc(typed.Conflicts, func(t memory.RevisionConflict) bool { return t.RecordID == c.RecordID }) {
			out.Conflicts = append(out.Conflicts, c)
		}
	}
	return out
}

// meaningRanks is meaning search's ranking of query in scope, or in every
// scope when it is nil: only records recall could show as current there, so
// no conflict and no head waiting to take effect
// (memory.RecallableRecords). The index's own checks (still indexed, in
// scope, unchanged text) already ran in rankByMeaning.
func meaningRanks(m *memory.Service, vectors func(query string, allow func(string) bool) []string, query string, scope *memory.Scope) ([]string, error) {
	if vectors == nil {
		return nil, nil
	}
	allow := func(string) bool { return true }
	if scope != nil {
		key := scope.Kind + ":" + scope.ID
		allow = func(s string) bool { return s == key }
	}
	vector := vectors(query, allow)
	if len(vector) == 0 {
		return nil, nil
	}
	var recallable map[string]memory.Revision
	var err error
	if scope == nil {
		recallable, err = m.RecallableRecordsAll()
	} else {
		recallable, err = m.RecallableRecords(scope)
	}
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(vector, func(id string) bool { _, ok := recallable[id]; return !ok }), nil
}

// fusedOrder is a whole recall's records fused with meaning search's
// ranking; with no such ranking it is recall's own order.
func fusedOrder(p memory.Packet, vector []string) []string {
	keyword := revisionOwners(p.Current)
	if len(vector) == 0 {
		return keyword
	}
	matching := map[string]bool{}
	for _, id := range keyword {
		matching[id] = true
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
	return retrieval.NewerFirst(retrieval.Fuse(keyword, vector), newer)
}

func revisionOwners(rs []memory.Revision) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.RecordID
	}
	return out
}

func hitIDs(hs []memory.Hit) []string {
	out := make([]string, len(hs))
	for i, h := range hs {
		out[i] = h.RecordID
	}
	return out
}

func firstIDs(ids []string, n int) []string { return ids[:min(len(ids), n)] }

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
