package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// bel is a board element as the server's checker leaves it.
func bel(id string, x int, version, nonce int64, deleted bool) BoardElement {
	raw, _ := json.Marshal(map[string]any{"id": id, "type": "rectangle", "x": x, "y": 0, "version": version, "versionNonce": nonce, "isDeleted": deleted})
	return BoardElement{ID: id, Version: version, Nonce: nonce, IsDeleted: deleted, JSON: string(raw)}
}

// agentScene is the scene an agent sends, and the checked forms the
// server would pass with it.
func agentScene(els ...BoardElement) ([]map[string]any, []BoardElement) {
	raws := make([]map[string]any, len(els))
	for i, e := range els {
		_ = json.Unmarshal([]byte(e.JSON), &raws[i])
	}
	return raws, els
}

func boardState(t *testing.T, s *Service, block string) map[string]BoardElement {
	t.Helper()
	els, err := s.BoardElements(block, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]BoardElement{}
	for _, e := range els {
		out[e.ID] = e
	}
	return out
}

func agentBoard(t *testing.T, s *Service, key, puck, block string, baseSeq int64, els ...BoardElement) PuckReceipt {
	t.Helper()
	raws, checked := agentScene(els...)
	r, err := s.Typed().SavePuckIdempotent(key, PuckWrite{PuckID: puck, Blocks: []BlockWrite{{BlockID: block, BaseSeq: &baseSeq, Elements: raws, Board: checked}}})
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return r
}

// Every merge rule of the note, one at a time.
func TestBoardMergeRules(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	raws, checked := agentScene(bel("a", 1, 0, 0, false), bel("b", 2, 0, 0, false))
	r, err := s.Typed().SavePuckIdempotent("board-create-0001", PuckWrite{Scope: &orchard, Title: str("Board"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	if err != nil {
		t.Fatal(err)
	}
	puck, block := r.PuckID, r.Blocks[0].BlockID
	if *r.Blocks[0].ElementsApplied != 2 || r.Seq != 1 {
		t.Fatalf("create: %+v", r.Blocks[0])
	}
	st := boardState(t, s, block)
	if st["a"].Version != 1 || st["b"].Version != 1 || st["a"].Seq != 1 {
		t.Fatalf("agents' elements start at version 1: %+v", st)
	}
	// The server sets versions: an agent's change takes the stored version
	// plus one and a new nonce; an unchanged element isn't re-versioned.
	r = agentBoard(t, s, "board-agent-0002", puck, block, 1, bel("a", 10, 99, 7, false), bel("b", 2, 0, 0, false))
	st2 := boardState(t, s, block)
	if *r.Blocks[0].ElementsApplied != 1 || st2["a"].Version != 2 || st2["a"].Nonce == st["a"].Nonce || st2["b"].Version != 1 || !strings.Contains(st2["a"].JSON, `"x":10`) {
		t.Fatalf("agent change: %+v %+v", r.Blocks[0], st2)
	}
	// The page adds c after the agent's base_seq; the agent, still at seq
	// 2, leaves out b (which it read) and c (which it didn't).
	page, err := s.ApplyBoardEdits(puck, block, []BoardElement{bel("c", 3, 1, 5, false)}, nil)
	if err != nil || len(page.Applied) != 1 {
		t.Fatalf("page add: %+v %v", page, err)
	}
	agentBoard(t, s, "board-agent-0003", puck, block, 2, bel("a", 10, 0, 0, false))
	st3 := boardState(t, s, block)
	if !st3["b"].IsDeleted || st3["b"].Version != 2 {
		t.Errorf("an element the agent read and left out isn't a tombstone: %+v", st3["b"])
	}
	if st3["c"].IsDeleted {
		t.Errorf("an element added after base_seq was deleted")
	}
	// Both change c: the page's change after base_seq stays, the agent's
	// is a conflict.
	if _, err := s.ApplyBoardEdits(puck, block, []BoardElement{bel("c", 30, 2, 5, false)}, nil); err != nil {
		t.Fatal(err)
	}
	r = agentBoard(t, s, "board-agent-0004", puck, block, 3, bel("a", 10, 0, 0, false), bel("c", 300, 0, 0, false))
	st4 := boardState(t, s, block)
	if len(r.Blocks[0].Conflicts) != 1 || r.Blocks[0].Conflicts[0].ElementID != "c" || !strings.Contains(st4["c"].JSON, `"x":30`) {
		t.Fatalf("conflict: %+v %+v", r.Blocks[0], st4["c"])
	}
	// Excalidraw's rule for the page: a higher version wins, on a tie the
	// lower nonce, anything else is stale.
	cur := boardState(t, s, block)["c"]
	edits, err := s.ApplyBoardEdits(puck, block, []BoardElement{
		bel("c", 31, cur.Version, cur.Nonce+1, false), // tie, higher nonce: stale
	}, nil)
	if err != nil || len(edits.Stale) != 1 {
		t.Fatalf("tie, higher nonce: %+v %v", edits, err)
	}
	if edits, _ = s.ApplyBoardEdits(puck, block, []BoardElement{bel("c", 32, cur.Version, cur.Nonce-1, false)}, nil); len(edits.Applied) != 1 {
		t.Fatalf("tie, lower nonce: %+v", edits)
	}
	if edits, _ = s.ApplyBoardEdits(puck, block, []BoardElement{bel("c", 33, cur.Version-1, 0, false)}, nil); len(edits.Stale) != 1 {
		t.Fatalf("lower version: %+v", edits)
	}
	// Every applied version is logged, one puck change per save or edit.
	var changes, seqs int
	s.store.db.db.Reader().QueryRow("SELECT count(*), count(DISTINCT seq) FROM board_changes WHERE block_id = ?", block).Scan(&changes, &seqs)
	if changes != 7 || seqs != 6 {
		t.Fatalf("board_changes: %d rows over %d seqs", changes, seqs)
	}
	// A deleted element the agent sends again comes back, one version on.
	agentBoard(t, s, "board-agent-0005", puck, block, boardSeq(t, s, puck), bel("a", 10, 0, 0, false), bel("b", 2, 0, 0, false), bel("c", 32, 0, 0, false))
	if b := boardState(t, s, block)["b"]; b.IsDeleted || b.Version != 3 {
		t.Fatalf("restored element: %+v", b)
	}
}

func boardSeq(t *testing.T, s *Service, puck string) int64 {
	t.Helper()
	p, err := s.Puck(puck)
	if err != nil {
		t.Fatal(err)
	}
	return p.Seq
}

// Board writes refused before anything is stored.
func TestBoardRefusals(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	r, err := s.Typed().SavePuckIdempotent("board-refuse-0000", PuckWrite{Scope: &orchard, Title: str("Board"), Blocks: []BlockWrite{{Type: "board"}, {Type: "html", HTML: str("<p>x</p>")}}})
	if err != nil {
		t.Fatal(err)
	}
	puck, board, html := r.PuckID, r.Blocks[0].BlockID, r.Blocks[1].BlockID
	raws, checked := agentScene(bel("a", 1, 0, 0, false))
	one := int64(1)
	for name, w := range map[string]BlockWrite{
		"no base_seq":         {BlockID: board, Elements: raws, Board: checked},
		"base_seq in future":  {BlockID: board, BaseSeq: func() *int64 { n := int64(99); return &n }(), Elements: raws, Board: checked},
		"elements on html":    {BlockID: html, BaseSeq: &one, Elements: raws, Board: checked},
		"unchecked elements":  {BlockID: board, BaseSeq: &one, Elements: raws},
		"listed twice":        {BlockID: board, BaseSeq: &one, Elements: append(raws, raws...), Board: append(checked, checked...)},
		"html on a board":     {Type: "board", HTML: str("<p>x</p>")},
		"block of other puck": {BlockID: "blk-01jdq5x8k2m4n6p8r0s2t4v6w8", BaseSeq: &one, Elements: raws, Board: checked},
	} {
		if _, err := s.Typed().SavePuckIdempotent("board-refuse-"+strings.ReplaceAll(name, " ", "-"), PuckWrite{PuckID: puck, Blocks: []BlockWrite{w}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := s.ApplyBoardEdits(puck, html, []BoardElement{bel("a", 1, 1, 1, false)}, nil); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("page edit on an html block: %v", err)
	}
	if _, err := s.ApplyBoardEdits(puck, board, []BoardElement{bel("a", 1, 0, 1, false)}, nil); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("page element without a version: %v", err)
	}
	if els := boardState(t, s, board); len(els) != 0 {
		t.Fatalf("a refusal stored elements: %+v", els)
	}
}

// A board holds at most MaxBoardElements, tombstones included, and
// MaxBoardBytes of element JSON.
func TestBoardBounds(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	r, _ := s.Typed().SavePuckIdempotent("board-bounds-0000", PuckWrite{Scope: &orchard, Title: str("Board"), Blocks: []BlockWrite{{Type: "board"}}})
	puck, block := r.PuckID, r.Blocks[0].BlockID
	many := make([]BoardElement, MaxBoardElements+1)
	for i := range many {
		many[i] = bel(fmt.Sprintf("e%05d", i), i, 1, 1, false)
	}
	if _, err := s.ApplyBoardEdits(puck, block, many, nil); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("%d elements: %v", len(many), err)
	}
	pad := strings.Repeat("x", 200<<10)
	var big []BoardElement
	for i := range 50 {
		raw, _ := json.Marshal(map[string]any{"id": fmt.Sprintf("t%02d", i), "type": "text", "x": 0, "y": 0, "text": pad, "version": 1, "versionNonce": 1})
		big = append(big, BoardElement{ID: fmt.Sprintf("t%02d", i), Version: 1, Nonce: 1, JSON: string(raw)})
	}
	if _, err := s.ApplyBoardEdits(puck, block, big, nil); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("10 MB of elements: %v", err)
	}
	if els := boardState(t, s, block); len(els) != 0 {
		t.Fatalf("a refused edit stored elements: %d", len(els))
	}
}

// Board images are blobs named by fileId; a fileId names one image for
// good.
func TestBoardFiles(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	r, _ := s.Typed().SavePuckIdempotent("board-files-0000", PuckWrite{Scope: &orchard, Title: str("Board"), Blocks: []BlockWrite{{Type: "board"}}})
	puck, block := r.PuckID, r.Blocks[0].BlockID
	png := []byte("\x89PNG\r\n\x1a\nimage-one")
	if _, err := s.ApplyBoardEdits(puck, block, nil, []BoardFile{{FileID: "f1", Data: png}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyBoardEdits(puck, block, nil, []BoardFile{{FileID: "f1", Data: png}}); err != nil {
		t.Fatalf("the same image again: %v", err)
	}
	if _, err := s.ApplyBoardEdits(puck, block, nil, []BoardFile{{FileID: "f1", Data: []byte("\x89PNG\r\n\x1a\nimage-two")}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("another image under f1: %v", err)
	}
	var hash string
	if err := s.store.db.db.Reader().QueryRow("SELECT blob_sha256 FROM board_files WHERE block_id = ? AND file_id = 'f1'", block).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if data, err := s.Blob(hash); err != nil || string(data) != string(png) {
		t.Fatalf("blob: %v", err)
	}
}

// A partial write changes only what it lists; nothing left out is deleted,
// and an element sent with isDeleted is.
func TestBoardPartialWrite(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	raws, checked := agentScene(bel("a", 1, 0, 0, false), bel("b", 2, 0, 0, false), bel("c", 3, 0, 0, false))
	r, err := s.Typed().SavePuckIdempotent("board-partial-0001", PuckWrite{Scope: &orchard, Title: str("Board"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	if err != nil {
		t.Fatal(err)
	}
	block := r.Blocks[0].BlockID
	raws, checked = agentScene(bel("a", 10, 0, 0, false), bel("c", 3, 0, 0, true))
	seq := int64(1)
	if _, err := s.Typed().SavePuckIdempotent("board-partial-0002", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{BlockID: block, BaseSeq: &seq, Partial: true, Elements: raws, Board: checked}}}); err != nil {
		t.Fatal(err)
	}
	st := boardState(t, s, block)
	if st["a"].Version != 2 || st["b"].IsDeleted || st["b"].Version != 1 || !st["c"].IsDeleted {
		t.Fatalf("partial write: %+v", st)
	}
}

// #312 PR 5 attack review: tombstones are minimal and counted apart; a
// whole-scene write that keeps nothing it read is refused, and a save
// names what it deleted; a page element the checker normalized is stored
// a version on so the page adopts it; a batch that changes nothing writes
// nothing.
func TestBoardReviewFixes(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	raws, checked := agentScene(bel("a", 1, 0, 0, false), bel("b", 2, 0, 0, false))
	r, err := s.Typed().SavePuckIdempotent("board-fixes-0001", PuckWrite{Scope: &orchard, Title: str("Board"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	if err != nil {
		t.Fatal(err)
	}
	puck, block := r.PuckID, r.Blocks[0].BlockID
	// Not reading the board, then sending one new element as the whole
	// scene, would delete a and b: refused.
	raws, checked = agentScene(bel("c", 3, 0, 0, false))
	seq := int64(1)
	if _, err := s.Typed().SavePuckIdempotent("board-fixes-0002", PuckWrite{PuckID: puck, Blocks: []BlockWrite{{BlockID: block, BaseSeq: &seq, Elements: raws, Board: checked}}}); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "read the board") {
		t.Fatalf("a blind whole-scene write: %v", err)
	}
	// Keeping a and leaving out b deletes b, and the receipt says so.
	raws, checked = agentScene(bel("a", 1, 0, 0, false), bel("c", 3, 0, 0, false))
	r, err = s.Typed().SavePuckIdempotent("board-fixes-0003", PuckWrite{PuckID: puck, Blocks: []BlockWrite{{BlockID: block, BaseSeq: &seq, Elements: raws, Board: checked}}})
	if err != nil || r.Blocks[0].DeletedCount != 1 || len(r.Blocks[0].Deleted) != 1 || r.Blocks[0].Deleted[0] != "b" {
		t.Fatalf("deleted in the receipt: %+v %v", r.Blocks, err)
	}
	// An unchanged resend changes nothing.
	seq = 2
	if r, err = s.Typed().SavePuckIdempotent("board-fixes-0004", PuckWrite{PuckID: puck, Blocks: []BlockWrite{{BlockID: block, BaseSeq: &seq, Elements: raws, Board: checked}}}); err != nil || *r.Blocks[0].ElementsApplied != 0 {
		t.Fatalf("an unchanged resend: %+v %v", r.Blocks, err)
	}
	// The tombstone holds only what identifies it, and its index (#419).
	st := boardState(t, s, block)
	var m map[string]any
	_ = json.Unmarshal([]byte(st["b"].JSON), &m)
	if len(m) != 7 || m["isDeleted"] != true || m["x"] != nil || m["index"] != "a1" {
		t.Fatalf("tombstone: %s", st["b"].JSON)
	}
	// A page element the checker normalized is stored a version on, with a
	// new nonce; an unchanged one keeps the page's version.
	norm := bel("p1", 9, 1, 5, false)
	norm.Normalized = true
	plain := bel("p2", 9, 1, 5, false)
	if _, err := s.ApplyBoardEdits(puck, block, []BoardElement{norm, plain}, nil); err != nil {
		t.Fatal(err)
	}
	st = boardState(t, s, block)
	if st["p1"].Version != 2 || st["p1"].Nonce == 5 || st["p2"].Version != 1 || st["p2"].Nonce != 5 {
		t.Fatalf("normalized: %+v plain: %+v", st["p1"], st["p2"])
	}
	// A batch that's all stale writes nothing and takes no seq.
	before := boardSeq(t, s, puck)
	if out, err := s.ApplyBoardEdits(puck, block, []BoardElement{bel("p2", 9, 1, 6, false)}, nil); err != nil || len(out.Stale) != 1 || out.Seq != before {
		t.Fatalf("stale batch: %+v %v", out, err)
	}
	if boardSeq(t, s, puck) != before {
		t.Fatal("a stale batch moved the seq")
	}
	// Tombstones count apart from live elements.
	var dead []BoardElement
	for i := range MaxBoardElements {
		dead = append(dead, bel(fmt.Sprintf("d%05d", i), i, 1, 1, true))
	}
	if _, err := s.ApplyBoardEdits(puck, block, dead, nil); err != nil {
		t.Fatalf("10,000 tombstones beside live elements: %v", err)
	}
}

// PR 5 review L2: an agent that sends back, unchanged, an element someone
// else changed after base_seq gets no conflict; one that changed it too
// does. The other change stands either way.
func TestBoardNoFalseConflict(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	raws, checked := agentScene(bel("a", 1, 0, 0, false), bel("b", 2, 0, 0, false))
	r, err := s.Typed().SavePuckIdempotent("board-noconflict-01", PuckWrite{Scope: &orchard, Title: str("Board"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	if err != nil {
		t.Fatal(err)
	}
	puck, block := r.PuckID, r.Blocks[0].BlockID
	if _, err := s.ApplyBoardEdits(puck, block, []BoardElement{bel("a", 50, 2, 1, false)}, nil); err != nil {
		t.Fatal(err)
	}
	seq := int64(1)
	raws, checked = agentScene(bel("a", 1, 0, 0, false), bel("b", 3, 0, 0, false))
	r, err = s.Typed().SavePuckIdempotent("board-noconflict-02", PuckWrite{PuckID: puck, Blocks: []BlockWrite{{BlockID: block, BaseSeq: &seq, Elements: raws, Board: checked}}})
	if err != nil || len(r.Blocks[0].Conflicts) != 0 || *r.Blocks[0].ElementsApplied != 1 {
		t.Fatalf("unchanged since base_seq: %+v %v", r.Blocks, err)
	}
	raws, checked = agentScene(bel("a", 7, 0, 0, false), bel("b", 3, 0, 0, false))
	r, err = s.Typed().SavePuckIdempotent("board-noconflict-03", PuckWrite{PuckID: puck, Blocks: []BlockWrite{{BlockID: block, BaseSeq: &seq, Elements: raws, Board: checked}}})
	if err != nil || len(r.Blocks[0].Conflicts) != 1 || r.Blocks[0].Conflicts[0].ElementID != "a" {
		t.Fatalf("changed by both: %+v %v", r.Blocks, err)
	}
	if st := boardState(t, s, block); !strings.Contains(st["a"].JSON, `"x":50`) {
		t.Fatalf("the page's change: %s", st["a"].JSON)
	}
}

// #346: BoardLosers reads, without writing, the losers ApplyBoardEdits then
// finds, in the order given, with the byte size of each stored copy (text
// that isn't ASCII included), and only by the board's primary key.
func TestBoardLosersMatchTheWrite(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	wide := bel("w", 1, 0, 0, false)
	wide.JSON = strings.Replace(wide.JSON, `"type"`, `"text":"`+strings.Repeat("é", 300)+`","type"`, 1)
	raws, checked := agentScene(bel("a", 1, 0, 0, false), bel("b", 2, 0, 0, false), bel("c", 3, 0, 0, false), wide)
	r, err := s.Typed().SavePuckIdempotent("board-losers-0001", PuckWrite{Scope: &orchard, Title: str("Board"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	if err != nil {
		t.Fatal(err)
	}
	puck, block := r.PuckID, r.Blocks[0].BlockID
	if _, err := s.ApplyBoardEdits(puck, block, []BoardElement{bel("b", 2, 3, 1, false)}, nil); err != nil {
		t.Fatal(err)
	}
	st := boardState(t, s, block)
	in := []BoardElement{
		bel("c", 30, st["c"].Version, st["c"].Nonce+1, false), // a tie it loses
		bel("new", 4, 1, 1, false),                            // not stored: wins
		bel("a", 10, st["a"].Version+1, 1, false),             // newer: wins
		bel("w", 11, st["w"].Version, st["w"].Nonce+1, false), // loses, wide text
		bel("b", 20, st["b"].Version-1, 0, false),             // older: loses
	}
	losers, err := s.BoardLosers(block, in)
	if err != nil {
		t.Fatal(err)
	}
	if after := boardState(t, s, block); len(after) != len(st) || after["a"].Version != st["a"].Version {
		t.Fatalf("BoardLosers wrote: %+v", after)
	}
	edit, err := s.ApplyBoardEdits(puck, block, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(losers) != len(edit.Stale) {
		t.Fatalf("losers %+v, the write's %v", losers, edit.Stale)
	}
	for i, l := range losers {
		if l.ID != edit.Stale[i] || l.Bytes != len(edit.Current[i]) {
			t.Errorf("loser %d: %+v, the write's %s of %d bytes", i, l, edit.Stale[i], len(edit.Current[i]))
		}
	}
	if _, err := s.BoardLosers(block, []BoardElement{bel("a", 1, 1, 1, false), bel("a", 1, 1, 1, false)}); err == nil {
		t.Error("an element listed twice")
	}
	if problem := indexed(queryPlan(t, s.store.db.db.Reader(), boardLoserQuery, block, "a"), []string{"sqlite_autoindex_board_elements_1"}); problem != "" {
		t.Errorf("BoardLosers' query %s", problem)
	}
}

// An agent that read the board keeps what it read even when someone else
// changed every kept element after base_seq: its whole-scene save, which
// leaves some elements out to delete them, isn't taken for a blind write
// (the board convergence test hit this refusal under load, #341). That
// holds whether it sends a kept element as it read it or as it now
// stands. The guard still holds against everything it is for: a save
// that keeps nothing that stood at base_seq is refused, and a save from
// an older read deletes only elements as they stood at its base_seq,
// never one added or changed since, whether left out or sent deleted.
func TestBoardReadThenOthersChangeEveryKeptElement(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	n := 0
	// board makes a board of a, b, c, d and f, and z, deleted, that the
	// agent reads; then the owner's page changes a, b and f, adds g and h,
	// and re-creates z. It returns the agent's save at that read's seq.
	board := func() (string, func(els ...BoardElement) (PuckReceipt, error)) {
		n++
		raws, checked := agentScene(bel("a", 1, 0, 0, false), bel("b", 2, 0, 0, false), bel("c", 3, 0, 0, false), bel("d", 4, 0, 0, false),
			bel("f", 6, 0, 0, false), bel("z", 9, 0, 0, false))
		r, err := s.Typed().SavePuckIdempotent(fmt.Sprintf("board-readkept-%04d", n), PuckWrite{Scope: &orchard, Title: str("Board"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
		if err != nil {
			t.Fatal(err)
		}
		puck, block := r.PuckID, r.Blocks[0].BlockID
		if out, err := s.ApplyBoardEdits(puck, block, []BoardElement{bel("z", 9, 2, 1, true)}, nil); err != nil || len(out.Applied) != 1 {
			t.Fatalf("page delete: %+v %v", out, err)
		}
		seq := boardSeq(t, s, puck)
		page := []BoardElement{bel("a", 50, 2, 1, false), bel("b", 60, 2, 1, false), bel("f", 66, 2, 1, false), bel("g", 7, 1, 1, false), bel("h", 8, 1, 1, false),
			bel("z", 90, 3, 1, false)}
		if out, err := s.ApplyBoardEdits(puck, block, page, nil); err != nil || len(out.Applied) != len(page) {
			t.Fatalf("page edit: %+v %v", out, err)
		}
		return block, func(els ...BoardElement) (PuckReceipt, error) {
			n++
			raws, checked := agentScene(els...)
			return s.Typed().SavePuckIdempotent(fmt.Sprintf("board-readkept-%04d", n), PuckWrite{PuckID: puck, Blocks: []BlockWrite{{BlockID: block, BaseSeq: &seq, Elements: raws, Board: checked}}})
		}
	}
	block, save := board()
	// (a) Whole scenes that keep nothing that stood at base_seq are
	// refused: a blind write of one new element; one that sends back g,
	// added since, as it stands; one that sends g changed; one that sends
	// a, changed since, deleted, which keeps nothing; and ones that send
	// z, deleted at base_seq and re-created since, as it stands or changed.
	for name, els := range map[string][]BoardElement{
		"a new element":  {bel("e", 5, 0, 0, false)},
		"g as it stands": {bel("g", 7, 0, 0, false)},
		"g changed":      {bel("g", 70, 0, 0, false)},
		"a sent deleted": {bel("a", 1, 0, 0, true)},
		"z as it stands": {bel("z", 90, 0, 0, false)},
		"z changed":      {bel("z", 91, 0, 0, false)},
	} {
		if _, err := save(els...); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "read the board") {
			t.Fatalf("%s, keeping nothing it read: %v", name, err)
		}
	}
	// The agent keeps a and b as it read them; leaves out c and d (as they
	// stood at base_seq), f (changed since) and g (added since); and sends
	// h deleted, which it never read.
	r, err := save(bel("a", 1, 0, 0, false), bel("b", 2, 0, 0, false), bel("h", 8, 0, 0, true))
	if err != nil {
		t.Fatalf("a save that read the board, after others changed every kept element: %v", err)
	}
	if r.Blocks[0].DeletedCount != 2 || len(r.Blocks[0].Conflicts) != 1 || r.Blocks[0].Conflicts[0].ElementID != "h" {
		t.Fatalf("receipt: %+v", r.Blocks[0])
	}
	st := boardState(t, s, block)
	if !st["c"].IsDeleted || !st["d"].IsDeleted || st["e"].ID != "" {
		t.Fatalf("what the agent read and left out: %+v", st)
	}
	// (b, c) What was changed or added after base_seq stands: left out or
	// sent deleted, an older read deletes none of it.
	for id, x := range map[string]string{"a": `"x":50`, "b": `"x":60`, "f": `"x":66`, "g": `"x":7`, "h": `"x":8`, "z": `"x":90`} {
		if st[id].IsDeleted || !strings.Contains(st[id].JSON, x) {
			t.Errorf("%s, changed or added since base_seq: %s", id, st[id].JSON)
		}
	}
	// On a second board the agent keeps only b, sent as it now stands.
	block, save = board()
	if r, err := save(bel("b", 60, 0, 0, false)); err != nil || r.Blocks[0].DeletedCount != 2 {
		t.Fatalf("keeping an element as it stands after others changed it: %+v %v", r, err)
	}
	if st := boardState(t, s, block); !st["c"].IsDeleted || !st["d"].IsDeleted || st["a"].IsDeleted || st["f"].IsDeleted {
		t.Fatalf("second board: %+v", st)
	}
}

// #357 (e): a whole-scene save that deletes elements the agent read and
// keeps none of them is refused, whether it leaves them out or sends them
// deleted. Each save is real, and its effect is read back from the store:
// without the guard the refused saves empty the board.
func TestBoardDeleteAllCountsDeletesSent(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	n := 0
	// board makes a board of a, b and c that the agent reads at seq 1; the
	// owner's page then makes the page edits given. It returns the agent's
	// save at that read's seq.
	board := func(page ...BoardElement) (string, func(partial bool, els ...BoardElement) (PuckReceipt, error)) {
		n++
		raws, checked := agentScene(bel("a", 1, 0, 0, false), bel("b", 2, 0, 0, false), bel("c", 3, 0, 0, false))
		r, err := s.Typed().SavePuckIdempotent(fmt.Sprintf("board-delall-%04d", n), PuckWrite{Scope: &orchard, Title: str("Board"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
		if err != nil {
			t.Fatal(err)
		}
		puck, block := r.PuckID, r.Blocks[0].BlockID
		seq := boardSeq(t, s, puck)
		for _, e := range page {
			if out, err := s.ApplyBoardEdits(puck, block, []BoardElement{e}, nil); err != nil || len(out.Applied) != 1 {
				t.Fatalf("page edit of %s: %+v %v", e.ID, out, err)
			}
		}
		return block, func(partial bool, els ...BoardElement) (PuckReceipt, error) {
			n++
			raws, checked := agentScene(els...)
			return s.Typed().SavePuckIdempotent(fmt.Sprintf("board-delall-%04d", n), PuckWrite{PuckID: puck, Blocks: []BlockWrite{{BlockID: block, BaseSeq: &seq, Elements: raws, Board: checked, Partial: partial}}})
		}
	}
	live := func(block string) []string {
		var out []string
		for _, id := range []string{"a", "b", "c", "d"} {
			if e, ok := boardState(t, s, block)[id]; ok && !e.IsDeleted {
				out = append(out, id)
			}
		}
		return out
	}
	del := func(id string) BoardElement { return bel(id, 0, 0, 0, true) }
	moved := func(id string) BoardElement { return bel(id, 50, 2, 1, false) }
	ownerDeleted := func(id string) BoardElement { return bel(id, 0, 2, 1, true) }
	for _, row := range []struct {
		name  string
		page  []BoardElement
		els   []BoardElement
		count string
	}{
		{"every element read sent deleted", nil, []BoardElement{del("a"), del("b"), del("c")}, "delete 3 elements"},
		{"every element read sent deleted, one added", nil, []BoardElement{del("a"), del("b"), del("c"), bel("d", 4, 0, 0, false)}, "delete 3 elements"},
		{"one sent deleted, the rest left out", nil, []BoardElement{del("a")}, "delete 3 elements"},
		{"one sent deleted, the rest left out, one added", nil, []BoardElement{del("a"), bel("d", 4, 0, 0, false)}, "delete 3 elements"},
		{"one sent deleted, the rest changed since and left out or sent deleted", []BoardElement{moved("b"), moved("c")}, []BoardElement{del("a"), del("c")}, "delete 1 elements"},
		// The attacker pass: a, which the owner deleted since, sent live
		// keeps nothing, since the owner's delete stands.
		{"only an element the owner deleted since sent live", []BoardElement{ownerDeleted("a")}, []BoardElement{bel("a", 1, 0, 0, false)}, "delete 2 elements"},
		{"only an element the owner deleted since sent changed, one added", []BoardElement{ownerDeleted("a")}, []BoardElement{bel("a", 9, 0, 0, false), bel("d", 4, 0, 0, false)}, "delete 2 elements"},
	} {
		block, save := board(row.page...)
		before := live(block)
		_, err := save(false, row.els...)
		if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "read the board") || !strings.Contains(err.Error(), row.count) {
			t.Errorf("%s: %v", row.name, err)
		}
		if after := live(block); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Errorf("%s: live before %v, after %v", row.name, before, after)
		}
	}
	// The same deletion as a partial write empties the board.
	block, save := board()
	if _, err := save(true, del("a"), del("b"), del("c")); err != nil || len(live(block)) != 0 {
		t.Fatalf("a partial write deleting everything: %v, live %v", err, live(block))
	}
	// Accepted: one read element kept as read, the rest sent deleted.
	block, save = board()
	if r, err := save(false, bel("a", 1, 0, 0, false), del("b"), del("c")); err != nil || r.Blocks[0].DeletedCount != 2 || fmt.Sprint(live(block)) != "[a]" {
		t.Fatalf("one kept, the rest sent deleted: %v, live %v", err, live(block))
	}
	// Accepted: one read element kept; c, changed since, sent deleted, is
	// a conflict and stands.
	block, save = board(moved("c"))
	if r, err := save(false, bel("a", 1, 0, 0, false), bel("b", 2, 0, 0, false), del("c")); err != nil || len(r.Blocks[0].Conflicts) != 1 || fmt.Sprint(live(block)) != "[a b c]" {
		t.Fatalf("c changed since and sent deleted: %v, live %v", err, live(block))
	}
	// Accepted (plan review): b, changed since, sent as it now stands, is
	// kept, while a and c are sent deleted and nothing is left out.
	block, save = board(moved("b"))
	if r, err := save(false, del("a"), bel("b", 50, 0, 0, false), del("c")); err != nil || r.Blocks[0].DeletedCount != 2 || fmt.Sprint(live(block)) != "[b]" {
		t.Fatalf("b kept as it now stands, a and c sent deleted: %v, live %v", err, live(block))
	}
	// Accepted: a, deleted by the owner since, sent live beside b kept.
	block, save = board(ownerDeleted("a"))
	if r, err := save(false, bel("a", 1, 0, 0, false), bel("b", 2, 0, 0, false)); err != nil || r.Blocks[0].DeletedCount != 1 || fmt.Sprint(live(block)) != "[b]" {
		t.Fatalf("a deleted since and sent live, b kept: %v, live %v", err, live(block))
	}
}

// #357: reading an element as it stood at base_seq seeks its last change
// in board_changes_by_element, one element at a time, so its cost doesn't
// grow with the board's history. The test explains the exact statement
// elementsAt runs, for several elements.
func TestElementsAtUsesTheElementIndex(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	raws, checked := agentScene(bel("a", 1, 0, 0, false), bel("b", 2, 0, 0, false), bel("c", 3, 0, 0, false))
	r, err := s.Typed().SavePuckIdempotent("board-atindex-0001", PuckWrite{Scope: &orchard, Title: str("Board"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	if err != nil {
		t.Fatal(err)
	}
	puck, block := r.PuckID, r.Blocks[0].BlockID
	for v := int64(2); v <= 5; v++ {
		if _, err := s.ApplyBoardEdits(puck, block, []BoardElement{bel("a", int(v), v, 1, false), bel("b", int(v), v, 1, false)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	seq := boardSeq(t, s, puck)
	for _, id := range []string{"a", "b", "c", "missing"} {
		plan := queryPlan(t, s.store.db.db.Reader(), boardChangeAtQuery, block, id, seq-1)
		if problem := indexed(plan, []string{"board_changes_by_element"}); problem != "" || !strings.Contains(plan, "COVERING INDEX board_changes_by_element (block_id=? AND element_id=? AND seq<?)") {
			t.Errorf("%s: %s\n%s", id, problem, plan)
		}
	}
}
