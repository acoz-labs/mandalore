package memory

import (
	"fmt"
	"testing"
)

// The free-text hint (#425, the requester's ruling R6).

func freeText(id string, x, y, w, h float64) BoardElement {
	m := map[string]any{"text": "Plan", "x": x, "y": y, "index": "t" + id}
	if w > 0 {
		m["width"], m["height"] = w, h
	}
	return el(id, "text", 1, 1, false, m)
}

func shapeAt(id, typ string, x, y, w, h float64, extra map[string]any) BoardElement {
	m := map[string]any{"x": x, "y": y, "width": w, "height": h, "index": "s" + id}
	for k, v := range extra {
		m[k] = v
	}
	return el(id, typ, 1, 1, false, m)
}

func hintsOf(r PuckReceipt) string {
	out := ""
	for _, h := range r.Blocks[0].Hints {
		out += h.Element + ">" + h.Shape + " "
	}
	return out
}

// The scan reads top-level keys only (plan review M3): a shape's
// boundElements entries and an image's crop come first in the checker's
// sorted JSON and carry keys of the same names.
func TestHintReadsTopLevelKeys(t *testing.T) {
	listing := `{"angle":0,"boundElements":[{"id":"x","type":"arrow"},{"id":"l","type":"text"}],"height":40,"id":"s","isDeleted":false,"type":"rectangle","width":80,"x":10,"y":20}`
	if b := readHintBox(listing); b.typ != "rectangle" || b.x != 10 || b.w != 80 || b.h != 40 {
		t.Fatalf("a shape listing bound elements: %+v", b)
	}
	cropped := `{"crop":{"height":1,"naturalHeight":2,"naturalWidth":2,"width":1,"x":500,"y":500},"height":30,"id":"i","type":"image","width":30,"x":1,"y":2}`
	if b := readHintBox(cropped); b.typ != "image" || b.x != 1 || b.y != 2 || b.w != 30 {
		t.Fatalf("an image with crop: %+v", b)
	}
	tricky := `{"containerId":null,"text":"a \"type\":\"arrow\", {[","type":"text","x":3,"y":4}`
	if b := readHintBox(tricky); b.typ != "text" || b.container != "" || b.x != 3 || b.y != 4 {
		t.Fatalf("a text whose text looks like keys: %+v", b)
	}
}

func TestFreeTextHints(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	puck, block := newPairBoard(t, s, "hints-create-01",
		shapeAt("big", "rectangle", 0, 0, 400, 300, nil),
		shapeAt("box", "ellipse", 100, 100, 120, 60, map[string]any{"boundElements": []map[string]any{{"id": "z", "type": "arrow"}}}),
		shapeAt("tilt", "diamond", 600, 0, 200, 200, map[string]any{"angle": 0.5}))
	// Inside a stored shape (the innermost named), stored as sent.
	r := agentPartial(t, s, "hints-inside-01", puck, block, freeText("t1", 110, 110, 60, 20))
	if got := hintsOf(r); got != "t1>box " || r.Blocks[0].HintCount != 1 {
		t.Fatalf("inside: %q", got)
	}
	if st := boardState(t, s, block)["t1"]; st.JSON == "" || arrowsOf(t, s, block)["t1"].ContainerID != "" {
		t.Fatalf("the hinted text was changed: %s", st.JSON)
	}
	// Outside every shape, in a rotated one, or a label: no hint.
	r = agentPartial(t, s, "hints-none-01", puck, block, freeText("t2", 900, 900, 60, 20), freeText("t3", 650, 50, 20, 20),
		label("t4", "box", 1, 1, false))
	if got := hintsOf(r); got != "" {
		t.Fatalf("outside, rotated or bound: %q", got)
	}
	// A shape and a text over it saved together (plan review M4).
	r = agentPartial(t, s, "hints-together-01", puck, block, shapeAt("new", "rectangle", 1000, 0, 100, 100, nil), freeText("t5", 1010, 10, 50, 20))
	if got := hintsOf(r); got != "t5>new " {
		t.Fatalf("saved together: %q", got)
	}
	// The write moves the shape off its text: no hint.
	st := boardState(t, s, block)["new"]
	moved := shapeAt("new", "rectangle", 3000, 0, 100, 100, nil)
	moved.Version = st.Version
	r = agentPartial(t, s, "hints-moved-01", puck, block, moved, freeText("t5", 1010, 10, 50, 20))
	if got := hintsOf(r); got != "" {
		t.Fatalf("shape moved off: %q", got)
	}
	// A text without a size is its point (plan review L4).
	r = agentPartial(t, s, "hints-point-01", puck, block, freeText("t6", 380, 280, 0, 0), freeText("t7", 390, 290, 30, 30))
	if got := hintsOf(r); got != "t6>big " {
		t.Fatalf("a point and an overhanging box: %q", got)
	}
}

// The hint reads nothing of the board for a save without free text, and
// each element once for one with (the cost guard).
func TestHintCost(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	els := []BoardElement{}
	for i := range 3000 {
		els = append(els, shapeAt(fmt.Sprintf("r%d", i), "rectangle", float64(i*50), 0, 40, 30, nil))
	}
	puck, block := newPairBoard(t, s, "hints-cost-01", els...)
	before := hintScans.Load()
	agentPartial(t, s, "hints-cost-02", puck, block, shapeAt("r1", "rectangle", 60, 0, 40, 30, nil))
	if n := hintScans.Load() - before; n != 1 {
		t.Fatalf("a save without free text read %d elements; only its own one", n)
	}
	before = hintScans.Load()
	agentPartial(t, s, "hints-cost-03", puck, block, freeText("t", 5, 5, 10, 10), freeText("u", 55, 5, 10, 10))
	if n := hintScans.Load() - before; n != 2+2+3000 {
		t.Fatalf("a save with two free texts read %d elements; want each once (%d)", n, 2+2+3000)
	}
}
