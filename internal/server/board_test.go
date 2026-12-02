package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	gopng "image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// rect is a rectangle element as an agent or the page sends it.
func rect(id string, x int) map[string]any {
	return map[string]any{"id": id, "type": "rectangle", "x": x, "y": 0, "width": 10, "height": 10}
}

// boardScene reads a board's live elements over MCP, every page, and the
// seq they were read at.
func boardScene(t *testing.T, e *oauthEnv, block string) (map[string]map[string]any, int64) {
	t.Helper()
	out := map[string]map[string]any{}
	var seq int64 = -1
	for offset := 0; ; {
		b := tool(t, e, "get", map[string]any{"id": block, "offset": offset})["block"].(map[string]any)
		s := int64(b["seq"].(float64))
		if seq >= 0 && s != seq {
			// A save landed between pages: read again from the start.
			out, seq, offset = map[string]map[string]any{}, -1, 0
			continue
		}
		seq = s
		for _, el := range b["elements"].([]any) {
			m := el.(map[string]any)
			out[m["id"].(string)] = m
		}
		next, ok := b["next_offset"].(float64)
		if !ok {
			return out, seq
		}
		offset = int(next)
	}
}

// pageScene keeps a board's scene from a page's event stream by
// Excalidraw's rule, as the page does.
type pageScene struct {
	mu    sync.Mutex
	block string
	els   map[string]map[string]any
	last  time.Time
	// echoed marks an element whose copy here came from the server (the
	// stream or an edit's response), not from the page's own unechoed edit.
	echoed map[string]bool
}

// seen reports whether the page holds the server's copy of an element.
func (p *pageScene) seen(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.echoed[id]
}

func (p *pageScene) mark(id string, server bool) {
	if p.echoed == nil {
		p.echoed = map[string]bool{}
	}
	p.echoed[id] = server
}

func (p *pageScene) apply(ev sseEvent) {
	if ev.Event != "scene" && ev.Event != "elements" {
		return
	}
	var d struct {
		BlockID  string           `json:"block_id"`
		Elements []map[string]any `json:"elements"`
	}
	if json.Unmarshal([]byte(ev.Data), &d) != nil || d.BlockID != p.block {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last = time.Now()
	if ev.Event == "scene" {
		p.els = map[string]map[string]any{}
	}
	for _, e := range d.Elements {
		have, ok := p.els[e["id"].(string)]
		v, hv := e["version"].(float64), 0.0
		if ok {
			hv = have["version"].(float64)
		}
		if !ok || v > hv || v == hv && e["versionNonce"].(float64) < have["versionNonce"].(float64) {
			p.els[e["id"].(string)] = e
		}
		if have, ok := p.els[e["id"].(string)]; ok && have["version"] == e["version"] && have["versionNonce"] == e["versionNonce"] {
			p.mark(e["id"].(string), true)
		}
	}
}

// adopt takes the stored form of elements the page sent that lost, from
// an edit's response, as the page does.
func (p *pageScene) adopt(resp *http.Response) {
	var d struct {
		Stale map[string][]map[string]any `json:"stale"`
	}
	if json.NewDecoder(resp.Body).Decode(&d) != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range d.Stale[p.block] {
		p.els[e["id"].(string)] = e
		p.mark(e["id"].(string), true)
	}
}

// local applies what the page itself sent, as Excalidraw holds its own
// edits before the server echoes them.
func (p *pageScene) local(batch []any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, x := range batch {
		raw, _ := json.Marshal(x)
		var e map[string]any
		_ = json.Unmarshal(raw, &e)
		p.els[e["id"].(string)] = e
		p.mark(e["id"].(string), false)
	}
}

func (p *pageScene) live() map[string]map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]map[string]any{}
	for id, e := range p.els {
		if del, _ := e["isDeleted"].(bool); !del {
			out[id] = e
		}
	}
	return out
}

// Acceptance 1: an agent over MCP and a browser's page edit one board at
// once and converge to one scene, in random interleavings. The page side
// is the page's own protocol: the session cookie, the CSRF token, the
// event stream and element batches with Excalidraw's versions.
//
// Both sides edit the base elements, so those merge under contention. Each
// side deletes only its own elements, which the other never edits, so
// every deletion must hold: a deleted element must be gone from the board
// and from the page's view. Each side deletes at least one (round 5), and
// the agent moves every element of its own each round, so dropping
// tombstones or the server's version bump fails on every seed
// (CONVERGE_SEED repeats one).
func TestAgentAndPageConvergeOnOneBoard(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	if v := os.Getenv("CONVERGE_SEED"); v != "" {
		seed, _ = strconv.ParseUint(v, 10, 64)
	}
	t.Logf("seed %d", seed)
	sig := testfixture.NewServerSignet(t, "converge")
	e := startOAuth(t, sig)
	r := tool(t, e, "puck_save", map[string]any{"request_id": "converge-puck-0001", "puck": map[string]any{"scope": orchardScope, "title": "Plan", "blocks": []any{
		map[string]any{"type": "board", "elements": []any{rect("base-1", 0), rect("base-2", 20), rect("base-3", 40)}}}}})
	puck, block := r["puck_id"].(string), r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	e.enrollOwner(t)
	stream := openEvents(t, e, puck)
	scene := &pageScene{block: block, els: map[string]map[string]any{}}
	go func() {
		for ev := range stream.events {
			scene.apply(ev)
		}
	}()
	csrf := e.csrf(t, puck)
	const rounds = 25
	agentAdded, agentDeleted, pageAdded, pageDeleted := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { // the agent
		defer wg.Done()
		rng := rand.New(rand.NewPCG(seed, 1))
		for i := range rounds {
			els, seq := boardScene(t, e, block)
			var want []any
			for _, id := range sortedKeys(els) {
				el := els[id]
				mine := strings.HasPrefix(id, "agent-")
				if mine && (i == 5 && id == "agent-0" || rng.IntN(4) == 0 && len(agentAdded) > 2) {
					agentDeleted[id] = true // left out: the agent deletes its own
					continue
				}
				switch {
				case mine:
					el["x"] = el["x"].(float64) + 1
				case strings.HasPrefix(id, "base-") && rng.IntN(3) == 0:
					el["x"] = el["x"].(float64) + 1
				}
				want = append(want, el)
			}
			id := fmt.Sprintf("agent-%d", i)
			agentAdded[id] = true
			want = append(want, rect(id, 100+i))
			raw, _ := json.Marshal(map[string]any{"request_id": fmt.Sprintf("converge-agent-%06d", i), "puck": map[string]any{"puck_id": puck, "blocks": []any{
				map[string]any{"block_id": block, "base_seq": seq, "elements": want}}}})
			res := e.server.signets["/mcp"].call(context.Background(), pageAgent, "puck_save", raw)
			if res.IsError {
				t.Errorf("agent round %d: %s", i, textOf(res))
				return
			}
			time.Sleep(time.Duration(rng.IntN(15)) * time.Millisecond)
		}
	}()
	go func() { // the page
		defer wg.Done()
		rng := rand.New(rand.NewPCG(seed, 2))
		for i := range rounds {
			var batch []any
			inBatch := map[string]bool{}
			for id, el := range scene.live() {
				if strings.HasPrefix(id, "agent-") || i == 5 && id == "page-0" || rng.IntN(3) != 0 {
					continue // the agent's own elements are the agent's
				}
				inBatch[id] = true
				c := map[string]any{}
				for k, v := range el {
					c[k] = v
				}
				c["y"] = c["y"].(float64) + 1
				c["version"] = c["version"].(float64) + 1
				c["versionNonce"] = float64(rng.IntN(1 << 30))
				batch = append(batch, c)
			}
			// The page also deletes its own elements, and sends colours the
			// server writes in another form (M1: the page must adopt it).
			for id, el := range scene.live() {
				// The page deletes only an element whose server copy it has:
				// one the server normalized (the colour below) is stored a
				// version on, and deleting the page's unechoed copy ties that
				// version, which Excalidraw's rule may settle either way.
				if strings.HasPrefix(id, "page-") && (i >= 5 && len(pageDeleted) == 0 || rng.IntN(6) == 0) && !inBatch[id] && scene.seen(id) {
					c := map[string]any{}
					for k, v := range el {
						c[k] = v
					}
					c["isDeleted"], c["version"], c["versionNonce"] = true, c["version"].(float64)+1, float64(rng.IntN(1<<30))
					batch = append(batch, c)
					pageDeleted[id] = true
				}
			}
			id := fmt.Sprintf("page-%d", i)
			pageAdded[id] = true
			n := rect(id, 300+i)
			n["version"], n["versionNonce"], n["strokeColor"] = 1, rng.IntN(1<<30), "#AA00FF"
			batch = append(batch, n)
			scene.local(batch)
			resp := pageEdit(t, e, puck, map[string]any{"edit_id": fmt.Sprintf("converge-page-%08d", i), "ops": []any{
				map[string]any{"op": "elements", "block_id": block, "elements": batch}}}, "X-CSRF-Token", csrf)
			switch resp.StatusCode {
			case http.StatusNoContent:
			case http.StatusOK:
				scene.adopt(resp)
			default:
				t.Errorf("page round %d: %d", i, resp.StatusCode)
				return
			}
			time.Sleep(time.Duration(rng.IntN(15)) * time.Millisecond)
		}
	}()
	wg.Wait()
	// Let the stream go quiet, then compare.
	deadline := time.Now().Add(5 * time.Second)
	for {
		scene.mu.Lock()
		quiet := time.Since(scene.last) > 300*time.Millisecond
		scene.mu.Unlock()
		if quiet || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	stored, _ := boardScene(t, e, block)
	seen := scene.live()
	if len(seen) != len(stored) {
		t.Fatalf("the page sees %d elements, the board holds %d", len(seen), len(stored))
	}
	for id, el := range stored {
		p, ok := seen[id]
		if !ok || p["version"] != el["version"] || p["versionNonce"] != el["versionNonce"] || p["x"] != el["x"] || p["y"] != el["y"] || p["strokeColor"] != el["strokeColor"] {
			t.Fatalf("element %s: page %v, board %v", id, p, el)
		}
	}
	if len(agentDeleted) == 0 || len(pageDeleted) == 0 {
		t.Fatalf("deletions: agent %d, page %d", len(agentDeleted), len(pageDeleted))
	}
	for _, deleted := range []map[string]bool{agentDeleted, pageDeleted} {
		for id := range deleted {
			if _, ok := stored[id]; ok {
				t.Errorf("%s was deleted but the board still holds it", id)
			}
			if _, ok := seen[id]; ok {
				t.Errorf("%s was deleted but the page still shows it", id)
			}
		}
	}
	for id := range pageAdded {
		if _, ok := stored[id]; !ok && !pageDeleted[id] {
			t.Errorf("the page's %s was lost", id)
		}
		if el, ok := stored[id]; ok && el["strokeColor"] != "#aa00ff" {
			t.Errorf("the page's %s: colour %v", id, el["strokeColor"])
		}
	}
	for id := range agentAdded {
		if _, ok := stored[id]; !ok && !agentDeleted[id] {
			t.Errorf("the agent's %s was lost", id)
		}
	}
	t.Logf("converged on %d elements after %d agent saves and %d page batches", len(stored), rounds, rounds)
}

// Boards over MCP and from the page: the element table through puck_save
// (types, links, colours, bounds), images by base64 and by data URL, get's
// pages of a large board, and the stream's scene and element events.
func TestBoardPathsEndToEnd(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "boardpaths")
	e := startOAuth(t, sig)
	save := func(id string, blocks []any, puck ...string) (map[string]any, string) {
		args := map[string]any{"scope": orchardScope, "title": "Board", "blocks": blocks}
		if len(puck) > 0 {
			args = map[string]any{"puck_id": puck[0], "blocks": blocks}
		}
		raw, _ := json.Marshal(map[string]any{"request_id": id, "puck": args})
		res := e.server.signets["/mcp"].call(context.Background(), pageAgent, "puck_save", raw)
		ok, r, code := envelope(t, textOf(res))
		if !ok {
			return nil, code
		}
		return r, ""
	}
	for name, el := range map[string]map[string]any{
		"embeddable": {"id": "x", "type": "embeddable", "x": 0, "y": 0},
		"iframe":     {"id": "x", "type": "iframe", "x": 0, "y": 0},
		"bad id":     {"id": "<b>", "type": "rectangle", "x": 0, "y": 0},
	} {
		if _, code := save("board-refuse-"+strings.ReplaceAll(name, " ", "-")+"-x", []any{map[string]any{"type": "board", "elements": []any{el}}}); code != "input.invalid" {
			t.Errorf("%s: %s", name, code)
		}
	}
	if _, code := save("board-refuse-far-x00", []any{map[string]any{"type": "board", "elements": []any{rect("far", 2000000)}}}); code != "limit.exceeded" {
		t.Errorf("x past the bound: %s", code)
	}
	png := "\x89PNG\r\n\x1a\n" // a header alone isn't an image
	if _, code := save("board-refuse-png-x00", []any{map[string]any{"type": "board", "files": map[string]string{"f1": base64.StdEncoding.EncodeToString([]byte(png))}}}); code != "input.invalid" {
		t.Errorf("a broken image: %s", code)
	}
	var img bytes.Buffer
	_ = gopng.Encode(&img, image.NewGray(image.Rect(0, 0, 4, 4)))
	hostile := rect("h1", 5)
	hostile["link"], hostile["strokeColor"], hostile["customData"] = "javascript:alert(1)", "red;}<script>", map[string]any{"x": 1}
	r, code := save("board-paths-0000001", []any{map[string]any{"type": "board", "elements": []any{hostile, map[string]any{"id": "i1", "type": "image", "x": 0, "y": 0, "fileId": "f1"}},
		"files": map[string]string{"f1": base64.StdEncoding.EncodeToString(img.Bytes())}}})
	if code != "" {
		t.Fatalf("save: %s", code)
	}
	puck, block := r["puck_id"].(string), r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	got := tool(t, e, "get", map[string]any{"id": block})["block"].(map[string]any)
	raw, _ := json.Marshal(got["elements"])
	if strings.Contains(string(raw), "javascript") || strings.Contains(string(raw), "script") || strings.Contains(string(raw), "customData") || !strings.Contains(string(got["files"].(map[string]any)["f1"].(string)), "/b/") {
		t.Fatalf("stored board: %s %v", raw, got["files"])
	}
	// A board larger than one result pages: every element read once.
	var many []any
	for i := range 400 {
		many = append(many, map[string]any{"id": fmt.Sprintf("m%03d", i), "type": "text", "x": i, "y": 0, "text": strings.Repeat("x", 100)})
	}
	// Too large to send whole in one call: partial writes, a part each.
	if _, code := save("board-paths-0000002", []any{map[string]any{"block_id": block, "base_seq": int64(got["seq"].(float64)), "elements": many}}, puck); code != "input.invalid" {
		t.Fatalf("a scene over the MCP request size: %s", code)
	}
	for part := 0; part < 4; part++ {
		_, seq := boardScene(t, e, block)
		if _, code := save(fmt.Sprintf("board-paths-part-%03d", part), []any{map[string]any{"block_id": block, "base_seq": seq, "partial": true, "elements": many[part*100 : part*100+100]}}, puck); code != "" {
			t.Fatalf("part %d: %s", part, code)
		}
	}
	first := tool(t, e, "get", map[string]any{"id": block})["block"].(map[string]any)
	if _, paged := first["next_offset"]; !paged {
		t.Fatalf("a 400-element board fit one page: %v elements", len(first["elements"].([]any)))
	}
	scene, _ := boardScene(t, e, block)
	if len(scene) != 402 {
		t.Fatalf("paged read: %d of 402", len(scene))
	}
	// The page: a scene on connect, then elements on change, and images by
	// data URL; a too-large element is 413.
	e.enrollOwner(t)
	s := openEvents(t, e, puck)
	sc := s.next(t, func(ev sseEvent) bool { return ev.Event == "scene" })
	if strings.Count(sc.Data, `"id":"m`) != 400 {
		t.Fatalf("scene on connect: %d elements", strings.Count(sc.Data, `"id":"m`))
	}
	n := rect("page-1", 1)
	n["version"], n["versionNonce"] = 1, 7
	if r := pageEdit(t, e, puck, map[string]any{"edit_id": "board-page-00000001", "ops": []any{map[string]any{"op": "elements", "block_id": block, "elements": []any{n},
		"files": map[string]string{"f2": "data:image/png;base64," + base64.StdEncoding.EncodeToString(img.Bytes())}}}}); r.StatusCode != http.StatusNoContent {
		t.Fatalf("page edit: %d", r.StatusCode)
	}
	ev := s.next(t, func(ev sseEvent) bool { return ev.Event == "elements" })
	if !strings.Contains(ev.Data, "page-1") || strings.Contains(ev.Data, `"id":"m000"`) || !strings.Contains(ev.Data, `"f2":"/b/`) {
		t.Fatalf("elements event: %s", ev.Data)
	}
	big := rect("big", 1)
	big["version"], big["versionNonce"], big["type"], big["text"] = 1, 1, "text", strings.Repeat("y", 60<<10)
	if r := pageEdit(t, e, puck, map[string]any{"edit_id": "board-page-00000002", "ops": []any{map[string]any{"op": "elements", "block_id": block, "elements": []any{big}}}}); r.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("an element past 48 KiB from the page: %d", r.StatusCode)
	}
	svg := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
	if r := pageEdit(t, e, puck, map[string]any{"edit_id": "board-page-00000003", "ops": []any{map[string]any{"op": "elements", "block_id": block, "elements": []any{}, "files": map[string]string{"f3": svg}}}}); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("an SVG image from the page: %d", r.StatusCode)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// PR 6 attack review L1: an element the page sends that loses to the
// stored one comes back in the response, so the page can adopt it, and a
// refused element is named so the page can hold it aside.
func TestPageEditReturnsLosingElements(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "boardstale")
	e := startOAuth(t, sig)
	r := tool(t, e, "puck_save", map[string]any{"request_id": "board-stale-puck-01", "puck": map[string]any{"scope": orchardScope, "title": "Board",
		"blocks": []any{map[string]any{"type": "board", "elements": []any{rect("x1", 5)}}}}})
	puck, block := r["puck_id"].(string), r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	e.enrollOwner(t)
	// The stored x1 is version 1; the page sends version 1 with the
	// highest nonce, which loses the tie.
	lose := rect("x1", 99)
	lose["version"], lose["versionNonce"] = 1, 2147483647
	resp := pageEdit(t, e, puck, map[string]any{"edit_id": "board-stale-edit-01", "ops": []any{map[string]any{"op": "elements", "block_id": block, "elements": []any{lose}}}})
	var body struct {
		Stale map[string][]map[string]any `json:"stale"`
	}
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &body) != nil || len(body.Stale[block]) != 1 || body.Stale[block][0]["x"] != float64(5) {
		t.Fatalf("a losing edit: %d %s", resp.StatusCode, raw)
	}
	win := rect("x1", 7)
	win["version"], win["versionNonce"] = 2, 1
	if resp := pageEdit(t, e, puck, map[string]any{"edit_id": "board-stale-edit-02", "ops": []any{map[string]any{"op": "elements", "block_id": block, "elements": []any{win}}}}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("a winning edit: %d", resp.StatusCode)
	}
	far := rect("far-1", 5)
	far["x"], far["version"], far["versionNonce"] = 5e6, 1, 1
	resp = pageEdit(t, e, puck, map[string]any{"edit_id": "board-stale-edit-03", "ops": []any{map[string]any{"op": "elements", "block_id": block, "elements": []any{win, far}}}})
	text, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(text), "elements[1] (far-1)") {
		t.Fatalf("a refused element: %d %s", resp.StatusCode, text)
	}
}
