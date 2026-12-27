package memory

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// The ranker's word-form work is counted (wordWork), not timed, so these
// guards don't flake under load (#476 acceptance 4). Each runs
// Store.Recall's ranking (recallHeads) over revisions held in memory.

// countWork runs one recall over heads and returns its word-form work.
func countWork(t *testing.T, query string, heads map[string][]Revision) workCount {
	t.Helper()
	states := map[string]VisibilityState{}
	for id, revisions := range heads {
		states[id] = VisibilityState{State: "visible", Placement: Placement{Scope: revisions[0].Scope}}
	}
	var w workCount
	wordWork = &w
	defer func() { wordWork = nil }()
	(&Store{}).recallHeads(Query{Text: query, AllScopes: true, Limit: len(heads)}, Packet{}, heads, states)
	return w
}

// guardWords are lowercase prose words, so inflected runs on them.
func guardWords(r *rand.Rand, n int, prefix string) []string {
	syllables := []string{"ka", "lo", "ver", "min", "tor", "sal", "pe", "dri", "mon", "ul", "fen", "gra"}
	out := make([]string, n)
	for i := range out {
		w := prefix
		for range 3 {
			w += syllables[r.IntN(len(syllables))]
		}
		out[i] = w + []string{"", "s", "ed", "ing", "e"}[r.IntN(5)]
	}
	return out
}

// guardHeads is n revisions of kind, each with a summary from summary(i)
// and a body of shared words (which a query can match) followed by extra
// words of the revision's own (which none can).
func guardHeads(kind string, n, shared, extra int, summary func(i int) string) map[string][]Revision {
	r := rand.New(rand.NewPCG(476, 4))
	vocabulary := guardWords(r, 400, "")
	heads := map[string][]Revision{}
	for i := range n {
		body := make([]string, 0, shared+extra)
		for range shared {
			body = append(body, vocabulary[r.IntN(len(vocabulary))])
		}
		body = append(body, guardWords(r, extra, fmt.Sprintf("zq%c%c", 'a'+i%26, 'a'+i/26%26))...)
		rev := Revision{ID: fmt.Sprintf("revision-guard-%04d", i), RecordID: fmt.Sprintf("record-guard-%04d", i), Kind: kind,
			Scope: Scope{Kind: "project", ID: "project-guard"}, Summary: summary(i), Body: strings.Join(body, " "),
			RecordedAt: fmt.Sprintf("2026-01-01T00:%02d:%02dZ", i/60%60, i%60), EffectiveFrom: fmt.Sprintf("2026-01-01T00:%02d:%02dZ", i/60%60, i%60)}
		heads[rev.RecordID] = []Revision{rev}
	}
	return heads
}

// A query's word-form work grows with its terms, not with the length of
// the records it ranks: per term and record it is a few lookups, where the
// per-word loop before #476 called inflected twice for every word of every
// record.
func TestRankingWorkGrowsWithTermsNotWords(t *testing.T) {
	if raceEnabled {
		t.Skip("sets the package's work counter; bin/ci's plain step runs it")
	}
	r := rand.New(rand.NewPCG(476, 5))
	query := func(n int) string { return strings.Join(guardWords(r, n, ""), " ") }
	short, long := query(50), query(100)
	summary := func(i int) string { return fmt.Sprintf("Synthetic fact %d", i) }
	brief := guardHeads("fact", 200, 20, 0, summary)
	wordy := guardHeads("fact", 200, 20, 480, summary)
	for _, c := range []struct {
		name  string
		heads map[string][]Revision
	}{{"20-word records", brief}, {"500-word records", wordy}} {
		a, b := countWork(t, short, c.heads), countWork(t, long, c.heads)
		t.Logf("%s: 50 terms %+v, 100 terms %+v", c.name, a, b)
		if a.lookups == 0 || a.inflected == 0 || b.lookups == 0 || b.inflected == 0 {
			t.Fatalf("%s: a counter counted nothing: %+v, %+v", c.name, a, b)
		}
		// Twice the terms, at most twice the work (and a little for the
		// terms' own inflections).
		if b.lookups+b.inflected > 2*(a.lookups+a.inflected)*11/10 {
			t.Errorf("%s: twice the terms took %d operations against %d", c.name, b.lookups+b.inflected, a.lookups+a.inflected)
		}
		// Exactly one lookup for each term and each of its inflections, in
		// each record: a counter that undercounts fails here.
		for _, w := range []struct {
			query string
			got   int
		}{{short, a.lookups}, {long, b.lookups}} {
			want, seen := 0, map[string]bool{}
			for _, term := range terms(w.query) {
				if !seen[term] {
					seen[term] = true
					want += (1 + len(inflections(term))) * len(c.heads)
				}
			}
			if w.got != want {
				t.Errorf("%s: %d lookups, want %d", c.name, w.got, want)
			}
		}
		// A few lookups per term and record, however long the records.
		if per := float64(b.lookups) / float64(100*len(c.heads)); per > 10 {
			t.Errorf("%s: %.1f lookups per term and record", c.name, per)
		}
	}
	a, b := countWork(t, long, brief), countWork(t, long, wordy)
	if b.lookups+b.inflected > (a.lookups+a.inflected)*11/10 {
		t.Errorf("25 times the words per record took %d operations against %d", b.lookups+b.inflected, a.lookups+a.inflected)
	}
}

// The same-subject check's work grows linearly with the words of the
// records it compares, not with their product: before #476, overlap
// compared every pair of words with inflected.
func TestSubjectWorkGrowsLinearlyWithWords(t *testing.T) {
	if raceEnabled {
		t.Skip("sets the package's work counter; bin/ci's plain step runs it")
	}
	// Decisions on one subject: their summaries match through inflections,
	// so every pair reaches the body comparison.
	summary := func(i int) string {
		return []string{"Deploy the cached garden", "Deploying the caches garden", "Deployed cache gardens"}[i%3]
	}
	const query = "deploy cached garden"
	// Every body word is the record's own, so ten times the words is ten
	// times the distinct words whose inflections are worked out.
	brief := countWork(t, query, guardHeads("decision", 60, 0, 20, summary))
	wordy := countWork(t, query, guardHeads("decision", 60, 0, 200, summary))
	t.Logf("20-word bodies %+v, 200-word bodies %+v", brief, wordy)
	for _, w := range []workCount{brief, wordy} {
		if w.lookups == 0 || w.overlap == 0 || w.inflected == 0 || w.pairs == 0 {
			t.Fatalf("a counter counted nothing: %+v", w)
		}
	}
	// Ten times the words: at least about ten times the overlap lookups,
	// so a counter that stops counting fails.
	if wordy.overlap < 5*brief.overlap {
		t.Errorf("ten times the words took %d overlap lookups against %d", wordy.overlap, brief.overlap)
	}
	if brief.pairs != wordy.pairs {
		t.Fatalf("the pairs checked differ: %d and %d", brief.pairs, wordy.pairs)
	}
	// Ten times the words: at most about ten times the work, where a
	// comparison of every pair of words takes about a hundred.
	const ratio = 10 * 3 / 2
	if wordy.overlap > ratio*brief.overlap || wordy.inflected > ratio*brief.inflected {
		t.Errorf("ten times the words took %d overlap lookups and %d inflected calls, against %d and %d", wordy.overlap, wordy.inflected, brief.overlap, brief.inflected)
	}
}
