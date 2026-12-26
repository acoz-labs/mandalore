package embedder

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestRealModelSmoke runs the real llama-server and model from
// bin/fetch-embedder. It is opt-in and never part of bin/ci:
//
//	MANDALORE_EMBEDDER_BINARY=… MANDALORE_EMBEDDER_MODEL=… MANDALORE_EMBEDDER_SHA256=… \
//	  go test -count=1 -run TestRealModelSmoke -v ./internal/embedder
func TestRealModelSmoke(t *testing.T) {
	bin, model, sum := os.Getenv("MANDALORE_EMBEDDER_BINARY"), os.Getenv("MANDALORE_EMBEDDER_MODEL"), os.Getenv("MANDALORE_EMBEDDER_SHA256")
	if bin == "" || model == "" || sum == "" {
		t.Skip("opt-in: set MANDALORE_EMBEDDER_BINARY, MANDALORE_EMBEDDER_MODEL and MANDALORE_EMBEDDER_SHA256 (bin/fetch-embedder prints them)")
	}
	dir := shortDir(t)
	start := time.Now()
	s, err := NewSupervisor(&Config{Binary: bin, Model: model, ModelSHA256: sum}, filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(dir, "state"), 0700)
	s.Logf = t.Logf
	s.Start()
	defer s.Stop()
	deadline := time.Now().Add(2 * time.Minute)
	for !s.Status().Up {
		if time.Now().After(deadline) || s.Status().Refused {
			t.Fatalf("not up: %+v", s.Status())
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("up in %s (hash check, start, model load), version %s", time.Since(start).Round(time.Millisecond), s.Version())
	c := s.Client()
	docs := []string{
		"Garden beds\nThe vegetable garden uses raised cedar beds, 1.2 m wide.",
		"Kettle\nThe kettle is descaled monthly with citric acid.",
		"Release freeze\nCode freeze starts November 14; only release blockers merge after it.",
		"Mail archive\nMail older than two years moves to the Archive folder each January.",
	}
	t0 := time.Now()
	var vecs [][]float32
	for i := 0; i < len(docs); i += BatchSize {
		v, err := c.Embed(context.Background(), docs[i:min(i+BatchSize, len(docs))])
		if err != nil {
			t.Fatal(err)
		}
		vecs = append(vecs, v...)
	}
	t.Logf("embedded %d documents in %s", len(docs), time.Since(t0).Round(time.Millisecond))
	m := NewMatrix(c.Model().Dimensions)
	for i, v := range vecs {
		m.Set(docs[i][:4], "", "", v)
	}
	for q, want := range map[string]string{
		"What do we build the vegetable beds out of?":     "Gard",
		"When can we stop merging features this quarter?": "Rele",
		"How old does email get before it's archived?":    "Mail",
	} {
		t1 := time.Now()
		qv, err := c.Query(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		hits := m.Search(qv, 2, nil)
		t.Logf("%q → %s (%.3f), then %s (%.3f); query embedded in %s", q, hits[0].ItemID, hits[0].Score, hits[1].ItemID, hits[1].Score, time.Since(t1).Round(time.Millisecond))
		if hits[0].ItemID != want {
			t.Errorf("%q ranked %s first, want %s", q, hits[0].ItemID, want)
		}
	}
	pid := s.PID()
	s.Stop()
	if processAlive(pid) {
		t.Errorf("llama-server %d outlived Stop", pid)
	}
}
