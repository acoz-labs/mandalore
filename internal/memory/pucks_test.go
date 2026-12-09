package memory

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/signetdb"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
)

func str(s string) *string { return &s }

var orchard = Scope{Kind: "project", ID: "orchard"}

// freshBounty names a new bounty for a test that needs several canvases:
// a bounty holds one (#419).
func freshBounty(t testing.TB, s *Service, id string) *Scope {
	t.Helper()
	scope := Scope{Kind: "project", ID: id}
	nameBounty(t, s, scope)
	return &scope
}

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

// A puck is created as a canvas: one board block, whatever the create
// sends (#419). Every save takes the puck's next sequence number, and the
// title, archive state and board change in place.
func TestPuckCreateChangeAndRead(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	r := savePuck(t, s, "puck-create-0001", PuckWrite{Scope: &orchard, Title: str("Pruning plan")})
	if !strings.HasPrefix(r.PuckID, "puck-") || r.Seq != 1 || len(r.Blocks) != 1 || r.Existing {
		t.Fatalf("receipt: %+v", r)
	}
	p, err := s.Puck(r.PuckID)
	if err != nil {
		t.Fatal(err)
	}
	if p.Title != "Pruning plan" || p.Scope != orchard || p.Seq != 1 || len(p.Blocks) != 1 || p.Blocks[0].Type != "board" ||
		!strings.HasPrefix(p.Blocks[0].BlockID, "blk-") || !strings.HasPrefix(p.Blocks[0].VersionID, "bv-") {
		t.Fatalf("puck: %+v", p)
	}
	board := p.Blocks[0]
	// The board's elements change with base_seq; the block stays.
	raws, checked := agentScene(bel("a", 1, 0, 0, false))
	base := p.Seq
	r2 := savePuck(t, s, "puck-change-0001", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{BlockID: board.BlockID, BaseSeq: &base, Elements: raws, Board: checked}}})
	if r2.Seq != 2 || r2.Blocks[0].VersionID != board.VersionID || *r2.Blocks[0].ElementsApplied != 1 {
		t.Fatalf("board change: %+v", r2)
	}
	// Cites make a new version of the block; a stale base version is
	// item.stale with the current block.
	cites := []CiteWrite{}
	r3 := savePuck(t, s, "puck-cites-00001", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{BlockID: board.BlockID, BaseVersion: board.VersionID, Cites: &cites}}})
	if r3.Blocks[0].VersionID == board.VersionID {
		t.Fatalf("cites made no version: %+v", r3)
	}
	_, err = s.Typed().SavePuckIdempotent("puck-stale-00001", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{BlockID: board.BlockID, BaseVersion: board.VersionID, Cites: &cites}}})
	var stale *StaleBlockError
	if !errors.As(err, &stale) || !errors.Is(err, ErrItemStale) || stale.Current.VersionID != r3.Blocks[0].VersionID {
		t.Fatalf("stale: %v", err)
	}
	// Title and archive state are versions of the puck.
	savePuck(t, s, "puck-retitle-001", PuckWrite{PuckID: r.PuckID, Title: str("Pruning, revised")})
	p, _ = s.Puck(r.PuckID)
	if p.Title != "Pruning, revised" || p.Seq != 4 || len(p.Blocks) != 1 {
		t.Fatalf("retitle: %+v", p)
	}
	indexExact(t, s)
}

// Idempotent retry, request conflicts and the refusals: html and record
// blocks are gone, a puck keeps exactly one board (#419).
func TestPuckSaveRules(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	in := PuckWrite{Scope: &orchard, Title: str("Notes")}
	first := savePuck(t, s, "puck-retry-00001", in)
	again := savePuck(t, s, "puck-retry-00001", in)
	if fmt.Sprint(first) != fmt.Sprint(again) {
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
	zero := int64(0)
	raws, checked := agentScene(bel("a", 1, 0, 0, false))
	refused := map[string]PuckWrite{
		"no scope":          {Title: str("x")},
		"signet scope":      {Scope: &Scope{Kind: "signet", ID: s.ID()}, Title: str("x")},
		"no title":          {Scope: &orchard},
		"long title":        {Scope: &orchard, Title: str(strings.Repeat("t", MaxPuckTitleBytes+1))},
		"blank title":       {Scope: &orchard, Title: str("  ")},
		"unknown type":      {Scope: &orchard, Title: str("x"), Blocks: []BlockWrite{{Type: "iframe"}}},
		"html block":        {PuckID: first.PuckID, Blocks: []BlockWrite{{Type: "html", HTML: str("<p>x</p>")}}},
		"html on the board": {PuckID: first.PuckID, Blocks: []BlockWrite{{BlockID: blk.BlockID, BaseVersion: blk.VersionID, HTML: str("<p>x</p>")}}},
		"record block":      {PuckID: first.PuckID, Blocks: []BlockWrite{{Type: "record", RecordID: str("rec-none")}}},
		"todos block":       {PuckID: first.PuckID, Blocks: []BlockWrite{{Type: "todos"}}},
		"a second board":    {PuckID: first.PuckID, Blocks: []BlockWrite{{Type: "board"}}},
		"remove the board":  {PuckID: first.PuckID, Blocks: []BlockWrite{{BlockID: blk.BlockID, BaseVersion: blk.VersionID, Remove: true}}},
		"after":             {PuckID: first.PuckID, Blocks: []BlockWrite{{BlockID: blk.BlockID, BaseVersion: blk.VersionID, After: str("")}}},
		"two blocks":        {PuckID: first.PuckID, Blocks: []BlockWrite{{BlockID: blk.BlockID, BaseSeq: &zero, Elements: raws, Board: checked}, {BlockID: blk.BlockID, BaseSeq: &zero, Elements: raws, Board: checked}}},
		"scope on change":   {PuckID: first.PuckID, Scope: &orchard},
		"unknown puck":      {PuckID: "puck-01jdq5x8k2m4n6p8r0s2t4v6w8", Title: str("x")},
		"nothing changes":   {PuckID: first.PuckID, Title: str("Notes")},
		"type change":       {PuckID: first.PuckID, Blocks: []BlockWrite{{BlockID: blk.BlockID, BaseVersion: blk.VersionID, Type: "html"}}},
		"same content":      {PuckID: first.PuckID, Blocks: []BlockWrite{{BlockID: blk.BlockID, BaseVersion: blk.VersionID}}},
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
	if p2.Seq != 1 || len(p2.Blocks) != 1 || p2.Blocks[0].VersionID != blk.VersionID {
		t.Fatalf("a refused save changed the puck: %+v", p2)
	}
	s.store.db.db.Reader().QueryRow("SELECT count(*) FROM pucks").Scan(&n)
	if n != 1 {
		t.Fatalf("a refused create left a puck: %d", n)
	}
}

// A second create for a bounty returns its canvas (ruling 7, review M4):
// existing and a note; the title and archive state stay; elements go in
// as a partial write by an agent that read nothing, so nothing is deleted
// for being left out and a delete of an element it never read is a
// conflict (#419, acceptance 5).
func TestSecondCreateReturnsTheCanvas(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	raws, checked := agentScene(bel("a", 1, 0, 0, false), bel("b", 2, 0, 0, false))
	first := savePuck(t, s, "canvas-first-0001", PuckWrite{Scope: &orchard, Title: str("Orchard"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	board := first.Blocks[0].BlockID
	yes := true
	raws, checked = agentScene(bel("c", 3, 0, 0, false), bel("a", 1, 0, 0, true))
	r := savePuck(t, s, "canvas-second-001", PuckWrite{Scope: &orchard, Title: str("Another title"), Archived: &yes, Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	if !r.Existing || r.PuckID != first.PuckID || len(r.Blocks) != 1 || r.Blocks[0].BlockID != board ||
		!strings.Contains(r.Note, first.PuckID) || !strings.Contains(r.Note, `"Orchard" was kept`) || !strings.Contains(r.Note, "archived was not applied") {
		t.Fatalf("second create: %+v", r)
	}
	if len(r.Blocks[0].Conflicts) != 1 || r.Blocks[0].Conflicts[0].ElementID != "a" || *r.Blocks[0].ElementsApplied != 1 {
		t.Fatalf("the blind delete: %+v", r.Blocks[0])
	}
	p, _ := s.Puck(first.PuckID)
	st := boardState(t, s, board)
	if p.Title != "Orchard" || p.Archived || st["a"].IsDeleted || st["b"].IsDeleted || st["c"].IsDeleted {
		t.Fatalf("after the second create: %+v %+v", p, st)
	}
	var n int
	s.store.db.db.Reader().QueryRow("SELECT count(*) FROM pucks").Scan(&n)
	if n != 1 {
		t.Fatalf("%d pucks", n)
	}
	// A second create with nothing to change writes nothing.
	before := p.Seq
	r = savePuck(t, s, "canvas-third-0001", PuckWrite{Scope: &orchard, Title: str("Orchard")})
	if p, _ = s.Puck(first.PuckID); !r.Existing || r.Seq != before || p.Seq != before || len(r.Blocks) != 0 {
		t.Fatalf("an empty second create: %+v %+v", r, p)
	}
	indexExact(t, s)
}

// Unarchiving runs the one-canvas rule: refused (puck.exists, naming the
// canvas) while the bounty has another canvas; otherwise the puck is the
// canvas again (#419, acceptance 5).
func TestUnarchiveKeepsOneCanvas(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	yes, no := true, false
	old := savePuck(t, s, "unarchive-old-001", PuckWrite{Scope: &orchard, Title: str("Old")})
	savePuck(t, s, "unarchive-old-002", PuckWrite{PuckID: old.PuckID, Archived: &yes})
	canvas := savePuck(t, s, "unarchive-new-001", PuckWrite{Scope: &orchard, Title: str("New")})
	if canvas.Existing || canvas.PuckID == old.PuckID {
		t.Fatalf("a create after archiving: %+v", canvas)
	}
	_, err := s.Typed().SavePuckIdempotent("unarchive-old-003", PuckWrite{PuckID: old.PuckID, Archived: &no})
	var exists *PuckExistsError
	if !errors.As(err, &exists) || exists.Canvas != canvas.PuckID {
		t.Fatalf("unarchive beside a canvas: %v", err)
	}
	savePuck(t, s, "unarchive-new-002", PuckWrite{PuckID: canvas.PuckID, Archived: &yes})
	savePuck(t, s, "unarchive-old-004", PuckWrite{PuckID: old.PuckID, Archived: &no})
	if p, _ := s.Puck(old.PuckID); p.Archived || len(p.Blocks) != 1 || p.Blocks[0].Type != "board" {
		t.Fatalf("the unarchived canvas: %+v", p)
	}
	check, err := CheckDB(s.Root())
	if err != nil || !check.OK() {
		t.Fatalf("check: %+v %v", check, err)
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

// memory_save's puck links a takeaway to the puck (and block) it came
// from; get on the puck lists it. A bad link saves nothing.
func TestTakeawaysLinkBack(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	r := savePuck(t, s, "puck-takeaway-01", PuckWrite{Scope: &orchard, Title: str("Session")})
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

// A bounty lists its canvas, its one unarchived puck.
func TestBountyPucks(t *testing.T) {
	s := sqliteService(t)
	elsewhere := Scope{Kind: "project", ID: "elsewhere"}
	nameBounty(t, s, orchard, elsewhere)
	a := savePuck(t, s, "puck-bounty-0001", PuckWrite{Scope: &orchard, Title: str("A")})
	yes := true
	savePuck(t, s, "puck-bounty-0002", PuckWrite{PuckID: a.PuckID, Archived: &yes})
	b := savePuck(t, s, "puck-bounty-0003", PuckWrite{Scope: &orchard, Title: str("B")})
	savePuck(t, s, "puck-bounty-0004", PuckWrite{Scope: &elsewhere, Title: str("C")})
	list, err := s.BountyPucks(orchard, 10)
	if err != nil || len(list) != 1 || list[0].PuckID != b.PuckID {
		t.Fatalf("bounty pucks: %+v %v", list, err)
	}
	// item_ids knows pucks and blocks, and signet check agrees.
	types, err := s.ItemTypes(a.PuckID)
	if err != nil || len(types) != 1 || types[0] != "puck" {
		t.Fatalf("item types: %v %v", types, err)
	}
}

// A puck save's cost doesn't grow with the signet's pucks (#312 PR 3
// review): editing one board of one puck costs at most 2× as much in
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
		// One canvas per bounty (#419): every puck but the last is
		// archived, as a bounty's history leaves them.
		yes := true
		for k := range n {
			raws, checked := agentScene(bel(fmt.Sprintf("e%d", k), k, 0, 0, false))
			r, err := s.SavePuckIdempotent(fmt.Sprintf("seed-puck-%06d", k), PuckWrite{Scope: &orchard, Title: str(fmt.Sprintf("Puck %d", k)),
				Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
			if err != nil {
				t.Fatal(err)
			}
			if k == n-1 {
				targets[i] = target{r.PuckID, r.Blocks[0].BlockID, r.Blocks[0].VersionID}
				continue
			}
			if _, err := s.SavePuckIdempotent(fmt.Sprintf("seed-archive-%06d", k), PuckWrite{PuckID: r.PuckID, Archived: &yes}); err != nil {
				t.Fatal(err)
			}
		}
	}
	edit := func(i, round int) {
		tg := &targets[i]
		raws, checked := agentScene(bel("edited", round, 0, 0, false))
		zero := int64(0)
		if _, err := services[i].SavePuckIdempotent(fmt.Sprintf("edit-%d-%06d", i, round), PuckWrite{PuckID: tg.puck, Blocks: []BlockWrite{
			{BlockID: tg.block, BaseSeq: &zero, Partial: true, Elements: raws, Board: checked}}}); err != nil {
			t.Fatal(err)
		}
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

// Two creates for one bounty at once, from the server and the CLI (another
// connection, as another process), leave one canvas: the one-per-bounty
// check runs inside the write transaction, so SQLite's write lock
// serialises them and the second returns the first's canvas (#419,
// acceptance 5).
func TestConcurrentCreatesLeaveOneCanvas(t *testing.T) {
	s := sqliteService(t)
	cli, err := OpenServiceDB(s.Root(), Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "cli"}, DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	const bounties = 12
	for i := range bounties {
		freshBounty(t, s, fmt.Sprintf("race-%02d", i))
	}
	create := func(m *Service, who string, i int) (PuckReceipt, error) {
		scope := Scope{Kind: "project", ID: fmt.Sprintf("race-%02d", i)}
		for {
			r, err := m.SavePuckIdempotent(fmt.Sprintf("race-%s-%04d", who, i), PuckWrite{Scope: &scope, Title: str(who)})
			if !errors.Is(err, ErrWriterBusy) {
				return r, err
			}
		}
	}
	type result struct {
		r   PuckReceipt
		err error
	}
	server, other := make([]result, bounties), make([]result, bounties)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range bounties {
			r, err := create(cli, "cli", i)
			other[i] = result{r, err}
		}
	}()
	for i := range bounties {
		r, err := create(s, "server", i)
		server[i] = result{r, err}
	}
	<-done
	for i := range bounties {
		a, b := server[i], other[i]
		if a.err != nil || b.err != nil || a.r.PuckID != b.r.PuckID || a.r.Existing == b.r.Existing {
			t.Fatalf("bounty %d: server %+v %v, cli %+v %v", i, a.r, a.err, b.r, b.err)
		}
	}
	var pucks int
	s.store.db.db.Reader().QueryRow("SELECT count(*) FROM pucks").Scan(&pucks)
	if pucks != bounties {
		t.Fatalf("%d pucks for %d bounties", pucks, bounties)
	}
	if check, err := CheckDB(s.Root()); err != nil || !check.OK() {
		t.Fatalf("check: %+v %v", check, err)
	}
}
