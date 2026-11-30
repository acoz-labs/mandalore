package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/strictjson"
)

// foundlingLabel says where a memory_recall entry came from: a canon
// reference, which foundling_canon_heads reads, not this signet.
type foundlingLabel struct {
	FoundlingID    string `json:"foundling_id"`
	Name           string `json:"name"`
	Mode           string `json:"mode"`
	RegistrationID string `json:"registration_revision_id"`
	Commit         string `json:"commit"`
	ObservedAt     string `json:"observed_at"`
	State          string `json:"state"`
	AgeSeconds     *int64 `json:"age_seconds,omitempty"`
	Notice         string `json:"notice"`
}

// recallHit is a memory_recall entry: a primary hit, encoded as before, or a
// canon hit with its foundling label.
type recallHit struct {
	memory.Hit
	Foundling *foundlingLabel `json:"foundling,omitempty"`
}

type recallConflict struct {
	memory.Conflict
	Foundling *foundlingLabel `json:"foundling,omitempty"`
}

// recallPacket is memory.RecallPacket with foundlings: the same fields in the
// same order, then legacy excerpts and skip notes when there are any.
type recallPacket struct {
	SignetID          string                   `json:"signet_id"`
	Current           []recallHit              `json:"current"`
	Conflicts         []recallConflict         `json:"conflicts"`
	MatchingCount     int                      `json:"matching_count"`
	ConflictCount     int                      `json:"conflict_count"`
	Truncated         bool                     `json:"truncated"`
	Notice            string                   `json:"notice"`
	FoundlingExcerpts []foundlings.LegacyMatch `json:"foundling_excerpts,omitempty"`
	FoundlingNotes    []string                 `json:"foundling_notes,omitempty"`
}

func label(r foundlings.CanonReceipt) *foundlingLabel {
	return &foundlingLabel{FoundlingID: r.FoundlingID, Name: foundlingName(r.Name), Mode: "canon", RegistrationID: r.RegistrationID, Commit: r.Commit, ObservedAt: r.ObservedAt, State: r.State, AgeSeconds: r.AgeSeconds, Notice: r.Notice}
}

func encodedSize(v any) int {
	b, _ := json.Marshal(v)
	return len(b)
}

// recallNotes are memory_recall's lines for skipped references.
func recallNotes(skipped []foundlings.Skip) []string {
	var out []string
	for _, s := range skipped {
		out = append(out, fmt.Sprintf("Foundling %s (%s) was skipped: %s.", foundlingName(s.Name), s.FoundlingID, s.Reason))
	}
	return out
}

// recallItem is a foundling candidate for memory_recall, in merge order.
type recallItem struct {
	hit      *recallHit
	conflict *recallConflict
	excerpt  *foundlings.LegacyMatch
	rel      float64
}

// recallWithFoundlings is memory_recall's result with the foundling items
// that qualify, by withFoundlings's rule: base is the result without them,
// returned unchanged when none qualifies but for any skip notes.
func recallWithFoundlings(m *memory.Service, in api.RecallInput, base memory.RecallPacket, f foundlings.Prepared) recallPacket {
	limit, budget := 5, 8192
	if in.Limit != nil {
		limit = *in.Limit
	}
	if in.BudgetBytes != nil {
		budget = *in.BudgetBytes
	}
	out := recallPacket{SignetID: base.SignetID, Current: []recallHit{}, Conflicts: []recallConflict{}, MatchingCount: base.MatchingCount, ConflictCount: base.ConflictCount, Truncated: base.Truncated, Notice: base.Notice, FoundlingNotes: recallNotes(f.Skipped)}
	for _, h := range base.Current {
		out.Current = append(out.Current, recallHit{Hit: h})
	}
	for _, c := range base.Conflicts {
		out.Conflicts = append(out.Conflicts, recallConflict{Conflict: c})
	}
	baseOut := out
	if strings.TrimSpace(in.Query) == "" {
		// An empty query lists the scope's memory; foundlings don't join it.
		return baseOut
	}
	rels := make([]float64, len(base.Current))
	for i := range rels {
		rels[i] = math.Inf(1)
	}
	var items []recallItem
	if len(f.Canon) > 0 {
		// Recall of the primary signet fails open, as in the hook.
		primary, candidates, err := sharedRelevance(m, []memory.UnionQuery{{Text: in.Query, Scope: in.Scope}}, f.Canon, foundlingGuard)
		if err != nil {
			return baseOut
		}
		for i, h := range base.Current {
			if v, ok := primary[h.ID]; ok {
				rels[i] = v
			}
		}
		promoted, err := m.PromotedFrom()
		if err != nil {
			return baseOut
		}
		for _, c := range qualify(candidates, recallFoundlingBar, rels, f.Canon, promoted, nil) {
			l := label(f.Canon[c.source].Receipt)
			if c.conflict != nil {
				v := memory.Conflict{RecordID: c.conflict.RecordID, HeadIDs: []string{}, MoveScopes: c.conflict.MoveScopes}
				for _, r := range c.conflict.Revisions {
					v.HeadIDs = append(v.HeadIDs, r.ID)
				}
				items = append(items, recallItem{conflict: &recallConflict{Conflict: v, Foundling: l}, rel: c.rel})
				continue
			}
			items = append(items, recallItem{hit: &recallHit{Hit: memory.HitOf(c.revision), Foundling: l}, rel: c.rel})
		}
	}
	for _, l := range f.Legacy {
		l.Name = foundlingName(l.Name)
		items = append(items, recallItem{excerpt: &l, rel: 1})
	}
	items = items[:min(len(items), limit, foundlingLines)]
	for k := len(items); k >= 1; k-- {
		if p, ok := packRecall(baseOut, base, rels, items[:k], limit, budget); ok {
			return p
		}
	}
	return baseOut
}

// packRecall packs the base hits and the foundling items in merge order as
// memory.Service.Recall packs: base conflicts first, then hits up to limit,
// each kept only if the result fits budget. It reports whether the result
// meets the rule.
func packRecall(baseOut recallPacket, base memory.RecallPacket, rels []float64, items []recallItem, limit, budget int) (recallPacket, bool) {
	p := baseOut
	p.Current, p.Truncated = []recallHit{}, false
	p.Conflicts = append([]recallConflict{}, baseOut.Conflicts...)
	fits := func() bool { return encodedSize(p) <= budget }
	// Canon hits go right after the last base hit at least as relevant.
	var merged []recallItem
	for j := 0; j <= len(base.Current); j++ {
		for _, f := range items {
			if f.hit == nil {
				continue
			}
			at := 0
			for i, rel := range rels {
				if rel >= f.rel-foundlingEpsilon {
					at = i + 1
				}
			}
			if at == j {
				merged = append(merged, f)
			}
		}
		if j < len(base.Current) {
			merged = append(merged, recallItem{hit: &baseOut.Current[j], rel: rels[j]})
		}
	}
	shown, foundBytes, found := map[string]bool{}, 0, 0
	minCanon, legacy := math.Inf(1), false
	for _, f := range items {
		if f.conflict == nil || len(p.Conflicts) >= limit {
			continue
		}
		before := encodedSize(p)
		p.Conflicts = append(p.Conflicts, *f.conflict)
		if !fits() {
			p.Conflicts = p.Conflicts[:len(p.Conflicts)-1]
			continue
		}
		foundBytes += encodedSize(p) - before
		found++
		minCanon = min(minCanon, f.rel)
	}
	for _, item := range merged {
		if len(p.Current) >= limit {
			break
		}
		before := encodedSize(p)
		p.Current = append(p.Current, *item.hit)
		if !fits() {
			p.Current = p.Current[:len(p.Current)-1]
			continue
		}
		if item.hit.Foundling == nil {
			shown[item.hit.ID] = true
			continue
		}
		foundBytes += encodedSize(p) - before
		found++
		minCanon = min(minCanon, item.rel)
	}
	for _, f := range items {
		if f.excerpt == nil {
			continue
		}
		before := encodedSize(p)
		p.FoundlingExcerpts = append(p.FoundlingExcerpts, *f.excerpt)
		if !fits() {
			p.FoundlingExcerpts = p.FoundlingExcerpts[:len(p.FoundlingExcerpts)-1]
			continue
		}
		foundBytes += encodedSize(p) - before
		found++
		legacy = true
	}
	if found == 0 || foundBytes > foundlingCap(budget) {
		return p, false
	}
	for i, h := range base.Current {
		if !shown[h.ID] && (legacy || math.IsInf(minCanon, 1) || rels[i] >= minCanon-foundlingEpsilon) {
			return p, false
		}
	}
	p.Truncated = len(shown) < base.MatchingCount || len(base.Conflicts) < base.ConflictCount
	return p, true
}

// prepareFoundlings reads the auto references a memory_context prompt or a
// memory_recall query consults; anything else reads none.
func (s *signet) prepareFoundlings(ctx context.Context, name string, raw []byte) foundlings.Prepared {
	if !s.recaller.Serves() {
		return foundlings.Prepared{}
	}
	queries, ok := legacyQueries(name, raw)
	if !ok {
		return foundlings.Prepared{}
	}
	prepared := s.recaller.Prepare(ctx, queries)
	for _, skip := range prepared.Skipped {
		s.logSkip(skip)
	}
	return prepared
}

// skipLogEvery is how often the log repeats one reference's skip.
const skipLogEvery = 10 * time.Minute

// logSkip logs a reference recall skipped, at most once per skipLogEvery
// for each reference and reason, so an operator sees a legacy root too
// large for the deadline or a canon reference with no snapshot.
func (s *signet) logSkip(skip foundlings.Skip) {
	key := skip.FoundlingID + "\x00" + skip.Reason
	now := time.Now()
	s.skipMu.Lock()
	defer s.skipMu.Unlock()
	if last, ok := s.skipLogged[key]; ok && now.Sub(last) < skipLogEvery {
		return
	}
	if s.skipLogged == nil {
		s.skipLogged = map[string]time.Time{}
	}
	s.skipLogged[key] = now
	s.log.Printf("signet %s: foundling %s skipped in recall: %s", s.config.Slug, skip.FoundlingID, skip.Reason)
}

// legacyQueries are the legacy guards for a memory_context prompt (the
// whole prompt and each question clause) or a memory_recall query, and
// whether the call consults foundlings at all.
func legacyQueries(name string, raw []byte) ([]foundlings.LegacyQuery, bool) {
	var prompts []string
	switch name {
	case "memory_context":
		var in ContextInput
		if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil || in.Event != "prompt" {
			return nil, false
		}
		prompts = append([]string{in.Prompt}, questionClauses(in.Prompt)...)
	case "memory_recall":
		var in api.RecallInput
		if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil || strings.TrimSpace(in.Query) == "" {
			return nil, false
		}
		prompts = []string{in.Query}
	default:
		return nil, false
	}
	var queries []foundlings.LegacyQuery
	for _, q := range prompts {
		lq := foundlings.LegacyQuery{Terms: memory.Terms(significant(q))}
		for _, n := range names(q) {
			lq.Names = append(lq.Names, memory.Terms(significant(n))...)
		}
		queries = append(queries, lq)
	}
	return queries, true
}

// recallFoundlings adds the foundling items to memory_recall's envelope v.
func (s *signet) recallFoundlings(raw []byte, v api.Envelope, f foundlings.Prepared) api.Envelope {
	var in api.RecallInput
	base, ok := v.Result.(memory.RecallPacket)
	if !ok || strictjson.Decode(raw, &in, api.MaxInputBytes) != nil {
		return v
	}
	envelope := api.Success(recallWithFoundlings(s.memory, in, base, f))
	if encoded, err := json.Marshal(envelope); err != nil || len(encoded) > api.MaxOutputBytes {
		return api.Failure("output.invalid", "Response could not be represented within the output limit.", false)
	}
	return envelope
}
