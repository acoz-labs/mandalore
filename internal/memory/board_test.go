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
