package server

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

func boundBox(id string, x float64, entries ...string) map[string]any {
	list := []any{}
	for _, e := range entries {
		list = append(list, map[string]any{"id": e[2:], "type": map[byte]string{'a': "arrow", 't': "text"}[e[0]]})
	}
	return map[string]any{"id": id, "type": "rectangle", "x": x, "y": 0, "width": 120, "height": 60, "boundElements": list}
}

func boundText(id, container, text string) map[string]any {
	return map[string]any{"id": id, "type": "text", "x": 0, "y": 0, "width": 80, "height": 25, "text": text, "originalText": text, "containerId": container,
		"textAlign": "center", "verticalAlign": "middle"}
}

func boundArrow(id, from, to string, entries ...string) map[string]any {
	b := func(x string) any {
		if x == "" {
			return nil
		}
		return map[string]any{"elementId": x, "focus": 0, "gap": 4}
	}
	list := []any{}
	for _, e := range entries {
		list = append(list, map[string]any{"id": e, "type": "text"})
	}
	return map[string]any{"id": id, "type": "arrow", "x": 120, "y": 30, "width": 80, "height": 0, "points": [][]float64{{0, 0}, {80, 0}},
		"startBinding": b(from), "endBinding": b(to), "boundElements": list}
}

// Acceptance 1 of #425 over MCP: a shape with a bound label, an arrow
// bound at both ends to two labelled shapes, with a caption, and a
// half-bound arrow. get returns every binding as sent, and connections
// lists both arrows with their labels; nothing was repaired.
func TestBoardConnectionsInGet(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "connections")
	nameBounties(t, sig, "orchard")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	scene := []any{
		boundBox("plan", 0, "t:plan-l", "a:x", "a:half"), boundText("plan-l", "plan", "Plan"),
		boundBox("build", 200, "t:build-l", "a:x"), boundText("build-l", "build", "Build"),
		boundArrow("x", "plan", "build", "x-cap"), boundText("x-cap", "x", "then"),
		boundArrow("half", "plan", ""),
	}
	r := okResult(t, session, "puck_save", map[string]any{"request_id": "connections-save-0001", "puck": map[string]any{"scope": orchardScope, "title": "Flow",
		"blocks": []any{map[string]any{"type": "board", "elements": scene}}}})
	blockReceipt := r["blocks"].([]any)[0].(map[string]any)
	if blockReceipt["repaired"] != nil {
		t.Fatalf("a consistent scene was repaired: %v", blockReceipt["repaired"])
	}
	got := okResult(t, session, "get", map[string]any{"id": blockReceipt["block_id"]})["block"].(map[string]any)
	byID := map[string]map[string]any{}
	for _, e := range got["elements"].([]any) {
		byID[e.(map[string]any)["id"].(string)] = e.(map[string]any)
	}
	for _, sent := range scene {
		s := sent.(map[string]any)
		for _, k := range []string{"startBinding", "endBinding", "boundElements", "containerId"} {
			want, _ := json.Marshal(s[k])
			have, _ := json.Marshal(byID[s["id"].(string)][k])
			if _, ok := s[k]; ok && string(want) != string(have) {
				t.Errorf("%s.%s: sent %s, got %s", s["id"], k, want, have)
			}
		}
	}
	conns, _ := json.Marshal(got["connections"])
	// Keys in order: the result was decoded into maps.
	want := `[{"arrow":"half","caption":null,"from":"plan","from_label":"Plan","to":null,"to_label":null},` +
		`{"arrow":"x","caption":"then","from":"plan","from_label":"Plan","to":"build","to_label":"Build"}]`
	if string(conns) != want {
		t.Fatalf("connections:\n got %s\nwant %s", conns, want)
	}
}

// connections stay within get's page budget (#425 plan prep P9): pages
// of a 10,000-element board with labels at their length cap each fit a
// tool result, list each bound arrow on the page that holds it, once,
// and together list every one. A frame read lists its own arrows, with
// labels resolved from the whole board. Built with the signet's getBlock
// on a server that isn't started: no server, no goroutines (plan review
// L3).
func TestGetConnectionsStayWithinBudget(t *testing.T) {
	plainBuildOnly(t)
	sig := testfixture.NewServerSignet(t, "connbudget")
	nameBounties(t, sig, "orchard")
	s, err := newServer(testConfig(t, sig), &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g := s.signets["/mcp"]
	long := "<&>" + strings.Repeat("é", 140) // past the 256-byte label cap; <&> escaped in JSON
	var els []map[string]any
	const shapes = 2500
	for i := range shapes {
		id := fmt.Sprintf("s%04d", i)
		entries := []string{"t:" + id + "-l", fmt.Sprintf("a:x%04d", i)}
		if i > 0 {
			entries = append(entries, fmt.Sprintf("a:x%04d", i-1))
		}
		shape := boundBox(id, float64(i*10), entries...)
		if i < 50 {
			shape["frameId"] = "fr"
		}
		els = append(els, shape, boundText(id+"-l", id, long))
		if i < shapes-1 {
			arrow := boundArrow(fmt.Sprintf("x%04d", i), id, fmt.Sprintf("s%04d", i+1), fmt.Sprintf("x%04d-c", i))
			if i < 50 {
				arrow["frameId"] = "fr"
			}
			els = append(els, arrow, boundText(fmt.Sprintf("x%04d-c", i), fmt.Sprintf("x%04d", i), long))
		}
	}
	els = append(els, map[string]any{"id": "fr", "type": "frame", "x": -50, "y": -50, "width": 600, "height": 200, "name": "First fifty"},
		map[string]any{"id": "note", "type": "text", "x": 0, "y": 900, "text": long})
	if len(els) != 10_000 {
		t.Fatalf("%d elements", len(els))
	}
	raws := make([]map[string]any, len(els))
	copy(raws, els)
	blocks := []memory.BlockWrite{{Type: "board", Elements: raws}}
	if env, ok := g.checkBoard(0, &blocks[0]); !ok {
		t.Fatalf("checking the scene: %+v", env)
	}
	scope, title := memory.Scope{Kind: "project", ID: "orchard"}, "Long chain"
	r, err := g.memory.Typed().SavePuckIdempotent("connbudget-save-01", memory.PuckWrite{Scope: &scope, Title: &title, Blocks: blocks})
	if err != nil {
		t.Fatal(err)
	}
	block := r.Blocks[0].BlockID
	read := func(page boardPage) (*BlockView, int) {
		t.Helper()
		env := g.getBlock(block, page, 0)
		raw, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > api.MaxOutputBytes {
			t.Fatalf("a page is %d bytes; the limit is %d", len(raw), api.MaxOutputBytes)
		}
		var out struct {
			OK     bool `json:"ok"`
			Result struct {
				Block BlockView `json:"block"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || !out.OK {
			t.Fatalf("a page: %s", raw[:min(len(raw), 300)])
		}
		return &out.Result.Block, len(raw)
	}
	// all reads every page of the board, or of a frame.
	all := func(frame string) (seen []string, pages, total, biggest int) {
		cursor := ""
		for {
			v, size := read(boardPage{frame: frame, cursor: cursor})
			pages++
			total += len(v.Elements)
			biggest = max(biggest, size)
			if v.Connections == nil {
				t.Fatal("a board page without connections")
			}
			onPage := map[string]bool{}
			for _, e := range v.Elements {
				var head struct{ ID string }
				_ = json.Unmarshal(e, &head)
				onPage[head.ID] = true
			}
			for _, c := range *v.Connections {
				if !onPage[c.Arrow] || c.FromLabel == nil || c.ToLabel == nil || c.Caption == nil || len(*c.Caption) > 256 {
					t.Fatalf("connection %+v on a page without its arrow, or without its labels", c)
				}
				seen = append(seen, c.Arrow)
			}
			if v.NextCursor == "" {
				return
			}
			cursor = v.NextCursor
		}
	}
	seen, pages, total, biggest := all("")
	if total != len(els) || len(seen) != shapes-1 || !slices.IsSorted(seen) || slices.Compact(slices.Clone(seen)) == nil || len(slices.Compact(slices.Clone(seen))) != shapes-1 {
		t.Fatalf("%d pages: %d of %d elements, %d connections of %d", pages, total, len(els), len(seen), shapes-1)
	}
	t.Logf("%d elements in %d pages, the largest %d bytes", total, pages, biggest)
	// The frame holds s0000–s0049 and the arrows x0000–x0049; the last
	// one ends at s0050, outside the frame, whose label is still read
	// (all checks every connection has both labels).
	inFrame, _, _, _ := all("fr")
	if len(inFrame) != 50 || inFrame[0] != "x0000" || inFrame[49] != "x0049" {
		t.Fatalf("a frame read's connections: %v", inFrame)
	}
}

// Acceptance 2 of #425 over MCP: one save whose pairs are broken both
// ways, and a binding to an element the board doesn't have. The receipt
// lists every element the server changed, with repaired_count; get shows
// both halves of each pair; the binding to nothing is dropped. A free
// text saved wholly inside a shape comes back as a hint and is stored as
// sent.
func TestPuckSaveRepairsArrowPairs(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "arrowpairs")
	nameBounties(t, sig, "orchard")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	note := map[string]any{"id": "note", "type": "text", "x": 410, "y": 10, "width": 60, "height": 25, "text": "inside", "originalText": "inside"}
	scene := []any{
		boundBox("unlisted", 0),            // binds-but-isn't-listed: gains "x"
		boundBox("stale", 200, "a:nobody"), // lists an arrow that doesn't exist: loses it
		boundArrow("x", "unlisted", "missing"),
		boundBox("holder", 400), note,
	}
	r := okResult(t, session, "puck_save", map[string]any{"request_id": "arrowpairs-save-0001", "puck": map[string]any{"scope": orchardScope, "title": "Pairs",
		"blocks": []any{map[string]any{"type": "board", "elements": scene}}}})
	receipt := r["blocks"].([]any)[0].(map[string]any)
	repaired := []string{}
	for _, id := range receipt["repaired"].([]any) {
		repaired = append(repaired, id.(string))
	}
	slices.Sort(repaired)
	if want := []string{"stale", "unlisted", "x"}; !slices.Equal(repaired, want) || receipt["repaired_count"] != float64(len(want)) {
		t.Fatalf("repaired %v (count %v), want %v", repaired, receipt["repaired_count"], want)
	}
	hints, _ := json.Marshal(receipt["hints"])
	if want := fmt.Sprintf(`[{"element":"note","hint":%q,"shape":"holder"}]`, memory.FreeTextHint); string(hints) != want || receipt["hint_count"] != float64(1) {
		t.Fatalf("hints %s (count %v), want %s", hints, receipt["hint_count"], want)
	}
	got := okResult(t, session, "get", map[string]any{"id": receipt["block_id"]})["block"].(map[string]any)
	byID := map[string]map[string]any{}
	for _, e := range got["elements"].([]any) {
		byID[e.(map[string]any)["id"].(string)] = e.(map[string]any)
	}
	listed := func(id string) string { b, _ := json.Marshal(byID[id]["boundElements"]); return string(b) }
	if listed("unlisted") != `[{"id":"x","type":"arrow"}]` || listed("stale") != `[]` {
		t.Errorf("lists: unlisted %s, stale %s", listed("unlisted"), listed("stale"))
	}
	if start, _ := byID["x"]["startBinding"].(map[string]any); start["elementId"] != "unlisted" || byID["x"]["endBinding"] != nil {
		t.Errorf("arrow bindings: start %v, end %v", byID["x"]["startBinding"], byID["x"]["endBinding"])
	}
	if byID["note"]["containerId"] != nil || byID["note"]["text"] != "inside" {
		t.Errorf("the hinted text was changed: %v", byID["note"])
	}
}
