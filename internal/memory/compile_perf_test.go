package memory

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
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
	return seededSignet(t, s, n, links, hubBacklinks, seed, func(i int) int { return i % 21 })
}

// seededSignet is linkedSignet with record i placed in bounty bounty(i)
// (0–19), or signet-wide for any other value.
func seededSignet(t testing.TB, s *Service, n, links, hubBacklinks int, seed uint64, bounty func(int) int) ([]string, []Scope) {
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
			if k := bounty(i); k >= 0 && k < 20 {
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

// Performance (#393, F): the spec bounds a 16 KiB compile's p95 at 200 ms on
// a synthetic signet of 5,000 records and 15,000 links, one record the
// target of 2,000. The times are logged beside that bound and never fail
// the test, since load alone takes them past it; what fails it is a compile
// doing clearly more work (compileWatch.check, #495). Each compile is timed whole:
// the graph check, the traversal and the rendering, measured as the tools
// measure it (the envelope's JSON). Mixed seeds, queries and bounties, 200
// compiles after a warm-up, on the server's cached graph but with no
// record's terms cached (compileWatch.compile), so a query and scope compile
// takes longer here than on a warm server. bounty_prime and search's
// all_scopes keyword half are timed on the same signet and logged.
// Wall-clock, so a plain build only (bin/ci's compile latency step, which
// prints the log).
func TestCompileLatencyOnLargeSignet(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's compile latency step")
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
	w := watchCompiles(t, s)
	w.expect("mixed compiles", compileWork{statements: 19, rows: 8704, pages: 49159, allocs: 146185})
	var times []time.Duration
	full, sizes := 0, 0
	for i := range 200 {
		r, took := w.compile(input(i))
		times = append(times, took)
		if n := envelopeSize(r); n > budget {
			t.Fatalf("%d bytes for budget %d", n, budget)
		}
		sizes += envelopeSize(r)
		if strings.Contains(r.Text, " omitted.") && !strings.Contains(r.Text, " 0 omitted.") {
			full++
		}
	}
	slices.Sort(times)
	t.Logf("load average before the timed compiles: %s", loadAverage())
	t.Logf("memory_compile at 16 KiB, hops 2: p50 %v, p95 %v (term cache cold; bound 200 ms, not asserted), max %v; mean answer %d bytes; %d of 200 filled their budget",
		times[len(times)/2].Round(time.Microsecond), p95(times).Round(time.Microsecond), times[len(times)-1].Round(time.Microsecond), sizes/200, full)
	w.report()

	// The worst case for the evaluation fix's backfill (#393 plan check
	// M2): one common word, which matches most of the 5,000 records, so
	// the 1,000-piece read and the 200-hit cap both bind. Half with a
	// bounty, half signet-wide.
	w.expect("worst case", compileWork{statements: 18, rows: 8910, pages: 40468, allocs: 183471, lookups: 700})
	var worst []time.Duration
	matched := 0
	for i := range 60 {
		word := compileWords[i%len(compileWords)]
		var pieces []searchindex.Hit
		if _, err := readTx(s.store.db, func(q querier) (struct{}, error) {
			var err error
			pieces, err = searchindex.Keyword(bg, q, word, searchindex.Filter{Classes: []string{searchindex.ClassRecord}, AllScopes: true, Limit: 100000})
			return struct{}{}, err
		}); err != nil {
			t.Fatal(err)
		}
		records := map[string]bool{}
		for _, p := range pieces {
			records[p.OwnerID] = true
		}
		// Both caps bind: the 1,000-piece read and the 200-hit backfill.
		if len(pieces) < compileBackfillPieces || len(records) < compileQuerySeeds+compileBackfill {
			t.Fatalf("%q matches %d pieces of %d records; the worst case needs at least %d pieces and %d records", word, len(pieces), len(records), compileBackfillPieces, compileQuerySeeds+compileBackfill)
		}
		matched += len(pieces)
		in := CompileInput{Query: word, BudgetBytes: &budget, Hops: &hops}
		if i%2 == 1 {
			in.Scope = &scopes[i%len(scopes)]
		}
		r, took := w.compile(in)
		worst = append(worst, took)
		if !strings.Contains(r.Text, "Further hits: ") || envelopeSize(r) > budget {
			t.Fatalf("%q: no backfill, or over budget:\n%.400s", word, r.Text)
		}
	}
	t.Logf("worst case, one common word (mean %d matching pieces of 5,000 records): p95 %v (term cache cold; bound 200 ms, not asserted), max %v; load average %s",
		matched/60, p95(worst).Round(time.Microsecond), slices.Max(worst).Round(time.Microsecond), loadAverage())
	w.report()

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

// loadAverage is the machine's load average, for the log beside a timing.
func loadAverage() string {
	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		return strings.Join(strings.Fields(string(data))[:3], " ")
	}
	if out, err := exec.Command("sysctl", "-n", "vm.loadavg").Output(); err == nil {
		return strings.Trim(strings.TrimSpace(string(out)), "{ }")
	}
	return "unknown"
}

// Performance, evaluation fix 2 (#393): the worst case of a compile with
// a query and a scope is a big bounty where one common word matches
// thousands of in-scope records, so both full-text reads fill their
// 1,000-piece limits, the rerank takes its 100 records and the backfill
// its 200 hits. 4,000 of the 5,000 records are in one bounty, the rest
// signet-wide or in another; 15,000 links. As above, the p95 is logged
// beside the 200 ms bound and the compile's work is what's asserted (#495).
// Plain build only (bin/ci's compile latency step).
func TestCompileLatencyOnABigBounty(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's compile latency step")
	}
	s := scalingService(t).Typed()
	_, scopes := seededSignet(t, s, 5000, 15000, 0, 3, func(i int) int {
		switch {
		case i%5 != 4:
			return 0
		case i%10 == 4:
			return 1
		}
		return -1
	})
	big := scopes[0]
	budget, hops := 16384, 2
	// The first compile loads the graph; the server keeps it afterwards.
	if _, err := s.Compile(CompileInput{Scope: &big}, envelopeSize); err != nil {
		t.Fatal(err)
	}
	w := watchCompiles(t, s)
	w.expect("big bounty", compileWork{statements: 15, rows: 18572, pages: 87459, allocs: 336471, lookups: 700})
	t.Logf("load average before the timed compiles: %s", loadAverage())
	var times []time.Duration
	inScope, pieces := 0, 0
	for i := range 60 {
		word := compileWords[i%len(compileWords)]
		var all []searchindex.Hit
		if _, err := readTx(s.store.db, func(q querier) (struct{}, error) {
			var err error
			all, err = searchindex.Keyword(bg, q, word, searchindex.Filter{Classes: []string{searchindex.ClassRecord}, AllScopes: true, Limit: 100000})
			return struct{}{}, err
		}); err != nil {
			t.Fatal(err)
		}
		mine := map[string]bool{}
		for _, p := range all {
			if p.Scope == scopeKey(big) {
				mine[p.OwnerID] = true
			}
		}
		// Every limit binds: both reads' 1,000 pieces, the rerank's 100
		// in-scope records and the backfill's 200 hits.
		if len(all) < 2*compileBackfillPieces || len(mine) < compileBackfillPieces {
			t.Fatalf("%q matches %d pieces, %d in-scope records; the worst case needs %d and %d", word, len(all), len(mine), 2*compileBackfillPieces, compileBackfillPieces)
		}
		pieces += len(all)
		inScope += len(mine)
		r, took := w.compile(CompileInput{Query: word, Scope: &big, BudgetBytes: &budget, Hops: &hops})
		times = append(times, took)
		if !strings.Contains(r.Text, "Further hits: ") || envelopeSize(r) > budget {
			t.Fatalf("%q: no backfill, or over budget:\n%.400s", word, r.Text)
		}
	}
	t.Logf("query and scope, one common word in a 4,000-record bounty (mean %d matching pieces, %d matching in-scope records): p95 %v (term cache cold; bound 200 ms, not asserted), max %v; load average %s",
		pieces/60, inScope/60, p95(times).Round(time.Microsecond), slices.Max(times).Round(time.Microsecond), loadAverage())
	w.report()
}
