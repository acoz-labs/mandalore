package server

import (
	"os"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// Acceptance 3 (#478): with the meaning gate off, every public-set answer is
// byte for byte v4.0.2's, with no embedder and with an embedder's ranking,
// in-process and through a started server.
// The goldens come from v4.0.2's own code (bin/context-golden-4.0.2).
func TestContextUnchangedFrom402(t *testing.T) {
	plainBuildOnly(t)
	for _, c := range []struct {
		name, golden string
		answer       func(m *memory.Service) contextAnswerFunc
	}{
		{"no embedder", goldenContextNone, v402Answers(false)},
		{"ranked", goldenContextRanks, v402Answers(true)},
	} {
		t.Run(c.name, func(t *testing.T) { compareContextGolden(t, c.golden, publicContextAnswers(t, c.answer)) })
	}
}

// The same through a started server over MCP, in fresh and started
// sessions, with no embedder and with the fake as Qwen3: what the server
// and the embedder client add (a query instruction, the request's shape,
// the session-start block) is pinned too. Plain build only, in a bin/ci
// step of its own: about 5,500 calls take minutes, longer under the race
// detector, and the race steps' other server tests run the same paths.
func TestContextServerUnchangedFrom402(t *testing.T) {
	plainBuildOnly(t)
	t.Run("no embedder", func(t *testing.T) { compareContextGolden(t, goldenServerNone, serverContextAnswers(t, false)) })
	t.Run("Qwen3", func(t *testing.T) { compareContextGolden(t, goldenServerFakeEmb, serverContextAnswers(t, true)) })
}

// compareContextGolden fails on every answer whose hash differs from the
// golden's, or a question the golden lacks or has beyond these.
func compareContextGolden(t *testing.T, golden string, got []string) {
	t.Helper()
	raw, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(want) != len(got) {
		t.Errorf("%d answers, the golden has %d", len(got), len(want))
	}
	bad := 0
	for i := range min(len(want), len(got)) {
		if want[i] != got[i] {
			if bad++; bad <= 20 {
				t.Errorf("answer differs from v4.0.2's: got %q, want %q", got[i], want[i])
			}
		}
	}
	if bad > 20 {
		t.Errorf("%d answers differ in all", bad)
	}
}
