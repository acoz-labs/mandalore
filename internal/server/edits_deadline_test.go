package server

import (
	"bufio"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// editHead is the head of a signed-in page's edit POST, sent raw, with
// length as its Content-Length line ("" sends no length line).
func editHead(t *testing.T, e *oauthEnv, puck, length string) string {
	t.Helper()
	u, _ := url.Parse(publicURL)
	var cookies []string
	for _, c := range e.browser.Jar.Cookies(u) {
		cookies = append(cookies, c.Name+"="+c.Value)
	}
	if len(cookies) == 0 {
		t.Fatal("the owner isn't signed in")
	}
	return fmt.Sprintf("POST /p/%s/edits HTTP/1.1\r\nHost: memory.example.com\r\nCookie: %s\r\nOrigin: %s\r\nX-CSRF-Token: %s\r\nContent-Type: application/json\r\n%s\r\n",
		puck, strings.Join(cookies, "; "), publicURL, e.csrf(t, puck), length)
}

// editServer serves a signet with a page to edit over the server Run
// listens with, the owner signed in, and returns its address, the page and
// its to-do block and to-do.
func editServer(t *testing.T) (e *oauthEnv, addr, puck, block, todo string) {
	t.Helper()
	e = startOAuth(t, testfixture.NewServerSignet(t, "editdeadline"))
	puck, _, todo = pagePuck(t, e)
	e.enrollOwner(t)
	return e, serveHTTP(t, e.server), puck, blockOf(t, e, puck, "todos"), todo
}

// rawReply sends a request as is and returns the reply's status line.
func rawReply(t *testing.T, addr, request string) string {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	status, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("no reply: %v", err)
	}
	return strings.TrimSpace(status)
}

// A signed-in owner's edit body that trickles is cut off by a read
// deadline counting its declared size (#340), as a large MCP body's is.
// The same head with its body sent at once is read and checked (a stale
// tick: 409), so the cut-off isn't a refusal of the head.
func TestTricklingOwnerEditIsCutOff(t *testing.T) {
	e, addr, puck, block, todo := editServer(t)
	shorten(t, &largeGrace, 300*time.Millisecond)
	edit := fmt.Sprintf(`{"edit_id":"edit-deadline-000001","ops":[{"op":"tick","block_id":%q,"todo_id":%q,"base_version":"x"}]}`, block, todo)
	if status := rawReply(t, addr, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", len(edit)))+edit); status != "HTTP/1.1 409 Conflict" {
		t.Fatalf("the edit sent at once: %s", status)
	}
	// At a byte every 20 ms the body would take 80 s; its deadline, the
	// grace and 4,000 bytes at the minimum rate, cuts it off after about
	// 15 bytes.
	const body = 4000
	sent, _, reply := trickleReply(t, addr, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", body)), body, 20*time.Millisecond)
	if sent >= body/4 {
		t.Fatalf("the server read %d of %d trickled bytes", sent, body)
	}
	if !strings.HasPrefix(reply, "HTTP/1.1 408") {
		t.Fatalf("the trickled edit's reply: %q", reply)
	}
}

// The cut-off comes from that deadline: no sooner, and within a generous
// margin after. Wall-clock, so on a plain build only.
func TestTricklingOwnerEditCutOffWithinTheDeadline(t *testing.T) {
	plainBuildOnly(t)
	e, addr, puck, _, _ := editServer(t)
	shorten(t, &largeGrace, 500*time.Millisecond)
	const body = 4000
	_, after := trickle(t, addr, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", body)), body, 20*time.Millisecond)
	if want := largeDeadline(body); after < want-50*time.Millisecond || after > want+2*time.Second {
		t.Fatalf("closed %v after the body began, with a %v deadline", after, want)
	}
}

// An edit over the cap is refused, before any of its body is read when it
// declares its length. A chunked edit is read, up to the cap.
func TestOversizedEditIsRefusedAndChunkedIsRead(t *testing.T) {
	e, addr, puck, block, todo := editServer(t)
	if status := rawReply(t, addr, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", maxEditBytes+1))); !strings.HasPrefix(status, "HTTP/1.1 413") {
		t.Errorf("declared over the cap: %s", status)
	}
	chunked := editHead(t, e, puck, "Transfer-Encoding: chunked\r\n")
	edit := fmt.Sprintf(`{"edit_id":"edit-deadline-000002","ops":[{"op":"tick","block_id":%q,"todo_id":%q,"base_version":"x"}]}`, block, todo)
	if status := rawReply(t, addr, chunked+fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(edit), edit)); status != "HTTP/1.1 409 Conflict" {
		t.Errorf("a chunked edit: %s", status)
	}
	over := strings.Repeat(" ", maxEditBytes+1)
	if status := rawReply(t, addr, chunked+fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(over), over)); !strings.HasPrefix(status, "HTTP/1.1 413") {
		t.Errorf("chunked over the cap: %s", status)
	}
}
