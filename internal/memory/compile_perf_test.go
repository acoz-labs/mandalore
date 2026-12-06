package memory

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// compileWords are the synthetic signet's vocabulary: queries draw from
// it, so they match many records.
var compileWords = strings.Fields("quince hedge cedar beds orchard pruning compost greenhouse irrigation seedlings trellis mulch " +
	"supplier invoice budget deadline harvest frost drainage soil lime nitrogen ladder shed fence gate pond " +
	"decision because depends refines contradicts plan review release migration backup schema index")

// linkedSignet seeds s with n records across 20 bounties and the
// signet-wide scope, and links random record pairs until it holds links
// links in all, hub's backlinks included: hub (record 0) is the target
// of hubBacklinks of them. Rows go in directly, in one write, as
// seedRecords writes them. It returns the record IDs and the bounties.
func linkedSignet(t testing.TB, s *Service, n, links, hubBacklinks int, seed uint64) ([]string, []Scope) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 393))
	var scopes []Scope
	for i := range 20 {
		scopes = append(scopes, Scope{Kind: "project", ID: fmt.Sprintf("garden-%02d", i)})
		nameBounty(t, s, scopes[i])
	}
	words := func(k int) string {
		out := make([]string, k)
		for i := range out {
			out[i] = compileWords[rng.IntN(len(compileWords))]
		}
		return strings.Join(out, " ")
	}
	c := *s.Typed()
	c.at = time.Now().UTC().Format(time.RFC3339Nano)
	ids := make([]string, n)
	types := []string{"because", "depends-on", "refines", "contradicts", "see-also"}
	err := s.store.withLock(func() error {
		refs := []string{}
		for i := range n {
			w := Write{Kind: []string{"fact", "decision", "procedure"}[i%3], Summary: fmt.Sprintf("Synthetic %d: %s", i, words(6)), Body: words(40 + rng.IntN(80)),
				Basis: "observation", Reason: "Synthetic compile probe"}
			if i%10 == 0 {
				w.Kind = "project-state"
			}
			if k := i % 21; k < 20 {
				w.Scope = &scopes[k]
			}
			r, src, err := c.prepareRemember(w)
			if err != nil {
				return err
			}
			r.Version, r.VisibilityRefs = 2, &refs
			if err := s.store.db.putSourced(r, src); err != nil {
				return err
			}
			ids[i] = r.RecordID
		}
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		seen := map[[3]string]bool{}
		byFrom := map[string][]LinkWrite{}
		add := func(from, to, typ string) {
			k := [3]string{from, to, typ}
			if from == to || seen[k] {
				return
			}
			seen[k] = true
			byFrom[from] = append(byFrom[from], LinkWrite{To: to, Type: typ})
		}
		for len(seen) < hubBacklinks {
			add(ids[1+rng.IntN(n-1)], ids[0], types[rng.IntN(len(types))])
		}
		for len(seen) < links {
			add(ids[rng.IntN(n)], ids[rng.IntN(n)], types[rng.IntN(len(types))])
		}
		froms := make([]string, 0, len(byFrom))
		for from := range byFrom {
			froms = append(froms, from)
		}
		slices.Sort(froms)
		for _, from := range froms {
			if _, err := putLinks(tx, from, byFrom[from]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return ids, scopes
}

// Performance (#393, F): a 16 KiB compile's p95 stays under 200 ms on a
// synthetic signet of 5,000 records and 15,000 links, one record the
// target of 2,000. Each compile is timed whole: the graph check, the
// traversal and the rendering, measured as the tools measure it (the
// envelope's JSON). Mixed seeds, queries and bounties, 200 compiles after
// a warm-up, on the server's cached graph. bounty_prime and search's
// all_scopes keyword half are timed on the same signet and logged.
// Wall-clock, so a plain build only (bin/ci's write-scaling step).
func TestCompileLatencyOnLargeSignet(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	s := scalingService(t).Typed()
	start := time.Now()
	ids, scopes := linkedSignet(t, s, 5000, 15000, 2000, 1)
	t.Logf("seeded 5,000 records and 15,000 links in %v", time.Since(start).Round(time.Millisecond))
	rng := rand.New(rand.NewPCG(2, 393))
	budget, hops := 16384, 2
	input := func(i int) CompileInput {
		in := CompileInput{BudgetBytes: &budget, Hops: &hops}
		switch i % 3 {
		case 0:
			in.Seeds = []string{ids[rng.IntN(len(ids))]}
			if i%6 == 0 {
				// The hub among the seeds: its 2,000 backlinks are read.
				in.Seeds = append(in.Seeds, ids[0])
			}
		case 1:
			in.Query = compileWords[rng.IntN(len(compileWords))] + " " + compileWords[rng.IntN(len(compileWords))]
		case 2:
			sc := scopes[rng.IntN(len(scopes))]
			in.Scope = &sc
		}
		return in
	}
	for i := range 5 {
		if _, err := s.Compile(input(i), envelopeSize); err != nil {
			t.Fatal(err)
		}
	}
	var times []time.Duration
	full, sizes := 0, 0
	for i := range 200 {
		in := input(i)
		began := time.Now()
		r, err := s.Compile(in, envelopeSize)
		times = append(times, time.Since(began))
		if err != nil {
			t.Fatal(err)
		}
		if n := envelopeSize(r); n > budget {
			t.Fatalf("%d bytes for budget %d", n, budget)
		}
		sizes += envelopeSize(r)
		if strings.Contains(r.Text, " omitted.") && !strings.Contains(r.Text, " 0 omitted.") {
			full++
		}
	}
	slices.Sort(times)
	t.Logf("memory_compile at 16 KiB, hops 2: p50 %v, p95 %v, max %v; mean answer %d bytes; %d of 200 filled their budget",
		times[len(times)/2].Round(time.Microsecond), p95(times).Round(time.Microsecond), times[len(times)-1].Round(time.Microsecond), sizes/200, full)
	if got := p95(times); got >= 200*time.Millisecond {
		t.Errorf("memory_compile p95 %v, want under 200 ms", got)
	}

	// Search's all_scopes keyword half ranks every record that matches,
	// as memory_context's own call does on every prompt; the synthetic
	// vocabulary makes nearly every record match. Logged beside a
	// one-bounty search and memory_context's call, not asserted.
	var primes, searches, scoped, context []time.Duration
	for i := range 10 {
		q := compileWords[i%len(compileWords)] + " " + compileWords[(i*7)%len(compileWords)]
		began := time.Now()
		if _, err := s.RecallEvery(q, 10, 8192); err != nil {
			t.Fatal(err)
		}
		searches = append(searches, time.Since(began))
		began = time.Now()
		if _, err := s.Recall(q, &scopes[i%len(scopes)], 10, 8192); err != nil {
			t.Fatal(err)
		}
		scoped = append(scoped, time.Since(began))
		began = time.Now()
		if _, err := s.RecallAllNamed(q, nil, nil, 10); err != nil {
			t.Fatal(err)
		}
		context = append(context, time.Since(began))
	}
	for i := range 100 {
		sc := scopes[i%len(scopes)]
		began := time.Now()
		if _, _, err := s.PrimeSized(sc, 16384, PrimeExtras{}, func(p PrimePacket, _ PrimeExtras) int { b, _ := json.Marshal(p); return len(b) }); err != nil {
			t.Fatal(err)
		}
		primes = append(primes, time.Since(began))
	}
	t.Logf("bounty_prime at 16 KiB: p95 %v", p95(primes).Round(time.Microsecond))
	t.Logf("two common words: search all_scopes keyword half p95 %v; one bounty's search p95 %v; memory_context's recall p95 %v",
		p95(searches).Round(time.Millisecond), p95(scoped).Round(time.Millisecond), p95(context).Round(time.Millisecond))
}

// A compile's traversal reads the links of the records it reaches, not
// the signet's: the same local graph reads the same link rows beside
// 1,000 and 5,000 other linked records (#393 plan, Proof 6).
func TestCompileWorkDoesNotGrowWithSignet(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	rows := func(n int) int64 {
		s := scalingService(t).Typed()
		linkedSignet(t, s, n, 3*n, 0, uint64(n))
		g := &graphService{Service: s, t: t, ids: map[string]string{}, rev: map[string]Revision{}}
		local := Scope{Kind: "project", ID: "local"}
		for i := range 12 {
			g.add(fmt.Sprint(i), &local, "")
		}
		for i := range 12 {
			g.link(fmt.Sprint(i), "because", fmt.Sprint((i+1)%12))
			g.link(fmt.Sprint(i), "see-also", fmt.Sprint((i+5)%12))
		}
		before := work.compileLinkRows.Load()
		hops := 3
		if _, err := s.Compile(CompileInput{Seeds: []string{g.ids["0"]}, Hops: &hops}, envelopeSize); err != nil {
			t.Fatal(err)
		}
		return work.compileLinkRows.Load() - before
	}
	small, large := rows(1000), rows(5000)
	if small == 0 || small != large {
		t.Fatalf("link rows read: %d beside 1,000 records, %d beside 5,000", small, large)
	}
}
