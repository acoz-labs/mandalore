package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// staleBoardElements is how many large elements the stalled-reply tests
// store: 170 of about 46 KiB, about 7.6 MiB of stored JSON (the board
// holds 8 MiB), which a losing edit gets back in its reply. That is more
// than a socket's send buffer grows to (4 MiB on macOS and Linux) and the
// reader's 4 KiB, so the server's write blocks.
const staleBoardElements = 170

// stalledEditSave stores a large board, sends an edit whose every element
// loses, so its reply lists them all, from a client that reads only the
// reply's status line, and then saves over MCP to the same signet. It
// returns how long the save took, failing if it hasn't finished within
// failsafe or if the edit's reply wasn't stalled meanwhile.
func stalledEditSave(t *testing.T, failsafe time.Duration) time.Duration {
	t.Helper()
	e := startOAuth(t, testfixture.NewServerSignet(t, "stalledreply"))
	r := tool(t, e, "puck_save", map[string]any{"request_id": "stalled-reply-puck01", "puck": map[string]any{"scope": orchardScope, "title": "Board",
		"blocks": []any{map[string]any{"type": "board", "elements": []any{rect("anchor", 0)}}}}})
	puck, block := r["puck_id"].(string), r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	e.enrollOwner(t)
	var big, losing []any
	for i := range staleBoardElements {
		el := rect(fmt.Sprintf("big-%03d", i), i)
		el["type"], el["text"], el["version"], el["versionNonce"] = "text", strings.Repeat("x", 46<<10), 5, 1
		big = append(big, el)
		lose := rect(fmt.Sprintf("big-%03d", i), i)
		lose["version"], lose["versionNonce"] = 1, 1
		losing = append(losing, lose)
	}
	if resp := pageEdit(t, e, puck, map[string]any{"edit_id": "stalled-reply-seed-01", "ops": []any{map[string]any{"op": "elements", "block_id": block, "elements": big}}}); resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("storing the board: %d %s", resp.StatusCode, body)
	}
	ended := make(chan struct{})
	addr := serveHTTPWrapped(t, e.server, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.ServeHTTP(w, r)
			if strings.HasSuffix(r.URL.Path, "/edits") {
				close(ended)
			}
		})
	})
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.(*net.TCPConn).SetReadBuffer(4096)
	_ = conn.SetDeadline(time.Now().Add(failsafe))
	edit := fmt.Sprintf(`{"edit_id":"stalled-reply-edit-01","ops":[{"op":"elements","block_id":%q,"elements":%s}]}`, block, mustJSON(t, losing))
	if _, err := io.WriteString(conn, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", len(edit)))+edit); err != nil {
		t.Fatal(err)
	}
	// The status line arrives once the edit is applied and its reply is
	// being written; nothing more is read.
	status, err := bufio.NewReaderSize(conn, 16).ReadString('\n')
	if err != nil || !strings.HasPrefix(status, "HTTP/1.1 200") {
		t.Fatalf("the losing edit's reply: %q %v", status, err)
	}
	// The agent's save takes the signet's lock in dispatch, as every MCP
	// tool call does.
	save := mustJSON(t, map[string]any{"request_id": "stalled-reply-save01", "record": map[string]any{
		"kind": "decision", "summary": "Prune the pear", "body": "In winter.", "basis": "user-direction", "reason": "Synthetic", "scope": orchardScope}})
	start := time.Now()
	saved := make(chan string, 1)
	go func() {
		saved <- textOf(e.server.signets["/mcp"].call(context.Background(), pageAgent, "memory_save", save))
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
	select {
	case <-ended:
		t.Fatal("the edit's reply was all written: the reader didn't stall it")
	default:
	}
	// The stalled reader goes; its handler ends.
	conn.Close()
	<-ended
	return took
}

// #346: an owner's edit reply is written after the signet's lock is
// released, so a client that stops reading it doesn't hold up another
// session's save to the same signet. The fail-safe (45 s) is under the
// reply's own write deadline (about 60 s for 7.6 MiB), so a reply written
// under the lock fails here, on any build.
func TestStalledEditReplyDoesNotHoldTheSignet(t *testing.T) {
	stalledEditSave(t, 45*time.Second)
}

// The save's bound: it completes within 5 s of the stalled reply's status
// line (it takes well under a second alone). Wall-clock, so on a plain
// build only.
func TestStalledEditReplySaveWithinBound(t *testing.T) {
	plainBuildOnly(t)
	if took := stalledEditSave(t, 45*time.Second); took > 5*time.Second {
		t.Fatalf("the save took %v beside a stalled edit reply; the bound is 5 s", took)
	}
}

// #345: at most maxLargeEdits edits over 64 KiB (or chunked) are read at
// once, server-wide. One more is refused at once with 503 and Retry-After,
// before its body is read, and its connection closed; a small edit isn't
// held up; and once the large ones end, their slots are free again.
func TestLargeEditsShareACap(t *testing.T) {
	e, addr, puck, block, todo := editServer(t)
	const declared = 1 << 20
	var stalled []net.Conn
	for range maxLargeEdits {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", declared))+`{"edit_id":`); err != nil {
			t.Fatal(err)
		}
		stalled = append(stalled, conn)
	}
	slots := func(want int) {
		t.Helper()
		for end := time.Now().Add(30 * time.Second); len(e.server.bodies.edits) != want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("large edits holding slots: %d, want %d", len(e.server.bodies.edits), want)
			}
		}
	}
	slots(maxLargeEdits)
	for name, length := range map[string]string{
		"declared": fmt.Sprintf("Content-Length: %d\r\n", declared),
		"chunked":  "Transfer-Encoding: chunked\r\n",
	} {
		reply := rawClosed(t, addr, editHead(t, e, puck, length))
		if !strings.HasPrefix(reply, "HTTP/1.1 503") || !strings.Contains(reply, "\r\nRetry-After: ") {
			t.Errorf("one large edit too many (%s): %q", name, firstLine(reply))
		}
	}
	tick := fmt.Sprintf(`{"edit_id":"edit-cap-0000000001","ops":[{"op":"tick","block_id":%q,"todo_id":%q,"base_version":"x"}]}`, block, todo)
	if status := rawReply(t, addr, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", len(tick)))+tick); status != "HTTP/1.1 409 Conflict" {
		t.Errorf("a small edit beside them: %s", status)
	}
	for _, c := range stalled {
		c.Close()
	}
	slots(0)
	large := strings.Repeat(" ", maxMCPBodyBytes) + strings.Replace(tick, "0000000001", "0000000002", 1)
	if status := rawReply(t, addr, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", len(large)))+large); status != "HTTP/1.1 409 Conflict" {
		t.Errorf("a large edit once the slots are free: %s", status)
	}
}
