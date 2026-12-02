package server

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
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
// listens with, its handler wrapped by any wrap given, the owner signed
// in, and returns its address, the page and its to-do block and to-do.
func editServer(t *testing.T, wrap ...func(http.Handler) http.Handler) (e *oauthEnv, addr, puck, block, todo string) {
	t.Helper()
	e = startOAuth(t, testfixture.NewServerSignet(t, "editdeadline"))
	puck, _, todo = pagePuck(t, e)
	e.enrollOwner(t)
	w := func(h http.Handler) http.Handler { return h }
	if len(wrap) > 0 {
		w = wrap[0]
	}
	return e, serveHTTPWrapped(t, e.server, w), puck, blockOf(t, e, puck, "todos"), todo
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

// rawClosed sends a request as is and returns the whole reply, failing if
// the server keeps the connection open past 30 s.
func rawClosed(t *testing.T, addr, request string) string {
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
	reply, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("the connection stayed open: %v (reply %q)", err, firstLine(string(reply)))
	}
	return string(reply)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\r\n")
	return line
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

// An edit over the cap is refused and its connection closed at once:
// before any of its body is read when it declares its length, and as soon
// as a chunked one passes the cap, even if its sender then stalls. A
// chunked edit is read, up to the cap.
func TestOversizedEditIsRefusedAndChunkedIsRead(t *testing.T) {
	e, addr, puck, block, todo := editServer(t)
	if reply := rawClosed(t, addr, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", maxEditBytes+1))); !strings.HasPrefix(reply, "HTTP/1.1 413") {
		t.Errorf("declared over the cap: %s", firstLine(reply))
	}
	chunked := editHead(t, e, puck, "Transfer-Encoding: chunked\r\n")
	edit := fmt.Sprintf(`{"edit_id":"edit-deadline-000002","ops":[{"op":"tick","block_id":%q,"todo_id":%q,"base_version":"x"}]}`, block, todo)
	if status := rawReply(t, addr, chunked+fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(edit), edit)); status != "HTTP/1.1 409 Conflict" {
		t.Errorf("a chunked edit: %s", status)
	}
	// The chunk runs past the cap and then stalls, with the deadline (78 s)
	// far off: the reply and the close come within rawClosed's 30 s.
	if reply := rawClosed(t, addr, chunked+fmt.Sprintf("%x\r\n%s", maxEditBytes+100, strings.Repeat(" ", maxEditBytes+1))); !strings.HasPrefix(reply, "HTTP/1.1 413") {
		t.Errorf("chunked over the cap: %s", firstLine(reply))
	}
}

// Once an edit's body is in, its deadline no longer applies: an edit that
// waits past it for the signet's lock keeps its request's context, and its
// connection takes the next request. (puckEdits clears the deadline; Go
// 1.26's net/http also clears it when its background read starts at the
// body's end, so this guards the behaviour, not that one line.)
func TestEditDeadlineEndsWithTheBody(t *testing.T) {
	ended := make(chan error, 2)
	e, addr, puck, block, todo := editServer(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.ServeHTTP(w, r)
			ended <- r.Context().Err()
		})
	})
	shorten(t, &largeGrace, 200*time.Millisecond)
	g, err := e.server.findPuck(puck)
	if err != nil || g == nil {
		t.Fatalf("the page's signet: %v", err)
	}
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	replies := bufio.NewReader(conn)
	send := func(id string) {
		t.Helper()
		edit := fmt.Sprintf(`{"edit_id":%q,"ops":[{"op":"tick","block_id":%q,"todo_id":%q,"base_version":"x"}]}`, id, block, todo)
		if _, err := io.WriteString(conn, editHead(t, e, puck, fmt.Sprintf("Content-Length: %d\r\n", len(edit)))+edit); err != nil {
			t.Fatal(err)
		}
	}
	read := func(what string) {
		t.Helper()
		if err := <-ended; err != nil {
			t.Fatalf("%s: the handler lost its request: %v", what, err)
		}
		resp, err := http.ReadResponse(replies, nil)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusConflict || resp.Close {
			t.Fatalf("%s: %d, close %v", what, resp.StatusCode, resp.Close)
		}
	}
	g.mu.Lock()
	send("edit-deadline-000003")
	// Not a timing assertion: only past the deadline, whatever the load.
	time.Sleep(5 * largeGrace)
	g.mu.Unlock()
	read("the edit that waited")
	send("edit-deadline-000004")
	read("the next edit on its connection")
}
