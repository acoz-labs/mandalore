package server

import (
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

var orchardScope = map[string]any{"kind": "project", "id": "orchard"}

// puck_save over MCP (#419): a create makes the bounty's canvas, one
// board; the receipt carries the page link; get reads the puck with its
// board and takeaways; a retry returns the first receipt; html and record
// blocks are input.invalid; a second create returns the canvas with
// existing and a note; unarchiving beside a canvas is puck.exists.
func TestPuckSaveOverMCP(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pucks")
	nameBounties(t, sig, "orchard")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	args := map[string]any{"request_id": "puck-save-000000001", "puck": map[string]any{"scope": orchardScope, "title": "Autumn work", "blocks": []any{
		map[string]any{"type": "board", "elements": []any{map[string]any{"id": "r1", "type": "rectangle", "x": 10, "y": 10, "width": 40, "height": 30}}},
	}}}
	r := okResult(t, session, "puck_save", args)
	puck := r["puck_id"].(string)
	if r["link"] != "https://memory.example.com/p/"+puck || r["seq"] != float64(1) || r["durable"] != true || r["existing"] != nil {
		t.Fatalf("receipt: %v", r)
	}
	if again := okResult(t, session, "puck_save", args); again["puck_id"] != puck {
		t.Fatalf("retry: %v", again)
	}
	got := okResult(t, session, "get", map[string]any{"id": puck})
	p := got["puck"].(map[string]any)
	blocks := p["blocks"].([]any)
	if got["type"] != "puck" || p["link"] != r["link"] || len(blocks) != 1 || blocks[0].(map[string]any)["type"] != "board" || p["next_offset"] != nil {
		t.Fatalf("get: %v", got)
	}
	board := blocks[0].(map[string]any)
	// A takeaway saved with the puck shows on get.
	okResult(t, session, "memory_save", map[string]any{"request_id": "puck-record-0000002", "puck": map[string]any{"puck_id": puck}, "record": map[string]any{
		"kind": "decision", "summary": "Mulch with leaf mould", "body": "Ours.", "basis": "user-direction", "reason": "Synthetic", "scope": orchardScope}})
	p = okResult(t, session, "get", map[string]any{"id": puck})["puck"].(map[string]any)
	if len(p["takeaways"].([]any)) != 1 {
		t.Fatalf("takeaways: %v", p["takeaways"])
	}
	// html and record blocks are gone, and a puck keeps its one board.
	for name, block := range map[string]map[string]any{
		"html":           {"type": "html", "html": "<p>Mulch</p>"},
		"record":         {"type": "record", "record_id": "rec-01jdq5x8k2m4n6p8r0s2t4v6w8"},
		"second board":   {"type": "board"},
		"html on board":  {"block_id": board["block_id"], "base_version": board["version_id"], "html": "<p>x</p>"},
		"board removed":  {"block_id": board["block_id"], "base_version": board["version_id"], "remove": true},
		"board replaced": {"block_id": board["block_id"], "base_version": board["version_id"], "after": ""},
	} {
		if code := failCode(t, session, "puck_save", map[string]any{"request_id": "puck-refused-" + strings.ReplaceAll(name, " ", "-") + "-00", "puck": map[string]any{"puck_id": puck, "blocks": []any{block}}}); code != "input.invalid" {
			t.Errorf("%s: %s", name, code)
		}
	}
	// A second create for the bounty returns its canvas.
	second := okResult(t, session, "puck_save", map[string]any{"request_id": "puck-save-000000002", "puck": map[string]any{"scope": orchardScope, "title": "Another",
		"blocks": []any{map[string]any{"type": "board", "elements": []any{map[string]any{"id": "r2", "type": "rectangle", "x": 80, "y": 10, "width": 40, "height": 30}}}}}})
	if second["puck_id"] != puck || second["existing"] != true || !strings.Contains(second["note"].(string), puck) || second["link"] != r["link"] {
		t.Fatalf("second create: %v", second)
	}
	if els := okResult(t, session, "get", map[string]any{"id": board["block_id"]})["block"].(map[string]any)["elements"].([]any); len(els) != 2 {
		t.Fatalf("the canvas after a second create: %v", els)
	}
	// Unarchiving a puck beside the canvas is puck.exists.
	okResult(t, session, "puck_save", map[string]any{"request_id": "puck-save-000000003", "puck": map[string]any{"puck_id": puck, "archived": true}})
	other := okResult(t, session, "puck_save", map[string]any{"request_id": "puck-save-000000004", "puck": map[string]any{"scope": orchardScope, "title": "Winter work"}})
	if other["puck_id"] == puck || other["existing"] != nil {
		t.Fatalf("a create after archiving: %v", other)
	}
	if code := failCode(t, session, "puck_save", map[string]any{"request_id": "puck-save-000000005", "puck": map[string]any{"puck_id": puck, "archived": false}}); code != "puck.exists" {
		t.Fatalf("unarchive beside a canvas: %s", code)
	}
	// bounty_prime lists the bounty's canvas with its link.
	prime := okResult(t, session, "bounty_prime", map[string]any{"scope": orchardScope})
	if list := prime["pucks"].([]any); len(list) != 1 || list[0].(map[string]any)["link"] != other["link"] {
		t.Fatalf("bounty_prime pucks: %v", prime["pucks"])
	}
	// A read client sees no puck_save; TestReadScopeHasNoWriteTools covers
	// the call path's refusal for every write in writeTools3.
	for _, n := range toolNamesOf(t, connect(t, h, "/mcp", readToken)) {
		if n == "puck_save" {
			t.Fatal("a read client lists puck_save")
		}
	}
}
