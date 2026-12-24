package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	"github.com/acoz-labs/mandalore/internal/memory"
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
	inputs  string
	model   embedder.Model
	mode    map[string]any
	vectors map[string][]float64
	axis    int
	ids     map[string]string // summary → record ID
	saves   int
	config  Config
	stop    func()
	logs    *syncBuffer
}

type gateRecord struct {
	summary, body string
	score         float64 // NaN: the fake's own vector, about 0
	sensitivity   string
}

// newGateRig saves records, then starts the server with mode for the fake.
func newGateRig(t *testing.T, records []gateRecord, mode map[string]any, tweak ...func(*Config)) *gateRig {
	t.Helper()
	return newEmbedRig(t, true, records, mode, tweak...)
}

// newEmbedRig is newGateRig, or with gemma false the fake as Qwen3 and the
// gate off.
func newEmbedRig(t *testing.T, gemma bool, records []gateRecord, mode map[string]any, tweak ...func(*Config)) *gateRig {
	t.Helper()
	sig := testfixture.NewServerSignet(t, "meaning")
	m := openSignetService(t, sig)
	r := &gateRig{t: t, mode: map[string]any{}, vectors: map[string][]float64{}, axis: 1, ids: map[string]string{}, model: embedder.Qwen3}
	if gemma {
		r.model = embedder.EmbeddingGemma
	}
	for k, v := range mode {
		r.mode[k] = v
	}
	for _, rec := range records {
		w := synthWrite(rec.summary, rec.body)
		w.Sensitivity = rec.sensitivity
		r.ids[rec.summary] = rememberAll(t, m, w)[0]
		if !math.IsNaN(rec.score) {
			r.vectors[r.recordText(rec.summary, rec.body)] = r.vectorAt(rec.score)
		}
	}
	m.Close()
	dir := embedtest.ShortDir(t)
	vectors := filepath.Join(dir, "vectors.json")
	r.inputs = filepath.Join(dir, "inputs")
	r.mode["vectors"], r.mode["inputs"] = vectors, r.inputs
	r.writeVectors()
	r.bin = embedtest.Binary(t, dir, r.mode)
	data := []byte("synthetic embeddinggemma bytes")
	model := filepath.Join(dir, "embeddinggemma.gguf")
	os.WriteFile(model, data, 0600)
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	c := testConfig(t, sig)
	c.StateDir = filepath.Join(dir, "state")
	os.MkdirAll(c.StateDir, 0700)
	c.Embedder = &embedder.Config{Binary: r.bin, Model: model, ModelSHA256: sha}
	if gemma {
		t.Cleanup(embedder.PinEmbeddingGemmaForTest(sha))
		c.Gate = &GateConfig{Kind: gateMeaning}
	}
	for _, f := range tweak {
		f(&c)
	}
	r.start(c)
	return r
}

func (r *gateRig) start(c Config) {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s, h, logs := startServerUntil(r.t, ctx, c)
	r.s, r.config, r.logs = s, c, logs
	r.stop = func() { cancel(); s.wait(); s.Close() }
	// The rig's signet is the first; a test may add others.
	path := c.mcpPath(c.Signets[0].Slug)
	r.g = s.signets[path]
	r.session = connect(r.t, h, path, writeToken)
}

// restart stops the server and starts a new one on the same signet and
// state directory, its configuration changed by tweak.
func (r *gateRig) restart(tweak ...func(*Config)) {
	r.t.Helper()
	r.stop()
	c := r.config
	for _, f := range tweak {
		f(&c)
	}
	r.start(c)
}

// recordText is what the model is given for a short record: under
// embeddinggemma its prefix, the summary, a newline and the body; under
// Qwen3 the search text.
func (r *gateRig) recordText(summary, body string) string {
	if r.model.Name == embedder.EmbeddingGemma.Name {
		return embedder.EmbeddingGemma.RecordPrefix + summary + "\n" + body
	}
	return summary + "\n" + body
}

// vectorAt is a vector at cosine s from the prompts' vector (the first
// axis), on an axis of its own.
func (r *gateRig) vectorAt(s float64) []float64 {
	v := make([]float64, r.model.Dimensions)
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
	return r.askIn("", prompt)
}

// askIn sends a prompt in session sid ("" for none).
func (r *gateRig) askIn(sid, prompt string) string {
	r.t.Helper()
	r.queryVector(embedder.EmbeddingGemma.QueryPrefix + prompt)
	args := map[string]any{"event": "prompt", "prompt": prompt, "shape": "text"}
	if sid != "" {
		args["session"] = sid
	}
	_, text := call(r.t, r.session, "memory_context", args)
	return text
}

// queryVector makes the fake answer input with the prompts' vector.
func (r *gateRig) queryVector(input string) {
	q := make([]float64, embedder.EmbeddingGemma.Dimensions)
	q[0] = 1
	r.vectors[input] = q
	r.writeVectors()
}

// startSession gives session sid its session-start answer.
func (r *gateRig) startSession(sid string) {
	r.t.Helper()
	call(r.t, r.session, "memory_context", map[string]any{"event": "session-start", "shape": "text", "session": sid})
}

// save saves a record through the tool path, its vector at score s (NaN:
// the fake's own).
func (r *gateRig) save(kind, summary, body string, s float64) {
	r.t.Helper()
	if !math.IsNaN(s) {
		r.vectors[r.recordText(summary, body)] = r.vectorAt(s)
		r.writeVectors()
	}
	r.saves++
	okResult(r.t, r.session, "memory_save", map[string]any{
		"request_id": fmt.Sprintf("gate-save-%06d", r.saves),
		"record":     map[string]any{"kind": kind, "summary": summary, "body": body, "basis": "observation", "reason": "Synthetic gate fixture"},
	})
}

// sent is every input the fake received that contains text.
func (r *gateRig) sent(text string) []string {
	raw, _ := os.ReadFile(r.inputs)
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var s string
		json.Unmarshal([]byte(line), &s)
		if strings.Contains(s, text) {
			out = append(out, s)
		}
	}
	return out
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
// is counted by its reason (#478 acceptance 2; plan R7, R8, B25–B29). Two
// prompts tell 4.0.2's answer from the gate's choice made with no vectors
// (the round 2 review's medium): "kopia or borg?", where the first pass
// finds the drill log and only #264's pass the three Kopia records, and a
// cedar bed prompt whose 4.0.2 answer gives four records, past the gate's 3.
func TestMeaningGateFallbacks(t *testing.T) {
	records := []gateRecord{
		{"Cedar raised beds", "The garden beds are cedar, 1.2 m wide.", 0.10, ""},
		{"Cedar shed roof", "The shed roof is cedar shingle.", 0.10, ""},
		{"Watering schedule", "Drip lines run at dawn in summer.", 0.90, ""},
		{"Offsite drill log", strings.Repeat("Ran kopia against the bucket. ", 20), 0.40, ""},
		{"Kopia backup schedule", "Snapshots the NAS nightly to the offsite bucket.", 0.40, ""},
		{"Kopia retention", "Keep 14 daily and 8 weekly snapshots.", 0.40, ""},
		{"Kopia repository password", "Stored in the password manager under the NAS entry.", 0.40, ""},
		{"Compost bed width", "The compost bed is 1.2 m wide.", 0.40, ""},
		{"Compost bed edging", "The compost bed edging is 10 cm.", 0.40, ""},
		{"Compost bed soil", "The compost bed soil is loam.", 0.40, ""},
		{"Compost bed drainage", "The compost bed drains to the east.", 0.40, ""},
	}
	for i := range 30 { // IDF needs a signet of realistic size
		records = append(records, gateRecord{fmt.Sprintf("Session notes %d", i), "Checked the garden, the shed and the kitchen lights again this year.", 0.05, ""})
	}
	prompts := []string{"How wide are the cedar garden beds?", "Is the shed roof cedar or slate?", "kopia or borg?", "What about the compost bed?"}
	check := func(t *testing.T, r *gateRig, reason string) {
		t.Helper()
		// The two prompts must tell the answers apart.
		kopia := r.rules("kopia or borg?")
		if !r.gives(kopia, "Offsite drill log") || !r.gives(kopia, "Kopia retention") {
			t.Fatalf("setup: 4.0.2 gives for the either-or prompt:\n%s", kopia)
		}
		if picks, err := todaysPicks(r.g.memory, "kopia or borg?", nil); err != nil || len(picks.picks) != 4 || picks.eitherOr[picks.picks[0].ID] || !picks.eitherOr[picks.picks[3].ID] {
			t.Fatalf("setup: the drill log must be the first pass's only pick and the Kopia records #264's: %v", err)
		}
		if n := len(linesWith(r.rules("What about the compost bed?"), "- Compost bed")); n < 4 {
			t.Fatalf("setup: 4.0.2 gives %d compost bed records, want more than 3", n)
		}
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

// Under embeddinggemma, an item that fails alone with a 5xx or a lost
// connection, while health answers, is held and parked on its third pass in
// a row: each pass sends it twice (in its batch, then alone), so it is sent
// exactly 6 times, and the rest of its batch is stored meanwhile. One that
// fails for two passes and then works is embedded (5 sends), and one whose
// 500 isn't the too-long refusal is sent at 7,000 bytes every time, never
// cut. A 4xx parks it on the first pass (2 sends). Qwen3 parks after one
// pass, whatever the failure (the lead's medium; plan R20).
func TestRetriedFailuresPark(t *testing.T) {
	for _, status := range []int{503, -1} {
		r := newGateRig(t, []gateRecord{
			{"Cedar raised beds", "The garden beds are cedar.", 0.40, ""},
			{"Flaky record", "This one always fails.", 0.40, ""},
		}, map[string]any{"fail_text": "always fails", "fail_status": status})
		r.waitFilled()
		if n := len(r.sent("always fails")); n != 6 {
			t.Errorf("status %d: sent %d times before parking, want 6", status, n)
		}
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
	t.Run("two passes, then works", func(t *testing.T) {
		r := newGateRig(t, []gateRecord{{"Twice flaky", "This one fails twice.", 0.40, ""}},
			map[string]any{"fail_text": "fails twice", "fail_status": 503, "fail_times": 4})
		r.waitFilled()
		if n, sent := r.s.refusedRecords(r.g.config.Slug), len(r.sent("fails twice")); n != 0 || sent != 5 || r.g.matrix.Len() != 1 {
			t.Fatalf("%d refused, %d sends, %d vectors; want 0, 5, 1", n, sent, r.g.matrix.Len())
		}
	})
	t.Run("a 500 that isn't the refusal", func(t *testing.T) {
		long := "fivehundred " + strings.Repeat("orchard ", 1000)
		r := newGateRig(t, []gateRecord{{"Long flaky record", long, math.NaN(), ""}},
			map[string]any{"fail_text": "fivehundred", "fail_status": 500, "fail_times": 4})
		r.waitFilled()
		sent := r.sent("fivehundred")
		for _, x := range sent {
			if len(x) != 7000 {
				t.Fatalf("sent at %d bytes; a plain 500 must not cut it", len(x))
			}
		}
		if len(sent) != 5 || r.g.matrix.Len() != 1 {
			t.Fatalf("%d sends, %d vectors; want 5, 1", len(sent), r.g.matrix.Len())
		}
	})
	t.Run("a 4xx", func(t *testing.T) {
		r := newGateRig(t, []gateRecord{{"Bad request record", "The model can't take this one.", 0.40, ""}},
			map[string]any{"fail_text": "can't take", "fail_status": 400})
		r.waitFilled()
		if n, sent := r.s.refusedRecords(r.g.config.Slug), len(r.sent("can't take")); n != 1 || sent != 2 {
			t.Fatalf("%d refused, %d sends; want 1, 2", n, sent)
		}
	})
	t.Run("Qwen3", func(t *testing.T) {
		r := newEmbedRig(t, false, []gateRecord{{"Qwen flaky record", "This one always fails.", 0.40, ""}},
			map[string]any{"fail_text": "always fails", "fail_status": 503})
		// Parked and off the queue, with nothing else queued: nothing more
		// can be sent.
		eventually(t, 10*time.Second, "the item parked", func() bool {
			_, queued := vectorCount(t, r.s, r.s.embed.Version())
			return r.s.unembeddableCount() == 1 && queued == 0
		})
		if n := len(r.sent("always fails")); n != 2 {
			t.Fatalf("Qwen3 sent it %d times, want 2 (parked on the first pass)", n)
		}
	})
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
	r := newGateRig(t, []gateRecord{
		{"Short record", "A short body.", nan, ""},
		{"Long record", long, nan, ""},
		{"Huge record", strings.Repeat("x", 3000), nan, ""},
	}, map[string]any{"refuse_over": 4000})
	r.waitFilled()
	sent := r.sent("")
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
	r.save("fact", "Too big", strings.Repeat("y", 3000), math.NaN())
	eventually(t, 10*time.Second, "the refused record parked", func() bool { return r.s.refusedRecords(r.g.config.Slug) == 1 })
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

// The relevance cut is made over every candidate before the session's
// records are dropped: a weak record (relevance about 1.5, over the absolute
// floor of 1 but under 0.65 of the strong one's 3.2) is cut beside the
// strong one, and stays cut once the strong one was given (#478 rule 1,
// ruling 3; the reviewer's G14).
func TestRelativeCutBeforeDedup(t *testing.T) {
	records := []gateRecord{
		{"Cedar raised beds width", "The cedar raised beds are 1.2 m wide and 30 cm deep.", 0.40, ""},
		{"Raised beds", "The raised beds get compost each spring.", 0.40, ""},
	}
	for i := range 30 { // IDF needs a signet of realistic size
		records = append(records, gateRecord{fmt.Sprintf("Session notes %d", i), "Checked the garden, the shed and the kitchen lights again this year.", 0.05, ""})
	}
	r := newGateRig(t, records, nil)
	r.waitFilled()
	prompt := "How wide and deep are the cedar raised beds?"
	packets, _, _, err := recallPrompt(r.g.memory, prompt)
	if err != nil {
		t.Fatal(err)
	}
	rel := map[string]float64{}
	for _, p := range packets {
		got, _ := relevance(p)
		for _, rec := range p.Current {
			rel[rec.RecordID] = max(rel[rec.RecordID], got[rec.ID])
		}
	}
	strong, weak := rel[r.ids["Cedar raised beds width"]], rel[r.ids["Raised beds"]]
	if weak < 1 || weak >= contextRelativeStrength*strong {
		t.Fatalf("setup: relevance %.3f beside %.3f; the weak one must pass the floor and fall under the relative cut", weak, strong)
	}
	if rules := r.rules(prompt); !r.gives(rules, "Cedar raised beds width") || r.gives(rules, "Raised beds:") {
		t.Fatalf("setup: the rules must keep the width and cut the weak record:\n%s", rules)
	}
	r.startSession("cut")
	if first := r.askIn("cut", prompt); !r.gives(first, "Cedar raised beds width") {
		t.Fatalf("first answer:\n%s", first)
	}
	if again := r.askIn("cut", prompt); r.gives(again, "Raised beds:") {
		t.Fatalf("the cut record came back once the strong one was given:\n%s", again)
	}
}

// The session's records are dropped before the first 3 are taken, so a
// fourth pick takes a given one's place (ruling 3).
func TestDedupBeforeTakingThree(t *testing.T) {
	var records []gateRecord
	for _, n := range []string{"one", "two", "three", "four"} {
		records = append(records, gateRecord{"Cedar note " + n, "A cedar note about the raised beds, number " + n + ".", 0.40, ""})
	}
	r := newGateRig(t, records, nil)
	r.waitFilled()
	prompt := "cedar note raised beds"
	count := func(text string) (n int, missing string) {
		for _, rec := range records {
			if r.gives(text, rec.summary) {
				n++
			} else {
				missing = rec.summary
			}
		}
		return n, missing
	}
	r.startSession("dedup")
	first := r.askIn("dedup", prompt)
	n, fourth := count(first)
	if n != 3 {
		t.Fatalf("setup: the first answer must give 3 of the 4:\n%s", first)
	}
	again := r.askIn("dedup", prompt)
	if n, _ := count(again); n != 1 || !r.gives(again, fourth) {
		t.Fatalf("the second answer must give only %q:\n%s", fourth, again)
	}
}

// A record the session already has keeps its place in the ranking: with it
// in the ten best, a 0.30 pick at place 11 is still out (ruling 4).
func TestGivenKeepTheirPlace(t *testing.T) {
	records := []gateRecord{{"Kettle descaling", "Citric acid on the first Sunday.", 0.49, ""}}
	for i := range 9 {
		records = append(records, gateRecord{fmt.Sprintf("Filler record %c", 'a'+i), "Unrelated synthetic filler.", 0.48 - float64(i)*0.01, ""})
	}
	records = append(records, gateRecord{"Cedar raised beds", "The garden beds are cedar.", 0.30, ""})
	r := newGateRig(t, records, nil)
	r.waitFilled()
	if place := r.place("Cedar raised beds"); place != 11 {
		t.Fatalf("setup: the beds are at place %d, want 11", place)
	}
	prompt := "How wide are the cedar raised beds?"
	if !r.gives(r.rules(prompt), "Cedar raised beds") {
		t.Fatal("setup: the rules must pick the beds")
	}
	r.startSession("given")
	if first := r.askIn("given", "When is the kettle descaling done?"); !r.gives(first, "Kettle descaling") {
		t.Fatalf("setup: the kettle record must be given first:\n%s", first)
	}
	if text := r.askIn("given", prompt); r.gives(text, "Cedar raised beds") {
		t.Fatalf("a given record left the ranking and lifted the beds into the ten best:\n%s", text)
	}
}

// place is the record's place in the gate's ranking now.
func (r *gateRig) place(summary string) int {
	r.t.Helper()
	recallable, err := r.g.memory.RecallableRecordsAll()
	if err != nil {
		r.t.Fatal(err)
	}
	q := make([]float32, embedder.EmbeddingGemma.Dimensions)
	q[0] = 1
	return rankByMeaningAll(recallable, r.g.matrix, q).byRecord[r.ids[summary]].place
}

// A prompt with 45 distinctive words isn't long and gets additions; one
// with 46 is long and gets none (rule 3, "more than 45").
func TestLongPromptEdge(t *testing.T) {
	r := newGateRig(t, []gateRecord{{"Watering schedule", "Drip lines run at dawn in summer.", 0.60, ""}}, nil)
	r.waitFilled()
	words := func(n int) string {
		var w []string
		for i := range n {
			w = append(w, fmt.Sprintf("zq%cx%c", 'a'+i/26, 'a'+i%26))
		}
		return strings.Join(w, " ")
	}
	for n, added := range map[int]bool{45: true, 46: false} {
		prompt := words(n)
		if got := distinctWords(prompt); got != n {
			t.Fatalf("setup: %d distinctive words counted as %d", n, got)
		}
		if got := r.gives(r.ask(prompt), "Watering schedule"); got != added {
			t.Errorf("%d words: added %v, want %v", n, got, added)
		}
	}
}

// On the gate's path all its records, up to 5, share the budget as 4.0.2's
// top 3 do: five long records all show, each clipped (the requester's
// change 1).
func TestGatePacksFive(t *testing.T) {
	long := strings.Repeat("Long synthetic body text. ", 60)
	var records []gateRecord
	for _, n := range []string{"one", "two", "three"} {
		records = append(records, gateRecord{"Cedar note " + n, "A cedar note about the raised beds. " + long, 0.40, ""})
	}
	records = append(records, gateRecord{"Added note alpha", long, 0.70, ""}, gateRecord{"Added note beta", long, 0.65, ""})
	r := newGateRig(t, records, nil)
	r.waitFilled()
	text := r.ask("cedar note raised beds")
	for _, rec := range records {
		if !r.gives(text, rec.summary) {
			t.Errorf("%q isn't in the answer:\n%s", rec.summary, text)
		}
	}
	if len(text) > contextDefaultBytes {
		t.Fatalf("%d bytes over the budget", len(text))
	}
}

// The prompt is cut to 2,048 bytes, at a rune boundary, before it is
// embedded (rule 5): a record at 0.60 is added only against the cut
// prompt's vector.
func TestGatePromptCut(t *testing.T) {
	r := newGateRig(t, []gateRecord{{"Cedar raised beds", "The garden beds are cedar.", 0.60, ""}}, nil)
	r.waitFilled()
	prompt := strings.Repeat("cedar beds é ", 300) // about 3,900 bytes, two-byte runes at the cut
	cut := embedder.Clip(prompt, contextMaxPromptBytes)
	r.queryVector(embedder.EmbeddingGemma.QueryPrefix + cut)
	_, text := call(t, r.session, "memory_context", map[string]any{"event": "prompt", "prompt": prompt, "shape": "text"})
	if !r.gives(text, "Cedar raised beds") {
		t.Fatalf("the record scored against another vector than the cut prompt's:\n%s", text)
	}
	sent := r.sent(embedder.EmbeddingGemma.QueryPrefix)
	if len(sent) != 1 || sent[0] != embedder.EmbeddingGemma.QueryPrefix+cut || len(cut) > contextMaxPromptBytes {
		t.Fatalf("sent %d queries; the first is %d bytes", len(sent), len(sent[0]))
	}
}

// While the first fill runs, with vectors already in the matrix for the
// prompt's records, a prompt still gets 4.0.2's no-embedder answer: no
// prompt is embedded, and nothing is fused, though fusion would reorder
// these picks (ruling 1; plan R7, B31; the reviewer's G24). Fusion weighs
// keyword ranks far above meaning ranks (k 15 against 60), so it reorders
// two picks only when the first is missing from meaning's 50-record list:
// here 52 fillers outscore it, and the second pick ranks first by meaning.
func TestFallbackWhileFillingDoesNotFuse(t *testing.T) {
	records := []gateRecord{
		{"Cedar bed soil", "The cedar bed soil in each cedar bed is loam.", 0.60, ""},
		{"Cedar bed width", "The cedar bed width is 1.2 m.", 0.05, ""},
	}
	// 52 fillers: with the hanging record, 55 records, embedded two at a
	// time, so the hanging one's request holds no other record.
	for i := range 52 {
		records = append(records, gateRecord{fmt.Sprintf("Session notes %d", i), "Checked the garden, the shed and the kitchen lights again this year.", 0.30, ""})
	}
	// Saved last, embedded last: its request hangs, so the fill never ends
	// during the test.
	records = append(records, gateRecord{"Hanging record", "This one never answers.", 0.40, ""})
	r := newGateRig(t, records, map[string]any{"fail_text": "never answers"})
	eventually(t, 10*time.Second, "every other vector", func() bool { return r.g.matrix.Len() == len(records)-1 })
	if st := r.g.gateState(); st != "filling" {
		t.Fatalf("setup: state %s", st)
	}
	prompt := "What about the cedar bed?"
	rules := r.rules(prompt)
	width, soil := strings.Index(rules, "- Cedar bed width:"), strings.Index(rules, "- Cedar bed soil:")
	if width < 0 || soil < width {
		t.Fatalf("setup: the rules must give the width, then the soil:\n%s", rules)
	}
	if got := r.ask(prompt); got != rules {
		t.Fatalf("answered\n%s\nwant 4.0.2's\n%s", got, rules)
	}
	if q := r.sent(embedder.EmbeddingGemma.QueryPrefix); len(q) != 0 {
		t.Fatalf("a filling fallback embedded the prompt (%d requests)", len(q))
	}
	if st := r.status(); st.FellBackBy[fallbackFilling] != 1 {
		t.Fatalf("prompt_gate: %+v", st)
	}
}

// An added older record whose newer one has no vector brings neither,
// whether the newer is waiting or was refused; with the newer's vector
// both come, the newer first (the requester's ruling).
func TestAddedPairWithoutTheNewersVector(t *testing.T) {
	const prompt = "How wide and deep are the cedar raised beds, and which hose is used?"
	older := "The garden hose for the beds is the green rubber hose."
	newer := "The garden hose for the beds is the blue rubber hose now."
	for _, tc := range []struct {
		name string
		mode map[string]any
		// newer's score, NaN: none
		score float64
		body  string
		want  bool
	}{
		{"the newer embedded", nil, 0.20, newer, true},
		{"the newer waiting", map[string]any{"fail_text": "blue rubber"}, math.NaN(), newer, false},
		{"the newer refused", map[string]any{"refuse_over": 600}, math.NaN(), newer + strings.Repeat(" The blue rubber hose.", 40), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGateRig(t, nil, tc.mode)
			r.waitFilled()
			r.save("fact", "Cedar raised beds width and depth", "The cedar raised beds are 1.2 m wide and 30 cm deep.", 0.40)
			r.save("decision", "Garden hose choice", older, 0.80)
			r.save("decision", "Garden hose choice", tc.body, tc.score)
			want := 3
			if math.IsNaN(tc.score) {
				want = 2
			}
			eventually(t, 10*time.Second, "the vectors", func() bool { return r.g.matrix.Len() == want })
			if tc.mode["refuse_over"] != nil {
				eventually(t, 10*time.Second, "the newer refused", func() bool { return r.s.refusedRecords(r.g.config.Slug) == 1 })
			}
			if tc.mode["fail_text"] != nil {
				// Waiting, not refused: its request hangs.
				eventually(t, 10*time.Second, "the newer's request", func() bool { return len(r.sent("blue rubber")) > 0 })
				if n := r.s.refusedRecords(r.g.config.Slug); n != 0 {
					t.Fatalf("setup: %d records refused; the newer must be waiting", n)
				}
			}
			if rules := r.rules(prompt); r.gives(rules, "green rubber") {
				t.Fatalf("setup: the rules must not pick the older record:\n%s", rules)
			}
			text := r.ask(prompt)
			if got := r.gives(text, "green rubber"); got != tc.want {
				t.Fatalf("the older added %v, want %v:\n%s", got, tc.want, text)
			}
			if tc.want && strings.Index(text, "blue rubber") > strings.Index(text, "green rubber") {
				t.Fatalf("the newer isn't ahead of the older:\n%s", text)
			}
		})
	}
}

// The replay's decision is the server's: the same kept and added records,
// in the same order, for the same prompt and given records, whether it
// reuses the stored vectors or embeds the signet afresh (#478 offline
// replay; plan R32).
func TestReplayMatchesTheServer(t *testing.T) {
	r := newGateRig(t, []gateRecord{
		{"Cedar raised beds", "The garden beds are cedar, 1.2 m wide.", 0.40, ""},
		{"Cedar shed roof", "The shed roof is cedar shingle.", 0.10, ""},
		{"Watering schedule", "Drip lines run at dawn in summer.", 0.62, ""},
		{"Kettle descaling", "Citric acid on the first Sunday.", 0.55, ""},
		{"Seed order", "Tomato seeds are ordered in February.", 0.57, ""},
		{"Bike tyres", "The road bike's tyres run at 6 bar.", 0.56, ""},
		{"Secret gate code", "The side gate code is synthetic.", 0.90, "sensitive"},
	}, nil)
	r.waitFilled()
	prompt := "What is made of cedar?"
	// The first answer gives the kettle record and adds the two best
	// (watering, seeds); the second must add the bike record instead.
	r.startSession("replay")
	if first := r.askIn("replay", "When is the kettle descaling done?"); !r.gives(first, "Kettle descaling") {
		t.Fatalf("setup: the kettle record must be given first:\n%s", first)
	}
	text := r.askIn("replay", prompt)
	var served []string
	for _, line := range strings.Split(text, "\n") {
		for summary, id := range r.ids {
			if strings.HasPrefix(line, "- "+summary+":") {
				served = append(served, id)
			}
		}
	}
	if len(served) != 2 || served[1] != r.ids["Bike tyres"] {
		t.Fatalf("setup: the server gave too little to compare (%v):\n%s", served, text)
	}
	check := func(name string, m *memory.Service) {
		rp, err := ReplayPrompt(context.Background(), m, r.s.embed.Client(), r.s.embed.Version(), prompt,
			[]string{r.ids["Kettle descaling"], r.ids["Watering schedule"], r.ids["Seed order"]})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var replayed []string
		for _, o := range append(rp.Kept, rp.Added...) {
			replayed = append(replayed, o.RecordID)
		}
		if strings.Join(replayed, " ") != strings.Join(served, " ") || rp.Fallback != "" {
			t.Fatalf("%s: replayed %v (fallback %q), the server gave %v", name, replayed, rp.Fallback, served)
		}
	}
	check("stored vectors", r.g.memory)
	// A copy with no stored vectors: the replay embeds every piece itself.
	store, _ := r.g.memory.Store()
	copyPath := filepath.Join(t.TempDir(), "signet.db")
	if _, err := store.DB().Writer().Exec("VACUUM INTO ?", copyPath); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", copyPath)
	if err == nil {
		_, err = raw.Exec("DELETE FROM embeddings")
		raw.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	m, err := memory.OpenReadOnlyServiceDB(copyPath, memory.DBOptions{LocalDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	before := len(r.sent(embedder.EmbeddingGemma.RecordPrefix))
	check("embedded afresh", m)
	if after := len(r.sent(embedder.EmbeddingGemma.RecordPrefix)); after-before != len(r.ids) {
		t.Fatalf("the replay embedded %d records afresh, want %d", after-before, len(r.ids))
	}
	// The prompt's embedding refused: a fallback, listing today's picks.
	r.setMode("fail_text", "query:")
	r.setMode("fail_status", 503)
	rp, err := ReplayPrompt(context.Background(), r.g.memory, r.s.embed.Client(), r.s.embed.Version(), prompt, nil)
	if err != nil {
		t.Fatal(err)
	}
	var rules, picked []string
	for _, line := range strings.Split(r.rules(prompt), "\n") {
		for summary, id := range r.ids {
			if strings.HasPrefix(line, "- "+summary+":") {
				rules = append(rules, id)
			}
		}
	}
	for _, o := range rp.Picks {
		picked = append(picked, o.RecordID)
	}
	if rp.Fallback != fallbackError || len(rules) == 0 || !slices.Equal(picked, rules) || len(rp.Kept)+len(rp.Added) != 0 {
		t.Fatalf("a refused prompt replayed %+v; the rules give %v", rp, rules)
	}
}

// The replay lists #264's records among today's picks, marked, after the
// first pass's, and keeps what the server keeps; capitalised, the first
// pass finds them and none is marked (#478 code round 2, acceptance 3).
func TestReplayShows264Picks(t *testing.T) {
	records := []gateRecord{
		{"Offsite drill log", strings.Repeat("Ran kopia against the bucket. ", 20), 0.40, ""},
		{"Kopia backup schedule", "Snapshots the NAS nightly to the offsite bucket.", 0.40, ""},
		{"Kopia retention", "Keep 14 daily and 8 weekly snapshots.", 0.40, ""},
		{"Kopia repository password", "Stored in the password manager under the NAS entry.", 0.40, ""},
	}
	for i := range 30 {
		records = append(records, gateRecord{fmt.Sprintf("Session notes %d", i), "Checked the garden, the shed and the kitchen lights again this year.", 0.05, ""})
	}
	r := newGateRig(t, records, nil)
	r.waitFilled()
	kopia := []string{r.ids["Kopia backup schedule"], r.ids["Kopia retention"], r.ids["Kopia repository password"]}
	for _, c := range []struct {
		prompt string
		marked int
	}{{"kopia or borg?", 3}, {"Kopia or Borg?", 0}} {
		// The server first: asking sets the fake's vector for the prompt.
		var served []string
		for _, line := range strings.Split(r.ask(c.prompt), "\n") {
			for summary, id := range r.ids {
				if strings.HasPrefix(line, "- "+summary+":") {
					served = append(served, id)
				}
			}
		}
		rp, err := ReplayPrompt(context.Background(), r.g.memory, r.s.embed.Client(), r.s.embed.Version(), c.prompt, nil)
		if err != nil {
			t.Fatal(err)
		}
		var picked, marked, kept []string
		for _, o := range rp.Picks {
			picked = append(picked, o.RecordID)
			if o.EitherOr {
				marked = append(marked, o.RecordID)
			}
		}
		for _, o := range append(rp.Kept, rp.Added...) {
			kept = append(kept, o.RecordID)
		}
		for _, id := range kopia {
			if !slices.Contains(picked, id) {
				t.Fatalf("%q: picks %v lack %s", c.prompt, picked, id)
			}
		}
		if len(marked) != c.marked || c.marked > 0 && (picked[0] != r.ids["Offsite drill log"] || !slices.Equal(picked[1:], marked)) {
			t.Fatalf("%q: picks %v, marked as #264's %v, want %d marked after the first pass's", c.prompt, picked, marked, c.marked)
		}
		if !slices.Equal(kept, served) || rp.Fallback != "" {
			t.Fatalf("%q: replay kept %v (fallback %q), the server gave %v", c.prompt, kept, rp.Fallback, served)
		}
	}
}
