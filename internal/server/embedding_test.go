package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/acoz-labs/mandalore/internal/extract"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// fakeEndpoint is a compatible embeddings endpoint on loopback: it counts
// requests and answers with deterministic vectors, or with 503 while down.
type fakeEndpoint struct {
	*httptest.Server
	requests atomic.Int64
	down     atomic.Bool
	mu       sync.Mutex
	texts    []string
	// hold, when set, makes the next embed request signal held and wait
	// for hold to close.
	hold, held chan struct{}
	// delay slows every embed request.
	delay atomic.Int64
}

func newFakeEndpoint(t *testing.T) *fakeEndpoint {
	t.Helper()
	f := &fakeEndpoint{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/health" {
			w.Write([]byte(`{"status":"ok"}`))
			return
		}
		f.requests.Add(1)
		time.Sleep(time.Duration(f.delay.Load()))
		f.mu.Lock()
		hold, held := f.hold, f.held
		f.hold = nil
		f.mu.Unlock()
		if hold != nil {
			close(held)
			<-hold
		}
		var in struct {
			Input []string `json:"input"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		f.texts = append(f.texts, in.Input...)
		f.mu.Unlock()
		for _, text := range in.Input {
			// A text the model can't take (as llama-server answers one over
			// its context): only this request fails, health stays fine.
			if strings.Contains(text, "unembeddable") {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		}
		var data []item
		for i, text := range in.Input {
			v := make([]float64, embedder.Qwen3.Dimensions)
			for _, w := range strings.Fields(strings.ToLower(text)) {
				h := sha256.Sum256([]byte(w))
				v[int(binary.BigEndian.Uint32(h[:]))%embedder.Qwen3.Dimensions]++
			}
			v[0] += 0.01
			data = append(data, item{i, v})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(f.Close)
	return f
}

func embedConfig(t *testing.T, f *fakeEndpoint, version string, signets ...testfixture.ServerSignet) Config {
	c := testConfig(t, signets...)
	c.Embedder = &embedder.Config{Endpoint: f.URL, ModelVersion: version}
	return c
}

func vectorCount(t *testing.T, s *Server, version string) (vectors, queued int) {
	t.Helper()
	for _, g := range s.signets {
		store, err := g.memory.Store()
		if err != nil {
			t.Fatal(err)
		}
		var v, q int
		store.DB().Reader().QueryRow("SELECT count(*) FROM embeddings WHERE model_version = ?", version).Scan(&v)
		store.DB().Reader().QueryRow("SELECT count(*) FROM embed_queue").Scan(&q)
		vectors, queued = vectors+v, queued+q
	}
	return vectors, queued
}

// Saves made before and after the server starts get vectors; the matrix
// finds them; an unchanged text is never embedded twice.
func TestEmbeddingFillsVectors(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "embedding")
	m := openSignetService(t, sig)
	rememberAll(t, m, synthWrite("Garden beds are cedar", "Raised cedar beds, 1.2 m wide."), synthWrite("Kettle descales monthly", "Citric acid, first Sunday."))
	m.Close()
	f := newFakeEndpoint(t)
	s, h, _ := startServer(t, embedConfig(t, f, "synthetic-v1", sig))
	eventually(t, 5*time.Second, "vectors for the existing records", func() bool { v, q := vectorCount(t, s, "synthetic-v1"); return v == 2 && q == 0 })
	session := connect(t, h, "/mcp", writeToken)
	receipt(t, mustText(t, session, rememberArgs("embed-request-000001", "The compost turns weekly.")))
	eventually(t, 5*time.Second, "a vector for the new save", func() bool { v, q := vectorCount(t, s, "synthetic-v1"); return v == 3 && q == 0 })
	var g *signet
	for _, x := range s.signets {
		g = x
	}
	if g.matrix.Len() != 3 {
		t.Fatalf("matrix holds %d vectors", g.matrix.Len())
	}
	// The matrix holds each piece's vector under that piece's item ID: the
	// cedar record's own text finds the cedar record's piece first.
	store, _ := g.memory.Store()
	var cedar, summary, body string
	if err := store.DB().Reader().QueryRow("SELECT item_id, summary, body FROM search_items WHERE summary = 'Garden beds are cedar'").Scan(&cedar, &summary, &body); err != nil {
		t.Fatal(err)
	}
	vs, err := s.embed.Client().Embed(context.Background(), []string{searchindex.EmbedText(summary, body, sql.NullString{})})
	if err != nil {
		t.Fatal(err)
	}
	if hits := g.matrix.Search(vs[0], 1, nil); len(hits) != 1 || hits[0].ItemID != cedar || hits[0].Score < 0.999 {
		t.Errorf("search: %+v, want %s", hits, cedar)
	}
	// Loading again queues nothing: every stored vector still matches.
	if _, err := s.loadVectors(context.Background(), g, g.matrix); err != nil {
		t.Fatal(err)
	}
	if _, queued := vectorCount(t, s, "synthetic-v1"); queued != 0 {
		t.Errorf("%d queued for unchanged text", queued)
	}
}

// The worker doesn't send a request while a prompt lookup is in flight.
func TestEmbeddingYieldsToLookups(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "yield")
	f := newFakeEndpoint(t)
	c := embedConfig(t, f, "synthetic-v1", sig)
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan struct{}, 1)
	s.yielded = func() {
		select {
		case waited <- struct{}{}:
		default:
		}
	}
	m := openSignetService(t, sig)
	rememberAll(t, m, synthWrite("Waiting record", "Queued while a lookup runs."))
	m.Close()
	s.lookups.Add(1) // a lookup in flight
	startUntilCleanup(t, context.Background(), s)
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker never waited")
	}
	time.Sleep(100 * time.Millisecond)
	if n := f.requests.Load(); n != 0 {
		t.Fatalf("%d embedding requests during a lookup", n)
	}
	s.lookups.Add(-1)
	eventually(t, 5*time.Second, "the vector once the lookup ended", func() bool { v, _ := vectorCount(t, s, "synthetic-v1"); return v == 1 })
}

// With the embedder down, saves still work and wait in the queue; when it
// comes back they get vectors.
func TestSavesWorkWithTheEmbedderDown(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "down")
	f := newFakeEndpoint(t)
	f.down.Store(true)
	s, h, _ := startServer(t, embedConfig(t, f, "synthetic-v1", sig))
	session := connect(t, h, "/mcp", writeToken)
	receipt(t, mustText(t, session, rememberArgs("down-request-0000001", "Saved while the embedder is down.")))
	if _, text := call(t, session, "search", map[string]any{"query": "embedder down"}); !strings.Contains(text, "Saved while the embedder is down") {
		t.Fatalf("keyword recall: %s", text)
	}
	if v, q := vectorCount(t, s, "synthetic-v1"); v != 0 || q != 1 {
		t.Fatalf("vectors %d, queued %d", v, q)
	}
	f.down.Store(false)
	eventually(t, 10*time.Second, "a vector once the embedder is back", func() bool { v, q := vectorCount(t, s, "synthetic-v1"); return v == 1 && q == 0 })
}

// A changed model version queues every item again at priority 1; the old
// version's vectors stay until the new ones cover every item, and the
// index upkeep then removes them.
func TestModelVersionChangeReindexes(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "reindex")
	m := openSignetService(t, sig)
	rememberAll(t, m, synthWrite("First record", "One."), synthWrite("Second record", "Two."))
	m.Close()
	f := newFakeEndpoint(t)
	ctx, cancel := context.WithCancel(context.Background())
	s1, _, _ := startServerUntil(t, ctx, embedConfig(t, f, "synthetic-v1", sig))
	eventually(t, 30*time.Second, "v1 vectors", func() bool { v, _ := vectorCount(t, s1, "synthetic-v1"); return v == 2 })
	cancel()
	s1.wait()
	s1.Close()
	// The new model's first embedding waits, so the old vectors are seen
	// kept while the new ones don't cover every item yet. Without the hold,
	// the new server's own first index upkeep could run after the new
	// vectors were complete and rightly drop the old ones before the check.
	hold, held := make(chan struct{}), make(chan struct{})
	f.mu.Lock()
	f.hold, f.held = hold, held
	f.mu.Unlock()
	s2, _, _ := startServer(t, embedConfig(t, f, "synthetic-v2", sig))
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("the new model was never asked for a vector")
	}
	if v, _ := vectorCount(t, s2, "synthetic-v1"); v != 2 {
		close(hold)
		t.Fatalf("v1 vectors while v2 is incomplete: %d", v)
	}
	close(hold)
	eventually(t, 30*time.Second, "v2 vectors", func() bool { v, q := vectorCount(t, s2, "synthetic-v2"); return v == 2 && q == 0 })
	for _, g := range s2.signets {
		if r := s2.indexUpkeep(context.Background(), g); r.State != serverdb.HealthOK {
			t.Fatalf("index upkeep: %+v", r)
		}
	}
	if v, _ := vectorCount(t, s2, "synthetic-v1"); v != 0 {
		t.Errorf("v1 vectors after the upkeep: %d", v)
	}
}

// The nightly index upkeep finds a damaged index and rebuilds it. The
// server isn't started, so the scheduler can't run the task first.
func TestIndexUpkeepRebuildsADamagedIndex(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "damaged")
	m := openSignetService(t, sig)
	rememberAll(t, m, synthWrite("Indexed record", "Present."))
	m.Close()
	s, err := newServer(testConfig(t, sig), &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for name, damage := range map[string]string{
		"search_fts emptied":   "INSERT INTO search_fts (search_fts) VALUES ('delete-all')",
		"search_items emptied": "DELETE FROM search_items",
	} {
		for _, g := range s.signets {
			store, _ := g.memory.Store()
			if _, err := store.DB().Writer().Exec(damage); err != nil {
				t.Fatal(err)
			}
			r := s.indexUpkeep(context.Background(), g)
			if r.State != serverdb.HealthWarn || !strings.Contains(r.Message, "rebuilt") {
				t.Fatalf("%s: upkeep: %+v", name, r)
			}
			if r := s.indexUpkeep(context.Background(), g); r.State != serverdb.HealthOK {
				t.Fatalf("%s: second upkeep: %+v", name, r)
			}
		}
	}
}

// One item the embedder refuses alone, while it stays healthy, is set aside;
// the rest of the queue still gets vectors, and health warns.
func TestOneBadItemDoesNotStallTheQueue(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "poison")
	m := openSignetService(t, sig)
	rememberAll(t, m, synthWrite("An unembeddable record", "First in the queue."), synthWrite("Alpha", "One."), synthWrite("Bravo", "Two."), synthWrite("Charlie", "Three."))
	m.Close()
	f := newFakeEndpoint(t)
	s, _, _ := startServer(t, embedConfig(t, f, "synthetic-v1", sig))
	eventually(t, 5*time.Second, "the other items' vectors", func() bool { v, q := vectorCount(t, s, "synthetic-v1"); return v == 3 && q == 0 })
	if n := s.unembeddableCount(); n != 1 {
		t.Fatalf("%d set aside", n)
	}
	r := embedderHealth(s.embed.Status(), time.Now(), 0, s.unembeddableCount())
	if r.State != serverdb.HealthWarn || !strings.Contains(r.Message, "1 items couldn't be embedded") {
		t.Errorf("health: %+v", r)
	}
}

// A withdrawn record's vector leaves signet.db in the withdrawal's own
// transaction and the matrix once the worker sees it.
func TestWithdrawnRecordLeavesMeaningSearch(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "withdrawn")
	m := openSignetService(t, sig)
	ids := rememberAll(t, m, synthWrite("Withdrawn soon", "This will be withheld."), synthWrite("Stays", "This stays."))
	m.Close()
	f := newFakeEndpoint(t)
	s, _, _ := startServer(t, embedConfig(t, f, "synthetic-v1", sig))
	eventually(t, 5*time.Second, "vectors", func() bool { v, q := vectorCount(t, s, "synthetic-v1"); return v == 2 && q == 0 })
	var g *signet
	for _, x := range s.signets {
		g = x
	}
	author, err := g.memory.As(memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic server", Harness: "test"})
	if err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	h, err := author.VisibilityHistory(ids[0], 0, 10)
	if err == nil {
		_, err = author.ChangeVisibility(context.Background(), "withdraw", memory.VisibilityWrite{RecordID: ids[0], ContentHeads: h.State.ContentHeads, VisibilityHeads: h.State.VisibilityHeads, Reason: "synthetic"})
	}
	g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := vectorCount(t, s, "synthetic-v1"); v != 1 {
		t.Errorf("%d vectors right after the withdrawal, want 1", v)
	}
	eventually(t, 5*time.Second, "the matrix without it", func() bool { return g.matrix.Len() == 1 })
}

// A record withdrawn while its embed request is in flight gets no vector:
// the worker checks, inside its write transaction, that each piece is still
// indexed with the text it embedded (#303 review round 1's reproduction).
func TestWithdrawalDuringAnEmbedStoresNoVector(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "inflight")
	m := openSignetService(t, sig)
	ids := rememberAll(t, m, synthWrite("Withdrawn mid-embed", "Withheld while its vector is made."), synthWrite("Stays", "This stays."))
	m.Close()
	f := newFakeEndpoint(t)
	hold, held := make(chan struct{}), make(chan struct{})
	f.hold, f.held = hold, held
	s, _, _ := startServer(t, embedConfig(t, f, "synthetic-v1", sig))
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("no embed request")
	}
	var g *signet
	for _, x := range s.signets {
		g = x
	}
	author, err := g.memory.As(memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic server", Harness: "test"})
	if err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	h, err := author.VisibilityHistory(ids[0], 0, 10)
	if err == nil {
		_, err = author.ChangeVisibility(context.Background(), "withdraw", memory.VisibilityWrite{RecordID: ids[0], ContentHeads: h.State.ContentHeads, VisibilityHeads: h.State.VisibilityHeads, Reason: "synthetic"})
	}
	g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	close(hold)
	eventually(t, 5*time.Second, "the queue drained", func() bool { _, q := vectorCount(t, s, "synthetic-v1"); return q == 0 })
	store, _ := g.memory.Store()
	var withdrawn int
	store.DB().Reader().QueryRow("SELECT count(*) FROM embeddings WHERE item_id LIKE ? || '#%'", ids[0]).Scan(&withdrawn)
	if v, _ := vectorCount(t, s, "synthetic-v1"); v != 1 || withdrawn != 0 || g.matrix.Len() != 1 {
		t.Fatalf("stored vectors %d (withdrawn record's %d), matrix %d; want 1, 0, 1", v, withdrawn, g.matrix.Len())
	}
}

// With the embedder down, a withdrawn piece still leaves the matrix.
func TestRemovalsSettleWithTheEmbedderDown(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "removal-down")
	m := openSignetService(t, sig)
	ids := rememberAll(t, m, synthWrite("Withdrawn while down", "Gone."), synthWrite("Stays", "Here."))
	m.Close()
	f := newFakeEndpoint(t)
	s, err := newServer(embedConfig(t, f, "synthetic-v1", sig), &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	s.embed.SetHealthEvery(20 * time.Millisecond)
	startUntilCleanup(t, context.Background(), s)
	eventually(t, 5*time.Second, "vectors", func() bool { v, q := vectorCount(t, s, "synthetic-v1"); return v == 2 && q == 0 })
	f.down.Store(true)
	eventually(t, 5*time.Second, "the embedder down", func() bool { return !s.embed.Status().Up })
	var g *signet
	for _, x := range s.signets {
		g = x
	}
	author, _ := g.memory.As(memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic server", Harness: "test"})
	g.mu.Lock()
	var h memory.VisibilityHistory
	h, err = author.VisibilityHistory(ids[0], 0, 10)
	if err == nil {
		_, err = author.ChangeVisibility(context.Background(), "withdraw", memory.VisibilityWrite{RecordID: ids[0], ContentHeads: h.State.ContentHeads, VisibilityHeads: h.State.VisibilityHeads, Reason: "synthetic"})
	}
	g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "the matrix without it", func() bool { return g.matrix.Len() == 1 })
}

// A memory_context call counts as a lookup from before it waits for the
// signet's lock, so the worker yields to a lookup that is queued too.
func TestPromptLookupsAreCounted(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "lookups")
	s, _, _ := startServer(t, testConfig(t, sig))
	var g *signet
	for _, x := range s.signets {
		g = x
	}
	g.mu.Lock()
	locked := true
	defer func() {
		if locked {
			g.mu.Unlock()
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.call(context.Background(), Client{ID: "r1", Kind: "claude.ai", Scope: ScopeRead}, "memory_context", []byte(`{"event":"prompt","prompt":"anything"}`))
	}()
	eventually(t, 5*time.Second, "the waiting lookup counted", func() bool { return s.lookups.Load() == 1 })
	locked = false
	g.mu.Unlock()
	<-done
	if n := s.lookups.Load(); n != 0 {
		t.Errorf("%d lookups after the call", n)
	}
}

func TestEmbedderHealth(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name  string
		st    embedder.Status
		state string
		has   string
	}{
		{"none configured", embedder.Status{}, serverdb.HealthOK, "keyword-only"},
		{"up", embedder.Status{Configured: true, Up: true, Since: now.Add(-time.Hour)}, serverdb.HealthOK, "3 items waiting"},
		{"down 4 minutes", embedder.Status{Configured: true, Since: now.Add(-4 * time.Minute), Message: "down: restarting"}, serverdb.HealthOK, "keyword-only"},
		{"down 5 minutes", embedder.Status{Configured: true, Since: now.Add(-5 * time.Minute), Message: "down: llama-server exited"}, serverdb.HealthWarn, "down since 2026-12-02T11:55:00Z"},
		{"refused", embedder.Status{Configured: true, Refused: true, Since: now, Message: "refused: the model file's SHA-256 isn't model_sha256"}, serverdb.HealthWarn, "not started"},
		{"flapping", embedder.Status{Configured: true, Up: true, Since: now, RecentDowns: 3}, serverdb.HealthWarn, "went down 3 times"},
	} {
		r := embedderHealth(c.st, now, 3, 0)
		if r.State != c.state || !strings.Contains(r.Message, c.has) {
			t.Errorf("%s: %+v", c.name, r)
		}
	}
}

// The configuration refuses a supervised embedder whose socket path
// wouldn't fit under the state directory.
func TestEmbedderConfigRefusesALongStateDir(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "config"))
	c.StateDir = "/" + strings.Repeat("s", 95)
	c.Embedder = &embedder.Config{Binary: "/opt/llama/llama-server", Model: "/opt/models/m.gguf", ModelSHA256: strings.Repeat("a", 64)}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "socket path") {
		t.Errorf("long state dir: %v", err)
	}
	c.Embedder = &embedder.Config{Endpoint: "http://192.0.2.1:8080", ModelVersion: "m"}
	if err := c.Validate(); err == nil {
		t.Error("a remote endpoint was accepted")
	}
}

func openSignetService(t *testing.T, sig testfixture.ServerSignet) *memory.Service {
	t.Helper()
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic server", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI, LocalDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func synthWrite(summary, body string) memory.Write {
	return memory.Write{Kind: "fact", Summary: summary, Body: body}
}

// A supervised llama-server (the fake) fills vectors, and closing the
// server stops it by its PID.
func TestSupervisedEmbedderStopsWithTheServer(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "supervised")
	m := openSignetService(t, sig)
	rememberAll(t, m, synthWrite("Supervised record", "Embedded by the child."))
	m.Close()
	dir := embedtest.ShortDir(t)
	model := filepath.Join(dir, "Synthetic-Embedding-Q8_0.gguf")
	os.WriteFile(model, []byte("synthetic model bytes"), 0600)
	sum := sha256.Sum256([]byte("synthetic model bytes"))
	c := testConfig(t, sig)
	c.StateDir = filepath.Join(dir, "state")
	os.MkdirAll(c.StateDir, 0700)
	c.Embedder = &embedder.Config{Binary: embedtest.Binary(t, dir, nil), Model: model, ModelSHA256: hex.EncodeToString(sum[:])}
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	defer func() { cancel(); s.wait(); s.Close() }()
	version := c.Embedder.Version()
	eventually(t, 10*time.Second, "a vector from the child", func() bool { v, q := vectorCount(t, s, version); return v == 1 && q == 0 })
	pid := s.embed.PID()
	if pid == 0 {
		t.Fatal("no child")
	}
	cancel()
	s.wait()
	s.Close()
	if syscall.Kill(pid, 0) == nil {
		if embedder.IsOurChild(pid, c.Embedder.Binary, filepath.Join(c.StateDir, "embedder", "embed.sock")) {
			syscall.Kill(pid, syscall.SIGKILL)
		}
		t.Fatalf("child %d outlived the server", pid)
	}
}

func TestMain(m *testing.M) {
	// Started as `<test binary> extract`, this binary is the extraction
	// child the server's runner starts (internal/extract). Test configs
	// leave ExtractBuild empty, so the child answers to "".
	if len(os.Args) == 2 && os.Args[1] == "extract" {
		os.Exit(extract.Child(os.Stdin, os.Stdout, ""))
	}
	code := m.Run()
	embedtest.Cleanup()
	// Under the race detector, every test plainBuildOnly skipped, through
	// whatever helper, must be one bin/ci's plain step runs.
	if names := plainSkippedNames(); len(names) > 0 {
		patterns, err := plainStepPatterns()
		if err != nil {
			fmt.Fprintln(os.Stderr, "plain-build check:", err)
			code = 1
		}
		for _, name := range names {
			if !matchesAny(patterns, name) {
				fmt.Fprintf(os.Stderr, "FAIL: %s skips under -race but bin/ci's plain step doesn't run it\n", name)
				code = 1
			}
		}
	}
	os.Exit(code)
}
