package server

// This file is v4.0.2's side of bin/rollback-check-4.0.2 (#478 rollback).
// The script copies it into a v4.0.2 worktree's internal/server, so it uses
// only v4.0.2's code; Go doesn't build it here, in testdata.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http/httptest"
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
	// The queue's rows with gemma's model version and with none: when each
	// was queued, by item.
	Tagged   map[string]int64 `json:"tagged"`
	Untagged map[string]int64 `json:"untagged"`
}

// TestRollbackTo402 opens a signet this tree served with the meaning gate
// on and embeddinggemma on v4.0.2, as the rollback steps leave it: (a) with
// no embedder; (b) pointed back at Qwen3; (c) with gemma's embedder file left
// in. Two kinds of queue row wait in it: tagged with gemma's model version,
// and with no version, as saves leave them. Each case asserts what happens
// to both, by item (#487).
func TestRollbackTo402(t *testing.T) {
	dir := os.Getenv("MANDALORE_ROLLBACK_FIXTURE")
	if dir == "" {
		t.Skip("run by bin/rollback-check-4.0.2")
	}
	var f rollbackFixture
	raw, err := os.ReadFile(filepath.Join(dir, "fixture.json"))
	if err != nil || json.Unmarshal(raw, &f) != nil || f.Vectors == 0 || len(f.Tagged) == 0 || len(f.Untagged) == 0 {
		t.Fatalf("fixture.json: %v; want gemma vectors (%d), tagged queue rows (%d) and untagged ones (%d)", err, f.Vectors, len(f.Tagged), len(f.Untagged))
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
		// queue rows whose item has a stored vector of the same version
		taggedWithVector = "SELECT count(*) FROM embed_queue JOIN embeddings USING (item_id, model_version) WHERE model_version = ?"
		items            = "SELECT count(*) FROM search_items WHERE class IN (" + searchindex.EmbeddedSQL + ")"
	)
	// rows is the queue's rows for one model version, as the fixture lists
	// them: a row dropped and queued again has another time.
	rows := func(t *testing.T, s *Server, version string) map[string]int64 {
		t.Helper()
		out := map[string]int64{}
		for _, g := range s.signets {
			store, err := g.memory.Store()
			if err != nil {
				t.Fatal(err)
			}
			rs, err := store.DB().Reader().Query("SELECT item_id, enqueued_at FROM embed_queue WHERE model_version = ?", version)
			if err != nil {
				t.Fatal(err)
			}
			defer rs.Close()
			for rs.Next() {
				var id string
				var at int64
				if err := rs.Scan(&id, &at); err != nil {
					t.Fatal(err)
				}
				out[id] = at
			}
			if err := rs.Err(); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	taggedRows := func(t *testing.T, s *Server) map[string]int64 { t.Helper(); return rows(t, s, f.ModelVersion) }
	untaggedRows := func(t *testing.T, s *Server) map[string]int64 { t.Helper(); return rows(t, s, searchindex.AnyModel) }
	check := func(t *testing.T, db string) {
		t.Helper()
		c, err := memory.CheckDB(db)
		if err != nil || !c.OK() {
			t.Fatalf("database check: %+v %v", c, err)
		}
	}
	// start first finds both kinds of the fixture's rows in the copy, so a
	// case that expects none later isn't looking for the wrong ones. It holds
	// the embedding worker before its first request, as a prompt in flight does,
	// until release: Start loads the vectors before it returns, so the queue
	// is then what the start left, and nothing else.
	start := func(t *testing.T, c Config) (s *Server, session *sdk.ClientSession, release func()) {
		t.Helper()
		s, err := newServer(c, &syncBuffer{}, fastTiming)
		if err != nil {
			t.Fatal(err)
		}
		if tagged, untagged := taggedRows(t, s), untaggedRows(t, s); !maps.Equal(tagged, f.Tagged) || !maps.Equal(untagged, f.Untagged) {
			t.Fatalf("before the start: tagged queue rows %v and untagged %v, want the fixture's %v and %v", tagged, untagged, f.Tagged, f.Untagged)
		}
		s.lookups.Add(1)
		startUntilCleanup(t, context.Background(), s)
		h := httptest.NewServer(s.Handler())
		t.Cleanup(h.Close)
		return s, connect(t, h, "/mcp", writeToken), func() { s.lookups.Add(-1) }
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
		s, session, release := start(t, testConfig(t, sig))
		release()
		askBoth(t, session)
		check(t, sig.Database)
		for _, g := range s.signets {
			if r := s.indexUpkeep(context.Background(), g); r.State != serverdb.HealthOK {
				t.Fatalf("index upkeep: %+v", r)
			}
		}
		if got := taggedRows(t, s); !maps.Equal(got, f.Tagged) {
			t.Fatalf("tagged queue rows %v, want the fixture's %v kept", got, f.Tagged)
		}
		if got := untaggedRows(t, s); !maps.Equal(got, f.Untagged) {
			t.Fatalf("untagged queue rows %v, want the fixture's %v kept", got, f.Untagged)
		}
		if v := count(t, s, vectorsOf, f.ModelVersion); v != f.Vectors {
			t.Fatalf("%d gemma vectors, want %d", v, f.Vectors)
		}
		t.Logf("(a) no embedder: after the start and an index upkeep, the %d tagged queue rows, the %d untagged ones and gemma's %d vectors are all still there; memory_context and search answer; database check clean before and while serving", len(f.Tagged), len(f.Untagged), f.Vectors)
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
		s, session, release := start(t, c)
		version := c.Embedder.Version()
		if got := taggedRows(t, s); len(got) != 0 {
			t.Fatalf("after the start: tagged queue rows %v, want none", got)
		}
		requeued := rows(t, s, version)
		for id := range f.Tagged {
			if _, ok := requeued[id]; !ok {
				t.Fatalf("after the start: item %s, whose tagged row was dropped, isn't queued for Qwen3: %v", id, requeued)
			}
		}
		if got := untaggedRows(t, s); !maps.Equal(got, f.Untagged) {
			t.Fatalf("after the start: untagged queue rows %v, want the fixture's %v kept", got, f.Untagged)
		}
		// The server's own first index upkeep would prune gemma's vectors if
		// it ran once Qwen3 covers every item, so it runs before that.
		eventually(t, 2*time.Minute, "the first index upkeep", func() bool {
			var n int
			return s.upkeep.DB.Reader.QueryRow("SELECT count(*) FROM health WHERE check_name = 'search index'").Scan(&n) == nil && n > 0
		})
		release()
		want := count(t, s, items)
		eventually(t, 2*time.Minute, "Qwen3's vectors", func() bool {
			return count(t, s, vectorsOf, version) == want && count(t, s, "SELECT count(*) FROM embed_queue") == 0
		})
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
		t.Logf("(b) Qwen3: the start dropped the %d tagged queue rows, queued their items for Qwen3 and kept the %d untagged rows; Qwen3 then embedded all %d items and the queue emptied; index upkeep then pruned gemma's %d vectors; memory_context and search answer; database check clean", len(f.Tagged), len(f.Untagged), want, f.Vectors)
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
		s, session, release := start(t, c)
		// The start also queues, tagged, the items whose stored vectors it
		// refuses: the fixture's own rows are told apart by item and time.
		tagged := taggedRows(t, s)
		for id, at := range f.Tagged {
			if tagged[id] != at {
				t.Fatalf("after the start: tagged queue rows %v, want the fixture's %v kept", tagged, f.Tagged)
			}
		}
		if added, refused := len(tagged)-len(f.Tagged), count(t, s, taggedWithVector, f.ModelVersion); added != f.Vectors || refused != f.Vectors {
			t.Fatalf("after the start: %d tagged queue rows added, %d for items with a gemma vector; want one for each of the %d vectors", added, refused, f.Vectors)
		}
		if got := untaggedRows(t, s); !maps.Equal(got, f.Untagged) {
			t.Fatalf("after the start: untagged queue rows %v, want the fixture's %v kept", got, f.Untagged)
		}
		release()
		want := count(t, s, items)
		eventually(t, 2*time.Minute, "every item parked", func() bool {
			return s.unembeddableCount() == want && count(t, s, "SELECT count(*) FROM embed_queue") == 0
		})
		for _, g := range s.signets {
			if n := g.matrix.Len(); n != 0 {
				t.Fatalf("the matrix holds %d vectors", n)
			}
			for _, kind := range []map[string]int64{f.Tagged, f.Untagged} {
				for id := range kind {
					if _, ok := s.unembeddable.Load(g.config.Slug + "\x00" + id); !ok {
						t.Fatalf("item %s wasn't refused", id)
					}
				}
			}
		}
		if v := count(t, s, vectorsOf, f.ModelVersion); v != f.Vectors {
			t.Fatalf("%d gemma vectors stored, want the fixture's %d and none for a queued item", v, f.Vectors)
		}
		askBoth(t, session)
		check(t, sig.Database)
		t.Logf("(c) gemma's embedder left in: the start kept the %d tagged queue rows and the %d untagged ones, and queued the items of gemma's %d stored vectors, tagged; the worker then took every row, all %d items were refused, and no vector was added or loaded; memory_context and search answer; database check clean", len(f.Tagged), len(f.Untagged), f.Vectors, want)
	})
}
