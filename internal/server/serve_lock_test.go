package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/creed"
	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// Serving while another call holds the signet's lock (#483). Tests hold the
// lock themselves and wait on events. lockFailsafe ends a wait only a
// broken build reaches.
const lockFailsafe = 20 * time.Second

// bothProtocols are the protocols the SDK treats differently: only the
// newer passes a client's disconnect on to the tool.
var bothProtocols = []string{"2025-11-25", "2026-07-28"}

// mcpRequest is a JSON-RPC request as a client of protocol sends it.
func mcpRequest(ctx context.Context, url, protocol, method, tool string, args any) *http.Request {
	params := map[string]any{}
	if tool != "" {
		params["name"], params["arguments"] = tool, args
	}
	if method == "initialize" {
		params = map[string]any{"protocolVersion": protocol, "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "synthetic-client", "version": "1"}}
	}
	if protocol == "2026-07-28" {
		params["_meta"] = map[string]any{"io.modelcontextprotocol/protocolVersion": protocol, "io.modelcontextprotocol/clientInfo": map[string]any{"name": "synthetic-client", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	r, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set(protocolVersionHeader, protocol)
	r.Header.Set("Mcp-Method", method)
	if tool != "" {
		r.Header.Set("Mcp-Name", tool)
	}
	return r
}

// reply is what a request got: a tool's text, or a tools/list's names.
type reply struct {
	status int
	text   string
	tools  []string
	raw    string
	err    error
}

// send sends a request, giving up after lockFailsafe.
func send(c *http.Client, r *http.Request) reply {
	ctx, cancel := context.WithTimeout(r.Context(), lockFailsafe)
	defer cancel()
	resp, err := c.Do(r.WithContext(ctx))
	if err != nil {
		return reply{err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	var out struct {
		Result struct {
			Content []struct{ Text string }
			Tools   []struct{ Name string }
		}
	}
	_ = json.Unmarshal(raw, &out)
	p := reply{status: resp.StatusCode, raw: string(raw), err: err}
	for _, x := range out.Result.Content {
		p.text += x.Text
	}
	for _, x := range out.Result.Tools {
		p.tools = append(p.tools, x.Name)
	}
	return p
}

// later sends a request in the background.
func later(c *http.Client, r *http.Request) <-chan reply {
	out := make(chan reply, 1)
	go func() { out <- send(c, r) }()
	return out
}

// got waits for a reply that must be a 200.
func got(t *testing.T, ch <-chan reply) reply {
	t.Helper()
	p := <-ch
	if p.err != nil || p.status != http.StatusOK {
		t.Fatalf("a request got %d %s (%v)", p.status, p.raw, p.err)
	}
	return p
}

// waiting fails if a reply is already in.
func waiting(t *testing.T, ch <-chan reply, what string) {
	t.Helper()
	select {
	case p := <-ch:
		t.Fatalf("%s didn't wait for the signet's lock: %d %s (%v)", what, p.status, p.raw, p.err)
	default:
	}
}

// contextsOf serves s, passing on each HTTP request's own context, as the
// server sees it.
func contextsOf(t *testing.T, s *Server) (*httptest.Server, <-chan context.Context) {
	t.Helper()
	requests := make(chan context.Context, 64)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Context()
		s.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(h.Close)
	return h, requests
}

// hold locks mu until the returned func, or the test's end.
func hold(t *testing.T, mu *sync.Mutex) func() {
	t.Helper()
	mu.Lock()
	free := sync.OnceFunc(mu.Unlock)
	t.Cleanup(free)
	return free
}

// lookupsEnded counts finished memory_context lookups, late ones included.
// At the test's end every lookup it began must have finished, before the
// deadline is put back.
func lookupsEnded(t *testing.T, deadline time.Duration) <-chan struct{} {
	t.Helper()
	old, oldDone := contextDeadline, contextAnswered
	ended := make(chan struct{}, 256)
	contextDeadline, contextAnswered = deadline, func() { ended <- struct{}{} }
	t.Cleanup(func() { contextDeadline, contextAnswered = old, oldDone })
	return ended
}

func ended(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(lockFailsafe):
		t.Fatal("a lookup never finished")
	}
}

// hookGate is a server's gate with a hook run on each lookup, which holds
// the signet's lock.
type hookGate struct {
	Gate
	choosing func()
}

func (g hookGate) Choose(in gateInput) ([]memory.Revision, []memory.RevisionConflict) {
	g.choosing()
	return g.Gate.Choose(in)
}

const (
	servedPrompt = "When does the zebrafinch cache rotate?"
	servedClaim  = "rotates on Tuesdays"
)

// servedSignet is a started server over HTTP holding one record, with
// choosing run in each lookup's gate.
func servedSignet(t *testing.T, name string, choosing func()) (*Server, *signet, *httptest.Server, *syncBuffer) {
	t.Helper()
	sig := testfixture.NewServerSignet(t, name)
	logs := &syncBuffer{}
	s, err := newServer(testConfig(t, sig), logs, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	if choosing != nil {
		s.gate = hookGate{s.gate, choosing}
	}
	startUntilCleanup(t, context.Background(), s)
	h := httptest.NewServer(s.Handler())
	t.Cleanup(h.Close)
	upkeepSettled(t, s)
	g := s.signets["/mcp"]
	if r := textOf(g.call(context.Background(), writer, "memory_save", mustJSON(t, rememberArgs("served-request-0001", "The zebrafinch build cache rotates on Tuesdays.")))); !strings.Contains(r, `"ok":true`) {
		t.Fatalf("save: %s", r)
	}
	return s, g, h, logs
}

func promptArgs(session string) map[string]any {
	in := map[string]any{"event": "prompt", "prompt": servedPrompt, "shape": "text"}
	if session != "" {
		in["session"] = session
	}
	return in
}

// Requests that need nothing of the signet's answer while its lock is held,
// a client's first request included, and while another client's tool call
// waits for it. That call still waits (acceptance 3 and 6).
func TestServedListsWhileTheLockIsHeld(t *testing.T) {
	s, g, h, _ := servedSignet(t, "lists", nil)
	ctx, url := context.Background(), h.URL+"/mcp"
	free := hold(t, &g.mu)
	status := later(httpClient(t, writeToken), mcpRequest(ctx, url, "2025-11-25", "tools/call", "signet_status", map[string]any{}))
	// The waiting call has its handler, and the cache is free again.
	eventually(t, lockFailsafe, "the waiting call past the handler cache", func() bool {
		if s.inflight.Load() != 1 || !g.handlersMu.TryLock() {
			return false
		}
		defer g.handlersMu.Unlock()
		return len(g.handlers) == 1
	})
	for _, protocol := range bothProtocols {
		for _, token := range []string{readToken, writeToken} {
			if p := got(t, later(httpClient(t, token), mcpRequest(ctx, url, protocol, "tools/list", "", nil))); !slices.Contains(p.tools, "memory_context") {
				t.Fatalf("%s tools/list: %s", protocol, p.raw)
			}
		}
	}
	if p := got(t, later(httpClient(t, readToken), mcpRequest(ctx, url, "2025-11-25", "initialize", "", nil))); !strings.Contains(p.raw, `"serverInfo"`) {
		t.Fatalf("initialize: %s", p.raw)
	}
	waiting(t, status, "signet_status")
	free()
	if p := got(t, status); !strings.Contains(p.text, `"ok":true`) {
		t.Fatalf("signet_status: %s", p.text)
	}
}

// The deadline runs from when the request was read, on each protocol, and
// is each request's own: one held past its deadline before its tool began
// answers at once, though the signet's lock is still held, and the same
// client's next prompt has a whole deadline.
func TestServedPromptCountsFromTheRequestBeingRead(t *testing.T) {
	s, g, h, _ := servedSignet(t, "start-time", nil)
	const deadline = 2 * time.Second
	late := lookupsEnded(t, deadline)
	for _, protocol := range bothProtocols {
		freeHandlers, free := hold(t, &g.handlersMu), hold(t, &g.mu)
		c := httpClient(t, readToken)
		request := func() *http.Request {
			return mcpRequest(context.Background(), h.URL+"/mcp", protocol, "tools/call", "memory_context", promptArgs(""))
		}
		held := later(c, request())
		eventually(t, lockFailsafe, "the request being served", func() bool { return s.inflight.Load() == 1 })
		// The deadline itself is the event waited for here.
		<-time.After(deadline)
		released := time.Now()
		freeHandlers()
		p := got(t, held)
		if took := time.Since(released); p.text != "" || took > deadline/2 {
			t.Fatalf("%s: a request past its deadline answered %q %v after its tool could begin", protocol, p.text, took)
		}
		free()
		ended(t, late)
		if p := got(t, later(c, request())); !strings.Contains(p.text, servedClaim) {
			t.Fatalf("%s: the next prompt answered %q", protocol, p.text)
		}
		ended(t, late)
	}
}

// Meaning search is inside the deadline, with the meaning gate off and on:
// a prompt answers though its embedding hasn't come back.
func TestServedPromptDoesNotWaitForTheEmbedder(t *testing.T) {
	lengthen := func(t *testing.T) {
		old := vectorDeadline
		vectorDeadline = time.Minute
		t.Cleanup(func() { vectorDeadline = old })
	}
	t.Run("gate off", func(t *testing.T) {
		_, g, _, f := hybridSignet(t, synthWrite("Cedar beds", "Raised cedar beds."))
		lengthen(t)
		late := lookupsEnded(t, 100*time.Millisecond)
		release, held := make(chan struct{}), make(chan struct{})
		f.mu.Lock()
		f.hold, f.held = release, held
		f.mu.Unlock()
		free := sync.OnceFunc(func() { close(release) })
		defer free()
		var forced atomic.Bool
		defer time.AfterFunc(lockFailsafe, func() { forced.Store(true); free() }).Stop()
		text := textOf(g.call(context.Background(), writer, "memory_context", mustJSON(t, map[string]any{"event": "prompt", "prompt": "Where are the cedar beds?", "shape": "text"})))
		if text != "" || forced.Load() {
			t.Fatalf("the prompt waited for its embedding (%v) and answered %q", forced.Load(), text)
		}
		<-held // the embedding was asked for
		free()
		ended(t, late)
	})
	t.Run("gate on", func(t *testing.T) {
		r := newGateRig(t, []gateRecord{{"Cedar beds", "Raised cedar beds.", 0.9, ""}}, nil)
		r.waitFilled()
		prompt := "Where are the cedar beds?"
		r.queryVector(embedder.EmbeddingGemma.QueryPrefix + prompt)
		lengthen(t)
		late := lookupsEnded(t, 100*time.Millisecond)
		const slow = 5 * time.Second
		r.setMode("delay_ms", int(slow/time.Millisecond))
		start := time.Now()
		text := textOf(r.g.call(context.Background(), writer, "memory_context", mustJSON(t, map[string]any{"event": "prompt", "prompt": prompt, "shape": "text"})))
		if took := time.Since(start); text != "" || took >= slow {
			t.Fatalf("the prompt answered %q after %v, its embedding taking %v", text, took, slow)
		}
		ended(t, late)
	})
}

// A session start and a pre-compact have no deadline: sent over HTTP, they
// wait for the lock past it and answer in full, and the pre-compact resets
// its session.
func TestServedEventsWithoutADeadlineWait(t *testing.T) {
	s, g, h, _ := servedSignet(t, "no-deadline", nil)
	const deadline = 100 * time.Millisecond
	c := httpClient(t, readToken)
	request := func(in map[string]any) *http.Request {
		return mcpRequest(context.Background(), h.URL+"/mcp", "2025-11-25", "tools/call", "memory_context", in)
	}
	if p := got(t, later(c, request(promptArgs("waiting-session")))); !strings.Contains(p.text, servedClaim) {
		t.Fatalf("the first prompt answered %q", p.text)
	}
	if p := got(t, later(c, request(promptArgs("waiting-session")))); strings.Contains(p.text, servedClaim) {
		t.Fatalf("the record was given twice: %q", p.text)
	}
	t.Run("held", func(t *testing.T) {
		late := lookupsEnded(t, deadline)
		for _, x := range []struct{ event, session, want string }{
			{"session-start", "starting-session", contextHeader}, {"pre-compact", "waiting-session", "Before compacting"},
		} {
			free := hold(t, &g.mu)
			held := later(c, request(map[string]any{"event": x.event, "session": x.session, "shape": "text"}))
			eventually(t, lockFailsafe, "the call in flight", func() bool { return s.lookups.Load() == 1 })
			<-time.After(3 * deadline)
			waiting(t, held, x.event)
			free()
			if p := got(t, held); !strings.Contains(p.text, x.want) {
				t.Fatalf("%s answered %q", x.event, p.text)
			}
			ended(t, late)
		}
	})
	if n := g.cutOffs.Load(); n != 0 {
		t.Fatalf("%d cut-offs counted", n)
	}
	// A pre-compact whose client gives up while it waits still resets.
	t.Run("cancelled", func(t *testing.T) {
		late := lookupsEnded(t, contextDeadline)
		if p := got(t, later(c, request(promptArgs("waiting-session")))); !strings.Contains(p.text, servedClaim) {
			t.Fatalf("after the pre-compact the prompt answered %q", p.text)
		}
		ended(t, late)
		h, requests := contextsOf(t, s)
		free := hold(t, &g.mu)
		ctx, cancel := context.WithCancel(context.Background())
		gone := later(c, mcpRequest(ctx, h.URL+"/mcp", "2026-07-28", "tools/call", "memory_context", map[string]any{"event": "pre-compact", "session": "waiting-session"}))
		eventually(t, lockFailsafe, "the call in flight", func() bool { return s.lookups.Load() == 1 })
		cancel()
		<-gone
		<-(<-requests).Done() // the server has seen the client go
		free()
		ended(t, late)
	})
	if p := got(t, later(c, request(promptArgs("waiting-session")))); !strings.Contains(p.text, servedClaim) {
		t.Fatalf("after the pre-compact the prompt answered %q", p.text)
	}
}

// serveClients serves g through serve to the client each request's X-Client
// header picks, as authentication would hand it over.
func serveClients(t *testing.T, g *signet, clients []Client) *httptest.Server {
	t.Helper()
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i, _ := strconv.Atoi(r.Header.Get("X-Client"))
		g.serve(clients[i], w, r)
	}))
	t.Cleanup(h.Close)
	return h
}

func asClient(r *http.Request, i int) *http.Request {
	r.Header.Set("X-Client", strconv.Itoa(i))
	return r
}

// checkTools reports a tool list that isn't c's.
func checkTools(t *testing.T, c Client, tools []string) {
	t.Helper()
	save, claim := slices.Contains(tools, "memory_save"), slices.Contains(tools, "droid_claim")
	if save != (c.CanWrite() && !c.Droid()) || claim != (c.CanWrite() && c.Droid()) || !slices.Contains(tools, "memory_context") {
		t.Errorf("client %+v was given the tools %v", c, tools)
	}
}

// A client differing in any one field gets its own handler: its own tools,
// and its own authorship on its saves (acceptance 5).
func TestServedHandlersAreKeyedByEveryField(t *testing.T) {
	base := Client{ID: "https://client.example.com/one", Installation: "inst-1", Kind: "kind-1", Harness: "harness-1", Scope: ScopeReadWrite, Role: RoleAgent}
	vary := func(f func(*Client)) Client {
		c := base
		f(&c)
		return c
	}
	for name, clients := range map[string][]Client{
		"id":           {base, vary(func(c *Client) { c.ID = "https://client.example.com/two" })},
		"installation": {base, vary(func(c *Client) { c.Installation = "inst-2" })},
		"kind":         {vary(func(c *Client) { c.Harness = "" }), vary(func(c *Client) { c.Harness, c.Kind = "", "kind-2" })},
		"harness":      {base, vary(func(c *Client) { c.Harness = "harness-2" })},
		"scope":        {base, vary(func(c *Client) { c.Scope = ScopeRead })},
		"role":         {base, vary(func(c *Client) { c.Role = RoleDroid })},
	} {
		t.Run(name, func(t *testing.T) {
			sig := testfixture.NewServerSignet(t, "keyed")
			s, _, _ := startServer(t, testConfig(t, sig))
			g := s.signets["/mcp"]
			h := serveClients(t, g, clients)
			var devices []string
			for i, c := range clients {
				checkTools(t, c, got(t, later(h.Client(), asClient(mcpRequest(context.Background(), h.URL, "2025-11-25", "tools/list", "", nil), i))).tools)
				if !c.CanWrite() || c.Droid() {
					continue
				}
				// One request_id for both: requests are kept apart by the
				// client's ID and installation.
				id := "keyed-request-00001"
				if name == "kind" || name == "harness" {
					id = fmt.Sprintf("keyed-request-%05d", i)
				}
				p := got(t, later(h.Client(), asClient(mcpRequest(context.Background(), h.URL, "2025-11-25", "tools/call", "memory_save", rememberArgs(id, fmt.Sprintf("Saved by client %d", i))), i)))
				a := authorOf(t, sig, receipt(t, p.text))
				if want := cmp.Or(c.Harness, c.Kind); a.Harness != want {
					t.Errorf("client %d's save records the harness %q, want %q", i, a.Harness, want)
				}
				devices = append(devices, a.DeviceID)
			}
			if name == "installation" && devices[0] == devices[1] {
				t.Error("two installations' saves share a device")
			}
			if n := len(g.handlers); n != len(clients) {
				t.Errorf("%d handlers for %d clients", n, len(clients))
			}
		})
	}
}

// Concurrent first requests, several from each of several clients, each get
// their own client's handler (acceptance 5). bin/ci runs this under the
// race detector.
func TestServedFirstRequestsAtOnce(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "at-once")
	s, _, _ := startServer(t, testConfig(t, sig))
	g := s.signets["/mcp"]
	clients := []Client{
		{ID: "https://client.example.com/one", Installation: "inst-1", Kind: "kind", Harness: "harness-1", Scope: ScopeReadWrite, Role: RoleAgent},
		{ID: "https://client.example.com/one", Installation: "inst-2", Kind: "kind", Harness: "harness-2", Scope: ScopeReadWrite, Role: RoleAgent},
		{ID: "https://client.example.com/one", Installation: "inst-3", Kind: "kind", Harness: "harness-3", Scope: ScopeRead, Role: RoleAgent},
		{ID: "https://client.example.com/one", Installation: "inst-4", Kind: "kind", Harness: "harness-4", Scope: ScopeReadWrite, Role: RoleDroid},
	}
	h := serveClients(t, g, clients)
	for round, from := range [][]int{{0, 0, 0, 0, 0, 0}, {0, 1, 2, 3, 0, 1, 2, 3, 0, 1, 2, 3}, {3, 2, 1, 0, 3, 2, 1, 0}, {2, 0, 2, 0, 3, 1}} {
		g.handlersMu.Lock()
		clear(g.handlers)
		g.handlersMu.Unlock()
		start := make(chan struct{})
		lists, saves := make([]reply, len(from)), make([]reply, len(from))
		var all sync.WaitGroup
		for i, n := range from {
			all.Go(func() {
				<-start
				lists[i] = send(h.Client(), asClient(mcpRequest(context.Background(), h.URL, "2025-11-25", "tools/list", "", nil), n))
			})
			if clients[n].CanWrite() && !clients[n].Droid() {
				all.Go(func() {
					<-start
					id := fmt.Sprintf("at-once-request-%02d-%02d", round, i)
					saves[i] = send(h.Client(), asClient(mcpRequest(context.Background(), h.URL, "2025-11-25", "tools/call", "memory_save", rememberArgs(id, "Saved by "+id)), n))
				})
			}
		}
		close(start)
		all.Wait()
		for i, n := range from {
			if lists[i].status != http.StatusOK {
				t.Fatalf("round %d: tools/list got %d %s (%v)", round, lists[i].status, lists[i].raw, lists[i].err)
			}
			checkTools(t, clients[n], lists[i].tools)
			if saves[i].status == 0 && saves[i].err == nil {
				continue
			}
			if a := authorOf(t, sig, receipt(t, saves[i].text)); a.Harness != clients[n].Harness {
				t.Errorf("round %d: client %d's save records the harness %q", round, n, a.Harness)
			}
		}
	}
}

// A cached handler gives a revoked client nothing, nor does one built by a
// request in flight at the revocation: that request, authenticated before
// it, may finish, and the client's next gets 401 (acceptance 5).
func TestServedRevocationOutlivesTheHandlerCache(t *testing.T) {
	e := startOAuth(t, testfixture.NewServerSignet(t, "revoked"))
	e.enrollOwner(t)
	g := e.server.signets["/mcp"]
	redirect := "https://claude.ai/api/mcp/auth_callback"
	approve := func(name string) (string, string) {
		client := e.registerClient(t, name, redirect)
		return client, e.tokens(t, client, redirect, "/mcp", "", ScopeReadWrite)["access_token"].(string)
	}
	handlers := func() int {
		g.handlersMu.Lock()
		defer g.handlersMu.Unlock()
		return len(g.handlers)
	}
	cached, token := approve("Cached")
	if code := e.mcpStatus(t, "/mcp", token); code != http.StatusOK || handlers() != 1 {
		t.Fatalf("before the revocation: %d, %d handlers", code, handlers())
	}
	if _, err := RevokeClient(e.config, cached); err != nil {
		t.Fatal(err)
	}
	if code := e.mcpStatus(t, "/mcp", token); code != http.StatusUnauthorized {
		t.Fatalf("a revoked client with a cached handler got %d", code)
	}

	flying, token := approve("In flight")
	free := hold(t, &g.handlersMu)
	status := make(chan int, 1)
	go func() { status <- e.mcpStatus(t, "/mcp", token) }()
	eventually(t, lockFailsafe, "the request authenticated", func() bool { return e.server.inflight.Load() == 1 })
	if _, err := RevokeClient(e.config, flying); err != nil {
		t.Fatal(err)
	}
	free()
	if code := <-status; code != http.StatusOK || handlers() != 2 {
		t.Fatalf("the request in flight at the revocation got %d, with %d handlers", code, handlers())
	}
	if code := e.mcpStatus(t, "/mcp", token); code != http.StatusUnauthorized {
		t.Fatalf("after the revocation the client got %d", code)
	}
}

// oneTimeNotices readies one-time notices for the installation's next
// session-start block: a recovered check, and the Creed pointer.
func oneTimeNotices(t *testing.T, s *Server, g *signet, c Client) []string {
	t.Helper()
	ctx := context.Background()
	s.upkeep.SetHealth(ctx, serverdb.HealthScopeServer, "synthetic check", serverdb.HealthFail, "synthetic failure", s.now().UnixNano())
	contextText(t, g, c, map[string]any{"event": "session-start", "session": "told-session-0001", "creed_version": creed.Version})
	s.upkeep.SetHealth(ctx, serverdb.HealthScopeServer, "synthetic check", serverdb.HealthOK, "clean", s.now().UnixNano())
	return []string{"Mandalore: synthetic check has recovered.", "Mandalore has a Creed", servedClaim}
}

// A prompt cut off while it waited for the lock runs no lookup once it gets
// it, and takes nothing from the session.
func TestServedPromptCutOffWhileWaitingNeverRuns(t *testing.T) {
	var lookups atomic.Int64
	s, g, _, _ := servedSignet(t, "late-waiter", func() { lookups.Add(1) })
	want := oneTimeNotices(t, s, g, writer)
	late := lookupsEnded(t, 100*time.Millisecond)
	lookups.Store(0)
	free := hold(t, &g.mu)
	if text := contextText(t, g, writer, promptArgs("late-session-0001")); text != "" {
		t.Fatalf("a held-up prompt answered %q", text)
	}
	free()
	ended(t, late)
	if n := lookups.Load(); n != 0 {
		t.Fatalf("%d lookups ran for a prompt already cut off", n)
	}
	contextDeadline = lockFailsafe
	next := contextText(t, g, writer, promptArgs("late-session-0001"))
	ended(t, late)
	if lookups.Load() == 0 {
		t.Fatal("the hook counts no lookup")
	}
	for _, x := range want {
		if !strings.Contains(next, x) {
			t.Errorf("the next prompt lacks %q:\n%s", x, next)
		}
	}
}

// A lookup already running when its deadline passes finishes, and its
// answer, which nobody took, records and spends nothing.
func TestServedLookupPastItsDeadlineDeliversNothing(t *testing.T) {
	running, release := make(chan struct{}), make(chan struct{})
	var blocking atomic.Bool
	s, g, _, _ := servedSignet(t, "late-lookup", func() {
		if blocking.CompareAndSwap(true, false) {
			close(running)
			<-release
		}
	})
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	want := oneTimeNotices(t, s, g, writer)
	late := lookupsEnded(t, 500*time.Millisecond)
	blocking.Store(true)
	if text := contextText(t, g, writer, promptArgs("late-session-0002")); text != "" {
		t.Fatalf("a prompt cut off midway answered %q", text)
	}
	select {
	case <-running:
	default:
		t.Fatal("the lookup wasn't running when its deadline passed")
	}
	free()
	ended(t, late)
	contextDeadline = lockFailsafe
	next := contextText(t, g, writer, promptArgs("late-session-0002"))
	ended(t, late)
	for _, x := range want {
		if !strings.Contains(next, x) {
			t.Errorf("the next prompt lacks %q:\n%s", x, next)
		}
	}
}

// Each prompt cut off while it waited for the lock counts once, with one
// log line, on both protocols; one whose client has gone doesn't count
// (acceptance 4).
func TestServedCutOffsAreCountedOnce(t *testing.T) {
	s, g, _, logs := servedSignet(t, "counted", nil)
	h, requests := contextsOf(t, s)
	c := httpClient(t, readToken)
	request := func(ctx context.Context, protocol string) *http.Request {
		return mcpRequest(ctx, h.URL+"/mcp", protocol, "tools/call", "memory_context", promptArgs("counted-session-1"))
	}
	late := lookupsEnded(t, 50*time.Millisecond)
	free := hold(t, &g.mu)
	const each = 10
	want := int64(0)
	for _, protocol := range bothProtocols {
		for range each {
			if p := got(t, later(c, request(context.Background(), protocol))); p.text != "" {
				t.Fatalf("%s: a held-up prompt answered %q", protocol, p.text)
			}
			<-requests
			if want++; g.cutOffs.Load() != want {
				t.Fatalf("%s: %d cut-offs counted, want %d", protocol, g.cutOffs.Load(), want)
			}
		}
	}
	contextDeadline = 2 * time.Second
	for _, protocol := range bothProtocols {
		ctx, cancel := context.WithCancel(context.Background())
		gone := later(c, request(ctx, protocol))
		seen := <-requests
		eventually(t, lockFailsafe, "the call in flight", func() bool { return s.lookups.Load() == 1 })
		cancel()
		<-gone
		<-seen.Done()
		// The call leaves the count after any cut-off is counted, and the
		// lock is still held.
		eventually(t, lockFailsafe, "the call ended", func() bool { return s.lookups.Load() == 0 })
		if n := g.cutOffs.Load(); n != want {
			t.Fatalf("%s: a cancelled call was counted: %d, want %d", protocol, n, want)
		}
	}
	free()
	for range want + int64(len(bothProtocols)) {
		ended(t, late)
	}
	if p := got(t, later(c, mcpRequest(context.Background(), h.URL+"/mcp", "2025-11-25", "tools/call", "signet_status", map[string]any{}))); !strings.Contains(p.text, fmt.Sprintf(`"prompt_cut_offs":%d`, want)) {
		t.Fatalf("signet_status: %s", p.text)
	}
	lines := regexp.MustCompile(`(?m)^.*deadline.*$`).FindAllString(logs.String(), -1)
	if int64(len(lines)) != want {
		t.Fatalf("%d log lines for %d cut-offs:\n%s", len(lines), want, strings.Join(lines, "\n"))
	}
	for i, line := range lines {
		if !strings.HasSuffix(line, fmt.Sprintf(" memory_context %s: a prompt lookup passed the 50ms deadline and returned nothing (%d since start)", g.config.Slug, i+1)) {
			t.Fatalf("log line %d: %s", i+1, line)
		}
	}
}

// A client leaving as the deadline passes is counted at most once.
func TestServedCancelRacingTheDeadline(t *testing.T) {
	_, g, _, _ := servedSignet(t, "racing", nil)
	const deadline = 10 * time.Millisecond
	late := lookupsEnded(t, deadline)
	free := hold(t, &g.mu)
	const calls = 40
	for i := range calls {
		before := g.cutOffs.Load()
		ctx, cancel := context.WithCancel(context.Background())
		stop := time.AfterFunc(deadline+time.Duration(i-calls/2)*50*time.Microsecond, cancel)
		g.call(ctx, writer, "memory_context", mustJSON(t, promptArgs("")))
		stop.Stop()
		cancel()
		if n := g.cutOffs.Load() - before; n > 1 {
			t.Fatalf("one call was counted %d times", n)
		}
	}
	free()
	for range calls {
		ended(t, late)
	}
}

// serve hands the tool a context with no deadline, nor has the HTTP
// request's own: a cut-off counts only while neither has ended, so a
// deadline on either would hide it.
func TestServedRequestsCarryNoContextDeadline(t *testing.T) {
	_, g, _, _ := servedSignet(t, "contexts", nil)
	c := Client{ID: "context-client", Kind: "kind", Scope: ScopeRead}
	h := serveClients(t, g, []Client{c})
	if p := got(t, later(h.Client(), asClient(mcpRequest(context.Background(), h.URL, "2025-11-25", "tools/list", "", nil), 0))); len(p.tools) == 0 {
		t.Fatalf("tools/list: %s", p.raw)
	}
	contexts := make(chan context.Context, 1)
	g.handlersMu.Lock()
	for key := range g.handlers {
		if strings.HasPrefix(key, c.ID+"\x00") {
			g.handlers[key] = http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { contexts <- r.Context() })
		}
	}
	g.handlersMu.Unlock()
	got(t, later(h.Client(), asClient(mcpRequest(context.Background(), h.URL, "2025-11-25", "tools/list", "", nil), 0)))
	ctx := <-contexts
	a, ok := ctx.Value(arrivalKey{}).(arrival)
	if !ok || a.at.IsZero() {
		t.Fatal("the request carries no arrival")
	}
	for name, x := range map[string]context.Context{"tool": ctx, "HTTP request": a.request} {
		if at, has := x.Deadline(); has {
			t.Errorf("the %s's context has a deadline, %v", name, at)
		}
	}
}
