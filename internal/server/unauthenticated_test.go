package server

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// serveHTTP serves s with the server Run listens with, on a plain TCP
// listener as behind a tunnel, and returns its address.
func serveHTTP(t *testing.T, s *Server) string {
	t.Helper()
	return serveHTTPWrapped(t, s, func(h http.Handler) http.Handler { return h })
}

// serveHTTPWrapped is serveHTTP with the server's handler wrapped.
func serveHTTPWrapped(t *testing.T, s *Server, wrap func(http.Handler) http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := s.httpServer()
	srv.Handler = wrap(srv.Handler)
	go func() { _ = srv.Serve(ln) }()
	stopHTTP(t, srv)
	return ln.Addr().String()
}

// stopHTTP stops srv at cleanup once its handlers have returned, before
// the cleanups registered ahead of it (the server it serves, shortened
// bounds). Connections a test opened later are closed first.
func stopHTTP(t *testing.T, srv *http.Server) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("handlers still running at cleanup: %v", err)
			_ = srv.Close()
		}
	})
}

// shorten sets a read bound for one test.
func shorten(t *testing.T, v *time.Duration, d time.Duration) {
	t.Helper()
	old := *v
	*v = d
	t.Cleanup(func() { *v = old })
}

// trickle sends head and then body a byte at a time, every interval,
// until the server closes the connection or the body is all sent. It
// returns how many body bytes went out and how long after the body began
// the server closed.
func trickle(t *testing.T, addr, head string, body int, interval time.Duration) (int, time.Duration) {
	t.Helper()
	sent, after, _ := trickleReply(t, addr, head, body, interval)
	return sent, after
}

// trickleReply is trickle that also returns what the server sent back.
func trickleReply(t *testing.T, addr, head string, body int, interval time.Duration) (int, time.Duration, string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, head); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	closed := make(chan time.Duration, 1)
	var reply bytes.Buffer
	go func() {
		// Reads any reply and then waits for the close.
		_, _ = io.Copy(&reply, conn)
		closed <- time.Since(start)
	}()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	// A fail-safe only: the server should close long before it.
	failsafe := time.NewTimer(60 * time.Second)
	defer failsafe.Stop()
	sent := 0
	for {
		select {
		case d := <-closed:
			return sent, d, reply.String()
		case <-failsafe.C:
			t.Fatalf("the server still held the connection after %d of %d bytes", sent, body)
		case <-tick.C:
			if sent == body {
				continue
			}
			if _, err := conn.Write([]byte("a")); err == nil {
				sent++
			}
		}
	}
}

// unauthenticatedRequests are requests that carry no valid credential, one
// per kind of route: the OAuth endpoints, the owner's passkey ceremonies,
// the consent form, a page with no or a forged owner session, the health
// check, two of the page routes 4.0 removed (404s), and MCP with no or a
// forged bearer token. Each declares a body of n bytes.
func unauthenticatedRequests(n int) map[string]string {
	head := func(method, path, contentType string, extra ...string) string {
		return fmt.Sprintf("%s %s HTTP/1.1\r\nHost: memory.example.com\r\nContent-Type: %s\r\nContent-Length: %d\r\n%s\r\n", method, path, contentType, n, strings.Join(extra, ""))
	}
	forged := "Cookie: " + sessionCookie + "=forged\r\n"
	const form, js = "application/x-www-form-urlencoded", "application/json"
	return map[string]string{
		"token":              head(http.MethodPost, "/token", form),
		"revocation":         head(http.MethodPost, "/revoke", form),
		"registration":       head(http.MethodPost, "/register", js),
		"consent":            head(http.MethodPost, "/consent", form),
		"owner login":        head(http.MethodPost, "/owner/login/begin", js),
		"owner login end":    head(http.MethodPost, "/owner/login/finish?ceremony=x", js),
		"owner enrollment":   head(http.MethodPost, "/owner/register/begin", js),
		"owner enroll end":   head(http.MethodPost, "/owner/register/finish?ceremony=x", js),
		"authorization":      head(http.MethodGet, "/authorize", form),
		"metadata":           head(http.MethodGet, "/.well-known/oauth-authorization-server", js),
		"page, signed out":   head(http.MethodGet, "/c/chc-0123456789abcdefghjkmnpqrs", js),
		"health check":       head(http.MethodGet, "/healthz", js),
		"page, forged":       head(http.MethodGet, "/c/chc-0123456789abcdefghjkmnpqrs", js, forged),
		"enrollment, forged": head(http.MethodPost, "/owner/register/begin", js, forged, "Origin: "+publicURL+"\r\n"),
		"removed page edit":  head(http.MethodPost, removedPageEdit, js),
		"removed page asset": head(http.MethodGet, removedPageAsset, js),
		"mcp, no bearer":     head(http.MethodPost, "/mcp", js),
		"mcp, forged":        head(http.MethodPost, "/mcp", js, "Authorization: Bearer forged\r\n"),
	}
}

// A sender that trickles an unauthenticated body is cut off by its read
// deadline, long before the body is in, on every kind of route: the
// handlers that read a body and the ones net/http drains after the reply.
func TestTricklingUnauthenticatedBodyIsCutOff(t *testing.T) {
	e := startOAuth(t, testfixture.NewServerSignet(t, "alpha"))
	shorten(t, &unauthBodyDeadline, 300*time.Millisecond)
	addr := serveHTTP(t, e.server)
	// At a byte every 20 ms the body would take 80 s; the deadline cuts it
	// off after about 15 bytes.
	const body = 4000
	for name, head := range unauthenticatedRequests(body) {
		t.Run(name, func(t *testing.T) {
			if sent, _ := trickle(t, addr, head, body, 20*time.Millisecond); sent >= body/4 {
				t.Fatalf("the server read %d of %d trickled bytes", sent, body)
			}
		})
	}
}

// The cut-off comes from the read deadline: no sooner, and within a
// generous margin after. Wall-clock, so on a plain build only.
func TestTricklingSenderCutOffWithinTheDeadline(t *testing.T) {
	plainBuildOnly(t)
	e := startOAuth(t, testfixture.NewServerSignet(t, "alpha"))
	shorten(t, &unauthBodyDeadline, 500*time.Millisecond)
	addr := serveHTTP(t, e.server)
	const body = 4000
	for _, name := range []string{"token", "health check"} {
		_, after := trickle(t, addr, unauthenticatedRequests(body)[name], body, 20*time.Millisecond)
		if after < unauthBodyDeadline-50*time.Millisecond || after > unauthBodyDeadline+2*time.Second {
			t.Fatalf("%s: closed %v after the body began, with a %v deadline", name, after, unauthBodyDeadline)
		}
	}
}

// A slow header is cut off server-wide, before any handler runs.
func TestTricklingHeaderIsCutOff(t *testing.T) {
	e := startOAuth(t, testfixture.NewServerSignet(t, "alpha"))
	shorten(t, &headerDeadline, 300*time.Millisecond)
	addr := serveHTTP(t, e.server)
	const header = 4000
	// The "body" here is the rest of the header block.
	for _, path := range []string{"/token", "/mcp", "/healthz"} {
		if sent, _ := trickle(t, addr, "POST "+path+" HTTP/1.1\r\nHost: memory.example.com\r\nX-Slow: ", header, 20*time.Millisecond); sent >= header/4 {
			t.Fatalf("%s: the server read %d of %d trickled header bytes", path, sent, header)
		}
	}
}

// An unauthenticated body over the cap is refused and its connection
// closed, on every route that reads one. A refusal before the read would
// leave the connection open for the next request: the close shows the cap
// stopped the read.
func TestOversizedUnauthenticatedBodyIsRefused(t *testing.T) {
	e := startOAuth(t, testfixture.NewServerSignet(t, "alpha"))
	addr := serveHTTP(t, e.server)
	e.enrollOwner(t)
	// Sign-in reads its body only for a live ceremony.
	_, begin := e.postJSON(t, e.browser, "/owner/login/begin", map[string]string{})
	login := strings.Replace(unauthenticatedRequests(0)["owner login end"], "ceremony=x", "ceremony="+begin["ceremony"].(string), 1)
	const body = maxFormBytes + 4096
	routes := map[string]string{"owner login end": strings.Replace(login, "Content-Length: 0", fmt.Sprintf("Content-Length: %d", body), 1)}
	for _, name := range []string{"token", "revocation", "registration", "consent", "owner enrollment"} {
		routes[name] = unauthenticatedRequests(body)[name]
	}
	for name, head := range routes {
		t.Run(name, func(t *testing.T) {
			conn, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
			// A valid start, then padding: the cap, not the syntax, stops it.
			start := "a="
			if strings.Contains(head, "application/json") {
				start = `{"a":"`
			}
			if _, err := io.WriteString(conn, head+start+strings.Repeat("a", body-len(start))); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode < 400 || resp.StatusCode >= 500 {
				t.Fatalf("status %d, want a refusal", resp.StatusCode)
			}
			if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !isReset(err) {
				t.Fatalf("connection still open after the refusal: %v", err)
			}
		})
	}
}

func isReset(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && strings.Contains(op.Err.Error(), "reset")
}

// An authenticated MCP request takes neither bound: its body may pass the
// unauthenticated cap, and bodies.go sets its deadlines.
func TestAuthenticatedBodyIsNotCappedAsUnauthenticated(t *testing.T) {
	e := startOAuth(t, testfixture.NewServerSignet(t, "alpha"))
	shorten(t, &unauthBodyDeadline, 300*time.Millisecond)
	addr := serveHTTP(t, e.server)
	e.enrollOwner(t)
	client := e.registerClient(t, "Synthetic Code", "http://127.0.0.1:7/callback")
	token := e.tokens(t, client, "http://127.0.0.1:7/callback", "/mcp", "", ScopeRead)["access_token"].(string)
	body := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"_meta":{"pad":"` + strings.Repeat("a", 2*maxFormBytes) + `"}}}`
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/mcp", bytes.NewReader([]byte(body)))
	req.Host = "memory.example.com"
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(out), `"result"`) {
		t.Fatalf("status %d: %s", resp.StatusCode, out)
	}
}

// Trickling senders on every unauthenticated route, at once and several
// per route, hold neither the large-body slots nor a place in a device's
// count of bodies being read: an authenticated large upload takes the
// server's slot at once while they trickle. An authenticated trickler,
// sent last, shows the count is observed: it holds its device's place.
// The counts are read only once every sender has reached the point where
// it would hold a place: its handler began reading its body or its reply,
// or returned. (A place taken and given back before then isn't seen; one
// kept is.)
func TestTricklingSendersHoldNoLargeBodySlot(t *testing.T) {
	e := startOAuth(t, testfixture.NewServerSignet(t, "alpha"))
	shorten(t, &largeSlotWait, 50*time.Millisecond)
	reached := make(chan string, 64)
	addr := serveHTTPWrapped(t, e.server, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var once sync.Once
			signal := func() { once.Do(func() { reached <- r.URL.Path }) }
			r.Body = &firstRead{ReadCloser: r.Body, read: signal}
			defer signal()
			h.ServeHTTP(&replyStarted{ResponseWriter: w, started: signal}, r)
		})
	})
	e.enrollOwner(t)
	client := e.registerClient(t, "Synthetic Code", "http://127.0.0.1:7/callback")
	token := e.tokens(t, client, "http://127.0.0.1:7/callback", "/mcp", "", ScopeReadWrite)["access_token"].(string)
	const body = 4000
	open := func(head string) {
		t.Helper()
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if _, err := io.WriteString(conn, head+"a"); err != nil {
			t.Fatal(err)
		}
	}
	senders := 0
	for range 3 {
		for _, head := range unauthenticatedRequests(body) {
			open(head)
			senders++
		}
	}
	open(fmt.Sprintf("POST /mcp HTTP/1.1\r\nHost: memory.example.com\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nAccept: application/json, text/event-stream\r\nContent-Length: %d\r\n\r\n", token, body))
	senders++
	timeout := time.After(30 * time.Second)
	for n := 0; n < senders; n++ {
		select {
		case <-reached:
		case <-timeout:
			t.Fatalf("only %d of %d senders reached the server", n, senders)
		}
	}
	g := e.server.bodies
	g.mu.Lock()
	inflight, large := 0, len(g.large)
	for _, c := range g.inflight {
		inflight += c
	}
	g.mu.Unlock()
	if inflight != 1 || large != 0 || len(g.global) != 0 {
		t.Fatalf("bodies in flight %d (want only the authenticated one), device slots %d, server slot %d", inflight, large, len(g.global))
	}
	release, err := g.takeLarge(context.Background(), "dev-synthetic")
	if err != nil {
		t.Fatalf("an authenticated upload couldn't take the large-body slot: %v", err)
	}
	release()
}

// firstRead calls read on its body's first Read.
type firstRead struct {
	io.ReadCloser
	read func()
}

func (b *firstRead) Read(p []byte) (int, error) {
	b.read()
	return b.ReadCloser.Read(p)
}

// replyStarted calls started when its reply begins.
type replyStarted struct {
	http.ResponseWriter
	started func()
}

func (w *replyStarted) WriteHeader(code int) {
	w.started()
	w.ResponseWriter.WriteHeader(code)
}

func (w *replyStarted) Write(p []byte) (int, error) {
	w.started()
	return w.ResponseWriter.Write(p)
}

func (w *replyStarted) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Once an unauthenticated body is in, or when there is none, the read
// deadline no longer applies: a handler still working past it keeps its
// request's context.
func TestUnauthenticatedHandlerOutlivesTheDeadline(t *testing.T) {
	shorten(t, &unauthBodyDeadline, 200*time.Millisecond)
	errs := make(chan error, 1)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !boundUnauthenticated(w, r) {
			return
		}
		if _, err := io.ReadAll(r.Body); err != nil {
			errs <- err
			return
		}
		// Past the deadline, as a slow metadata fetch would run.
		time.Sleep(3 * unauthBodyDeadline)
		errs <- r.Context().Err()
	}), ReadHeaderTimeout: headerDeadline}
	go func() { _ = srv.Serve(ln) }()
	stopHTTP(t, srv)
	for name, body := range map[string]io.Reader{"with a body": strings.NewReader("grant_type=x"), "with none": nil} {
		resp, err := http.Post("http://"+ln.Addr().String()+"/token", "application/x-www-form-urlencoded", body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if err := <-errs; err != nil {
			t.Fatalf("%s: the handler lost its request: %v", name, err)
		}
	}
}
