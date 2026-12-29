package server

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// TestRollbackFixture writes the signet bin/rollback-check-4.0.2 gives
// v4.0.2 (#478 rollback): served with the meaning gate on and the fake as
// embeddinggemma, its first fill done with two records refused. A restart
// then queues those two again tagged with gemma's model version, by the same
// code that queues every item after a model change, and three saves queue
// rows with no model version. The fake holds the worker's request, so both
// kinds wait (#487). Opt-in: it writes into MANDALORE_ROLLBACK_FIXTURE, a new
// directory, the signet (signet.db), the synthetic gemma model file and
// fixture.json, which the v4.0.2 driver reads.
func TestRollbackFixture(t *testing.T) {
	out := os.Getenv("MANDALORE_ROLLBACK_FIXTURE")
	if out == "" {
		t.Skip("opt-in: bin/rollback-check-4.0.2 sets MANDALORE_ROLLBACK_FIXTURE")
	}
	var signetID string
	r := newGateRig(t, []gateRecord{
		{"Cedar raised beds", "The garden beds are cedar, 1.2 m wide.", 0.40, ""},
		{"Watering schedule", "Drip lines run at dawn in summer.", 0.62, ""},
		{"Kettle descaling", "Citric acid on the first Sunday.", 0.55, ""},
		{"Bike tyres", "The road bike's tyres run at 6 bar.", math.NaN(), ""},
		{"Refused hinge note", "The gate hinge takes an M8 bolt.", math.NaN(), ""},
		{"Refused gutter note", "The gutters are cleared in November.", math.NaN(), ""},
	}, map[string]any{"fail_text": "Refused", "fail_status": 400}, func(c *Config) { signetID = c.Signets[0].SignetID })
	r.waitFilled()
	version := r.s.embed.Version()
	// Held, not refused: three refusals in a row would park the saves
	// and empty the queue.
	r.setMode("delay_ms", 120000)
	refused := len(r.sent("Refused"))
	r.restart()
	eventually(t, 10*time.Second, "a held request", func() bool { return len(r.sent("Refused")) > refused })
	r.save("fact", "Seed order", "Tomato seeds are ordered in February.", math.NaN())
	r.save("fact", "Orchard pruning", "Apple trees are pruned in late winter.", math.NaN())
	r.save("fact", "Boiler service", "The boiler is serviced every October.", math.NaN())
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := r.g.memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	// Under the signet's lock, which the worker takes to change the queue,
	// so the copy holds exactly the rows read here.
	r.g.mu.Lock()
	vectors, _ := vectorCount(t, r.s, version)
	tagged, untagged := queueRows(t, r.s, version), queueRows(t, r.s, searchindex.AnyModel)
	_, err = store.DB().Writer().Exec("VACUUM INTO ?", filepath.Join(out, "signet.db"))
	r.g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if vectors == 0 || len(tagged) != 2 || len(untagged) != 3 {
		t.Fatalf("fixture: setup: %d gemma vectors, %d queue rows tagged with gemma's version and %d with no version; want vectors, 2 and 3", vectors, len(tagged), len(untagged))
	}
	model := filepath.Join(out, "embeddinggemma.gguf")
	raw, err := os.ReadFile(r.s.config.Embedder.Model)
	if err == nil {
		err = os.WriteFile(model, raw, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	fixture, _ := json.MarshalIndent(map[string]any{
		"signet_id":     signetID,
		"model":         "embeddinggemma.gguf",
		"model_sha256":  r.s.config.Embedder.ModelSHA256,
		"model_version": version,
		"vectors":       vectors,
		"tagged":        tagged,
		"untagged":      untagged,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(out, "fixture.json"), fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("fixture: %d gemma vectors; waiting in the queue, %d rows tagged with gemma's version and %d with no version", vectors, len(tagged), len(untagged))
}

// queueRows is the queue's rows for one model version: when each was
// queued, by item.
func queueRows(t *testing.T, s *Server, version string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, g := range s.signets {
		store, err := g.memory.Store()
		if err != nil {
			t.Fatal(err)
		}
		rows, err := store.DB().Reader().Query("SELECT item_id, enqueued_at FROM embed_queue WHERE model_version = ?", version)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var at int64
			if err := rows.Scan(&id, &at); err != nil {
				t.Fatal(err)
			}
			out[id] = at
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}
