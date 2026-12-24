package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// The meaning gate (#478; docs/changes/478-meaning-gate/plan.md): with
// "gate": {"kind": "meaning"}, embeddinggemma-300M's cosine score is a
// second check on the records 4.0.2's rules pick for a prompt, and can add
// up to two records they missed. Its rules and thresholds are frozen; build
// them exactly, no retuning.
const (
	meaningKeep       = 0.36 // kept at this score
	meaningKeepTopTen = 0.28 // or at this one, ranked 1–10
	meaningTopPlaces  = 10
	meaningKeptMax    = 3
	meaningAdd        = 0.50 // added at this score; kept at it on a long prompt
	meaningAddedMax   = 2
	meaningTotalMax   = 5
	// meaningLongWords: a prompt with more distinctive words than this is
	// long: kept records need meaningAdd and nothing is added.
	meaningLongWords = 45
)

// Fallback reasons: why a prompt got 4.0.2's no-embedder answer.
const (
	fallbackAbsent   = "absent"   // the embedder was refused (a missing or different file)
	fallbackStarting = "starting" // not up yet since it started
	fallbackDown     = "down"     // was up, is down
	fallbackDeadline = "deadline" // the prompt's embedding missed vectorDeadline
	fallbackError    = "error"    // the prompt's embedding failed another way
	fallbackFilling  = "filling"  // the signet's first fill isn't done
)

var fallbackReasons = []string{fallbackAbsent, fallbackStarting, fallbackDown, fallbackDeadline, fallbackError, fallbackFilling}

// meaningInput is the gate's input for one prompt: the prompt's vector, or
// the reason there is none.
type meaningInput struct {
	query    []float32
	fallback string
}

// meaningCandidate is one record in the gate's ranking.
type meaningCandidate struct {
	rev   memory.Revision
	score float64
	place int // 1-based
}

// meaningRanking is every current record in the allowed scopes that has a
// vector of the configured model made from its current text, best score
// first (ties by record ID), with each one's place.
type meaningRanking struct {
	ranked   []meaningCandidate
	byRecord map[string]meaningCandidate
}

// rankByMeaningAll scores every recallable record against query: a full
// scan, not meaning search's 50-record list (ruling 4). A record's vector
// counts only when its stored hash is the hash of its current embedding
// text, searchindex.EmbedText exactly (a record piece has no label).
func rankByMeaningAll(recallable map[string]memory.Revision, matrix *embedder.Matrix, query []float32) meaningRanking {
	var out meaningRanking
	for id, r := range recallable {
		score, sha, ok := matrix.Score(query, id+"#0")
		if !ok || sha != searchindex.ContentSHA256(searchindex.EmbedText(r.Summary, r.Body, sql.NullString{})) {
			continue
		}
		out.ranked = append(out.ranked, meaningCandidate{rev: r, score: float64(score)})
	}
	return placed(out.ranked)
}

// placed orders candidates best score first, ties by record ID, and gives
// each its place.
func placed(ranked []meaningCandidate) meaningRanking {
	sort.Slice(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		if a.score != b.score {
			return a.score > b.score
		}
		return a.rev.RecordID < b.rev.RecordID
	})
	out := meaningRanking{ranked: ranked, byRecord: map[string]meaningCandidate{}}
	for i := range ranked {
		ranked[i].place = i + 1
		out.byRecord[ranked[i].rev.RecordID] = ranked[i]
	}
	return out
}

// distinctWords counts the prompt's distinctive words (significant, which
// cuts it at 2,048 bytes), each word once (#478 rule 3, the requester's
// change 2).
func distinctWords(prompt string) int {
	seen := map[string]bool{}
	for _, w := range strings.Fields(significant(prompt)) {
		seen[w] = true
	}
	return len(seen)
}

// meaningDecision is the gate's outcome for one prompt: the records it
// gives, kept then added, and why, for the replay.
type meaningDecision struct {
	Records []memory.Revision
	Kept    []MeaningOutcome
	Added   []MeaningOutcome
	Long    bool
}

// MeaningOutcome is one record the gate kept, added or was given: its score and place
// in the ranking (0 and false without a vector), and the pair it came with.
type MeaningOutcome struct {
	RecordID  string  `json:"record_id"`
	Score     float64 `json:"score"`
	Place     int     `json:"place"`
	HasVector bool    `json:"has_vector"`
	// WithNewer marks the newer record of a pair, brought ahead of its
	// older one.
	WithNewer bool `json:"with_newer,omitempty"`
	// EitherOr marks, among the picks, a record #264's second pass found
	// (the replay's picks only).
	EitherOr bool `json:"either_or,omitempty"`
}

// meaningDecide applies the gate's rules to today's picks (after session
// de-duplication, in 4.0.2's no-embedder order): rule 1 keeps, rule 2
// adds, rule 3 for long prompts, rule 4's caps and exclusions, with the
// requester's rulings on pairs (ruling 7, M3) and records without vectors
// (ruling 6). newer gives, by revision ID, the newer record on the same
// subject recall found (memory.Packet.Newer); given reports what the
// session already has.
func meaningDecide(picks []memory.Revision, newer map[string]memory.Revision, rank meaningRanking, given func(revisionID string) bool, long bool) meaningDecision {
	d := meaningDecision{Long: long}
	in := map[string]bool{} // record IDs given by the gate
	outcome := func(r memory.Revision, withNewer bool) MeaningOutcome {
		c, ok := rank.byRecord[r.RecordID]
		return MeaningOutcome{RecordID: r.RecordID, Score: c.score, Place: c.place, HasVector: ok, WithNewer: withNewer}
	}
	passes := func(r memory.Revision) bool {
		c, ok := rank.byRecord[r.RecordID]
		switch {
		case !ok:
			return true // no vector: kept if picked (ruling 6)
		case long:
			return c.score >= meaningAdd
		}
		return c.score >= meaningKeep || c.score >= meaningKeepTopTen && c.place <= meaningTopPlaces
	}
	picked := map[string]bool{}
	for _, r := range picks {
		picked[r.ID] = true
	}
	keep := func(r memory.Revision, withNewer bool) {
		d.Records = append(d.Records, r)
		d.Kept = append(d.Kept, outcome(r, withNewer))
		in[r.RecordID] = true
	}
	for _, r := range picks {
		if len(d.Records) >= meaningKeptMax {
			break
		}
		if in[r.RecordID] || !passes(r) {
			continue
		}
		n, paired := newer[r.ID]
		if !paired || in[n.RecordID] || !picked[n.ID] {
			// No pair, its newer already kept (just ahead), or the session
			// already has the newer: the older goes alone.
			keep(r, false)
			continue
		}
		if len(d.Records) == meaningKeptMax-1 {
			// One place left: it goes to the newer, alone.
			keep(n, true)
			continue
		}
		keep(n, true)
		keep(r, false)
	}
	if long {
		return d
	}
	room := min(meaningAddedMax, meaningTotalMax-len(d.Records))
	add := func(r memory.Revision, withNewer bool) {
		d.Records = append(d.Records, r)
		d.Added = append(d.Added, outcome(r, withNewer))
		in[r.RecordID] = true
		room--
	}
	for _, c := range rank.ranked {
		if room == 0 || c.score < meaningAdd {
			break
		}
		r := c.rev
		if in[r.RecordID] || given(r.ID) || restricted(r) {
			continue
		}
		n, paired := newer[r.ID]
		if !paired || in[n.RecordID] {
			add(r, false)
			continue
		}
		// An added older record brings its newer one just ahead of it. If
		// they don't both fit, only the older is dropped: the newer is
		// judged alone, on its own score, in its own place. If the newer was
		// given, is sensitive or restricted, or has no vector (waiting or
		// refused, the requester's ruling), neither is added.
		if _, scored := rank.byRecord[n.RecordID]; !scored || given(n.ID) || restricted(n) || room < 2 {
			continue
		}
		add(n, true)
		add(r, false)
	}
	return d
}

// restricted reports a record labelled sensitive or restricted, which the
// gate never adds (ruling 2); today's picks keep them.
func restricted(r memory.Revision) bool {
	return r.Sensitivity == "sensitive" || r.Sensitivity == "restricted"
}

// meaningGate is a signet's gate state: the first fill and the counts.
type meaningGate struct {
	mu sync.Mutex
	// fill holds the record pieces the start queued that the worker hasn't
	// settled yet; filled latches once it empties, for the process's life.
	fill    map[string]bool
	loaded  bool
	filled  bool
	prompts atomic.Int64
	fell    map[string]*atomic.Int64
}

func newMeaningGate() *meaningGate {
	g := &meaningGate{fill: map[string]bool{}, fell: map[string]*atomic.Int64{}}
	for _, r := range fallbackReasons {
		g.fell[r] = new(atomic.Int64)
	}
	return g
}

// startFill records the record pieces the start's vector load queued, and
// latches at once when there are none.
func (g *meaningGate) startFill(items []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, id := range items {
		g.fill[id] = true
	}
	g.loaded = true
	g.filled = g.filled || len(g.fill) == 0
}

// settled removes an item the worker settled (embedded, parked or gone).
func (g *meaningGate) settled(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.loaded || g.filled {
		return
	}
	delete(g.fill, id)
	g.filled = len(g.fill) == 0
}

// ready reports whether the first fill is done, and how many record pieces
// it waits for.
func (g *meaningGate) ready() (bool, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.filled, len(g.fill)
}

// count records one prompt and, unless reason is "", its fallback.
func (g *meaningGate) count(reason string) {
	g.prompts.Add(1)
	if reason != "" {
		g.fell[reason].Add(1)
	}
}

// meaningQuery embeds a prompt for the gate, before the signet's lock is
// taken, within vectorDeadline: the prompt cut to 2,048 bytes on a rune
// boundary (#478 rule 5), with the model's query prefix. It returns the
// vector, or why the prompt falls back to 4.0.2's rules.
func (g *signet) meaningQuery(ctx context.Context, prompt string) meaningInput {
	st := g.embed.Status()
	client := g.embed.Client()
	switch {
	case st.Refused || !st.WasUp && st.Message == embedder.MissingModel:
		return meaningInput{fallback: fallbackAbsent}
	case client == nil && !st.WasUp:
		return meaningInput{fallback: fallbackStarting}
	case client == nil:
		return meaningInput{fallback: fallbackDown}
	}
	if filled, _ := g.gate.ready(); !filled {
		return meaningInput{fallback: fallbackFilling}
	}
	qctx, cancel := context.WithTimeout(ctx, vectorDeadline)
	defer cancel()
	q, err := client.Query(qctx, embedder.Clip(prompt, contextMaxPromptBytes))
	switch {
	case errors.Is(qctx.Err(), context.DeadlineExceeded):
		return meaningInput{fallback: fallbackDeadline}
	case err != nil:
		return meaningInput{fallback: fallbackError}
	}
	return meaningInput{query: q}
}

// PromptGateStatus is signet_status's prompt_gate: the meaning gate's state
// and its counts since start, with no prompt text.
type PromptGateStatus struct {
	Kind string `json:"kind"`
	// State is "on", "filling" (the first fill isn't done) or
	// "falling-back" (the embedder isn't up).
	State          string           `json:"state"`
	Prompts        int64            `json:"prompts"`
	FellBack       int64            `json:"fell_back"`
	FellBackBy     map[string]int64 `json:"fell_back_by"`
	RefusedRecords int              `json:"refused_records"`
}

// gateState is the gate's state for this signet now.
func (g *signet) gateState() string {
	filled, _ := g.gate.ready()
	switch {
	case g.embed.Client() == nil:
		return "falling-back"
	case !filled:
		return "filling"
	}
	return "on"
}

func (g *signet) gateStatus() *PromptGateStatus {
	out := &PromptGateStatus{Kind: gateMeaning, State: g.gateState(), Prompts: g.gate.prompts.Load(), FellBackBy: map[string]int64{}}
	for _, r := range fallbackReasons {
		n := g.gate.fell[r].Load()
		out.FellBackBy[r] = n
		out.FellBack += n
	}
	if g.server != nil {
		out.RefusedRecords = g.server.refusedRecords(g.config.Slug)
	}
	return out
}

// gateHealth is what the embedder health row adds while the meaning gate is
// on: each signet's gate state and refused records. With the gate off it is
// empty, so the row reads as in 4.0.2.
func (s *Server) gateHealth() string {
	var gated []*signet
	for _, g := range s.signets {
		if g.gate != nil {
			gated = append(gated, g)
		}
	}
	sort.Slice(gated, func(i, j int) bool { return gated[i].config.Slug < gated[j].config.Slug })
	var parts []string
	for _, g := range gated {
		state := g.gateState()
		part := g.config.Slug + " " + state
		switch _, waiting := g.gate.ready(); state {
		case "filling":
			part += fmt.Sprintf(" (%d records to embed first; the rules answer meanwhile)", waiting)
		case "falling-back":
			part += " (the rules answer)"
		}
		if n := s.refusedRecords(g.config.Slug); n > 0 {
			part += fmt.Sprintf(", %d records refused, kept only when the rules pick them", n)
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return ""
	}
	return "; prompt gate: " + strings.Join(parts, "; ")
}
