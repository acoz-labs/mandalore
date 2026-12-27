package memory

import (
	"slices"
	"time"
)

// Two decisions (or two preferences) in one scope are on one subject when
// their summaries share at least subjectSummaryOverlap of their content terms
// and their bodies at least subjectBodyOverlap (Jaccard over content terms,
// an inflection counting as the same term). "Editor" and "Editor theme"
// share a summary word but not a subject.
const subjectSummaryOverlap, subjectBodyOverlap = 2.0 / 3, 0.3

// RankNewerFirst puts the newer of two records on one subject directly ahead
// of the older in recall, and reports the pairs (Packet.Newer) so the hook
// brings the newer with the older. Tests turn it off to show what both
// halves change.
var RankNewerFirst = true

// OnOneSubject reports whether two records are on one subject: same scope,
// both decisions or both preferences, near-identical summaries and
// overlapping bodies. Neither supersedes the other; both stay current.
func OnOneSubject(a, b Revision) bool {
	return onOneSubject(a, b, indexTerms(a), indexTerms(b), inflections)
}

// onOneSubject is OnOneSubject on the revisions' term indexes, with forms
// giving a term's inflections (inflections, or a memo of it).
func onOneSubject(a, b Revision, ia, ib termIndex, forms func(string) []string) bool {
	if a.RecordID == b.RecordID || a.Scope != b.Scope || a.Kind != b.Kind || a.Kind != "decision" && a.Kind != "preference" {
		return false
	}
	return overlap(ia.summary, ib.summary, forms) >= subjectSummaryOverlap && overlap(ia.body, ib.body, forms) >= subjectBodyOverlap
}

// overlap is the Jaccard index of two term sets' content terms, an inflection
// of a term (one of forms(term)) counting as the term. Function words are
// dropped from both sets before any matching, and each of a's terms counts
// once however many of b's match it.
func overlap(a, b map[string]bool, forms func(string) []string) float64 {
	in := func(m map[string]bool, t string) bool {
		if wordWork != nil {
			wordWork.overlap++
		}
		return m[t] && !functionWords[t]
	}
	count := func(m map[string]bool) int {
		n := 0
		for t := range m {
			if !functionWords[t] {
				n++
			}
		}
		return n
	}
	shared := 0
	for x := range a {
		if functionWords[x] {
			continue
		}
		if in(b, x) || slices.ContainsFunc(forms(x), func(y string) bool { return in(b, y) }) {
			shared++
		}
	}
	union := count(a) + count(b) - shared
	if union == 0 {
		return 0
	}
	return float64(shared) / float64(union)
}

// newer reports whether a took effect after b: by effective time, then
// recorded time, then revision ID.
func newer(a, b Revision) bool {
	ea, _ := time.Parse(time.RFC3339Nano, a.EffectiveFrom)
	eb, _ := time.Parse(time.RFC3339Nano, b.EffectiveFrom)
	if !ea.Equal(eb) {
		return ea.After(eb)
	}
	ra, _ := time.Parse(time.RFC3339Nano, a.RecordedAt)
	rb, _ := time.Parse(time.RFC3339Nano, b.RecordedAt)
	if !ra.Equal(rb) {
		return ra.After(rb)
	}
	return a.ID > b.ID
}

// newerFirst moves the newer of each pair of ranked records on one subject
// directly ahead of the older when the older ranks above it; nothing else
// moves. It returns, by revision ID, the newer record on the same subject of
// each ranked record that has one among pool (every current record the query
// could return), matching the query or not, so a caller that keeps the older
// can bring the newer.
func (s *Store) newerFirst(ranked, pool []Revision) map[string]Revision {
	if !RankNewerFirst {
		return nil
	}
	type group struct {
		scope Scope
		kind  string
	}
	guidance := map[group][]Revision{}
	for _, r := range pool {
		if r.Kind == "decision" || r.Kind == "preference" {
			g := group{r.Scope, r.Kind}
			guidance[g] = append(guidance[g], r)
		}
	}
	// Each term's inflections are worked out once per call, not per pair.
	memo := map[string][]string{}
	forms := func(t string) []string {
		f, ok := memo[t]
		if !ok {
			f = inflections(t)
			memo[t] = f
		}
		return f
	}
	pairs := map[string]Revision{}
	for _, r := range ranked {
		for _, other := range guidance[group{r.Scope, r.Kind}] {
			if wordWork != nil {
				wordWork.pairs++
			}
			if newer(other, r) && onOneSubject(r, other, s.reads.index(r), s.reads.index(other), forms) {
				if n, ok := pairs[r.ID]; !ok || newer(other, n) {
					pairs[r.ID] = other
				}
			}
		}
	}
	for i := 0; i < len(ranked); i++ {
		n, ok := pairs[ranked[i].ID]
		if !ok {
			continue
		}
		for j := i + 1; j < len(ranked); j++ {
			if ranked[j].ID == n.ID {
				copy(ranked[i+1:j+1], ranked[i:j])
				ranked[i] = n
				break
			}
		}
	}
	return pairs
}
