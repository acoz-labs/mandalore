package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/testfixture"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// bigPDF is a PDF of about size bytes whose bulk is an unreferenced stream
// the extractor never reads, with one page of text, so a 5 MiB upload's
// extraction is cheap and its text checkable (#335 review L4).
func bigPDF(size int) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	content := "BT /F1 12 Tf 72 700 Td (Grafting is done in early spring) Tj ET"
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	for i, o := range objects {
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	filler := bytes.Repeat([]byte("% filler line, never referenced by any page\n"), size/44)
	fmt.Fprintf(&b, "6 0 obj\n<< /Length %d >>\nstream\n", len(filler))
	b.Write(filler)
	b.WriteString("\nendstream\nendobj\ntrailer\n<< /Root 1 0 R >>\n%%EOF\n")
	return b.Bytes()
}

// rawPost sends a POST over a plain connection: headers, then whatever
// body writes, and returns the status line and whether the server closed
// the connection after answering.
func rawPost(t *testing.T, h *httptest.Server, path, token string, headers map[string]string, body func(net.Conn)) (string, http.Header, bool) {
	t.Helper()
	conn, err := net.Dial("tcp", h.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nAccept: application/json, text/event-stream\r\n", path, listen)
	if token != "" {
		fmt.Fprintf(conn, "Authorization: Bearer %s\r\n", token)
	}
	for k, v := range headers {
		fmt.Fprintf(conn, "%s: %s\r\n", k, v)
	}
	fmt.Fprint(conn, "\r\n")
	if body != nil {
		go body(conn)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.Status, resp.Header, resp.Close
}

// endless writes chunks forever (until the connection fails).
func endless(conn net.Conn) {
	chunk := []byte(fmt.Sprintf("%x\r\n%s\r\n", 4096, strings.Repeat("x", 4096)))
	for {
		if _, err := conn.Write(chunk); err != nil {
			return
		}
	}
}

// Acceptance 8: an unauthenticated request over 64 KiB is answered before
// its body is read and the connection closed, by the local authenticator
// and by OAuth's bearer check, with a body that never ends and with a
// declared 11 MiB that is never sent.
func TestUnauthenticatedBodiesAreNeverRead(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "unauth")
	_, h, _ := startServer(t, testConfig(t, sig))
	oauth, err := newServer(oauthConfig(t, sig), io.Discard, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	startUntilCleanup(t, context.Background(), oauth)
	oh := httptest.NewServer(oauth.Handler())
	t.Cleanup(oh.Close)
	for name, target := range map[string]*httptest.Server{"local": h, "oauth": oh} {
		for _, token := range []string{"", "not-a-token"} {
			status, header, closed := rawPost(t, target, "/mcp", token, map[string]string{"Transfer-Encoding": "chunked"}, endless)
			_ = header
			// Go's reader turns Connection: close into resp.Close.
			if !strings.HasPrefix(status, "401") || !closed {
				t.Errorf("%s, token %q, endless body: %s closed %v %v", name, token, status, closed, header)
			}
			status, _, closed = rawPost(t, target, "/mcp", token, map[string]string{"Content-Length": fmt.Sprint(maxLargeBody)}, nil)
			if !strings.HasPrefix(status, "401") || !closed {
				t.Errorf("%s, token %q, 11 MiB declared and never sent: %s closed %v", name, token, status, closed)
			}
		}
	}
}

// A large body is only for one tools/call of the two upload tools, from a
// client offered them: any other method or tool, a batch, a read client
// or the droid gets 413 at once, with the connection closed.
func TestLargeBodiesOnlyForUploads(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "large-only")
	c := testConfig(t, sig)
	c.TestClients = append(c.TestClients, TestClient{ID: "d1", Kind: "droid-harness", Scope: ScopeReadWrite, Token: droidToken, Signets: []string{"a"}, Role: RoleDroid})
	_, h, _ := startServer(t, c)
	pad := strings.Repeat("x", maxMCPBodyBytes)
	upload := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"attachment_save","arguments":{"request_id":"%s"}}}`, pad)
	cases := map[string]struct{ token, body string }{
		"memory_save":           {writeToken, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_save","arguments":{"x":"%s"}}}`, pad)},
		"another method":        {writeToken, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"x":"%s"}}`, pad)},
		"a batch":               {writeToken, "[" + upload + "]"},
		"arguments before name": {writeToken, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"arguments":{"x":"%s"},"name":"attachment_save"}}`, pad)},
		"a read client":         {readToken, upload},
		"the droid":             {droidToken, upload},
	}
	for name, tc := range cases {
		status, _, closed := rawPost(t, h, "/mcp", tc.token, map[string]string{"Content-Length": fmt.Sprint(len(tc.body))}, func(conn net.Conn) { _, _ = io.WriteString(conn, tc.body) })
		if !strings.HasPrefix(status, "413") || !closed {
			t.Errorf("%s: %s closed %v", name, status, closed)
		}
	}
}

// The device's large-body slot is never waited for, and the server's one
// is held until the response is written: a second large request gets 503
// while the first is inside the tool. h2c is refused: the server speaks
// HTTP/1.1 only, which the slots and deadlines assume.
func TestLargeBodySlots(t *testing.T) {
	saved := largeSlotWait
	largeSlotWait = 200 * time.Millisecond
	defer func() { largeSlotWait = saved }()
	sig := testfixture.NewServerSignet(t, "slots")
	s, h, _ := startServer(t, testConfig(t, sig))
	// Holding the server's slot stands for a large request inside the tool.
	s.bodies.global <- struct{}{}
	upload := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"attachment_save","arguments":{"request_id":"%s"}}}`, strings.Repeat("x", maxMCPBodyBytes))
	status, header, closed := rawPost(t, h, "/mcp", writeToken, map[string]string{"Content-Length": fmt.Sprint(len(upload))}, func(conn net.Conn) { _, _ = io.WriteString(conn, upload) })
	if !strings.HasPrefix(status, "503") || header.Get("Retry-After") == "" || !closed {
		t.Fatalf("a large request while the slot is held: %s %v", status, header)
	}
	<-s.bodies.global
	release, err := s.bodies.takeLarge(context.Background(), "w1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.bodies.takeLarge(context.Background(), "w1"); err != errLargeBusy {
		t.Fatalf("a device's second large request: %v", err)
	}
	release()
	var leaves []func()
	for i := 0; i < perDeviceInFlight; i++ {
		leave, ok := s.bodies.enter("w1")
		if !ok {
			t.Fatalf("request %d refused", i)
		}
		leaves = append(leaves, leave)
	}
	if _, ok := s.bodies.enter("w1"); ok {
		t.Fatal("a ninth request in flight from one device was admitted")
	}
	if _, ok := s.bodies.enter("other"); !ok {
		t.Fatal("another device was refused")
	}
	for _, leave := range leaves {
		leave()
	}
	conn, err := net.Dial("tcp", h.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	_, _ = io.WriteString(conn, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")
	head := make([]byte, 8)
	if n, _ := io.ReadFull(conn, head); !bytes.HasPrefix(head[:n], []byte("HTTP/1.")) {
		t.Fatalf("h2c got %q, not an HTTP/1 refusal", head[:n])
	}
}

func TestLargeCallReadsTheFirstFields(t *testing.T) {
	cases := map[string]bool{
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"attachment_save","arguments":{"a":1}}}`:   true,
		`{"method":"tools/call","jsonrpc":"2.0","params":{"_meta":{"k":[1,2]},"name":"chaincode_capture","argu`:    true,
		`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"memory_save","arguments":{}}}`:                   false,
		`{"jsonrpc":"2.0","method":"tools/list","params":{"name":"attachment_save"}}`:                              false,
		`{"jsonrpc":"2.0","method":"tools/call","params":{"arguments":{"a":"` + strings.Repeat("x", 100):           false,
		`[{"jsonrpc":"2.0","method":"tools/call","params":{"name":"attachment_save"}}]`:                            false,
		`{"jsonrpc":"2.0","method":"tools/call","params":"attachment_save","name":"attachment_save"}`:              false,
		`  {"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"attachment_save","arguments":{"request`: true,
	}
	// A key twice, at the top or in params, fails: parsers differ on
	// which copy wins (#330 PR 3 attacker pass).
	cases[`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"attachment_save","arguments":{}},"params":{"name":"signet_status"}}`] = false
	cases[`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"attachment_save","name":"signet_status","arguments":{}}}`] = false
	cases[`{"jsonrpc":"2.0","method":"tools/call","method":"tools/list","params":{"name":"attachment_save"}}`] = false
	for body, want := range cases {
		if _, got := largeCall([]byte(body)); got != want {
			t.Errorf("%s: %v", body, got)
		}
	}
}

// The real Go MCP client puts method and params.name before the
// arguments, so its large uploads pass the prefix check (#335 review L2;
// the SDK builds CallToolParams{Meta, Name, Arguments} and a request
// {jsonrpc, id, method, params}, encoded in field order).
func TestTheGoClientSendsNameBeforeArguments(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	server := sdk.NewServer(&sdk.Implementation{Name: "capture", Version: "1"}, nil)
	sdk.AddTool(server, &sdk.Tool{Name: "attachment_save"}, func(context.Context, *sdk.CallToolRequest, map[string]any) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{}, nil, nil
	})
	inner := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		inner.ServeHTTP(w, r)
	}))
	defer h.Close()
	session, err := sdk.NewClient(&sdk.Implementation{Name: "client", Version: "1"}, nil).Connect(context.Background(), &sdk.StreamableClientTransport{Endpoint: h.URL, MaxRetries: -1, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if _, err := session.CallTool(context.Background(), &sdk.CallToolParams{Name: "attachment_save", Arguments: map[string]any{"content": strings.Repeat("A", 2*maxMCPBodyBytes)}}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, b := range bodies {
		if bytes.Contains(b, []byte(`"tools/call"`)) {
			if _, ok := largeCall(b[:maxMCPBodyBytes]); !ok {
				t.Fatalf("the Go client's tools/call doesn't pass the prefix check: %.200s", b)
			}
			return
		}
	}
	t.Fatal("no tools/call was captured")
}

// Acceptance 7 and 9: a 5 MiB PDF saves and extracts through
// attachment_save, and the peak memory of a full-size upload, with the
// next waiting, stays within the bound the slots set. The PDF's
// extraction compiles PDFium in the test's child, so this runs on a plain
// build in bin/ci's plain step; it states the measurements in its log.
func TestLargeUploadsSaveExtractAndStayBounded(t *testing.T) {
	plainBuildOnly(t)
	sig := testfixture.NewServerSignet(t, "large-uploads")
	nameBounties(t, sig, "orchard")
	c := testConfig(t, sig)
	const secondWriter = "token-w2-second-writer"
	c.TestClients = append(c.TestClients, TestClient{ID: "w2", Kind: "synthetic-harness", Scope: ScopeReadWrite, Token: secondWriter, Signets: []string{"a"}})
	s, h, _ := startServer(t, c)
	session := connect(t, h, "/mcp", writeToken)
	pdf := bigPDF(5 << 20)
	if len(pdf) < 5<<20 {
		t.Fatalf("the PDF is %d bytes", len(pdf))
	}
	r := okResult(t, session, "attachment_save", map[string]any{"request_id": "large-pdf-000001", "attachment": map[string]any{
		"scope": map[string]any{"kind": "project", "id": "orchard"}, "name": "grafting.pdf", "media_type": "application/pdf", "content": base64.StdEncoding.EncodeToString(pdf)}})
	if r["text"] != "extracted" || r["size"].(float64) != float64(len(pdf)) {
		t.Fatalf("receipt %v", r)
	}
	if hits := okResult(t, session, "search", map[string]any{"query": "grafting early spring", "in": []string{"attachment"}})["attachments"].([]any); len(hits) != 1 {
		t.Fatalf("search %v", hits)
	}
	// Peak memory: a full-size upload (8 MiB of file) with a second one
	// waiting for the slot. Samples the Go heap in use every millisecond.
	full := make([]byte, 8<<20)
	for i := range full {
		full[i] = byte('a' + i%26)
	}
	// Encoded before the baseline, so the clients' own copy of the base64
	// isn't counted; their JSON encoding of the request still is.
	fullB64 := base64.StdEncoding.EncodeToString(full)
	measure := measureMemory()
	_ = s
	var wg sync.WaitGroup
	results := make([]string, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sess := connect(t, h, "/mcp", []string{writeToken, secondWriter}[i])
			_, text := call(t, sess, "attachment_save", map[string]any{"request_id": fmt.Sprintf("large-full-%06d", i), "attachment": map[string]any{
				"scope": map[string]any{"kind": "project", "id": "orchard"}, "name": fmt.Sprintf("full-%d.txt", i), "media_type": "application/octet-stream",
				"content": fullB64}})
			results[i] = text
		}()
	}
	wg.Wait()
	growth, rss := measure()
	var ok int
	for _, text := range results {
		var env struct{ OK bool }
		_ = json.Unmarshal([]byte(text), &env)
		if env.OK {
			ok++
		}
	}
	t.Logf("peak Go heap in use above the start: %.0f MiB, peak resident size of the whole test process (server and its in-process clients): %.0f MiB, for an 8 MiB upload with another arriving (%d of 2 saved)", growth, rss, ok)
	if ok == 0 {
		t.Fatalf("no full-size upload saved: %v", results)
	}
	// One large request at a time, each copy at most 11 MiB: serve's
	// buffer, the SDK's two reads of the body and its copies of params and
	// arguments, the decoded file and SQLite's bind, about 85 MiB live,
	// and the collector's slack on top (measured 230 MiB when written).
	if growth > 320 {
		t.Fatalf("a full-size upload took %.0f MiB of heap, over 320", growth)
	}
}

// countingListener counts the bytes the server reads from its connections.
type countingListener struct {
	net.Listener
	read *atomic.Int64
}

func (l countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	return countingConn{c, l.read}, err
}

type countingConn struct {
	net.Conn
	read *atomic.Int64
}

func (c countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

// CloseWrite passes the half-close through, as a refusal closes.
func (c countingConn) CloseWrite() error {
	return c.Conn.(interface{ CloseWrite() error }).CloseWrite()
}

// The server reads no more of an unauthenticated request than its first
// buffer holds (headers and at most a few KiB), however much is sent.
func TestUnauthenticatedBodiesCostNoRead(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "unauth-count")
	s, _, _ := startServer(t, testConfig(t, sig))
	var read atomic.Int64
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &httptest.Server{Listener: countingListener{ln, &read}, Config: &http.Server{Handler: s.Handler()}}
	h.Start()
	defer h.Close()
	status, _, closed := rawPost(t, h, "/mcp", "not-a-token", map[string]string{"Transfer-Encoding": "chunked"}, endless)
	if !strings.HasPrefix(status, "401") || !closed {
		t.Fatalf("%s closed %v", status, closed)
	}
	if n := read.Load(); n > 16<<10 {
		t.Fatalf("the server read %d bytes of an unauthenticated request", n)
	}
}

// Long-lived listen streams don't hold a device's places: more sessions
// than the cap, each listening, and the device still connects and calls
// (#330 PR 3 attacker pass: eight such sessions locked a device out).
func TestListenStreamsDontLockADeviceOut(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "listen")
	_, h, _ := startServer(t, testConfig(t, sig))
	for i := 0; i < perDeviceInFlight+2; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		t.Cleanup(cancel)
		session, err := sdk.NewClient(&sdk.Implementation{Name: "listener", Version: "1"}, &sdk.ClientOptions{ToolListChangedHandler: func(context.Context, *sdk.ToolListChangedRequest) {}}).
			Connect(ctx, &sdk.StreamableClientTransport{Endpoint: h.URL + "/mcp", HTTPClient: httpClient(t, writeToken), MaxRetries: -1, DisableStandaloneSSE: true}, nil)
		if err != nil {
			t.Fatalf("session %d: %v", i, err)
		}
		t.Cleanup(func() { _ = session.Close() })
	}
	okResult(t, connect(t, h, "/mcp", writeToken), "signet_status", map[string]any{})
}

// A large body must declare its length, and must arrive at the minimum
// rate; a slow one gives the slot back. A slow prefix is cut off too.
func TestSlowAndUndeclaredBodies(t *testing.T) {
	savedPrefix, savedGrace := prefixDeadline, largeGrace
	prefixDeadline, largeGrace = 300*time.Millisecond, 300*time.Millisecond
	defer func() { prefixDeadline, largeGrace = savedPrefix, savedGrace }()
	sig := testfixture.NewServerSignet(t, "slow")
	s, h, _ := startServer(t, testConfig(t, sig))
	head := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"attachment_save","arguments":{"request_id":"`
	pad := strings.Repeat("x", maxMCPBodyBytes)
	// Chunked, no Content-Length: 411.
	status, _, closed := rawPost(t, h, "/mcp", writeToken, map[string]string{"Transfer-Encoding": "chunked"}, func(conn net.Conn) {
		body := head + pad
		fmt.Fprintf(conn, "%x\r\n%s\r\n", len(body), body)
	})
	if !strings.HasPrefix(status, "411") || !closed {
		t.Fatalf("chunked large body: %s", status)
	}
	// A prefix that stalls: 408.
	status, _, _ = rawPost(t, h, "/mcp", writeToken, map[string]string{"Content-Length": "100"}, func(conn net.Conn) { _, _ = io.WriteString(conn, `{"jsonrpc"`) })
	if !strings.HasPrefix(status, "408") {
		t.Fatalf("stalled prefix: %s", status)
	}
	// A large body that stalls after its prefix: 408 once its deadline
	// (the grace plus its size at the minimum rate) passes, and the slot
	// is free again.
	status, _, _ = rawPost(t, h, "/mcp", writeToken, map[string]string{"Content-Length": fmt.Sprint(len(head+pad) + 1000)}, func(conn net.Conn) { _, _ = io.WriteString(conn, head+pad) })
	if !strings.HasPrefix(status, "408") {
		t.Fatalf("stalled large body: %s", status)
	}
	select {
	case s.bodies.global <- struct{}{}:
		<-s.bodies.global
	default:
		t.Fatal("the server's slot is still held after a stalled body")
	}
}

// A request admitted as large for one tool can't be dispatched to
// another, whatever the SDK made of it.
func TestALargeRequestRunsOnlyItsTool(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pinned")
	s, _, _ := startServer(t, testConfig(t, sig))
	g := s.signets["/mcp"]
	ctx := context.WithValue(context.Background(), largeToolKey{}, "attachment_save")
	res := g.call(ctx, Client{ID: "c1", Kind: "synthetic-harness", Scope: ScopeReadWrite}, "signet_status", []byte(`{}`))
	if !res.IsError && !strings.Contains(textOf(res), "input.invalid") {
		t.Fatalf("another tool ran: %s", textOf(res))
	}
}

// Only a refusal whose body nobody read closes its connection: one with
// no body, or one refused after its body was read, keeps it (#336 review
// L2).
func TestRefusalsKeepConnectionsWhenNothingIsLeftUnread(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "keep-alive")
	_, h, _ := startServer(t, testConfig(t, sig))
	req, _ := http.NewRequest(http.MethodGet, h.URL+"/mcp", nil)
	req.Host = listen
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || resp.Close {
		t.Fatalf("a bodiless refusal: %d close %v", resp.StatusCode, resp.Close)
	}
	req, _ = http.NewRequest(http.MethodPost, h.URL+"/mcp", strings.NewReader(`{not json`))
	req.Host = listen
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err = httpClient(t, writeToken).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode < 400 || resp.Close {
		t.Fatalf("a refusal after the body was read: %d close %v", resp.StatusCode, resp.Close)
	}
}

// measureMemory starts sampling the Go heap in use every millisecond; the
// function it returns stops and reports the peak above the start, in MiB,
// and the process's peak resident size so far, in MiB.
func measureMemory() func() (heap, rss float64) {
	runtime.GC()
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(sample)
	base := sample[0].Value.Uint64()
	var peak atomic.Uint64
	stop, sampled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		read := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		for {
			select {
			case <-stop:
				return
			default:
			}
			metrics.Read(read)
			if v := read[0].Value.Uint64(); v > peak.Load() {
				peak.Store(v)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return func() (float64, float64) {
		close(stop)
		<-sampled
		return float64(peak.Load()-min(base, peak.Load())) / (1 << 20), maxResidentMiB()
	}
}

// The two ways a refused connection closes don't overlap (PR 6's merge of
// #338). closeOnRefusal closes only a refusal whose body nobody read to
// its end; #338's cap on a credential-less body also marks the connection
// to close through net/http's writer once the body was read past it, and
// the wrapper then sends the reply and closes. Either way the reply
// carries one Connection: close.
func TestRefusalClosePathsDoNotOverlap(t *testing.T) {
	// The wrapper's side, alone: a body read to its end is never its
	// refusal.
	for _, read := range []bool{false, true} {
		body := &readMark{ReadCloser: io.NopCloser(strings.NewReader("x"))}
		if read {
			_, _ = io.ReadAll(body)
		}
		c := &closeOnRefusal{ResponseWriter: httptest.NewRecorder(), body: body, hasBody: true}
		c.WriteHeader(http.StatusRequestEntityTooLarge)
		if c.refused == read || (c.Header().Get("Connection") == "close") == read {
			t.Errorf("read %v: wrapper refused %v, header %q", read, c.refused, c.Header().Get("Connection"))
		}
	}
	// On the wire: an over-cap credential-less body (read, then refused by
	// #338's cap) and an unauthenticated MCP body (refused unread by the
	// wrapper) each end their connection after one reply with one close.
	e := startOAuth(t, testfixture.NewServerSignet(t, "closers"))
	addr := serveHTTP(t, e.server)
	const body = maxFormBytes + 4096
	for name, head := range map[string]string{
		"credential-less, read past the cap": unauthenticatedRequests(body)["token"],
		"MCP without a credential, unread":   fmt.Sprintf("POST /mcp HTTP/1.1\r\nHost: memory.example.com\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", body),
	} {
		t.Run(name, func(t *testing.T) {
			conn, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
			go func() { _, _ = io.WriteString(conn, head+"a="+strings.Repeat("a", body-2)) }()
			raw, _ := io.ReadAll(conn) // to EOF: the server closes it
			resp, err := http.ReadResponse(bufio.NewReader(strings.NewReader(string(raw))), nil)
			if err != nil {
				t.Fatalf("no reply: %v (%q)", err, raw)
			}
			resp.Body.Close()
			head := strings.SplitN(string(raw), "\r\n\r\n", 2)[0]
			if resp.StatusCode < 400 || strings.Count(strings.ToLower(head), "\r\nconnection:") != 1 || !strings.Contains(head, "\r\nConnection: close") {
				t.Fatalf("status %d, head %q", resp.StatusCode, head)
			}
			if n := strings.Count(string(raw), "HTTP/1.1 "); n != 1 {
				t.Fatalf("%d replies on the connection", n)
			}
		})
	}
}
