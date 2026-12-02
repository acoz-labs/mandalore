package server

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// TestReadLatencyTable measures memory_context on a copy of a large
// synthetic signet, keyword-only and hybrid with the test suite's fake
// embedding endpoint, for #301's before-and-after table. It runs only when
// MANDALORE_READ_LATENCY names the signet.db (and MANDALORE_READ_SIGNET its
// signet ID).
func TestReadLatencyTable(t *testing.T) {
	src := os.Getenv("MANDALORE_READ_LATENCY")
	if src == "" {
		t.Skip("set MANDALORE_READ_LATENCY to a synthetic signet.db")
	}
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"keyword", "hybrid"} {
		path := filepath.Join(t.TempDir(), "signet.db")
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		sig := testfixture.ServerSignet{Database: path, SignetID: os.Getenv("MANDALORE_READ_SIGNET"), DeviceID: "device-laptop"}
		c := testConfig(t, sig)
		if mode == "hybrid" {
			f := newFakeEndpoint(t)
			c = embedConfig(t, f, "synthetic-v1", sig)
		}
		s, h, _ := startServer(t, c)
		if mode == "hybrid" {
			eventually(t, 10*time.Minute, "vectors", func() bool { _, q := vectorCount(t, s, "synthetic-v1"); v, _ := vectorCount(t, s, "synthetic-v1"); return q == 0 && v > 0 })
		}
		session := connect(t, h, "/mcp", writeToken)
		prompt := func(i int) time.Duration {
			start := time.Now()
			_, text := call(t, session, "memory_context", map[string]any{"event": "prompt", "shape": "text", "prompt": fmt.Sprintf("Synthetic fact %d about topic %d", i*37, i%97)})
			d := time.Since(start)
			if strings.Contains(text, "input.invalid") {
				t.Fatal(text)
			}
			return d
		}
		cold := prompt(0)
		var warm, afterWrite []time.Duration
		for i := 1; i <= 30; i++ {
			warm = append(warm, prompt(i))
		}
		for i := 0; i < 15; i++ {
			okResult(t, session, "memory_save", saveArgs(fmt.Sprintf("latency-request-%06d", i), fmt.Sprintf("Synthetic latency decision %d", i)))
			afterWrite = append(afterWrite, prompt(100+i))
		}
		p := func(d []time.Duration, q int) time.Duration {
			slices.Sort(d)
			return d[(len(d)*q+99)/100-1]
		}
		t.Logf("| %s | %.0f ms | %.0f ms | %.0f ms | %.0f ms |", mode, ms(cold), ms(p(warm, 50)), ms(p(warm, 95)), ms(p(afterWrite, 95)))
	}
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
