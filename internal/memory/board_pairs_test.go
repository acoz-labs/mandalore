package memory

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
)

// el is an element as the checker leaves it, with extra keys.
func el(id, typ string, version, nonce int64, deleted bool, extra map[string]any) BoardElement {
	m := map[string]any{"id": id, "type": typ, "x": 0, "y": 0, "version": version, "versionNonce": nonce, "isDeleted": deleted}
	for k, v := range extra {
		m[k] = v
	}
	raw, _ := json.Marshal(m)
	return BoardElement{ID: id, Version: version, Nonce: nonce, IsDeleted: deleted, JSON: string(raw)}
}

func label(id, container string, version, nonce int64, deleted bool) BoardElement {
	return el(id, "text", version, nonce, deleted, map[string]any{"text": "a label", "containerId": container, "index": "a" + id})
}

func shapeListing(id string, version, nonce int64, deleted bool, labels ...string) BoardElement {
	bound := []map[string]any{}
	for _, l := range labels {
		bound = append(bound, map[string]any{"id": l, "type": "text"})
	}
	return el(id, "ellipse", version, nonce, deleted, map[string]any{"boundElements": bound, "index": "b" + id, "backgroundColor": "#a5d8ff"})
}

type pairState struct {
	Type          string  `json:"type"`
	IsDeleted     bool    `json:"isDeleted"`
	ContainerID   *string `json:"containerId"`
	Index         *string `json:"index"`
	BoundElements []struct {
		ID string `json:"id"`
	} `json:"boundElements"`
}

func pairsOf(t *testing.T, s *Service, block string) map[string]pairState {
	t.Helper()
	out := map[string]pairState{}
	for id, e := range boardState(t, s, block) {
		var p pairState
		if err := json.Unmarshal([]byte(e.JSON), &p); err != nil {
			t.Fatal(err)
		}
		out[id] = p
	}
	return out
}

func (p pairState) lists(id string) bool {
	for _, b := range p.BoundElements {
		if b.ID == id {
			return true
		}
	}
	return false
}

func newPairBoard(t *testing.T, s *Service, key string, els ...BoardElement) (puck, block string) {
	t.Helper()
	raws, checked := agentScene(els...)
	r, err := s.Typed().SavePuckIdempotent(key, PuckWrite{Scope: &orchard, Title: str("Labels"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	if err != nil {
		t.Fatal(err)
	}
	return r.PuckID, r.Blocks[0].BlockID
}

func agentPartial(t *testing.T, s *Service, key, puck, block string, els ...BoardElement) PuckReceipt {
	t.Helper()
	raws, checked := agentScene(els...)
	base := boardSeq(t, s, puck)
	r, err := s.Typed().SavePuckIdempotent(key, PuckWrite{PuckID: puck, Blocks: []BlockWrite{{BlockID: block, BaseSeq: &base, Partial: true, Elements: raws, Board: checked}}})
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return r
}

// A tombstone keeps its fractional index (#419): Excalidraw gives an
// element without one an index at a new version, which looped every page.
func TestBoardTombstoneKeepsItsIndex(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	puck, block := newPairBoard(t, s, "pairs-tomb-create1", el("p", "rectangle", 0, 0, false, map[string]any{"index": "a1"}), el("q", "rectangle", 0, 0, false, map[string]any{"index": "a2"}))
	if _, err := s.ApplyBoardEdits(puck, block, []BoardElement{el("p", "rectangle", 5, 3, true, map[string]any{"index": "a1"})}, nil); err != nil {
		t.Fatal(err)
	}
	agentPartial(t, s, "pairs-tomb-agent01", puck, block, el("q", "rectangle", 0, 0, true, map[string]any{"index": "a2"}))
	st := pairsOf(t, s, block)
	for id, want := range map[string]string{"p": "a1", "q": "a2"} {
		if !st[id].IsDeleted || st[id].Index == nil || *st[id].Index != want {
			t.Fatalf("tombstone %s: %+v", id, st[id])
		}
	}
}

// The pair rule reads the board as the write leaves it: one batch that
// deletes label A and adds label B, with the shape listing B, keeps B in
// either order, from the page and from an agent.
func TestBoardPairsJudgedAfterTheMerge(t *testing.T) {
	for _, order := range []string{"text first", "shape first"} {
		for _, who := range []string{"page", "agent"} {
			t.Run(who+" "+order, func(t *testing.T) {
				s := sqliteService(t)
				nameBounty(t, s, orchard)
				puck, block := newPairBoard(t, s, "pairs-merge-create", shapeListing("e", 0, 0, false, "a"), label("a", "e", 0, 0, false))
				batch := []BoardElement{label("a", "e", 9, 1, true), label("b", "e", 1, 1, false), shapeListing("e", 9, 1, false, "b")}
				if order == "shape first" {
					batch = []BoardElement{batch[2], batch[1], batch[0]}
				}
				var repaired []string
				if who == "page" {
					if _, err := s.ApplyBoardEdits(puck, block, batch, nil); err != nil {
						t.Fatal(err)
					}
				} else {
					repaired = agentPartial(t, s, "pairs-merge-agent1", puck, block, batch...).Blocks[0].Repaired
				}
				st := pairsOf(t, s, block)
				if !st["a"].IsDeleted || st["b"].IsDeleted || !st["e"].lists("b") || len(repaired) != 0 {
					t.Fatalf("after the swap: %+v, repaired %v", st, repaired)
				}
			})
		}
	}
}

// A label whose shape the same write deletes is freed, not lost.
func TestBoardPairsFreeALabelWhoseShapeGoes(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	puck, block := newPairBoard(t, s, "pairs-free-create1", shapeListing("e", 0, 0, false, "a"), label("a", "e", 0, 0, false))
	r := agentPartial(t, s, "pairs-free-agent01", puck, block, shapeListing("e", 0, 0, true, "a"))
	st := pairsOf(t, s, block)
	if !st["e"].IsDeleted || st["a"].IsDeleted || st["a"].ContainerID != nil || !slices.Equal(r.Blocks[0].Repaired, []string{"a"}) {
		t.Fatalf("a label whose shape went: %+v, repaired %v", st, r.Blocks[0].Repaired)
	}
	// A label naming a shape that was never there is freed too.
	if _, err := s.ApplyBoardEdits(puck, block, []BoardElement{label("c", "nowhere", 1, 1, false)}, nil); err != nil {
		t.Fatal(err)
	}
	if st := pairsOf(t, s, block); st["c"].ContainerID != nil || st["c"].IsDeleted {
		t.Fatalf("a label naming no shape: %+v", st["c"])
	}
}

// An orphan (a second label naming a shape that lists another) is
// deleted, a version past what was sent so the page adopts it; a label
// whose shape lists none is listed by it.
func TestBoardPairsRepairOrphansAndUnlistedLabels(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	puck, block := newPairBoard(t, s, "pairs-orph-create1", shapeListing("e", 0, 0, false, "a"), label("a", "e", 0, 0, false), shapeListing("f", 0, 0, false))
	if _, err := s.ApplyBoardEdits(puck, block, []BoardElement{label("orphan", "e", 4, 1, false)}, nil); err != nil {
		t.Fatal(err)
	}
	st, all := pairsOf(t, s, block), boardState(t, s, block)
	if !st["orphan"].IsDeleted || all["orphan"].Version != 5 || st["a"].IsDeleted || !st["e"].lists("a") || st["e"].lists("orphan") {
		t.Fatalf("an orphan from the page: %+v (version %d)", st, all["orphan"].Version)
	}
	r := agentPartial(t, s, "pairs-orph-agent01", puck, block, label("g", "f", 0, 0, false))
	st = pairsOf(t, s, block)
	if st["g"].IsDeleted || !st["f"].lists("g") || !slices.Equal(r.Blocks[0].Repaired, []string{"f"}) {
		t.Fatalf("an unlisted label: %+v, repaired %v", st, r.Blocks[0].Repaired)
	}
}

// Keys as fractional-indexing's generateKeyBetween(key, null) makes them.
func TestIndexAfter(t *testing.T) {
	for key, want := range map[string]string{"": "a0", "a0": "a1", "a18": "a2", "az": "b00", "b0z": "b10", "Zz": "a0", "Yzz": "Z0", "zzzzzzzzzzzzzzzzzzzzzzzzzzz": "", "!": ""} {
		if got := indexAfter(key); got != want {
			t.Errorf("indexAfter(%q) = %q, want %q", key, got, want)
		}
	}
}

// An agent's element keeps an index: the stored one when the agent leaves
// it out, or one above the board's highest for a new element, so pages
// never re-index it at a new version (#419).
func TestAgentElementsKeepAnIndex(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	puck, block := newPairBoard(t, s, "index-create-00001", el("p", "rectangle", 0, 0, false, map[string]any{"index": "a5"}), el("q", "rectangle", 0, 0, false, nil))
	agentPartial(t, s, "index-agent-000001", puck, block, el("p", "rectangle", 0, 0, false, map[string]any{"x": 40}), el("r", "rectangle", 0, 0, false, nil), el("p2", "ellipse", 0, 0, false, nil), el("q", "rectangle", 0, 0, true, nil))
	st := pairsOf(t, s, block)
	for id, want := range map[string]string{"p": "a5", "q": "a6", "r": "a7", "p2": "a8"} {
		if st[id].Index == nil || *st[id].Index != want {
			t.Errorf("%s: index %v, want %s", id, st[id].Index, want)
		}
	}
	// Sent back unchanged without its index, it isn't a change.
	if r := agentPartial(t, s, "index-agent-000002", puck, block, el("r", "rectangle", 0, 0, false, nil)); *r.Blocks[0].ElementsApplied != 0 {
		t.Fatalf("an unchanged element sent without its index: %+v", r.Blocks[0])
	}
}

// A label deleted alone leaves its shape listing it; a label added later
// takes the list's first text entry, which Excalidraw reads as the label,
// with the stale entry dropped (#419 self-review).
func TestBoardPairsDropStaleEntries(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	puck, block := newPairBoard(t, s, "pairs-stale-create", shapeListing("e", 0, 0, false, "a"), label("a", "e", 0, 0, false))
	agentPartial(t, s, "pairs-stale-agent1", puck, block, label("a", "e", 0, 0, true))
	if st := pairsOf(t, s, block); !st["e"].lists("a") {
		t.Fatalf("the shape no longer lists the deleted label, so this test proves nothing: %+v", st["e"])
	}
	r := agentPartial(t, s, "pairs-stale-agent2", puck, block, label("b", "e", 0, 0, false))
	st := pairsOf(t, s, block)
	if len(st["e"].BoundElements) != 1 || st["e"].BoundElements[0].ID != "b" || !slices.Equal(r.Blocks[0].Repaired, []string{"e"}) {
		t.Fatalf("the shape's list: %+v, repaired %v", st["e"], r.Blocks[0].Repaired)
	}
}

// A write that deletes a shape frees a label naming it that the shape
// never listed (an orphan 3.4 stored).
func TestBoardPairsFreeAnUnlistedLabelOfADeletedShape(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	puck, block := newPairBoard(t, s, "pairs-unlst-create", shapeListing("e", 0, 0, false, "a"), label("a", "e", 0, 0, false))
	// Plant the orphan as 3.4 stored it, past the rule.
	err := s.store.withLock(func() error {
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		if err := s.store.db.record(tx, s.author, s.writeTime()); err != nil {
			return err
		}
		return putElement(tx, block, 1, "orphan", 1, 1, false, label("orphan", "e", 1, 1, false).JSON)
	})
	if err != nil {
		t.Fatal(err)
	}
	r := agentPartial(t, s, "pairs-unlst-agent1", puck, block, shapeListing("e", 0, 0, true, "a"))
	st := pairsOf(t, s, block)
	if st["orphan"].ContainerID != nil || st["a"].ContainerID != nil || !slices.Equal(r.Blocks[0].Repaired, []string{"a", "orphan"}) {
		t.Fatalf("labels of a deleted shape: %+v, repaired %v", st, r.Blocks[0].Repaired)
	}
}

// An index that isn't a fractional key neither stands nor stops later
// assignment (#419 self-review).
func TestAgentInvalidIndexIsReplaced(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	puck, block := newPairBoard(t, s, "index-bad-create01", el("p", "rectangle", 0, 0, false, map[string]any{"index": "a3"}))
	agentPartial(t, s, "index-bad-agent001", puck, block, el("x", "rectangle", 0, 0, false, map[string]any{"index": "zz"}), el("y", "rectangle", 0, 0, false, nil))
	st := pairsOf(t, s, block)
	for id, want := range map[string]string{"x": "a4", "y": "a5"} {
		if st[id].Index == nil || *st[id].Index != want {
			t.Errorf("%s: index %v, want %s", id, st[id].Index, want)
		}
	}
	for key, want := range map[string]bool{"a0": true, "a0V": true, "b00": true, "Zz": true, "zz": false, "a": false, "a10": false, "a!": false, "": false} {
		if validIndex(key) != want {
			t.Errorf("validIndex(%q) != %v", key, want)
		}
	}
}

// An agent that leaves indexes out isn't in conflict with a page that
// moved an element's index (and more) after base_seq, in a partial save or
// a whole one that keeps what it read (#419 self-review).
func TestOmittedIndexIsNotAConflict(t *testing.T) {
	for _, partial := range []bool{true, false} {
		s := sqliteService(t)
		nameBounty(t, s, orchard)
		puck, block := newPairBoard(t, s, "index-cfl-create01", el("p", "rectangle", 0, 0, false, nil), el("q", "rectangle", 0, 0, false, nil))
		base := boardSeq(t, s, puck)
		read := boardState(t, s, block)
		var pm map[string]any
		_ = json.Unmarshal([]byte(read["p"].JSON), &pm)
		pm["index"], pm["x"] = "a0V", 77
		if _, err := s.ApplyBoardEdits(puck, block, []BoardElement{el("p", "rectangle", read["p"].Version+1, 3, false, pm)}, nil); err != nil {
			t.Fatal(err)
		}
		raws, checked := agentScene(el("p", "rectangle", 0, 0, false, nil), el("q", "rectangle", 0, 0, false, nil))
		r, err := s.Typed().SavePuckIdempotent(fmt.Sprintf("index-cfl-agent-%v", partial), PuckWrite{PuckID: puck, Blocks: []BlockWrite{{BlockID: block, BaseSeq: &base, Partial: partial, Elements: raws, Board: checked}}})
		if err != nil || len(r.Blocks[0].Conflicts) != 0 || *r.Blocks[0].ElementsApplied != 0 {
			t.Fatalf("partial %v: %+v %v", partial, r.Blocks, err)
		}
		if st := pairsOf(t, s, block); st["p"].Index == nil || *st["p"].Index != "a0V" {
			t.Fatalf("partial %v: the page's index: %+v", partial, st["p"])
		}
	}
}

// A write's pair rule decodes what it judges, not the board: on a large
// board a one-element delete decodes as few elements as a one-element
// move, and still frees a label naming what it deletes that nothing
// lists (#419 code review M1: every delete decoded every element, about
// three times a move's cost at 9,000 elements). Counts, not times.
func TestBoardPairsDecodeOnlyWhatTheyJudge(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	els := []BoardElement{shapeListing("e", 0, 0, false, "a"), label("a", "e", 0, 0, false)}
	for i := range 3000 {
		els = append(els, el(fmt.Sprintf("r%d", i), "rectangle", 0, 0, false, map[string]any{"index": fmt.Sprintf("a%d", i%10)}))
	}
	puck, block := newPairBoard(t, s, "pairs-cost-create1", els...)
	// An unlisted label naming r7, as 3.4 could store it.
	err := s.store.withLock(func() error {
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		if err := s.store.db.record(tx, s.author, s.writeTime()); err != nil {
			return err
		}
		if err := putElement(tx, block, 1, "loose", 1, 1, false, label("loose", "r7", 1, 1, false).JSON); err != nil {
			return err
		}
		// An arrow binding r9, which doesn't list it, as 3.5 could store
		// it (#425).
		return putElement(tx, block, 1, "bound", 1, 1, false, arrowEl("bound", "arrow", "r9", "", nil).JSON)
	})
	if err != nil {
		t.Fatal(err)
	}
	st := boardState(t, s, block)
	edit := func(e BoardElement) int64 {
		before := pairViews.Load()
		if _, err := s.ApplyBoardEdits(puck, block, []BoardElement{e}, nil); err != nil {
			t.Fatal(err)
		}
		return pairViews.Load() - before
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(st["r5"].JSON), &m)
	m["x"] = 99
	move := edit(el("r5", "rectangle", st["r5"].Version+1, 2, false, m))
	del := edit(el("r7", "rectangle", st["r7"].Version+1, 2, true, nil))
	if del > move+2 || del > 10 {
		t.Fatalf("a delete decoded %d elements, a move %d", del, move)
	}
	if p := pairsOf(t, s, block); p["loose"].ContainerID != nil || p["loose"].IsDeleted {
		t.Fatalf("the label naming the deleted shape: %+v", p["loose"])
	}
	// Deleting the shape an unlisted arrow binds finds the arrow by the
	// stored JSON's elementId bytes, decoding only it (#425).
	unbind := edit(el("r9", "rectangle", st["r9"].Version+1, 2, true, nil))
	if unbind > move+3 || unbind > 10 {
		t.Fatalf("a delete that unbinds decoded %d elements, a move %d", unbind, move)
	}
	if a := arrowsOf(t, s, block)["bound"]; a.start() != "" {
		t.Fatalf("the arrow binding the deleted shape: %+v", a)
	}
}

// An agent index another element holds, stored or sent in the same
// write, is replaced like an invalid one, so pages never re-index either
// (#419 code review L1).
func TestAgentDuplicateIndexIsReplaced(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	puck, block := newPairBoard(t, s, "index-dup-create01", el("keep", "rectangle", 0, 0, false, map[string]any{"index": "a1"}), el("top", "rectangle", 0, 0, false, map[string]any{"index": "a4"}))
	agentPartial(t, s, "index-dup-agent001", puck, block,
		el("dup1", "rectangle", 0, 0, false, map[string]any{"index": "a5"}),
		el("dup2", "rectangle", 0, 0, false, map[string]any{"index": "a5"}),
		el("dup3", "rectangle", 0, 0, false, map[string]any{"index": "a1"}))
	st := pairsOf(t, s, block)
	for id, want := range map[string]string{"keep": "a1", "dup1": "a5", "dup2": "a6", "dup3": "a7"} {
		if st[id].Index == nil || *st[id].Index != want {
			t.Errorf("%s: index %v, want %s", id, st[id].Index, want)
		}
	}
	// An element sent back with the index it holds keeps it.
	if r := agentPartial(t, s, "index-dup-agent002", puck, block, el("dup2", "rectangle", 0, 0, false, map[string]any{"index": "a6"})); *r.Blocks[0].ElementsApplied != 0 {
		t.Fatalf("resent with its own index: %+v", r.Blocks[0])
	}
}
