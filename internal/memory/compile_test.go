package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// graphService is a SQLite service for compile tests, with helpers to
// save records by name and link them.
type graphService struct {
	*Service
	t   *testing.T
	ids map[string]string // name → record ID
	rev map[string]Revision
}

func newGraph(t *testing.T) *graphService {
	t.Helper()
	return &graphService{Service: sqliteService(t).Typed(), t: t, ids: map[string]string{}, rev: map[string]Revision{}}
}

// add saves a record named name in scope (nil: signet-wide).
func (g *graphService) add(name string, scope *Scope, kind string) string {
	g.t.Helper()
	if scope != nil {
		nameBounty(g.t, g.Service, *scope)
	}
	if kind == "" {
		kind = "fact"
	}
	r, err := g.Remember(Write{Kind: kind, Summary: "Record " + name, Body: "The body of record " + name + ".", Basis: "observation", Reason: "test", Scope: scope})
	if err != nil {
		g.t.Fatal(err)
	}
	g.ids[name], g.rev[name] = r.RecordID, r
	return r.RecordID
}

func (g *graphService) link(from, typ, to string) string {
	g.t.Helper()
	l, err := g.Link(LinkAdd{From: g.ids[from], To: g.ids[to], Type: typ})
	if err != nil {
		g.t.Fatal(err)
	}
	return l.LinkID
}

// traverse runs the compile's selection from named seeds and returns the
// scores by name, and the names in compile order.
func (g *graphService) traverse(seeds map[string]float64, hops int) (map[string]float64, []string, bool) {
	g.t.Helper()
	byID := map[string]float64{}
	for n, s := range seeds {
		byID[g.ids[n]] = s
	}
	scores := map[string]float64{}
	var order []string
	var capped bool
	err := g.store.traverse(func(compileState) (map[string]float64, error) { return byID, nil }, hops,
		func(_ querier, _ compileState, t compileTraversal) error {
			names := map[string]string{}
			for n, id := range g.ids {
				names[id] = n
			}
			for _, r := range t.records {
				scores[names[r.id]] = r.score
				order = append(order, names[r.id])
			}
			capped = t.capped
			return nil
		})
	if err != nil {
		g.t.Fatal(err)
	}
	return scores, order, capped
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func wantScores(t *testing.T, got, want map[string]float64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("reached %v, want %v", got, want)
	}
	for n, s := range want {
		if g, ok := got[n]; !ok || !near(g, s) {
			t.Fatalf("%s scored %v, want %v (all: %v)", n, got[n], s, got)
		}
	}
}

// Acceptance 4 (#393): a path scores seed × 0.5 per link × each link's
// type weight, a record keeps its best path, and hops bounds the walk.
func TestCompileScoresFollowTypesAndHops(t *testing.T) {
	g := newGraph(t)
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		g.add(n, nil, "")
	}
	g.link("a", "because", "b")
	g.link("b", "see-also", "c")
	g.link("d", "refines", "a") // a backlink of a
	g.link("c", "contradicts", "e")
	got, _, _ := g.traverse(map[string]float64{"a": 1}, 1)
	wantScores(t, got, map[string]float64{"a": 1, "b": 0.5, "d": 0.45})
	got, _, _ = g.traverse(map[string]float64{"a": 1}, 2)
	wantScores(t, got, map[string]float64{"a": 1, "b": 0.5, "d": 0.45, "c": 0.125})
	got, order, _ := g.traverse(map[string]float64{"a": 1}, 3)
	wantScores(t, got, map[string]float64{"a": 1, "b": 0.5, "d": 0.45, "c": 0.125, "e": 0.125 * 0.5 * 0.9})
	if !slices.Equal(order, []string{"a", "b", "d", "c", "e"}) {
		t.Fatalf("order %v", order)
	}
}

// A cycle never beats the path without it, and a seed reached again
// keeps its seed score; in a diamond the better branch wins.
func TestCompileCyclesAndDiamonds(t *testing.T) {
	g := newGraph(t)
	for _, n := range []string{"a", "b", "c", "d"} {
		g.add(n, nil, "")
	}
	g.link("a", "depends-on", "b")
	g.link("b", "depends-on", "c")
	g.link("c", "depends-on", "a")
	got, _, _ := g.traverse(map[string]float64{"a": 1}, 3)
	wantScores(t, got, map[string]float64{"a": 1, "b": 0.5, "c": 0.5})

	h := newGraph(t)
	for _, n := range []string{"a", "b", "c", "d"} {
		h.add(n, nil, "")
	}
	h.link("a", "see-also", "b")
	h.link("b", "because", "d")
	h.link("a", "because", "c")
	h.link("c", "refines", "d")
	got, _, _ = h.traverse(map[string]float64{"a": 1}, 2)
	wantScores(t, got, map[string]float64{"a": 1, "b": 0.25, "c": 0.5, "d": 0.5 * 0.5 * 0.9})
	// A weaker seed reaching d first, and a stronger one reaching it a
	// hop later: d keeps the better, and expands from it.
	got, _, _ = h.traverse(map[string]float64{"a": 1, "b": 0.2}, 2)
	if !near(got["d"], 0.225) {
		t.Fatalf("d %v", got["d"])
	}
}

// Records in any bounty are reachable: the compile isn't limited to a
// scope (#393, traversal).
func TestCompileCrossesBounties(t *testing.T) {
	g := newGraph(t)
	g.add("a", &Scope{Kind: "project", ID: "orchard"}, "decision")
	g.add("b", &Scope{Kind: "account", ID: "supplier"}, "fact")
	g.add("c", nil, "")
	g.link("a", "depends-on", "b")
	g.link("c", "see-also", "b")
	got, _, _ := g.traverse(map[string]float64{"a": 1}, 2)
	wantScores(t, got, map[string]float64{"a": 1, "b": 0.5, "c": 0.125})
}

// Equal scores order by recency, newest first, then record ID.
func TestCompileTiesBreakByRecencyThenID(t *testing.T) {
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339Nano, s); return v }
	rs := []*reached{
		{id: "rec-b", score: 0.5, at: at("2026-01-01T00:00:00Z")},
		{id: "rec-a", score: 0.5, at: at("2026-01-01T00:00:00Z")},
		{id: "rec-c", score: 0.5, at: at("2026-02-01T00:00:00Z")},
		{id: "rec-d", score: 0.9, at: at("2025-01-01T00:00:00Z")},
	}
	slices.SortFunc(rs, func(a, b *reached) int {
		if a.before(b) {
			return -1
		}
		return 1
	})
	var got []string
	for _, r := range rs {
		got = append(got, r.id)
	}
	if !slices.Equal(got, []string{"rec-d", "rec-c", "rec-a", "rec-b"}) {
		t.Fatal(got)
	}
}

// Acceptance 3 (#393): withdrawn records and links never appear and
// aren't walked through; restoring brings them back. A content-conflicted
// record is reached and walked through; a visibility-conflicted one isn't.
func TestCompileFollowsOnlyShownLinks(t *testing.T) {
	g := newGraph(t)
	for _, n := range []string{"a", "b", "c", "d"} {
		g.add(n, nil, "")
	}
	g.link("a", "because", "b")
	g.link("b", "because", "c")
	l := g.link("a", "because", "d")
	if _, err := g.WithdrawLink(l, "Wrong"); err != nil {
		t.Fatal(err)
	}
	got, _, _ := g.traverse(map[string]float64{"a": 1}, 2)
	wantScores(t, got, map[string]float64{"a": 1, "b": 0.5, "c": 0.25})
	b := g.rev["b"]
	w, err := g.ChangeVisibility(t.Context(), "withdraw", VisibilityWrite{RecordID: b.RecordID, ContentHeads: []string{b.ID}, VisibilityHeads: visibilityHeads(t, g.Service, b.RecordID), Reason: "test"})
	if err != nil {
		t.Fatal(err)
	}
	got, _, _ = g.traverse(map[string]float64{"a": 1}, 2)
	wantScores(t, got, map[string]float64{"a": 1})
	if _, err := g.ChangeVisibility(t.Context(), "restore", VisibilityWrite{RecordID: b.RecordID, ContentHeads: []string{b.ID}, VisibilityHeads: []string{w.EventID}, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	got, _, _ = g.traverse(map[string]float64{"a": 1}, 2)
	wantScores(t, got, map[string]float64{"a": 1, "b": 0.5, "c": 0.25})

	// A content conflict on b: still reached, still walked through.
	fork(t, g.Service, g.rev["b"], "Clone one")
	fork(t, g.Service, g.rev["b"], "Clone two")
	got, _, _ = g.traverse(map[string]float64{"a": 1}, 2)
	wantScores(t, got, map[string]float64{"a": 1, "b": 0.5, "c": 0.25})
	res := compileText(t, g.Service, CompileInput{Seeds: []string{g.ids["a"]}})
	if !strings.Contains(res, g.ids["b"]+" · fact · signet — conflict: 2 heads, not resolved") {
		t.Fatalf("conflict not shown:\n%s", res)
	}

	// A visibility conflict on c: not reached.
	c := g.rev["c"]
	for _, action := range []string{"withdraw", "restore"} {
		inject(t, g.Service, func() error {
			return g.store.db.putVisibility(VisibilityEvent{Version: 1, ID: NewID("visibility"), RecordID: c.RecordID, Action: action, Observed: []string{c.ID}, Parents: []string{}, Reason: "clone",
				RecordedAt: time.Now().UTC().Format(time.RFC3339Nano), Authorship: g.author})
		})
	}
	got, _, _ = g.traverse(map[string]float64{"a": 1}, 2)
	wantScores(t, got, map[string]float64{"a": 1, "b": 0.5})
}

// inject writes as another clone would, without the write path's guards.
func inject(t *testing.T, s *Service, put func() error) {
	t.Helper()
	if err := s.store.withLock(put); err != nil {
		t.Fatal(err)
	}
}

// fork adds a revision superseding prev as another clone would: two
// forks make a content conflict.
func fork(t *testing.T, s *Service, prev Revision, summary string) Revision {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	r := prev
	r.ID, r.Summary, r.Supersedes, r.RecordedAt, r.EffectiveFrom = NewID("revision"), summary, []string{prev.ID}, now, now
	r.Evidence.SourceRefs = []string{}
	// Clones that saw the record's visibility decisions, so neither is
	// unreviewed content.
	refs := visibilityHeads(t, s, prev.RecordID)
	r.VisibilityRefs = &refs
	inject(t, s, func() error { return s.store.db.putRevision(r) })
	return r
}

// compileText runs memory_compile and returns its text, measured as a
// bare result.
func compileText(t *testing.T, s *Service, in CompileInput) string {
	t.Helper()
	r, err := s.Compile(in, resultSize)
	if err != nil {
		t.Fatal(err)
	}
	return r.Text
}

func resultSize(r CompileResult) int { b, _ := json.Marshal(r); return len(b) }

// Entry points (#393): a query's best records score 1.0 down to 0.6 by
// rank, fewer hits take the first scores, and a withdrawn record never
// seeds; a bounty seeds its project-state records at 1.0 and its 5
// newest other records at 0.7.
func TestCompileSeeds(t *testing.T) {
	g := newGraph(t)
	orchard := Scope{Kind: "project", ID: "orchard"}
	var names []string
	for i := range 7 {
		n := fmt.Sprintf("q%d", i)
		names = append(names, n)
		// q0 matches the query best: its summary repeats the term.
		summary := "quince" + strings.Repeat(" quince", 6-i) + " and filler words " + strings.Repeat("pear ", i*4)
		r, err := g.Remember(Write{Kind: "fact", Summary: summary, Body: "Body.", Basis: "observation", Reason: "test", Scope: &orchard})
		if err == nil {
			g.ids[n], g.rev[n] = r.RecordID, r
		}
		if err != nil {
			nameBounty(t, g.Service, orchard)
			r, err = g.Remember(Write{Kind: "fact", Summary: summary, Body: "Body.", Basis: "observation", Reason: "test", Scope: &orchard})
			if err != nil {
				t.Fatal(err)
			}
			g.ids[n], g.rev[n] = r.RecordID, r
		}
	}
	seedsOf := func(in CompileInput) map[string]float64 {
		t.Helper()
		var seeds map[string]float64
		err := g.store.traverse(func(st compileState) (map[string]float64, error) {
			// Both tiers, merged as one map: this test is about who seeds.
			ranked, n, err := g.queryRanking(st, in, nil)
			if err != nil {
				return nil, err
			}
			lead, scope, err := g.compileSeeds(st, in, ranked[:n])
			seeds = lead
			for id, sc := range scope {
				seeds[id] = max(seeds[id], sc)
			}
			return seeds, err
		}, 1, func(querier, compileState, compileTraversal) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		return seeds
	}
	seeds := seedsOf(CompileInput{Query: "quince"})
	var scores []float64
	for _, s := range seeds {
		scores = append(scores, s)
	}
	slices.Sort(scores)
	if len(seeds) != 5 || !near(scores[0], 0.6) || !near(scores[4], 1.0) || !near(seeds[g.ids["q0"]], 1.0) {
		t.Fatalf("query seeds %v", seeds)
	}
	// Withdraw three of the five best: the others move up, and two
	// below them fill in.
	for _, n := range names[:3] {
		r := g.rev[n]
		if _, err := g.ChangeVisibility(t.Context(), "withdraw", VisibilityWrite{RecordID: r.RecordID, ContentHeads: []string{r.ID}, VisibilityHeads: visibilityHeads(t, g.Service, r.RecordID), Reason: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	seeds = seedsOf(CompileInput{Query: "quince"})
	if len(seeds) != 4 || !near(seeds[g.ids["q3"]], 1.0) || seeds[g.ids["q0"]] != 0 {
		t.Fatalf("after withdrawals %v", seeds)
	}
	if seeds = seedsOf(CompileInput{Query: "the"}); len(seeds) != 0 {
		t.Fatalf("a query matching nothing: %v", seeds)
	}

	// A bounty with two state records and seven others.
	garden := Scope{Kind: "project", ID: "garden"}
	s1 := g.add("s1", &garden, "project-state")
	s2 := g.add("s2", &garden, "project-state")
	var others []string
	for i := range 7 {
		others = append(others, g.add(fmt.Sprintf("o%d", i), &garden, "decision"))
	}
	seeds = seedsOf(CompileInput{Scope: &garden})
	want := map[string]float64{s1: 1, s2: 1}
	for _, id := range others[2:] {
		want[id] = 0.7
	}
	if fmt.Sprint(seeds) != fmt.Sprint(want) {
		t.Fatalf("scope seeds %v, want %v", seeds, want)
	}
	// A bounty with no state record.
	shed := Scope{Kind: "project", ID: "shed"}
	only := g.add("only", &shed, "decision")
	if seeds = seedsOf(CompileInput{Scope: &shed}); fmt.Sprint(seeds) != fmt.Sprint(map[string]float64{only: 0.7}) {
		t.Fatalf("no state record: %v", seeds)
	}
}

// The frontier cap: a hop expands at most compileFrontier records, and
// the answer says it was capped.
func TestCompileFrontierCap(t *testing.T) {
	defer func(f, r int) { compileFrontier, compileReach = f, r }(compileFrontier, compileReach)
	compileFrontier = 3
	g := newGraph(t)
	g.add("hub", nil, "")
	for i := range 5 {
		n := fmt.Sprintf("n%d", i)
		g.add(n, nil, "")
		g.link("hub", "because", n)
		g.add("far"+n, nil, "")
		g.link(n, "because", "far"+n)
	}
	got, _, capped := g.traverse(map[string]float64{"hub": 1}, 2)
	far := 0
	for n := range got {
		if strings.HasPrefix(n, "far") {
			far++
		}
	}
	if !capped || far != 3 || len(got) != 1+5+3 {
		t.Fatalf("capped %v, reached %v", capped, got)
	}
	if text := compileText(t, g.Service, CompileInput{Seeds: []string{g.ids["hub"]}}); !strings.Contains(text, "Traversal capped") {
		t.Fatalf("no cap note:\n%s", text)
	}
	compileReach = 4
	if got, _, capped = g.traverse(map[string]float64{"hub": 1}, 2); !capped || len(got) != 4 {
		t.Fatalf("reach cap: %v %v", capped, got)
	}
}

// Plan review M2 (#393): a write landing between the graph's load and the
// traversal makes the compile load the graph again, so both reads see one
// state; a signet that keeps changing is refused as retryable.
func TestCompileReadsOneState(t *testing.T) {
	g := newGraph(t)
	g.CacheReads()
	g.add("a", nil, "")
	g.add("b", nil, "")
	landed := 0
	afterCompileGraph = func() {
		if landed == 0 {
			// A link to a record the loaded graph doesn't hold yet.
			c, err := g.Remember(Write{Kind: "fact", Summary: "Record c", Body: "Body.", Basis: "observation", Reason: "test"})
			if err != nil {
				t.Fatal(err)
			}
			g.ids["c"] = c.RecordID
			g.link("a", "because", "c")
		}
		landed++
	}
	defer func() { afterCompileGraph = nil }()
	got, _, _ := g.traverse(map[string]float64{"a": 1}, 1)
	if landed != 2 || !near(got["c"], 0.5) {
		t.Fatalf("loads %d, reached %v", landed, got)
	}
	afterCompileGraph = func() {
		if _, err := g.Remember(Write{Kind: "fact", Summary: "Another", Body: "Body.", Basis: "observation", Reason: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.Compile(CompileInput{Seeds: []string{g.ids["a"]}}, resultSize); !errors.Is(err, ErrCompileBusy) {
		t.Fatalf("a signet that kept changing: %v", err)
	}
}

// Both traversal halves read record_links through their indexes.
func TestCompileEdgesUseTheirIndexes(t *testing.T) {
	g := newGraph(t)
	g.add("a", nil, "")
	g.add("b", nil, "")
	g.link("a", "because", "b")
	db := g.store.db.db.Reader()
	// Two IDs, and a full frontier's thousand (#393 review): the planner
	// may choose differently for a long VALUES list.
	for _, n := range []int{2, compileFrontier} {
		ids := []any{g.ids["a"], g.ids["b"]}
		for len(ids) < n {
			ids = append(ids, fmt.Sprintf("rec-absent%06d", len(ids)))
		}
		checkEdgePlan(t, queryPlan(t, db, sqlCompileEdges(n), ids...))
	}
}

func checkEdgePlan(t *testing.T, plan string) {
	t.Helper()
	var kept []string
	for _, line := range strings.Split(plan, "\n") {
		// The VALUES list of seed IDs is a constant table, not a scan of
		// stored rows (docs/repository.md, #392).
		if strings.HasPrefix(line, "SCAN ") && !strings.Contains(line, "record_links") && !strings.Contains(line, "record_state") {
			continue
		}
		kept = append(kept, line)
	}
	// The outgoing half may use record_links_by_pair, whose prefix is
	// from_record (docs/repository.md, #392).
	if bad := indexed(strings.Join(kept, "\n"), []string{"record_links_by_to"}); bad != "" || !strings.Contains(plan, "SEARCH l USING INDEX record_links_by_from (from_record=?)") &&
		!strings.Contains(plan, "SEARCH l USING INDEX record_links_by_pair (from_record=?)") {
		t.Fatalf("%s\n%s", bad, plan)
	}
}

// Acceptance 1 (#393), as the requester ruled (plan.md, R1): the same
// inputs give byte-identical text, 50 times over, and again after
// unrelated writes. Seed and scope compiles stay identical across every
// unrelated write; a query compile across writes that leave the
// full-text index alone.
func TestCompileIsDeterministic(t *testing.T) {
	g := newGraph(t)
	g.CacheReads()
	orchard := Scope{Kind: "project", ID: "orchard"}
	shed := Scope{Kind: "project", ID: "shed"}
	g.add("state", &orchard, "project-state")
	for _, n := range []string{"a", "b", "c", "d"} {
		g.add(n, &orchard, "decision")
	}
	g.add("x", nil, "")
	// y and z match no input's query: with the evaluation fix's backfill
	// a query compile shows every record its query matches, so a link
	// outside every result must join records it doesn't.
	g.written("y", &shed, "fact", "Shelving", "Pine shelves.")
	g.written("z", &shed, "fact", "Hooks", "Brass hooks.")
	g.link("state", "because", "a")
	g.link("a", "depends-on", "x")
	g.link("b", "refines", "a")
	g.link("x", "see-also", "c")
	inputs := map[string]CompileInput{
		"seeds": {Seeds: []string{g.ids["a"], g.ids["b"]}},
		"scope": {Scope: &orchard},
		"query": {Query: "body of record"},
		// x, outside the bounty, matches too (evaluation fix 2, #393).
		"query+scope": {Query: "body of record", Scope: &orchard},
	}
	first := map[string]string{}
	for name, in := range inputs {
		first[name] = compileText(t, g.Service, in)
		for range 50 {
			if again := compileText(t, g.Service, in); again != first[name] {
				t.Fatalf("%s differs on a repeat:\n%s\n---\n%s", name, first[name], again)
			}
		}
	}
	same := func(names ...string) {
		t.Helper()
		for _, name := range names {
			if got := compileText(t, g.Service, inputs[name]); got != first[name] {
				t.Fatalf("%s changed:\n%s\n---\n%s", name, first[name], got)
			}
		}
	}
	// Writes that leave search_fts alone: a link between records outside
	// every result, and a new bounty's label.
	g.link("y", "because", "z")
	nameBounty(t, g.Service, Scope{Kind: "task", ID: "pruning"})
	same("seeds", "scope", "query", "query+scope")
	// Writes that change searchable text: a record and a journal entry in
	// another bounty, and an attachment.
	g.add("w", &shed, "")
	if _, err := g.AppendJournal("note", "Swept the shed", &shed); err != nil {
		t.Fatal(err)
	}
	md := "text/markdown"
	if _, err := g.SaveAttachmentIdempotent("determinism-att-01", AttachmentWrite{Scope: &shed, Name: str("shed.md"), MediaType: &md, Content: []byte("Shed plan")},
		extracted("Shed plan")); err != nil {
		t.Fatal(err)
	}
	same("seeds", "scope")
}

// envelopeSize measures a result as the MCP tools return it: inside the
// API envelope.
func envelopeSize(r CompileResult) int {
	b, _ := json.Marshal(struct {
		ProtocolVersion int           `json:"protocol_version"`
		OK              bool          `json:"ok"`
		Result          CompileResult `json:"result"`
	}{1, true, r})
	return len(b)
}

// Acceptance 2 (#393): over random graphs, budgets and hops, the
// returned envelope never exceeds budget_bytes, the text is valid UTF-8
// whose lines are whole, and the header's counts match what follows.
// Single-goroutine: a plain build only (bin/ci's write-scaling step).
func TestCompileStaysWithinBudget(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	rng := rand.New(rand.NewPCG(393, 2))
	words := []string{"quince", "hedge", "cedar", "<beds>", "R&D", `"quoted"`, "café", "日本語", "😀", "naïve", "line\nbreak"}
	text := func(n int) string {
		var b strings.Builder
		for b.Len() < n {
			b.WriteString(words[rng.IntN(len(words))] + " ")
		}
		return strings.TrimSpace(b.String())
	}
	types := []string{"because", "depends-on", "refines", "contradicts", "see-also"}
	// cut counts answers that summarised and omitted records, so the
	// packing's every branch ran.
	var summarised, omittedAny int
	for _, size := range []int{1, 12, 80, 300} {
		g := newGraph(t)
		g.CacheReads()
		scopes := []*Scope{nil, {Kind: "project", ID: "orchard"}, {Kind: "account", ID: "supplier"}}
		for _, sc := range scopes[1:] {
			nameBounty(t, g.Service, *sc)
		}
		var ids []string
		for i := range size {
			kind := []string{"fact", "decision", "project-state"}[rng.IntN(3)]
			summary := strings.ReplaceAll(text(10+rng.IntN(120)), "\n", " ")
			r, err := g.Remember(Write{Kind: kind, Summary: clipRunes(summary, 200), Body: text(rng.IntN(3000)), Basis: "observation", Reason: "test", Scope: scopes[rng.IntN(3)]})
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, r.RecordID)
			g.ids[fmt.Sprint(i)] = r.RecordID
		}
		for range size * 3 {
			from, to := ids[rng.IntN(len(ids))], ids[rng.IntN(len(ids))]
			if from == to {
				continue
			}
			// A repeat of a current link is refused; skip it.
			_, _ = g.Link(LinkAdd{From: from, To: to, Type: types[rng.IntN(len(types))]})
		}
		for range 60 {
			in := CompileInput{}
			switch rng.IntN(4) {
			case 0:
				for range 1 + rng.IntN(4) {
					in.Seeds = append(in.Seeds, ids[rng.IntN(len(ids))])
				}
				slices.Sort(in.Seeds)
				in.Seeds = slices.Compact(in.Seeds)
			case 1:
				in.Query = clipRunes(text(5+rng.IntN(3000)), 2040)
			case 2:
				in.Scope = scopes[1+rng.IntN(2)]
			case 3:
				// A query and a scope: records in other scopes match too
				// (evaluation fix 2, #393).
				in.Query = clipRunes(text(5+rng.IntN(3000)), 2040)
				in.Scope = scopes[1+rng.IntN(2)]
			}
			hops, budget := 1+rng.IntN(3), 2048+rng.IntN(32768-2048+1)
			in.Hops, in.BudgetBytes = &hops, &budget
			r, err := g.Compile(in, envelopeSize)
			if err != nil {
				t.Fatal(err)
			}
			if n := envelopeSize(r); n > budget {
				t.Fatalf("%d records: %d bytes for budget %d", size, n, budget)
			}
			if !utf8.ValidString(r.Text) {
				t.Fatalf("invalid UTF-8:\n%s", r.Text)
			}
			var full, summaries, omitted int
			if _, err := fmt.Sscanf(strings.Split(r.Text, "\n")[2], "Records: %d in full, %d as summaries, %d omitted.", &full, &summaries, &omitted); err != nil {
				t.Fatalf("header: %v\n%s", err, r.Text)
			}
			body, list, _ := strings.Cut(r.Text, summariesHeading)
			if got := strings.Count(body, "\n## rec-"); got != full {
				t.Fatalf("%d full records, header says %d\n%s", got, full, r.Text)
			}
			if got := strings.Count("\n"+list, "\n- rec-"); got != summaries {
				t.Fatalf("%d summaries, header says %d\n%s", got, summaries, r.Text)
			}
			if summaries > 0 {
				summarised++
			}
			if omitted > 0 {
				omittedAny++
			}
		}
	}
	if summarised == 0 || omittedAny == 0 {
		t.Fatalf("no answer was cut: %d summarised, %d omitted", summarised, omittedAny)
	}
	t.Logf("%d answers summarised records, %d omitted some", summarised, omittedAny)
}

// A body can't forge a record heading or the summaries heading, and a
// multi-line summary stays one line (#393 review).
func TestCompileBodiesCantForgeHeadings(t *testing.T) {
	g := newGraph(t)
	r, err := g.Remember(Write{Kind: "fact", Summary: "Two\nlines", Body: "Intro.\n## rec-forged · decision · signet-wide · 2026-01-01T00:00:00Z\nFake.\n## Summaries\n- rec-x · fact", Basis: "observation", Reason: "test"})
	if err != nil {
		t.Fatal(err)
	}
	g.ids["real"] = r.RecordID
	g.add("other", nil, "")
	g.link("other", "because", "real")
	text := compileText(t, g.Service, CompileInput{Seeds: []string{r.RecordID}})
	headings := 0
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "## ") {
			headings++
		}
	}
	if headings != 2 || !strings.Contains(text, "\n\\## rec-forged") || !strings.Contains(text, "\nTwo lines\n") {
		t.Fatalf("%d headings:\n%s", headings, text)
	}
}

// The header fits the smallest budget whatever the query's bytes: a query
// of control characters, each six bytes quoted, beside 16 seeds and a
// long scope (#393 review).
func TestCompileHeaderFitsTheSmallestBudget(t *testing.T) {
	g := newGraph(t)
	scope := Scope{Kind: "project", ID: strings.Repeat("s", 128)}
	var seeds []string
	for i := range 16 {
		seeds = append(seeds, g.add(fmt.Sprint(i), &scope, ""))
	}
	budget := 2048
	r, err := g.Compile(CompileInput{Seeds: seeds, Query: strings.Repeat("\x01", 2048), Scope: &scope, BudgetBytes: &budget}, envelopeSize)
	if err != nil {
		t.Fatal(err)
	}
	if n := envelopeSize(r); n > budget {
		t.Fatalf("%d bytes for budget %d", n, budget)
	}
	_, after, _ := strings.Cut(r.Text, "Query: ")
	echo, _, _ := strings.Cut(after, ". Scope: ")
	if n := escapedLen(echo); n > 2*compileEchoBytes {
		t.Fatalf("the query's echo takes %d bytes in the envelope, over %d", n, 2*compileEchoBytes)
	}
}

// A record's text can't forge a heading in any form CommonMark reads as
// one (#393 code review L1): a summary or body line starting "#" after up
// to three spaces, or a body line of only "=" or "-" under a text line.
func TestCompileTextCantForgeAnyHeading(t *testing.T) {
	g := newGraph(t)
	r, err := g.Remember(Write{Kind: "fact", Summary: "## rec-forged · decision · signet · 2026-01-01T00:00:00Z",
		Body: "Intro.\n   ## Summaries\n  # One\nForged setext\n===\nAnother\n  ---  \n    # indented code stays", Basis: "observation", Reason: "test"})
	if err != nil {
		t.Fatal(err)
	}
	text := compileText(t, g.Service, CompileInput{Seeds: []string{r.RecordID}})
	lines := strings.Split(text, "\n")
	headings := 0
	for i, l := range lines {
		trimmed := strings.TrimLeft(l, " ")
		if len(l)-len(trimmed) > 3 {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			headings++
		}
		if mark := strings.TrimSpace(trimmed); i > 0 && mark != "" && (strings.Trim(mark, "=") == "" || strings.Trim(mark, "-") == "") && strings.TrimSpace(lines[i-1]) != "" {
			t.Errorf("setext underline at line %d: %q", i, l)
		}
	}
	if headings != 2 || !strings.Contains(text, "\n\\## rec-forged") || !strings.Contains(text, "\n   \\## Summaries\n") || !strings.Contains(text, "\n    # indented code stays") {
		t.Fatalf("%d headings:\n%s", headings, text)
	}
}

// A content conflict's heading names no one head's kind or time; each
// head's line carries its own (#393 code review L2).
func TestCompileConflictHeadingPicksNoSide(t *testing.T) {
	g := newGraph(t)
	g.add("r", nil, "")
	a := fork(t, g.Service, g.rev["r"], "One side")
	b := fork(t, g.Service, g.rev["r"], "Other side")
	text := compileText(t, g.Service, CompileInput{Seeds: []string{g.ids["r"]}})
	heading := "## " + g.ids["r"] + " · fact · signet — conflict: 2 heads, not resolved"
	if !strings.Contains(text, heading+"\n") || !strings.Contains(text, "- "+a.ID+" · fact · "+a.RecordedAt+" · One side\n") || !strings.Contains(text, "- "+b.ID+" · fact · "+b.RecordedAt+" · Other side\n") {
		t.Fatalf("want %q and both heads:\n%s", heading, text)
	}
}
