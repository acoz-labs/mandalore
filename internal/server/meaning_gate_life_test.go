package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/serverdb"
)

// After the first fill latches, a new save keeps the gate on: the new
// record, with no vector yet, is kept when today's rules pick it and never
// added (#478; plan R21).
func TestLatchSurvivesNewSaves(t *testing.T) {
	r := newGateRig(t, []gateRecord{
		{"Cedar raised beds", "The garden beds are cedar, 1.2 m wide.", 0.40, ""},
		{"Kettle descaling", "Citric acid on the first Sunday.", 0.10, ""},
	}, nil)
	r.waitFilled()
	// Both new records' requests hang, so neither gets a vector.
	r.setMode("fail_text", "held-back")
	r.save("fact", "Cedar planter", "The cedar planter is held-back from paint.", 0.70)
	r.save("fact", "Watering schedule", "Drip lines run at dawn, held-back in rain.", 0.90)
	eventually(t, 10*time.Second, "a held request", func() bool { return len(r.sent("held-back")) > 0 })
	text := r.ask("What is made of cedar?")
	switch {
	case r.g.gateState() != "on":
		t.Fatalf("the gate is %s after a save", r.g.gateState())
	case !r.gives(text, "Cedar planter"):
		t.Errorf("a picked record with no vector yet wasn't kept:\n%s", text)
	case r.gives(text, "Watering schedule"):
		t.Errorf("a record with no vector yet was added:\n%s", text)
	}
	if st := r.status(); st.FellBack != 0 || st.Prompts != 1 {
		t.Fatalf("prompt_gate: %+v", st)
	}
}

// A record the model refuses doesn't hold the first fill: once it is tried,
// the gate runs and the record counts as refused (#478; plan R20, R22).
func TestFirstFillWithARefusedRecord(t *testing.T) {
	r := newGateRig(t, []gateRecord{
		{"Cedar raised beds", "The garden beds are cedar, 1.2 m wide.", 0.40, ""},
		{"Refused note", "A note the model refuses.", 0.90, ""},
	}, map[string]any{"fail_text": "Refused note", "fail_status": 400})
	r.waitFilled()
	if n := r.status().RefusedRecords; n != 1 {
		t.Fatalf("refused records %d, want 1", n)
	}
	if text := r.ask("What is made of cedar?"); !r.gives(text, "Cedar raised beds") || r.gives(text, "Refused note") {
		t.Fatalf("the gate's answer:\n%s", text)
	}
}

// A restart's fill set holds only the records without a current vector (a
// refused one here): the embedded ones aren't sent again, and the gate runs
// once the refused one is tried again (#478).
func TestRestartRefills(t *testing.T) {
	r := newGateRig(t, []gateRecord{
		{"Cedar raised beds", "The garden beds are cedar, 1.2 m wide.", 0.40, ""},
		{"Watering schedule", "Drip lines run at dawn in summer.", 0.62, ""},
		{"Refused note", "A note the model refuses.", 0.90, ""},
	}, map[string]any{"fail_text": "Refused note", "fail_status": 400})
	r.waitFilled()
	embedded, refused := len(r.sent("Watering schedule")), len(r.sent("Refused note"))
	r.restart()
	eventually(t, 10*time.Second, "the refill", func() bool { return r.g.gateState() == "on" })
	if n := len(r.sent("Watering schedule")); n != embedded {
		t.Errorf("an embedded record was sent again at restart (%d sends, then %d)", embedded, n)
	}
	if n := len(r.sent("Refused note")); n <= refused {
		t.Errorf("the refused record wasn't tried again at restart")
	}
	if text := r.ask("When are the plants watered?"); !r.gives(text, "Watering schedule") {
		t.Fatalf("the gate doesn't run after the restart:\n%s", text)
	}
}

// A signet embedded with Qwen3, restarted on embeddinggemma: the prompt
// falls back while gemma's vectors fill, then the gate runs; Qwen3's rows
// are pruned by index upkeep only once gemma covers every item (#478).
func TestModelChangeReembeds(t *testing.T) {
	r := newEmbedRig(t, false, []gateRecord{
		{"Cedar raised beds", "The garden beds are cedar, 1.2 m wide.", 0.40, ""},
		{"Watering schedule", "Drip lines run at dawn in summer.", 0.62, ""},
	}, nil)
	qwen := r.s.embed.Version()
	eventually(t, 10*time.Second, "Qwen3's vectors", func() bool { v, q := vectorCount(t, r.s, qwen); return v > 0 && q == 0 })
	qwenRows, _ := vectorCount(t, r.s, qwen)
	// gemma's vectors for the records; one record's request hangs.
	r.model = embedder.EmbeddingGemma
	r.vectors = map[string][]float64{}
	r.axis = 1
	r.vectors[r.recordText("Cedar raised beds", "The garden beds are cedar, 1.2 m wide.")] = r.vectorAt(0.40)
	r.vectors[r.recordText("Watering schedule", "Drip lines run at dawn in summer.")] = r.vectorAt(0.62)
	r.writeVectors()
	r.setMode("fail_text", embedder.EmbeddingGemma.RecordPrefix+"Watering")
	data := []byte("synthetic embeddinggemma model, second file")
	model := filepath.Join(filepath.Dir(r.bin), "embeddinggemma-2.gguf")
	os.WriteFile(model, data, 0o600)
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	t.Cleanup(embedder.PinEmbeddingGemmaForTest(sha))
	r.restart(func(c *Config) {
		e := *c.Embedder
		e.Model, e.ModelSHA256 = model, sha
		c.Embedder = &e
		c.Gate = &GateConfig{Kind: gateMeaning}
	})
	eventually(t, 10*time.Second, "the held request", func() bool { return len(r.sent(embedder.EmbeddingGemma.RecordPrefix+"Watering")) > 0 })
	prompt := "When are the plants watered?"
	if got, want := r.ask(prompt), r.rules(prompt); got != want || r.g.gateState() != "filling" {
		t.Fatalf("while filling (%s): answered\n%s\nwant 4.0.2's\n%s", r.g.gateState(), got, want)
	}
	if st := r.status(); st.FellBackBy[fallbackFilling] != 1 {
		t.Fatalf("prompt_gate: %+v", st)
	}
	for _, g := range r.s.signets {
		r.s.indexUpkeep(context.Background(), g)
	}
	if v, _ := vectorCount(t, r.s, qwen); v != qwenRows {
		t.Fatalf("index upkeep pruned Qwen3's rows before gemma covered every item: %d of %d left", v, qwenRows)
	}
	// The hung request ends with the fake, and the restarted fake answers.
	r.setMode("fail_text", "")
	if pid := r.s.embed.PID(); pid == 0 || syscall.Kill(pid, syscall.SIGKILL) != nil {
		t.Fatalf("cannot stop the fake (%d)", pid)
	}
	eventually(t, 20*time.Second, "the fill", func() bool { return r.g.gateState() == "on" })
	if text := r.ask(prompt); !r.gives(text, "Watering schedule") {
		t.Fatalf("the gate doesn't run once filled:\n%s", text)
	}
	for _, g := range r.s.signets {
		if res := r.s.indexUpkeep(context.Background(), g); res.State != serverdb.HealthOK {
			t.Fatalf("index upkeep: %+v", res)
		}
	}
	if v, _ := vectorCount(t, r.s, qwen); v != 0 {
		t.Fatalf("%d Qwen3 rows left once gemma covers every item", v)
	}
}

// Index upkeep reloads the matrix into a fresh one and swaps it in whole, so
// a prompt asked mid-reload sees every vector and the gate (#478).
func TestNightlyReloadKeepsTheGate(t *testing.T) {
	r := newGateRig(t, []gateRecord{
		{"Cedar raised beds", "The garden beds are cedar, 1.2 m wide.", 0.40, ""},
		{"Watering schedule", "Drip lines run at dawn in summer.", 0.62, ""},
	}, nil)
	r.waitFilled()
	prompt := "What is made of cedar?"
	before := r.ask(prompt)
	if !r.gives(before, "Watering schedule") {
		t.Fatalf("setup: the gate didn't add the 0.62 record:\n%s", before)
	}
	var during string
	hook := func() { during = r.ask(prompt) }
	r.s.reloading.Store(&hook)
	for _, g := range r.s.signets {
		r.s.indexUpkeep(context.Background(), g)
	}
	r.s.reloading.Store(nil)
	if during != before {
		t.Fatalf("mid-reload answered\n%s\nwant\n%s", during, before)
	}
	if st := r.status(); st.FellBack != 0 || r.g.gateState() != "on" {
		t.Fatalf("after the reload: %s, %+v", r.g.gateState(), st)
	}
}

// Prompt text never reaches the log, the health rows or signet_status, on
// the gate's path or a fallback's (#478; plan R31).
func TestPromptTextNeverLogged(t *testing.T) {
	r := newGateRig(t, []gateRecord{
		{"Cedar raised beds", "The garden beds are cedar, 1.2 m wide.", 0.40, ""},
		{"Watering schedule", "Drip lines run at dawn in summer.", 0.62, ""},
	}, nil)
	r.waitFilled()
	marker := "quillfeather"
	r.ask("What is made of cedar for the " + marker + " gate?")
	r.setMode("fail_text", "query:")
	r.setMode("fail_status", 503)
	r.ask("Is the " + marker + " shed cedar or slate?")
	r.setMode("fail_text", "")
	r.setMode("delay_ms", 400)
	r.ask("How wide are the " + marker + " beds?")
	if st := r.status(); st.Prompts != 3 || st.FellBack != 2 {
		t.Fatalf("setup: prompt_gate %+v", st)
	}
	for _, g := range r.s.signets {
		r.s.indexUpkeep(context.Background(), g)
	}
	upkeepSettled(t, r.s)
	rows, err := r.s.upkeep.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The stored rows, and the embedder row's message as its task builds it now.
	where := map[string]string{"log": r.logs.String(), "health": string(mustJSON(t, rows)) + r.embedderHealth(), "status": string(mustJSON(t, okResult(t, r.session, "signet_status", map[string]any{})))}
	for name, text := range where {
		if strings.Contains(strings.ToLower(text), marker) {
			t.Errorf("the %s holds prompt text", name)
		}
	}
}

// The gate changes only memory_context's prompt answers: search (one scope
// and every scope) and memory_compile answer the same with it on and off,
// on the same signet and vectors (#478; plan B32, B33).
func TestGateLeavesSearchAndCompile(t *testing.T) {
	r := newGateRig(t, []gateRecord{
		{"Cedar raised beds", "The garden beds are cedar, 1.2 m wide.", 0.40, ""},
		{"Cedar shed roof", "The shed roof is cedar shingle.", 0.10, ""},
		{"Watering schedule", "Drip lines run at dawn in summer.", 0.62, ""},
		{"Kettle descaling", "Citric acid on the first Sunday.", 0.55, ""},
	}, nil)
	r.waitFilled()
	calls := []struct {
		tool string
		args map[string]any
	}{
		{"search", map[string]any{"query": "cedar garden"}},
		{"search", map[string]any{"query": "cedar garden", "all_scopes": true}},
		{"search", map[string]any{"query": "when are plants watered"}},
		{"memory_compile", map[string]any{"query": "cedar garden"}},
	}
	answers := func() []string {
		var out []string
		for _, c := range calls {
			r.queryVector(embedder.EmbeddingGemma.QueryPrefix + c.args["query"].(string))
			out = append(out, string(mustJSON(t, okResult(t, r.session, c.tool, c.args))))
		}
		return out
	}
	on := answers()
	if !strings.Contains(on[0], "Cedar raised beds") {
		t.Fatalf("setup: search found nothing:\n%s", on[0])
	}
	r.restart(func(c *Config) { c.Gate = nil })
	eventually(t, 10*time.Second, "the vectors loaded", func() bool { return r.g.matrix.Len() > 0 && r.s.embed.Client() != nil })
	off := answers()
	for i := range calls {
		if on[i] != off[i] {
			t.Errorf("%s %v: gate on answered\n%s\ngate off\n%s", calls[i].tool, calls[i].args, on[i], off[i])
		}
	}
}
