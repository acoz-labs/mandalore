package server

// The public sets' memory_context answers, for the byte-identity goldens
// recorded from v4.0.2 (#478 acceptance 3). bin/context-golden-4.0.2
// copies this file, unchanged, into a v4.0.2 worktree and runs
// TestRecordContextGolden there, so it uses only code v4.0.2 has.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// Golden files, one per configuration: no embedder, and an embedder up,
// whose ranking is goldenRanking.
const (
	goldenContextNone  = "testdata/context-from-4.0.2-none.golden"
	goldenContextRanks = "testdata/context-from-4.0.2-ranked.golden"
)

// contextAnswerFunc answers one memory_context input in a session (nil for
// none), as a build's per-prompt path does.
type contextAnswerFunc func(m *memory.Service, in ContextInput, session *contextSession) (contextResult, error)

// goldenRanking stands in for meaning search's ranking: every recallable
// record, ordered by the SHA-256 of the prompt and the record's summary and
// body (not its ID, which can be minted at load). It is a pure function, so
// v4.0.2 and this tree rank alike for the same signet.
func goldenRanking(m *memory.Service) func(prompt string) []string {
	return func(prompt string) []string {
		records, err := m.RecallableRecordsAll()
		if err != nil {
			return nil
		}
		ids := make([]string, 0, len(records))
		keys := map[string]string{}
		for id, r := range records {
			ids = append(ids, id)
			s := sha256.Sum256([]byte(prompt + "\x00" + r.Summary + "\x00" + r.Body))
			keys[id] = hex.EncodeToString(s[:])
		}
		sort.Slice(ids, func(i, j int) bool {
			if keys[ids[i]] != keys[ids[j]] {
				return keys[ids[i]] < keys[ids[j]]
			}
			return ids[i] < ids[j]
		})
		return ids[:min(len(ids), 50)]
	}
}

// publicContextAnswers runs every prompt of the public sets through answer
// and returns one line per answer: its question ID and the SHA-256 of the
// text. The sets are every question of context-eval.json (both splits,
// every wrapper), its scripted session in one session, then the either-or
// probes (each prompt lowercase and capitalised) after their records are
// saved.
func publicContextAnswers(t *testing.T, answer func(m *memory.Service) contextAnswerFunc) []string {
	t.Helper()
	m, _ := testfixture.LoadEvaluation(t, "testdata/context-eval.json")
	m.CacheReads()
	set, err := evaluation.Load("testdata/context-eval.json")
	if err != nil {
		t.Fatal(err)
	}
	run := answer(m)
	var out []string
	// The signet's ID and the probe records' IDs are minted at load, so
	// each minted ID becomes a placeholder by its first appearance in the
	// run (unchanged_test.go's normalise), and times become <time>.
	seen := map[string]string{}
	one := func(id, prompt string, session *contextSession) {
		r, err := run(m, ContextInput{Event: "prompt", Prompt: prompt}, session)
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
	var probes struct {
		Records          []memory.Write
		SummaryCollision []string `json:"summary_collision"`
		NoRecord         []string `json:"no_record"`
		BothKnown        []string `json:"both_known"`
	}
	data, err := os.ReadFile("testdata/either-or-probes.json")
	if err == nil {
		err = json.Unmarshal(data, &probes)
	}
	if err != nil {
		t.Fatal(err)
	}
	// IDs are ULIDs, random within a millisecond, and ties rank by ID, so
	// each probe record is saved in a millisecond of its own: the records'
	// order is then the same in every run.
	for _, w := range probes.Records {
		w.Basis, w.Reason = "observation", "Synthetic either-or probe"
		before := time.Now().UnixMilli()
		if _, err := m.Remember(w); err != nil {
			t.Fatal(err)
		}
		for time.Now().UnixMilli() <= before+1 {
			time.Sleep(time.Millisecond)
		}
	}
	for i, lower := range slices.Concat(probes.SummaryCollision, probes.NoRecord, probes.BothKnown) {
		words := strings.Fields(lower)
		for j, w := range words {
			if w != "or" && w != "vs" {
				words[j] = strings.ToUpper(w[:1]) + w[1:]
			}
		}
		one(fmt.Sprintf("either-or-probes/%d/lower", i), lower, nil)
		one(fmt.Sprintf("either-or-probes/%d/capital", i), strings.Join(words, " "), nil)
	}
	return out
}

// v402Answers is v4.0.2's per-prompt path: no embedder when ranked is
// false, goldenRanking's meaning ranking otherwise.
func v402Answers(ranked bool) func(m *memory.Service) contextAnswerFunc {
	return func(m *memory.Service) contextAnswerFunc {
		var rank func(string) []string
		if ranked {
			rank = goldenRanking(m)
		}
		return func(m *memory.Service, in ContextInput, session *contextSession) (contextResult, error) {
			return memoryContextRanked(m, in, session, rank)
		}
	}
}

// TestRecordContextGolden writes the goldens from the code it runs in:
// bin/context-golden-4.0.2 runs it at v4.0.2.
func TestRecordContextGolden(t *testing.T) {
	if os.Getenv("MANDALORE_RECORD_CONTEXT_GOLDEN") == "" {
		t.Skip("bin/context-golden-4.0.2 sets MANDALORE_RECORD_CONTEXT_GOLDEN")
	}
	for file, ranked := range map[string]bool{goldenContextNone: false, goldenContextRanks: true} {
		lines := publicContextAnswers(t, v402Answers(ranked))
		if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
