package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// searchTool runs search on m with no embedder, as the server does.
func searchTool(t *testing.T, m *memory.Service, in SearchInput) SearchResult {
	t.Helper()
	in.In = []string{"record"}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	e := (&signet{memory: m}).search(context.Background(), raw)
	out, ok := e.Result.(SearchResult)
	if !ok {
		t.Fatalf("search: %+v", e)
	}
	return out
}

func limited(query string, limit int) SearchInput { return SearchInput{Query: query, Limit: &limit} }

func shelves(n int) []memory.Write {
	out := make([]memory.Write, n)
	for i := range out {
		out[i] = synthWrite(fmt.Sprintf("Shelf %d inventory", i), "Jars, labels and a spare lid.")
	}
	return out
}

func copies(n int, w memory.Write) []memory.Write {
	out := make([]memory.Write, n)
	for i := range out {
		out[i] = w
	}
	return out
}

// note is a body that names name once among n other words.
func note(name string, n int) string {
	return "Renewal for " + name + " falls due. " + strings.Repeat("pebble ", n)
}

// Through a started server, a dotted name finds the record that says only
// its main part, in search and in memory_compile; an ending is never
// looked up, and possible shared hosts have no main part (#473).
func TestDottedNameFindsMainPart(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "dottednames")
	nameBounties(t, sig, "orchard")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	save := func(key, scope, summary, body string) string {
		args := saveArgs(key, summary)
		args["record"].(map[string]any)["body"] = body
		if scope != "" {
			args["record"].(map[string]any)["scope"] = map[string]any{"kind": "project", "id": scope}
		}
		return okResult(t, session, "memory_save", args)["record_id"].(string)
	}
	name := save("dotted-names-test-1", "", "Examplename renewal", "Examplename renews in May.")
	file := save("dotted-names-test-2", "orchard", "Examplefile layout", "Examplefile holds the start-up order.")
	others := []string{
		save("dotted-names-test-3", "", "Fishing net", "The net hangs in the shed."),
		save("dotted-names-test-4", "", "GitHub token rotation", "Rotate it on Mondays."),
		save("dotted-names-test-5", "", "Pages to print", "Print the pages in colour."),
	}
	for _, c := range []struct {
		query string
		args  map[string]any
		want  []string
	}{
		{"examplename.net", nil, []string{name}},
		{"www.examplename.net", nil, []string{name}},
		{"what is examplename.net", nil, []string{name}},
		{"examplefile.go", map[string]any{"scope": map[string]any{"kind": "project", "id": "orchard"}}, []string{file}},
		{"examplefile.go examplename.net", map[string]any{"all_scopes": true}, []string{name, file}},
		{"mosslantern.github.io mosslantern.pages.dev", nil, []string{}},
		{"net", nil, others[:1]},
	} {
		args := map[string]any{"query": c.query, "in": []string{"record"}}
		for k, v := range c.args {
			args[k] = v
		}
		got := []string{}
		for _, r := range okResult(t, session, "search", args)["records"].([]any) {
			got = append(got, r.(map[string]any)["record_id"].(string))
		}
		slices.Sort(got)
		want := slices.Sorted(slices.Values(c.want))
		if !slices.Equal(got, want) {
			t.Errorf("search %q: %v, want %v", c.query, got, want)
		}
		text := okResult(t, session, "memory_compile", map[string]any{"query": c.query})["text"].(string)
		for _, id := range append([]string{name, file}, others...) {
			if want := slices.Contains(c.want, id); strings.Contains(text, id) != want {
				t.Errorf("compile %q: %s shown is %v, want %v", c.query, id, !want, want)
			}
		}
	}
}

// A long record holds crowdname.net; 260 short ones say only Crowdname.
func TestWholeNameFirstInACrowd(t *testing.T) {
	plainBuildOnly(t)
	m, _ := contextService(t, shelves(300)...)
	whole := rememberAll(t, m, synthWrite("Hosting renewals", note("crowdname.net", 400)))[0]
	crowd := rememberAll(t, m, copies(260, synthWrite("Crowdname", "Crowdname is live."))...)
	got := hitIDs(searchTool(t, m, limited("crowdname.net", 10)).Records)
	if len(got) != 10 || got[0] != whole || !slices.Contains(crowd, got[1]) {
		t.Fatalf("want the whole name, then the crowd: %d records, whole name at %d", len(got), slices.Index(got, whole))
	}
	// Meaning search putting the crowd first changes nothing.
	ids, err := hybridSearchIn(m, func(string, func(string) bool) []string { return slices.Clone(crowd[:50]) }, "crowdname.net", &memory.Scope{Kind: "signet", ID: m.ID()}, 10, 8192)
	if err != nil || !slices.Contains(ids, whole) {
		t.Fatalf("with meaning ranks: %v %v", ids, err)
	}
}

// With several dotted names, a record holding any of them whole keeps its
// place.
func TestWholeNameKeptAcrossNames(t *testing.T) {
	m, ids := contextService(t,
		synthWrite("Hosting renewals", note("twinname.net", 60)),
		synthWrite("Twinname", "Twinname is live."),
		synthWrite("Twinname logo", "Twinname has a blue logo."))
	for _, q := range []string{"twinname.com or twinname.net", "twinname.net or twinname.com"} {
		if got := hitIDs(searchTool(t, m, limited(q, 10)).Records); len(got) != 3 || got[0] != ids[0] {
			t.Errorf("%q: %v, want %s first of 3", q, got, ids[0])
		}
	}
}

// The main part ranks as the bare word: ahead of records sharing only "is"
// and "the", right after the whole name.
func TestMainPartAheadOfFunctionWords(t *testing.T) {
	m, _ := contextService(t, copies(30, synthWrite("What is the plan for the shed", "The plan is for the shed."))...)
	ids := rememberAll(t, m,
		synthWrite("Host list", "The hosts are quillmarsh.net and one spare."),
		synthWrite("Quillmarsh", "Renews in May."))
	got := hitIDs(searchTool(t, m, limited("what is the plan for quillmarsh.net", 10)).Records)
	if len(got) < 2 || !slices.Contains(got, ids[0]) || slices.Index(got, ids[1]) != slices.Index(got, ids[0])+1 {
		t.Fatalf("got %v, want %s and then %s", got, ids[0], ids[1])
	}
}

// A whole-name record today's answer doesn't show holds nothing back, and
// at a larger limit that shows it, it keeps its place.
func TestCutIsTheLastWholeNameShown(t *testing.T) {
	m, _ := contextService(t, copies(20, synthWrite("Copper kettle", "The copper kettle."))...)
	ids := rememberAll(t, m,
		synthWrite("Hosting renewals", note("tidewell.net", 400)),
		synthWrite("Tidewell", "Tidewell is live."))
	const query = "copper kettle tidewell.net"
	if got := hitIDs(searchTool(t, m, limited(query, 10)).Records); !slices.Contains(got, ids[1]) || slices.Contains(got, ids[0]) {
		t.Errorf("limit 10: %v, want the main part's %s", got, ids[1])
	}
	budget := 32768
	in := limited(query, 50)
	in.BudgetBytes = &budget
	got := hitIDs(searchTool(t, m, in).Records)
	if slices.Index(got, ids[0]) != 20 || slices.Index(got, ids[1]) != 21 {
		t.Errorf("limit 50: whole name at %d and main part at %d, want 20 and 21", slices.Index(got, ids[0]), slices.Index(got, ids[1]))
	}
}

// The newer of two decisions on one subject doesn't pass the older when
// only the older holds the whole name.
func TestWholeNameAheadOfNewerDecision(t *testing.T) {
	decision := func(summary, body string) memory.Write {
		return memory.Write{Kind: "decision", Summary: summary, Body: body}
	}
	m, _ := contextService(t, shelves(20)...)
	older := rememberAll(t, m, decision("Fernhollow mirror host", "The fernhollow.net mirror runs on the small host."))[0]
	newer := rememberAll(t, m, decision("Fernhollow mirror host", "The Fernhollow mirror runs on the large host."))[0]
	both, err := m.RecallMainParts("fernhollow.net", nil)
	if err != nil || both == nil || len(both.Main.Newer) == 0 {
		t.Fatalf("the two decisions don't pair: %+v %v", both, err)
	}
	if got := hitIDs(searchTool(t, m, limited("fernhollow.net", 10)).Records); !slices.Equal(got, []string{older, newer}) {
		t.Errorf("fernhollow.net: %v, want %s then %s", got, older, newer)
	}
	if got := hitIDs(searchTool(t, m, limited("fernhollow", 10)).Records); !slices.Equal(got, []string{newer, older}) {
		t.Errorf("the bare word: %v, want the newer first", got)
	}
}

// A contested record matched only by its main part is shown, after the
// whole-name records, and doesn't change today's scores.
func TestMainPartConflictShown(t *testing.T) {
	var contested string
	m := migratedService(t, func(old *memory.Service) {
		remember := func(w memory.Write) memory.Revision {
			w.Kind, w.Basis, w.Reason = "fact", "observation", "Synthetic conflict"
			r, err := old.Remember(w)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		first := remember(memory.Write{Summary: "Ferncastle", Body: "Ferncastle is up."})
		contested = first.RecordID
		writeFork(t, old.Root(), remember(memory.Write{RecordID: contested, Supersedes: []string{first.ID}, Summary: "Ferncastle", Body: "Ferncastle is down."}), "Ferncastle is paused.")
		for i, body := range []string{note("tidewell.net", 40), "The tidewell.net kettle.", "A kettle."} {
			remember(memory.Write{Summary: fmt.Sprintf("Kettle %d", i), Body: body})
		}
	})
	for _, q := range []string{"ferncastle.net", "ferncastle.net tidewell.net kettle"} {
		in := limited(q, 10)
		in.AllScopes = true
		out := searchTool(t, m, in)
		if len(out.Conflicts) != 1 || out.Conflicts[0].RecordID != contested || len(out.Conflicts[0].HeadIDs) != 2 {
			t.Errorf("%q: conflicts %+v", q, out.Conflicts)
		}
		both, err := m.RecallMainParts(q, nil)
		if err != nil || both == nil {
			t.Fatal(both, err)
		}
		today, err := m.RecallScopeEvery(q)
		if err != nil {
			t.Fatal(err)
		}
		if len(today.Conflicts) != 0 || len(both.Typed.Conflicts) != 0 || fmt.Sprint(both.Typed.Strength) != fmt.Sprint(today.Strength) || fmt.Sprint(both.Typed.Evidence) != fmt.Sprint(today.Evidence) {
			t.Errorf("%q: today's ranking changed: %v, want %v", q, both.Typed.Strength, today.Strength)
		}
	}
}

// When nothing holds the whole name, a dotted name searches as its bare
// word: the same records in the same order.
func TestDottedNameSearchesAsBareWord(t *testing.T) {
	m, _ := contextService(t, append(shelves(10),
		synthWrite("Quillmarsh", "Renews in May."),
		synthWrite("Host list", "Quillmarsh, then the spare."),
		synthWrite("Quillmarsh logo", note("nothing", 30)))...)
	for _, c := range [][2]string{{"quillmarsh.net", "quillmarsh"}, {"where is quillmarsh.dev shelf inventory", "where is quillmarsh shelf inventory"}} {
		got, want := searchTool(t, m, limited(c[0], 10)), searchTool(t, m, limited(c[1], 10))
		if len(want.Records) < 3 || !slices.Equal(hitIDs(got.Records), hitIDs(want.Records)) || got.Truncated != want.Truncated {
			t.Errorf("%q: %v, want %q's %v", c[0], hitIDs(got.Records), c[1], hitIDs(want.Records))
		}
	}
}

// In every random case a record that holds a whole name from the query,
// and that today's search shows, keeps its place: one scope and all, with
// and without meaning ranks.
func TestWholeNamePlacesNeverMove(t *testing.T) {
	plainBuildOnly(t)
	rng := rand.New(rand.NewPCG(473, 2))
	names, endings := []string{"alderbyte", "brindlecot", "main", "readme"}, []string{"net", "com", "go", "md"}
	common := []string{"kettle", "ladder", "copper", "is", "the", "plan", "gate", "for", "shed", "rota"}
	word := func(dotted bool) string {
		w := names[rng.IntN(len(names))]
		if dotted {
			w += "." + endings[rng.IntN(len(endings))]
		}
		return w
	}
	text := func(n int) string {
		out := make([]string, n)
		for i := range out {
			out[i] = common[rng.IntN(len(common))]
			if k := rng.IntN(60); k < 6 {
				out[i] = word(k == 0)
			}
		}
		return strings.Join(out, " ")
	}
	var writes []memory.Write
	for range 200 {
		w := synthWrite(text(4), text(3+rng.IntN(60)))
		if rng.IntN(8) == 0 {
			w.Kind = "decision"
		}
		writes = append(writes, w)
	}
	m, ids := contextService(t, writes...)
	m.CacheReads()
	signetWide := memory.Scope{Kind: "signet", ID: m.ID()}
	bodies := map[string]string{}
	for i, id := range ids {
		bodies[id] = " " + writes[i].Summary + " " + writes[i].Body + " "
	}
	checked, changed := 0, 0
	for i := range 800 {
		var query []string
		for range 1 + rng.IntN(3) {
			query = append(query, word(true))
			for range rng.IntN(4) {
				query = append(query, common[rng.IntN(len(common))])
			}
		}
		q := strings.Join(query, " ")
		var vectors func(string, func(string) bool) []string
		if i%2 == 0 {
			ranks := slices.Clone(ids)
			rng.Shuffle(len(ranks), func(a, b int) { ranks[a], ranks[b] = ranks[b], ranks[a] })
			vectors = func(string, func(string) bool) []string { return slices.Clone(ranks[:50]) }
		}
		scope := &signetWide
		if i%4 < 2 {
			scope = nil
		}
		limit, budget := 1+rng.IntN(20), 1024+rng.IntN(6000)
		pack := func(a recordAnswer) []string {
			var out SearchResult
			if err := out.packRecords(m, a, scope, limit, budget); err != nil {
				t.Fatal(err)
			}
			return hitIDs(out.Records)
		}
		today := pack(plainAnswer(t, m, vectors, q, scope, limit, budget))
		a, err := searchRecords(m, vectors, q, scope, limit, budget, func(a recordAnswer) ([]string, error) { return pack(a), nil })
		if err != nil {
			t.Fatal(err)
		}
		got := pack(a)
		if !slices.Equal(got, today) {
			changed++
		}
		for at, id := range today {
			if !slices.ContainsFunc(query, func(w string) bool { return strings.Contains(w, ".") && strings.Contains(bodies[id], " "+w+" ") }) {
				continue
			}
			checked++
			if now := slices.Index(got, id); now != at {
				t.Fatalf("%q (limit %d, budget %d, all scopes %v, meaning %v): whole-name record moved from %d to %d", q, limit, budget, scope == nil, vectors != nil, at, now)
			}
		}
	}
	t.Logf("%d places checked; %d of 800 answers changed", checked, changed)
	if checked < 300 || changed < 100 {
		t.Fatalf("too few cases: %d places, %d changed", checked, changed)
	}
}

// plainAnswer is search's answer without main parts, as 4.1.0 ranks it.
func plainAnswer(t *testing.T, m *memory.Service, vectors func(string, func(string) bool) []string, query string, scope *memory.Scope, limit, budget int) recordAnswer {
	t.Helper()
	recall, whole := m.RecallEvery, m.RecallScopeEvery
	if scope != nil {
		recall = func(q string, limit, budget int) (memory.RecallPacket, error) {
			return m.Recall(q, scope, limit, budget)
		}
		whole = func(q string) (memory.Packet, error) { return m.RecallScope(q, scope) }
	}
	p, err := recall(query, limit, budget)
	if err != nil {
		t.Fatal(err)
	}
	a := recordAnswer{packet: p, ids: hitIDs(p.Current)}
	if vectors != nil {
		full, err := whole(query)
		if err != nil {
			t.Fatal(err)
		}
		a.ids = firstIDs(fusedOrder(full, vectors(query, nil)), limit)
	}
	return a
}

// Per-prompt recall doesn't look up main parts: with the gate off, on and
// fallen back, every answer is v4.1.0's byte for byte
// (bin/context-golden-4.1.0).
func TestContextDottedNamesUnchangedFrom410(t *testing.T) {
	plainBuildOnly(t)
	compareContextGolden(t, "v4.1.0", goldenDotted, dottedAnswers(t))
}

// Adopted items are matched on the query as typed.
func TestAdoptedSearchIgnoresMainParts(t *testing.T) {
	e := startAdopted(t)
	for query, want := range map[string]int{"irrigation.net": 0, "irrigation": 1} {
		r := okResult(t, e.reader, "search", map[string]any{"query": query, "in": []string{"adopted"}})
		if hits, _ := r["adopted"].([]any); len(hits) != want {
			t.Errorf("%q: %d adopted items, want %d", query, len(hits), want)
		}
	}
}

// At every budget a whole-name record with a revision not yet in effect is
// shown whenever today's search shows it: the longer count of a joined
// ranking costs it nothing.
func TestWholeNameWithAPendingRevision(t *testing.T) {
	var whole string
	m := migratedService(t, func(old *memory.Service) {
		r, err := old.Remember(memory.Write{Kind: "fact", Summary: "Hosting renewals", Body: note("crowdname.net", 40), Basis: "observation", Reason: "Synthetic"})
		if err != nil {
			t.Fatal(err)
		}
		whole = r.RecordID
		r.Supersedes, r.EffectiveFrom = []string{r.ID}, time.Now().UTC().Add(24*time.Hour).Format(time.RFC3339Nano)
		writeFork(t, old.Root(), r, "Renewal for crowdname.net moves to June.")
	})
	rememberAll(t, m, copies(150, synthWrite("Crowdname", "Crowdname is live."))...)
	m.CacheReads()
	if r, err := m.RecallableRecordsAll(); err != nil || r[whole].ID != "" {
		t.Fatalf("setup: the record has no pending revision: %v", err)
	}
	scope := &memory.Scope{Kind: "signet", ID: m.ID()}
	first := 0
	for budget := 1024; budget < 1500; budget++ {
		out := newSearchResult(m)
		if err := out.packRecords(m, plainAnswer(t, m, nil, "crowdname.net", scope, 10, budget), scope, 10, budget); err != nil {
			t.Fatal(err)
		}
		if len(out.Records) == 0 {
			continue
		}
		if first == 0 {
			first = budget
		}
		in := limited("crowdname.net", 10)
		in.BudgetBytes = &budget
		if got := hitIDs(searchTool(t, m, in).Records); len(got) == 0 || got[0] != whole {
			t.Fatalf("budget %d: %v, want %s first", budget, got, whole)
		}
		if budget > first+20 {
			return
		}
	}
	t.Fatal("no budget just fits the record")
}

// A contested record matched only by its main part never takes the bytes a
// whole-name record needs: at every budget where today's search shows that
// record, it is still shown first.
func TestMainPartConflictPackedAfterWholeName(t *testing.T) {
	var whole string
	m := migratedService(t, func(old *memory.Service) {
		remember := func(w memory.Write) memory.Revision {
			w.Kind, w.Basis, w.Reason = "fact", "observation", "Synthetic conflict"
			r, err := old.Remember(w)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		first := remember(memory.Write{Summary: "Ferncastle", Body: "Ferncastle is up."})
		writeFork(t, old.Root(), remember(memory.Write{RecordID: first.RecordID, Supersedes: []string{first.ID}, Summary: "Ferncastle", Body: "Ferncastle is down."}), "Ferncastle is paused.")
		whole = remember(memory.Write{Summary: "Hosting renewals", Body: note("ferncastle.net", 60)}).RecordID
	})
	shown, without, with := 0, 0, 0
	for budget := 1024; budget < 2048; budget += 16 {
		today := newSearchResult(m)
		if err := today.packRecords(m, plainAnswer(t, m, nil, "ferncastle.net", nil, 10, budget), nil, 10, budget); err != nil {
			t.Fatal(err)
		}
		if len(today.Records) == 0 {
			continue
		}
		shown++
		in := limited("ferncastle.net", 10)
		in.AllScopes, in.BudgetBytes = true, &budget
		out := searchTool(t, m, in)
		if len(out.Records) == 0 || out.Records[0].RecordID != whole {
			t.Fatalf("budget %d: %d records and %d conflicts, want %s first", budget, len(out.Records), len(out.Conflicts), whole)
		}
		if len(out.Conflicts) == 0 {
			without++
		} else {
			with++
		}
	}
	// Both sides of the budget where the conflict starts to fit.
	if without == 0 || with == 0 {
		t.Fatalf("%d budgets show the record, %d without the conflict and %d with it", shown, without, with)
	}
}
