package memory

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

func str(s string) *string { return &s }

var orchard = Scope{Kind: "project", ID: "orchard"}

func savePuck(t *testing.T, s *Service, key string, in PuckWrite) PuckReceipt {
	t.Helper()
	r, err := s.Typed().SavePuckIdempotent(key, in)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return r
}

// indexExact checks the search index equals one rebuilt from history.
func indexExact(t *testing.T, s *Service) {
	t.Helper()
	if diffs, err := searchindex.Check(bg, s.store.db.db.Reader()); err != nil || len(diffs) != 0 {
		t.Fatalf("index differs from history: %v %v", diffs, err)
	}
}

// A puck is created with blocks in order, every save takes the puck's next
// sequence number, and get shows live blocks in page order.
func TestPuckCreateChangeAndRead(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	rec, err := s.Typed().Remember(Write{Kind: "decision", Summary: "Prune in late winter", Body: "Before bud break.", Basis: "user-direction", Reason: "test", Scope: &orchard})
	if err != nil {
		t.Fatal(err)
	}
	r := savePuck(t, s, "puck-create-0001", PuckWrite{Scope: &orchard, Title: str("Pruning plan"), Blocks: []BlockWrite{
		{Type: "html", HTML: str("<h2>Plan</h2><p>Prune the quince first.</p>")},
		{Type: "record", RecordID: &rec.RecordID},
		{Type: "html", HTML: str("<p>Last</p>")},
	}})
	if !strings.HasPrefix(r.PuckID, "puck-") || r.Seq != 1 || len(r.Blocks) != 3 {
		t.Fatalf("receipt: %+v", r)
	}
	p, err := s.Puck(r.PuckID)
	if err != nil {
		t.Fatal(err)
	}
	if p.Title != "Pruning plan" || p.Scope != orchard || p.Seq != 1 || len(p.Blocks) != 3 ||
		p.Blocks[0].Type != "html" || p.Blocks[1].Type != "record" || p.Blocks[2].Type != "html" {
		t.Fatalf("puck: %+v", p)
	}
	for _, b := range p.Blocks {
		if b.Seq != 1 || !strings.HasPrefix(b.BlockID, "blk-") || !strings.HasPrefix(b.VersionID, "bv-") {
			t.Fatalf("block: %+v", b)
		}
	}
	html, last := p.Blocks[0], p.Blocks[2]
	// Change the html block, move the last block first, add a block after
	// the html: one save, one sequence number.
	r2 := savePuck(t, s, "puck-change-0001", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{
		{BlockID: html.BlockID, BaseVersion: html.VersionID, HTML: str("<p>Prune the pear first.</p>")},
		{BlockID: last.BlockID, BaseVersion: last.VersionID, After: str("")},
		{Type: "html", HTML: str("<p>Then the apples.</p>"), After: &html.BlockID},
	}})
	if r2.Seq != 2 {
		t.Fatalf("second save's seq: %d", r2.Seq)
	}
	p, _ = s.Puck(r.PuckID)
	var order []string
	for _, b := range p.Blocks {
		order = append(order, b.Type)
	}
	if strings.Join(order, ",") != "html,html,html,record" || *p.Blocks[0].HTML != "<p>Last</p>" || *p.Blocks[1].HTML != "<p>Prune the pear first.</p>" || p.Seq != 2 {
		t.Fatalf("after the change: %v %+v", order, p)
	}
	// A stale base version is item.stale with the current block.
	_, err = s.Typed().SavePuckIdempotent("puck-stale-00001", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{BlockID: html.BlockID, BaseVersion: html.VersionID, HTML: str("<p>x</p>")}}})
	var stale *StaleBlockError
	if !errors.As(err, &stale) || !errors.Is(err, ErrItemStale) || stale.Current.VersionID != p.Blocks[1].VersionID || *stale.Current.HTML != "<p>Prune the pear first.</p>" {
		t.Fatalf("stale: %v", err)
	}
	// Remove a block: it leaves the page, its history stays.
	cur := p.Blocks[2]
	savePuck(t, s, "puck-remove-0001", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{BlockID: cur.BlockID, BaseVersion: cur.VersionID, Remove: true}}})
	p, _ = s.Puck(r.PuckID)
	if len(p.Blocks) != 3 || p.Seq != 3 {
		t.Fatalf("after removing: %+v", p)
	}
	var versions int
	if err := s.store.db.db.Reader().QueryRow("SELECT count(*) FROM block_versions WHERE block_id = ?", cur.BlockID).Scan(&versions); err != nil || versions != 2 {
		t.Fatalf("a removed block's history: %d %v", versions, err)
	}
	// Title and archive state are versions of the puck.
	savePuck(t, s, "puck-retitle-001", PuckWrite{PuckID: r.PuckID, Title: str("Pruning, revised"), Archived: new(bool)})
	p, _ = s.Puck(r.PuckID)
	if p.Title != "Pruning, revised" || p.Seq != 4 {
		t.Fatalf("retitle: %+v", p)
	}
	indexExact(t, s)
}

// Idempotent retry, request conflicts and the refusals.
func TestPuckSaveRules(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	in := PuckWrite{Scope: &orchard, Title: str("Notes"), Blocks: []BlockWrite{{Type: "html", HTML: str("<p>a</p>"), Sanitized: []Removal{{What: "script", Count: 1}}}}}
	first := savePuck(t, s, "puck-retry-00001", in)
	again := savePuck(t, s, "puck-retry-00001", in)
	if fmt.Sprint(first) != fmt.Sprint(again) || len(again.Blocks[0].Sanitized) != 1 {
		t.Fatalf("a retry didn't return the first receipt: %+v %+v", first, again)
	}
	var n int
	s.store.db.db.Reader().QueryRow("SELECT count(*) FROM pucks").Scan(&n)
	if n != 1 {
		t.Fatalf("a retry made another puck: %d", n)
	}
	other := in
	other.Title = str("Other notes")
	if _, err := s.Typed().SavePuckIdempotent("puck-retry-00001", other); !errors.Is(err, ErrRequestMismatch) {
		t.Fatalf("changed input under one key: %v", err)
	}
	p, _ := s.Puck(first.PuckID)
	blk := p.Blocks[0]
	refused := map[string]PuckWrite{
		"no scope":           {Title: str("x")},
		"signet scope":       {Scope: &Scope{Kind: "signet", ID: s.ID()}, Title: str("x")},
		"no title":           {Scope: &orchard},
		"long title":         {Scope: &orchard, Title: str(strings.Repeat("t", MaxPuckTitleBytes+1))},
		"blank title":        {Scope: &orchard, Title: str("  ")},
		"unknown type":       {Scope: &orchard, Title: str("x"), Blocks: []BlockWrite{{Type: "iframe"}}},
		"html without html":  {Scope: &orchard, Title: str("x"), Blocks: []BlockWrite{{Type: "html"}}},
		"empty html":         {Scope: &orchard, Title: str("x"), Blocks: []BlockWrite{{Type: "html", HTML: str(" ")}}},
		"record without id":  {Scope: &orchard, Title: str("x"), Blocks: []BlockWrite{{Type: "record"}}},
		"unknown record":     {Scope: &orchard, Title: str("x"), Blocks: []BlockWrite{{Type: "record", RecordID: str("rec-none")}}},
		"todos block":        {Scope: &orchard, Title: str("x"), Blocks: []BlockWrite{{Type: "todos"}}},
		"html over limit":    {Scope: &orchard, Title: str("x"), Blocks: []BlockWrite{{Type: "html", HTML: str(strings.Repeat("a", MaxBlockHTMLBytes+1))}}},
		"scope on change":    {PuckID: first.PuckID, Scope: &orchard},
		"unknown puck":       {PuckID: "puck-01jdq5x8k2m4n6p8r0s2t4v6w8", Title: str("x")},
		"nothing changes":    {PuckID: first.PuckID, Title: str("Notes")},
		"no base version":    {PuckID: first.PuckID, Blocks: []BlockWrite{{BlockID: blk.BlockID, HTML: str("<p>b</p>")}}},
		"type change":        {PuckID: first.PuckID, Blocks: []BlockWrite{{BlockID: blk.BlockID, BaseVersion: blk.VersionID, Type: "record"}}},
		"same content":       {PuckID: first.PuckID, Blocks: []BlockWrite{{BlockID: blk.BlockID, BaseVersion: blk.VersionID, HTML: str("<p>a</p>")}}},
		"block twice":        {PuckID: first.PuckID, Blocks: []BlockWrite{{BlockID: blk.BlockID, BaseVersion: blk.VersionID, HTML: str("<p>b</p>")}, {BlockID: blk.BlockID, BaseVersion: blk.VersionID, Remove: true}}},
		"after unknown":      {PuckID: first.PuckID, Blocks: []BlockWrite{{Type: "html", HTML: str("<p>x</p>"), After: str("blk-none")}}},
		"remove a new block": {PuckID: first.PuckID, Blocks: []BlockWrite{{Type: "html", HTML: str("<p>x</p>"), Remove: true}}},
		"too many changes":   {PuckID: first.PuckID, Blocks: make([]BlockWrite, MaxBlocksPerSave+1)},
	}
	names := make([]string, 0, len(refused))
	for name := range refused {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		if _, err := s.Typed().SavePuckIdempotent(fmt.Sprintf("puck-refused-%04d", i), refused[name]); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: want invalid input, got %v", name, err)
		}
	}
	// Nothing a refusal touched was kept.
	p2, _ := s.Puck(first.PuckID)
	if p2.Seq != 1 || len(p2.Blocks) != 1 {
		t.Fatalf("a refused save changed the puck: %+v", p2)
	}
	s.store.db.db.Reader().QueryRow("SELECT count(*) FROM pucks").Scan(&n)
	if n != 1 {
		t.Fatalf("a refused create left a puck: %d", n)
	}
}

// A puck holds at most MaxPuckBlocks live blocks.
func TestPuckBlockLimit(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	r := savePuck(t, s, "puck-limit-00000", PuckWrite{Scope: &orchard, Title: str("Many")})
	for i := 0; i < MaxPuckBlocks/MaxBlocksPerSave; i++ {
		blocks := make([]BlockWrite, MaxBlocksPerSave)
		for j := range blocks {
			blocks[j] = BlockWrite{Type: "html", HTML: str("<p>x</p>")}
		}
		savePuck(t, s, fmt.Sprintf("puck-limit-%05d", i+1), PuckWrite{PuckID: r.PuckID, Blocks: blocks})
	}
	if _, err := s.Typed().SavePuckIdempotent("puck-limit-over1", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{Type: "html", HTML: str("<p>x</p>")}}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("block %d: %v", MaxPuckBlocks+1, err)
	}
}

// Positions keep any order sortable: always room between two, and many
// inserts at one spot stay ordered.
func TestBetween(t *testing.T) {
	cases := [][2]string{{"", ""}, {"", "i"}, {"i", ""}, {"i", "j"}, {"i", "i1"}, {"az", "b"}, {"zz", ""}, {"", "01"}, {"i", "i01"}}
	for _, c := range cases {
		got := between(c[0], c[1])
		if !(got > c[0]) || c[1] != "" && !(got < c[1]) || strings.HasSuffix(got, "0") {
			t.Fatalf("between(%q, %q) = %q", c[0], c[1], got)
		}
	}
	lo, hi := "i", "j"
	for range 200 {
		mid := between(lo, hi)
		if !(mid > lo && mid < hi) {
			t.Fatalf("between(%q, %q) = %q", lo, hi, mid)
		}
		hi = mid
	}
}

// Puck text is searchable as class puck while the block is live and the
// puck isn't archived; the index always equals one rebuilt from history.
func TestPuckTextInSearch(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	r := savePuck(t, s, "puck-search-0001", PuckWrite{Scope: &orchard, Title: str("Irrigation"), Blocks: []BlockWrite{
		{Type: "html", HTML: str("<p>The drip line runs at dawn for <strong>twenty</strong> minutes.</p><ul><li>quince</li><li>medlar</li></ul>")},
	}})
	find := func(q string, scope *Scope) []PuckHit {
		t.Helper()
		hits, err := s.SearchPucks(q, scope, 10)
		if err != nil {
			t.Fatal(err)
		}
		return hits
	}
	hits := find("medlar dawn", &orchard)
	if len(hits) != 1 || hits[0].PuckID != r.PuckID || hits[0].Title != "Irrigation" || !strings.Contains(hits[0].Text, "drip line runs at dawn for twenty minutes.") {
		t.Fatalf("hits: %+v", hits)
	}
	if strings.Contains(hits[0].Text, "<") {
		t.Fatalf("markup in the indexed text: %q", hits[0].Text)
	}
	if len(find("medlar", nil)) != 1 || len(find("medlar", &Scope{Kind: "project", ID: "elsewhere"})) != 0 {
		t.Fatal("scope filter")
	}
	// Puck text is found by keyword only: it isn't queued for vectors,
	// which would crowd records out of meaning search.
	var queued int
	s.store.db.db.Reader().QueryRow("SELECT count(*) FROM embed_queue WHERE item_id LIKE 'blk-%'").Scan(&queued)
	if queued != 0 {
		t.Fatalf("%d puck pieces queued for embedding", queued)
	}
	indexExact(t, s)
	// A retitle reindexes; archiving takes the text out; unarchiving brings
	// it back.
	savePuck(t, s, "puck-search-0002", PuckWrite{PuckID: r.PuckID, Title: str("Watering")})
	if hits := find("medlar", nil); len(hits) != 1 || hits[0].Title != "Watering" {
		t.Fatalf("after retitle: %+v", hits)
	}
	yes, no := true, false
	savePuck(t, s, "puck-search-0003", PuckWrite{PuckID: r.PuckID, Archived: &yes})
	if len(find("medlar", nil)) != 0 {
		t.Fatal("an archived puck's text is searchable")
	}
	indexExact(t, s)
	savePuck(t, s, "puck-search-0004", PuckWrite{PuckID: r.PuckID, Archived: &no})
	p, _ := s.Puck(r.PuckID)
	savePuck(t, s, "puck-search-0005", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{BlockID: p.Blocks[0].BlockID, BaseVersion: p.Blocks[0].VersionID, Remove: true}}})
	if len(find("medlar", nil)) != 0 {
		t.Fatal("a removed block's text is searchable")
	}
	indexExact(t, s)
	// A long block splits into pieces, each found.
	long := "<p>" + strings.Repeat("orchard ", 1500) + "</p><p>persimmon</p>"
	savePuck(t, s, "puck-search-0006", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{Type: "html", HTML: &long}}})
	if hits := find("persimmon", nil); len(hits) != 1 {
		t.Fatalf("long block: %+v", hits)
	}
	var pieces int
	s.store.db.db.Reader().QueryRow("SELECT count(*) FROM search_items WHERE class = 'puck'").Scan(&pieces)
	if pieces < 3 {
		t.Fatalf("a 12 KB block made %d pieces", pieces)
	}
	indexExact(t, s)
	// A rebuild from history makes the same index.
	if err := s.store.db.db.Transact(bg, func(tx *signetdb.Tx) error { return searchindex.Rebuild(bg, tx) }); err != nil {
		t.Fatal(err)
	}
	if len(find("persimmon", nil)) != 1 {
		t.Fatal("rebuild lost puck text")
	}
	indexExact(t, s)
}

// memory_save's puck links a takeaway to the puck (and block) it came
// from; get on the puck lists it. A bad link saves nothing.
func TestTakeawaysLinkBack(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	r := savePuck(t, s, "puck-takeaway-01", PuckWrite{Scope: &orchard, Title: str("Session"), Blocks: []BlockWrite{{Type: "html", HTML: str("<p>Notes</p>")}}})
	block := r.Blocks[0].BlockID
	w := Write{Kind: "decision", Summary: "Net the cherries", Body: "Before they colour.", Basis: "user-direction", Reason: "test", Scope: &orchard,
		Puck: &PuckLink{PuckID: r.PuckID, BlockID: block}}
	rev, err := s.Typed().RememberIdempotent("takeaway-000001", w)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := s.Puck(r.PuckID)
	if len(p.Takeaways) != 1 || p.Takeaways[0].RevisionID != rev.ID || p.Takeaways[0].RecordID != rev.RecordID || p.Takeaways[0].BlockID != block {
		t.Fatalf("takeaways: %+v", p.Takeaways)
	}
	// The puck joins the digest: the same key with another puck conflicts,
	// and the same key without one is a different request too.
	w2 := w
	w2.Puck = &PuckLink{PuckID: r.PuckID}
	if _, err := s.Typed().RememberIdempotent("takeaway-000001", w2); !errors.Is(err, ErrRequestMismatch) {
		t.Fatalf("another puck under one key: %v", err)
	}
	for name, link := range map[string]PuckLink{"unknown puck": {PuckID: "puck-01jdq5x8k2m4n6p8r0s2t4v6w8"}, "foreign block": {PuckID: r.PuckID, BlockID: "blk-none"}} {
		w3 := w
		w3.Summary, w3.Puck = "Another "+name, &link
		if _, err := s.Typed().RememberIdempotent("takeaway-"+strings.ReplaceAll(name, " ", "-")+"-x", w3); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var revisions int
	s.store.db.db.Reader().QueryRow("SELECT count(*) FROM revisions").Scan(&revisions)
	if revisions != 1 {
		t.Fatalf("a refused takeaway saved a revision: %d", revisions)
	}
}

// A bounty lists its unarchived pucks, most recently changed first.
func TestBountyPucks(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard, Scope{Kind: "project", ID: "elsewhere"})
	a := savePuck(t, s, "puck-bounty-0001", PuckWrite{Scope: &orchard, Title: str("A")})
	b := savePuck(t, s, "puck-bounty-0002", PuckWrite{Scope: &orchard, Title: str("B")})
	savePuck(t, s, "puck-bounty-0003", PuckWrite{Scope: &Scope{Kind: "project", ID: "elsewhere"}, Title: str("C")})
	yes := true
	savePuck(t, s, "puck-bounty-0004", PuckWrite{PuckID: b.PuckID, Archived: &yes})
	list, err := s.BountyPucks(orchard, 10)
	if err != nil || len(list) != 1 || list[0].PuckID != a.PuckID {
		t.Fatalf("bounty pucks: %+v %v", list, err)
	}
	// Most recently changed first: a block change counts, not only a
	// retitle.
	c := savePuck(t, s, "puck-bounty-0005", PuckWrite{Scope: &orchard, Title: str("C2")})
	savePuck(t, s, "puck-bounty-0006", PuckWrite{PuckID: a.PuckID, Blocks: []BlockWrite{{Type: "html", HTML: str("<p>More</p>")}}})
	if list, _ = s.BountyPucks(orchard, 10); len(list) != 2 || list[0].PuckID != a.PuckID || list[1].PuckID != c.PuckID {
		t.Fatalf("order after a block change: %+v", list)
	}
	// item_ids knows pucks and blocks, and signet check agrees.
	types, err := s.ItemTypes(a.PuckID)
	if err != nil || len(types) != 1 || types[0] != "puck" {
		t.Fatalf("item types: %v %v", types, err)
	}
}

// A puck save's cost doesn't grow with the signet's pucks (#312 PR 3
// review): editing one html block of one puck costs at most 2× as much in
// a signet of 2,000 pucks as in one of 100. Its queries read by indexed
// columns (schema step 3). Single-goroutine, so it runs on a plain build in
// bin/ci's write-scaling step.
func TestPuckSaveCostDoesNotGrowWithSignet(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	sizes := []int{100, 2000}
	services := make([]*Service, len(sizes))
	type target struct{ puck, block, version string }
	targets := make([]target, len(sizes))
	for i, n := range sizes {
		s := scalingService(t).Typed()
		nameBounty(t, s, orchard)
		services[i] = s
		for k := range n {
			r, err := s.SavePuckIdempotent(fmt.Sprintf("seed-puck-%06d", k), PuckWrite{Scope: &orchard, Title: str(fmt.Sprintf("Puck %d", k)), Blocks: []BlockWrite{
				{Type: "html", HTML: str(fmt.Sprintf("<p>Puck %d, block one</p>", k))}, {Type: "html", HTML: str("<p>two</p>")}, {Type: "html", HTML: str("<p>three</p>")}}})
			if err != nil {
				t.Fatal(err)
			}
			if k == n/2 {
				targets[i] = target{r.PuckID, r.Blocks[0].BlockID, r.Blocks[0].VersionID}
			}
		}
	}
	edit := func(i, round int) {
		tg := &targets[i]
		r, err := services[i].SavePuckIdempotent(fmt.Sprintf("edit-%d-%06d", i, round), PuckWrite{PuckID: tg.puck, Blocks: []BlockWrite{
			{BlockID: tg.block, BaseVersion: tg.version, HTML: str(fmt.Sprintf("<p>Edited %d</p>", round))}}})
		if err != nil {
			t.Fatal(err)
		}
		tg.version = r.Blocks[0].VersionID
	}
	for i := range services {
		for k := range 3 {
			edit(i, 1000+k) // warm the cache and connections
		}
	}
	const rounds, per = 9, 5
	each := make([][]time.Duration, len(sizes))
	for r := range rounds {
		// Interleave the sizes so load affects both alike.
		for i := range services {
			start := time.Now()
			for k := range per {
				edit(i, r*per+k)
			}
			each[i] = append(each[i], time.Since(start)/per)
		}
	}
	medians := make([]time.Duration, len(sizes))
	for i, d := range each {
		sort.Slice(d, func(a, b int) bool { return d[a] < d[b] })
		medians[i] = d[len(d)/2]
	}
	ratio := float64(medians[1]) / float64(medians[0])
	t.Logf("a puck save at 2,000 pucks costs %.2f× one at 100 (%s vs %s)", ratio, medians[1], medians[0])
	if ratio > 2 {
		t.Fatalf("a puck save at 2,000 pucks costs %.1f× one at 100 (%s vs %s)", ratio, medians[1], medians[0])
	}
}

// The request digest covers the HTML as sent, not as sanitized (#312 PR 3
// review L2): another input that sanitizes alike under the same key is a
// conflict; the same input replays.
func TestPuckDigestCoversRawHTML(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	save := func(raw string) error {
		clean := "<p>x</p>"
		_, err := s.Typed().SavePuckIdempotent("puck-raw-digest-01", PuckWrite{Scope: &orchard, Title: str("Raw"), Blocks: []BlockWrite{{Type: "html", HTML: &clean, RawHTML: &raw}}})
		return err
	}
	if err := save("<p>x</p><script>a</script>"); err != nil {
		t.Fatal(err)
	}
	if err := save("<p>x</p><script>a</script>"); err != nil {
		t.Fatalf("the same input didn't replay: %v", err)
	}
	if err := save("<p>x</p><script>b</script>"); !errors.Is(err, ErrRequestMismatch) {
		t.Fatalf("another input that sanitizes alike: %v", err)
	}
}
