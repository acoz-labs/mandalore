package server

import (
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// gateWorld is a synthetic signet for meaningDecide: records named by
// letter, each with a cosine score against the prompt (absent: no vector),
// a sensitivity and an optional newer record.
type gateWorld struct {
	revs   map[string]memory.Revision
	scores map[string]float64
	newer  map[string]string // older record → newer record
}

func newGateWorld() *gateWorld {
	return &gateWorld{revs: map[string]memory.Revision{}, scores: map[string]float64{}, newer: map[string]string{}}
}

// add makes record id with score s (NaN: no vector) and sensitivity sens.
func (w *gateWorld) add(id string, s float64, sens string) {
	w.revs[id] = memory.Revision{ID: "rev-" + id, RecordID: id, Summary: "summary " + id, Body: "body " + id, Sensitivity: sens}
	if !math.IsNaN(s) {
		w.scores[id] = s
	}
}

// ranking builds the matrix the gate scores against, a 2-dimensional one
// where record id's vector is at score s from the query, and ranks it as
// the server does. Records named in stale get a vector of other text.
func (w *gateWorld) ranking(stale ...string) meaningRanking {
	m := embedder.NewMatrix(2)
	for id, s := range w.scores {
		r := w.revs[id]
		sha := searchindex.ContentSHA256(searchindex.EmbedText(r.Summary, r.Body, sql.NullString{}))
		if slices.Contains(stale, id) {
			sha = searchindex.ContentSHA256("older text")
		}
		m.Set(id+"#0", sha, "scope", []float32{float32(s), float32(math.Sqrt(1 - s*s))})
	}
	return rankByMeaningAll(w.revs, m, []float32{1, 0})
}

func (w *gateWorld) picks(ids ...string) []memory.Revision {
	var out []memory.Revision
	for _, id := range ids {
		out = append(out, w.revs[id])
	}
	return out
}

func (w *gateWorld) newerMap() map[string]memory.Revision {
	out := map[string]memory.Revision{}
	for older, newer := range w.newer {
		out[w.revs[older].ID] = w.revs[newer]
	}
	return out
}

func gateRecords(rs []memory.Revision) string {
	var ids []string
	for _, r := range rs {
		ids = append(ids, r.RecordID)
	}
	return strings.Join(ids, " ")
}

// The gate's five rules and the requester's rulings, case by case (#478,
// plan tables B and R). Records "f…" are fillers ranked above the others,
// to push them out of places 1–10.
func TestMeaningDecide(t *testing.T) {
	nan := math.NaN()
	for _, tc := range []struct {
		name  string
		setup func(w *gateWorld)
		picks []string
		given []string
		long  bool
		stale []string
		want  string
	}{
		{name: "kept at 0.36 at any place",
			setup: func(w *gateWorld) { fillers(w, 12); w.add("a", 0.36, "private") },
			picks: []string{"a"}, want: "a"},
		{name: "0.28 kept only in places 1-10",
			setup: func(w *gateWorld) { fillers(w, 9); w.add("a", 0.30, "private"); w.add("b", 0.29, "private") },
			picks: []string{"a", "b"}, want: "a"},
		{name: "place 10 is in, ties broken by record ID",
			setup: func(w *gateWorld) { fillers(w, 9); w.add("b", 0.28, "private"); w.add("a", 0.28, "private") },
			picks: []string{"b", "a"}, want: "a"},
		{name: "below 0.28 dropped even at place 1",
			setup: func(w *gateWorld) { w.add("a", 0.27, "private") },
			picks: []string{"a"}, want: ""},
		{name: "no vector: kept if picked, never added",
			setup: func(w *gateWorld) { w.add("a", nan, "private"); w.add("b", nan, "private") },
			picks: []string{"a"}, want: "a"},
		{name: "a stale vector counts as none",
			setup: func(w *gateWorld) { w.add("a", 0.10, "private"); w.add("b", 0.90, "private") },
			stale: []string{"a", "b"}, picks: []string{"a"}, want: "a"},
		{name: "at most 3 kept",
			setup: func(w *gateWorld) {
				for _, id := range []string{"a", "b", "c", "d"} {
					w.add(id, 0.40, "private")
				}
			},
			picks: []string{"d", "c", "b", "a"}, want: "d c b"},
		{name: "a long prompt keeps at 0.50 only and adds nothing",
			setup: func(w *gateWorld) {
				w.add("a", 0.49, "private")
				w.add("b", 0.50, "private")
				w.add("c", 0.90, "private")
			},
			picks: []string{"a", "b"}, long: true, want: "b"},
		{name: "added at 0.50, best first, at most 2",
			setup: func(w *gateWorld) {
				w.add("a", 0.40, "private")
				w.add("x", 0.50, "private")
				w.add("y", 0.70, "private")
				w.add("z", 0.60, "private")
				w.add("w", 0.49, "private")
			},
			picks: []string{"a"}, want: "a y z"},
		{name: "3 kept and 2 added: 5 in all",
			setup: func(w *gateWorld) {
				for _, id := range []string{"a", "b", "c"} {
					w.add(id, 0.40, "private")
				}
				for _, id := range []string{"x", "y", "z"} {
					w.add(id, 0.80, "private")
				}
			},
			picks: []string{"a", "b", "c"}, want: "a b c x y"},
		{name: "never added: kept, given, sensitive or restricted; picks keep them",
			setup: func(w *gateWorld) {
				w.add("s", 0.90, "sensitive")
				w.add("r", 0.90, "restricted")
				w.add("g", 0.90, "public")
				w.add("p", 0.60, "private")
				w.add("k", 0.95, "sensitive")
			},
			picks: []string{"k"}, given: []string{"g"}, want: "k p"},
		{name: "nothing picked: additions still answer",
			setup: func(w *gateWorld) { w.add("x", 0.55, "private") },
			picks: nil, want: "x"},
		{name: "pair: the older passes and brings the newer ahead",
			setup: func(w *gateWorld) {
				w.add("n", 0.10, "private")
				w.add("o", 0.40, "private")
				w.newer["o"] = "n"
			},
			picks: []string{"n", "o"}, want: "n o"},
		{name: "pair: only the newer passes, alone",
			setup: func(w *gateWorld) {
				w.add("n", 0.40, "private")
				w.add("o", 0.10, "private")
				w.newer["o"] = "n"
			},
			picks: []string{"n", "o"}, want: "n"},
		{name: "pair: one place left goes to the newer, alone",
			setup: func(w *gateWorld) {
				w.add("a", 0.40, "private")
				w.add("b", 0.40, "private")
				w.add("n", 0.10, "private")
				w.add("o", 0.40, "private")
				w.newer["o"] = "n"
			},
			picks: []string{"a", "b", "n", "o"}, want: "a b n"},
		{name: "pair: counts two of the three kept places",
			setup: func(w *gateWorld) {
				w.add("n", 0.10, "private")
				w.add("o", 0.40, "private")
				w.add("a", 0.40, "private")
				w.add("b", 0.40, "private")
				w.newer["o"] = "n"
			},
			picks: []string{"n", "o", "a", "b"}, want: "n o a"},
		{name: "pair: a kept pair and two additions make five",
			setup: func(w *gateWorld) {
				w.add("n", 0.10, "private")
				w.add("o", 0.40, "private")
				w.add("k", 0.40, "private")
				w.add("x", 0.70, "private")
				w.add("y", 0.65, "private")
				w.add("z", 0.60, "private")
				w.newer["o"] = "n"
			},
			picks: []string{"n", "o", "k"}, want: "n o k x y"},
		{name: "pair: the newer already given, the older alone",
			setup: func(w *gateWorld) {
				w.add("n", 0.40, "private")
				w.add("o", 0.40, "private")
				w.newer["o"] = "n"
			},
			picks: []string{"o"}, given: []string{"n"}, want: "o"},
		{name: "pair: the older picked without its newer (cut), the newer with no vector: the older kept alone",
			setup: func(w *gateWorld) {
				w.add("n", math.NaN(), "private")
				w.add("o", 0.40, "private")
				w.newer["o"] = "n"
			},
			picks: []string{"o"}, want: "o"},
		{name: "pair: the older picked, its newer given and with no vector: the older kept alone",
			setup: func(w *gateWorld) {
				w.add("n", math.NaN(), "private")
				w.add("o", 0.40, "private")
				w.newer["o"] = "n"
			},
			picks: []string{"o"}, given: []string{"n"}, want: "o"},
		{name: "added pair: the newer just ahead, both counted",
			setup: func(w *gateWorld) {
				w.add("o", 0.80, "private")
				w.add("n", 0.20, "private")
				w.add("x", 0.70, "private")
				w.newer["o"] = "n"
			},
			picks: nil, want: "n o"},
		{name: "added pair that doesn't fit: the older dropped, the newer judged alone",
			setup: func(w *gateWorld) {
				w.add("x", 0.90, "private")
				w.add("o", 0.80, "private")
				w.add("n", 0.60, "private")
				w.newer["o"] = "n"
			},
			picks: nil, want: "x n"},
		{name: "added pair that doesn't fit, the newer below 0.50: neither",
			setup: func(w *gateWorld) {
				w.add("x", 0.90, "private")
				w.add("o", 0.80, "private")
				w.add("n", 0.20, "private")
				w.add("y", 0.55, "private")
				w.newer["o"] = "n"
			},
			picks: nil, want: "x y"},
		{name: "added pair, the newer given: neither",
			setup: func(w *gateWorld) {
				w.add("o", 0.80, "private")
				w.add("n", 0.20, "private")
				w.newer["o"] = "n"
			},
			picks: nil, given: []string{"n"}, want: ""},
		{name: "added pair, the newer restricted: neither",
			setup: func(w *gateWorld) {
				w.add("o", 0.80, "private")
				w.add("n", 0.20, "restricted")
				w.newer["o"] = "n"
			},
			picks: nil, want: ""},
		{name: "added older whose newer is kept: added alone",
			setup: func(w *gateWorld) {
				w.add("n", 0.40, "private")
				w.add("o", 0.80, "private")
				w.newer["o"] = "n"
			},
			picks: []string{"n"}, want: "n o"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newGateWorld()
			tc.setup(w)
			given := map[string]bool{}
			for _, id := range tc.given {
				given[w.revs[id].ID] = true
			}
			d := meaningDecide(w.picks(tc.picks...), w.newerMap(), w.ranking(tc.stale...), func(id string) bool { return given[id] }, tc.long)
			if got := gateRecords(d.Records); got != tc.want {
				t.Fatalf("gave %q, want %q (kept %+v, added %+v)", got, tc.want, d.Kept, d.Added)
			}
		})
	}
}

// fillers adds n records ranked above everything else in a test.
func fillers(w *gateWorld, n int) {
	for i := range n {
		w.add(fmt.Sprintf("f%02d", i), 0.45-float64(i)*0.001, "private")
	}
}

// The ranking covers every record with a current vector, not a 50-record
// list, and places run 1, 2, … by score, ties by record ID (ruling 4).
func TestMeaningRankingIsFull(t *testing.T) {
	w := newGateWorld()
	for i := range 120 {
		w.add(fmt.Sprintf("r%03d", i), 0.2+float64(i%60)*0.005, "private")
	}
	rank := w.ranking()
	if len(rank.ranked) != 120 {
		t.Fatalf("ranked %d of 120", len(rank.ranked))
	}
	for i, c := range rank.ranked {
		if c.place != i+1 {
			t.Fatalf("place %d at index %d", c.place, i)
		}
		if i > 0 {
			p := rank.ranked[i-1]
			if p.score < c.score || p.score == c.score && p.rev.RecordID > c.rev.RecordID {
				t.Fatalf("out of order at %d", i)
			}
		}
	}
}

// Distinctive words count each significant word once (the requester's
// change 2): repeating a word doesn't make a prompt long.
func TestDistinctWords(t *testing.T) {
	repeated := strings.Repeat("tomato ", 60)
	if n := distinctWords(repeated); n != 1 {
		t.Fatalf("60 repeats counted %d", n)
	}
	var words []string
	for i := range 46 {
		words = append(words, fmt.Sprintf("word%dx", i))
	}
	if n := distinctWords(strings.Join(words, " ")); n <= meaningLongWords {
		t.Fatalf("46 distinct words counted %d", n)
	}
}

// exactRanking ranks w's scores as float64s, unrounded: the matrix's
// float32 scores can never equal a bar such as 0.36 exactly, so the bars'
// edges are tested here.
func (w *gateWorld) exactRanking() meaningRanking {
	var c []meaningCandidate
	for id, s := range w.scores {
		c = append(c, meaningCandidate{rev: w.revs[id], score: s})
	}
	return placed(c)
}

// Each bar is inclusive, to the exact value: kept at 0.36 at any place, not
// just below, and at 0.28 in place 10, not just below; added at 0.50, not
// at 0.49999; a long prompt keeps at 0.50,
// not just below (#478 rules 1–3; the reviewer's G02, G05).
func TestMeaningBarsAreInclusive(t *testing.T) {
	below := func(x float64) float64 { return math.Nextafter(x, 0) }
	for _, tc := range []struct {
		name  string
		score float64
		pick  bool
		long  bool
		want  bool
		ahead int // records ranked above it; 12 puts it out of the ten best
	}{
		{"kept at 0.36", 0.36, true, false, true, 12},
		{"dropped just below 0.36", below(0.36), true, false, false, 12},
		{"added at 0.50", 0.50, false, false, true, 12},
		{"not added just below 0.50", below(0.50), false, false, false, 12},
		{"long: kept at 0.50", 0.50, true, true, true, 12},
		{"long: dropped just below 0.50", below(0.50), true, true, false, 12},
		{"place 10: kept at 0.28", 0.28, true, false, true, 9},
		{"place 10: dropped just below 0.28", below(0.28), true, false, false, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newGateWorld()
			fillers(w, tc.ahead) // all between 0.28 and 0.50
			w.add("a", tc.score, "private")
			var picks []memory.Revision
			if tc.pick {
				picks = w.picks("a")
			}
			d := meaningDecide(picks, nil, w.exactRanking(), func(string) bool { return false }, tc.long)
			if got := slices.ContainsFunc(d.Records, func(r memory.Revision) bool { return r.RecordID == "a" }); got != tc.want {
				t.Fatalf("given %v, want %v (place %d)", got, tc.want, w.exactRanking().byRecord["a"].place)
			}
		})
	}
}

// An added older record whose newer record has no vector, waiting or
// refused, brings neither (the requester's ruling); a picked older record
// whose newer has none still brings it, as today's pairs do.
func TestAddedPairNeedsTheNewersVector(t *testing.T) {
	w := newGateWorld()
	w.add("o", 0.80, "private")
	w.add("n", math.NaN(), "private")
	w.newer["o"] = "n"
	none := func(string) bool { return false }
	if d := meaningDecide(nil, w.newerMap(), w.ranking(), none, false); len(d.Records) != 0 {
		t.Fatalf("added %q", gateRecords(d.Records))
	}
	if d := meaningDecide(w.picks("n", "o"), w.newerMap(), w.ranking(), none, false); gateRecords(d.Records) != "n o" {
		t.Fatalf("picked pair gave %q, want \"n o\"", gateRecords(d.Records))
	}
}

// Health counts refused records: two refused pieces of one record count
// once, a journal entry's piece not at all, and another signet's not here
// (the reviewer's G28).
func TestRefusedRecordsCountsRecords(t *testing.T) {
	s := &Server{}
	s.unembeddable.Store("a\x00record-1#0", parkedItem{record: "record-1"})
	s.unembeddable.Store("a\x00record-1#1", parkedItem{record: "record-1"})
	s.unembeddable.Store("a\x00record-2#0", parkedItem{record: "record-2"})
	s.unembeddable.Store("a\x00journal-1", parkedItem{})
	s.unembeddable.Store("b\x00record-3#0", parkedItem{record: "record-3"})
	if n := s.refusedRecords("a"); n != 2 {
		t.Fatalf("%d refused records, want 2", n)
	}
	if n := s.unembeddableCount(); n != 5 {
		t.Fatalf("%d refused items, want 5", n)
	}
}
