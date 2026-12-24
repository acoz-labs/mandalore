package server

// This file is v4.0.2's side of bin/rollback-check-4.0.2 (#478 rollback).
// The script copies it into a v4.0.2 worktree's internal/server, so it uses
// only v4.0.2's code; Go doesn't build it here, in testdata.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

type rollbackFixture struct {
	SignetID     string `json:"signet_id"`
	Model        string `json:"model"`
	ModelSHA256  string `json:"model_sha256"`
	ModelVersion string `json:"model_version"`
	Vectors      int    `json:"vectors"`
	Queued       int    `json:"queued"`
}

// TestRollbackTo402 opens a signet this tree served with the meaning gate
// on and embeddinggemma (with gemma's queue rows waiting) on v4.0.2, as the
// rollback steps leave it: (a) with no embedder; (b) pointed back at Qwen3;
// (c) with gemma's embedder file left in.
func TestRollbackTo402(t *testing.T) {
	dir := os.Getenv("MANDALORE_ROLLBACK_FIXTURE")
	if dir == "" {
		t.Skip("run by bin/rollback-check-4.0.2")
	}
	var f rollbackFixture
	raw, err := os.ReadFile(filepath.Join(dir, "fixture.json"))
	if err != nil || json.Unmarshal(raw, &f) != nil || f.Vectors == 0 || f.Queued == 0 {
		t.Fatalf("fixture.json: %v", err)
	}
	// Each case starts from its own copy of the signet.
	copyFixture := func(t *testing.T) testfixture.ServerSignet {
		raw, err := os.ReadFile(filepath.Join(dir, "signet.db"))
		if err != nil {
			t.Fatal(err)
		}
		sub := filepath.Join(t.TempDir(), "signet")
		os.MkdirAll(sub, 0o700)
		db := filepath.Join(sub, "signet.db")
		if err := os.WriteFile(db, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return testfixture.ServerSignet{Database: db, SignetID: f.SignetID}
	}
	count := func(t *testing.T, s *Server, query string, args ...any) int {
		t.Helper()
		var n int
		for _, g := range s.signets {
			store, err := g.memory.Store()
			if err != nil {
				t.Fatal(err)
			}
			var c int
			if err := store.DB().Reader().QueryRow(query, args...).Scan(&c); err != nil {
				t.Fatal(err)
			}
			n += c
		}
		return n
	}
	const (
		vectorsOf = "SELECT count(*) FROM embeddings WHERE model_version = ?"
		queuedOf  = "SELECT count(*) FROM embed_queue WHERE model_version = ?"
		items     = "SELECT count(*) FROM search_items WHERE class IN (" + searchindex.EmbeddedSQL + ")"
	)
	check := func(t *testing.T, db string) {
		t.Helper()
		c, err := memory.CheckDB(db)
		if err != nil || !c.OK() {
			t.Fatalf("database check: %+v %v", c, err)
		}
	}
	start := func(t *testing.T, c Config) (*Server, *sdk.ClientSession) {
		t.Helper()
		s, h, _ := startServer(t, c)
		return s, connect(t, h, "/mcp", writeToken)
	}
	askBoth := func(t *testing.T, session *sdk.ClientSession) {
		t.Helper()
		_, text := call(t, session, "memory_context", map[string]any{"event": "prompt", "prompt": "When is the kettle descaling done?", "shape": "text", "session": "rollback"})
		if !strings.Contains(text, "Kettle descaling") {
			t.Fatalf("memory_context:\n%s", text)
		}
		_, text = call(t, session, "search", map[string]any{"query": "boiler serviced"})
		if !strings.Contains(text, "Boiler service") {
			t.Fatalf("search:\n%s", text)
		}
	}

	t.Run("no embedder", func(t *testing.T) {
		sig := copyFixture(t)
		check(t, sig.Database)
		s, session := start(t, testConfig(t, sig))
		askBoth(t, session)
		check(t, sig.Database)
		v, q := count(t, s, vectorsOf, f.ModelVersion), count(t, s, queuedOf, f.ModelVersion)
		if v != f.Vectors || q != 0 {
			t.Fatalf("gemma's rows: %d vectors and %d queued, want its %d vectors kept and its queue rows dropped", v, q, f.Vectors)
		}
		t.Logf("(a) no embedder: database check clean before and while serving; memory_context and search answer; gemma's %d queue rows dropped at start, its %d vectors stay, unused", f.Queued, v)
	})

	t.Run("Qwen3", func(t *testing.T) {
		sig := copyFixture(t)
		ed := embedtest.ShortDir(t)
		model := filepath.Join(ed, "Synthetic-Qwen-Q8_0.gguf")
		os.WriteFile(model, []byte("synthetic qwen bytes"), 0o600)
		sum := sha256.Sum256([]byte("synthetic qwen bytes"))
		c := testConfig(t, sig)
		c.StateDir = filepath.Join(ed, "state")
		os.MkdirAll(c.StateDir, 0o700)
		c.Embedder = &embedder.Config{Binary: embedtest.Binary(t, ed, nil), Model: model, ModelSHA256: hex.EncodeToString(sum[:])}
		s, session := start(t, c)
		version := c.Embedder.Version()
		want := count(t, s, items)
		eventually(t, 2*time.Minute, "Qwen3's vectors", func() bool {
			return count(t, s, vectorsOf, version) == want && count(t, s, "SELECT count(*) FROM embed_queue") == 0
		})
		if q := count(t, s, queuedOf, f.ModelVersion); q != 0 {
			t.Fatalf("%d gemma queue rows outlived the start", q)
		}
		if v := count(t, s, vectorsOf, f.ModelVersion); v != f.Vectors {
			t.Fatalf("before index upkeep: %d gemma vectors, want %d", v, f.Vectors)
		}
		for _, g := range s.signets {
			if r := s.indexUpkeep(context.Background(), g); r.State != serverdb.HealthOK {
				t.Fatalf("index upkeep: %+v", r)
			}
		}
		if v := count(t, s, vectorsOf, f.ModelVersion); v != 0 {
			t.Fatalf("after index upkeep: %d gemma vectors left", v)
		}
		askBoth(t, session)
		check(t, sig.Database)
		t.Logf("(b) Qwen3: gemma's %d queue rows dropped at start; all %d items embedded again; index upkeep then pruned gemma's %d vectors; answers and database check clean", f.Queued, want, f.Vectors)
	})

	t.Run("gemma's embedder left in", func(t *testing.T) {
		sig := copyFixture(t)
		ed := embedtest.ShortDir(t)
		raw, err := os.ReadFile(filepath.Join(dir, f.Model))
		if err != nil {
			t.Fatal(err)
		}
		model := filepath.Join(ed, f.Model)
		os.WriteFile(model, raw, 0o600)
		c := testConfig(t, sig)
		c.StateDir = filepath.Join(ed, "state")
		os.MkdirAll(c.StateDir, 0o700)
		// v4.0.2 runs it with Qwen3's settings, and the model answers with
		// vectors of another size: the fake's "dims" mode.
		c.Embedder = &embedder.Config{Binary: embedtest.Binary(t, ed, map[string]any{"mode": "dims"}), Model: model, ModelSHA256: f.ModelSHA256}
		if c.Embedder.Version() != f.ModelVersion {
			t.Fatalf("version %s, the fixture's %s", c.Embedder.Version(), f.ModelVersion)
		}
		s, session := start(t, c)
		want := count(t, s, items)
		eventually(t, 2*time.Minute, "every item parked", func() bool {
			return s.unembeddableCount() == want && count(t, s, "SELECT count(*) FROM embed_queue") == 0
		})
		for _, g := range s.signets {
			if n := g.matrix.Len(); n != 0 {
				t.Fatalf("the matrix holds %d vectors", n)
			}
		}
		askBoth(t, session)
		check(t, sig.Database)
		t.Logf("(c) gemma's embedder left in: gemma's stored vectors are refused for their size, and all %d items parked; keyword answers and database check clean", want)
	})
}
