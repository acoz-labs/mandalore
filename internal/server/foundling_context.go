package server

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/memory"
)

// #276: recall consults the foundlings a signet serves with recall auto.
// docs/changes/276-recall-foundlings/plan.md states the rule; in brief:
//
//   - Primary and canon records are ranked as one corpus
//     (memory.Service.RecallUnion), so their relevance compares. Within
//     foundlingEpsilon two relevances are equal.
//   - A canon item qualifies at relevance at least the tool's bar and at least
//     contextRelativeStrength of the best primary or canon relevance. A
//     legacy excerpt qualifies through its guard and ranks last.
//   - Foundling items take at most a quarter of the budget, and at most
//     foundlingLines lines in the hook.
//   - The output without foundlings is the base. A foundling item takes a
//     base item's place only when strictly more relevant, a legacy excerpt
//     never; base lines without a relevance stay as they are, and the scopes
//     list may shorten to a prefix of the base's. With no qualifying
//     foundling item, the base is returned byte for byte.

// contextFoundlingBar and recallFoundlingBar are the relevance a canon item
// needs to join the hook's context and memory_recall's result: #276's one
// tuning knob (at least 1). With collisionGuard, bar 1 adds no injection on
// any no-answer tuning prompt (docs/retrieval.md has the sweep).
var contextFoundlingBar, recallFoundlingBar = 1.0, 1.0

const (
	foundlingLines   = 3
	foundlingEpsilon = 1e-9
	// foundlingNameBytes caps a reference's name in a line.
	foundlingNameBytes = 32
)

// foundlingCap is the most bytes foundling items take of a budget.
func foundlingCap(budget int) int { return budget / 4 }

// canonCandidate is a canon record or conflict and its shared relevance.
type canonCandidate struct {
	source   int
	revision memory.Revision
	conflict *memory.RevisionConflict
	rel      float64
}

// promptQueries are the queries relevant runs for a prompt, over every
// scope: the whole prompt and its question clauses, each with its names and
// lead, and again with its either-or leads.
func promptQueries(prompt string) []memory.UnionQuery {
	var out []memory.UnionQuery
	for _, q := range append([]string{prompt}, questionClauses(prompt)...) {
		query := significant(q)
		if query == "" {
			continue
		}
		var l []string
		if first := lead(q); first != "" {
			l = []string{first}
		}
		out = append(out, memory.UnionQuery{Text: query, Names: names(q), Leads: l, AllScopes: true})
		if e := eitherOrLeads(q); e != nil {
			out = append(out, memory.UnionQuery{Text: query, Names: names(q), Leads: e, AllScopes: true})
		}
	}
	return out
}

// sharedRelevance ranks each query over the primary signet and every canon
// snapshot as one corpus. It returns each primary revision's relevance, and
// each canon record's and conflict's, the largest over the queries, the
// candidates best first.
func sharedRelevance(m *memory.Service, queries []memory.UnionQuery, canon []foundlings.CanonSource, guard bool) (map[string]float64, []canonCandidate, error) {
	others := make([]*memory.Service, len(canon))
	for i, c := range canon {
		others[i] = c.Service
	}
	primary := map[string]float64{}
	found := map[string]*canonCandidate{}
	for _, q := range queries {
		packets, err := m.RecallUnion(others, q)
		if err != nil {
			return nil, nil, err
		}
		records, _ := relevance(packets[0])
		for id, v := range records {
			primary[id] = max(primary[id], v)
		}
		for i, p := range packets[1:] {
			records, conflicts := relevance(p)
			if guard {
				records, conflicts = collisionGuard(p, records), collisionGuard(p, conflicts)
			}
			for _, r := range p.Current {
				key := fmt.Sprintf("%d\x00r\x00%s", i, r.ID)
				if found[key] == nil {
					found[key] = &canonCandidate{source: i, revision: r}
				}
				found[key].rel = max(found[key].rel, records[r.ID])
			}
			for _, c := range p.Conflicts {
				key := fmt.Sprintf("%d\x00c\x00%s", i, c.RecordID)
				if found[key] == nil {
					found[key] = &canonCandidate{source: i, conflict: &c}
				}
				found[key].rel = max(found[key].rel, conflicts[c.RecordID])
			}
		}
	}
	out := []canonCandidate{}
	for _, c := range found {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if math.Abs(a.rel-b.rel) > foundlingEpsilon {
			return a.rel > b.rel
		}
		if a.source != b.source {
			return a.source < b.source
		}
		return a.key() < b.key()
	})
	return primary, out, nil
}

// foundlingGuard turns on collisionGuard for canon candidates; tests turn
// it off to compare.
var foundlingGuard = true

// collisionGuard is #262's name-collision check applied to a canon
// snapshot's candidates: a prompt that names something no candidate holds
// is about something else, even where a canon record matches one of its
// terms in its summary, and a canon record that matches just one of the
// prompt's two or more informative content terms ("When do Larkspur flowers
// bloom?" against a meeting room called Larkspur) is a collision, not an
// answer. A term every candidate holds, such as a scoped recall's scope ID,
// is not informative (memory.Packet.Matched). The primary signet's own
// rules are unchanged.
func collisionGuard(p memory.Packet, rel map[string]float64) map[string]float64 {
	out := map[string]float64{}
	for id, v := range rel {
		matched := p.Matched[id]
		for _, c := range p.Conflicts {
			if c.RecordID == id {
				for _, r := range c.Revisions {
					matched = max(matched, p.Matched[r.ID])
				}
			}
		}
		if len(p.AbsentNames) > 0 || p.ContentTerms >= 2 && matched < 2 {
			v = 0
		}
		out[id] = v
	}
	return out
}

func (c canonCandidate) key() string {
	if c.conflict != nil {
		return c.conflict.RecordID
	}
	return c.revision.RecordID
}

// qualify keeps the canon candidates relevant enough beside the base items,
// best first: not promoted into the primary signet, not injected in this
// session, at least bar and at least contextRelativeStrength of the best
// finite relevance among the base items and candidates.
func qualify(candidates []canonCandidate, bar float64, base []float64, canon []foundlings.CanonSource, promoted map[string]bool, session *contextSession) []canonCandidate {
	best := 0.0
	for _, rel := range base {
		if !math.IsInf(rel, 1) {
			best = max(best, rel)
		}
	}
	for _, c := range candidates {
		best = max(best, c.rel)
	}
	out := []canonCandidate{}
	for _, c := range candidates {
		if c.rel < bar || c.rel < contextRelativeStrength*best {
			continue
		}
		if c.conflict == nil {
			locator := "memory/records/" + c.revision.RecordID + "/" + c.revision.ID + ".json"
			if promoted[canon[c.source].Receipt.FoundlingID+"\x00"+locator] || len(session.fresh([]memory.Revision{c.revision})) == 0 {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

// foundlingText is foundling text for a line: control characters (C0, C1,
// so no terminal escape) and invisible format characters (category Cf:
// bidirectional overrides and isolates, zero-width characters, direction
// marks, U+FEFF) dropped, then collapsed to one line as oneLine does.
func foundlingText(s string) string {
	return oneLine(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s))
}

// foundlingName is a reference's name for a line: one line, at most
// foundlingNameBytes.
func foundlingName(name string) string {
	name = foundlingText(name)
	if len(name) > foundlingNameBytes {
		name = name[:foundlingNameBytes]
		for !utf8.ValidString(name) {
			name = name[:len(name)-1]
		}
	}
	return name
}

// canonItem is a canon candidate's line.
func canonItem(c canonCandidate, receipt foundlings.CanonReceipt) contextItem {
	name := foundlingName(receipt.Name)
	if c.conflict != nil {
		line := fmt.Sprintf("%s has %d competing revisions; inspect foundling_canon_heads.", foundlingText(c.conflict.RecordID), len(c.conflict.Revisions))
		return contextItem{entry: contextEntry{prefix: "Foundling conflict (canon " + name + "): " + line}, foundling: true, rel: c.rel}
	}
	r := c.revision
	claim := foundlingText(r.Summary)
	if body := foundlingText(r.Body); body != "" {
		claim += ": " + body
	}
	return contextItem{entry: contextEntry{prefix: "Foundling (canon " + name + "): ", claim: claim, meta: " [" + canonIdentity(r.RecordID, receipt) + "]"}, ids: []string{r.ID}, foundling: true, rel: c.rel}
}

// canonIdentity is what a canon line needs to find its record again.
func canonIdentity(recordID string, receipt foundlings.CanonReceipt) string {
	observed := receipt.ObservedAt
	if at, err := time.Parse(time.RFC3339Nano, receipt.ObservedAt); err == nil {
		observed = at.UTC().Format("2006-01-02T15:04Z")
	}
	commit := receipt.Commit
	if len(commit) > 12 {
		commit = commit[:12]
	}
	out := fmt.Sprintf("%s, foundling %s, commit %s, observed %s", foundlingText(recordID), foundlingText(receipt.FoundlingID), foundlingText(commit), foundlingText(observed))
	if receipt.State == "stale" && receipt.AgeSeconds != nil {
		out += ", stale " + age(*receipt.AgeSeconds)
	}
	return out
}

// age is a snapshot's age in its largest whole unit.
func age(seconds int64) string {
	switch d := time.Duration(seconds) * time.Second; {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// legacyItem is a legacy excerpt's line.
func legacyItem(l foundlings.LegacyMatch) contextItem {
	pin := l.Pin.Value
	if len(pin) > 12 {
		pin = pin[:12]
	}
	meta := fmt.Sprintf(" [foundling %s, registration %s, %s, pin %s:%s]", foundlingText(l.FoundlingID), foundlingText(l.RegistrationID), foundlingText(l.Locator), foundlingText(l.Pin.Algorithm), foundlingText(pin))
	return contextItem{entry: contextEntry{prefix: "Foundling excerpt (legacy " + foundlingName(l.Name) + "): ", claim: foundlingText(foundlings.MaskRecordIDs(l.Text)), meta: meta},
		ids: []string{"legacy\x00" + l.FoundlingID + "\x00" + l.Locator + "\x00" + l.ContentSHA256}, foundling: true, legacy: true, rel: 1}
}

// skipNote is the hook's line for skipped references.
func skipNote(skipped []foundlings.Skip) string {
	if len(skipped) == 0 {
		return ""
	}
	parts := []string{}
	for _, s := range skipped {
		parts = append(parts, fmt.Sprintf("%s (%s)", foundlingName(s.Name), s.Reason))
	}
	return "- Foundlings skipped: " + strings.Join(parts, ", ") + "."
}

// mergeFoundlings places each canon item right after the last base item at
// least as relevant, keeping both lists' orders, and legacy items last.
func mergeFoundlings(base, items []contextItem) []contextItem {
	at := make([]int, len(items))
	for i, f := range items {
		at[i] = len(base)
		if f.legacy {
			continue
		}
		at[i] = 0
		for j, b := range base {
			if b.rel >= f.rel-foundlingEpsilon {
				at[i] = j + 1
			}
		}
	}
	out := []contextItem{}
	for j := 0; j <= len(base); j++ {
		for i, f := range items {
			if at[i] == j {
				out = append(out, f)
			}
		}
		if j < len(base) {
			out = append(out, base[j])
		}
	}
	return out
}

// foundlingAllowed checks a rendering with foundlings against the base: at
// least one foundling item, within the caps; every base item left out
// strictly less relevant than every canon item shown, and none left out if a
// legacy excerpt is shown; and every base line without a relevance shown as
// it was.
func foundlingAllowed(r rendered, plan contextPlan, base rendered, baseItems []contextItem, budget int) bool {
	shown, lines, bytes := map[string]bool{}, 0, 0
	minCanon, legacy := math.Inf(1), false
	for _, l := range r.lines {
		if l.kind == lineNote {
			bytes += 1 + len(l.text)
		}
		if l.kind != lineItem {
			continue
		}
		item := plan.items[l.item]
		if !item.foundling {
			shown[item.ids[0]] = true
			continue
		}
		lines++
		bytes += 1 + len(l.text)
		if item.legacy {
			legacy = true
		} else {
			minCanon = min(minCanon, item.rel)
		}
	}
	if lines == 0 || lines > foundlingLines || bytes > foundlingCap(budget) {
		return false
	}
	for _, b := range baseItems {
		if shown[b.ids[0]] {
			continue
		}
		if legacy || math.IsInf(minCanon, 1) || b.rel >= minCanon-foundlingEpsilon {
			return false
		}
	}
	for _, l := range base.lines {
		if l.kind != lineItem && !r.has(l.kind, l.text) {
			return false
		}
	}
	return true
}

// withinCap fits the items into room bytes: the first may be clipped to
// fit, keeping contextMinClaim bytes of its claim as packTop does; later
// ones go whole. It reports whether they fit.
func withinCap(items []contextItem, room int) ([]contextItem, bool) {
	out := slices.Clone(items)
	rest := 0
	for _, item := range out[1:] {
		rest += item.entry.size()
	}
	first := out[0].entry
	if first.size()-len(first.claim)+min(len(first.claim), contextMinClaim) > room-rest {
		return nil, false
	}
	out[0].entry = first.clip(room - rest)
	return out, true
}

// withFoundlings is the prompt's context with the foundling items that
// qualify, or the base, the context without them, byte for byte.
func (b contextBuild) withFoundlings(budget int, base rendered) contextResult {
	plan := b.plan
	var baseItems []contextItem
	for _, l := range base.lines {
		if l.kind == lineItem {
			baseItems = append(baseItems, plan.items[l.item])
		}
	}
	var items []contextItem
	if len(b.f.Canon) > 0 {
		rels := []float64{}
		for i := range baseItems {
			if v, ok := b.primary[baseItems[i].ids[0]]; ok {
				baseItems[i].rel = v
			}
			rels = append(rels, baseItems[i].rel)
		}
		for _, c := range qualify(b.candidates, contextFoundlingBar, rels, b.f.Canon, b.promoted, b.session) {
			items = append(items, canonItem(c, b.f.Canon[c.source].Receipt))
		}
	}
	for _, l := range b.f.Legacy {
		item := legacyItem(l)
		if len(b.session.fresh([]memory.Revision{{ID: item.ids[0]}})) > 0 {
			items = append(items, item)
		}
	}
	items = items[:min(len(items), foundlingLines)]
	note := skipNote(b.f.Skipped)
	for k := len(items); k >= 1; k-- {
		chosen, ok := withinCap(items[:k], foundlingCap(budget)-len(note)-1)
		if !ok {
			if chosen, ok = withinCap(items[:k], foundlingCap(budget)); !ok {
				continue
			}
		}
		merged := plan
		merged.items = mergeFoundlings(baseItems, chosen)
		for _, n := range []string{note, ""} {
			r := merged.render(budget, b.scopes, &contextFit{base: base, note: n})
			if foundlingAllowed(r, merged, base, baseItems, budget) {
				return r.result()
			}
			if n == "" {
				break
			}
		}
	}
	return base.result()
}
