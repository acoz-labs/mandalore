package server

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// Frames (#419): get on a puck or its board takes frame, the frame with
// its members and their bound labels; get pages a board by cursor, the
// last element ID it gave; puck_render and the owner's render take frame.
func TestFramesAndCursors(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "frames")
	e := startOAuth(t, sig)
	inside := rect("in", 20)
	inside["frameId"] = "f1"
	inside["boundElements"] = []any{map[string]any{"id": "label", "type": "text"}}
	r := tool(t, e, "puck_save", map[string]any{"request_id": "frames-puck-0000001", "puck": map[string]any{"scope": orchardScope, "title": "Board",
		"blocks": []any{map[string]any{"type": "board", "elements": []any{
			map[string]any{"id": "f1", "type": "frame", "x": 0, "y": 0, "width": 200, "height": 200, "name": "Beds"},
			inside,
			map[string]any{"id": "label", "type": "text", "x": 20, "y": 0, "text": "Cedar", "containerId": "in"},
			rect("out", 400),
		}}}}})
	puck := r["puck_id"].(string)
	board := r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	ids := func(b map[string]any) []string {
		var out []string
		for _, el := range b["elements"].([]any) {
			out = append(out, el.(map[string]any)["id"].(string))
		}
		sort.Strings(out)
		return out
	}
	for _, id := range []string{puck, board} {
		b := tool(t, e, "get", map[string]any{"id": id, "frame": "f1"})["block"].(map[string]any)
		if got := strings.Join(ids(b), ","); got != "f1,in,label" || b["frame"] != "f1" {
			t.Fatalf("frame of %s: %s %v", id, got, b)
		}
	}
	call := func(name string, args any) string {
		raw, _ := json.Marshal(args)
		ok, _, code := envelope(t, textOf(e.server.signets["/mcp"].call(context.Background(), pageAgent, name, raw)))
		if ok {
			return ""
		}
		return code
	}
	for name, args := range map[string]map[string]any{
		"no such frame":    {"id": puck, "frame": "nope"},
		"not a frame":      {"id": puck, "frame": "out"},
		"frame on record":  {"id": "rec-01jdq5x8k2m4n6p8r0s2t4v6w8", "frame": "f1"},
		"long frame":       {"id": puck, "frame": strings.Repeat("f", 65)},
		"cursor on record": {"id": "rec-01jdq5x8k2m4n6p8r0s2t4v6w8", "cursor": "a"},
	} {
		if code := call("get", args); code == "" {
			t.Errorf("%s: answered", name)
		}
	}
	// memory_save names the element a takeaway came from; get lists it.
	save := func(key, element string) string {
		return call("memory_save", map[string]any{"request_id": key, "record": map[string]any{"kind": "fact", "summary": "Cedar for the beds", "body": "From the frame.",
			"basis": "user-direction", "reason": "Synthetic", "scope": orchardScope}, "puck": map[string]any{"puck_id": puck, "element": element}})
	}
	if code := save("frames-save-000001", "f1"); code != "" {
		t.Fatalf("save with an element: %s", code)
	}
	takeaways := tool(t, e, "get", map[string]any{"id": puck})["puck"].(map[string]any)["takeaways"].([]any)
	if len(takeaways) != 1 || takeaways[0].(map[string]any)["element"] != "f1" || takeaways[0].(map[string]any)["deleted"] != nil {
		t.Fatalf("takeaways: %v", takeaways)
	}
	if code := save("frames-save-000002", "nope"); code != "input.invalid" {
		t.Errorf("save naming no element: %s", code)
	}
	// A cursor resumes after the element it names, in ID order.
	b := tool(t, e, "get", map[string]any{"id": board, "cursor": "in"})["block"].(map[string]any)
	if got := strings.Join(ids(b), ","); got != "label,out" {
		t.Fatalf("after the cursor: %s", got)
	}
	// Rendered: the frame's three elements, for the agent and the owner.
	raw, _ := json.Marshal(map[string]any{"puck_id": puck, "frame": "f1", "format": "svg"})
	ok, out, code := envelope(t, textOf(e.server.signets["/mcp"].call(context.Background(), pageAgent, "puck_render", raw)))
	if !ok || out["element_count"] != float64(3) || out["frame"] != "f1" {
		t.Fatalf("render a frame: %s %v", code, out)
	}
	if code := call("puck_render", map[string]any{"puck_id": puck, "frame": "nope"}); code != "input.invalid" {
		t.Errorf("render an unknown frame: %s", code)
	}
	e.enrollOwner(t)
	whole, all := get(t, e.browser, "/p/"+puck+"/render.svg")
	part, framed := get(t, e.browser, "/p/"+puck+"/render.svg?frame=f1")
	if whole.StatusCode != 200 || part.StatusCode != 200 || len(framed) >= len(all) {
		t.Fatalf("owner render: %d %d (%d bytes of %d)", whole.StatusCode, part.StatusCode, len(framed), len(all))
	}
	if r, _ := get(t, e.browser, "/p/"+puck+"/render.svg?frame=nope"); r.StatusCode == http.StatusOK {
		t.Error("the owner's render of an unknown frame answered")
	}
}
