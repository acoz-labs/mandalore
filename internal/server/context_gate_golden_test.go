package server

// The meaning gate's answers on the public prompts #264's pass doesn't
// reach, for the comparison with 5973e129 (#478 code round 2, acceptance
// 2): running the #264 pass on the gate path changes only the answers to
// bare either-or prompts. bin/context-golden-gate copies this file,
// unchanged, into a 5973e129 worktree and runs TestRecordGateGolden there,
// so it uses only code 5973e129 has.

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// goldenGate is the gate path's answers at 5973e129, before the #264 pass
// joined it.
const goldenGate = "testdata/context-gate-from-5973e129.golden"

// reachesEitherOr reports whether #264's pass runs for prompt: whether
// the prompt or any of its question clauses is a lowercase bare either-or
// question (recallPrompt's condition).
func reachesEitherOr(prompt string) bool {
	for _, q := range append([]string{prompt}, questionClauses(prompt)...) {
		if significant(q) != "" && eitherOrLeads(q) != nil {
			return true
		}
	}
	return false
}

// goldenGateMatrix is a fixed stand-in for embeddinggemma's scores of one
// prompt: each record's score is read from the SHA-256 of the prompt and
// its summary and body, spread over 0 to 0.70 so that every bar and
// addition is crossed somewhere, and about one record in ten has no
// vector (ruling 6). It's a pure function of the signet's text, so
// 5973e129 and this tree score alike.
func goldenGateMatrix(t *testing.T, m *memory.Service, prompt string) (*embedder.Matrix, []float32) {
	t.Helper()
	records, err := m.RecallableRecordsAll()
	if err != nil {
		t.Fatal(err)
	}
	matrix := embedder.NewMatrix(4)
	for id, r := range records {
		h := sha256.Sum256([]byte(prompt + "\x00" + r.Summary + "\x00" + r.Body))
		if h[0] < 26 {
			continue // no vector
		}
		s := float32(binary.BigEndian.Uint16(h[1:3])) / 65535 * 0.70
		matrix.Set(id+"#0", searchindex.ContentSHA256(searchindex.EmbedText(r.Summary, r.Body, sql.NullString{})), "", []float32{s, float32(math.Sqrt(float64(1 - s*s))), 0, 0})
	}
	return matrix, []float32{1, 0, 0, 0}
}

// gatePublicAnswers runs, through the meaning gate's path, every prompt of
// context-eval.json that #264's pass doesn't reach (both splits, every
// wrapper), then its scripted session's such prompts in one session, and
// returns one line per answer: its question ID and the SHA-256 of the text,
// minted IDs and times normalised as for the 4.0.2 goldens.
func gatePublicAnswers(t *testing.T) []string {
	t.Helper()
	m, _ := testfixture.LoadEvaluation(t, "testdata/context-eval.json")
	m.CacheReads()
	set, err := evaluation.Load("testdata/context-eval.json")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	seen := map[string]string{}
	one := func(id, prompt string, session *contextSession) {
		if reachesEitherOr(prompt) {
			return
		}
		matrix, query := goldenGateMatrix(t, m, prompt)
		in := ContextInput{Event: "prompt", Prompt: prompt, meaning: &meaningPrompt{query: query, matrix: matrix}}
		r, err := memoryContextGated(m, in, session, nil, defaultGate)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		session.delivered(r)
		sum := sha256.Sum256([]byte(normalise(r.text, seen)))
		out = append(out, id+" "+hex.EncodeToString(sum[:]))
	}
	for _, q := range evaluation.Questions(&set, true) {
		one(q.ID, q.Prompt, nil)
	}
	session := &contextSession{injected: map[string]bool{}}
	for i, p := range set.Session {
		one(fmt.Sprintf("in-session/%d", i), p, session)
	}
	return out
}

// TestRecordGateGolden writes goldenGate from the code it runs in:
// bin/context-golden-gate runs it at 5973e129.
func TestRecordGateGolden(t *testing.T) {
	if os.Getenv("MANDALORE_RECORD_GATE_GOLDEN") == "" {
		t.Skip("bin/context-golden-gate sets MANDALORE_RECORD_GATE_GOLDEN")
	}
	lines := gatePublicAnswers(t)
	if err := os.WriteFile(goldenGate, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}
