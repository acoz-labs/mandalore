package memory

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// A synthetic PDF-like text: two pages, headings on the first.
const citedPages = "# Hedges\nLay the hedge   in winter,\nbefore the sap rises.\n## Tools\nA billhook and gloves.\f# Coppice\nCut hazel every seven years."

func removeChaincode(t *testing.T, s *Service, id string) {
	t.Helper()
	err := s.store.withLock(func() error {
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		if err := s.store.db.record(tx, s.author, s.writeTime()); err != nil {
			return err
		}
		// As 3.3's accepted removal did: a removal row, the text deleted and
		// unindexed. 3.4 writes none; signets keep the ones made before.
		if _, err := tx.ExecContext(bg, "INSERT INTO chaincode_removals (chaincode_id, reason, write_id) VALUES (?, 'test', ?)", id, tx.WriteID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(bg, "DELETE FROM chaincode_text WHERE chaincode_id = ?", id); err != nil {
			return err
		}
		return searchindex.IndexChaincode(bg, tx, id)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func ip(n int) *int { return &n }

// insertBookmark stands in for PR 7's import: a bookmark has no snapshot
// and no text.
func insertBookmark(t *testing.T, s *Service, id string) ChaincodeReceipt {
	t.Helper()
	err := s.store.withLock(func() error {
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		if err := s.store.db.record(tx, s.author, s.writeTime()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(bg, "INSERT INTO chaincodes (chaincode_id, kind, title, origin, origin_url, created_write) VALUES (?, 'bookmark', 'Coppicing', 'imported', 'https://example.org/coppice', ?)", id, tx.WriteID); err != nil {
			return err
		}
		_, err = tx.ExecContext(bg, "INSERT INTO chaincode_captures (capture_id, chaincode_id, url, write_id) VALUES (?, ?, 'https://example.org/coppice', ?)", "cap-"+id[4:], id, tx.WriteID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return ChaincodeReceipt{ChaincodeID: id}
}

func citesOf(t *testing.T, s *Service, revision string) []Citation {
	t.Helper()
	all, err := s.RevisionCitations([]string{revision})
	if err != nil {
		t.Fatal(err)
	}
	return all[revision]
}

// Quotes resolve to their exact range, white space aside, within the page
// or section named; refused citations save nothing.
func TestCitationsResolveAndRefuse(t *testing.T) {
	s := sqliteService(t).Typed()
	doc := capture(t, s, "cite-doc-1", fetchedPage("https://example.com/hedges", "<p>hedges</p>", citedPages))
	w := validWrite()
	w.Cites = &[]CiteWrite{
		{ChaincodeID: doc.ChaincodeID, Quote: str("Lay the hedge in winter, before")},
		{ChaincodeID: doc.ChaincodeID, Page: ip(2), Quote: str("seven years")},
		{ChaincodeID: doc.ChaincodeID, Heading: []string{"Hedges", "Tools"}, Quote: str("billhook")},
		{ChaincodeID: doc.ChaincodeID, Range: &[2]int{0, 8}},
		{ChaincodeID: doc.ChaincodeID},
	}
	r, err := s.RememberIdempotent("cite-save-0001", w)
	if err != nil {
		t.Fatal(err)
	}
	got := citesOf(t, s, r.ID)
	runes := []rune(citedPages)
	if len(got) != 5 {
		t.Fatalf("citations %+v", got)
	}
	span := func(c Citation) string { return string(runes[*c.Locator.Start:*c.Locator.End]) }
	if span(got[0]) != "Lay the hedge   in winter,\nbefore" || span(got[1]) != "seven years" || span(got[2]) != "billhook" || span(got[3]) != "# Hedges" {
		t.Fatalf("ranges %q %q %q %q", span(got[0]), span(got[1]), span(got[2]), span(got[3]))
	}
	if got[1].Locator.Page != 2 || !slices.Equal(got[2].Locator.Heading, []string{"Hedges", "Tools"}) || got[4].Locator.Start != nil {
		t.Fatalf("locators %+v", got)
	}
	bookmark := insertBookmark(t, s, "chc-bookmark00000000000000001")
	removed := capture(t, s, "cite-doc-3", fetchedPage("https://example.com/old", "<p>old</p>", "Old advice"))
	removeChaincode(t, s, removed.ChaincodeID)
	for name, c := range map[string]CiteWrite{
		"quote not in the text":     {ChaincodeID: doc.ChaincodeID, Quote: str("in summer")},
		"quote on another page":     {ChaincodeID: doc.ChaincodeID, Page: ip(1), Quote: str("seven years")},
		"quote outside the section": {ChaincodeID: doc.ChaincodeID, Heading: []string{"Hedges", "Tools"}, Quote: str("winter")},
		"no such page":              {ChaincodeID: doc.ChaincodeID, Page: ip(3)},
		"no such section":           {ChaincodeID: doc.ChaincodeID, Heading: []string{"Tools"}},
		"range past the end":        {ChaincodeID: doc.ChaincodeID, Range: &[2]int{0, len(runes) + 1}},
		"empty range":               {ChaincodeID: doc.ChaincodeID, Range: &[2]int{4, 4}},
		"two locators":              {ChaincodeID: doc.ChaincodeID, Page: ip(1), Range: &[2]int{0, 1}},
		"range and quote":           {ChaincodeID: doc.ChaincodeID, Range: &[2]int{0, 8}, Quote: str("# Hedges")},
		"long quote":                {ChaincodeID: doc.ChaincodeID, Quote: str(strings.Repeat("a", MaxQuoteBytes+1))},
		"removed chain code":        {ChaincodeID: removed.ChaincodeID},
		"unknown chain code":        {ChaincodeID: "chc-00000000000000000000000000"},
		"a bookmark with a quote":   {ChaincodeID: bookmark.ChaincodeID, Quote: str("Coppicing")},
		"a bookmark with a locator": {ChaincodeID: bookmark.ChaincodeID, Page: ip(1)},
		"page zero":                 {ChaincodeID: doc.ChaincodeID, Page: ip(0)},
		"a negative page":           {ChaincodeID: doc.ChaincodeID, Page: ip(-3)},
		"a heading path too deep":   {ChaincodeID: doc.ChaincodeID, Heading: []string{"a", "b", "c", "d", "e", "f", "g"}},
		"a heading path too long":   {ChaincodeID: doc.ChaincodeID, Heading: []string{strings.Repeat("h", 1025)}},
	} {
		w := validWrite()
		w.Summary = "Refused " + name
		w.Cites = &[]CiteWrite{c}
		before := written(t, s.store.Root)
		if _, err := s.RememberIdempotent("cite-refused-"+strings.ReplaceAll(name, " ", "-"), w); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: %v", name, err)
		}
		if after := written(t, s.store.Root); !reflect.DeepEqual(before, after) {
			t.Errorf("%s wrote %v", name, after)
		}
	}
	many := make([]CiteWrite, MaxCitesPerWrite+1)
	for i := range many {
		many[i] = CiteWrite{ChaincodeID: doc.ChaincodeID}
	}
	w = validWrite()
	w.Cites = &many
	if _, err := s.RememberIdempotent("cite-too-many-01", w); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("21 citations: %v", err)
	}
	w = validWrite()
	w.Summary = "Cites a bookmark whole"
	w.Cites = &[]CiteWrite{{ChaincodeID: bookmark.ChaincodeID}}
	if _, err := s.RememberIdempotent("cite-bookmark-01", w); err != nil {
		t.Fatalf("a bookmark cited whole: %v", err)
	}
}

// A correction without cites carries its parents' citations, deduplicated,
// dropping a chain code removed since and naming it, a replay included;
// cites: [] clears them; history keeps each version's.
func TestCitationsCarryForward(t *testing.T) {
	s := sqliteService(t).Typed()
	a := capture(t, s, "carry-doc-1", fetchedPage("https://example.com/a", "<p>a</p>", "Prune in late winter."))
	b := capture(t, s, "carry-doc-2", fetchedPage("https://example.com/b", "<p>b</p>", "Never prune in frost."))
	w := validWrite()
	w.Cites = &[]CiteWrite{{ChaincodeID: a.ChaincodeID, Quote: str("late winter")}, {ChaincodeID: b.ChaincodeID}}
	first, err := s.RememberIdempotent("carry-save-00001", w)
	if err != nil {
		t.Fatal(err)
	}
	fix := validWrite()
	fix.Body = "Use synthetic fixtures only."
	fix.RecordID, fix.Supersedes = first.RecordID, []string{first.ID}
	second, err := s.RememberIdempotent("carry-save-00002", fix)
	if err != nil {
		t.Fatal(err)
	}
	if got := citesOf(t, s, second.ID); len(got) != 2 || got[0].ChaincodeID != a.ChaincodeID || *got[0].Quote != "late winter" || got[0].CitationID == citesOf(t, s, first.ID)[0].CitationID {
		t.Fatalf("carried %+v", got)
	}
	removeChaincode(t, s, b.ChaincodeID)
	fix.Body, fix.Supersedes = "Use synthetic fixtures, always.", []string{second.ID}
	third, err := s.RememberIdempotent("carry-save-00003", fix)
	if err != nil {
		t.Fatal(err)
	}
	if got := citesOf(t, s, third.ID); len(got) != 1 || got[0].ChaincodeID != a.ChaincodeID || !slices.Equal(third.DroppedCitations(), []string{b.ChaincodeID}) {
		t.Fatalf("after a removal %+v dropped %v", got, third.DroppedCitations())
	}
	if again, err := s.RememberIdempotent("carry-save-00003", fix); err != nil || again.ID != third.ID || !slices.Equal(again.DroppedCitations(), []string{b.ChaincodeID}) {
		t.Fatalf("replay %+v %v", again.DroppedCitations(), err)
	}
	fix.Body, fix.Supersedes, fix.Cites = "Use synthetic fixtures, cited nowhere.", []string{third.ID}, &[]CiteWrite{}
	fourth, err := s.RememberIdempotent("carry-save-00004", fix)
	if err != nil || len(citesOf(t, s, fourth.ID)) != 0 {
		t.Fatalf("cleared: %v", err)
	}
	// History keeps each version's citations.
	if len(citesOf(t, s, first.ID)) != 2 || len(citesOf(t, s, second.ID)) != 2 || len(citesOf(t, s, third.ID)) != 1 {
		t.Fatal("history lost citations")
	}
}

// Puck blocks cite like revisions: a changed block keeps its citations, a
// cites-only change makes a new version, [] clears, a removal cites
// nothing, and refusals name the block.
func TestBlockCitations(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	m := s.Typed()
	doc := capture(t, m, "block-doc-1", fetchedPage("https://example.com/quince", "<p>q</p>", "Prune the quince after flowering."))
	cites := &[]CiteWrite{{ChaincodeID: doc.ChaincodeID, Quote: str("after flowering")}}
	r := savePuck(t, s, "block-cite-00001", PuckWrite{Scope: &orchard, Title: str("Quince"), Blocks: []BlockWrite{{Type: "board", Cites: cites}}})
	v1 := r.Blocks[0]
	if got, err := m.BlockCitations(v1.VersionID); err != nil || len(got) != 1 || got[0].Locator.Start == nil {
		t.Fatalf("block citations %+v %v", got, err)
	}
	// A board's elements change without a new version: its citations stay.
	raws, checked := agentScene(bel("a", 1, 0, 0, false))
	seq := r.Seq
	savePuck(t, s, "block-cite-00002", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{BlockID: v1.BlockID, BaseSeq: &seq, Elements: raws, Board: checked}}})
	v2 := v1
	if got, _ := m.BlockCitations(v2.VersionID); len(got) != 1 {
		t.Fatalf("after an elements change %+v", got)
	}
	// A second create for the bounty doesn't apply its cites: they would
	// replace citations it never read (#419). Its elements still go in.
	raws, checked = agentScene(bel("b", 1, 0, 0, false))
	blind := savePuck(t, s, "block-cite-blind1", PuckWrite{Scope: &orchard, Title: str("Quince"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked, Cites: &[]CiteWrite{}}}})
	if !blind.Existing || blind.Blocks[0].VersionID != v2.VersionID || !strings.Contains(blind.Note, "cites were not applied") {
		t.Fatalf("a blind create's cites: %+v", blind)
	}
	if got, _ := m.BlockCitations(v2.VersionID); len(got) != 1 {
		t.Fatalf("a blind create dropped citations: %+v", got)
	}
	r.Seq = blind.Seq
	r = savePuck(t, s, "block-cite-00003", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{BlockID: v1.BlockID, BaseVersion: v2.VersionID, Cites: &[]CiteWrite{}}}})
	v3 := r.Blocks[0]
	if got, _ := m.BlockCitations(v3.VersionID); v3.VersionID == v2.VersionID || len(got) != 0 {
		t.Fatalf("a cites-only change %+v %+v", v3, got)
	}
	if _, err := m.SavePuckIdempotent("block-cite-00004", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{BlockID: v1.BlockID, BaseVersion: v3.VersionID, Cites: &[]CiteWrite{{ChaincodeID: doc.ChaincodeID, Quote: str("in spring")}}}}}); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "blocks[0]") {
		t.Fatalf("a quote not in the text: %v", err)
	}
	r = savePuck(t, s, "block-cite-00006", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{BlockID: v1.BlockID, BaseVersion: v3.VersionID, Cites: cites}}})
	if got, _ := m.BlockCitations(r.Blocks[0].VersionID); len(got) != 1 {
		t.Fatalf("cited again %+v", got)
	}
}

// insertCitations adds citations of chain code id to revision rev
// directly, as an import or a damaged file could: locators as given.
func insertCitations(t *testing.T, s *Service, rev, id string, locators []string, quotes []*string) {
	t.Helper()
	err := s.store.withLock(func() error {
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		if err := s.store.db.record(tx, s.author, s.writeTime()); err != nil {
			return err
		}
		for i, l := range locators {
			if _, err := tx.ExecContext(bg, "INSERT INTO citations (citation_id, chaincode_id, revision_id, locator, quote, write_id) VALUES (?, ?, ?, ?, ?, ?)",
				fmt.Sprintf("cit-test%022d", i), id, rev, l, textPtr(quotes[i]), tx.WriteID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The database check finds a citation whose range or quote no longer
// matches its chain code's text.
func TestCheckDBFindsBrokenCitations(t *testing.T) {
	s := sqliteService(t).Typed()
	doc := capture(t, s, "check-doc-1", fetchedPage("https://example.com/c", "<p>c</p>", "Graft in early spring."))
	r, err := s.RememberIdempotent("check-save-00001", validWrite())
	if err != nil {
		t.Fatal(err)
	}
	if check, err := CheckDB(s.Root()); err != nil || !check.OK() {
		t.Fatalf("clean: %+v %v", check, err)
	}
	insertCitations(t, s, r.ID, doc.ChaincodeID,
		[]string{`{"start":0,"end":99}`, `{"start":0,"end":5}`, `{}`, `not json`},
		[]*string{nil, str("Prune"), str("Graft"), nil})
	check, err := CheckDB(s.Root())
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(check.Items, "\n")
	for _, want := range []string{"range is outside", "quote doesn't match", "a quote and no range", "unreadable locator"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %v", want, check.Items)
		}
	}
}

// The citation check reads each text once: a thousand citations into one
// 2 MiB text cost about what ten do.
func TestCitationCheckReadsEachTextOnce(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	measure := func(n int) time.Duration {
		s := sqliteService(t).Typed()
		text := strings.Repeat("Lay the hedge in winter. ", 2<<20/25)
		doc := capture(t, s, "pass-doc-1", fetchedPage("https://example.com/p", "<p>p</p>", text))
		r, err := s.RememberIdempotent("pass-save-00001", validWrite())
		if err != nil {
			t.Fatal(err)
		}
		locators, quotes := make([]string, n), make([]*string, n)
		for i := range n {
			at := i * 25 % (len(text) - 25)
			locators[i], quotes[i] = fmt.Sprintf(`{"start":%d,"end":%d}`, at, at+4), str(text[at:at+4])
		}
		insertCitations(t, s, r.ID, doc.ChaincodeID, locators, quotes)
		best := time.Duration(1 << 62)
		for range 3 {
			start := time.Now()
			if check, err := CheckDB(s.Root()); err != nil || !check.OK() {
				t.Fatalf("%+v %v", check.Items, err)
			}
			best = min(best, time.Since(start))
		}
		return best
	}
	few, many := measure(10), measure(1000)
	t.Logf("CheckDB: 10 citations %v, 1,000 citations %v, into one 2 MiB text", few, many)
	if many > 3*few {
		t.Fatalf("1,000 citations took %v against %v for 10", many, few)
	}
}

// A save with cites, a correction carrying them, and a block change with
// cites cost at most 2× as much in a signet of 2,000 chain codes and their
// citations as in one of 100.
func TestCitedSaveCostDoesNotGrowWithSignet(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	sizes := []int{100, 2000}
	services := make([]*Service, len(sizes))
	docs := make([][]string, len(sizes))
	pucks := make([]PuckReceipt, len(sizes))
	for i, n := range sizes {
		s := scalingService(t).Typed()
		nameBounty(t, s, orchard)
		services[i] = s
		seedRecords(t, s, n/10)
		seedItems(t, s, n/10)
		for k := 0; k < n; k++ {
			c := capture(t, s, fmt.Sprintf("seed-cap-%06d", k), fetchedPage(fmt.Sprintf("https://example.com/seed/%d", k), fmt.Sprintf("<p>seed %d</p>", k), fmt.Sprintf("Seed text %d about hedges.", k)))
			docs[i] = append(docs[i], c.ChaincodeID)
		}
		for k := 0; k < n; k += 10 {
			w := validWrite()
			w.Summary = fmt.Sprintf("Seed citing %d", k)
			cites := []CiteWrite{}
			for _, id := range docs[i][k : k+10] {
				cites = append(cites, CiteWrite{ChaincodeID: id, Quote: str("about hedges")})
			}
			w.Cites = &cites
			if _, err := s.RememberIdempotent(fmt.Sprintf("seed-cite-%06d", k), w); err != nil {
				t.Fatal(err)
			}
		}
		pucks[i] = savePuck(t, s, "seed-puck-000001", PuckWrite{Scope: &orchard, Title: str("Hedges")})
	}
	round := func(i, r int) {
		s := services[i]
		cites := &[]CiteWrite{{ChaincodeID: docs[i][r%len(docs[i])], Quote: str("about hedges")}, {ChaincodeID: docs[i][(r*7)%len(docs[i])]}}
		w := validWrite()
		w.Summary, w.Cites = fmt.Sprintf("Cited %d", r), cites
		first, err := s.RememberIdempotent(fmt.Sprintf("cost-save-%d-%06d", i, r), w)
		if err != nil {
			t.Fatal(err)
		}
		w.Cites, w.RecordID, w.Supersedes, w.Body = nil, first.RecordID, []string{first.ID}, "Corrected."
		if _, err := s.RememberIdempotent(fmt.Sprintf("cost-fix-%d-%06d", i, r), w); err != nil {
			t.Fatal(err)
		}
		b := pucks[i].Blocks[0]
		// Alternate between the two citation lists, so each round makes a
		// new version.
		blockCites := cites
		if r%2 == 1 {
			blockCites = &[]CiteWrite{}
		}
		pucks[i] = savePuck(t, s, fmt.Sprintf("cost-block-%d-%06d", i, r), PuckWrite{PuckID: pucks[i].PuckID, Blocks: []BlockWrite{{BlockID: b.BlockID, BaseVersion: b.VersionID, Cites: blockCites}}})
	}
	for i := range services {
		for k := range 3 {
			round(i, 1000+k)
		}
	}
	const rounds, per = 9, 5
	each := make([][]time.Duration, len(sizes))
	for r := range rounds {
		for i := range services {
			start := time.Now()
			for k := range per {
				round(i, r*per+k)
			}
			each[i] = append(each[i], time.Since(start)/per)
		}
	}
	medians := make([]time.Duration, len(sizes))
	for i, d := range each {
		slices.Sort(d)
		medians[i] = d[len(d)/2]
	}
	ratio := float64(medians[1]) / float64(medians[0])
	t.Logf("cited saves at 2,000 chain codes cost %.2f× those at 100 (%s vs %s)", ratio, medians[1], medians[0])
	if ratio > 2 {
		t.Fatalf("cited saves at 2,000 chain codes cost %.1f× those at 100 (%s vs %s)", ratio, medians[1], medians[0])
	}
}

// A record citing 20,000 chain codes (a bookmark import's) is corrected
// without cites in one transaction, every citation carried, within a
// measured bound.
func TestCarryingManyCitations(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	s := sqliteService(t).Typed()
	r, err := s.RememberIdempotent("many-save-000001", validWrite())
	if err != nil {
		t.Fatal(err)
	}
	const n = 20000
	err = s.store.withLock(func() error {
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		if err := s.store.db.record(tx, s.author, s.writeTime()); err != nil {
			return err
		}
		for k := range n {
			id := fmt.Sprintf("chc-many%022d", k)
			url := fmt.Sprintf("https://example.org/b/%d", k)
			for _, q := range []struct {
				query string
				args  []any
			}{
				{"INSERT INTO chaincodes (chaincode_id, kind, title, origin, origin_url, created_write) VALUES (?, 'bookmark', 'Bookmark', 'imported', ?, ?)", []any{id, url, tx.WriteID}},
				{"INSERT INTO chaincode_captures (capture_id, chaincode_id, url, write_id) VALUES (?, ?, ?, ?)", []any{fmt.Sprintf("cap-many%022d", k), id, url, tx.WriteID}},
				{"INSERT INTO citations (citation_id, chaincode_id, revision_id, locator, write_id) VALUES (?, ?, ?, '{}', ?)", []any{fmt.Sprintf("cit-many%022d", k), id, r.ID, tx.WriteID}},
			} {
				if _, err := tx.ExecContext(bg, q.query, q.args...); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fix := validWrite()
	fix.Body, fix.RecordID, fix.Supersedes = "Corrected.", r.RecordID, []string{r.ID}
	start := time.Now()
	next, err := s.RememberIdempotent("many-save-000002", fix)
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("a correction carrying %d citations took %v", n, took)
	if got := citesOf(t, s, next.ID); len(got) != n {
		t.Fatalf("carried %d of %d", len(got), n)
	}
	if took > 10*time.Second {
		t.Fatalf("a correction carrying %d citations took %v, over 10 s", n, took)
	}
}

// The same chain code and locator cited twice is stored once; a range or
// quote on a chain code that never had text is found by the check.
func TestCitationsDeduplicateAndCheckTextless(t *testing.T) {
	s := sqliteService(t).Typed()
	doc := capture(t, s, "dedup-doc-1", fetchedPage("https://example.com/d", "<p>d</p>", "Stake young trees loosely."))
	w := validWrite()
	w.Cites = &[]CiteWrite{{ChaincodeID: doc.ChaincodeID, Quote: str("loosely")}, {ChaincodeID: doc.ChaincodeID, Quote: str("loosely")}, {ChaincodeID: doc.ChaincodeID}}
	r, err := s.RememberIdempotent("dedup-save-00001", w)
	if err != nil {
		t.Fatal(err)
	}
	if got := citesOf(t, s, r.ID); len(got) != 2 {
		t.Fatalf("stored %+v", got)
	}
	bookmark := insertBookmark(t, s, "chc-bookmark00000000000000002")
	insertCitations(t, s, r.ID, bookmark.ChaincodeID, []string{`{"start":0,"end":3}`}, []*string{nil})
	check, err := CheckDB(s.Root())
	if err != nil || !strings.Contains(strings.Join(check.Items, "\n"), "never had text") {
		t.Fatalf("%+v %v", check.Items, err)
	}
}

// Twenty quotes into one 2 MiB text normalize it once: the save costs
// about what one quote does, not twenty times as much.
func TestManyQuotesIntoOneLargeText(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	s := sqliteService(t).Typed()
	text := strings.Repeat("Lay the hedge in winter.  ", 2<<20/26) + "the last line"
	doc := capture(t, s, "large-doc-1", fetchedPage("https://example.com/l", "<p>l</p>", text))
	save := func(key string, n int) time.Duration {
		cites := make([]CiteWrite, n)
		for i := range cites {
			cites[i] = CiteWrite{ChaincodeID: doc.ChaincodeID, Quote: str("the last line")}
		}
		w := validWrite()
		w.Summary, w.Cites = key, &cites
		start := time.Now()
		if _, err := s.RememberIdempotent(key, w); err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	save("large-warm-00001", 1)
	one, twenty := save("large-one-000001", 1), save("large-twenty-0001", 20)
	t.Logf("one quote %v, twenty %v, into a 2 MiB text", one, twenty)
	if twenty > 3*one {
		t.Fatalf("twenty quotes took %v against %v for one", twenty, one)
	}
}

func pdfDoc(t *testing.T, s *Service, key, text string) string {
	t.Helper()
	w := fetchedPage("https://example.com/"+key+".pdf", "%PDF-1.7 "+key, text)
	w.Kind, w.MediaType = "pdf", "application/pdf"
	return capture(t, s, key, w).ChaincodeID
}

// A PDF's pages are its form feeds plus one: page 1 of a one-page PDF
// exists, as does a last page and a PDF's empty page; past the end, and
// any page of text without pages, doesn't (#342 review M1).
func TestCitationPages(t *testing.T) {
	s := sqliteService(t).Typed()
	one := pdfDoc(t, s, "pdf-one", "Graft in spring.")
	three := pdfDoc(t, s, "pdf-three", "First page.\fSecond page.\fThird page.")
	empty := pdfDoc(t, s, "pdf-empty", "")
	html := capture(t, s, "page-html", fetchedPage("https://example.com/html", "<p>h</p>", "No pages here.")).ChaincodeID
	i := 0
	cite := func(c CiteWrite) error {
		i++
		w := validWrite()
		w.Summary, w.Cites = fmt.Sprintf("Page row %d", i), &[]CiteWrite{c}
		_, err := s.RememberIdempotent(fmt.Sprintf("page-row-%08d", i), w)
		return err
	}
	for name, c := range map[string]CiteWrite{
		"page 1 of a one-page PDF":            {ChaincodeID: one, Page: ip(1)},
		"a quote on page 1 of a one-page PDF": {ChaincodeID: one, Page: ip(1), Quote: str("in spring")},
		"the last page":                       {ChaincodeID: three, Page: ip(3), Quote: str("Third page")},
		"a middle page":                       {ChaincodeID: three, Page: ip(2), Quote: str("Second")},
		"page 1 of a PDF with empty text":     {ChaincodeID: empty, Page: ip(1)},
		"a PDF with empty text, cited whole":  {ChaincodeID: empty},
	} {
		if err := cite(c); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]CiteWrite{
		"page 2 of a one-page PDF":               {ChaincodeID: one, Page: ip(2)},
		"page 4 of a three-page PDF":             {ChaincodeID: three, Page: ip(4)},
		"another page's quote":                   {ChaincodeID: three, Page: ip(3), Quote: str("First")},
		"a quote on a PDF's empty page":          {ChaincodeID: empty, Page: ip(1), Quote: str("spring")},
		"page 2 of a PDF with empty text":        {ChaincodeID: empty, Page: ip(2)},
		"a range in empty text":                  {ChaincodeID: empty, Range: &[2]int{0, 1}},
		"page 1 of text without pages (not PDF)": {ChaincodeID: html, Page: ip(1)},
	} {
		if err := cite(c); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
