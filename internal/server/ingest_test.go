package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// pushEnv is a started server with a push source and its token.
type pushEnv struct {
	s     *Server
	h     *httptest.Server
	token string
	c     Config
}

// startPush starts a test server whose signet has push sources "pushed"
// and "other", and returns pushed's token.
func startPush(t *testing.T) (*pushEnv, string) {
	t.Helper()
	c := adoptConfig(t)
	// The configured rate, at its hard maximum, so these tests' requests
	// fit; TestPushRateAndBusy reads it back.
	c.Signets[0].Adoption.Limits = &AdoptionLimits{PushBatchesPerMinute: 60}
	var tokens []string
	for _, id := range []string{"pushed", "other"} {
		r, err := AdoptAdd(c, "", AdoptAddInput{ID: id, Name: "Pushed " + id, Description: "Synthetic push source", Adapter: "push"}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		tokens = append(tokens, r.IngestToken)
	}
	s, h, logs := startServer(t, c)
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	return &pushEnv{s: s, h: h, token: tokens[0], c: c}, tokens[1]
}

// push posts body to /ingest/<source> with token and returns the status
// and the decoded envelope (nil for an empty body).
func (e *pushEnv) push(t *testing.T, source, token string, body any) (int, map[string]any) {
	t.Helper()
	raw, ok := body.([]byte)
	if !ok {
		raw, _ = json.Marshal(body)
	}
	req, _ := http.NewRequest(http.MethodPost, e.h.URL+ingestPrefix+source, bytes.NewReader(raw))
	req.Host = "memory.example.com"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(b) > 0 {
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("%d: not JSON: %s", resp.StatusCode, b)
		}
	}
	return resp.StatusCode, out
}

func code(out map[string]any) string {
	if e, ok := out["error"].(map[string]any); ok {
		return e["code"].(string)
	}
	return ""
}

func item(id, text string) map[string]any {
	return map[string]any{"external_id": id, "kind": "document", "title": "Title " + id, "text": text}
}

// adopted lists the source's items as external ID → text.
func (e *pushEnv) adopted(t *testing.T, source string) map[string]string {
	t.Helper()
	rows, err := e.s.signets["/mcp"].adoption.Store().DB().Reader().Query("SELECT external_id, body FROM adopted_items WHERE source_id = ?", source)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, body string
		rows.Scan(&id, &body)
		out[id] = body
	}
	return out
}

func TestPushBatchAndFullReplace(t *testing.T) {
	e, _ := startPush(t)
	status, out := e.push(t, "pushed", e.token, map[string]any{"upserts": []any{item("a", "apple"), item("b", "birch")}})
	if status != 200 || out["result"].(map[string]any)["counts"].(map[string]any)["upserted"].(float64) != 2 {
		t.Fatalf("batch: %d %v", status, out)
	}
	if status, out = e.push(t, "pushed", e.token, map[string]any{"deletes": []string{"b"}}); status != 200 {
		t.Fatalf("delete: %d %v", status, out)
	}
	status, out = e.push(t, "pushed", e.token, map[string]any{"full_replace": "begin"})
	run, _ := out["result"].(map[string]any)["run_id"].(string)
	if status != 200 || run == "" {
		t.Fatalf("begin: %d %v", status, out)
	}
	if status, out = e.push(t, "pushed", e.token, map[string]any{"full_replace": "stage", "run_id": run, "items": []any{item("c", "cedar")}}); status != 200 {
		t.Fatalf("stage: %d %v", status, out)
	}
	if status, out = e.push(t, "pushed", e.token, map[string]any{"full_replace": "commit", "run_id": run}); status != 200 {
		t.Fatalf("commit: %d %v", status, out)
	}
	if got := e.adopted(t, "pushed"); len(got) != 1 || got["c"] != "cedar" {
		t.Fatalf("items: %v", got)
	}
}

// Acceptance 7 through HTTP: a pushed full replace that is aborted, fails
// on a bad item, passes its deadline, or loses its body mid-request leaves
// the previous generation.
func TestPushedFullReplaceEndingEarlyKeepsThePreviousGeneration(t *testing.T) {
	e, _ := startPush(t)
	if status, out := e.push(t, "pushed", e.token, map[string]any{"upserts": []any{item("a", "apple")}}); status != 200 {
		t.Fatalf("%d %v", status, out)
	}
	runner := e.s.signets["/mcp"].adoption
	begin := func() string {
		_, out := e.push(t, "pushed", e.token, map[string]any{"full_replace": "begin"})
		run, _ := out["result"].(map[string]any)["run_id"].(string)
		if status, out := e.push(t, "pushed", e.token, map[string]any{"full_replace": "stage", "run_id": run, "items": []any{item("z", "zinnia")}}); status != 200 {
			t.Fatalf("stage: %d %v", status, out)
		}
		return run
	}
	check := func(name string) {
		t.Helper()
		if got := e.adopted(t, "pushed"); len(got) != 1 || got["a"] != "apple" {
			t.Fatalf("%s: the previous generation changed: %v", name, got)
		}
	}
	run := begin()
	if status, out := e.push(t, "pushed", e.token, map[string]any{"full_replace": "abort", "run_id": run}); status != 200 {
		t.Fatalf("abort: %d %v", status, out)
	}
	check("abort")
	run = begin()
	if status, out := e.push(t, "pushed", e.token, map[string]any{"full_replace": "stage", "run_id": run, "items": []any{map[string]any{"external_id": "x", "kind": "spell", "title": "t", "text": "x"}}}); status != 400 || code(out) != "input.invalid" || !strings.Contains(fmt.Sprint(out), "kind") {
		t.Fatalf("bad item: %d %v", status, out)
	}
	if status, out := e.push(t, "pushed", e.token, map[string]any{"full_replace": "commit", "run_id": run}); status != 409 || code(out) != "run.ended" {
		t.Fatalf("commit after a failure: %d %v", status, out)
	}
	check("error")
	run = begin()
	now := time.Now()
	runner.Now = func() time.Time { return now.Add(runner.Limits().PushDeadline + time.Minute) }
	if status, out := e.push(t, "pushed", e.token, map[string]any{"full_replace": "commit", "run_id": run}); status != 409 || code(out) != "run.ended" {
		t.Fatalf("commit past the deadline: %d %v", status, out)
	}
	runner.Now = time.Now
	check("timeout")
	// A body cut off mid-request: the request fails, nothing is staged.
	run = begin()
	body := fmt.Sprintf(`{"full_replace":"stage","run_id":%q,"items":[{"external_id":"y","kind":"document","title":"t","text":"`, run)
	req, _ := http.NewRequest(http.MethodPost, e.h.URL+ingestPrefix+"pushed", io.MultiReader(strings.NewReader(body), errReader{}))
	req.Host, req.ContentLength = "memory.example.com", int64(len(body)+100)
	req.Header.Set("Authorization", "Bearer "+e.token)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		if resp.StatusCode == 200 {
			t.Fatal("a cut-off body was accepted")
		}
	}
	if status, out := e.push(t, "pushed", e.token, map[string]any{"full_replace": "abort", "run_id": run}); status != 200 {
		t.Fatalf("abort after a cut-off body: %d %v", status, out)
	}
	check("cut-off body")
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// Refusals: no or a wrong token, another source's token, a removed
// source's, a GET, an Origin, a body over 16 MiB, unknown fields, and a
// run that isn't this source's.
func TestPushRefusals(t *testing.T) {
	e, other := startPush(t)
	for name, tc := range map[string]struct {
		source, token string
		status        int
		code          string
	}{
		"no token":             {"pushed", "", 401, "unauthorized"},
		"an unknown token":     {"pushed", IngestTokenPrefix + "unknown-synthetic-token-value", 401, "unauthorized"},
		"another source's":     {"pushed", other, 401, "unauthorized"},
		"an MCP client token":  {"pushed", writeToken, 401, "unauthorized"},
		"an unknown source ID": {"Bad_ID", e.token, 401, "unauthorized"},
	} {
		if status, out := e.push(t, tc.source, tc.token, map[string]any{"upserts": []any{item("a", "x")}}); status != tc.status || code(out) != tc.code {
			t.Errorf("%s: %d %v", name, status, out)
		}
	}
	req, _ := http.NewRequest(http.MethodPost, e.h.URL+ingestPrefix+"pushed", strings.NewReader(`{}`))
	req.Host = "memory.example.com"
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("Origin", "https://memory.example.com")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 403 {
		t.Errorf("Origin: %v %v", resp, err)
	}
	if status, out := e.push(t, "pushed", e.token, []byte(`{"upserts":[],"extra":1}`)); status != 400 || code(out) != "input.invalid" {
		t.Errorf("unknown field: %d %v", status, out)
	}
	if status, out := e.push(t, "pushed", e.token, bytes.Repeat([]byte(" "), maxIngestBody+1)); status != 413 || code(out) != "limit.exceeded" {
		t.Errorf("over 16 MiB: %d %v", status, out)
	}
	_, out := e.push(t, "other", other, map[string]any{"full_replace": "begin"})
	run, _ := out["result"].(map[string]any)["run_id"].(string)
	if status, out := e.push(t, "pushed", e.token, map[string]any{"full_replace": "commit", "run_id": run}); status != 409 || code(out) != "run.ended" {
		t.Errorf("another source's run: %d %v", status, out)
	}
	if _, err := AdoptRemove(e.c, "", "pushed"); err != nil {
		t.Fatal(err)
	}
	if status, out := e.push(t, "pushed", e.token, map[string]any{"upserts": []any{item("a", "x")}}); status != 401 {
		t.Errorf("a removed source's token: %d %v", status, out)
	}
}

// Only authenticated requests count against a source's budget, and the
// server-wide bound on failures never refuses a valid token (plan review
// round 2); a busy source refuses at once.
func TestPushRateAndBusy(t *testing.T) {
	e, other := startPush(t)
	for i := 0; i < 11; i++ {
		e.push(t, "pushed", "", map[string]any{"upserts": []any{item("a", "x")}})
		e.push(t, "pushed", other, map[string]any{"upserts": []any{item("a", "x")}})
	}
	for i := 0; i < ingestFailuresPerMinute+100; i++ {
		e.push(t, "pushed", IngestTokenPrefix+"bad", nil)
	}
	if status, _ := e.push(t, "pushed", IngestTokenPrefix+"bad", nil); status != 429 {
		t.Fatalf("past the failure bound: %d", status)
	}
	if status, out := e.push(t, "pushed", e.token, map[string]any{"upserts": []any{item("a", "apple")}}); status != 200 {
		t.Fatalf("the real client after 700 bad requests: %d %v", status, out)
	}
	runner := e.s.signets["/mcp"].adoption
	unlock, ok := runner.TryLock("pushed")
	if !ok {
		t.Fatal("couldn't hold the source")
	}
	start := time.Now()
	status, out := e.push(t, "pushed", e.token, map[string]any{"upserts": []any{item("b", "x")}})
	unlock()
	if status != 409 || code(out) != "source.busy" || out["error"].(map[string]any)["retryable"] != true || time.Since(start) > 10*time.Second {
		t.Fatalf("a busy source: %d %v", status, out)
	}
	for i := 0; i < runner.Limits().PushPerMinute-2; i++ { // two counted already
		if status, out := e.push(t, "pushed", e.token, map[string]any{"upserts": []any{item("c", "x")}}); status != 200 {
			t.Fatalf("within the budget: %d %v", status, out)
		}
	}
	if status, out := e.push(t, "pushed", e.token, map[string]any{"upserts": []any{item("c", "x")}}); status != 429 || code(out) != "limit.exceeded" {
		t.Fatalf("past the budget: %d %v", status, out)
	}
}

// Acceptance 6: an ingest token can't call MCP tools, and an OAuth access
// token can't ingest, on a real OAuth server.
func TestIngestAndOAuthTokensDontCross(t *testing.T) {
	c := oauthConfig(t, testfixture.NewServerSignet(t, "alpha"))
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	st, err := openServerDB(c)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	r, err := AdoptAdd(c, "", AdoptAddInput{ID: "pushed", Name: "Pushed", Description: "Synthetic push source", Adapter: "push"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	e := startOAuthConfig(t, c)
	e.enrollOwner(t)
	redirect := "https://claude.ai/api/mcp/auth_callback"
	client := e.registerClient(t, "Synthetic", redirect)
	access := e.tokens(t, client, redirect, "/mcp", "", ScopeReadWrite)["access_token"].(string)
	if status := e.mcpStatus(t, "/mcp", access); status != 200 {
		t.Fatalf("control: the OAuth token doesn't reach MCP: %d", status)
	}
	if status := e.mcpStatus(t, "/mcp", r.IngestToken); status != 401 {
		t.Fatalf("an ingest token reached MCP: %d", status)
	}
	post := func(token string) int {
		req, _ := http.NewRequest(http.MethodPost, publicURL+ingestPrefix+"pushed", strings.NewReader(`{"upserts":[{"external_id":"a","kind":"document","title":"A","text":"x"}]}`))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := e.agent.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if status := post(access); status != 401 {
		t.Fatalf("an OAuth token ingested: %d", status)
	}
	if status := post(r.IngestToken); status != 200 {
		t.Fatalf("control: the ingest token doesn't ingest: %d", status)
	}
}

// Loopback trust never stands in for an ingest token.
func TestLoopbackTrustDoesntIngest(t *testing.T) {
	c := adoptConfig(t)
	c.Auth, c.LocalScope, c.TestClients, c.PublicURL = AuthLoopbackTrust, ScopeReadWrite, nil, "http://localhost:8730"
	if _, err := AdoptAdd(c, "", AdoptAddInput{ID: "pushed", Name: "Pushed", Description: "Synthetic", Adapter: "push"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	_, h, _ := startServer(t, c)
	req, _ := http.NewRequest(http.MethodPost, h.URL+ingestPrefix+"pushed", strings.NewReader(`{"upserts":[{"external_id":"a","kind":"document","title":"A","text":"x"}]}`))
	req.Host = "localhost:8730"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("a loopback request without a token: %d", resp.StatusCode)
	}
}

// A push body trickled slower than the read deadline allows is cut off at
// the deadline (plan, Slow and large pushes). Wall clock: plain step only.
func TestTricklingPushCutOffAtTheDeadline(t *testing.T) {
	plainBuildOnly(t)
	e, _ := startPush(t)
	shorten(t, &ingestReadDeadline, 500*time.Millisecond)
	addr := serveHTTP(t, e.s)
	const body = 4000
	head := fmt.Sprintf("POST %spushed HTTP/1.1\r\nHost: memory.example.com\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", ingestPrefix, e.token, body)
	sent, after := trickle(t, addr, head, body, 20*time.Millisecond)
	if sent >= body || after < ingestReadDeadline-50*time.Millisecond || after > ingestReadDeadline+2*time.Second {
		t.Fatalf("sent %d of %d bytes; closed %v after the body began, with a %v deadline", sent, body, after, ingestReadDeadline)
	}
}

// One 16 MiB push (1,000 items of 16 KiB) is applied, and the heap it
// takes is measured for the PR, under a loose tripwire. Plain step only.
func TestLargestPushMemory(t *testing.T) {
	plainBuildOnly(t)
	e, _ := startPush(t)
	items := make([]any, 1000)
	for i := range items {
		items[i] = item(fmt.Sprintf("doc-%04d", i), strings.Repeat("lorem ipsum ", 16000/12))
	}
	raw, _ := json.Marshal(map[string]any{"upserts": items})
	if len(raw) > maxIngestBody || len(raw) < maxIngestBody*9/10 {
		t.Fatalf("body is %d bytes", len(raw))
	}
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	peak := before.HeapAlloc
	done := make(chan struct{})
	go func() {
		var m runtime.MemStats
		for {
			select {
			case <-done:
				return
			case <-time.After(5 * time.Millisecond):
				runtime.ReadMemStats(&m)
				peak = max(peak, m.HeapAlloc)
			}
		}
	}()
	status, out := e.push(t, "pushed", e.token, raw)
	close(done)
	if status != 200 {
		t.Fatalf("%d %v", status, out)
	}
	grew := (peak - before.HeapAlloc) >> 20
	t.Logf("a %d MiB push raised the heap by at most %d MiB", len(raw)>>20, grew)
	if grew > 512 {
		t.Fatalf("a 16 MiB push took %d MiB of heap", grew)
	}
}

// A client that goes away mid-commit doesn't leave the source half
// applied: the commit runs on the server's lifetime and finishes, and the
// client's retried commit answers with its counts (#349 PR 2 attacker
// pass: before, the commit stopped with the request and the retry said
// run.ended).
func TestPushCommitOutlivesItsClient(t *testing.T) {
	e, _ := startPush(t)
	e.push(t, "pushed", e.token, map[string]any{"upserts": []any{item("a", "apple"), item("b", "birch")}})
	_, out := e.push(t, "pushed", e.token, map[string]any{"full_replace": "begin"})
	run := out["result"].(map[string]any)["run_id"].(string)
	e.push(t, "pushed", e.token, map[string]any{"full_replace": "stage", "run_id": run, "items": []any{item("a", "apple two"), item("c", "cedar"), item("d", "dogwood")}})
	runner := e.s.signets["/mcp"].adoption
	runner.SliceItems = 1
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	runner.Sleep = func(time.Duration) {
		once.Do(func() {
			cancel() // the client goes away after the first slice
			time.Sleep(50 * time.Millisecond)
		})
	}
	t.Cleanup(func() { runner.Sleep = func(time.Duration) {} })
	raw, _ := json.Marshal(map[string]any{"full_replace": "commit", "run_id": run})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, e.h.URL+ingestPrefix+"pushed", bytes.NewReader(raw))
	req.Host = "memory.example.com"
	req.Header.Set("Authorization", "Bearer "+e.token)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
	want := map[string]string{"a": "apple two", "c": "cedar", "d": "dogwood"}
	deadline := time.Now().Add(30 * time.Second)
	for {
		got := e.adopted(t, "pushed")
		if fmt.Sprint(got) == fmt.Sprint(want) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the commit didn't finish after its client left: %v", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for {
		if _, pending, _ := runner.Pending(context.Background(), "pushed"); !pending {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	status, out := e.push(t, "pushed", e.token, map[string]any{"full_replace": "commit", "run_id": run})
	counts, _ := out["result"].(map[string]any)["counts"].(map[string]any)
	if status != 200 || counts["upserted"].(float64) != 3 || counts["deleted"].(float64) != 1 {
		t.Fatalf("the retried commit: %d %v", status, out)
	}
}

// The order auth, then rate, then lock, then body: a second request while
// a slow body holds the source is refused at once, before the first ends;
// a request without a valid token is answered and closed without its body
// being read.
func TestPushOrder(t *testing.T) {
	e, _ := startPush(t)
	addr := serveHTTP(t, e.s)
	const size = 4000
	head := fmt.Sprintf("POST %spushed HTTP/1.1\r\nHost: memory.example.com\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n", ingestPrefix, e.token, size)
	slow, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()
	io.WriteString(slow, head+"{")
	// Wait until the slow request holds the source.
	runner := e.s.signets["/mcp"].adoption
	// A test bound, not a timing assertion: a regression that reads the
	// body before taking the lock fails here instead of hanging.
	held := time.Now().Add(30 * time.Second)
	for {
		unlock, ok := runner.TryLock("pushed")
		if !ok {
			break
		}
		unlock()
		if time.Now().After(held) {
			t.Fatal("the slow request never took the source's lock before its body was in")
		}
		time.Sleep(5 * time.Millisecond)
	}
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+ingestPrefix+"pushed", strings.NewReader(`{"upserts":[{"external_id":"a","kind":"document","title":"A","text":"x"}]}`))
	req.Host = "memory.example.com"
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 409 {
		t.Fatalf("a request during a slow one: %d", resp.StatusCode)
	}
	if _, ok := runner.TryLock("pushed"); ok {
		t.Fatal("the slow request ended before the second was answered")
	}
	// No token: answered and closed with none of the body sent.
	bare, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer bare.Close()
	io.WriteString(bare, fmt.Sprintf("POST %spushed HTTP/1.1\r\nHost: memory.example.com\r\nContent-Length: %d\r\n\r\n", ingestPrefix, size))
	bare.SetReadDeadline(time.Now().Add(30 * time.Second))
	reply, err := io.ReadAll(bare)
	if !strings.HasPrefix(string(reply), "HTTP/1.1 401") {
		t.Fatalf("without a token, before any body byte: %q %v", reply, err)
	}
}

// A token names its signet: the same source ID in two signets, each push
// lands in its own token's signet.
func TestPushTokenNamesItsSignet(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "one"), testfixture.NewServerSignet(t, "two"))
	st, err := openServerDB(c)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	tokens := map[string]string{}
	for _, slug := range []string{"a", "b"} {
		r, err := AdoptAdd(c, slug, AdoptAddInput{ID: "pushed", Name: "Pushed", Description: "Synthetic", Adapter: "push"}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		tokens[slug] = r.IngestToken
	}
	s, h, _ := startServer(t, c)
	e := &pushEnv{s: s, h: h}
	for slug, token := range tokens {
		if status, out := e.push(t, "pushed", token, map[string]any{"upserts": []any{item("from-"+slug, slug)}}); status != 200 {
			t.Fatalf("%s: %d %v", slug, status, out)
		}
	}
	for _, slug := range []string{"a", "b"} {
		g := s.signetBySlug(slug)
		var ids []string
		rows, _ := g.adoption.Store().DB().Reader().Query("SELECT external_id FROM adopted_items")
		for rows.Next() {
			var id string
			rows.Scan(&id)
			ids = append(ids, id)
		}
		rows.Close()
		if len(ids) != 1 || ids[0] != "from-"+slug {
			t.Fatalf("signet %s holds %v", slug, ids)
		}
	}
}

// The failure bound is a sliding minute: no burst fits through at a
// minute's edge, and the window frees as refusals age.
func TestIngestFailureWindow(t *testing.T) {
	var g ingestGate
	start := time.Date(2026, 1, 1, 0, 0, 59, 0, time.UTC) // a second before a minute's edge
	for i := 0; i < ingestFailuresPerMinute; i++ {
		if ok, _ := g.failed(start); !ok {
			t.Fatalf("refusal %d", i)
		}
	}
	if ok, _ := g.failed(start.Add(2 * time.Second)); ok {
		t.Fatal("the bound reset at the minute's edge")
	}
	if ok, _ := g.failed(start.Add(61 * time.Second)); !ok {
		t.Fatal("the window didn't free")
	}
	if got := logText("line sep‮override\x00" + strings.Repeat("é", 100)); strings.ContainsAny(got, " ‮\x00") || len(got) > 128 || !utf8.ValidString(got) {
		t.Fatalf("logText: %q", got)
	}
}

// Push bodies are bounded server-wide (#360 review): with every slot held,
// the next push is refused as busy before its body is read; and a slot is
// given back after a success, a refusal and a cut-off body.
func TestPushSlots(t *testing.T) {
	e, _ := startPush(t)
	addr := serveHTTP(t, e.s)
	for i := 0; i < maxConcurrentPushes; i++ {
		e.s.pushSlots <- struct{}{}
	}
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.WriteString(conn, fmt.Sprintf("POST %spushed HTTP/1.1\r\nHost: memory.example.com\r\nAuthorization: Bearer %s\r\nContent-Length: 4000\r\n\r\n", ingestPrefix, e.token))
	conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	reply, _ := io.ReadAll(conn)
	if !strings.HasPrefix(string(reply), "HTTP/1.1 409") || !strings.Contains(string(reply), "source.busy") {
		t.Fatalf("with every slot held, before any body byte: %q", reply)
	}
	for i := 0; i < maxConcurrentPushes; i++ {
		<-e.s.pushSlots
	}
	free := func(what string) {
		t.Helper()
		if n := len(e.s.pushSlots); n != 0 {
			t.Fatalf("after %s, %d slots are still held", what, n)
		}
	}
	if status, out := e.push(t, "pushed", e.token, map[string]any{"upserts": []any{item("a", "apple")}}); status != 200 {
		t.Fatalf("%d %v", status, out)
	}
	free("a success")
	if status, _ := e.push(t, "pushed", e.token, []byte(`{"unknown":1}`)); status != 400 {
		t.Fatalf("a bad body: %d", status)
	}
	free("a refused body")
	shorten(t, &ingestReadDeadline, 200*time.Millisecond)
	cut, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(cut, fmt.Sprintf("POST %spushed HTTP/1.1\r\nHost: memory.example.com\r\nAuthorization: Bearer %s\r\nContent-Length: 4000\r\n\r\n{", ingestPrefix, e.token))
	cut.SetReadDeadline(time.Now().Add(30 * time.Second))
	io.ReadAll(cut) // the server answers and closes once the deadline passes
	cut.Close()
	deadline := time.Now().Add(30 * time.Second)
	for len(e.s.pushSlots) != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	free("a cut-off body")
}

// A body-less commit gives its slot back once decoded, so a long commit
// doesn't hold one while its slices run (#360 review).
func TestPushCommitHoldsNoSlot(t *testing.T) {
	e, _ := startPush(t)
	_, out := e.push(t, "pushed", e.token, map[string]any{"full_replace": "begin"})
	run := out["result"].(map[string]any)["run_id"].(string)
	e.push(t, "pushed", e.token, map[string]any{"full_replace": "stage", "run_id": run, "items": []any{item("a", "apple"), item("b", "birch"), item("c", "cedar")}})
	runner := e.s.signets["/mcp"].adoption
	runner.SliceItems = 1
	inCommit, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	runner.Sleep = func(time.Duration) {
		once.Do(func() {
			close(inCommit)
			<-resume
		})
	}
	t.Cleanup(func() { runner.Sleep = func(time.Duration) {} })
	done := make(chan int)
	go func() {
		status, _ := e.push(t, "pushed", e.token, map[string]any{"full_replace": "commit", "run_id": run})
		done <- status
	}()
	<-inCommit
	if n := len(e.s.pushSlots); n != 0 {
		t.Errorf("a commit between its slices holds %d slots", n)
	}
	close(resume)
	if status := <-done; status != 200 {
		t.Fatalf("the commit: %d", status)
	}
	if n := len(e.s.pushSlots); n != 0 {
		t.Fatalf("%d slots held after the commit", n)
	}
}
