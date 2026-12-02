package server

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// hybridSignet serves synthetic records with the fake embedder and waits
// for their vectors.
func hybridSignet(t *testing.T, writes ...memory.Write) (*Server, *signet, []string, *fakeEndpoint) {
	t.Helper()
	sig := testfixture.NewServerSignet(t, "hybrid")
	m := openSignetService(t, sig)
	ids := rememberAll(t, m, writes...)
	m.Close()
	f := newFakeEndpoint(t)
	s, _, _ := startServer(t, embedConfig(t, f, "synthetic-v1", sig))
	eventually(t, 5*time.Second, "vectors", func() bool { v, q := vectorCount(t, s, "synthetic-v1"); return v == len(writes) && q == 0 })
	var g *signet
	for _, x := range s.signets {
		g = x
	}
	return s, g, ids, f
}

func everyScope(string) bool { return true }

// Every vector hit is checked against the current index before it ranks:
// a removed piece, a piece whose text changed since its vector, and a
// piece in a scope the caller can't search never rank, even while the
// matrix still holds them (#303 review round 1).
func TestVectorHitsAreFilteredBeforeTheyRank(t *testing.T) {
	scoped := synthWrite("Orchard ladder", "The orchard ladder hangs in the shed.")
	scoped.Scope = &memory.Scope{Kind: "project", ID: "orchard"}
	_, g, ids, _ := hybridSignet(t, synthWrite("Cedar beds", "Raised cedar beds in the garden."), synthWrite("Kettle", "Descale the kettle monthly."), scoped)
	if got := g.vectorRanks(context.Background(), "cedar beds garden", everyScope); len(got) == 0 || got[0] != ids[0] {
		t.Fatalf("cedar: %v", got)
	}
	// The scope filter.
	signetWide := func(s string) bool { return strings.HasPrefix(s, "signet:") }
	if got := g.vectorRanks(context.Background(), "orchard ladder shed", signetWide); slices.Contains(got, ids[2]) {
		t.Errorf("a record outside the allowed scopes ranked: %v", got)
	}
	// A piece removed from the index while the matrix keeps its vector.
	store, _ := g.memory.Store()
	var item string
	if err := store.DB().Reader().QueryRow("SELECT item_id FROM search_items WHERE owner_id = ?", ids[0]).Scan(&item); err != nil {
		t.Fatal(err)
	}
	vs, _ := g.embed.Client().Embed(context.Background(), []string{"Garden beds of cedar, unrelated text"})
	g.matrix.Set(item, "0000", vs[0]) // a stale hash: the text it was made from is gone
	if got := g.vectorRanks(context.Background(), "garden beds of cedar unrelated text", everyScope); slices.Contains(got, ids[0]) {
		t.Errorf("a vector whose text hash doesn't match ranked: %v", got)
	}
	g.matrix.Set("record-gone#0", "anything", vs[0])
	if got := g.vectorRanks(context.Background(), "garden beds of cedar unrelated text", everyScope); slices.Contains(got, "record-gone") {
		t.Errorf("a piece no longer indexed ranked: %v", got)
	}
}

// A query embedding slower than vectorDeadline gives no vector list, and
// the lookup answers keyword-only without waiting for it.
func TestSlowMeaningSearchFallsBackToKeywords(t *testing.T) {
	_, g, _, f := hybridSignet(t, synthWrite("Cedar beds", "Raised cedar beds."))
	f.delay.Store(int64(2 * vectorDeadline))
	start := time.Now()
	if got := g.vectorRanks(context.Background(), "cedar beds", everyScope); got != nil {
		t.Errorf("a late embedding ranked: %v", got)
	}
	if took := time.Since(start); took > vectorDeadline+100*time.Millisecond {
		t.Errorf("waited %s for a %s deadline", took, vectorDeadline)
	}
	// The lookup still answers, from keyword search.
	r := textOf(g.call(context.Background(), Client{ID: "r1", Kind: "claude.ai", Scope: ScopeRead}, "memory_context", []byte(`{"event":"prompt","prompt":"Where are the cedar beds?"}`)))
	if !strings.Contains(r, "cedar") {
		t.Errorf("keyword-only answer: %s", r)
	}
}

// Past the hard deadline the hook gets nothing, and the session doesn't
// count the records as delivered.
func TestLookupPastTheHardDeadlineReturnsNothing(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "deadline")
	m := openSignetService(t, sig)
	rememberAll(t, m, synthWrite("Cedar beds", "Raised cedar beds in the garden."))
	m.Close()
	s, _, _ := startServer(t, testConfig(t, sig))
	var g *signet
	for _, x := range s.signets {
		g = x
	}
	in := []byte(`{"event":"prompt","prompt":"Where are the cedar beds?","session":"session-0001"}`)
	c := Client{ID: "r1", Kind: "claude.ai", Scope: ScopeRead}
	old := contextDeadline
	contextDeadline = 0
	late := textOf(g.call(context.Background(), c, "memory_context", in))
	contextDeadline = old
	if strings.Contains(late, "cedar") {
		t.Fatalf("a late lookup answered: %s", late)
	}
	if again := textOf(g.call(context.Background(), c, "memory_context", in)); !strings.Contains(again, "cedar") {
		t.Errorf("the late lookup's records counted as delivered: %s", again)
	}
}

// The newer of two decisions on one subject stays just ahead of the older
// when meaning search prefers the older, in explicit search as in 2.x.
func TestNewerDecisionStaysFirstThroughFusion(t *testing.T) {
	plainBuildOnly(t)
	set, err := evaluation.Load(evalSetPath)
	if err != nil {
		t.Fatal(err)
	}
	m, err := evaluation.Build(&set, t.TempDir()+"/signet.db")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	for _, q := range set.NewerDecisions.Tune {
		older := func(string, func(string) bool) []string { return []string{q.Older, q.Expect} }
		got, err := hybridSearch(m, older, q.Prompt, set.Scopes[q.Expect], 5, 8192)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.RankOf(got, q.Expect) == 0 || evaluation.RankOf(got, q.Expect) > evaluation.RankOf(got, q.Older) && evaluation.RankOf(got, q.Older) != 0 {
			t.Errorf("%q: %v; the newer %s should precede the older %s", q.Prompt, got, q.Expect, q.Older)
		}
	}
}

func TestLimitClasses(t *testing.T) {
	items := []packItem{
		{searchindex.ClassRecord, "record one", 2},
		{classAdopted, strings.Repeat("a", 100), 1.5},
		{classAdopted, "adopted two", 1.4},
		{classAdopted, "adopted three", 1.3},
		{classAdopted, "adopted four", 1.2},
		{classPuck, "puck below the best record", 1.9},
		{classPuck, "puck above it", 2.5},
		{classPuck, "second puck above it", 2.4},
		{searchindex.ClassJournal, "journal", 3},
		{"attachment", "attachment", 3},
		{"chaincode", "chain code", 3},
	}
	var got []string
	for _, it := range limitClasses(items, 512) {
		got = append(got, it.Line)
	}
	want := []string{"record one", strings.Repeat("a", 100), "adopted two", "adopted three", "puck above it"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func textOf(r *sdk.CallToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}
