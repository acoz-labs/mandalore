package server

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/adoption"
	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// gateMatrix is a matrix for m's record pieces, each at the score its
// summary's first match in scores gives (others 0.10), against the query
// vector it returns.
func gateMatrix(t *testing.T, m *memory.Service, scores map[string]float32) (*embedder.Matrix, []float32) {
	t.Helper()
	store, err := m.Store()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := store.DB().Reader().Query("SELECT item_id, summary, body, label, COALESCE(scope, '') FROM search_items WHERE class = ?", searchindex.ClassRecord)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	matrix := embedder.NewMatrix(4)
	for rows.Next() {
		var id, summary, body, scope string
		var label sql.NullString
		if err := rows.Scan(&id, &summary, &body, &label, &scope); err != nil {
			t.Fatal(err)
		}
		s := float32(0.10)
		for prefix, v := range scores {
			if strings.HasPrefix(summary, prefix) {
				s = v
			}
		}
		matrix.Set(id, searchindex.ContentSHA256(searchindex.EmbedText(summary, body, label)), scope, []float32{s, float32(math.Sqrt(float64(1 - s*s))), 0, 0})
	}
	return matrix, []float32{1, 0, 0, 0}
}

// linesWith is text's lines that contain marker, in order.
func linesWith(text, marker string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, marker) {
			out = append(out, line)
		}
	}
	return out
}

// The gate path keeps 4.0.2's conflict lines, with their reserved room, and
// its adopted lines: at every budget they equal the gate-off answer's, and
// the answer stays within the budget (#478 ruling 7; plan R30).
func TestConflictsAndAdoptedUnchanged(t *testing.T) {
	t.Run("conflict lines", func(t *testing.T) {
		var record string
		long := strings.Repeat(" Retention notes cover snapshots, pruning and the offsite copy.", 20)
		m := migratedService(t, func(m *memory.Service) {
			writes := []memory.Write{
				{Kind: "decision", Summary: "Kopia retention", Body: "Keep 14 daily snapshots."},
				{Kind: "fact", Summary: "Kopia retention schedule", Body: "Kopia retention runs nightly." + long},
				{Kind: "fact", Summary: "Kopia retention offsite", Body: "Kopia retention copies offsite weekly." + long},
			}
			for i := range 30 {
				writes = append(writes, memory.Write{Kind: "project-state", Summary: fmt.Sprintf("Session notes %d", i), Body: "Checked the garden, the shed and the kitchen lights again this year."})
			}
			record = rememberAll(t, m, writes...)[0]
			h, err := m.HistoryPage(record, 0, 50)
			if err != nil {
				t.Fatal(err)
			}
			r, err := m.Remember(memory.Write{Kind: "decision", RecordID: record, Supersedes: []string{h.Items[0].ID}, Summary: "Kopia retention", Body: "Keep 7 daily snapshots.", Basis: "user-direction", Reason: "Synthetic fork"})
			if err != nil {
				t.Fatal(err)
			}
			writeFork(t, m.Root(), r, "Keep 30 daily snapshots.")
		})
		matrix, q := gateMatrix(t, m, map[string]float32{"Kopia retention schedule": 0.40, "Kopia retention offsite": 0.40, "Session notes 1": 0.60})
		prompt := "What is the kopia retention?"
		marker := "- Conflict: " + record
		checked := 0
		for budget := contextMinBytes; budget <= contextMaxBytes; budget += 128 {
			b := budget
			off, err := memoryContext(m, ContextInput{Event: "prompt", Prompt: prompt, BudgetBytes: &b}, nil)
			if err != nil {
				t.Fatal(err)
			}
			on, err := memoryContext(m, ContextInput{Event: "prompt", Prompt: prompt, BudgetBytes: &b, meaning: &meaningPrompt{query: q, matrix: matrix}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			want, got := linesWith(off.text, "- Conflict:"), linesWith(on.text, "- Conflict:")
			if strings.Join(got, "\n") != strings.Join(want, "\n") || len(on.text) > budget {
				t.Fatalf("budget %d: gate on gave conflict lines %q in %d bytes, gate off %q:\n%s", budget, got, len(on.text), want, on.text)
			}
			if len(want) > 0 && strings.HasPrefix(want[0], marker) {
				checked++
			}
		}
		if checked == 0 {
			t.Fatal("setup: no budget gave the conflict line")
		}
	})
	t.Run("adopted lines", func(t *testing.T) {
		e := startAdopted(t)
		g := e.s.signets["/mcp"]
		on := true
		if _, err := AdoptRepin(e.c, "", "pushed", AdoptRepinInput{InContext: &on}); err != nil {
			t.Fatal(err)
		}
		var items []adoption.Item
		for i := range 4 {
			items = append(items, adoption.Item{ExternalID: fmt.Sprintf("hive-%d.md", i), Kind: "document", Title: fmt.Sprintf("Hive note %d", i),
				Text: strings.Repeat("Beehive inspection in spring checks the queen and brood. ", 10)})
		}
		if _, err := g.adoption.Batch(context.Background(), "pushed", items, nil); err != nil {
			t.Fatal(err)
		}
		okResult(t, e.agent, "memory_save", map[string]any{"request_id": "hive-record-00000001",
			"record": map[string]any{"kind": "decision", "summary": "Beehive inspection happens in spring", "body": "Inspect the beehive in spring.", "basis": "user-direction", "reason": "confirmed"}})
		g.mu.Lock()
		defer g.mu.Unlock()
		matrix, q := gateMatrix(t, g.memory, map[string]float32{"Beehive inspection": 0.40})
		prompt := "How should the beehive inspection in spring go?"
		off, err := memoryContext(g.memory, ContextInput{Event: "prompt", Prompt: prompt}, nil)
		if err != nil {
			t.Fatal(err)
		}
		gate, err := memoryContext(g.memory, ContextInput{Event: "prompt", Prompt: prompt, meaning: &meaningPrompt{query: q, matrix: matrix}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		want, got := linesWith(off.text, "adopted from"), linesWith(gate.text, "adopted from")
		if len(want) == 0 {
			t.Fatalf("setup: no adopted lines with the gate off:\n%s", off.text)
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("gate on gave adopted lines %q, gate off %q", got, want)
		}
	})
}
