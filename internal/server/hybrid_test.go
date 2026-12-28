package server

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/retrieval"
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
	// The scope filter: the orchard record ranks when its scope is allowed,
	// and not when it isn't.
	if got := g.vectorRanks(context.Background(), "orchard ladder shed", everyScope); !slices.Contains(got, ids[2]) {
		t.Fatalf("the orchard record doesn't rank in every scope: %v", got)
	}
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
	g.matrix.Set(item, "0000", "signet:"+g.memory.ID(), vs[0]) // a stale hash: the text it was made from is gone
	if got := g.vectorRanks(context.Background(), "garden beds of cedar unrelated text", everyScope); slices.Contains(got, ids[0]) {
		t.Errorf("a vector whose text hash doesn't match ranked: %v", got)
	}
	g.matrix.Set("record-gone#0", "anything", "signet:"+g.memory.ID(), vs[0])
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

// The hard deadline bounds what the hook waits: with the lookup held up
// (here, the signet's lock held by another call), the hook gets nothing
// once the deadline passes, without waiting for the lookup, and the late
// result's records aren't counted as delivered.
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
	old := contextDeadline
	contextDeadline = 100 * time.Millisecond
	t.Cleanup(func() { contextDeadline = old })
	in := []byte(`{"event":"prompt","prompt":"Where are the cedar beds?","session":"session-0001"}`)
	c := Client{ID: "r1", Kind: "claude.ai", Scope: ScopeRead}
	g.mu.Lock()
	begin := time.Now()
	late := textOf(g.call(context.Background(), c, "memory_context", in))
	took := time.Since(begin)
	g.mu.Unlock()
	if strings.Contains(late, "cedar") || took > 600*time.Millisecond {
		t.Fatalf("a held-up lookup answered %q after %s", late, took)
	}
	// The late lookup finishes once the lock is free; its records weren't
	// delivered, so the next call in the session still gets them.
	eventually(t, 5*time.Second, "the next call answering", func() bool {
		return strings.Contains(textOf(g.call(context.Background(), c, "memory_context", in)), "cedar")
	})
}

// A prompt lookup the deadline cuts off answers nothing, in the hook's
// shape and in text, and is counted in signet_status (with the gate off,
// where prompt_gate is absent) and
// logged in a fixed line with nothing of the prompt, session or client
// (#476). A call whose caller has gone isn't counted.
func TestPromptCutOffIsCountedAndLoggedWithoutThePrompt(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "cut-off")
	m := openSignetService(t, sig)
	rememberAll(t, m, synthWrite("Quokka beds", "Raised quokka beds in the zanzibar garden."))
	m.Close()
	s, _, logs := startServer(t, testConfig(t, sig))
	var g *signet
	for _, x := range s.signets {
		g = x
	}
	old, oldDone := contextDeadline, contextAnswered
	finished := make(chan struct{}, 8)
	contextDeadline, contextAnswered = 100*time.Millisecond, func() { finished <- struct{}{} }
	t.Cleanup(func() { contextDeadline, contextAnswered = old, oldDone })
	c := Client{ID: "client-cutoff-7k2q", Kind: "claude.ai", Scope: ScopeRead}
	status := func() SignetStatusResult {
		env := g.signetStatus(context.Background(), c)
		out, ok := env.Result.(SignetStatusResult)
		if !ok {
			t.Fatalf("signet_status: %+v", env)
		}
		return out
	}
	if st := status(); st.PromptCutOffs != 0 || st.PromptGate != nil {
		t.Fatalf("before: %d cut-offs, gate %+v", st.PromptCutOffs, st.PromptGate)
	}
	prompt := func(shape string) []byte {
		in := map[string]any{"event": "prompt", "prompt": "Where are the zanzibar quokka beds?", "session": "session-cutoff-9x4w"}
		if shape != "" {
			in["shape"] = shape
		}
		return mustJSON(t, in)
	}
	g.mu.Lock()
	// A failure below must free the lock before the server's cleanup waits
	// for its loops, or the package hangs until its timeout.
	locked := true
	t.Cleanup(func() {
		if locked {
			g.mu.Unlock()
		}
	})
	for _, shape := range []string{"", "text"} {
		if r := g.call(context.Background(), c, "memory_context", prompt(shape)); r.IsError || textOf(r) != "" {
			t.Fatalf("shape %q: a cut-off lookup answered %q", shape, textOf(r))
		}
	}
	// Read while the lookups still wait for the lock.
	if st := status(); st.PromptCutOffs != 2 {
		t.Fatalf("after two cut-offs signet_status shows %d", st.PromptCutOffs)
	}
	// A caller that goes before the deadline isn't counted.
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	g.call(ctx, c, "memory_context", prompt(""))
	if st := status(); st.PromptCutOffs != 2 {
		t.Fatalf("a cancelled call was counted: %d", st.PromptCutOffs)
	}
	locked = false
	g.mu.Unlock()
	for range 3 {
		<-finished // each call got the lock and ended, too late to look anything up
	}
	var lines []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "deadline") {
			lines = append(lines, line)
		}
	}
	want := func(n int) *regexp.Regexp {
		return regexp.MustCompile(`^mandalore: \d{4}/\d\d/\d\d \d\d:\d\d:\d\d memory_context ` + regexp.QuoteMeta(g.config.Slug) + fmt.Sprintf(`: a prompt lookup passed the 100ms deadline and returned nothing \(%d since start\)$`, n))
	}
	if len(lines) != 2 || !want(1).MatchString(lines[0]) || !want(2).MatchString(lines[1]) {
		t.Fatalf("cut-off log lines:\n%s\nlog:\n%s", strings.Join(lines, "\n"), logs.String())
	}
	for _, private := range []string{"zanzibar", "quokka", "Where are", "session-cutoff", "client-cutoff", "claude.ai"} {
		if strings.Contains(logs.String(), private) {
			t.Fatalf("the log holds %q:\n%s", private, logs.String())
		}
	}
	// Through the tool, once the lock is free.
	if r := textOf(g.call(context.Background(), c, "signet_status", []byte(`{}`))); !strings.Contains(r, `"prompt_cut_offs":2`) {
		t.Fatalf("signet_status: %s", r)
	}
}

// A session-start call isn't cut by the prompt deadline.
func TestStartEventIgnoresThePromptDeadline(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "start-deadline")
	s, _, _ := startServer(t, testConfig(t, sig))
	var g *signet
	for _, x := range s.signets {
		g = x
	}
	old := contextDeadline
	contextDeadline = 0
	t.Cleanup(func() { contextDeadline = old })
	r := g.call(context.Background(), Client{ID: "r1", Kind: "claude.ai", Scope: ScopeRead}, "memory_context", []byte(`{"event":"start"}`))
	if r.IsError {
		t.Fatalf("start: %s", textOf(r))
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
		// Meaning search ranks only the older: fusion alone would put it
		// first, so the newer comes back ahead only through NewerFirst.
		older := func(string, func(string) bool) []string { return []string{q.Older} }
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
		{searchindex.ClassJournal, "journal", 3},
		{"attachment", "attachment", 3},
		{"chaincode", "chain code", 3},
	}
	var got []string
	for _, it := range limitClasses(items, 512) {
		got = append(got, it.Line)
	}
	want := []string{"record one", strings.Repeat("a", 100), "adopted two", "adopted three"}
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

// The per-prompt context keeps the newer of two decisions just ahead of the
// older when meaning search ranks only the older, as 2.x does.
func TestNewerDecisionStaysFirstInContext(t *testing.T) {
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
		r, err := memoryContextRanked(m, ContextInput{Event: "prompt", Prompt: q.Prompt}, nil, func(string) []string { return []string{q.Older} })
		if err != nil {
			t.Fatal(err)
		}
		got := injectedRecords(r.text)
		n, o := evaluation.RankOf(got, q.Expect), evaluation.RankOf(got, q.Older)
		if n == 0 || o != 0 && o < n {
			t.Errorf("%q: %v; the newer %s should precede the older %s", q.Prompt, got, q.Expect, q.Older)
		}
	}
}

// A vector list never makes the per-prompt context inject a record the
// rules gate didn't keep: not an ID that matches nothing, not a record the
// gate left out, and a prompt with nothing kept still gets nothing. It only
// reorders the kept records, which can change which of them fit the budget
// (02-retrieval.md: the rules decide, meaning search orders).
func TestVectorsNeverInjectWhatTheGateLeftOut(t *testing.T) {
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
	m.CacheReads()
	var everyRecord []string
	for _, r := range set.Records {
		everyRecord = append(everyRecord, r.Record)
	}
	checked, reordered := 0, 0
	for _, q := range evaluation.Questions(&set, false) {
		if q.Set != evaluation.SetCasesTune && q.Set != evaluation.SetNoMemoryTune && q.Set != evaluation.SetCollisions {
			continue
		}
		records, added, conflicts, addedConflicts, err := relevant(m, q.Prompt)
		if err != nil {
			t.Fatal(err)
		}
		kept := map[string]bool{}
		for _, r := range records {
			kept[r.RecordID] = true
		}
		for _, unit := range added {
			for _, r := range unit {
				kept[r.RecordID] = true
			}
		}
		for _, c := range append(conflicts, addedConflicts...) {
			kept[c.RecordID] = true
		}
		plain, err := memoryContextRanked(m, ContextInput{Event: "prompt", Prompt: q.Prompt}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Meaning search ranks an ID that matches nothing and every record
		// the gate didn't keep.
		vector := []string{"record-not-in-this-signet"}
		for _, id := range everyRecord {
			if !kept[id] {
				vector = append(vector, id)
			}
		}
		// The last injected record goes first: with the others absent from
		// meaning search, it can move up past them.
		plainIDs := injectedRecords(plain.text)
		if len(plainIDs) > 1 {
			vector = append([]string{plainIDs[len(plainIDs)-1]}, vector...)
		}
		fused, err := memoryContextRanked(m, ContextInput{Event: "prompt", Prompt: q.Prompt}, nil, func(string) []string { return vector })
		if err != nil {
			t.Fatal(err)
		}
		got := injectedRecords(fused.text)
		for _, id := range got {
			if !kept[id] {
				t.Errorf("%s: injected %s, which the gate didn't keep", q.ID, id)
			}
		}
		if len(kept) == 0 && fused.text != "" {
			t.Errorf("%s: nothing kept, but injected %q", q.ID, fused.text)
		}
		if !slices.Equal(got, plainIDs) {
			reordered++
		}
		checked++
	}
	if checked < 900 || reordered == 0 {
		t.Errorf("checked %d prompts, %d reordered", checked, reordered)
	}
}

// fuseKept leaves kept records past fusion's 50 in their own order after
// the fused ones.
func TestFuseKeptPastFifty(t *testing.T) {
	var records []memory.Revision
	for i := range 60 {
		id := fmt.Sprintf("record-%02d", i)
		records = append(records, memory.Revision{ID: "revision-" + id, RecordID: id})
	}
	got := fuseKept(records, []string{"record-49", "record-55"})
	seen := map[string]bool{}
	for _, r := range got {
		if seen[r.RecordID] {
			t.Fatalf("%s twice", r.RecordID)
		}
		seen[r.RecordID] = true
	}
	if len(got) != 60 || slices.IndexFunc(got, func(r memory.Revision) bool { return r.RecordID == "record-49" }) > slices.IndexFunc(got, func(r memory.Revision) bool { return r.RecordID == "record-48" }) {
		t.Fatalf("%d records; record-49, ranked by meaning, should pass record-48", len(got))
	}
	for i := 50; i < 60; i++ {
		if got[i].RecordID != fmt.Sprintf("record-%02d", i) {
			t.Errorf("position %d: %s", i, got[i].RecordID)
		}
	}
}

// The hybrid evaluation engine embeds every piece, ranks with meaning
// search, and counts a query it had to rank keyword-only.
func TestHybridEvaluationEngineCountsFallbacks(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "hybrid-eval")
	m := openSignetService(t, sig)
	rememberAll(t, m, synthWrite("Cedar beds", "Raised cedar beds."), synthWrite("Kettle", "Descale it monthly."))
	f := newFakeEndpoint(t)
	client, err := embedder.EndpointClient(f.URL)
	if err != nil {
		t.Fatal(err)
	}
	e, err := EvaluationEngineHybrid(context.Background(), m, client)
	if err != nil {
		t.Fatal(err)
	}
	signet := memory.Scope{Kind: "signet", ID: sig.SignetID}
	if got, err := e.Search("cedar beds", signet); err != nil || len(got) == 0 {
		t.Fatalf("search: %v %v", got, err)
	}
	fb := e.(interface{ Fallbacks() int })
	if fb.Fallbacks() != 0 {
		t.Errorf("%d fallbacks with the embedder up", fb.Fallbacks())
	}
	f.down.Store(true)
	if got, err := e.Search("cedar beds", signet); err != nil || len(got) == 0 {
		t.Fatalf("keyword-only search: %v %v", got, err)
	}
	if fb.Fallbacks() != 1 {
		t.Errorf("%d fallbacks after one failed query", fb.Fallbacks())
	}
	m.Close()
}

// A scoped meaning search ranks within the scope: a small bounty in a
// large signet gets its own record although more than the candidate count
// of pieces elsewhere are nearer the query (#304 review).
func TestMeaningSearchKeepsToASmallScope(t *testing.T) {
	big := memory.Scope{Kind: "project", ID: "big"}
	var writes []memory.Write
	for i := range 4*retrieval.ListLimit + 20 {
		w := synthWrite(fmt.Sprintf("Cedar garden bed %d", i), "Cedar garden beds, raised and watered.")
		w.Scope = &big
		writes = append(writes, w)
	}
	small := synthWrite("Seed tray", "Seed trays on the windowsill near the garden.")
	small.Scope = &memory.Scope{Kind: "project", ID: "small"}
	writes = append(writes, small)
	_, g, ids, _ := hybridSignet(t, writes...)
	onlySmall := func(s string) bool { return s == "project:small" }
	if got := g.vectorRanks(context.Background(), "cedar garden beds raised and watered", onlySmall); !slices.Equal(got, []string{ids[len(ids)-1]}) {
		t.Errorf("the small bounty's record: %v", got)
	}
}
