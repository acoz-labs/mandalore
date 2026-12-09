package server

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// boardTextBound is how long an edited board's text may take to become
// searchable (#425, acceptance 7).
const boardTextBound = 100 * time.Second

// TestBoardTextSearchLatency measures how long an edit's board text takes
// to be found by search, on a server with production timing: the real
// one-minute upkeep tick, the 30 s settle and the wall clock. Ten edits,
// one on each of ten boards, land at ten points spread across the tick
// (0 s, 6 s, … 54 s after it); after each, search is polled every second.
// Each must be found within boardTextBound. It takes about 15 minutes, so
// it runs only with MANDALORE_BOARD_TEXT_TIMING=1 and -timeout 40m; it
// prints every latency and the load average before and after.
func TestBoardTextSearchLatency(t *testing.T) {
	if os.Getenv("MANDALORE_BOARD_TEXT_TIMING") == "" {
		t.Skip("set MANDALORE_BOARD_TEXT_TIMING=1 (and -timeout 40m) to measure board text latency")
	}
	words := []string{"marigold", "quokka", "zephyr", "basalt", "juniper", "cobalt", "fennel", "tundra", "sorrel", "walnut"}
	names := make([]string, len(words))
	for i := range words {
		names[i] = fmt.Sprintf("timing-%02d", i)
	}
	sig := testfixture.NewServerSignet(t, "boardtexttiming")
	nameBounties(t, sig, names...)
	s, err := newServer(testConfig(t, sig), &syncBuffer{}, defaultTiming)
	if err != nil {
		t.Fatal(err)
	}
	startUntilCleanup(t, context.Background(), s)
	// The scheduler's first tick is a minute after Start.
	started := time.Now()
	h := httptest.NewServer(s.Handler())
	t.Cleanup(h.Close)
	session := connect(t, h, "/mcp", writeToken)
	blocks := make([]string, len(words))
	pucks := make([]string, len(words))
	for i := range words {
		r := okResult(t, session, "puck_save", map[string]any{"request_id": fmt.Sprintf("timing-create-%04d", i), "puck": map[string]any{
			"scope": map[string]any{"kind": "project", "id": names[i]}, "title": "Timing " + names[i],
			"blocks": []any{map[string]any{"type": "board", "elements": []any{
				map[string]any{"id": "t", "type": "text", "x": 0, "y": 0, "text": "placeholder", "originalText": "placeholder"}}}}}})
		pucks[i], blocks[i] = r["puck_id"].(string), r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	}
	t.Logf("load average at start: %s", loadAverage())
	var latencies []time.Duration
	for i, word := range words {
		// Wait for the edit's point in the tick: i × 6 s after a tick.
		phase := time.Duration(i) * 6 * time.Second
		since := time.Since(started) % time.Minute
		wait := (phase - since + time.Minute) % time.Minute
		time.Sleep(wait)
		get := okResult(t, session, "get", map[string]any{"id": blocks[i]})["block"].(map[string]any)
		okResult(t, session, "puck_save", map[string]any{"request_id": fmt.Sprintf("timing-edit-%04d", i), "puck": map[string]any{"puck_id": pucks[i],
			"blocks": []any{map[string]any{"block_id": blocks[i], "base_seq": get["seq"], "partial": true, "elements": []any{
				map[string]any{"id": "t", "type": "text", "x": 0, "y": 0, "text": "the " + word + " note", "originalText": "the " + word + " note"}}}}}})
		saved := time.Now()
		var found time.Duration
		for found == 0 && time.Since(saved) < boardTextBound+30*time.Second {
			time.Sleep(time.Second)
			r := okResult(t, session, "search", map[string]any{"query": word, "in": []any{"puck"}})
			if hits, _ := r["pucks"].([]any); len(hits) > 0 {
				found = time.Since(saved)
			}
		}
		latencies = append(latencies, found)
		at := (time.Since(started) - time.Since(saved)) % time.Minute
		if found == 0 {
			t.Errorf("edit %d (%s, %.1f s after a tick): not found within %s", i, word, at.Seconds(), boardTextBound+30*time.Second)
			continue
		}
		t.Logf("edit %d (%s, %.1f s after a tick): found after %.1f s", i, word, at.Seconds(), found.Seconds())
		if found > boardTextBound {
			t.Errorf("edit %d took %.1f s; the bound is %s", i, found.Seconds(), boardTextBound)
		}
	}
	var most time.Duration
	parts := []string{}
	for _, l := range latencies {
		most = max(most, l)
		parts = append(parts, fmt.Sprintf("%.1f", l.Seconds()))
	}
	t.Logf("latencies (s): %s; longest %.1f s; load average at end: %s", strings.Join(parts, ", "), most.Seconds(), loadAverage())
}
