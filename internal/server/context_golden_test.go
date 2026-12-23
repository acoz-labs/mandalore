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
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// Golden files, one per configuration: no embedder, and an embedder up,
// whose ranking is goldenRanking, both in-process; and a started server
// answering over MCP, with no embedder and with the fake llama-server as
// Qwen3 (the server and embedder paths the in-process goldens skip).
const (
	goldenContextNone   = "testdata/context-from-4.0.2-none.golden"
	goldenContextRanks  = "testdata/context-from-4.0.2-ranked.golden"
	goldenServerNone    = "testdata/context-from-4.0.2-server-none.golden"
	goldenServerFakeEmb = "testdata/context-from-4.0.2-server-qwen.golden"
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
	for _, p := range saveProbes(t, m) {
		one(p[0], p[1], nil)
	}
	return out
}

// saveProbes saves the either-or probes' records into m and returns the
// probe prompts, [ID, prompt], each lowercase and capitalised.
func saveProbes(t *testing.T, m *memory.Service) [][2]string {
	t.Helper()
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
	var out [][2]string
	for i, lower := range slices.Concat(probes.SummaryCollision, probes.NoRecord, probes.BothKnown) {
		words := strings.Fields(lower)
		for j, w := range words {
			if w != "or" && w != "vs" {
				words[j] = strings.ToUpper(w[:1]) + w[1:]
			}
		}
		out = append(out, [2]string{fmt.Sprintf("either-or-probes/%d/lower", i), lower})
		out = append(out, [2]string{fmt.Sprintf("either-or-probes/%d/capital", i), strings.Join(words, " ")})
	}
	return out
}

// serverContextAnswers asks a started server, over MCP, every public
// prompt in a fresh session, whose first prompt carries the session-start
// block and then the prompt's own answer; every tenth prompt also in a
// session that has had its session-start answer; then the scripted session
// in one session. The probe records are saved before
// the server starts. With embed, the server supervises the fake
// llama-server (Qwen3's settings) and every vector is filled first. Each
// line is an ID and the SHA-256 of the normalised answer.
func serverContextAnswers(t *testing.T, embed bool) []string {
	t.Helper()
	set, err := evaluation.Load("testdata/context-eval.json")
	if err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(t.TempDir(), "signet.db")
	m, err := evaluation.Build(&set, db)
	if err != nil {
		t.Fatal(err)
	}
	var prompts [][2]string
	for _, q := range evaluation.Questions(&set, true) {
		prompts = append(prompts, [2]string{q.ID, q.Prompt})
	}
	prompts = append(prompts, saveProbes(t, m)...)
	m.Close()
	// The answers wait for the server, not the prompt deadline: a run under
	// load must not drop one.
	old := contextDeadline
	contextDeadline = time.Minute
	t.Cleanup(func() { contextDeadline = old })
	c := testConfig(t, testfixture.ServerSignet{Database: db, SignetID: evaluation.SignetID, DeviceID: evaluation.Author.DeviceID})
	if embed {
		dir := embedtest.ShortDir(t)
		model := filepath.Join(dir, "Synthetic-Embedding-Q8_0.gguf")
		os.WriteFile(model, []byte("synthetic model bytes"), 0o600)
		sum := sha256.Sum256([]byte("synthetic model bytes"))
		c.StateDir = filepath.Join(dir, "state")
		os.MkdirAll(c.StateDir, 0o700)
		c.Embedder = &embedder.Config{Binary: embedtest.Binary(t, dir, nil), Model: model, ModelSHA256: hex.EncodeToString(sum[:])}
	}
	s, h, _ := startServer(t, c)
	if embed {
		version := c.Embedder.Version()
		eventually(t, 5*time.Minute, "every vector", func() bool { v, q := vectorCount(t, s, version); return v > 0 && q == 0 })
	}
	session := connect(t, h, "/mcp", writeToken)
	seen := map[string]string{}
	var out []string
	ask := func(id, sid, prompt string) {
		_, text := call(t, session, "memory_context", map[string]any{"event": "prompt", "prompt": prompt, "shape": "text", "session": sid})
		sum := sha256.Sum256([]byte(normalise(text, seen)))
		out = append(out, id+" "+hex.EncodeToString(sum[:]))
	}
	for i, p := range prompts {
		if i%10 == 0 {
			started := fmt.Sprintf("golden-started-%d", i)
			call(t, session, "memory_context", map[string]any{"event": "session-start", "shape": "text", "session": started})
			ask(p[0]+"/started", started, p[1])
		}
		ask(p[0]+"/fresh", fmt.Sprintf("golden-fresh-%d", i), p[1])
	}
	call(t, session, "memory_context", map[string]any{"event": "session-start", "shape": "text", "session": "golden-sequence"})
	for i, p := range set.Session {
		ask(fmt.Sprintf("in-session/%d", i), "golden-sequence", p)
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
	write := func(file string, lines []string) {
		if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for file, ranked := range map[string]bool{goldenContextNone: false, goldenContextRanks: true} {
		write(file, publicContextAnswers(t, v402Answers(ranked)))
	}
	for file, embed := range map[string]bool{goldenServerNone: false, goldenServerFakeEmb: true} {
		write(file, serverContextAnswers(t, embed))
	}
}
