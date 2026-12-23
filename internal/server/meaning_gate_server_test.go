package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// gateRig is a started server with the meaning gate on, its embedder the
// fake llama-server run as embeddinggemma (its synthetic model file's hash
// pinned as embeddinggemma's for the test). Each record's vector is fixed so
// its cosine with every prompt's vector is the score the test gives it.
type gateRig struct {
	t       *testing.T
	s       *Server
	g       *signet
	session *sdk.ClientSession
	bin     string
	mode    map[string]any
	vectors map[string][]float64
	axis    int
	ids     map[string]string // summary → record ID
}

type gateRecord struct {
	summary, body string
	score         float64 // NaN: the fake's own vector, about 0
	sensitivity   string
}

// newGateRig saves records, then starts the server with mode for the fake.
func newGateRig(t *testing.T, records []gateRecord, mode map[string]any, tweak ...func(*Config)) *gateRig {
	t.Helper()
	sig := testfixture.NewServerSignet(t, "meaning")
	m := openSignetService(t, sig)
	r := &gateRig{t: t, mode: map[string]any{}, vectors: map[string][]float64{}, axis: 1, ids: map[string]string{}}
	for k, v := range mode {
		r.mode[k] = v
	}
	for _, rec := range records {
		w := synthWrite(rec.summary, rec.body)
		w.Sensitivity = rec.sensitivity
		r.ids[rec.summary] = rememberAll(t, m, w)[0]
		if !math.IsNaN(rec.score) {
			r.vectors[gemmaRecordText(rec.summary, rec.body)] = r.vectorAt(rec.score)
		}
	}
	m.Close()
	dir := embedtest.ShortDir(t)
	vectors := filepath.Join(dir, "vectors.json")
	r.mode["vectors"] = vectors
	r.writeVectors()
	r.bin = embedtest.Binary(t, dir, r.mode)
	data := []byte("synthetic embeddinggemma bytes")
	model := filepath.Join(dir, "embeddinggemma.gguf")
	os.WriteFile(model, data, 0600)
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	t.Cleanup(embedder.PinEmbeddingGemmaForTest(sha))
	c := testConfig(t, sig)
	c.StateDir = filepath.Join(dir, "state")
	os.MkdirAll(c.StateDir, 0700)
	c.Embedder = &embedder.Config{Binary: r.bin, Model: model, ModelSHA256: sha}
	c.Gate = &GateConfig{Kind: gateMeaning}
	for _, f := range tweak {
		f(&c)
	}
	s, h, _ := startServer(t, c)
	r.s = s
	for _, g := range s.signets {
		r.g = g
	}
	r.session = connect(t, h, "/mcp", writeToken)
	return r
}

// gemmaRecordText is what embeddinggemma is given for a record.
func gemmaRecordText(summary, body string) string {
	return embedder.EmbeddingGemma.RecordPrefix + summary + "\n" + body
}

// vectorAt is a 768-value vector at cosine s from the prompts' vector (the
// first axis), on an axis of its own.
func (r *gateRig) vectorAt(s float64) []float64 {
	v := make([]float64, embedder.EmbeddingGemma.Dimensions)
	v[0], v[r.axis] = s, math.Sqrt(1-s*s)
	r.axis++
	return v
}

func (r *gateRig) writeVectors() {
	raw, _ := json.Marshal(r.vectors)
	if err := os.WriteFile(r.mode["vectors"].(string), raw, 0600); err != nil {
		r.t.Fatal(err)
	}
}

// setMode changes the fake's behaviour from its next request.
func (r *gateRig) setMode(k string, v any) {
	r.mode[k] = v
	raw, _ := json.Marshal(r.mode)
	if err := os.WriteFile(r.bin+".mode", raw, 0600); err != nil {
		r.t.Fatal(err)
	}
}

// ask sends a prompt with no session and returns the text answer. The
// prompt's vector is the first axis.
func (r *gateRig) ask(prompt string) string {
	r.t.Helper()
	q := make([]float64, embedder.EmbeddingGemma.Dimensions)
	q[0] = 1
	r.vectors[embedder.EmbeddingGemma.QueryPrefix+prompt] = q
	r.writeVectors()
	_, text := call(r.t, r.session, "memory_context", map[string]any{"event": "prompt", "prompt": prompt, "shape": "text"})
	return text
}

// rules is 4.0.2's no-embedder answer to prompt on the rig's signet.
func (r *gateRig) rules(prompt string) string {
	r.t.Helper()
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	res, err := memoryContext(r.g.memory, ContextInput{Event: "prompt", Prompt: prompt}, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	return res.text
}

func (r *gateRig) status() *PromptGateStatus {
	r.t.Helper()
	res := okResult(r.t, r.session, "signet_status", map[string]any{})
	raw, ok := res["prompt_gate"]
	if !ok {
		return nil
	}
	var out PromptGateStatus
	if err := json.Unmarshal(mustJSON(r.t, raw), &out); err != nil {
		r.t.Fatal(err)
	}
	return &out
}

func (r *gateRig) waitFilled() {
	r.t.Helper()
	eventually(r.t, 10*time.Second, "the first fill", func() bool { return r.g.gateState() == "on" })
}

func (r *gateRig) gives(text, summary string) bool { return strings.Contains(text, summary) }

// The gate keeps today's picks that score enough and adds records the rules
// missed; signet_status counts the prompts (#478 rules 1, 2).
func TestMeaningGateServes(t *testing.T) {
	nan := math.NaN()
	r := newGateRig(t, []gateRecord{
		{"Cedar raised beds", "The garden beds are cedar, 1.2 m wide.", 0.40, ""},
		{"Cedar shed roof", "The shed roof is cedar shingle.", 0.10, ""},
		{"Watering schedule", "Drip lines run at dawn in summer.", 0.62, ""},
		{"Secret gate code", "The side gate code is synthetic.", 0.90, "sensitive"},
		{"Kettle descaling", "Citric acid on the first Sunday.", nan, ""},
	}, nil)
	r.waitFilled()
	prompt := "What is made of cedar?"
	if rules := r.rules(prompt); !r.gives(rules, "Cedar raised beds") || !r.gives(rules, "Cedar shed roof") {
		t.Fatalf("the rules' answer lacks the cedar records:\n%s", rules)
	}
	text := r.ask(prompt)
	switch {
	case !r.gives(text, "Cedar raised beds"):
		t.Errorf("a 0.40 pick wasn't kept:\n%s", text)
	case r.gives(text, "Cedar shed roof"):
		t.Errorf("a 0.10 pick was kept:\n%s", text)
	case !r.gives(text, "Watering schedule"):
		t.Errorf("a 0.62 record wasn't added:\n%s", text)
	case r.gives(text, "Secret gate code"):
		t.Errorf("a sensitive record was added:\n%s", text)
	case r.gives(text, "Kettle descaling"):
		t.Errorf("a record without a score was added:\n%s", text)
	}
	st := r.status()
	if st == nil || st.Kind != "meaning" || st.State != "on" || st.Prompts != 1 || st.FellBack != 0 {
		t.Fatalf("prompt_gate: %+v", st)
	}
	if strings.Contains(strings.ToLower(string(mustJSON(t, st))), "cedar") {
		t.Fatal("prompt_gate holds prompt text")
	}
}

// Each fallback answers with 4.0.2's no-embedder answer, byte for byte, and
// is counted by its reason (#478 acceptance 2; plan R7, B25–B29).
func TestMeaningGateFallbacks(t *testing.T) {
	records := []gateRecord{
		{"Cedar raised beds", "The garden beds are cedar, 1.2 m wide.", 0.10, ""},
		{"Cedar shed roof", "The shed roof is cedar shingle.", 0.10, ""},
		{"Watering schedule", "Drip lines run at dawn in summer.", 0.90, ""},
	}
	prompts := []string{"How wide are the cedar garden beds?", "Is the shed roof cedar or slate?"}
	check := func(t *testing.T, r *gateRig, reason string) {
		t.Helper()
		for _, p := range prompts {
			if got, want := r.ask(p), r.rules(p); got != want {
				t.Fatalf("%s: %q answered\n%s\nwant 4.0.2's\n%s", reason, p, got, want)
			}
		}
		st := r.status()
		if st.FellBackBy[reason] != int64(len(prompts)) || st.FellBack != int64(len(prompts)) {
			t.Fatalf("%s: counted %+v", reason, st)
		}
	}
	t.Run("absent", func(t *testing.T) {
		r := newGateRig(t, records, nil, func(c *Config) { os.Remove(c.Embedder.Model) })
		eventually(t, 10*time.Second, "the missing file seen", func() bool { return r.s.embed.Status().Message == embedder.MissingModel })
		check(t, r, fallbackAbsent)
		if h := r.embedderHealth(); !strings.HasSuffix(h, "; prompt gate: a falling-back (the rules answer)") {
			t.Fatalf("health: %s", h)
		}
	})
	t.Run("starting", func(t *testing.T) {
		r := newGateRig(t, records, map[string]any{"slow_start_ms": 60000})
		check(t, r, fallbackStarting)
		if st := r.status(); st.State != "falling-back" {
			t.Fatalf("state %s", st.State)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		r := newGateRig(t, records, nil)
		r.waitFilled()
		r.setMode("delay_ms", 400)
		check(t, r, fallbackDeadline)
	})
	t.Run("error", func(t *testing.T) {
		r := newGateRig(t, records, nil)
		r.waitFilled()
		r.setMode("fail_text", "query:")
		r.setMode("fail_status", 503)
		check(t, r, fallbackError)
	})
	t.Run("filling", func(t *testing.T) {
		// One record's request hangs (fail_status 0): until it is
		// settled, the fill isn't done.
		r := newGateRig(t, records, map[string]any{"fail_text": "Cedar shed"})
		eventually(t, 10*time.Second, "the embedder up", func() bool { return r.s.embed.Client() != nil })
		check(t, r, fallbackFilling)
		if st := r.status(); st.State != "filling" {
			t.Fatalf("state %s", st.State)
		}
	})
	t.Run("down", func(t *testing.T) {
		r := newGateRig(t, records, nil)
		r.waitFilled()
		// Stopped by its PID, and every restart exits at once.
		r.setMode("mode", "exit")
		if pid := r.s.embed.PID(); pid == 0 || syscall.Kill(pid, syscall.SIGKILL) != nil {
			t.Fatalf("cannot stop the fake (%d)", pid)
		}
		eventually(t, 10*time.Second, "the embedder down", func() bool { return r.s.embed.Client() == nil })
		check(t, r, fallbackDown)
	})
}

// A record the fake keeps failing with a 5xx (or by closing the connection)
// while health answers is parked after three failures in a row, so the
// queue moves on, and the rest of its batch is stored meanwhile; one that
// fails twice and then works is embedded, not parked (the lead's medium;
// plan R20). The parked record counts as refused, and the fill completes.
func TestRetriedFailuresPark(t *testing.T) {
	for _, status := range []int{503, -1} {
		r := newGateRig(t, []gateRecord{
			{"Cedar raised beds", "The garden beds are cedar.", 0.40, ""},
			{"Flaky record", "This one always fails.", 0.40, ""},
		}, map[string]any{"fail_text": "always fails", "fail_status": status})
		r.waitFilled()
		if n := r.s.refusedRecords(r.g.config.Slug); n != 1 {
			t.Fatalf("status %d: %d refused records, want 1", status, n)
		}
		if st := r.status(); st.RefusedRecords != 1 {
			t.Fatalf("status %d: prompt_gate: %+v", status, st)
		}
		if !r.gives(r.ask("How wide are the cedar garden beds?"), "Cedar raised beds") {
			t.Fatalf("status %d: the healthy record wasn't served", status)
		}
	}
	r := newGateRig(t, []gateRecord{
		{"Twice flaky", "This one fails twice.", 0.40, ""},
	}, map[string]any{"fail_text": "fails twice", "fail_status": 503, "fail_times": 2})
	r.waitFilled()
	if n := r.s.refusedRecords(r.g.config.Slug); n != 0 || r.g.matrix.Len() != 1 {
		t.Fatalf("a record that failed twice: %d refused, %d vectors", n, r.g.matrix.Len())
	}
}

// embedderHealth is the embedder health row's message now.
func (r *gateRig) embedderHealth() string {
	res := embedderHealth(r.s.embed.Status(), r.s.now(), 0, r.s.unembeddableCount())
	return res.Message + r.s.gateHealth()
}

// embeddinggemma is given a record as its prefix, the summary, a newline
// and the body, with no label line (a save's body can't be empty, so the
// empty-body form isn't reachable here); a too-long
// record is cut to 7,000, 4,000 and 2,500 bytes only as the model refuses
// it, and one refused at 2,500 counts as a refused record (#478 rule 5,
// plan B21, B22).
func TestGemmaRecordTextAndCuts(t *testing.T) {
	long := strings.Repeat("orchard ", 1000) // 8,000 bytes
	nan := math.NaN()
	dir := embedtest.ShortDir(t)
	inputs := filepath.Join(dir, "inputs")
	r := newGateRig(t, []gateRecord{
		{"Short record", "A short body.", nan, ""},
		{"Long record", long, nan, ""},
		{"Huge record", strings.Repeat("x", 3000), nan, ""},
	}, map[string]any{"inputs": inputs, "refuse_over": 4000})
	r.waitFilled()
	raw, _ := os.ReadFile(inputs)
	var sent []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var s string
		json.Unmarshal([]byte(line), &s)
		sent = append(sent, s)
	}
	has := func(want string) bool { return slices.Contains(sent, want) }
	prefix := embedder.EmbeddingGemma.RecordPrefix
	if !has(prefix + "Short record\nA short body.") {
		t.Errorf("the short record wasn't sent as prefix, summary, newline and body: %q", sent)
	}
	full := prefix + "Long record\n" + long
	if has(full) {
		t.Error("an 8,000-byte record was sent whole")
	}
	if !has(full[:7000]) || !has(full[:4000]) || has(full[:2500]) {
		t.Errorf("the long record's cuts: 7000 %v, 4000 %v, 2500 %v", has(full[:7000]), has(full[:4000]), has(full[:2500]))
	}
	if n := r.s.refusedRecords(r.g.config.Slug); n != 0 {
		t.Errorf("%d refused; the 3,000-byte record fits at 4,000", n)
	}
	r.setMode("refuse_over", 2000)
	rememberViaServer(t, r, "Too big", strings.Repeat("y", 3000))
	eventually(t, 10*time.Second, "the refused record parked", func() bool { return r.s.refusedRecords(r.g.config.Slug) == 1 })
}

// rememberViaServer saves a record through the tool path.
func rememberViaServer(t *testing.T, r *gateRig, summary, body string) {
	t.Helper()
	okResult(t, r.session, "memory_save", map[string]any{
		"request_id": "gate-" + strings.ReplaceAll(strings.ToLower(summary), " ", "-") + "-000001",
		"record":     map[string]any{"kind": "fact", "summary": summary, "body": body, "basis": "observation", "reason": "Synthetic gate fixture"},
	})
}

// The meaning gate takes only embeddinggemma, supervised, by its pinned
// hash; each refusal names the model (#478 rule 5; plan B34, B35, R23).
func TestMeaningGateRefusals(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "gaterefusals")
	gemma := &embedder.Config{Binary: "/opt/llama-server", Model: "/opt/embeddinggemma-300M-Q8_0.gguf", ModelSHA256: embedder.EmbeddingGemmaSHA256}
	qwen := &embedder.Config{Binary: "/opt/llama-server", Model: "/opt/Qwen3-Embedding-0.6B-Q8_0.gguf", ModelSHA256: embedder.Qwen3SHA256}
	other := &embedder.Config{Binary: "/opt/llama-server", Model: "/opt/embeddinggemma-300M-Q8_0.gguf", ModelSHA256: strings.Repeat("b", 64)}
	endpoint := &embedder.Config{Endpoint: "http://127.0.0.1:9", ModelVersion: "synthetic"}
	claims := &embedder.Config{Endpoint: "http://127.0.0.1:9", ModelVersion: gemma.Version()}
	judge := &embedder.Config{Endpoint: "http://127.0.0.1:10", ModelVersion: "synthetic-judge"}
	for _, c := range []struct {
		name    string
		embed   *embedder.Config
		gate    *GateConfig
		refusal string
	}{
		{"embeddinggemma", gemma, &GateConfig{Kind: "meaning"}, ""},
		{"no embedder", nil, &GateConfig{Kind: "meaning"}, "configure it as the embedder"},
		{"Qwen3", qwen, &GateConfig{Kind: "meaning"}, "this embedder is"},
		{"another hash", other, &GateConfig{Kind: "meaning"}, "this embedder is"},
		{"an endpoint", endpoint, &GateConfig{Kind: "meaning"}, "not an endpoint"},
		{"an endpoint claiming embeddinggemma", claims, &GateConfig{Kind: "meaning"}, "not an endpoint"},
		{"a second stage", gemma, &GateConfig{Kind: "meaning", SecondStage: judge}, "needs the fitted gate"},
	} {
		cfg := testConfig(t, sig)
		cfg.StateDir = embedtest.ShortDir(t)
		cfg.Embedder, cfg.Gate = c.embed, c.gate
		err := cfg.Validate()
		if c.refusal == "" && err != nil || c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal)) {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if err != nil && c.gate.SecondStage == nil && !strings.Contains(err.Error(), "embeddinggemma-300M Q8_0 (model_sha256 "+embedder.EmbeddingGemmaSHA256+")") {
			t.Errorf("%s: the refusal doesn't name the model: %v", c.name, err)
		}
	}
}

// With the gate off, signet_status has no prompt_gate and the embedder row
// reads as in 4.0.2 (#478 acceptance 2; plan B36).
func TestMeaningGateOffByDefault(t *testing.T) {
	f := newFakeEndpoint(t)
	sig := testfixture.NewServerSignet(t, "gateoff")
	s, h, _ := startServer(t, embedConfig(t, f, "synthetic-v1", sig))
	res := okResult(t, connect(t, h, "/mcp", writeToken), "signet_status", map[string]any{})
	if _, ok := res["prompt_gate"]; ok {
		t.Fatal("prompt_gate with the gate off")
	}
	if g := s.gateHealth(); g != "" {
		t.Fatalf("health adds %q with the gate off", g)
	}
	for _, g := range s.signets {
		if g.gate != nil {
			t.Fatal("gate state with the gate off")
		}
	}
}
