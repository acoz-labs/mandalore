package server

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// Refused replies are whole (#387). A refusal of a request whose body
// nobody read to its end was flushed and its connection closed before
// net/http wrote a chunked reply's last chunk, so a strict client or a
// proxy saw a cut-off reply: behind Cloudflare a 502, and an MCP client
// with an expired token never saw its 401.

// serveCounting serves s over HTTP/1.1 on a listener that counts the bytes
// the server reads.
func serveCounting(t *testing.T, s *Server) (string, *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	read := &atomic.Int64{}
	srv := s.httpServer()
	go func() { _ = srv.Serve(countingListener{ln, read}) }()
	stopHTTP(t, srv)
	return ln.Addr().String(), read
}

// refusedReply sends head and then body, from another goroutine so a
// server that doesn't read it can't block the test, and reads the reply
// to the server's close. It fails unless the reply is one complete
// HTTP/1.1 response framed by Content-Length, parsed strictly, followed
// by the close. It returns the response, its body, and how many bytes the
// server read.
func refusedReply(t *testing.T, addr string, read *atomic.Int64, head string, body []byte) (*http.Response, string, int64) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// A fail-safe: a server that waits for the body fails here.
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	before := read.Load()
	if _, err := io.WriteString(conn, head); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = conn.Write(body) }()
	raw, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("reading to the close: %v after %q", err, raw)
	}
	br := bufio.NewReader(bytes.NewReader(raw))
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("no reply: %v (%q)", err, raw)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("cut-off reply: %v (%q)", err, raw)
	}
	if len(resp.TransferEncoding) != 0 || resp.Header.Get("Content-Length") != strconv.Itoa(len(got)) {
		t.Fatalf("not framed by Content-Length: %v %q (%q)", resp.TransferEncoding, resp.Header.Get("Content-Length"), raw)
	}
	if !resp.Close {
		t.Fatalf("the reply keeps the connection: %q", raw)
	}
	if n := br.Buffered(); n != 0 {
		t.Fatalf("%d bytes after the reply: %q", n, raw)
	}
	return resp, string(got), read.Load() - before
}

// postHead is a POST's request line and header, declaring a body of n
// bytes.
func postHead(path, contentType string, n int, extra ...string) string {
	return fmt.Sprintf("POST %s HTTP/1.1\r\nHost: memory.example.com\r\nContent-Type: %s\r\nAccept: application/json, text/event-stream\r\nContent-Length: %d\r\n%s\r\n", path, contentType, n, strings.Join(extra, ""))
}

// unreadBound is the most a server may read of a request whose body it
// doesn't read: the header and the rest of its first buffered read.
const unreadBound = 16 << 10

// Acceptance 1 and 3 on /mcp: a refused POST with a body (no token, a
// forged one, an expired one, over 64 KiB) gets one whole reply framed by
// Content-Length, its body unread (or, over 64 KiB, read no further than
// the prefix), and the connection closes after it. So does an OAuth
// endpoint's refusal of a body over its cap.
func TestRefusedMCPRepliesAreWhole(t *testing.T) {
	e := startOAuth(t, testfixture.NewServerSignet(t, "whole"))
	e.enrollOwner(t)
	redirect := "https://claude.ai/api/mcp/auth_callback"
	client := e.registerClient(t, "Synthetic", redirect)
	expired := e.tokens(t, client, redirect, "/mcp", "", ScopeRead)["access_token"].(string)
	e.clock.advance(time.Hour)
	live := e.tokens(t, client, redirect, "/mcp", "", ScopeRead)["access_token"].(string)
	addr, read := serveCounting(t, e.server)

	const declared = 200 << 10 // under net/http's 256 KiB drain
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"pad":"` + strings.Repeat("x", declared))[:declared]
	const js = "application/json"
	cases := []struct {
		name, head, status, challenge string
		bound                         int64
	}{
		{"no token", postHead("/mcp", js, declared), "401", `Bearer resource_metadata="` + publicURL + `/.well-known/oauth-protected-resource"`, unreadBound},
		{"forged token", postHead("/mcp", js, declared, "Authorization: Bearer forged\r\n"), "401", invalidTokenChallenge, unreadBound},
		{"expired token", postHead("/mcp", js, declared, "Authorization: Bearer "+expired+"\r\n"), "401", invalidTokenChallenge, unreadBound},
		{"wrong content type, no token", postHead("/mcp", "text/plain", declared), "401", "", unreadBound},
		// Read to 64 KiB and a byte, then refused: the rest stays unread.
		{"over 64 KiB", postHead("/mcp", js, declared, "Authorization: Bearer "+live+"\r\n"), "413", "", maxMCPBodyBytes + unreadBound},
		// The credential-less cap: read past 16 KiB, then refused.
		{"credential-less over the cap", postHead("/token", "application/x-www-form-urlencoded", declared), "400", "", maxFormBytes + unreadBound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp, got, n := refusedReply(t, addr, read, c.head, body)
			if !strings.HasPrefix(resp.Status, c.status) {
				t.Fatalf("status %s: %q", resp.Status, got)
			}
			if c.challenge != "" && resp.Header.Get("WWW-Authenticate") != c.challenge {
				t.Fatalf("challenge %q", resp.Header.Get("WWW-Authenticate"))
			}
			if n > c.bound {
				t.Fatalf("the server read %d bytes, over %d", n, c.bound)
			}
		})
	}
}

// With a valid token, a body of the wrong content type is read whole and
// refused by the SDK on a reply net/http completes itself; the connection
// stays (#336 review L2). Read strictly here too.
func TestWrongContentTypeMCPReplyIsWhole(t *testing.T) {
	e := startOAuth(t, testfixture.NewServerSignet(t, "ctype"))
	e.enrollOwner(t)
	redirect := "https://claude.ai/api/mcp/auth_callback"
	live := e.tokens(t, e.registerClient(t, "Synthetic", redirect), redirect, "/mcp", "", ScopeRead)["access_token"].(string)
	addr, _ := serveCounting(t, e.server)
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	_, _ = io.WriteString(conn, postHead("/mcp", "text/plain", len(body), "Authorization: Bearer "+live+"\r\n")+body)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("cut-off reply: %v", err)
	}
	if resp.StatusCode < 400 {
		t.Fatalf("status %s", resp.Status)
	}
}

// Acceptance 1 on /ingest/: each refusal of a body read short of its end is whole, framed by Content-Length, and
// followed by the close, with the body unread.
func TestRefusedIngestRepliesAreWhole(t *testing.T) {
	e, otherToken := startPush(t)
	addr, read := serveCounting(t, e.s)
	const declared = 200 << 10
	body := bytes.Repeat([]byte("x"), declared)
	head := func(token string) string {
		extra := ""
		if token != "" {
			extra = "Authorization: Bearer " + token + "\r\n"
		}
		return postHead(ingestPrefix+"pushed", "application/json", declared, extra)
	}
	check := func(t *testing.T, head string, body []byte, status string, bound int64) {
		t.Helper()
		resp, got, n := refusedReply(t, addr, read, head, body)
		if !strings.HasPrefix(resp.Status, status) {
			t.Fatalf("status %s: %q", resp.Status, got)
		}
		if n > bound {
			t.Fatalf("the server read %d bytes, over %d", n, bound)
		}
	}
	t.Run("no token", func(t *testing.T) { check(t, head(""), body, "401", unreadBound) })
	t.Run("another source's token", func(t *testing.T) { check(t, head(otherToken), body, "401", unreadBound) })
	t.Run("every slot held", func(t *testing.T) {
		for i := 0; i < maxConcurrentPushes; i++ {
			e.s.pushSlots <- struct{}{}
		}
		defer func() {
			for i := 0; i < maxConcurrentPushes; i++ {
				<-e.s.pushSlots
			}
		}()
		check(t, head(e.token), body, "409", unreadBound)
	})
	t.Run("cut off at the deadline", func(t *testing.T) {
		shorten(t, &ingestReadDeadline, 200*time.Millisecond)
		check(t, head(e.token), []byte("{"), "408", unreadBound)
	})
}

// Acceptance 2: through a reverse proxy, an expired token's refusal
// arrives as the server's 401 with its challenge, not a proxy's 502.
func TestRefusalThroughAReverseProxy(t *testing.T) {
	e := startOAuth(t, testfixture.NewServerSignet(t, "proxied"))
	e.enrollOwner(t)
	redirect := "https://claude.ai/api/mcp/auth_callback"
	expired := e.tokens(t, e.registerClient(t, "Synthetic", redirect), redirect, "/mcp", "", ScopeRead)["access_token"].(string)
	e.clock.advance(time.Hour)
	addr := serveHTTP(t, e.server)
	target, _ := url.Parse("http://" + addr)
	proxyErrors := make(chan error, 8)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		proxyErrors <- err
		w.WriteHeader(http.StatusBadGateway)
	}
	front := httptest.NewServer(proxy)
	defer front.Close()
	for _, token := range []string{"", expired} {
		req, _ := http.NewRequest(http.MethodPost, front.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
		req.Host = "memory.example.com"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
		select {
		case perr := <-proxyErrors:
			t.Fatalf("token %v: the proxy failed: %v", token != "", perr)
		default:
		}
		if err != nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("token %v: %d %v", token != "", resp.StatusCode, err)
		}
		if token != "" && resp.Header.Get("WWW-Authenticate") != invalidTokenChallenge {
			t.Fatalf("challenge %q", resp.Header.Get("WWW-Authenticate"))
		}
	}
}

// wrapLikeHandler wraps h in the refusal wrapper as Server.Handler does.
func wrapLikeHandler(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := &readMark{ReadCloser: r.Body}
		r.Body = body
		refusal := &closeOnRefusal{ResponseWriter: w, body: body, hasBody: r.ContentLength != 0}
		defer refusal.finish()
		h(refusal, r)
	})
}

// deadlineConn notes a write made with no write deadline set.
type deadlineConn struct {
	net.Conn
	deadline  atomic.Bool
	unbounded *atomic.Bool
}

func (c *deadlineConn) SetWriteDeadline(d time.Time) error {
	c.deadline.Store(!d.IsZero())
	return c.Conn.SetWriteDeadline(d)
}

func (c *deadlineConn) SetDeadline(d time.Time) error {
	c.deadline.Store(!d.IsZero())
	return c.Conn.SetDeadline(d)
}

func (c *deadlineConn) Write(p []byte) (int, error) {
	if !c.deadline.Load() {
		c.unbounded.Store(true)
	}
	return c.Conn.Write(p)
}

func (c *deadlineConn) CloseWrite() error { return c.Conn.(*net.TCPConn).CloseWrite() }

type deadlineListener struct {
	net.Listener
	unbounded *atomic.Bool
}

func (l deadlineListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &deadlineConn{Conn: c, unbounded: l.unbounded}, nil
}

// A held refusal larger than net/http's buffers is written under the
// write deadline from its first byte, so a peer that never reads can't
// hold the handler (#387 attacker pass).
func TestRefusalWritesUnderItsDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var unbounded atomic.Bool
	srv := &http.Server{Handler: wrapLikeHandler(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(bytes.Repeat([]byte("e"), 8<<10))
	})}
	go func() { _ = srv.Serve(deadlineListener{ln, &unbounded}) }()
	stopHTTP(t, srv)
	read := &atomic.Int64{}
	resp, got, _ := refusedReply(t, ln.Addr().String(), read, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 100000\r\n\r\n", []byte("abc"))
	if resp.StatusCode != http.StatusBadRequest || len(got) != 8<<10 {
		t.Fatalf("%s, %d bytes", resp.Status, len(got))
	}
	if unbounded.Load() {
		t.Fatal("the refusal was written with no write deadline")
	}
}

// A 4xx after the reply has started isn't a refusal to hold: the reply
// already went out as it was, and net/http completes it.
func TestStatusAfterTheReplyStartedIsNotHeld(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: wrapLikeHandler(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "partial ")
		w.(http.Flusher).Flush()
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "rest")
	}), ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = srv.Serve(ln) }()
	stopHTTP(t, srv)
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	_, _ = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\n0123456789")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || string(got) != "partial rest" {
		t.Fatalf("%s %q %v", resp.Status, got, err)
	}
}
