package memory

import (
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// The word-form code before #476, kept to show the faster code answers
// exactly as it did.

func oldInflected(base, word string) bool {
	if len(base) < 4 {
		return false
	}
	for _, r := range base + word {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	for _, suffix := range []string{"s", "es", "ed", "ing"} {
		if word == base+suffix {
			return true
		}
	}
	return strings.HasSuffix(base, "e") && (word == base+"d" || word == strings.TrimSuffix(base, "e")+"ing")
}

func oldWeight(ix termIndex, t string) int {
	w := 4 * (ix.tokens[t] + ix.identifiers[t])
	for word, weight := range ix.tokens {
		if word != t && (oldInflected(t, word) || oldInflected(word, t)) {
			w += weight
		}
	}
	return w
}

func oldOverlap(a, b map[string]bool) float64 {
	content := func(m map[string]bool) []string {
		out := []string{}
		for t := range m {
			if !functionWords[t] {
				out = append(out, t)
			}
		}
		return out
	}
	as, bs := content(a), content(b)
	shared := 0
	for _, x := range as {
		for _, y := range bs {
			if x == y || oldInflected(x, y) || oldInflected(y, x) {
				shared++
				break
			}
		}
	}
	union := len(as) + len(bs) - shared
	if union == 0 {
		return 0
	}
	return float64(shared) / float64(union)
}

// strs lists every string of up to n symbols drawn from alphabet.
func strs(alphabet []string, n int) []string {
	out, layer := []string{""}, []string{""}
	for range n {
		var next []string
		for _, w := range layer {
			for _, a := range alphabet {
				next = append(next, w+a)
			}
		}
		out, layer = append(out, next...), next
	}
	return out
}

// checkForms compares, for every base over bases, the new inflected with
// the old on every nearby word: each word that keeps all but at most the
// base's last three bytes and adds up to n symbols from tail. inflected
// relates a word only to words within that distance, so with n of 3 the
// nearby words that either old call accepts with the base, other than the
// base, are all its inflections, and inflections(base) must list exactly
// those, once each. With a smaller n it must list at least those, and
// nothing the old calls refuse.
func checkForms(t *testing.T, bases, tail []string, n int) {
	t.Helper()
	tails := strs(tail, n)
	for _, base := range bases {
		want := map[string]bool{}
		for k := max(0, len(base)-3); k <= len(base); k++ {
			for _, z := range tails {
				w := base[:k] + z
				for _, pair := range [][2]string{{base, w}, {w, base}} {
					if got, was := inflected(pair[0], pair[1]), oldInflected(pair[0], pair[1]); got != was {
						t.Fatalf("inflected(%q, %q) = %v, was %v", pair[0], pair[1], got, was)
					}
				}
				if w != base && (oldInflected(base, w) || oldInflected(w, base)) {
					want[w] = true
				}
			}
		}
		forms := inflections(base)
		got := map[string]bool{}
		for _, f := range forms {
			if got[f] {
				t.Fatalf("inflections(%q) = %q lists %q twice", base, forms, f)
			}
			got[f] = true
		}
		for f := range got {
			if f == base || !oldInflected(base, f) && !oldInflected(f, base) {
				t.Fatalf("inflections(%q) = %q holds %q, which inflected refuses", base, forms, f)
			}
		}
		for w := range want {
			if !got[w] {
				t.Fatalf("inflections(%q) = %q lacks %q", base, forms, w)
			}
		}
		if n >= 3 && !maps.Equal(got, want) {
			t.Fatalf("inflections(%q) = %q, want %v", base, forms, slices.Sorted(maps.Keys(want)))
		}
	}
}

// formWords are random words built to collide under the inflection
// fallback, for the reference comparisons of weight and overlap.
func formWords(r *rand.Rand, n int) []string {
	stems := []string{"test", "cache", "make", "bake", "rest", "use", "fix", "seed", "sing", "singe", "ring", "bus", "press", "ending", "need", "even", "will", "other", "them", "Test", "caché", "te-st", "v1.2", "deploy", "index", "the", "and"}
	suffixes := []string{"", "", "s", "es", "ed", "ing", "d", "e"}
	out := make([]string, n)
	for i := range out {
		s := stems[r.IntN(len(stems))]
		if r.IntN(4) == 0 {
			s = strings.TrimSuffix(s, "e")
		}
		out[i] = s + suffixes[r.IntN(len(suffixes))]
	}
	return out
}

// Every base of up to five letters from the suffixes' letters, against
// every word that keeps all but its last three letters and adds up to three
// of them (#476 plan review M1).
func TestInflectionsExhaustively(t *testing.T) {
	if raceEnabled {
		t.Skip("tens of millions of pairs; bin/ci's plain step runs it")
	}
	letters := strings.Split("aedsing", "")
	checkForms(t, strs(letters, 5), letters, 3)
	// Another letter, and non-letters, which stop every match on either
	// side: a non-ASCII letter, a digit and the punctuation terms keep.
	mixed := append(slices.Clone(letters), "x", "é", "1", ".", "-", "_")
	checkForms(t, strs(mixed, 4), mixed, 2)
}

func TestInflectedCases(t *testing.T) {
	for _, c := range []struct {
		base, word string
		want       bool
	}{
		{"use", "uses", false},     // a base under four letters
		{"base", "bases", true},    // four letters is enough
		{"base", "based", true},    // e + d
		{"bas", "based", false},    // bas + ed, but bas is too short
		{"make", "making", true},   // e -> ing
		{"test", "testing", true},  // + ing
		{"test", "tests", true},    // + s
		{"press", "presses", true}, // + es
		{"cache", "cached", true},  // e + d
		{"cache", "caches", true},  // + s
		{"test", "test", false},    // a word isn't its own inflection
		{"Test", "Tests", false},   // capitals
		{"café", "cafés", false},   // non-ASCII
		{"v1.2", "v1.2s", false},   // digits and dots
	} {
		if got := inflected(c.base, c.word); got != c.want {
			t.Errorf("inflected(%q, %q) = %v, want %v", c.base, c.word, got, c.want)
		}
	}
	if got := inflections("based"); !slices.Equal(got, []string{"baseds", "basedes", "baseded", "baseding", "base"}) {
		t.Errorf("inflections(based) = %q", got)
	}
	if got := inflections("making"); !slices.Equal(got, []string{"makings", "makinges", "makinged", "makinging", "make"}) {
		t.Errorf("inflections(making) = %q", got)
	}
}

// weight counts a term's exact hits four times, each other word that is
// one of its inflections once, never the term itself as an inflection,
// never a word twice, and never an identifier as an inflection.
func TestWeightCountsEachInflectionOnce(t *testing.T) {
	ix := indexTerms(Revision{ID: "revision-a", RecordID: "record-a", Scope: Scope{Kind: "project", ID: "caches"}, Summary: "Notes", Body: "cached cached caches cache"})
	for _, c := range []struct {
		term string
		want int
	}{
		{"cache", 4 + 2 + 1}, // one exact hit, cached twice, caches once
		{"cached", 4*2 + 1},  // two exact hits, and cache
		{"caching", 1},       // cache, not cached or caches
		{"caches", 4 + 32 + 1},
	} {
		if got := ix.weight(c.term, inflections(c.term)); got != c.want {
			t.Errorf("weight(%q) = %d, want %d", c.term, got, c.want)
		}
	}
	// The identifier "caches" adds nothing to "cache" as an inflection.
	id := indexTerms(Revision{ID: "revision-b", RecordID: "record-b", Scope: Scope{Kind: "project", ID: "caches"}, Summary: "Notes", Body: "nothing here"})
	if got := id.weight("cache", inflections("cache")); got != 0 {
		t.Errorf("an identifier counted as an inflection: weight %d", got)
	}
}

// overlap drops function words before matching, so "evening" doesn't
// match the function word "even" there, though ranking counts it; and a
// term counts once however many of the other side's words match it.
func TestOverlapRules(t *testing.T) {
	set := func(w ...string) map[string]bool {
		m := map[string]bool{}
		for _, x := range w {
			m[x] = true
		}
		return m
	}
	for _, c := range []struct {
		a, b []string
		want float64
	}{
		{[]string{"evening"}, []string{"even"}, 0},
		{[]string{"evening", "garden"}, []string{"even", "garden"}, 0.5},
		{[]string{"cache"}, []string{"caches", "cached"}, 1.0 / 2},
		// Both of a's terms match b's one: 2 shared of a union of 1, as before.
		{[]string{"caches", "cached"}, []string{"cache"}, 2},
		{[]string{"the", "and"}, []string{"the"}, 0},
	} {
		a, b := set(c.a...), set(c.b...)
		if got := overlap(a, b, inflections); got != c.want || got != oldOverlap(a, b) {
			t.Errorf("overlap(%v, %v) = %v, want %v (old %v)", c.a, c.b, got, c.want, oldOverlap(a, b))
		}
	}
	// Ranking still counts the function word "even" for "evening".
	ix := indexTerms(Revision{ID: "revision-a", RecordID: "record-a", Summary: "Notes", Body: "even"})
	if got := ix.weight("evening", inflections("evening")); got != 1 {
		t.Errorf("weight(evening) on \"even\" = %d, want 1", got)
	}
}

func TestWeightAndOverlapAnswerAsBefore(t *testing.T) {
	r := rand.New(rand.NewPCG(476, 3))
	text := func(n int) string { return strings.Join(formWords(r, n), " ") }
	for i := range 300 {
		a := Revision{ID: "revision-a", RecordID: "record-a", Summary: text(1 + r.IntN(8)), Body: text(r.IntN(120))}
		b := Revision{ID: "revision-b", RecordID: "record-b", Summary: text(1 + r.IntN(8)), Body: text(r.IntN(120))}
		ia, ib := indexTerms(a), indexTerms(b)
		for _, q := range terms(text(1 + r.IntN(30))) {
			if got, want := ia.weight(q, inflections(q)), oldWeight(ia, q); got != want {
				t.Fatalf("case %d: weight(%q) = %d, was %d", i, q, got, want)
			}
		}
		for _, pair := range [][2]map[string]bool{{ia.summary, ib.summary}, {ia.body, ib.body}, {ia.summary, ib.body}} {
			if got, want := overlap(pair[0], pair[1], inflections), oldOverlap(pair[0], pair[1]); got != want {
				t.Fatalf("case %d: overlap %v, was %v", i, got, want)
			}
		}
	}
}
