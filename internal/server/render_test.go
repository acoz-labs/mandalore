package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/acoz-labs/mandalore/internal/holotable/render"
	"image/png"
	"net/http"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// puck_render and /p/<puck>/render.(svg|png): a board drawn for an agent
// (an image beside the receipt, or SVG text) and for the owner (a file,
// sandboxed), each with its refusals.
func TestPuckRender(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "render")
	nameBounties(t, sig, "other", "big")
	e := startOAuth(t, sig)
	stroke := map[string]any{"id": "s1", "type": "freedraw", "x": 10, "y": 10, "points": [][2]float64{{0, 0}, {40, 20}, {80, 0}, {120, 30}}}
	r := tool(t, e, "puck_save", map[string]any{"request_id": "render-puck-000001", "puck": map[string]any{"scope": orchardScope, "title": "Board",
		"blocks": []any{map[string]any{"type": "board", "elements": []any{rect("r1", 200), stroke}}}}})
	puck := r["puck_id"].(string)
	board := r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	// Another bounty's canvas: its board isn't a block of the first puck.
	elsewhere := tool(t, e, "puck_save", map[string]any{"request_id": "render-puck-000002", "puck": map[string]any{"scope": map[string]any{"kind": "project", "id": "other"}, "title": "Other",
		"blocks": []any{map[string]any{"type": "board", "elements": []any{rect("second", 0)}}}}})
	otherBoard := elsewhere["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	call := func(args map[string]any) (*sdk.CallToolResult, map[string]any, string) {
		raw, _ := json.Marshal(args)
		res := e.server.signets["/mcp"].call(context.Background(), pageAgent, "puck_render", raw)
		ok, result, code := envelope(t, textOf(res))
		if !ok {
			return res, nil, code
		}
		return res, result, ""
	}
	// The first board, as an image no larger than asked.
	res, out, code := call(map[string]any{"puck_id": puck, "max_side": 300})
	if code != "" || out["element_count"] != float64(2) || out["format"] != "png" || !strings.HasSuffix(out["link"].(string), "/p/"+puck) {
		t.Fatalf("render: %s %v", code, out)
	}
	var img *sdk.ImageContent
	for _, c := range res.Content {
		if ic, ok := c.(*sdk.ImageContent); ok {
			img = ic
		}
	}
	if img == nil || img.MIMEType != "image/png" || len(img.Data) != int(out["bytes"].(float64)) {
		t.Fatalf("no PNG beside the receipt: %+v", res.Content)
	}
	pic, err := png.Decode(bytes.NewReader(img.Data))
	if err != nil || max(pic.Bounds().Dx(), pic.Bounds().Dy()) > 300 {
		t.Fatalf("the PNG: %v %v", err, pic.Bounds())
	}
	// SVG as text, block_id naming the board.
	_, out, code = call(map[string]any{"puck_id": puck, "block_id": board, "format": "svg"})
	if code != "" || out["block_id"] != board || out["element_count"] != float64(2) || !strings.HasPrefix(out["svg"].(string), "<svg ") {
		t.Fatalf("svg: %s %v", code, out)
	}
	for name, args := range map[string]map[string]any{
		"unknown puck":    {"puck_id": "puck-01jdq5x8k2m4n6p8r0s2t4v6w8"},
		"another's board": {"puck_id": puck, "block_id": otherBoard},
		"bad id":          {"puck_id": "x"},
		"bad format":      {"puck_id": puck, "format": "gif"},
		"max_side small":  {"puck_id": puck, "max_side": 10},
		"max_side large":  {"puck_id": puck, "max_side": 5000},
		"an unknown key":  {"puck_id": puck, "html": "<p>"},
		"bad block shape": {"puck_id": puck, "block_id": "../x"},
	} {
		if _, _, code := call(args); code != "input.invalid" {
			t.Errorf("%s: %s", name, code)
		}
	}
	// An SVG larger than a tool result is refused with a pointer to png.
	var many []any
	for i := range 300 {
		many = append(many, map[string]any{"id": fmt.Sprintf("t%03d", i), "type": "text", "x": i, "y": i * 30, "text": strings.Repeat("words ", 40)})
	}
	big := tool(t, e, "puck_save", map[string]any{"request_id": "render-puck-000003", "puck": map[string]any{"scope": map[string]any{"kind": "project", "id": "big"}, "title": "Big",
		"blocks": []any{map[string]any{"type": "board", "elements": many[:100]}}}})
	for part := 1; part < 3; part++ {
		_, seq := boardScene(t, e, big["blocks"].([]any)[0].(map[string]any)["block_id"].(string))
		tool(t, e, "puck_save", map[string]any{"request_id": fmt.Sprintf("render-puck-part%04d", part), "puck": map[string]any{"puck_id": big["puck_id"],
			"blocks": []any{map[string]any{"block_id": big["blocks"].([]any)[0].(map[string]any)["block_id"], "base_seq": seq, "partial": true, "elements": many[part*100 : part*100+100]}}}})
	}
	if _, _, code := call(map[string]any{"puck_id": big["puck_id"], "format": "svg"}); code != "limit.exceeded" {
		t.Fatalf("a large SVG: %s", code)
	}
	if _, out, code := call(map[string]any{"puck_id": big["puck_id"]}); code != "" || out["element_count"] != float64(300) {
		t.Fatalf("a large board as PNG: %s %v", code, out)
	}

	// The owner's render paths: unsigned 401; signed, a sandboxed file.
	if resp, _ := get(t, e.agent, "/p/"+puck+"/render.png"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned render: %d", resp.StatusCode)
	}
	e.enrollOwner(t)
	for path, ct := range map[string]string{"/p/" + puck + "/render.png": "image/png", "/p/" + puck + "/render.svg?block=" + board: "image/svg+xml",
		"/p/" + puck + "/render.png?max=200": "image/png"} {
		resp, body := get(t, e.browser, path)
		h := resp.Header
		if resp.StatusCode != 200 || h.Get("Content-Type") != ct || h.Get("Content-Security-Policy") != filePolicy || h.Get("Cross-Origin-Resource-Policy") != "same-origin" ||
			h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "no-store, no-transform" {
			t.Fatalf("%s: %d %v", path, resp.StatusCode, h)
		}
		if ct == "image/png" {
			pic, err := png.Decode(strings.NewReader(body))
			if err != nil || (strings.HasSuffix(path, "200") && max(pic.Bounds().Dx(), pic.Bounds().Dy()) > 200) {
				t.Fatalf("%s: %v", path, err)
			}
		}
	}
	for path, want := range map[string]int{"/p/" + puck + "/render.png?block=" + otherBoard: 404, "/p/" + puck + "/render.png?max=5000": 400, "/p/" + puck + "/render.svg?block=x": 400,
		"/p/puck-01jdq5x8k2m4n6p8r0s2t4v6w8/render.png": 404, "/p/" + puck + "/render.gif": 404} {
		if resp, _ := get(t, e.browser, path); resp.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, resp.StatusCode, want)
		}
	}
}

// A cancelled render frees the render slot (PR 7 review): one cancelled
// while it waits for the slot never takes it, one cancelled mid-render
// gives it up between elements, and the next render runs.
func TestCancelledRenderFreesTheSlot(t *testing.T) {
	var heavy [][]byte
	for i := 0; i < 20_000; i++ {
		heavy = append(heavy, []byte(fmt.Sprintf(`{"id":"r%d","type":"rectangle","x":%d,"y":0,"width":3000,"height":3000,"backgroundColor":"#ff0000"}`, i, i%50)))
	}
	scene := render.Scene{Elements: heavy}
	// Waiting: the slot is held; a cancelled wait returns without it.
	renderSlots <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := draw(ctx, scene, "png", 512); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled wait: %v", err)
	}
	<-renderSlots
	if len(renderSlots) != 0 {
		t.Fatal("a cancelled wait took the slot")
	}
	// Mid-render: cancelled after it starts, it returns and frees the slot.
	ctx, cancel = context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := draw(ctx, scene, "png", 4096)
		done <- err
	}()
	for len(renderSlots) == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled render: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a cancelled render kept running")
	}
	if len(renderSlots) != 0 {
		t.Fatal("a cancelled render kept the slot")
	}
	if r, err := draw(context.Background(), render.Scene{Elements: heavy[:1]}, "png", 256); err != nil || len(r.Data) == 0 {
		t.Fatalf("the next render: %v", err)
	}
}

// A board past the render's work budget comes back marked partial, within
// the render's 30 s deadline, to an agent and to the owner. A 4,096 px render of a heavy board: on a
// plain build only, as bin/ci's plain step runs it; under the race
// detector the render outlasts the deadline (#351).
func TestPuckRenderMarksAHeavyBoardPartial(t *testing.T) {
	plainBuildOnly(t)
	e := startOAuth(t, testfixture.NewServerSignet(t, "renderheavy"))
	var heavy []any
	for i := range 60 {
		heavy = append(heavy, map[string]any{"id": fmt.Sprintf("h%02d", i), "type": "rectangle", "x": 0, "y": 0, "width": 4000, "height": 4000, "backgroundColor": "#ff0000"})
	}
	full := tool(t, e, "puck_save", map[string]any{"request_id": "render-puck-000004", "puck": map[string]any{"scope": orchardScope, "title": "Heavy",
		"blocks": []any{map[string]any{"type": "board", "elements": heavy}}}})["puck_id"].(string)
	raw, _ := json.Marshal(map[string]any{"puck_id": full, "max_side": 4096})
	ok, out, code := envelope(t, textOf(e.server.signets["/mcp"].call(context.Background(), pageAgent, "puck_render", raw)))
	if !ok || out["partial"] != true {
		t.Fatalf("a board past the budget: %s %v", code, out)
	}
	// And for the owner, over HTTP.
	e.enrollOwner(t)
	if resp, _ := get(t, e.browser, "/p/"+full+"/render.png"); resp.StatusCode != 200 || resp.Header.Get("X-Render-Partial") != "true" {
		t.Fatalf("a partial render over HTTP: %d %v", resp.StatusCode, resp.Header)
	}
}
