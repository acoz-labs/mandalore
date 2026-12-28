package memory

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// The rule for a dotted name's main part (#473, docs/retrieval.md).
func TestMainPart(t *testing.T) {
	for query, want := range map[string][]string{
		"examplename.net":                             {"examplename"},
		"www.examplename.net":                         {"examplename"},
		"docs.examplename.net":                        {"examplename"},
		"Is EXAMPLENAME.NET up? examplename.net.":     {"examplename"},
		"examplename.co.uk":                           {"examplename"},
		"sub.examplename.com.au":                      {"examplename"},
		"examplename.dev":                             {"examplename"},
		"www.examplename.app":                         {"examplename"},
		"examplefile.go":                              {"examplefile"},
		"dir/examplefile.go":                          {"examplefile"},
		"examplefile.test.go":                         {"examplefile"},
		"main.go and readme.md":                       {"main", "readme"},
		"someone@examplename.net":                     {"examplename"},
		"https://examplename.net/docs/examplefile.go": {"examplename", "examplefile"},
		// A label with no letter: versions, addresses and dates stay whole.
		"4.0.1 v4.0.1 4.0.1-rc.1 10.0.0.1 4.0.1.md 2026.md release-4.0.1.md v10.2.json": nil,
		// Endings that aren't listed, and possible shared hosts.
		"node.js next.js go.mod e.g. i.e. page.html config.toml":              nil,
		"examplename.io mosslantern.github.io":                                nil,
		"docs.examplename.dev mosslantern.pages.dev www.docs.examplename.dev": nil,
		"examplename.uk os.path.join user.address.city":                       nil,
		"go.dev json.org about.md the.com x.com net.com":                      nil,
		"rec-01jgexample000000000000000 examplename net":                      nil,
	} {
		mq, ok := withMainParts(query)
		var got []string
		for _, n := range mq.names {
			got = append(got, mainPart(n))
		}
		if !slices.Equal(got, want) || ok != (len(want) > 0) {
			t.Errorf("%q: main parts %v, want %v", query, got, want)
		}
	}
	mq, _ := withMainParts("Orchard notes for orchard.dev and quince.net")
	if mq.text != "orchard notes for orchard and quince" || !slices.Equal(mq.names, []string{"orchard.dev", "quince.net"}) {
		t.Errorf("rewritten: %+v", mq)
	}
	// A main part the query also types is a typed word, identifiers and all.
	if mq.parts["orchard"] || !mq.parts["quince"] {
		t.Errorf("text-only words: %v", mq.parts)
	}
}

// Hyphens, underscores, slashes and @ join or split as before.
func TestOtherJoinersUnchanged(t *testing.T) {
	for _, q := range []string{"examplehost-prod", "samplefield_id", "dir/examplefile", "someone@examplename", "two-factor.example-host"} {
		if mq, ok := withMainParts(q); ok {
			t.Errorf("%q has main parts: %+v", q, mq)
		}
	}
	// A hyphenated label is one name.
	if mq, _ := withMainParts("example-host.net"); mq.text != "example-host" {
		t.Errorf("example-host.net: %+v", mq)
	}
}

// bulk saves many records in one write, for crowds.
func bulk(t testing.TB, s *Service, writes []Write) []string {
	t.Helper()
	c := *s.Typed()
	c.at = time.Now().UTC().Format(time.RFC3339Nano)
	ids := make([]string, len(writes))
	if err := s.store.withLock(func() error {
		refs := []string{}
		for i, w := range writes {
			if w.Kind == "" {
				w.Kind = "fact"
			}
			w.Basis, w.Reason = "observation", "Synthetic crowd"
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
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return ids
}

func unrelated(n int) []Write {
	out := make([]Write, n)
	for i := range out {
		out[i] = Write{Summary: fmt.Sprintf("Shelf %d inventory", i), Body: "Jars, labels and a spare lid."}
	}
	return out
}

func repeated(n int, w Write) []Write {
	out := make([]Write, n)
	for i := range out {
		out[i] = w
	}
	return out
}

// longNote is a body of about n words that doesn't share a query's words.
func longNote(name string, n int) string {
	return "Renewal for " + name + " is due. " + strings.Repeat("pebble ", n)
}

// compileShown is a compile's records in order, full ones first, and how
// many are full.
func compileShown(text string) (ids []string, full int) {
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "## rec-") {
			full++
		} else if !strings.HasPrefix(l, "- rec-") {
			continue
		}
		ids = append(ids, strings.Fields(l)[1])
	}
	return ids, full
}

// todayCompile is a compile without main parts, as 4.1.0 answers.
func todayCompile(t testing.TB, s *Service, in CompileInput) renderedCompile {
	t.Helper()
	budget := 16384
	if in.BudgetBytes != nil {
		budget = *in.BudgetBytes
	}
	var out renderedCompile
	if err := s.store.withGraph(func(g compileState) error {
		ranked, n, err := s.queryRanking(g, in, nil)
		if err != nil {
			return err
		}
		lead, scope, err := s.compileSeeds(g, in, ranked[:n])
		if err != nil {
			return err
		}
		return s.store.db.inGraph(g, func(q querier) error {
			tr, err := s.compileTiers(q, g, in, lead, scope, ranked, 2, map[string][]compileEdge{})
			if err != nil {
				return err
			}
			out, err = s.renderCompile(q, in, 2, budget, tr, resultSize)
			return err
		})
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func among(ids []string, set []string) int {
	n := 0
	for _, id := range ids {
		if slices.Contains(set, id) {
			n++
		}
	}
	return n
}

// One long record holds crowdname.net; 260 short ones say only Crowdname.
func TestKeywordKeepsWholeNameInACrowd(t *testing.T) {
	g := newGraph(t)
	bulk(t, g.Service, unrelated(900))
	whole := bulk(t, g.Service, []Write{{Summary: "Hosting renewals", Body: longNote("crowdname.net", 400)}})[0]
	crowd := bulk(t, g.Service, repeated(260, Write{Summary: "Crowdname", Body: "Crowdname is live."}))
	got, _ := compileShown(compileText(t, g.Service, CompileInput{Query: "crowdname.net"}))
	if len(got) < 10 || got[0] != whole || among(got[1:], crowd) != len(got)-1 {
		t.Fatalf("want the whole name, then the crowd; got %d records, whole name at %d", len(got), slices.Index(got, whole))
	}
}

// 40 in-scope records match main.go's main part; the one that holds the
// name is in another scope and stays first.
func TestCompileKeepsWholeNameFromAnotherScope(t *testing.T) {
	g := newGraph(t)
	orchard, shed := Scope{Kind: "project", ID: "orchard"}, Scope{Kind: "project", ID: "shed"}
	nameBounty(t, g.Service, orchard)
	nameBounty(t, g.Service, shed)
	bulk(t, g.Service, unrelated(100))
	whole := bulk(t, g.Service, []Write{{Summary: "Start-up order", Body: longNote("main.go", 40), Scope: &shed}})[0]
	mains := bulk(t, g.Service, repeated(40, Write{Summary: "The main gate", Body: "The main gate is oiled.", Scope: &orchard}))
	in := CompileInput{Query: "main.go", Scope: &orchard}
	today := todayCompile(t, g.Service, in)
	got, _ := compileShown(compileText(t, g.Service, in))
	if today.shown[0] != whole || got[0] != whole {
		t.Fatalf("whole name at %d today, %d now", slices.Index(today.shown, whole), slices.Index(got, whole))
	}
	// Today's answer lists the scope's newest records anyway, so more than
	// those must follow: the fall back would show no more.
	if was, now := among(today.shown, mains), among(got, mains); now <= was || now <= compileScopeNewest {
		t.Fatalf("%d main-part records, against %d in today's answer", now, was)
	}
}

// Without a scope the seeds come from the joined list too: a whole-name
// record ranked 61st stays 61st, though the seeds' own read stops at 50.
func TestCompileSeedsComeFromTheJoinedList(t *testing.T) {
	g := newGraph(t)
	bulk(t, g.Service, unrelated(700))
	bulk(t, g.Service, repeated(60, Write{Summary: "Copper kettle", Body: "Copper kettle."}))
	whole := bulk(t, g.Service, []Write{{Summary: "Hosting renewals", Body: longNote("tidewell.net", 400)}})[0]
	parts := bulk(t, g.Service, repeated(3, Write{Summary: "Tidewell", Body: "Tidewell is live."}))
	budget := 32768
	in := CompileInput{Query: "copper kettle tidewell.net", BudgetBytes: &budget}
	today := todayCompile(t, g.Service, in)
	got, _ := compileShown(compileText(t, g.Service, in))
	if a, b := slices.Index(today.shown, whole), slices.Index(got, whole); a != 60 || b != 60 {
		t.Fatalf("whole name at %d today and %d now, want 60", a, b)
	}
	if among(got[61:min(len(got), 64)], parts) != 3 {
		t.Fatalf("main-part records don't follow: %d shown", among(got, parts))
	}
}

// A longer header can take the bytes the last record shown needs. Budgets
// one byte apart around the size where a whole-name record just fits reach
// that case, and compile then gives today's answer.
func TestCompileFallsBackWhenTheHeaderGrows(t *testing.T) {
	g := newGraph(t)
	whole := bulk(t, g.Service, []Write{{Summary: "Hosting renewals", Body: longNote("crowdname.net", 250)}})[0]
	bulk(t, g.Service, repeated(150, Write{Summary: "Crowdname", Body: "Crowdname is live."}))
	fell := 0
	for budget := 2070; budget < 2100; budget++ {
		in := CompileInput{Query: "crowdname.net", BudgetBytes: &budget}
		today := todayCompile(t, g.Service, in)
		text := compileText(t, g.Service, in)
		got, full := compileShown(text)
		if today.full == 1 && (full == 0 || got[0] != whole) {
			t.Fatalf("budget %d: the whole-name record was full and isn't", budget)
		}
		if today.full == 1 && text == today.text {
			fell++
		}
	}
	if fell == 0 {
		t.Fatal("no budget needed the fall back")
	}
	t.Logf("%d budgets fell back", fell)
}

// Records in a scope named orchard don't match orchard.dev by that scope's
// ID, in either ranker; the typed word still does.
func TestMainPartIsNoIdentifierHit(t *testing.T) {
	g := newGraph(t)
	orchard := Scope{Kind: "project", ID: "orchard"}
	nameBounty(t, g.Service, orchard)
	inScope := bulk(t, g.Service, []Write{{Summary: "Ladder rota", Body: "Tuesdays.", Scope: &orchard}})[0]
	said := bulk(t, g.Service, []Write{{Summary: "Orchard hosting", Body: "Renews in May."}})[0]
	both, err := g.RecallMainParts("orchard.dev", nil)
	if err != nil || both == nil {
		t.Fatal(both, err)
	}
	if ids := currentIDs(both.Main); !slices.Equal(ids, []string{said}) {
		t.Errorf("recall: %v, want only %s", ids, said)
	}
	if got, _ := compileShown(compileText(t, g.Service, CompileInput{Query: "orchard.dev"})); !slices.Equal(got, []string{said}) {
		t.Errorf("compile: %v, want only %s", got, said)
	}
	typed, err := g.RecallScopeEvery("orchard")
	if err != nil || !slices.Contains(currentIDs(typed), inScope) {
		t.Errorf("the typed word lost its identifier match: %v %v", currentIDs(typed), err)
	}
}

func currentIDs(p Packet) []string {
	out := []string{}
	for _, r := range p.Current {
		out = append(out, r.RecordID)
	}
	return out
}

// A query with no main part is ranked once and read once more by nothing.
func TestNoMainPartNoExtraRanking(t *testing.T) {
	if raceEnabled {
		t.Skip("reads the package's work counters; bin/ci's plain step runs it")
	}
	g := newGraph(t)
	bulk(t, g.Service, []Write{{Summary: "Crowdname", Body: "Crowdname 4.0.1 is live."}})
	for query, want := range map[string]int64{"crowdname 4.0.1 is live": 0, "absentname.net": 0, "crowdname.net": 2} {
		before := work.rankings.Load()
		if _, err := g.RecallMainParts(query, nil); err != nil {
			t.Fatal(err)
		}
		if n := work.rankings.Load() - before; n != want {
			t.Errorf("%q: %d rankings, want %d", query, n, want)
		}
		before = work.queryRankings.Load()
		compileText(t, g.Service, CompileInput{Query: query})
		if n := work.queryRankings.Load() - before; n != 1+want/2 {
			t.Errorf("%q: %d compile rankings, want %d", query, n, 1+want/2)
		}
	}
}

// Versions, addresses, dates and IDs find what they found before.
func TestVersionsAndIDsStayWhole(t *testing.T) {
	g := newGraph(t)
	ids := bulk(t, g.Service, []Write{
		{Summary: "Release 4.0.1 shipped", Body: "It went out in May."},
		{Summary: "Release-4 checklist", Body: "Plans for 2026."},
		{Summary: "Gateway address", Body: "The gateway is 10.0.0.1."},
	})
	for _, q := range []string{"4.0", "4.0.1", "v4.0.1", "10.0.0.1", "2026.md", "release-4.0.1.md", ids[0]} {
		in := CompileInput{Query: q}
		if got, today := compileText(t, g.Service, in), todayCompile(t, g.Service, in); got != today.text {
			t.Errorf("compile %q changed:\n%s\nfrom\n%s", q, got, today.text)
		}
		if both, err := g.RecallMainParts(q, nil); err != nil || both != nil {
			t.Errorf("recall %q: %+v %v", q, both, err)
		}
	}
}

// Only record search and compile look up main parts.
func TestCallersThatIgnoreMainParts(t *testing.T) {
	g := newGraph(t)
	nameBounty(t, g.Service, orchard)
	said := bulk(t, g.Service, []Write{{Summary: "Examplename", Body: "Examplename is live."}})[0]
	const query = "examplename.net"
	if p, err := g.Recall(query, nil, 10, 8192); err != nil || len(p.Current) != 0 {
		t.Errorf("Recall: %+v %v", p.Current, err)
	}
	if p, err := g.RecallAll(query, 10); err != nil || len(p.Current) != 0 {
		t.Errorf("RecallAll: %+v %v", p.Current, err)
	}
	if _, err := g.AppendJournal("note", "Examplename moved", nil); err != nil {
		t.Fatal(err)
	}
	if e, err := g.Journal(query, nil, 10); err != nil || len(e) != 0 {
		t.Errorf("Journal: %+v %v", e, err)
	}
	source := bulk(t, g.Service, []Write{{Summary: "Renewals", Body: "See examplename.net."}})[0]
	_, candidates, _, err := g.LinkJobRecord(source, LinkJobBounds{BodyBytes: 4096, SummaryBytes: 4096, Candidates: 10, CandidateLinks: 10})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprintf("%+v", candidates), said) {
		t.Errorf("the link job proposes a main-part match: %+v", candidates)
	}
	saveAttachment(t, g.Service, "main-part-1", AttachmentWrite{Scope: &orchard, Name: str("hosts.md"), MediaType: str("text/markdown"), Content: []byte("Examplename is live.")}, extracted("Examplename is live."))
	if hits, err := g.SearchAttachments(query, nil, 10); err != nil || len(hits) != 0 {
		t.Errorf("SearchAttachments: %+v %v", hits, err)
	}
	capture(t, g.Service, "main-part-2", fetchedPage("https://example.com/hosts", "<p>Examplename is live</p>", "Examplename is live"))
	if hits, err := g.SearchChaincodes(query, 10); err != nil || len(hits) != 0 {
		t.Errorf("SearchChaincodes: %+v %v", hits, err)
	}
	// The controls: each of them holds the bare word.
	a, err := g.SearchAttachments("examplename", nil, 10)
	c, err2 := g.SearchChaincodes("examplename", 10)
	e, err3 := g.Journal("examplename", nil, 10)
	if err != nil || err2 != nil || err3 != nil || len(a) != 1 || len(c) != 1 || len(e) != 1 {
		t.Errorf("the bare word: %+v %+v %+v (%v %v %v)", a, c, e, err, err2, err3)
	}
}

// The rule in every random case: a record that holds a whole name from the
// query, and that today's compile shows, is shown no lower and no shorter.
func TestCompileWholeNamePlacesNeverMove(t *testing.T) {
	if raceEnabled {
		t.Skip("single-goroutine; bin/ci's plain step runs it")
	}
	rng := rand.New(rand.NewPCG(473, 1))
	checked, joined, same := 0, 0, 0
	for range 4 {
		g := newGraph(t)
		scopes := nameWorld(t, rng, g.Service)
		records, err := g.RecallableRecordsAll()
		if err != nil {
			t.Fatal(err)
		}
		for range 60 {
			budget := 2048 + rng.IntN(10000)
			in := CompileInput{Query: nameQuery(rng), BudgetBytes: &budget}
			if rng.IntN(2) == 0 {
				in.Scope = &scopes[rng.IntN(len(scopes))]
			}
			today := todayCompile(t, g.Service, in)
			text := compileText(t, g.Service, in)
			mq, ok := withMainParts(in.Query)
			if !ok {
				if text != today.text {
					t.Fatalf("%q has no main part and changed", in.Query)
				}
				continue
			}
			if text == today.text {
				same++
			} else {
				joined++
			}
			got, full := compileShown(text)
			for i, id := range today.shown {
				if !slices.ContainsFunc(mq.names, g.store.reads.index(records[id]).holds) {
					continue
				}
				checked++
				if now := slices.Index(got, id); now < 0 || now > i || i < today.full && now >= full {
					t.Fatalf("%q (scope %v, budget %d): whole-name record moved from %d to %d (%d and %d full)", in.Query, in.Scope, budget, i, now, today.full, full)
				}
			}
		}
	}
	t.Logf("%d places checked; %d answers joined, %d as today", checked, joined, same)
	if checked < 200 || joined < 100 {
		t.Fatalf("too few cases: %d places, %d joined", checked, joined)
	}
}

var worldNames = []string{"alderbyte", "brindlecot", "cloverhex", "main", "readme", "duskmere"}
var worldEndings = []string{"net", "com", "dev", "go", "md"}
var worldWords = []string{"kettle", "ladder", "renewal", "copper", "is", "the", "plan", "gate", "hose", "for", "shed", "rota"}

// nameWorld is a random signet of records holding names whole, their main
// parts, or neither, with links.
func nameWorld(t testing.TB, rng *rand.Rand, s *Service) []Scope {
	t.Helper()
	scopes := []Scope{{Kind: "project", ID: "orchard"}, {Kind: "project", ID: "shed"}, {Kind: "project", ID: "main"}}
	for _, sc := range scopes {
		nameBounty(t, s, sc)
	}
	var writes []Write
	for range 150 {
		text := func(n int) string {
			out := make([]string, n)
			for i := range out {
				out[i] = worldWords[rng.IntN(len(worldWords))]
				switch rng.IntN(12) {
				case 0:
					out[i] = worldNames[rng.IntN(len(worldNames))]
				case 1:
					if rng.IntN(3) == 0 {
						out[i] = worldNames[rng.IntN(len(worldNames))] + "." + worldEndings[rng.IntN(len(worldEndings))]
					}
				}
			}
			return strings.Join(out, " ")
		}
		w := Write{Kind: []string{"fact", "decision"}[rng.IntN(2)], Summary: text(4), Body: text(3 + rng.IntN(60))}
		if k := rng.IntN(5); k < len(scopes) {
			w.Scope = &scopes[k]
		}
		writes = append(writes, w)
	}
	ids := bulk(t, s, writes)
	for range 60 {
		a, b := ids[rng.IntN(len(ids))], ids[rng.IntN(len(ids))]
		if a != b {
			s.Link(LinkAdd{From: a, To: b, Type: "see-also"})
		}
	}
	return scopes
}

// nameQuery is 1 to 3 dotted names, sometimes beside common words.
func nameQuery(rng *rand.Rand) string {
	var out []string
	for range 1 + rng.IntN(3) {
		out = append(out, worldNames[rng.IntN(len(worldNames))]+"."+worldEndings[rng.IntN(len(worldEndings))])
		for range rng.IntN(4) {
			out = append(out, worldWords[rng.IntN(len(worldWords))])
		}
	}
	if rng.IntN(10) == 0 {
		return "copper kettle"
	}
	return strings.Join(out, " ")
}

// With no scope, only the records of the best 50 pieces seed a compile,
// however few they are: one record's 50 conflicting heads leave the others
// to the backfill.
func TestCompileSeedsOnlyFromTheBestPieces(t *testing.T) {
	g := newGraph(t)
	contested := bulk(t, g.Service, []Write{{Summary: "Kettle", Body: "Kettle."}})[0]
	bulk(t, g.Service, repeated(10, Write{Summary: "Shelf", Body: longNote("the kettle", 60)}))
	records, err := g.RecallableRecordsAll()
	if err != nil {
		t.Fatal(err)
	}
	first := records[contested]
	for range 50 {
		fork(t, g.Service, first, "Kettle")
	}
	if err := g.store.withGraph(func(st compileState) error {
		ranked, seeds, err := g.queryRanking(st, CompileInput{Query: "kettle"}, nil)
		if len(ranked) != 11 || ranked[0] != contested || seeds != 1 {
			t.Errorf("%d records, %d seeds, want 11 and 1", len(ranked), seeds)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
