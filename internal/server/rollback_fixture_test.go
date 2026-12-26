package server

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestRollbackFixture writes the signet bin/rollback-check-4.0.2 gives
// v4.0.2 (#478 rollback): served with the meaning gate on and the fake as
// embeddinggemma, its first fill done, then three saves whose request the
// fake holds, so they wait in the queue. Opt-in: it writes into
// MANDALORE_ROLLBACK_FIXTURE, a new directory, the signet (signet.db), the
// synthetic gemma model file and fixture.json, which the v4.0.2 driver
// reads.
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
	}, nil, func(c *Config) { signetID = c.Signets[0].SignetID })
	r.waitFilled()
	version := r.s.embed.Version()
	// Held, not refused: three refusals in a row would park the saves
	// and empty the queue.
	r.setMode("delay_ms", 120000)
	r.save("fact", "Seed order", "Tomato seeds are ordered in February.", math.NaN())
	r.save("fact", "Orchard pruning", "Apple trees are pruned in late winter.", math.NaN())
	r.save("fact", "Boiler service", "The boiler is serviced every October.", math.NaN())
	eventually(t, 10*time.Second, "a held request", func() bool { return len(r.sent("Seed order")) > 0 })
	vectors, queued := vectorCount(t, r.s, version)
	if vectors == 0 || queued < 3 {
		t.Fatalf("setup: %d gemma vectors and %d queued, want vectors and 3 or more queued", vectors, queued)
	}
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := r.g.memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	r.g.mu.Lock()
	_, err = store.DB().Writer().Exec("VACUUM INTO ?", filepath.Join(out, "signet.db"))
	r.g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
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
		"queued":        queued,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(out, "fixture.json"), fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("fixture: %d gemma vectors, %d gemma queue rows waiting", vectors, queued)
}
