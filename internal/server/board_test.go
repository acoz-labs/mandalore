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
	"runtime"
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

// pageScene is a page's board, kept as the board module keeps it
// (web/holotable/board.jsx): Excalidraw's rule for the server's copies
// (a higher version wins; on a tie, the lower nonce), and the owner's
// unsaved change reapplied on top of a newer server copy that beats it.
type pageScene struct {
	mu    sync.Mutex
	block string
	els   map[string]map[string]any // the page's view
	// known is each element's version and nonce the server holds, as far
	// as the page knows; base the server copy its local state derives
	// from.
	known map[string][2]float64
	base  map[string]map[string]any
	rng   *rand.Rand
	// seq is the puck sequence number the page's stream has caught up
	// to; scenes, how many connect scenes it has applied; ended, that the
	// stream closed. changed wakes waiters.
	seq     int64
	scenes  int
	ended   bool
	changed *sync.Cond
	// While a batch is in flight, pushes wait for its answer, as the
	// board module's do: a push can carry the batch's own write before
	// the answer says it was saved (#346). copies counts each element's
	// server copies pushed, held or not.
	sending bool
	held    []sseEvent
	copies  map[string]int
	// lostTies counts each element's answers that named it stale.
	lostTies map[string]int
}

func newPageScene(block string, seed uint64) *pageScene {
	p := &pageScene{block: block, els: map[string]map[string]any{}, known: map[string][2]float64{}, base: map[string]map[string]any{},
		rng: rand.New(rand.NewPCG(seed, 3)), copies: map[string]int{}, lostTies: map[string]int{}}
	p.changed = sync.NewCond(&p.mu)
	return p
}

// follow applies the page's stream until it closes.
func (p *pageScene) follow(events <-chan sseEvent) {
	for ev := range events {
		p.apply(ev)
	}
	p.mu.Lock()
	p.ended = true
	p.changed.Broadcast()
	p.mu.Unlock()
}

// reach waits until the page has applied every change through seq. It
// fails the test if the stream closes first, or if the test binary's
// deadline nears with no puck event for seq. A connect sends no puck
// event, so seq must come from a write after the stream connected, or
// be one connected recorded.
func (p *pageScene) reach(t *testing.T, seq int64) {
	t.Helper()
	p.await(t, fmt.Sprintf("a puck event for seq %d", seq), func() bool { return p.seq >= seq })
}

// connected waits until the page has applied its stream's connect scene,
// which the server read at or after before, a seq read before the stream
// opened: the page then has every change through before.
func (p *pageScene) connected(t *testing.T, before int64) {
	t.Helper()
	p.await(t, "the stream's connect scene", func() bool { return p.scenes > 0 })
	p.mu.Lock()
	p.seq = max(p.seq, before)
	p.mu.Unlock()
}

// await waits until ok (called with mu held) holds, failing the test if
// the stream closes first or the test binary's deadline nears.
func (p *pageScene) await(t *testing.T, what string, ok func() bool) {
	t.Helper()
	trip, done := deadlineNear(t), make(chan struct{})
	defer close(done)
	tripped := false
	go func() {
		select {
		case <-trip:
			p.mu.Lock()
			tripped = true
			p.changed.Broadcast()
			p.mu.Unlock()
		case <-done:
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	for !ok() && !p.ended && !tripped {
		p.changed.Wait()
	}
	switch {
	case ok():
	case p.ended:
		t.Fatalf("the page's stream closed at seq %d while waiting for %s", p.seq, what)
	default:
		t.Fatalf("still waiting for %s when the test binary's deadline neared (the page's stream reached seq %d)", what, p.seq)
	}
}

// deadlineNear closes deadlineMargin before the test binary's -timeout,
// so a wait that would hang the whole package fails this test with a
// message, and its cleanups run, instead. It bounds only a hang: it fires
// just before the package would be killed anyway, so it decides no
// result. Without a deadline (-timeout 0) it never closes.
func deadlineNear(t *testing.T) <-chan struct{} {
	c := make(chan struct{})
	if d, ok := t.Deadline(); ok {
		timer := time.AfterFunc(time.Until(d)-deadlineMargin, func() { close(c) })
		t.Cleanup(func() { timer.Stop() })
	}
	return c
}

const deadlineMargin = 10 * time.Second

// excalidrawRestored is a server copy as the page holds it: Excalidraw's
// restoreElements fills the fields a copy leaves out with its defaults,
// so a tombstone (id, type and versions only) has coordinates again.
// Only the fields these rectangles use are filled, with Excalidraw
// 0.18.1's defaults (restoreElementWithProperties); check them when the
// page's Excalidraw changes.
func excalidrawRestored(e map[string]any) map[string]any {
	out := copyEl(e)
	for k, v := range map[string]any{"x": float64(0), "y": float64(0), "width": float64(0), "height": float64(0), "strokeColor": "#1e1e1e"} {
		if _, ok := out[k]; !ok {
			out[k] = v
		}
	}
	return out
}

func vn(e map[string]any) [2]float64 {
	return [2]float64{e["version"].(float64), e["versionNonce"].(float64)}
}

func beats(a, b [2]float64) bool { return a[0] > b[0] || a[0] == b[0] && a[1] < b[1] }

func copyEl(e map[string]any) map[string]any {
	c := map[string]any{}
	for k, v := range e {
		c[k] = v
	}
	return c
}

// synced reports whether the page's copy is one the server holds.
func (p *pageScene) synced(id string) bool {
	k, ok := p.known[id]
	e := p.els[id]
	return ok && e != nil && vn(e) == k
}

// receive takes a server copy of an element (the caller holds mu).
func (p *pageScene) receive(e map[string]any) {
	e = excalidrawRestored(e)
	id := e["id"].(string)
	mine, ok := p.els[id]
	saved := p.synced(id) // before learning e, as the board module does
	if k, ok := p.known[id]; !ok || beats(vn(e), k) {
		p.known[id] = vn(e)
	}
	switch {
	case !ok || saved:
		if !ok || beats(vn(e), vn(mine)) || vn(e) == vn(mine) {
			p.els[id], p.base[id] = e, e
		}
	case beats(vn(e), vn(mine)):
		// The owner's unsaved change lost: reapply it on top.
		out := copyEl(e)
		b := p.base[id]
		for k, v := range mine {
			if k == "version" || k == "versionNonce" || k == "updated" {
				continue
			}
			if b == nil || fmt.Sprint(v) != fmt.Sprint(b[k]) {
				out[k] = v
			}
		}
		out["version"], out["versionNonce"] = e["version"].(float64)+1, float64(p.rng.IntN(1<<30))
		p.els[id], p.base[id] = out, e
	}
}

func (p *pageScene) apply(ev sseEvent) {
	if ev.Event == "puck" {
		// The puck's state comes last in an update and carries its
		// sequence number: the elements before it are applied, or held
		// until the batch in flight is answered (reach is called with
		// none in flight).
		if seq, err := strconv.ParseInt(ev.ID, 10, 64); err == nil {
			p.mu.Lock()
			p.seq = max(p.seq, seq)
			p.changed.Broadcast()
			p.mu.Unlock()
		}
		return
	}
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
	for _, e := range d.Elements {
		p.copies[e["id"].(string)]++
	}
	if p.sending && holdPushes {
		p.held = append(p.held, ev)
		return
	}
	p.take(ev.Event, d.Elements)
}

// take applies a pushed event's elements (the caller holds mu).
func (p *pageScene) take(event string, elements []map[string]any) {
	for _, e := range elements {
		p.receive(e)
	}
	if event == "scene" {
		p.scenes++
		p.changed.Broadcast()
	}
}

// holdPushes and readOmitted are the model's handling of #346's answers;
// variables so the mutation runs can drop each.
var (
	holdPushes  = true
	readOmitted = true
)

// copiesOf is how many server copies of an element have been pushed.
func (p *pageScene) copiesOf(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.copies[id]
}

// local holds the page's own edits, unsaved until their batch is answered.
func (p *pageScene) local(batch []any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sending = true
	for _, x := range batch {
		raw, _ := json.Marshal(x)
		var e map[string]any
		_ = json.Unmarshal(raw, &e)
		p.els[e["id"].(string)] = e
	}
}

// answered takes an edit's response: the elements saved are the server's
// now, and the stored copies of those that lost come back to receive.
func (p *pageScene) answered(batch []any, resp *http.Response) {
	var d struct {
		Stale   map[string][]map[string]any `json:"stale"`
		Omitted map[string][]string         `json:"omitted"`
	}
	if resp.StatusCode == http.StatusOK {
		_ = json.NewDecoder(resp.Body).Decode(&d)
	}
	lost := map[string]bool{}
	for _, e := range d.Stale[p.block] {
		lost[e["id"].(string)] = true
	}
	p.mu.Lock()
	for id := range lost {
		p.lostTies[id]++
	}
	p.mu.Unlock()
	// An omitted element lost too, but its stored copy didn't fit the
	// answer: it stays unsaved and goes again.
	if readOmitted {
		for _, id := range d.Omitted[p.block] {
			lost[id] = true
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, x := range batch {
		e := x.(map[string]any)
		id := e["id"].(string)
		if lost[id] {
			continue
		}
		if k, ok := p.known[id]; !ok || beats(vn(e), k) {
			p.known[id] = vn(e)
			p.base[id] = e
		}
	}
	for _, e := range d.Stale[p.block] {
		p.receive(e)
	}
	// Then the pushes that came while the batch was in flight.
	p.sending = false
	held := p.held
	p.held = nil
	for _, ev := range held {
		var d struct {
			BlockID  string           `json:"block_id"`
			Elements []map[string]any `json:"elements"`
		}
		if json.Unmarshal([]byte(ev.Data), &d) == nil && d.BlockID == p.block {
			p.take(ev.Event, d.Elements)
		}
	}
}

// unsaved are the page's elements the server doesn't hold yet.
func (p *pageScene) unsaved() []any {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []any
	for id, e := range p.els {
		if !p.synced(id) {
			out = append(out, copyEl(e))
		}
	}
	return out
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

// yield lets the other side and the server run for a seeded random
// while, so rounds interleave differently by seed without a sleep.
func yield(rng *rand.Rand) {
	for range rng.IntN(200) {
		runtime.Gosched()
	}
}

// Acceptance 1: an agent over MCP and a browser's page edit one board at
// once and converge to one scene, in random interleavings. The page side
// is the page's own protocol: the session cookie, the CSRF token, the
// event stream and element batches with Excalidraw's versions.
//
// Both sides edit the base elements, so those merge under contention. Each
// side deletes only its own elements, which the other never edits, so
// every deletion must hold: a deleted element must be gone from the board
// and from the page's view. The page's elements carry a colour the server
// rewrites (stored a version on), and the page deletes and moves them
// whether or not that copy has reached it: its change must still win. Each side deletes at least one (round 5), and
// the agent moves every element of its own each round and each one's
// version must count those moves, so dropping tombstones or the server's
// version bump fails on every seed (CONVERGE_SEED repeats one).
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
	scene := newPageScene(block, seed)
	go scene.follow(stream.events)
	csrf := e.csrf(t, puck)
	const rounds = 25
	agentAdded, agentDeleted, pageAdded, pageDeleted := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	// agentMoves counts the agent's changes to each element of its own,
	// which the page never edits: the server sets each one's version.
	agentMoves := map[string]int{}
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
					agentMoves[id]++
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
			yield(rng)
		}
	}()
	// send posts one page batch and takes its answer.
	send := func(i int, batch []any) bool {
		scene.local(batch)
		resp := pageEdit(t, e, puck, map[string]any{"edit_id": fmt.Sprintf("converge-page-%08d", i), "ops": []any{
			map[string]any{"op": "elements", "block_id": block, "elements": batch}}}, "X-CSRF-Token", csrf)
		if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Errorf("page batch %d: %d %s", i, resp.StatusCode, body)
			return false
		}
		scene.answered(batch, resp)
		return true
	}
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
				c := copyEl(el)
				c["y"] = c["y"].(float64) + 1
				c["version"] = c["version"].(float64) + 1
				c["versionNonce"] = float64(rng.IntN(1 << 30))
				batch = append(batch, c)
			}
			// The page also deletes its own elements, and sends colours the
			// server writes in another form (M1: the page must adopt it).
			for id, el := range scene.live() {
				if strings.HasPrefix(id, "page-") && (i >= 5 && len(pageDeleted) == 0 || rng.IntN(6) == 0) && !inBatch[id] {
					c := map[string]any{}
					for k, v := range el {
						c[k] = v
					}
					c["isDeleted"], c["version"], c["versionNonce"] = true, c["version"].(float64)+1, float64(rng.IntN(1<<30))
					batch = append(batch, c)
					inBatch[id] = true
					pageDeleted[id] = true
				}
			}
			id := fmt.Sprintf("page-%d", i)
			pageAdded[id] = true
			n := rect(id, 300+i)
			n["version"], n["versionNonce"], n["strokeColor"] = float64(1), float64(rng.IntN(1<<30)), "#AA00FF"
			batch = append(batch, n)
			// And whatever is still unsaved, reapplied changes included.
			for _, u := range scene.unsaved() {
				if id := u.(map[string]any)["id"].(string); !inBatch[id] && id != n["id"] {
					inBatch[id] = true
					batch = append(batch, u)
				}
			}
			if !send(i, batch) {
				return
			}
			yield(rng)
		}
	}()
	wg.Wait()
	// The page saves what is still unsaved until nothing is, each time
	// after its stream has caught up with the board.
	for round := 0; ; round++ {
		_, seq := boardScene(t, e, block)
		scene.reach(t, seq)
		pending := scene.unsaved()
		if len(pending) == 0 {
			break
		}
		if round == 10 || !send(rounds+round, pending) {
			t.Fatalf("still unsaved after %d rounds: %d elements", round, len(pending))
		}
	}
	stored, _ := boardScene(t, e, block)
	seen := scene.live()
	if len(seen) != len(stored) {
		t.Fatalf("the page sees %d elements, the board holds %d", len(seen), len(stored))
	}
	for id, el := range stored {
		// The page holds each copy as Excalidraw restored it.
		el := excalidrawRestored(el)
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
		el, ok := stored[id]
		if !ok && !agentDeleted[id] {
			t.Errorf("the agent's %s was lost", id)
		}
		// Each change the server applied took the stored version plus one.
		if ok && el["version"] != float64(1+agentMoves[id]) {
			t.Errorf("the agent's %s: version %v after %d changes", id, el["version"], agentMoves[id])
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

// PR 8 review M1: the server rewrites ordinary owner input and stores it a
// version on; an owner's delete or move made at once, before that copy
// arrives, ties it with a nonce that loses, and must still win. One case
// per rewrite: an upper-case link host, a link with a space, a link to the
// server itself, upper-case hex, a colour name off the list.
func TestOwnerChangeBeatsTheServersRewrite(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "rewrite")
	e := startOAuth(t, sig)
	r := tool(t, e, "puck_save", map[string]any{"request_id": "rewrite-puck-000001", "puck": map[string]any{"scope": orchardScope, "title": "Board",
		"blocks": []any{map[string]any{"type": "board", "elements": []any{rect("anchor", 0)}}}}})
	puck, block := r["puck_id"].(string), r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	e.enrollOwner(t)
	_, before := boardScene(t, e, block)
	stream := openEvents(t, e, puck)
	scene := newPageScene(block, 1)
	go scene.follow(stream.events)
	// Every write after the connect scene reaches the page as a puck
	// event, so reach can wait for any seq read later.
	scene.connected(t, before)
	csrf := e.csrf(t, puck)
	n := 0
	send := func(batch []any) {
		t.Helper()
		n++
		scene.local(batch)
		resp := pageEdit(t, e, puck, map[string]any{"edit_id": fmt.Sprintf("rewrite-page-%08d", n), "ops": []any{
			map[string]any{"op": "elements", "block_id": block, "elements": batch}}}, "X-CSRF-Token", csrf)
		if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("page batch %d: %d %s", n, resp.StatusCode, body)
		}
		scene.answered(batch, resp)
	}
	const losing = 1<<31 - 2 // a nonce that loses any tie
	triggers := map[string]map[string]any{
		"upper-case link host":  {"link": "HTTPS://Example.COM/plan"},
		"a link with a space":   {"link": "https://example.com/a plan"},
		"a link to the server":  {"link": publicURL + "/p/" + puck + "/events"},
		"upper-case hex":        {"strokeColor": "#1971C2"},
		"a colour off the list": {"backgroundColor": "chartreuse"},
	}
	type want struct {
		deleted bool
		x       float64
	}
	wants := map[string]want{}
	i := 0
	for name, props := range triggers {
		for _, change := range []string{"delete", "move"} {
			i++
			id := fmt.Sprintf("t%02d", i)
			el := rect(id, 10*i)
			for k, v := range props {
				el[k] = v
			}
			el["version"], el["versionNonce"] = float64(1), float64(losing)
			raw, _ := json.Marshal(el)
			var drawn map[string]any
			_ = json.Unmarshal(raw, &drawn)
			send([]any{drawn})
			// At once, before the rewritten copy arrives.
			c := copyEl(drawn)
			c["version"], c["versionNonce"] = float64(2), float64(losing)
			if change == "delete" {
				c["isDeleted"] = true
				wants[id] = want{deleted: true}
			} else {
				c["x"] = float64(5000 + i)
				wants[id] = want{x: float64(5000 + i)}
			}
			send([]any{c})
			_ = name
		}
	}
	// Whatever lost is reapplied and saved, each time after the page's
	// stream has caught up with the board.
	for round := 0; ; round++ {
		_, seq := boardScene(t, e, block)
		scene.reach(t, seq)
		pending := scene.unsaved()
		if len(pending) == 0 {
			break
		}
		if round == 10 {
			t.Fatalf("still unsaved after %d rounds: %d elements", round, len(pending))
		}
		send(pending)
	}
	stored, seq := boardScene(t, e, block)
	scene.reach(t, seq)
	// Each owner change lost its tie to the server's rewrite at least once,
	// so the test forced the case it is about.
	scene.mu.Lock()
	for id := range wants {
		if scene.lostTies[id] == 0 {
			t.Errorf("%s: the owner's change never lost a tie", id)
		}
	}
	scene.mu.Unlock()
	seen := scene.live()
	for id, w := range wants {
		el, ok := stored[id]
		switch {
		case w.deleted && ok:
			t.Errorf("%s: the owner's delete was lost: %v", id, el)
		case !w.deleted && (!ok || el["x"] != w.x):
			t.Errorf("%s: the owner's move was lost: %v", id, el)
		}
		if p, ok := seen[id]; ok != !w.deleted || ok && (p["x"] != el["x"] || p["version"] != el["version"]) {
			t.Errorf("%s: the page %v, the board %v", id, p, el)
		}
	}
	if len(seen) != len(stored) {
		t.Errorf("the page sees %d elements, the board holds %d", len(seen), len(stored))
	}
}

// A sequenced update sends a board's elements before the puck event that
// carries the update's sequence number, so a page that has the puck
// event has the elements too: a page resuming from the last event ID
// misses none, and the convergence test's wait (reach) relies on it.
func TestStreamSendsThePuckEventAfterItsElements(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "puckorder")
	e := startOAuth(t, sig)
	r := tool(t, e, "puck_save", map[string]any{"request_id": "puckorder-puck-0001", "puck": map[string]any{"scope": orchardScope, "title": "Order", "blocks": []any{
		map[string]any{"type": "board", "elements": []any{rect("first", 0)}}}}})
	puck, block := r["puck_id"].(string), r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	e.enrollOwner(t)
	stream := openEvents(t, e, puck)
	trip := deadlineNear(t)
	recv := func() sseEvent {
		t.Helper()
		select {
		case ev, open := <-stream.events:
			if !open {
				t.Fatal("the stream ended")
			}
			return ev
		case <-trip:
			t.Fatal("no event before the test binary's deadline neared")
		}
		return sseEvent{}
	}
	for recv().Event != "scene" {
	}
	_, seq := boardScene(t, e, block)
	tool(t, e, "puck_save", map[string]any{"request_id": "puckorder-save-0001", "puck": map[string]any{"puck_id": puck, "blocks": []any{
		map[string]any{"block_id": block, "base_seq": seq, "elements": []any{rect("first", 0), rect("second", 20)}}}}})
	_, after := boardScene(t, e, block)
	if after <= seq {
		t.Fatalf("the save didn't move the seq: %d then %d", seq, after)
	}
	sawElements := false
	for {
		ev := recv()
		switch ev.Event {
		case "elements":
			if strings.Contains(ev.Data, `"second"`) {
				sawElements = true
			}
		case "puck":
			n, err := strconv.ParseInt(ev.ID, 10, 64)
			if err != nil {
				t.Fatalf("puck event without a sequence number: %+v", ev)
			}
			if n < after {
				continue
			}
			if !sawElements {
				t.Fatalf("the puck event for seq %d came before the elements it covers", n)
			}
			return
		}
	}
}

// #346: an edit's reply is written after the signet's lock is released, so
// the edit's own write can reach the page's stream first. Forced here: the
// reply is held until the page has every pushed copy of the batch's
// elements. The page must take that copy as its own write, not as a newer
// one to reapply its change on: for a new element whose colour the server
// rewrites (stored a version on), a moved one and a deleted one (a
// tombstone, stored without its position), it then sends only valid
// elements and converges with the board.
func TestOwnEventBeforeTheReply(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "ownevent")
	e := startOAuth(t, sig)
	r := tool(t, e, "puck_save", map[string]any{"request_id": "own-event-puck-0001", "puck": map[string]any{"scope": orchardScope, "title": "Board",
		"blocks": []any{map[string]any{"type": "board", "elements": []any{rect("anchor", 0)}}}}})
	puck, block := r["puck_id"].(string), r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	e.enrollOwner(t)
	stream := openEvents(t, e, puck)
	scene := newPageScene(block, 1)
	go func() {
		for ev := range stream.events {
			scene.apply(ev)
		}
	}()
	csrf := e.csrf(t, puck)
	// held, when set, is the batch whose reply waits for its pushes.
	var held []any
	editReplyHeld = func() {
		for _, x := range held {
			id := x.(map[string]any)["id"].(string)
			for end := time.Now().Add(30 * time.Second); scene.copiesOf(id) < 2; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(end) {
					return // the test then fails on what was pushed
				}
			}
		}
	}
	t.Cleanup(func() { editReplyHeld = nil })
	n := 0
	send := func(batch []any) {
		t.Helper()
		n++
		scene.local(batch)
		resp := pageEdit(t, e, puck, map[string]any{"edit_id": fmt.Sprintf("own-event-page-%04d", n), "ops": []any{
			map[string]any{"op": "elements", "block_id": block, "elements": batch}}}, "X-CSRF-Token", csrf)
		if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("page batch %d: %d %s", n, resp.StatusCode, body)
		}
		scene.answered(batch, resp)
	}
	// Three elements of the page's, each pushed once when drawn (their
	// first copy), with a colour the server rewrites.
	var drawn []any
	for i, id := range []string{"recolour", "move", "delete"} {
		el := rect(id, 10*i)
		el["version"], el["versionNonce"], el["strokeColor"] = float64(1), float64(7), "#AA00FF"
		drawn = append(drawn, el)
	}
	send(drawn)
	for _, x := range drawn {
		id := x.(map[string]any)["id"].(string)
		for end := time.Now().Add(30 * time.Second); scene.copiesOf(id) < 1; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s was never pushed", id)
			}
		}
	}
	// The held batch: each element's second copy is pushed before its
	// reply. The new one is new here, so its first copy is the second.
	live := scene.live()
	fresh := rect("fresh", 90)
	fresh["version"], fresh["versionNonce"], fresh["strokeColor"] = float64(1), float64(7), "#AA00FF"
	moved := copyEl(live["move"])
	moved["x"], moved["version"], moved["versionNonce"] = float64(500), moved["version"].(float64)+1, float64(9)
	deleted := copyEl(live["delete"])
	deleted["isDeleted"], deleted["strokeColor"], deleted["version"], deleted["versionNonce"] = true, "#AA00FF", deleted["version"].(float64)+1, float64(9)
	recolour := copyEl(live["recolour"])
	recolour["strokeColor"], recolour["version"], recolour["versionNonce"] = "#BB00FF", recolour["version"].(float64)+1, float64(9)
	held = []any{fresh, moved, deleted, recolour}
	scene.mu.Lock()
	scene.copies["fresh"] = 1 // counts from one, as the others do
	scene.mu.Unlock()
	send(held)
	held = nil
	// The pushes held during the batch are its own writes as stored, so
	// nothing is left to send again. (A page that took them as newer
	// copies would reapply its changes on them and send them all again.)
	if pending := scene.unsaved(); len(pending) > 0 {
		t.Fatalf("the batch's own pushed copies were taken as newer: %d elements to send again: %v", len(pending), pending)
	}
	// Whatever is still unsaved goes until nothing is.
	for round := 0; ; round++ {
		pending := scene.unsaved()
		if len(pending) == 0 {
			break
		}
		if round == 5 {
			t.Fatalf("still unsaved after %d rounds: %v", round, pending)
		}
		send(pending)
	}
	stored, _ := boardScene(t, e, block)
	seen := scene.live()
	if len(seen) != len(stored) {
		t.Fatalf("the page sees %d elements, the board holds %d", len(seen), len(stored))
	}
	for id, el := range stored {
		// The page holds each copy as Excalidraw restored it.
		el := excalidrawRestored(el)
		p := seen[id]
		if p == nil || p["version"] != el["version"] || p["x"] != el["x"] || p["strokeColor"] != el["strokeColor"] {
			t.Fatalf("element %s: page %v, board %v", id, p, el)
		}
	}
	if _, ok := stored["delete"]; ok || stored["move"]["x"] != float64(500) || stored["recolour"]["strokeColor"] != "#bb00ff" || stored["fresh"] == nil {
		t.Fatalf("the board lost a change: %v", stored)
	}
}
