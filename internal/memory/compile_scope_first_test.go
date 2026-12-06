package memory

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// fullOrder is the records a compile shows in full, in order.
func fullOrder(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "## rec-") {
			out = append(out, strings.Fields(line)[1])
		}
	}
	return out
}

// names maps record IDs back to the fixture's names.
func (g *graphService) names(ids []string) []string {
	by := map[string]string{}
	for n, id := range g.ids {
		by[id] = n
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = by[id]
	}
	return out
}

// bm25Order is the bounty's matching records in Keyword's order.
func bm25Order(t *testing.T, g *graphService, query string, scope Scope) []string {
	t.Helper()
	var ids []string
	if _, err := readTx(g.store.db, func(q querier) (struct{}, error) {
		pieces, err := searchindex.Keyword(bg, q, query, searchindex.Filter{Classes: []string{searchindex.ClassRecord}, Scopes: []string{scopeKey(scope)}, Limit: 1000})
		seen := map[string]bool{}
		for _, p := range pieces {
			if !seen[p.OwnerID] {
				seen[p.OwnerID] = true
				ids = append(ids, p.OwnerID)
			}
		}
		return struct{}{}, err
	}); err != nil {
		t.Fatal(err)
	}
	return ids
}

// The requester's ruling (evaluation fix 2, #393): with a query and a
// scope, an in-scope hit ranked below an out-of-scope one is seeded ahead
// of it, and the out-of-scope hit still comes, after.
func TestCompileSeedsInScopeFirst(t *testing.T) {
	g := newGraph(t)
	orchard, shed := Scope{Kind: "project", ID: "orchard"}, Scope{Kind: "project", ID: "shed"}
	g.matching("inside", &orchard, "quince", 2)
	g.matching("outside", &shed, "quince", 30)
	g.matching("wide", nil, "quince", 29)
	text := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard})
	if got := g.names(fullOrder(text)); !slices.Equal(got, []string{"inside", "outside", "wide"}) {
		t.Fatalf("want inside, then outside and wide in rank order; got %v:\n%s", got, text)
	}
}

// The same in the backfill: further in-scope hits come before further
// out-of-scope ones, which still count toward the 200.
func TestCompileBackfillInScopeFirst(t *testing.T) {
	g := newGraph(t)
	orchard, shed := Scope{Kind: "project", ID: "orchard"}, Scope{Kind: "project", ID: "shed"}
	for i := range 7 {
		g.matching(fmt.Sprintf("in%d", i), &orchard, "quince", 10-i)
	}
	for i := range 3 {
		g.matching(fmt.Sprintf("out%d", i), &shed, "quince", 30-i)
	}
	text := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard})
	got := g.names(fullOrder(text))
	if len(got) != 10 || !slices.Equal(got[5:], []string{"in5", "in6", "out0", "out1", "out2"}) {
		t.Fatalf("want the in-scope backfill hits, then the out-of-scope ones; got %v:\n%s", got, text)
	}
	if !strings.Contains(text, "Further hits: 5.\n") {
		t.Fatalf("header:\n%s", text)
	}
}

// The in-scope group has its own read, so it isn't lost behind more than
// 1,000 better out-of-scope pieces; that read also finds a move-conflicted
// record naming the scope, which the index holds with no scope (#393
// evaluation fix 2, plan check L4).
func TestCompileInScopeBelowAThousandOutOfScopePieces(t *testing.T) {
	g := newGraph(t)
	_, scopes := seededSignet(t, g.Service, 1200, 0, 0, 5, func(int) int { return 1 })
	orchard := scopes[0]
	filler := strings.Repeat("unrelated words about something else entirely ", 20)
	g.written("weak", &orchard, "fact", "A weak match", "quince "+filler)
	g.written("contested", &scopes[2], "fact", "A contested weak match", "quince "+filler)
	moveConflict(t, g, "contested", orchard, scopes[3])
	var better int
	if _, err := readTx(g.store.db, func(q querier) (struct{}, error) {
		pieces, err := searchindex.Keyword(bg, q, "quince", searchindex.Filter{Classes: []string{searchindex.ClassRecord}, AllScopes: true, Limit: 100000})
		for _, p := range pieces {
			if p.OwnerID == g.ids["weak"] || p.OwnerID == g.ids["contested"] {
				break
			}
			better++
		}
		return struct{}{}, err
	}); err != nil {
		t.Fatal(err)
	}
	if better <= compileBackfillPieces {
		t.Fatalf("only %d out-of-scope pieces rank above the in-scope ones", better)
	}
	text := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard})
	got := g.names(fullOrder(text))
	if len(got) < 3 || !slices.Contains(got[:2], "weak") || !slices.Contains(got[:2], "contested") {
		t.Fatalf("want the two in-scope records first, below %d better pieces; got %v:\n%.2000s", better, got, text)
	}
}

// In scope means graph placement: moved in is in, moved out is out, and a
// move conflict naming the scope is in.
func TestCompileInScopeByPlacement(t *testing.T) {
	g := newGraph(t)
	orchard, shed := Scope{Kind: "project", ID: "orchard"}, Scope{Kind: "project", ID: "shed"}
	g.matching("plain", &orchard, "quince", 2)
	g.matching("movedin", &shed, "quince", 30)
	g.matching("movedout", &orchard, "quince", 29)
	g.matching("contested", &shed, "quince", 28)
	move := func(name string, to Scope) {
		t.Helper()
		if _, err := g.Move(MoveWrite{RecordID: g.ids[name], Scope: to, ContentHeads: []string{g.rev[name].ID}, MoveHeads: []string{}, Reason: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	move("movedin", orchard)
	move("movedout", shed)
	moveConflict(t, g, "contested", orchard, Scope{Kind: "project", ID: "barn"})
	text := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard})
	got := g.names(fullOrder(text))
	if len(got) != 4 || got[3] != "movedout" || !slices.Contains(got[:3], "movedin") || !slices.Contains(got[:3], "contested") {
		t.Fatalf("want movedin, contested and plain before movedout; got %v:\n%s", got, text)
	}
}

// No in-scope match: the out-of-scope hits come in the order a query
// alone gives, with the same header shape.
func TestCompileNoInScopeMatch(t *testing.T) {
	g := newGraph(t)
	orchard, shed := Scope{Kind: "project", ID: "orchard"}, Scope{Kind: "project", ID: "shed"}
	g.written("unrelated", &orchard, "fact", "Hedge", "Hawthorn and blackthorn.")
	for i := range 8 {
		g.matching(fmt.Sprintf("h%d", i), &shed, "quince", 30-i)
	}
	scoped := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard})
	alone := compileText(t, g.Service, CompileInput{Query: "quince"})
	got, want := fullOrder(scoped), fullOrder(alone)
	if len(got) != len(want)+1 || !slices.Equal(got[:len(want)], want) || got[len(want)] != g.ids["unrelated"] {
		t.Fatalf("want the query's order, then the bounty's record:\n%s\n---\n%s", scoped, alone)
	}
	for _, line := range []string{"Records: ", "Further hits: "} {
		if !strings.Contains(scoped, "\n"+line) {
			t.Fatalf("header lacks %q:\n%s", line, scoped)
		}
	}
}

// diagBody is synthetic text over a small vocabulary, early words common,
// so BM25 and search's keyword ranker disagree on order.
func diagBody(rng *rand.Rand, n int) string {
	words := strings.Fields("quince hedge cedar beds orchard pruning compost greenhouse irrigation seedlings trellis mulch supplier invoice budget harvest frost drainage soil lime")
	out := make([]string, n)
	for i := range out {
		out[i] = words[int(float64(len(words))*rng.Float64()*rng.Float64())]
	}
	return strings.Join(out, " ")
}

// The rerank (evaluation fix 2, #393): in a bounty whose every record
// matches, so the best 100 are the bounty, the compile's in-scope order is
// keyword-only search's on the same records, though BM25 orders them
// differently. With the rerank cut to 10, the first 10 by BM25 come in
// search's order among themselves and the rest stay in BM25 order.
func TestCompileRerankIsKeywordSearchsOrder(t *testing.T) {
	g := newGraph(t)
	orchard := Scope{Kind: "project", ID: "orchard"}
	nameBounty(t, g.Service, orchard)
	rng := rand.New(rand.NewPCG(4, 393))
	for i := range 30 {
		r, err := g.Remember(Write{Kind: []string{"fact", "decision", "procedure"}[i%3], Summary: "Note " + diagBody(rng, 4), Body: "quince " + diagBody(rng, 10+rng.IntN(40)), Basis: "observation", Reason: "test", Scope: &orchard})
		if err != nil {
			t.Fatal(err)
		}
		g.ids[fmt.Sprintf("r%d", i)] = r.RecordID
	}
	query := "quince hedge"
	search, err := g.Recall(query, &orchard, 50, 32768)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, h := range search.Current {
		want = append(want, h.RecordID)
	}
	bm := bm25Order(t, g, query, orchard)
	if len(want) != 30 || slices.Equal(want, bm) {
		t.Fatalf("the fixture needs all 30 matching and the rankers to disagree: %d, %v", len(want), slices.Equal(want, bm))
	}
	budget := 32768
	text := compileText(t, g.Service, CompileInput{Query: query, Scope: &orchard, BudgetBytes: &budget})
	if got := fullOrder(text); !slices.Equal(got, want) {
		t.Fatalf("compile order %v\nsearch order  %v", g.names(got), g.names(want))
	}

	defer func(n int) { compileRerank = n }(compileRerank)
	compileRerank = 10
	text = compileText(t, g.Service, CompileInput{Query: query, Scope: &orchard, BudgetBytes: &budget})
	got := fullOrder(text)
	top := slices.Clone(bm[:10])
	slices.SortFunc(top, func(a, b string) int {
		return slices.Index(rerankOf(t, g, query, orchard, bm[:10]), a) - slices.Index(rerankOf(t, g, query, orchard, bm[:10]), b)
	})
	if !slices.Equal(got[10:], bm[10:]) || !slices.Equal(got[:10], top) {
		t.Fatalf("rerank of 10:\ngot  %v\nwant %v then %v", g.names(got), g.names(top), g.names(bm[10:]))
	}
	if slices.Equal(got[:10], bm[:10]) {
		t.Fatalf("the first 10 should be reordered")
	}
}

// rerankOf is keyword-only search's order on just these records: a
// signet holding only them, searched in the bounty.
func rerankOf(t *testing.T, g *graphService, query string, scope Scope, ids []string) []string {
	t.Helper()
	heads := map[string][]Revision{}
	records, states, err := g.store.graph()
	if err != nil {
		t.Fatal(err)
	}
	all := RecallableHeads(records, states, time.Now())
	for _, id := range ids {
		heads[id] = all[id]
	}
	p := g.store.recallHeads(Query{Text: query, Scope: scope, ExactScope: true, Limit: len(ids)}, Packet{}, heads, states)
	var out []string
	for _, r := range p.Current {
		out = append(out, r.RecordID)
	}
	return out
}

// Packing keeps its first-misfit rule across the rerank's boundary: when
// the first record after the reranked ones doesn't fit in full, every
// record after it is a summary, a smaller one that would fit included.
func TestCompileFirstMisfitAcrossTheRerank(t *testing.T) {
	g := newGraph(t)
	orchard := Scope{Kind: "project", ID: "orchard"}
	for i := range 3 {
		g.matching(fmt.Sprintf("top%d", i), &orchard, "quince", 30-i)
	}
	g.written("long", &orchard, "fact", "A long match", strings.Repeat("quince ", 40)+strings.Repeat("filler words ", 120))
	g.written("short", &orchard, "fact", "A short match", "quince filler filler filler filler filler filler filler")
	defer func(n int) { compileRerank = n }(compileRerank)
	compileRerank = 3
	budget := 32768
	wide := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard, BudgetBytes: &budget})
	order := g.names(fullOrder(wide))
	if len(order) != 5 || order[3] != "long" || order[4] != "short" {
		t.Fatalf("the fixture needs long, then short, after the reranked three: %v", order)
	}
	// A budget the first three fill, with room for short but not long.
	blocks := strings.Split(wide, "\n## ")
	longBlock, shortBlock := len(blocks[4])+4, len(blocks[5])+4
	if shortBlock >= longBlock {
		t.Fatalf("short block %d, long block %d", shortBlock, longBlock)
	}
	// The smallest budget with the three in full, then room for short's
	// block and both summary lines, which is less than long's block.
	three := 0
	for b := 2048; b <= 32768 && three == 0; b += 16 {
		if len(fullOrder(compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard, BudgetBytes: &b}))) >= 3 {
			three = b
		}
	}
	budget = three + shortBlock + 400
	if shortBlock+400 >= longBlock {
		t.Fatalf("short block %d plus room, long block %d", shortBlock, longBlock)
	}
	text := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard, BudgetBytes: &budget})
	if got := g.names(fullOrder(text)); len(got) != 3 || !strings.Contains(text, "\n- "+g.ids["long"]+" ·") || !strings.Contains(text, "\n- "+g.ids["short"]+" ·") {
		t.Fatalf("at %d bytes: want three in full, then long and short as summaries; full %v:\n%s", budget, got, text)
	}
}

// Plan check L3 (#393 evaluation fix 2): a content- or move-conflicted
// record among the reranked records follows the keyword ranker's matches,
// as search lists it among conflicts rather than matches; beyond the
// rerank, a conflicted record keeps its BM25 place.
func TestCompileRerankPutsConflictsAfterMatches(t *testing.T) {
	g := newGraph(t)
	orchard, shed := Scope{Kind: "project", ID: "orchard"}, Scope{Kind: "project", ID: "shed"}
	g.matching("forked", &orchard, "quince", 30)
	fork(t, g.Service, g.rev["forked"], "Quince one way")
	fork(t, g.Service, g.rev["forked"], "Quince the other way")
	g.matching("contested", &shed, "quince", 29)
	moveConflict(t, g, "contested", orchard, Scope{Kind: "project", ID: "barn"})
	for i := range 4 {
		g.matching(fmt.Sprintf("m%d", i), &orchard, "quince", 10-i)
	}
	text := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard})
	got := g.names(fullOrder(text))
	if len(got) != 6 || !slices.Equal(got[:4], []string{"m0", "m1", "m2", "m3"}) || !slices.Contains(got[4:], "forked") || !slices.Contains(got[4:], "contested") {
		t.Fatalf("want the four matches, then the two conflicts; full %v:\n%s", got, text)
	}

	// With the rerank cut to 3, the conflicts rank above it by BM25 and
	// are reranked; with it cut to 0, nothing is, and they lead.
	defer func(n int) { compileRerank = n }(compileRerank)
	compileRerank = 0
	text = compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard})
	if f, c, m := at(text, g.ids["forked"]), at(text, g.ids["contested"]), at(text, g.ids["m0"]); f < 0 || c < 0 || f > m || c > m {
		t.Fatalf("without a rerank the conflicts keep their BM25 places, first:\n%s", text)
	}
}

// Ties: two records with the same text tie in Keyword's order and break by
// item ID; reranked, they break by revision ID, as search breaks them.
func TestCompileInScopeTies(t *testing.T) {
	g := newGraph(t)
	orchard := Scope{Kind: "project", ID: "orchard"}
	for _, n := range []string{"a", "b", "c"} {
		g.written(n, &orchard, "fact", "Quince twin", "quince quince filler filler")
	}
	byRevision := []string{"a", "b", "c"}
	slices.SortFunc(byRevision, func(x, y string) int { return strings.Compare(g.rev[x].ID, g.rev[y].ID) })
	byRecord := []string{"a", "b", "c"}
	slices.SortFunc(byRecord, func(x, y string) int { return strings.Compare(g.ids[x], g.ids[y]) })
	text := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard})
	if got := g.names(fullOrder(text)); !slices.Equal(got, byRevision) {
		t.Fatalf("reranked ties: got %v, want %v", got, byRevision)
	}
	defer func(n int) { compileRerank = n }(compileRerank)
	compileRerank = 0
	text = compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard})
	if got := g.names(fullOrder(text)); !slices.Equal(got, byRecord) {
		t.Fatalf("Keyword's ties: got %v, want %v", got, byRecord)
	}
}

// The backfill's cap counts hits across both groups: in-scope further hits
// first, then out-of-scope ones, until the cap.
func TestCompileBackfillCapAcrossGroups(t *testing.T) {
	g := newGraph(t)
	orchard, shed := Scope{Kind: "project", ID: "orchard"}, Scope{Kind: "project", ID: "shed"}
	for i := range 7 {
		g.matching(fmt.Sprintf("in%d", i), &orchard, "quince", 10-i)
	}
	for i := range 4 {
		g.matching(fmt.Sprintf("out%d", i), &shed, "quince", 30-i)
	}
	defer func(n int) { compileBackfill = n }(compileBackfill)
	compileBackfill = 3
	text := compileText(t, g.Service, CompileInput{Query: "quince", Scope: &orchard})
	got := g.names(fullOrder(text))
	if len(got) != 8 || !slices.Equal(got[5:], []string{"in5", "in6", "out0"}) || !strings.Contains(text, "Further hits: 3.\n") {
		t.Fatalf("want in5, in6, out0 as the three further hits; got %v:\n%s", got, text)
	}
}
