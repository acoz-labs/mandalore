package memory

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
)

// The arrow pair rule's table (#425; docs/changes/425-structured-boards/
// plan.md, "The arrow pair rule"), each row through an agent's write and a
// page's.

func binding(id string) map[string]any {
	return map[string]any{"elementId": id, "focus": 0, "gap": 4}
}

// arrowEl is an arrow (or a line) from start to end; "" is unbound.
func arrowEl(id, typ, start, end string, extra map[string]any) BoardElement {
	m := map[string]any{"points": [][]float64{{0, 0}, {100, 0}}, "width": 100, "index": "c" + id}
	if start != "" {
		m["startBinding"] = binding(start)
	}
	if end != "" {
		m["endBinding"] = binding(end)
	}
	for k, v := range extra {
		m[k] = v
	}
	return el(id, typ, 1, 1, false, m)
}

// box is a shape listing the given entries ("a:id" an arrow, "t:id" a text).
func box(id, typ string, entries ...string) BoardElement {
	list := []map[string]any{}
	for _, e := range entries {
		kind := map[byte]string{'a': "arrow", 't': "text"}[e[0]]
		list = append(list, map[string]any{"id": e[2:], "type": kind})
	}
	return el(id, typ, 1, 1, false, map[string]any{"boundElements": list, "index": "b" + id, "width": 80, "height": 40})
}

type arrowState struct {
	Type         string `json:"type"`
	IsDeleted    bool   `json:"isDeleted"`
	ContainerID  string `json:"containerId"`
	StartBinding *struct {
		ElementID string `json:"elementId"`
	} `json:"startBinding"`
	EndBinding *struct {
		ElementID string `json:"elementId"`
	} `json:"endBinding"`
	BoundElements []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	} `json:"boundElements"`
	Version int64 `json:"version"`
}

func (a arrowState) start() string {
	if a.StartBinding == nil {
		return ""
	}
	return a.StartBinding.ElementID
}

func (a arrowState) end() string {
	if a.EndBinding == nil {
		return ""
	}
	return a.EndBinding.ElementID
}

func (a arrowState) list() []string {
	var out []string
	for _, b := range a.BoundElements {
		out = append(out, b.Type[:1]+":"+b.ID)
	}
	return out
}

func arrowsOf(t *testing.T, s *Service, block string) map[string]arrowState {
	t.Helper()
	out := map[string]arrowState{}
	for id, e := range boardState(t, s, block) {
		var a arrowState
		if err := json.Unmarshal([]byte(e.JSON), &a); err != nil {
			t.Fatal(err)
		}
		out[id] = a
	}
	return out
}

var writers = []string{"agent", "page"}

// arrowBoard saves els to a new board, by an agent's create or a page's edit
// of an empty board, and returns the board and what the agent's receipt
// listed as repaired (nil for the page, which has no receipt list).
func arrowBoard(t *testing.T, s *Service, by, key string, els ...BoardElement) (string, map[string]arrowState, []string) {
	t.Helper()
	nameBounty(t, s, orchard)
	if by == "agent" {
		raws, checked := agentScene(els...)
		r, err := s.Typed().SavePuckIdempotent(key, PuckWrite{Scope: &orchard, Title: str("Arrows"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
		if err != nil {
			t.Fatal(err)
		}
		block := r.Blocks[0].BlockID
		return block, arrowsOf(t, s, block), r.Blocks[0].Repaired
	}
	puck, block := newPairBoard(t, s, key)
	if _, err := s.ApplyBoardEdits(puck, block, els, nil); err != nil {
		t.Fatal(err)
	}
	return block, arrowsOf(t, s, block), nil
}

func TestArrowBindsAShapeThatDoesntListIt(t *testing.T) {
	for _, by := range writers {
		s := sqliteService(t)
		_, st, rep := arrowBoard(t, s, by, "arrows-unlisted-"+by, box("a", "rectangle"), box("b", "ellipse", "a:x"), arrowEl("x", "arrow", "a", "b", nil))
		if !slices.Equal(st["a"].list(), []string{"a:x"}) || !slices.Equal(st["b"].list(), []string{"a:x"}) || st["x"].start() != "a" || st["x"].end() != "b" {
			t.Fatalf("%s: %+v", by, st)
		}
		if by == "agent" && !slices.Equal(rep, []string{"a"}) {
			t.Fatalf("repaired %v", rep)
		}
	}
}

func TestShapeListsAnArrowThatDoesntBindIt(t *testing.T) {
	for _, by := range writers {
		s := sqliteService(t)
		_, st, rep := arrowBoard(t, s, by, "arrows-stale-"+by, box("a", "rectangle", "a:x", "t:lab"), box("b", "rectangle", "a:x"),
			arrowEl("x", "arrow", "", "b", nil), label("lab", "a", 1, 1, false))
		if !slices.Equal(st["a"].list(), []string{"t:lab"}) || st["x"].start() != "" || !slices.Equal(st["b"].list(), []string{"a:x"}) {
			t.Fatalf("%s: %+v", by, st)
		}
		if by == "agent" && !slices.Equal(rep, []string{"a"}) {
			t.Fatalf("repaired %v", rep)
		}
	}
}

func TestBindingToAMissingElement(t *testing.T) {
	for _, by := range writers {
		s := sqliteService(t)
		_, st, rep := arrowBoard(t, s, by, "arrows-missing-"+by, box("a", "rectangle", "a:x", "a:ghost-arrow"), arrowEl("x", "arrow", "a", "ghost", nil))
		switch by {
		case "agent": // dropped and reported; the entry for a missing arrow goes
			if st["x"].end() != "" || !slices.Equal(st["a"].list(), []string{"a:x"}) || !slices.Equal(rep, []string{"a", "x"}) {
				t.Fatalf("agent: %+v repaired %v", st, rep)
			}
		case "page": // never stored: kept as sent, on both sides
			if st["x"].end() != "ghost" || !slices.Equal(st["a"].list(), []string{"a:x", "a:ghost-arrow"}) {
				t.Fatalf("page: %+v", st)
			}
		}
	}
}

func TestBindingToADeletedElement(t *testing.T) {
	for _, by := range writers {
		s := sqliteService(t)
		nameBounty(t, s, orchard)
		puck, block := newPairBoard(t, s, "arrows-deleted-"+by, box("gone", "rectangle"), box("a", "rectangle"))
		gone := boardState(t, s, block)["gone"]
		if _, err := s.ApplyBoardEdits(puck, block, []BoardElement{el("gone", "rectangle", gone.Version+1, 1, true, nil)}, nil); err != nil {
			t.Fatal(err)
		}
		els := []BoardElement{arrowEl("x", "arrow", "a", "gone", nil)}
		var rep []string
		if by == "agent" {
			rep = agentPartial(t, s, "arrows-deleted-w-"+by, puck, block, els...).Blocks[0].Repaired
		} else if _, err := s.ApplyBoardEdits(puck, block, els, nil); err != nil {
			t.Fatal(err)
		}
		st := arrowsOf(t, s, block)
		if st["x"].end() != "" || st["x"].start() != "a" || !slices.Equal(st["a"].list(), []string{"a:x"}) {
			t.Fatalf("%s: %+v", by, st)
		}
		if by == "agent" && !slices.Equal(rep, []string{"a", "x"}) {
			t.Fatalf("repaired %v", rep)
		}
	}
}

func TestBindingToAnUnbindableElement(t *testing.T) {
	for _, by := range writers {
		s := sqliteService(t)
		_, st, _ := arrowBoard(t, s, by, "arrows-unbindable-"+by,
			arrowEl("ln", "line", "", "", nil), el("fd", "freedraw", 1, 1, false, map[string]any{"points": [][]float64{{0, 0}}}),
			arrowEl("y", "arrow", "", "", nil),
			arrowEl("x1", "arrow", "ln", "fd", nil), arrowEl("x2", "arrow", "y", "x2", nil))
		for _, id := range []string{"x1", "x2"} {
			if st[id].start() != "" || st[id].end() != "" {
				t.Fatalf("%s: %s kept %q %q", by, id, st[id].start(), st[id].end())
			}
		}
	}
}

func TestBindingToALabelMovesToItsContainer(t *testing.T) {
	for _, by := range writers {
		s := sqliteService(t)
		_, st, rep := arrowBoard(t, s, by, "arrows-label-"+by, box("a", "rectangle", "t:lab"), label("lab", "a", 1, 1, false),
			box("b", "rectangle", "a:x"), arrowEl("x", "arrow", "lab", "b", nil))
		if st["x"].start() != "a" || !slices.Equal(st["a"].list(), []string{"t:lab", "a:x"}) {
			t.Fatalf("%s: %+v", by, st)
		}
		if by == "agent" && !slices.Equal(rep, []string{"a", "x"}) {
			t.Fatalf("repaired %v", rep)
		}
	}
}

func TestBindingsOnALineAreDropped(t *testing.T) {
	for _, by := range writers {
		s := sqliteService(t)
		_, st, rep := arrowBoard(t, s, by, "arrows-line-"+by, box("a", "rectangle", "a:ln"), arrowEl("ln", "line", "a", "a", nil))
		if st["ln"].start() != "" || st["ln"].end() != "" || len(st["a"].list()) != 0 {
			t.Fatalf("%s: %+v", by, st)
		}
		if by == "agent" && !slices.Equal(rep, []string{"a", "ln"}) {
			t.Fatalf("repaired %v", rep)
		}
	}
}

func TestListEntriesNamingNoArrow(t *testing.T) {
	for _, by := range writers {
		s := sqliteService(t)
		_, st, _ := arrowBoard(t, s, by, "arrows-entries-"+by, box("a", "rectangle", "a:r", "a:x", "a:x", "t:lab", "t:lab"), box("r", "rectangle"),
			label("lab", "a", 1, 1, false), arrowEl("x", "arrow", "a", "", nil))
		if !slices.Equal(st["a"].list(), []string{"a:x", "t:lab"}) {
			t.Fatalf("%s: %v", by, st["a"].list())
		}
	}
}

func TestBothEndsOnOneShapeListItOnce(t *testing.T) {
	for _, by := range writers {
		s := sqliteService(t)
		_, st, _ := arrowBoard(t, s, by, "arrows-loop-"+by, box("a", "rectangle"), arrowEl("x", "arrow", "a", "a", nil))
		if !slices.Equal(st["a"].list(), []string{"a:x"}) || st["x"].start() != "a" || st["x"].end() != "a" {
			t.Fatalf("%s: %+v", by, st)
		}
	}
}

func TestBindingToAFullListIsDropped(t *testing.T) {
	for _, by := range writers {
		s := sqliteService(t)
		var entries []string
		els := []BoardElement{}
		for i := range BoardListItems {
			id := fmt.Sprintf("f%03d", i)
			entries = append(entries, "a:"+id)
			els = append(els, arrowEl(id, "arrow", "a", "", nil))
		}
		els = append(els, box("a", "rectangle", entries...), arrowEl("x", "arrow", "", "a", nil))
		_, st, rep := arrowBoard(t, s, by, "arrows-full-"+by, els...)
		if st["x"].end() != "" || len(st["a"].list()) != BoardListItems {
			t.Fatalf("%s: end %q, %d listed", by, st["x"].end(), len(st["a"].list()))
		}
		if by == "agent" && !slices.Equal(rep, []string{"x"}) {
			t.Fatalf("repaired %v", rep)
		}
	}
}

func TestFreeTextAndElbowEndpoints(t *testing.T) {
	for _, by := range writers {
		s := sqliteService(t)
		note := el("note", "text", 1, 1, false, map[string]any{"text": "a note", "index": "anote"})
		_, st, rep := arrowBoard(t, s, by, "arrows-free-"+by, note, box("b", "rectangle", "a:x"), arrowEl("x", "arrow", "note", "b", map[string]any{"elbowed": true}))
		if st["x"].start() != "note" || !slices.Equal(st["note"].list(), []string{"a:x"}) {
			t.Fatalf("%s: %+v", by, st)
		}
		if by == "agent" && !slices.Equal(rep, []string{"note"}) {
			t.Fatalf("repaired %v (the elbow arrow without fixedPoint is kept as sent)", rep)
		}
	}
}

// An arrow that is also a caption's container, repaired by both rules in
// one write, is one write: one board_changes row and one version on.
func TestCaptionedArrowRepairedOnce(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	puck, block := newPairBoard(t, s, "arrows-caption-create", box("a", "rectangle"), box("b", "rectangle"))
	// The arrow lists a, not its caption, though the caption names it; it
	// binds a and b, which don't list it: both rules repair.
	r := agentPartial(t, s, "arrows-caption-write", puck, block,
		arrowEl("x", "arrow", "a", "b", map[string]any{"boundElements": []map[string]any{{"id": "a", "type": "arrow"}}}), label("cap", "x", 1, 1, false))
	st := arrowsOf(t, s, block)
	if !slices.Equal(st["x"].list(), []string{"t:cap"}) || !slices.Equal(st["a"].list(), []string{"a:x"}) || !slices.Equal(st["b"].list(), []string{"a:x"}) {
		t.Fatalf("%+v", st)
	}
	if !slices.Equal(r.Blocks[0].Repaired, []string{"a", "b", "x"}) {
		t.Fatalf("repaired %v", r.Blocks[0].Repaired)
	}
	var rows int
	s.store.db.db.Reader().QueryRow("SELECT count(*) FROM board_changes WHERE block_id = ? AND element_id = 'x'", block).Scan(&rows)
	if rows != 1 || st["x"].Version != 2 {
		t.Fatalf("the arrow: %d rows, version %d", rows, st["x"].Version)
	}
}

// A delete finds the arrows bound to what it deletes, listed or not; an
// arrow deleted or moved leaves the lists it was in.
func TestDeletesAndMovesKeepPairs(t *testing.T) {
	for _, by := range writers {
		s := sqliteService(t)
		nameBounty(t, s, orchard)
		puck, block := newPairBoard(t, s, "arrows-moves-"+by, box("a", "rectangle"), box("b", "rectangle"), box("c", "rectangle"),
			arrowEl("x", "arrow", "a", "b", nil), arrowEl("y", "arrow", "c", "", nil))
		// y binds c while c doesn't list it, as 3.5 could store it.
		cnow := boardState(t, s, block)["c"]
		plant(t, s, block, 1000, el("c", "rectangle", cnow.Version+1, 9, false, map[string]any{"boundElements": []any{}, "index": "bc"}))
		write := func(key string, els ...BoardElement) {
			t.Helper()
			if by == "agent" {
				agentPartial(t, s, key, puck, block, els...)
				return
			}
			if _, err := s.ApplyBoardEdits(puck, block, els, nil); err != nil {
				t.Fatal(err)
			}
		}
		st := boardState(t, s, block)
		x := arrowEl("x", "arrow", "a", "c", nil) // moved from b to c
		x.Version, x.Nonce = st["x"].Version+1, 5
		x.JSON = el("x", "arrow", x.Version, 5, false, map[string]any{"points": [][]float64{{0, 0}, {100, 0}}, "width": 100, "index": "cx",
			"startBinding": binding("a"), "endBinding": binding("c")}).JSON
		write("arrows-moves-1-"+by, x)
		got := arrowsOf(t, s, block)
		if len(got["b"].list()) != 0 || !slices.Contains(got["c"].list(), "a:x") {
			t.Fatalf("%s: moved arrow: b %v, c %v", by, got["b"].list(), got["c"].list())
		}
		st = boardState(t, s, block)
		write("arrows-moves-2-"+by, el("c", "rectangle", st["c"].Version+1, 6, true, nil))
		got = arrowsOf(t, s, block)
		if got["y"].start() != "" || got["x"].end() != "" || got["x"].start() != "a" {
			t.Fatalf("%s: after deleting c: y %q, x %q-%q", by, got["y"].start(), got["x"].start(), got["x"].end())
		}
		st = boardState(t, s, block)
		write("arrows-moves-3-"+by, el("x", "arrow", st["x"].Version+1, 7, true, nil))
		if l := arrowsOf(t, s, block)["a"].list(); len(l) != 0 {
			t.Fatalf("%s: a still lists the deleted arrow: %v", by, l)
		}
	}
}

// repaired lists the first 100 and repaired_count counts them all (#425
// plan prep P7).
func TestRepairedIsCapped(t *testing.T) {
	s := sqliteService(t)
	var els []BoardElement
	for i := range 150 {
		id := fmt.Sprintf("s%03d", i)
		els = append(els, box(id, "rectangle"), arrowEl("x"+id, "arrow", id, "", nil))
	}
	nameBounty(t, s, orchard)
	raws, checked := agentScene(els...)
	r, err := s.Typed().SavePuckIdempotent("arrows-cap-01", PuckWrite{Scope: &orchard, Title: str("Arrows"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	if err != nil {
		t.Fatal(err)
	}
	if b := r.Blocks[0]; len(b.Repaired) != 100 || b.RepairedCount != 150 || b.Repaired[0] != "s000" {
		t.Fatalf("repaired %d listed, %d counted", len(b.Repaired), b.RepairedCount)
	}
}

// Two new arrows bound to a shape with one free slot: the first takes it,
// the second's binding is dropped and reported, so no half-pair is stored
// (#425 self-review, finding 1). A list holding a stale entry counts as
// it will stand once cleaned, so an arrow that fits keeps its binding
// (finding 2).
func TestFullListCountsTheWriteAndTheCleanedList(t *testing.T) {
	for _, by := range writers {
		s := sqliteService(t)
		var entries []string
		els := []BoardElement{}
		for i := range BoardListItems - 1 {
			id := fmt.Sprintf("f%03d", i)
			entries = append(entries, "a:"+id)
			els = append(els, arrowEl(id, "arrow", "a", "", nil))
		}
		two := append(slices.Clone(els), box("a", "rectangle", entries...), arrowEl("x", "arrow", "", "a", nil), arrowEl("y", "arrow", "", "a", nil))
		_, st, rep := arrowBoard(t, s, by, "arrows-last-slot-"+by, two...)
		if len(st["a"].list()) != BoardListItems || !slices.Contains(st["a"].list(), "a:x") || st["x"].end() != "a" || st["y"].end() != "" {
			t.Fatalf("%s: x ends at %q, y at %q, a lists %d (x: %v)", by, st["x"].end(), st["y"].end(), len(st["a"].list()), slices.Contains(st["a"].list(), "a:x"))
		}
		if by == "agent" && !slices.Equal(rep, []string{"a", "y"}) {
			t.Fatalf("repaired %v", rep)
		}
		s = sqliteService(t)
		// The stale entry names a deleted arrow: a page keeps an entry naming
		// an arrow the board never stored (it may hold it aside).
		ghost := append(slices.Clone(els), box("a", "rectangle", append(slices.Clone(entries), "a:ghost")...), arrowEl("x", "arrow", "", "a", nil),
			el("ghost", "arrow", 1, 1, true, map[string]any{"index": "cghost"}))
		_, st, rep = arrowBoard(t, s, by, "arrows-stale-slot-"+by, ghost...)
		if st["x"].end() != "a" || len(st["a"].list()) != BoardListItems || slices.Contains(st["a"].list(), "a:ghost") {
			t.Fatalf("%s: x ends at %q, a lists %d", by, st["x"].end(), len(st["a"].list()))
		}
		if by == "agent" && !slices.Equal(rep, []string{"a"}) {
			t.Fatalf("repaired %v", rep)
		}
	}
}

// A page keeps an arrow's binding to an element it holds aside (review
// M5). An agent write that touches only the arrow's other shape reaches
// the arrow through that shape's list and keeps the binding: the
// agent-write drop applies to arrows the agent sent (#425 self-review,
// finding 3).
func TestAgentWriteBesideAHeldAsideBinding(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	puck, block := newPairBoard(t, s, "arrows-held-create")
	if _, err := s.ApplyBoardEdits(puck, block, []BoardElement{box("a", "rectangle", "a:x"), arrowEl("x", "arrow", "a", "held", nil)}, nil); err != nil {
		t.Fatal(err)
	}
	if st := arrowsOf(t, s, block); st["x"].end() != "held" {
		t.Fatalf("the page's binding to a held-aside element: %q", st["x"].end())
	}
	r := agentPartial(t, s, "arrows-held-recolour", puck, block, el("a", "rectangle", 1, 1, false, map[string]any{"boundElements": []map[string]any{{"id": "x", "type": "arrow"}},
		"index": "ba", "width": 80, "height": 40, "strokeColor": "#e03131"}))
	st := arrowsOf(t, s, block)
	if st["x"].start() != "a" || st["x"].end() != "held" || len(r.Blocks[0].Repaired) != 0 {
		t.Fatalf("after the agent's recolour: x %q -> %q, repaired %v", st["x"].start(), st["x"].end(), r.Blocks[0].Repaired)
	}
}

// The list pass reads each target's own binding arrows, so a write's cost
// grows with its size, not its square (#426 code review M1: it read every
// judged arrow for every judged element, 6.7 s at 4,000 shapes and 4,000
// arrows). Counts, not times: n shapes each bound by one arrow it lists,
// at n and 2n.
func TestArrowRuleGrowsLinearly(t *testing.T) {
	reads := func(n int) int64 {
		var writes []boardWrite
		for i := range n {
			r, a := fmt.Sprintf("r%05d", i), fmt.Sprintf("x%05d", i)
			rj, _ := json.Marshal(map[string]any{"id": r, "type": "rectangle", "x": 0, "y": 0, "width": 80, "height": 40, "boundElements": []map[string]any{{"id": a, "type": "arrow"}}})
			aj, _ := json.Marshal(map[string]any{"id": a, "type": "arrow", "x": 0, "y": 0, "points": [][]float64{{0, 0}, {100, 0}}, "endBinding": binding(r)})
			writes = append(writes, boardWrite{id: r, version: 1, nonce: 1, raw: string(rj)}, boardWrite{id: a, version: 1, nonce: 1, raw: string(aj)})
		}
		before := binderReads.Load()
		if _, _, err := boardPairs(map[string]storedElement{}, writes, true); err != nil {
			t.Fatal(err)
		}
		return binderReads.Load() - before
	}
	small, large := reads(200), reads(400)
	if small == 0 || small > 2*200 || large > 2*small {
		t.Fatalf("the list pass read %d arrows for 200 shapes and arrows, %d for 400", small, large)
	}
}
