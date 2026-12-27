package server

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// TestPromptLatencyAtTheLimit is #476's latency check: on a synthetic
// signet of 1,000 records, prompts at the 2,048-byte limit, timed end to
// end through a started server's MCP memory_context (keyword-only, no
// embedder), with the in-process figure beside it. Opt-in
// (MANDALORE_CONTEXT_TIMING=1) and never in bin/ci: run it alone on an idle
// machine. It uses only code ba2254d9 has (with
// context_speed_golden_test.go's word generator), so main can be timed the
// same way.
func TestPromptLatencyAtTheLimit(t *testing.T) {
	if os.Getenv("MANDALORE_CONTEXT_TIMING") == "" {
		t.Skip("set MANDALORE_CONTEXT_TIMING=1 to time prompts at the 2,048-byte limit")
	}
	db := filepath.Join(t.TempDir(), "signet.db")
	m, err := evaluation.Build(timingSet(t, 1000), db)
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(476, 20))
	prompts := make([]string, 60)
	terms := make([]int, len(prompts))
	for i := range prompts {
		p := speedText(r, 400, true)
		for len(p) < contextMaxPromptBytes {
			p += " " + speedText(r, 40, true)
		}
		p = p[:contextMaxPromptBytes]
		for !utf8.ValidString(p) {
			p = p[:len(p)-1]
		}
		prompts[i] = p
		terms[i] = len(strings.Fields(significant(p)))
	}
	slices.Sort(terms)
	report := func(what string, samples []time.Duration) time.Duration {
		slices.Sort(samples)
		p95 := samples[(len(samples)*95+99)/100-1]
		t.Logf("%s: p50 %s, p95 %s, max %s over %d prompts of %d bytes (median %d terms kept)", what, samples[len(samples)/2], p95, samples[len(samples)-1], len(samples), contextMaxPromptBytes, terms[len(terms)/2])
		return p95
	}

	m.CacheReads()
	for _, p := range prompts[:3] {
		contextFor(t, m, "prompt", p) // warm the read cache
	}
	var direct []time.Duration
	for _, p := range prompts {
		start := time.Now()
		contextFor(t, m, "prompt", p)
		direct = append(direct, time.Since(start))
	}
	report("in-process", direct)
	m.Close()

	// The deadline is raised so a slow lookup is timed, not cut off.
	old := contextDeadline
	contextDeadline = time.Minute
	t.Cleanup(func() { contextDeadline = old })
	_, h, _ := startServer(t, testConfig(t, testfixture.ServerSignet{Database: db, SignetID: evaluation.SignetID, DeviceID: evaluation.Author.DeviceID}))
	session := connect(t, h, "/mcp", writeToken)
	call(t, session, "memory_context", map[string]any{"event": "session-start", "shape": "text", "session": "timing-session"})
	ask := func(p string) time.Duration {
		start := time.Now()
		call(t, session, "memory_context", map[string]any{"event": "prompt", "prompt": p, "session": "timing-session"})
		return time.Since(start)
	}
	for _, p := range prompts[:3] {
		ask(p)
	}
	var served []time.Duration
	for _, p := range prompts {
		served = append(served, ask(p))
	}
	if p95 := report("through a started server", served); p95 >= 100*time.Millisecond {
		t.Errorf("p95 %s at the 2,048-byte limit; #476 asks for under 100 ms", p95)
	}
}

// timingSet is n generated records in the speed corpus's words, with
// decision and preference families on one subject among them.
func timingSet(t *testing.T, n int) *evaluation.Set {
	t.Helper()
	r := rand.New(rand.NewPCG(476, 21))
	kinds := []string{"fact", "decision", "preference", "procedure", "project-state", "entity"}
	var records []map[string]any
	for i := range n {
		kind := kinds[r.IntN(len(kinds))]
		summary := speedText(r, 2+r.IntN(7), false)
		scope := map[string]string{"kind": "project", "id": fmt.Sprintf("project-%02d", r.IntN(10))}
		if i%10 == 1 {
			// The previous record's subject, inflected: a same-subject pair.
			prev := records[i-1]
			kind, summary, scope = prev["kind"].(string), prev["summary"].(string)+"s", prev["scope"].(map[string]string)
		}
		records = append(records, map[string]any{
			"record": fmt.Sprintf("record-timing-%05d", i), "kind": kind, "scope": scope,
			"summary": summary, "body": speedText(r, 20+r.IntN(100), false),
			"recorded_at": fmt.Sprintf("2026-%02d-%02dT%02d:%02d:00Z", 1+i/700%12, 1+i/25%28, i%24, i%60),
		})
	}
	var set evaluation.Set
	data, err := json.Marshal(map[string]any{"records": records})
	if err == nil {
		err = json.Unmarshal(data, &set)
	}
	if err != nil {
		t.Fatal(err)
	}
	return &set
}
