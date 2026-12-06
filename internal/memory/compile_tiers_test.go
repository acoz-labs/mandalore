package memory

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// at is the position of a record's heading or summary line in a compile's
// text, or -1.
func at(text, id string) int {
	if i := strings.Index(text, "\n## "+id+" ·"); i >= 0 {
		return i
	}
	return strings.Index(text, "\n- "+id+" ·")
}

// placings counts a record's headings and summary lines: once, if placed.
func placings(text, id string) int {
	return strings.Count(text, "\n## "+id+" ·") + strings.Count(text, "\n- "+id+" ·")
}

// matching saves a record whose body holds term n times in a body of fixed
// length, so full-text rank follows n.
func (g *graphService) matching(name string, scope *Scope, term string, n int) {
	g.t.Helper()
	body := strings.Repeat(term+" ", n) + strings.Repeat("filler ", 40-n)
	g.written(name, scope, "fact", fmt.Sprintf("Record %s", name), body)
}

// heavyBounty is a bounty whose state record (about 6 KiB) was written
// first, so on main it packed ahead of everything at score 1.0.
func heavyBounty(g *graphService) Scope {
	orchard := Scope{Kind: "project", ID: "orchard"}
	g.written("state", &orchard, "project-state", "Where the orchard stands", strings.Repeat("The beds are built and mulched; the hedge waits for March. ", 100))
	return orchard
}

// The evaluation fix (#393): with query and scope, the query tier (its
// hits and what links reach from them) packs ahead of the bounty's heavy
// state record, and a record both tiers reach is placed once, in the
// query tier.
func TestCompileQueryTierLeadsTheScope(t *testing.T) {
	g := newGraph(t)
	orchard := heavyBounty(g)
	g.matching("hit", &orchard, "quince", 5)
	g.written("shears", nil, "fact", "The pruning shears are sharp", "Oiled in October.")
	g.link("hit", "because", "shears")
	g.link("state", "see-also", "shears")
	budget := 8192
	text := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard, BudgetBytes: &budget})
	hit, shears, state := at(text, g.ids["hit"]), at(text, g.ids["shears"]), at(text, g.ids["state"])
	if hit < 0 || shears < 0 || state < 0 || !(hit < shears && shears < state) {
		t.Fatalf("want hit, then shears, then state; at %d, %d, %d:\n%s", hit, shears, state, text)
	}
	for _, n := range []string{"hit", "shears", "state"} {
		if c := placings(text, g.ids[n]); c != 1 {
			t.Fatalf("%s placed %d times:\n%s", n, c, text)
		}
	}
}

// Explicit seeds given with scope lead like a query.
func TestCompileSeedsLeadTheScope(t *testing.T) {
	g := newGraph(t)
	// Older than the state record, so on main the tie at 1.0 went to the
	// state record.
	g.written("x", nil, "fact", "A seed outside the bounty", "Short.")
	orchard := heavyBounty(g)
	text := compileText(t, g.Service, CompileInput{Seeds: []string{g.ids["x"]}, Scope: &orchard})
	if x, state := at(text, g.ids["x"]), at(text, g.ids["state"]); x < 0 || state < 0 || x > state {
		t.Fatalf("want the seed before the state record; at %d, %d:\n%s", x, state, text)
	}
	if strings.Contains(text, "Further hits") {
		t.Fatalf("no query, no backfill:\n%s", text)
	}
}

// Backfill: after the query tier, further hits in rank order, each
// followed at once by its one-hop links (link weight, then recency), with
// the shown hits counted in the header.
func TestCompileBackfillOrder(t *testing.T) {
	g := newGraph(t)
	for i := range 8 {
		g.matching(fmt.Sprintf("h%d", i), nil, "quince", 30-i)
	}
	g.written("weak", nil, "fact", "A see-also neighbour", "Short.")
	g.written("strong", nil, "fact", "A because neighbour", "Short.")
	g.written("other", nil, "fact", "The next hit's neighbour", "Short.")
	g.link("h5", "see-also", "weak")
	g.link("strong", "because", "h5")
	g.link("h6", "depends-on", "other")
	text := compileText(t, g.Service, CompileInput{Query: "quince"})
	order := []string{"h0", "h1", "h2", "h3", "h4", "h5", "strong", "weak", "h6", "other", "h7"}
	last := -1
	for _, n := range order {
		p := at(text, g.ids[n])
		if p <= last {
			t.Fatalf("want %v in that order; %s at %d after %d:\n%s", order, n, p, last, text)
		}
		last = p
	}
	if !strings.Contains(text, "Further hits: 3.\n") || !strings.Contains(text, " 0 omitted.\n") {
		t.Fatalf("header:\n%s", text)
	}
}

// The ruled order: backfill hits pack ahead of a scope state record.
func TestCompileBackfillLeadsTheScopeState(t *testing.T) {
	g := newGraph(t)
	orchard := heavyBounty(g)
	for i := range 7 {
		g.matching(fmt.Sprintf("h%d", i), &orchard, "quince", 30-i)
	}
	text := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard})
	state := at(text, g.ids["state"])
	for _, n := range []string{"h5", "h6"} {
		if p := at(text, g.ids[n]); p < 0 || state >= 0 && p > state {
			t.Fatalf("backfill hit %s at %d, state at %d:\n%s", n, p, state, text)
		}
	}
	if !strings.Contains(text, "Further hits: 2.\n") {
		t.Fatalf("header:\n%s", text)
	}
}

// Plan check M1 (#393): a later tier traverses through records an
// earlier tier placed. x is a backfill hit and y its neighbour, both
// placed by the backfill; the state record, a scope seed, is never a
// backfill neighbour, so it leads the scope tier, which walks state → x →
// y → z and places z after it.
func TestCompileLaterTierWalksThroughPlacedRecords(t *testing.T) {
	g := newGraph(t)
	orchard := heavyBounty(g)
	for i := range 5 {
		g.matching(fmt.Sprintf("h%d", i), &orchard, "quince", 30-i)
	}
	g.matching("x", &orchard, "quince", 1)
	g.written("y", nil, "fact", "Linked from x", "Short.")
	g.written("z", nil, "fact", "Linked from y only", "Short.")
	g.link("state", "because", "x")
	g.link("x", "because", "y")
	g.link("y", "because", "z")
	hops := 3
	text := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard, Hops: &hops})
	x, y, z, state := at(text, g.ids["x"]), at(text, g.ids["y"]), at(text, g.ids["z"]), at(text, g.ids["state"])
	if !(x >= 0 && x < y && y < state && state < z) {
		t.Fatalf("want x, y (backfill), state, z (scope tier); at %d, %d, %d, %d:\n%s", x, y, state, z, text)
	}
	for _, n := range []string{"x", "y", "z", "state"} {
		if c := placings(text, g.ids[n]); c != 1 {
			t.Fatalf("%s placed %d times:\n%s", n, c, text)
		}
	}
}

// Backfill stops after compileBackfill further hits, and when the budget
// is full; records it couldn't fit aren't counted as omitted.
func TestCompileBackfillStops(t *testing.T) {
	g := newGraph(t)
	for i := range 12 {
		g.matching(fmt.Sprintf("h%d", i), nil, "quince", 30-i)
	}
	defer func(n int) { compileBackfill = n }(compileBackfill)
	compileBackfill = 3
	text := compileText(t, g.Service, CompileInput{Query: "quince"})
	if !strings.Contains(text, "Further hits: 3.\n") || at(text, g.ids["h7"]) < 0 || at(text, g.ids["h8"]) >= 0 {
		t.Fatalf("cap of 3:\n%s", text)
	}
	compileBackfill = 200
	budget := 3000
	r, err := g.Compile(CompileInput{Query: "quince", BudgetBytes: &budget}, envelopeSize)
	if err != nil {
		t.Fatal(err)
	}
	if n := envelopeSize(r); n > budget {
		t.Fatalf("%d bytes for budget %d", n, budget)
	}
	further := regexp.MustCompile(`Further hits: (\d+)\.\n`).FindStringSubmatch(r.Text)
	if further == nil || further[1] == "0" || further[1] == "7" || !strings.Contains(r.Text, " 0 omitted.\n") || at(r.Text, g.ids["h11"]) >= 0 {
		t.Fatalf("a full budget stops the backfill after some hits, unfitted hits not omitted:\n%s", r.Text)
	}
}

// A backfill hit brings at most 20 one-hop neighbours, by link weight then
// recency: a hub's other links don't flood the answer.
func TestCompileBackfillNeighbourCap(t *testing.T) {
	g := newGraph(t)
	for i := range 6 {
		g.matching(fmt.Sprintf("h%d", i), nil, "quince", 30-i)
	}
	for i := range 23 {
		g.written(fmt.Sprintf("n%02d", i), nil, "fact", fmt.Sprintf("Neighbour %d", i), "Short.")
	}
	// Two because links, then see-also: the because ones come first, then
	// the newest see-also ones.
	g.link("h5", "because", "n00")
	g.link("n01", "because", "h5")
	for i := 2; i < 23; i++ {
		g.link("h5", "see-also", fmt.Sprintf("n%02d", i))
	}
	text := compileText(t, g.Service, CompileInput{Query: "quince"})
	var shown []string
	for i := range 23 {
		if at(text, g.ids[fmt.Sprintf("n%02d", i)]) >= 0 {
			shown = append(shown, fmt.Sprintf("n%02d", i))
		}
	}
	// n00, n01, then the 18 newest see-also neighbours, n05 to n22.
	if len(shown) != 20 || shown[0] != "n00" || shown[1] != "n01" || shown[2] != "n05" {
		t.Fatalf("%d neighbours shown %v:\n%s", len(shown), shown, text)
	}
}

// Scope-tier records that lose the budget to the backfill still count as
// omitted (#393 plan check); backfill records that don't fit don't.
func TestCompileScopeRecordsCutByBackfillAreOmitted(t *testing.T) {
	g := newGraph(t)
	orchard := heavyBounty(g)
	for i := range 20 {
		g.matching(fmt.Sprintf("h%d", i), &orchard, "quince", 30-i)
	}
	g.link("h7", "because", "state")
	budget := 4096
	text := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard, BudgetBytes: &budget})
	if at(text, g.ids["state"]) >= 0 || strings.Contains(text, " 0 omitted.\n") {
		t.Fatalf("the state record lost the budget and must count as omitted:\n%s", text)
	}
}

// Plan check L5 (#393): a query compile on records without links carries,
// at 16 KiB, at least the full bodies of every record keyword-only search
// shows at that budget.
func TestCompileCarriesWhatSearchShows(t *testing.T) {
	g := newGraph(t)
	for i := range 15 {
		g.written(fmt.Sprintf("r%d", i), nil, "fact", fmt.Sprintf("Quince note %d", i), strings.Repeat(fmt.Sprintf("Quince detail %d about the orchard. ", i), 15))
	}
	search, err := g.RecallEvery("quince", 50, 16384)
	if err != nil {
		t.Fatal(err)
	}
	if len(search.Current) < 10 {
		t.Fatalf("search shows %d records", len(search.Current))
	}
	text := compileText(t, g.Service, CompileInput{Query: "quince"})
	for _, h := range search.Current {
		if !strings.Contains(text, "\n## "+h.RecordID+" ·") || !strings.Contains(text, strings.TrimSpace(h.Body)) {
			t.Fatalf("search shows %s in full; the compile doesn't:\n%s", h.RecordID, text)
		}
	}
}
