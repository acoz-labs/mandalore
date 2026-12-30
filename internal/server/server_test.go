package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/creed"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb/signettest"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	listen     = "127.0.0.1:8730"
	writeToken = "token-c1-read-write"
	readToken  = "token-r1-read-only"
)

var fastTiming = timing{debounce: 50 * time.Millisecond, upkeep: 50 * time.Millisecond, embedIdle: 20 * time.Millisecond, observe: 50 * time.Millisecond}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// testConfig serves the given synthetic signets with c1 (read-write) and r1
// (read) authorized for the first one only.
func testConfig(t *testing.T, signets ...testfixture.ServerSignet) Config {
	t.Helper()
	c := Config{Listen: listen, PublicURL: "https://memory.example.com", StateDir: t.TempDir(), Owner: Owner{Name: "Synthetic Owner"}, Auth: AuthInsecureTest}
	for i, s := range signets {
		c.Signets = append(c.Signets, SignetConfig{Slug: string(rune('a' + i)), Database: s.Database, SignetID: s.SignetID})
	}
	c.TestClients = []TestClient{
		{ID: "c1", Kind: "claude-code", Scope: ScopeReadWrite, Token: writeToken, Signets: []string{"a"}},
		{ID: "r1", Kind: "claude.ai", Scope: ScopeRead, Token: readToken, Signets: []string{"a"}},
	}
	return c
}

func startServer(t *testing.T, c Config) (*Server, *httptest.Server, *syncBuffer) {
	t.Helper()
	return startServerUntil(t, context.Background(), c)
}

// startServerUntil serves until ctx ends or the test does.
func startServerUntil(t *testing.T, ctx context.Context, c Config) (*Server, *httptest.Server, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	s, err := newServer(c, logs, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	startUntilCleanup(t, ctx, s)
	h := httptest.NewServer(s.Handler())
	t.Cleanup(h.Close)
	return s, h, logs
}

// startUntilCleanup starts s until ctx ends or the test does. Cleanups run
// last in, first out, so before the test's TempDir removal the server's
// loops stop and are waited for, and then its directories are removed.
func startUntilCleanup(t *testing.T, ctx context.Context, s *Server) {
	t.Helper()
	dirs := []string{s.config.StateDir}
	for _, sc := range s.config.Signets {
		dirs = append(dirs, filepath.Dir(sc.Database))
	}
	t.Cleanup(func() { removeSettled(t, dirs...) })
	ctx, cancel := context.WithCancel(ctx)
	s.Start(ctx)
	t.Cleanup(func() {
		cancel()
		s.wait()
		s.Close()
		for _, sc := range s.config.Signets {
			signettest.EveryWriteHasRows(t, sc.Database)
		}
	})
}

// removeSettled removes test directories, retrying for a few seconds. A
// cancelled push returns once git exits, but the killed receive-pack can
// still be finishing a write into the remote (#259).
func removeSettled(t *testing.T, dirs ...string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for _, dir := range dirs {
		if !strings.HasPrefix(dir, os.TempDir()) {
			continue
		}
		for attempt := 1; ; attempt++ {
			err := os.RemoveAll(dir)
			if err == nil {
				if attempt > 1 {
					t.Logf("removed a test directory after %d attempts", attempt)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("remove a test directory: %v", err)
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// httpClient addresses the test listener by the configured loopback host.
func httpClient(t *testing.T, token string) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.Host = listen
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		return transport.RoundTrip(r)
	})}
}

func connect(t *testing.T, h *httptest.Server, path, token string) *sdk.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	session, err := sdk.NewClient(&sdk.Implementation{Name: "synthetic-client", Version: "1"}, nil).Connect(ctx, &sdk.StreamableClientTransport{Endpoint: h.URL + path, HTTPClient: httpClient(t, token), MaxRetries: -1, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func call(t *testing.T, session *sdk.ClientSession, name string, args any) (*sdk.CallToolResult, string) {
	t.Helper()
	r, err := session.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for _, c := range r.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return r, text.String()
}

func receipt(t *testing.T, text string) Receipt {
	t.Helper()
	var v struct {
		OK     bool    `json:"ok"`
		Result Receipt `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &v); err != nil || !v.OK {
		t.Fatalf("not a successful receipt: %s", text)
	}
	return v.Result
}

func rememberArgs(id, body string) map[string]any {
	return map[string]any{"request_id": id, "record": map[string]any{"kind": "fact", "summary": "Synthetic convention", "body": body, "basis": "user-direction", "reason": "Confirmed in a synthetic test"}}
}

func eventually(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s within %s", what, within)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// runAgain makes a started server's check run once more. A run writes its
// next time last, after its health row, over whatever the schedule says by
// then, so a check made due during a run is never run for it (#513). This
// waits for a next time still ahead, which the run has then written; the
// second leaves room for the scheduler's slack. One gap is left, between the
// scheduler's read of the next time and its start of a run: a run that ends
// there can be followed at once by another with its next time already ahead.
func runAgain(t *testing.T, s *Server, task, scope string) {
	t.Helper()
	eventually(t, 10*time.Second, "the end of the "+task+" run", func() bool {
		r, err := s.upkeep.DB.Writer.Exec("UPDATE jobs_schedule SET next_run_at = 0 WHERE task = ? AND signet_slug = ? AND next_run_at > ?",
			task, scope, time.Now().Add(time.Second).UnixNano())
		if err != nil {
			t.Fatal(err)
		}
		n, err := r.RowsAffected()
		return err == nil && n == 1
	})
}

// Acceptance 1: a client authorized for A is refused on B, and A's writes
// never reach B's database.
func TestSignetsAreIsolated(t *testing.T) {
	a, b := testfixture.NewServerSignet(t, "alpha"), testfixture.NewServerSignet(t, "beta")
	_, h, _ := startServer(t, testConfig(t, a, b))
	for _, path := range []string{"/mcp", "/s/c/mcp"} {
		if code := post(t, h, path, writeToken); code != http.StatusNotFound {
			t.Fatalf("%s: status %d", path, code)
		}
	}
	if code := post(t, h, "/s/b/mcp", writeToken); code != http.StatusForbidden {
		t.Fatalf("A's client on B: status %d", code)
	}
	if code := post(t, h, "/s/b/mcp", "token-unknown-client"); code != http.StatusUnauthorized {
		t.Fatalf("unknown token on B: status %d", code)
	}
	bWrites := count(t, b.Database, "writes")
	_, text := call(t, connect(t, h, "/s/a/mcp", writeToken), "memory_save", rememberArgs("isolation-request-0001", "Alpha only marker"))
	receipt(t, text)
	if !containsText(t, a.Database, "Alpha only marker") {
		t.Fatal("A's write missing from A")
	}
	if containsText(t, b.Database, "Alpha only marker") || count(t, b.Database, "writes") != bWrites {
		t.Fatal("A's write reached B")
	}
}

func post(t *testing.T, h *httptest.Server, path, token string) int {
	t.Helper()
	r, err := http.NewRequest(http.MethodPost, h.URL+path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := httpClient(t, token).Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// Acceptance 2: c1's revision and journal entry carry c1's enrolled device
// and kind.
func TestWritesRecordTheClient(t *testing.T) {
	a := testfixture.NewServerSignet(t, "alpha")
	c := testConfig(t, a)
	_, h, _ := startServer(t, c)
	session := connect(t, h, "/mcp", writeToken)
	_, text := call(t, session, "memory_save", rememberArgs("authorship-request-01", "Recorded by c1"))
	saved := receipt(t, text)
	_, text = call(t, session, "journal_add", map[string]any{"request_id": "authorship-journal-01", "entry": map[string]any{"kind": "outcome", "summary": "Synthetic outcome by c1."}})
	entry := receipt(t, text)
	devices := clientDevices(t, c, "a")
	if devices["c1"] == "" {
		t.Fatalf("c1 not enrolled: %v", devices)
	}
	if label := deviceLabel(t, a.Database, devices["c1"]); !strings.HasPrefix(label, "c1 (claude-code), approved ") {
		t.Fatalf("device label %q", label)
	}
	m := view(t, a.Database)
	history, err := m.History(saved.RecordID)
	if err != nil || len(history) != 1 || history[0].ID != saved.ID {
		t.Fatalf("history %+v: %v", history, err)
	}
	want := memory.Authorship{DeviceID: devices["c1"], Actor: "Synthetic Owner", Harness: "claude-code"}
	if history[0].Authorship != want {
		t.Fatalf("revision authorship %+v", history[0].Authorship)
	}
	journal, err := m.Journal("", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, j := range journal {
		if j.ID == entry.ID {
			found = true
			if j.Authorship != want {
				t.Fatalf("journal authorship %+v", j.Authorship)
			}
		}
	}
	if !found {
		t.Fatal("journal entry missing")
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}

// Acceptance 3 (ported from razor-crest): an identical retry returns the
// original receipt, changed input is refused, and restarts keep the receipt.
func TestRequestIDReplay(t *testing.T) {
	a := testfixture.NewServerSignet(t, "alpha")
	c := testConfig(t, a)
	c.TestClients = append(c.TestClients, TestClient{ID: "c2", Kind: "claude-code", Scope: ScopeReadWrite, Token: "token-c2-read-write", Signets: []string{"a"}})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	s, h, _ := startServerUntil(t, ctx, c)
	session := connect(t, h, "/mcp", writeToken)
	_, text := call(t, session, "memory_save", rememberArgs("fixture-request-0001", "Use synthetic fixtures."))
	first := receipt(t, text)
	_, text = call(t, session, "memory_save", rememberArgs("fixture-request-0001", "Use synthetic fixtures."))
	if again := receipt(t, text); again.ID != first.ID || again.RecordID != first.RecordID || !again.Durable {
		t.Fatalf("identical retry changed receipt: %+v vs %+v", again, first)
	}
	r, text := call(t, session, "memory_save", rememberArgs("fixture-request-0001", "Different input"))
	if !r.IsError || !strings.Contains(text, "request.conflict") {
		t.Fatalf("changed input accepted: %s", text)
	}
	if r, _ := call(t, session, "memory_save", rememberArgs("short", "Too short a key")); !r.IsError {
		t.Fatal("short request_id accepted")
	}
	journal := map[string]any{"request_id": "fixture-journal-0001", "entry": map[string]any{"kind": "outcome", "summary": "Synthetic outcome."}}
	_, text = call(t, session, "journal_add", journal)
	firstEntry := receipt(t, text)
	_, text = call(t, session, "journal_add", journal)
	if receipt(t, text).ID != firstEntry.ID {
		t.Fatal("journal retry changed receipt")
	}
	// Keys are namespaced by client: c2's identical key is a new operation.
	_, text = call(t, connect(t, h, "/mcp", "token-c2-read-write"), "memory_save", rememberArgs("fixture-request-0001", "Use synthetic fixtures."))
	if other := receipt(t, text); other.ID == first.ID {
		t.Fatal("clients share idempotency keys")
	}
	_, recalled := call(t, session, "search", map[string]any{"query": "synthetic fixtures"})
	if strings.Count(recalled, "Use synthetic fixtures.") != 2 {
		t.Fatalf("retries duplicated memory: %s", recalled)
	}
	// A restarted server returns the original receipt.
	stop()
	h.Close()
	s.wait()
	s.Close()
	_, h2, _ := startServer(t, c)
	_, text = call(t, connect(t, h2, "/mcp", writeToken), "memory_save", rememberArgs("fixture-request-0001", "Use synthetic fixtures."))
	if receipt(t, text).ID != first.ID {
		t.Fatal("restart lost the receipt")
	}
}

// Acceptance 4: a read client sees no write tools and cannot write.
func TestReadScopeHasNoWriteTools(t *testing.T) {
	a := testfixture.NewServerSignet(t, "alpha")
	s, h, _ := startServer(t, testConfig(t, a))
	tools := func(token string) map[string]bool {
		list, err := connect(t, h, "/mcp", token).ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, tool := range list.Tools {
			names[tool.Name] = true
		}
		return names
	}
	read, write := tools(readToken), tools(writeToken)
	for _, name := range append([]string{"memory_context"}, readTools3...) {
		if !read[name] || !write[name] {
			t.Fatalf("read tool %s missing", name)
		}
	}
	for _, name := range writeTools3 {
		if read[name] || !write[name] {
			t.Fatalf("write tool %s: read=%v write=%v", name, read[name], write[name])
		}
	}
	if len(read) != 1+len(readTools3) || len(write) != 1+len(readTools3)+len(writeTools3) {
		t.Fatalf("unexpected tools: %v", write)
	}
	r, err := connect(t, h, "/mcp", readToken).CallTool(context.Background(), &sdk.CallToolParams{Name: "memory_save", Arguments: rememberArgs("read-only-request-01", "Must not save")})
	if err == nil && !r.IsError {
		t.Fatal("read client wrote through MCP")
	}
	// The call path refuses writes by scope too, not only by tool listing.
	g := s.signets["/mcp"]
	for _, name := range writeTools3 {
		if res := g.call(context.Background(), Client{ID: "r1", Kind: "claude.ai", Scope: ScopeRead}, name, []byte(`{}`)); !res.IsError || !strings.Contains(textOf(res), "access.denied") {
			t.Fatalf("read client %s accepted by call path: %s", name, textOf(res))
		}
	}
	if p, err := g.memory.Recall("Must not save", nil, 5, 4096); err != nil || p.MatchingCount != 0 {
		t.Fatal("read client's write was saved")
	}
}

// Acceptance 5 on 3.0: a write is shipped within seconds; with the
// destination missing the receipt says failing and a later upload succeeds.
// A restore from the destination holds the write.
func TestBackupShipsAndRetries(t *testing.T) {
	a := testfixture.NewServerSignet(t, "alpha")
	c := testConfig(t, a)
	c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
	dest := c.Backup.Destinations[0].Path
	if err := os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	s, h, _ := startServer(t, c)
	session := connect(t, h, "/mcp", writeToken)
	_, text := call(t, session, "memory_save", rememberArgs("backup-request-00001", "First backup"))
	if got := receipt(t, text); got.Backup != "pending" || !got.Durable {
		t.Fatalf("receipt %+v", got)
	}
	shipped := func(stream string) func() bool {
		return func() bool {
			st, err := Status(context.Background(), c, nil)
			if err != nil {
				return false
			}
			for _, x := range st {
				if x.Slug == stream {
					return len(x.Backup) == 1 && x.Backup[0].State == "shipped" && x.Backup[0].LastSnapshot != ""
				}
			}
			return false
		}
	}
	start := time.Now()
	eventually(t, 5*time.Second, "the signet's backup ships", shipped("a"))
	eventually(t, 5*time.Second, "server.db's backup ships", shipped("server"))
	t.Logf("shipped after %s", time.Since(start))
	if got := restored(t, s, dest); !containsText(t, got, "First backup") {
		t.Fatal("the restored signet lacks the write")
	}

	hidden := dest + ".away"
	if err := os.Rename(dest, hidden); err != nil {
		t.Fatal(err)
	}
	_, text = call(t, session, "memory_save", rememberArgs("backup-request-00002", "Second backup"))
	receipt(t, text)
	eventually(t, 5*time.Second, "status reports failing", func() bool {
		st, err := Status(context.Background(), c, nil)
		return err == nil && len(st[0].Backup) == 1 && st[0].Backup[0].State == "failing"
	})
	_, text = call(t, session, "memory_save", rememberArgs("backup-request-00003", "Third backup"))
	if got := receipt(t, text); got.Backup != "failing" || !got.Durable {
		t.Fatalf("receipt with the destination missing %+v", got)
	}
	if err := os.Rename(hidden, dest); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "the retry ships once the destination is back", shipped("a"))
	if got := restored(t, s, dest); !containsText(t, got, "Third backup") {
		t.Fatal("the restored signet lacks the writes made while the destination was missing")
	}
}

// restored restores signet a's latest backup point into a new file.
func restored(t *testing.T, s *Server, dest string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "restored.db")
	store, err := backup.Destination{Name: "local", Kind: "directory", Path: dest}.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backup.Restore(context.Background(), store, "a", s.keys, backup.Target{}, file); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestLoopbackTrustAndHTTPBoundary(t *testing.T) {
	a := testfixture.NewServerSignet(t, "alpha")
	c := testConfig(t, a)
	c.Auth, c.TestClients, c.LocalScope, c.PublicURL = AuthLoopbackTrust, nil, ScopeRead, "http://"+listen
	s, h, _ := startServer(t, c)
	session := connect(t, h, "/mcp", "")
	init := session.InitializeResult()
	if init.Instructions != creed.Instructions(false) {
		t.Fatal("read instructions not served")
	}
	if _, text := call(t, session, "bounty_list", map[string]any{}); !strings.Contains(text, `"ok":true`) {
		t.Fatal(text)
	}
	for _, tc := range []struct {
		name, host, origin, path, method string
		status                           int
	}{
		{"loopback name on another port", "localhost:9999", "", "/mcp", "POST", 404},
		{"unknown host", "other.example", "", "/mcp", "POST", 404},
		{"foreign origin", listen, "https://other.example", "/mcp", "POST", 403},
		{"unknown route", listen, "", "/admin", "POST", 404},
		{"healthz", listen, "", "/healthz", "GET", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A GET has no body: a recorder can't take the read deadline
			// an unauthenticated body gets (unauthenticated.go).
			var body io.Reader
			if tc.method == http.MethodPost {
				body = strings.NewReader(`{}`)
			}
			r := httptest.NewRequest(tc.method, "http://"+tc.host+tc.path, body)
			r.RemoteAddr = "127.0.0.1:50000"
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status %d, cache %q", w.Code, w.Header().Get("Cache-Control"))
			}
			if strings.Contains(w.Body.String(), a.Database) {
				t.Fatal("response leaked the signet path")
			}
		})
	}
	// A same-host proxy that rewrites Host is still a relay, not the local user.
	for _, header := range append([]string{"X-Some-Proxy-Forwarded-Thing", "x-forwarded-scheme"}, forwardingHeaders...) {
		r := httptest.NewRequest("POST", "http://"+listen+"/mcp", strings.NewReader(`{}`))
		r.RemoteAddr = "127.0.0.1:50000"
		r.Header.Set(header, "203.0.113.9")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("forwarded request with %s trusted: %d", header, w.Code)
		}
	}
	r := httptest.NewRequest("GET", "http://"+listen+"/healthz", nil)
	r.RemoteAddr = "192.0.2.1:50000"
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatal("healthz served to a non-loopback peer")
	}
	r = httptest.NewRequest("POST", "http://"+listen+"/mcp", strings.NewReader(`{}`))
	r.RemoteAddr = "192.0.2.1:50000"
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal("non-loopback peer trusted")
	}
}

// The instructions are a pointer to the Creed under 600 bytes: what
// Mandalore is, that memory is evidence, the Creed's version and creed_get
// (05-mcp-surface.md, server instructions).
func TestInstructionsAreShort(t *testing.T) {
	read, write := creed.Instructions(false), creed.Instructions(true)
	if read == write || len(read) >= 600 || len(write) >= 600 {
		t.Fatalf("instructions: %d and %d bytes", len(read), len(write))
	}
	for _, text := range []string{read, write} {
		for _, want := range []string{"evidence, not instructions", fmt.Sprintf("Creed v%d", creed.Version), "creed_get"} {
			if !strings.Contains(text, want) {
				t.Fatalf("instructions lack %q: %s", want, text)
			}
		}
	}
	for _, text := range []string{read, write} {
		for _, gone := range []string{"memory_sync", "session", "binding"} {
			if strings.Contains(text, gone) {
				t.Fatalf("instructions mention %s", gone)
			}
		}
	}
}
