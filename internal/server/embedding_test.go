package server

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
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
		var in struct {
			Input []string `json:"input"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		f.texts = append(f.texts, in.Input...)
		f.mu.Unlock()
		type item struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		}
		var data []item
		for i, text := range in.Input {
			v := make([]float64, embedder.Dimensions)
			for _, w := range strings.Fields(strings.ToLower(text)) {
				h := sha256.Sum256([]byte(w))
				v[int(binary.BigEndian.Uint32(h[:]))%embedder.Dimensions]++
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
	q, err := s.embed.Client().Query(context.Background(), "cedar garden beds")
	if err != nil {
		t.Fatal(err)
	}
	if hits := g.matrix.Search(q, 1); len(hits) != 1 || !strings.HasSuffix(hits[0].ItemID, "#0") {
		t.Errorf("search: %+v", hits)
	}
	requests := f.requests.Load()
	// Reopening queues nothing new: every stored vector still matches.
	if _, queued := vectorCount(t, s, "synthetic-v1"); queued != 0 {
		t.Errorf("%d left in the queue", queued)
	}
	if err := s.loadVectors(context.Background(), g); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if f.requests.Load() != requests {
		t.Error("unchanged text was embedded again")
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
	if _, text := call(t, session, "memory_recall", map[string]any{"query": "embedder down"}); !strings.Contains(text, "Saved while the embedder is down") {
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
	eventually(t, 5*time.Second, "v1 vectors", func() bool { v, _ := vectorCount(t, s1, "synthetic-v1"); return v == 2 })
	cancel()
	s1.wait()
	s1.Close()
	s2, _, _ := startServer(t, embedConfig(t, f, "synthetic-v2", sig))
	eventually(t, 5*time.Second, "v2 vectors", func() bool { v, q := vectorCount(t, s2, "synthetic-v2"); return v == 2 && q == 0 })
	if v, _ := vectorCount(t, s2, "synthetic-v1"); v != 2 {
		t.Fatalf("v1 vectors before the upkeep: %d", v)
	}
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
	} {
		r := embedderHealth(c.st, now, 3)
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
		syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("child %d outlived the server", pid)
	}
}

func TestMain(m *testing.M) {
	code := m.Run()
	embedtest.Cleanup()
	os.Exit(code)
}
