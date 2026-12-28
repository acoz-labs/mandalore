package server

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// promptMargin is what a prompt's answer may take over its deadline, end to
// end, on a plain build.
const promptMargin = 500 * time.Millisecond

// A prompt sent over HTTP answers empty within its deadline and
// promptMargin, however long another call holds the signet's lock, a
// client's first request included (#483). The lock is held until the
// answers are in; only a failing run reaches the fail-safe. This test uses
// only code ba2254d9 has, so copying the file there shows it failing.
func TestServedPromptAnswersWhileTheLockIsHeld(t *testing.T) {
	plainBuildOnly(t)
	sig := testfixture.NewServerSignet(t, "held")
	s, h, _ := startServer(t, testConfig(t, sig))
	g := s.signets["/mcp"]
	prompt := map[string]any{"event": "prompt", "prompt": "Where are the cedar beds?"}
	g.mu.Lock()
	var freed atomic.Bool
	free := func() {
		if !freed.Swap(true) {
			g.mu.Unlock()
		}
	}
	defer free()
	defer time.AfterFunc(5*time.Second, free).Stop()
	for i, x := range []struct{ token, protocol string }{
		{writeToken, "2025-11-25"}, {writeToken, "2025-11-25"}, {writeToken, "2025-11-25"}, {readToken, "2026-07-28"},
	} {
		start := time.Now()
		text := rawCallAs(t, h, x.token, "memory_context", prompt, map[string][]string{protocolVersionHeader: {x.protocol}})
		took := time.Since(start)
		if freed.Load() {
			t.Fatalf("prompt %d (%s) didn't answer while the signet's lock was held: it took %v", i+1, x.protocol, took)
		}
		if text != "" || took < contextDeadline || took > contextDeadline+promptMargin {
			t.Fatalf("prompt %d (%s) answered %q after %v; want nothing, within %v of the %v deadline", i+1, x.protocol, text, took, promptMargin, contextDeadline)
		}
		t.Logf("prompt %d (%s): %v", i+1, x.protocol, took)
	}
}
