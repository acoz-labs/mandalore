package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// staleBoardElements is how many large elements the stalled-reply tests
// store, of about 46 KiB each, which a losing edit gets back in its
// reply: 170 on a plain build, about 7.6 MiB of stored JSON (the board
// holds 8 MiB), more than a socket's send buffer grows to (4 MiB on macOS
// and Linux); under the race detector, where storing that board is slow
// and internal/server runs near Go's timeout, 24, about 1.1 MiB. The test
// server's send buffer is fixed at 8 KiB and the reader's receive buffer
// at 4 KiB before they connect; loopback still takes up to about 400 KiB
// of a reply on macOS, so either size blocks the server's write.
func staleBoardElements() int {
	if raceEnabled {
		return 24
	}
	return 170
}

// staleBoard is a signed-in owner's board holding staleBoardElements large
// elements, served over the server Run listens with; edits counts the
// edit handlers that have returned.
type staleBoard struct {
	e            *oauthEnv
	addr         string
	puck, block  string
	edits        atomic.Int64
	ended        chan struct{}
	losingIDs    []string
	losingBodies []any
}

func newStaleBoard(t *testing.T, name string) *staleBoard {
	t.Helper()
	b := &staleBoard{e: startOAuth(t, testfixture.NewServerSignet(t, name)), ended: make(chan struct{}, 64)}
	r := tool(t, b.e, "puck_save", map[string]any{"request_id": "stale-board-puck-01", "puck": map[string]any{"scope": orchardScope, "title": "Board",
		"blocks": []any{map[string]any{"type": "board", "elements": []any{rect("anchor", 0)}}}}})
	b.puck, b.block = r["puck_id"].(string), r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	b.e.enrollOwner(t)
	var big []any
	for i := range staleBoardElements() {
		id := fmt.Sprintf("big-%03d", i)
		el := rect(id, i)
		el["type"], el["text"], el["version"], el["versionNonce"] = "text", strings.Repeat("x", 46<<10), 5, 1
		big = append(big, el)
		lose := rect(id, i)
		lose["version"], lose["versionNonce"] = 1, 1
		b.losingIDs, b.losingBodies = append(b.losingIDs, id), append(b.losingBodies, lose)
	}
	if resp := pageEdit(t, b.e, b.puck, map[string]any{"edit_id": "stale-board-seed-01", "ops": []any{map[string]any{"op": "elements", "block_id": b.block, "elements": big}}}); resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("storing the board: %d %s", resp.StatusCode, body)
	}
	// Served as Run serves, with each connection's send buffer at 8 KiB,
	// set on the listening socket so accepted ones start with it.
	ln, err := (&net.ListenConfig{Control: socketBuffer(syscall.SO_SNDBUF, 8<<10)}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := b.e.server.httpServer()
	inner := srv.Handler
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(w, r)
		if strings.HasSuffix(r.URL.Path, "/edits") {
			b.edits.Add(1)
			b.ended <- struct{}{}
		}
	})
	go func() { _ = srv.Serve(ln) }()
	stopHTTP(t, srv)
	b.addr = ln.Addr().String()
	return b
}

// socketBuffer sets a socket's buffer option before it connects or
// listens, so the kernel doesn't grow it past n.
func socketBuffer(option, n int) func(string, string, syscall.RawConn) error {
	return func(_, _ string, c syscall.RawConn) error {
		var err error
		if cerr := c.Control(func(fd uintptr) { err = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, option, n) }); cerr != nil {
			return cerr
		}
		return err
	}
}

// losing is an edit whose every element loses to the board's, so its
// answer would carry them all, with any extra elements after them.
func (b *staleBoard) losing(t *testing.T, editID string, extra ...any) string {
	t.Helper()
	return fmt.Sprintf(`{"edit_id":%q,"ops":[{"op":"elements","block_id":%q,"elements":%s}]}`, editID, b.block, mustJSON(t, append(append([]any{}, b.losingBodies...), extra...)))
}

// stall sends an edit from a client with a 4 KiB receive buffer that reads
// only the reply's status line, and returns that line and the connection,
// left open.
func (b *staleBoard) stall(t *testing.T, edit string, failsafe time.Duration) (string, net.Conn) {
	t.Helper()
	conn, err := (&net.Dialer{Control: socketBuffer(syscall.SO_RCVBUF, 4<<10)}).Dial("tcp", b.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(failsafe))
	if _, err := io.WriteString(conn, editHead(t, b.e, b.puck, fmt.Sprintf("Content-Length: %d\r\n", len(edit)))+edit); err != nil {
		t.Fatal(err)
	}
	status, err := bufio.NewReaderSize(conn, 16).ReadString('\n')
	if err != nil {
		t.Fatalf("no status line: %v", err)
	}
	return strings.TrimSpace(status), conn
}

// waitFor waits, up to a fail-safe of 30 s, for a condition the server's
// state reports (a slot count), not for a time.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("still waiting after 30 s for %s", what)
		}
	}
}

// stalledEditSave sends a losing edit from a client that reads only the
// reply's status line, and then saves over MCP to the same signet. It
// returns how long the save took, failing if it hasn't finished within
// failsafe or if the edit's reply wasn't stalled meanwhile.
func stalledEditSave(t *testing.T, failsafe time.Duration) time.Duration {
	t.Helper()
	b := newStaleBoard(t, "stalledreply")
	status, conn := b.stall(t, b.losing(t, "stalled-reply-edit-01"), failsafe)
	if !strings.HasPrefix(status, "HTTP/1.1 200") {
		t.Fatalf("the losing edit's reply: %q", status)
	}
	// The agent's save takes the signet's lock in dispatch, as every MCP
	// tool call does.
	save := mustJSON(t, map[string]any{"request_id": "stalled-reply-save01", "record": map[string]any{
		"kind": "decision", "summary": "Prune the pear", "body": "In winter.", "basis": "user-direction", "reason": "Synthetic", "scope": orchardScope}})
	start := time.Now()
	saved := make(chan string, 1)
	go func() {
		saved <- textOf(b.e.server.signets["/mcp"].call(context.Background(), pageAgent, "memory_save", save))
	}()
	var res string
	select {
	case res = <-saved:
	case <-time.After(failsafe):
		t.Fatalf("the save still waited after %v while an edit's reply was stalled", failsafe)
	}
	took := time.Since(start)
	if ok, _, code := envelope(t, res); !ok {
		t.Fatalf("the save beside the stalled reply: %s", code)
	}
	if b.edits.Load() != 0 {
		t.Fatal("the edit's reply was all written: the reader didn't stall it")
	}
	// The stalled reader goes; its handler ends.
	conn.Close()
	<-b.ended
	return took
}

// #346: an owner's edit reply is written after the signet's lock is
// released, so a client that stops reading it doesn't hold up another
// session's save to the same signet. The fail-safe (20 s) is under the
// reply's own write deadline (30 s and more), so a reply written under the
// lock fails here, on any build.
func TestStalledEditReplyDoesNotHoldTheSignet(t *testing.T) {
	stalledEditSave(t, 20*time.Second)
}

// The save's bound: it completes within 5 s of the stalled reply's status
// line (it takes well under a second alone). Wall-clock, so on a plain
// build only.
func TestStalledEditReplySaveWithinBound(t *testing.T) {
	plainBuildOnly(t)
	if took := stalledEditSave(t, 20*time.Second); took > 5*time.Second {
		t.Fatalf("the save took %v beside a stalled edit reply; the bound is 5 s", took)
	}
}

// A stalled reply holds its places (a small one for its body, a large slot
// for its answer) until its write deadline, then the server closes the
// connection and gives them back. The deadline is shortened to 2 s; its
// time is asserted only on a plain build.
func TestStalledReplyGivesItsPlacesBack(t *testing.T) {
	b := newStaleBoard(t, "replydeadline")
	shorten(t, &largeGrace, 2*time.Second)
	rate := largeRate
	largeRate = 1 << 40
	t.Cleanup(func() { largeRate = rate })
	gate := b.e.server.bodies
	status, conn := b.stall(t, b.losing(t, "reply-deadline-0001"), 45*time.Second)
	start := time.Now()
	if !strings.HasPrefix(status, "HTTP/1.1 200") {
		t.Fatalf("the losing edit's reply: %q", status)
	}
	if len(gate.edits) != 1 || len(gate.small) != 1 {
		t.Fatalf("while stalled: %d large, %d small places held, want 1 and 1", len(gate.edits), len(gate.small))
	}
	waitFor(t, "the stalled reply's places", func() bool { return len(gate.edits) == 0 && len(gate.small) == 0 })
	freed := time.Since(start)
	if _, err := io.Copy(io.Discard, conn); err != nil && !strings.Contains(err.Error(), "reset") {
		t.Fatalf("the connection after the deadline: %v", err)
	}
	if !raceEnabled && freed > largeGrace+3*time.Second {
		t.Fatalf("places freed %v after the reply began, with a %v deadline", freed, largeGrace)
	}
}

// #345: at most maxLargeEdits edits over 64 KiB (or chunked) are read at
// once, server-wide. One more is refused at once with 503 and Retry-After,
// before its body is read, and its connection closed; a small edit isn't
// held up; and once the large ones end, their slots are free again.
func TestLargeEditsShareACap(t *testing.T) {
	e, addr, puck, block := editServer(t)
	stalled := stallBodies(t, e, addr, puck, maxLargeEdits, 1<<20)
	waitFor(t, "the large slots", func() bool { return len(e.server.bodies.edits) == maxLargeEdits })
	for name, length := range map[string]string{
		"declared": fmt.Sprintf("Content-Length: %d\r\n", 1<<20),
		"chunked":  "Transfer-Encoding: chunked\r\n",
	} {
		reply := rawClosed(t, addr, editHead(t, e, puck, length))
		if !strings.HasPrefix(reply, "HTTP/1.1 503") || !strings.Contains(reply, "\r\nRetry-After: ") {
			t.Errorf("one large edit too many (%s): %q", name, firstLine(reply))
		}
	}
	stale := refusedEdit(block, "edit-cap-0000000001")
	if status := rawReply(t, addr, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", len(stale)))+stale); status != "HTTP/1.1 400 Bad Request" {
		t.Errorf("a small edit beside them: %s", status)
	}
	for _, c := range stalled {
		c.Close()
	}
	waitFor(t, "the large slots to free", func() bool { return len(e.server.bodies.edits) == 0 })
	large := strings.Repeat(" ", maxMCPBodyBytes) + refusedEdit(block, "edit-cap-0000000002")
	if status := rawReply(t, addr, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", len(large)))+large); status != "HTTP/1.1 400 Bad Request" {
		t.Errorf("a large edit once the slots are free: %s", status)
	}
}

// At most maxSmallEdits edits of 64 KiB or less are in flight at once,
// server-wide, whatever the session: one more gets 503 with Retry-After
// before its body is read; a large edit isn't held up; and once they end,
// a small edit lands.
func TestSmallEditsShareACap(t *testing.T) {
	e, addr, puck, block := editServer(t)
	stalled := stallBodies(t, e, addr, puck, maxSmallEdits, 4000)
	waitFor(t, "the small places", func() bool { return len(e.server.bodies.small) == maxSmallEdits })
	reply := rawClosed(t, addr, editHead(t, e, puck, "Content-Length: 4000\r\n"))
	if !strings.HasPrefix(reply, "HTTP/1.1 503") || !strings.Contains(reply, "\r\nRetry-After: ") {
		t.Errorf("one small edit too many: %q", firstLine(reply))
	}
	large := strings.Repeat(" ", maxMCPBodyBytes) + refusedEdit(block, "edit-small-00000001")
	if status := rawReply(t, addr, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", len(large)))+large); status != "HTTP/1.1 400 Bad Request" {
		t.Errorf("a large edit beside them: %s", status)
	}
	for _, c := range stalled {
		c.Close()
	}
	waitFor(t, "the small places to free", func() bool { return len(e.server.bodies.small) == 0 })
	stale := refusedEdit(block, "edit-small-00000002")
	if status := rawReply(t, addr, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", len(stale)))+stale); status != "HTTP/1.1 400 Bad Request" {
		t.Errorf("a small edit once the places are free: %s", status)
	}
}

// stallBodies opens n edits declaring length bytes, sends the start of
// each body and stops.
func stallBodies(t *testing.T, e *oauthEnv, addr, puck string, n, length int) []net.Conn {
	t.Helper()
	var out []net.Conn
	for range n {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if _, err := io.WriteString(conn, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", length))+`{"edit_id":`); err != nil {
			t.Fatal(err)
		}
		out = append(out, conn)
	}
	return out
}

// refusedEdit is a small board edit with an element that has no version:
// read and checked in full, it is refused with 400 and writes nothing.
func refusedEdit(block, editID string) string {
	return fmt.Sprintf(`{"edit_id":%q,"ops":[{"op":"elements","block_id":%q,"elements":[{"id":"unversioned","type":"rectangle","x":0,"y":0,"width":1,"height":1}]}]}`, editID, block)
}

// The first fix's attacker probe: small edits (about 19 KiB) whose losers
// come back as 7.6 MiB each, from clients that read only the status line.
// More of them than the small cap (24) go one after another: the first
// maxLargeEdits take the large slots for their answers and stall there;
// every other is refused with 503 before anything is written (the new
// element each carries isn't on the board). The heap's growth stays under
// the ceiling. On a plain build only, as bin/ci's plain step runs it:
// 24 answers of 7.6 MiB take about 13 s under the race detector, near the
// package's timeout (docs/repository.md).
func TestManySmallEditsWithLargeAnswersStayBounded(t *testing.T) {
	plainBuildOnly(t)
	b := newStaleBoard(t, "amplification")
	const edits = 24
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	var answered, refused []int
	for i := range edits {
		extra := rect(fmt.Sprintf("new-%02d", i), 1000+i)
		extra["version"], extra["versionNonce"] = 1, 1
		status, _ := b.stall(t, b.losing(t, fmt.Sprintf("amplify-edit-%06d", i), extra), 45*time.Second)
		switch {
		case strings.HasPrefix(status, "HTTP/1.1 200"):
			answered = append(answered, i)
		case strings.HasPrefix(status, "HTTP/1.1 503"):
			refused = append(refused, i)
		default:
			t.Fatalf("edit %d: %s", i, status)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if len(answered) != maxLargeEdits || len(b.e.server.bodies.edits) != maxLargeEdits {
		t.Fatalf("answered %v, refused %v; %d large slots held", answered, refused, len(b.e.server.bodies.edits))
	}
	stored, _ := boardScene(t, b.e, b.block)
	for _, i := range answered {
		if stored[fmt.Sprintf("new-%02d", i)] == nil {
			t.Errorf("answered edit %d's new element isn't on the board", i)
		}
	}
	for _, i := range refused {
		if stored[fmt.Sprintf("new-%02d", i)] != nil {
			t.Errorf("refused edit %d wrote its new element", i)
		}
	}
	// The ceiling: 4 large edits (body, decoded copy, answer) and 16 small.
	const ceiling = maxLargeEdits*3*maxEditBytes + maxSmallEdits*3*maxMCPBodyBytes
	if grew := int64(after.HeapInuse) - int64(before.HeapInuse); grew > ceiling {
		t.Errorf("the heap grew %d MiB with %d stalled answers; the ceiling is %d MiB", grew>>20, len(answered), ceiling>>20)
	}
}

// An answer is capped: an edit whose losers exceed the cap gets them in op
// order, whole under stale while they fit (the first always), the rest by
// ID under omitted, all within the cap; the cap counts the omitted IDs.
// A board named in two ops is refused, with nothing written.
func TestEditAnswerIsCapped(t *testing.T) {
	e := startOAuth(t, testfixture.NewServerSignet(t, "answercap"))
	r := tool(t, e, "puck_save", map[string]any{"request_id": "answer-cap-puck-001", "puck": map[string]any{"scope": orchardScope, "title": "Board",
		"blocks": []any{map[string]any{"type": "board", "elements": []any{rect("anchor", 0)}}}}})
	puck, block := r["puck_id"].(string), r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	e.enrollOwner(t)
	// 400 elements of about 1 KiB with long IDs: the omitted IDs alone are
	// more than one element, so a cap that left them out would overflow.
	var stored, losing []any
	var ids []string
	for i := range 400 {
		id := fmt.Sprintf("element-with-a-long-identifier-%04d", i)
		el := rect(id, i)
		el["type"], el["text"], el["version"], el["versionNonce"] = "text", strings.Repeat("y", 1000), 5, 1
		stored = append(stored, el)
		lose := rect(id, i)
		lose["version"], lose["versionNonce"] = 1, 1
		losing, ids = append(losing, lose), append(ids, id)
	}
	if resp := pageEdit(t, e, puck, map[string]any{"edit_id": "answer-cap-seed-0001", "ops": []any{map[string]any{"op": "elements", "block_id": block, "elements": stored}}}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("storing the board: %d", resp.StatusCode)
	}
	shortenInt(t, &largeReplyCap, 100<<10)
	resp := pageEdit(t, e, puck, map[string]any{"edit_id": "answer-cap-edit-0001", "ops": []any{map[string]any{"op": "elements", "block_id": block, "elements": losing}}})
	raw, _ := io.ReadAll(resp.Body)
	var answer struct {
		Stale   map[string][]map[string]any `json:"stale"`
		Omitted map[string][]string         `json:"omitted"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &answer) != nil {
		t.Fatalf("a losing edit: %d %.200s", resp.StatusCode, raw)
	}
	if len(raw) > largeReplyCap {
		t.Errorf("the answer is %d bytes; the cap is %d", len(raw), largeReplyCap)
	}
	var got []string
	for _, el := range answer.Stale[block] {
		got = append(got, el["id"].(string))
	}
	whole := len(got)
	got = append(got, answer.Omitted[block]...)
	if whole == 0 || len(answer.Omitted[block]) == 0 || strings.Join(got, ",") != strings.Join(ids, ",") {
		t.Errorf("%d whole and %d omitted, in order %v", whole, len(answer.Omitted[block]), got[:min(5, len(got))])
	}
	extra := rect("twice", 0)
	extra["version"], extra["versionNonce"] = 1, 1
	op := map[string]any{"op": "elements", "block_id": block, "elements": []any{extra}}
	if resp := pageEdit(t, e, puck, map[string]any{"edit_id": "answer-cap-edit-0002", "ops": []any{op, op}}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a board named twice: %d", resp.StatusCode)
	}
	if scene, _ := boardScene(t, e, block); scene["twice"] != nil {
		t.Error("the refused edit wrote its element")
	}
}

func shortenInt(t *testing.T, v *int, n int) {
	t.Helper()
	old := *v
	*v = n
	t.Cleanup(func() { *v = old })
}

// replyFit's size bounds the answer's encoding, and the answer is valid
// JSON within the cap, with the first loser whole when it's forced in.
// Unforced, a size over the cap with nothing whole says even the omitted
// IDs don't fit: the caller then takes a large slot or forces the first.
func TestAnswerSizeBoundsItsEncoding(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 7))
	for round := range 500 {
		var losers []staleEntry
		for b := range 1 + rng.IntN(4) {
			for i := range rng.IntN(30) {
				el := mustJSON(t, map[string]any{"id": fmt.Sprintf("e%d-%d", b, i), "text": strings.Repeat("z", rng.IntN(3000))})
				losers = append(losers, staleEntry{block: fmt.Sprintf("blk-%d", b), id: fmt.Sprintf("e%d-%d", b, i), size: len(el), raw: el})
			}
		}
		limit := 64 + rng.IntN(40000)
		force := rng.IntN(2) == 0
		whole, size := replyFit(losers, limit, force)
		body := staleReply(losers, whole)
		var parsed map[string]map[string][]json.RawMessage
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("round %d: %v: %s", round, err, body)
		}
		if len(body) > size || size > limit && whole > 0 && !(force && whole == 1) {
			t.Fatalf("round %d: %d bytes, sized %d, limit %d, whole %d", round, len(body), size, limit, whole)
		}
		if force && len(losers) > 0 && whole == 0 {
			t.Fatalf("round %d: the first loser wasn't forced in", round)
		}
	}
}

// The page converges through omitted: a page that doesn't know the stored
// versions (its events come late) sends 20 elements that all lose, and
// its answers carry only a few whole; the rest it keeps unsaved and sends
// again until each comes back, its change is reapplied on top and saved,
// and the page and the board agree, with every change of the owner's.
func TestPageConvergesThroughOmitted(t *testing.T) {
	e := startOAuth(t, testfixture.NewServerSignet(t, "omitted"))
	var stored, mine []any
	for i := range 20 {
		el := rect(fmt.Sprintf("o%02d", i), i)
		el["version"], el["versionNonce"], el["text"], el["type"] = 5, 1, strings.Repeat("s", 500), "text"
		stored = append(stored, el)
		// The stored copies are at version 1 (an agent's write); the
		// page's, at version 1 with the highest nonce, lose the tie.
		m := rect(fmt.Sprintf("o%02d", i), 100+i)
		m["version"], m["versionNonce"] = float64(1), float64(1<<31-1)
		mine = append(mine, m)
	}
	r := tool(t, e, "puck_save", map[string]any{"request_id": "omitted-puck-000001", "puck": map[string]any{"scope": orchardScope, "title": "Board",
		"blocks": []any{map[string]any{"type": "board", "elements": stored}}}})
	puck, block := r["puck_id"].(string), r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	e.enrollOwner(t)
	shortenInt(t, &smallReplyCap, 3000)
	shortenInt(t, &largeReplyCap, 3000)
	scene := newPageScene(block, 1)
	csrf := e.csrf(t, puck)
	batch := mine
	omitted := 0
	for round := 0; len(batch) > 0; round++ {
		if round == 30 {
			t.Fatalf("still unsaved after %d rounds: %d elements", round, len(batch))
		}
		scene.local(batch)
		resp := pageEdit(t, e, puck, map[string]any{"edit_id": fmt.Sprintf("omitted-page-%06d", round), "ops": []any{
			map[string]any{"op": "elements", "block_id": block, "elements": batch}}}, "X-CSRF-Token", csrf)
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
			t.Fatalf("round %d: %d", round, resp.StatusCode)
		}
		raw, _ := io.ReadAll(resp.Body)
		var answer struct {
			Omitted map[string][]string `json:"omitted"`
		}
		_ = json.Unmarshal(raw, &answer)
		omitted += len(answer.Omitted[block])
		resp.Body = io.NopCloser(strings.NewReader(string(raw)))
		scene.answered(batch, resp)
		batch = scene.unsaved()
	}
	if omitted == 0 {
		t.Fatal("no answer omitted an element: the cap wasn't reached")
	}
	// The page's stream opens only now, as if its events came late: until
	// then the page didn't know the stored copies, so only the answers
	// told it which of its changes were saved. Then the stream's copies
	// (the server rewrites some of what the page sends, a version on):
	// its connect scene first, and after each save the page waits for
	// the stream to reach the board's seq before sending what is unsaved.
	_, before := boardScene(t, e, block)
	stream := openEvents(t, e, puck)
	go scene.follow(stream.events)
	scene.connected(t, before)
	for late := 0; ; late++ {
		_, seq := boardScene(t, e, block)
		scene.reach(t, seq)
		pending := scene.unsaved()
		if len(pending) == 0 {
			break
		}
		if late == 10 {
			t.Fatalf("still unsaved after %d late rounds: %d elements", late, len(pending))
		}
		scene.local(pending)
		resp := pageEdit(t, e, puck, map[string]any{"edit_id": fmt.Sprintf("omitted-page-late-%06d", late), "ops": []any{
			map[string]any{"op": "elements", "block_id": block, "elements": pending}}}, "X-CSRF-Token", csrf)
		scene.answered(pending, resp)
	}
	board, _ := boardScene(t, e, block)
	seen := scene.live()
	for id, el := range board {
		if p := seen[id]; p == nil || p["version"] != el["version"] || p["x"] != el["x"] {
			t.Fatalf("element %s: page %v, board %v", id, p, el)
		}
		if strings.HasPrefix(id, "o") && el["x"].(float64) < 100 {
			t.Fatalf("the owner's change to %s was lost: %v", id, el)
		}
	}
}

// A 503 for lack of a large slot records nothing: the page's retry, the
// same body under the same edit_id, lands, and a second copy of it changes
// nothing.
func TestRefusedBoardEditLandsOnRetry(t *testing.T) {
	e, addr, puck, board := editServer(t)
	// Over 64 KiB as sent: a text element of 40 KiB after 30 KiB of
	// whitespace.
	text := pageRect("retried", 50, 1)
	text["type"], text["text"] = "text", strings.Repeat("c", 40<<10)
	edit := append([]byte(strings.Repeat(" ", 30<<10)), mustJSON(t, map[string]any{"edit_id": "refused-board-00001", "ops": []any{
		map[string]any{"op": "elements", "block_id": board, "elements": []any{text}}}})...)
	request := editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", len(edit))) + string(edit)
	var releases []func()
	for range maxLargeEdits {
		r, ok := e.server.bodies.takeEdit()
		if !ok {
			t.Fatal("a large slot was busy")
		}
		releases = append(releases, r)
	}
	// Refused before its body is read: the reply, then a close the sender
	// may see as a reset.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	_, _ = io.WriteString(conn, request)
	reply, _ := io.ReadAll(conn)
	conn.Close()
	if !strings.HasPrefix(string(reply), "HTTP/1.1 503") {
		t.Fatalf("with every large slot busy: %q", firstLine(string(reply)))
	}
	for _, r := range releases {
		r()
	}
	if status := rawReply(t, addr, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", len(edit)))+string(edit)); status != "HTTP/1.1 204 No Content" {
		t.Fatalf("the retry: %s", status)
	}
	// A second copy loses the version tie to the stored element, which
	// comes back for the page to adopt: nothing is written.
	_, before := boardScene(t, e, board)
	if status := rawReply(t, addr, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", len(edit)))+string(edit)); status != "HTTP/1.1 200 OK" {
		t.Fatalf("a second copy: %s", status)
	}
	if _, after := boardScene(t, e, board); after != before {
		t.Fatalf("a second copy wrote: seq %d, was %d", after, before)
	}
	if els, _ := boardScene(t, e, board); els["retried"] == nil || len(els["retried"]["text"].(string)) != 40<<10 {
		t.Fatalf("the retried element: %v", els["retried"])
	}
}
