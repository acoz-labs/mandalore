package embedder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
)

// The model is chosen by the file's pinned hash alone (#478): an endpoint,
// even one naming embeddinggemma, and any other hash get Qwen3's settings.
func TestSettingsByModelIdentity(t *testing.T) {
	gemma := Config{Binary: "/b", Model: "/m.gguf", ModelSHA256: EmbeddingGemmaSHA256}
	if got := gemma.Settings(); got.Name != EmbeddingGemma.Name || got.Dimensions != 768 || got.Pooling != "mean" || got.Context != 2048 {
		t.Fatalf("gemma's hash got %+v", got)
	}
	for _, c := range []Config{
		{Binary: "/b", Model: "/m.gguf", ModelSHA256: Qwen3SHA256},
		{Binary: "/b", Model: "/embeddinggemma-300M-Q8_0.gguf", ModelSHA256: strings.Repeat("a", 64)},
		{Endpoint: "unix:///tmp/e.sock", ModelVersion: "embeddinggemma-300M-Q8_0@sha256:" + EmbeddingGemmaSHA256},
	} {
		if got := c.Settings(); got.Name != Qwen3.Name || c.IsEmbeddingGemma() {
			t.Errorf("%+v got %s", c, got.Name)
		}
	}
	// Qwen3's settings are 4.0.2's constants.
	if Qwen3.Dimensions != 1024 || Qwen3.Context != 8192 || Qwen3.Slots != 3 || Qwen3.Pooling != "last" || Qwen3.QueryPrefix != QueryInstruction || Qwen3.RecordPrefix != "" || Qwen3.Cuts != nil {
		t.Fatalf("Qwen3 changed: %+v", Qwen3)
	}
}

// Qwen3's llama-server arguments are 4.0.2's, byte for byte; embeddinggemma
// gets mean pooling, four slots of 2,048 tokens.
func TestSupervisorArgsPerModel(t *testing.T) {
	qwen := &Supervisor{cfg: Config{Binary: "/bin/llama-server", Model: "/m/q.gguf", ModelSHA256: Qwen3SHA256}, socket: "/s/embed.sock"}
	want402 := []string{"--model", "/m/q.gguf", "--embedding", "--pooling", "last", "--ctx-size", "24576", "--parallel", "3",
		"--batch-size", "8192", "--ubatch-size", "8192", "--host", "/s/embed.sock", "--no-webui", "--offline", "--log-disable"}
	if got := qwen.args(); !slices.Equal(got, want402) {
		t.Errorf("Qwen3's arguments:\n got %q\nwant %q", got, want402)
	}
	gemma := &Supervisor{cfg: Config{Binary: "/bin/llama-server", Model: "/m/g.gguf", ModelSHA256: EmbeddingGemmaSHA256}, socket: "/s/embed.sock"}
	want := []string{"--model", "/m/g.gguf", "--embedding", "--pooling", "mean", "--ctx-size", "8192", "--parallel", "4",
		"--batch-size", "2048", "--ubatch-size", "2048", "--host", "/s/embed.sock", "--no-webui", "--offline", "--log-disable"}
	if got := gemma.args(); !slices.Equal(got, want) {
		t.Errorf("embeddinggemma's arguments:\n got %q\nwant %q", got, want)
	}
}

// An item's text is the record prefix and the text, cut to 7,000 bytes
// with the prefix counted, then 4,000 and 2,500; a shorter text goes whole.
// Qwen3 embeds the text as it is, at one step only.
func TestItemTextCuts(t *testing.T) {
	g := EmbeddingGemma
	short := strings.Repeat("a", 6000)
	if got, ok := g.ItemText(short, 0); !ok || got != "title: none | text: "+short {
		t.Fatalf("a 6,000-byte text wasn't sent whole with its prefix")
	}
	near := strings.Repeat("b", 6990) // over 7,000 only with the prefix
	if got, _ := g.ItemText(near, 0); len(got) != 7000 || !strings.HasPrefix(got, "title: none | text: ") {
		t.Fatalf("6,990 bytes plus the prefix gave %d bytes", len(got))
	}
	long := strings.Repeat("é", 5000) // two bytes a rune
	for step, want := range []int{7000, 4000, 2500} {
		got, ok := g.ItemText(long, step)
		if !ok || len(got) > want || len(got) < want-1 || !utf8.ValidString(got) {
			t.Fatalf("step %d: %d bytes, valid %v", step, len(got), utf8.ValidString(got))
		}
	}
	if _, ok := g.ItemText(long, 3); ok {
		t.Fatal("a fourth cut")
	}
	if got, ok := Qwen3.ItemText(long, 0); !ok || got != long {
		t.Fatal("Qwen3 changed the text")
	}
	if _, ok := Qwen3.ItemText(long, 1); ok {
		t.Fatal("Qwen3 has a second cut")
	}
}

// llama.cpp b12909's refusal of a too-long input is recognised by its
// message, though it is a 500; other failures are not refusals.
func TestTooLongRefusal(t *testing.T) {
	b12909 := `{"error":{"code":500,"message":"input (13898 tokens) is too large to process. increase the physical batch size (current batch size: 2048)","type":"server_error"}}`
	for body, want := range map[string]bool{
		b12909: true,
		`{"error":{"code":400,"message":"the request exceeds the available context size","type":"exceed_context_size_error"}}`: true,
		`{"error":{"code":500,"message":"something else","type":"server_error"}}`:                                              false,
		``:           false,
		`not json`:   false,
		`{"data":1}`: false,
	} {
		if got := tooLong([]byte(body)); got != want {
			t.Errorf("%q: %v, want %v", body, got, want)
		}
	}
}

// Through the fake: embeddinggemma's queries carry its query prefix and
// never Qwen3's instruction, and its vectors have 768 values; Qwen3's
// requests are as before. A too-long refusal comes back as TooLong, a 503
// and a lost connection don't.
func TestRequestShapePerModel(t *testing.T) {
	for _, m := range []Model{Qwen3, EmbeddingGemma} {
		t.Run(m.Name, func(t *testing.T) {
			dir := embedtest.ShortDir(t)
			inputs := filepath.Join(dir, "inputs")
			mode := map[string]any{"inputs": inputs, "refuse_over": 5000, "fail_text": "FAIL-503", "fail_status": 503}
			c, stop := fakeClient(t, dir, m, mode)
			defer stop()
			ctx := context.Background()
			q, err := c.Query(ctx, "which tomato variety?")
			if err != nil || len(q) != m.Dimensions {
				t.Fatalf("query: %d values, %v", len(q), err)
			}
			text, _ := m.ItemText("Tomatoes\nSungold, in the orchard bed.", 0)
			if _, err := c.Embed(ctx, []string{text}); err != nil {
				t.Fatal(err)
			}
			_, err = c.Embed(ctx, []string{strings.Repeat("x", 6000)})
			if !TooLong(err) {
				t.Fatalf("a refused input: %v", err)
			}
			_, err = c.Embed(ctx, []string{"FAIL-503"})
			if err == nil || TooLong(err) {
				t.Fatalf("a 503 read as %v", err)
			}
			// A 500 without the refusal's wording isn't too long: only the
			// message says so (the reviewer's E01b).
			mode["fail_text"], mode["fail_status"] = "FAIL-500", 500
			rawMode, _ := json.Marshal(mode)
			os.WriteFile(filepath.Join(dir, "llama-server.mode"), rawMode, 0o600)
			_, err = c.Embed(ctx, []string{"FAIL-500"})
			var status *HTTPError
			if !errors.As(err, &status) || status.Status != 500 || TooLong(err) {
				t.Fatalf("a plain 500 read as %v", err)
			}
			raw, _ := os.ReadFile(inputs)
			var got []string
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				var s string
				json.Unmarshal([]byte(line), &s)
				got = append(got, s)
			}
			wantQuery := QueryInstruction + "which tomato variety?"
			wantItem := "Tomatoes\nSungold, in the orchard bed."
			if m.Name == EmbeddingGemma.Name {
				wantQuery = "task: search result | query: which tomato variety?"
				wantItem = "title: none | text: " + wantItem
			}
			if len(got) < 2 || got[0] != wantQuery || got[1] != wantItem {
				t.Fatalf("sent %q, want %q then %q", got, wantQuery, wantItem)
			}
		})
	}
}

// fakeClient starts the fake llama-server for model m with mode and returns
// a client to it.
func fakeClient(t *testing.T, dir string, m Model, mode map[string]any) (*Client, func()) {
	t.Helper()
	model := filepath.Join(dir, "model.gguf")
	os.WriteFile(model, []byte("synthetic"), 0600)
	sum := sha256.Sum256([]byte("synthetic"))
	sha := hex.EncodeToString(sum[:])
	if m.Name == EmbeddingGemma.Name {
		t.Cleanup(PinEmbeddingGemmaForTest(sha))
	}
	s, err := NewSupervisor(&Config{Binary: embedtest.Binary(t, dir, mode), Model: model, ModelSHA256: sha}, filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(dir, "state"), 0700)
	s.Start()
	deadline := time.Now().Add(10 * time.Second)
	for s.Client() == nil {
		if time.Now().After(deadline) {
			t.Fatalf("fake not up: %+v", s.Status())
		}
		time.Sleep(10 * time.Millisecond)
	}
	return s.Client(), s.Stop
}

// A reload swaps a fresh matrix in whole: until Replace a search sees the
// old vectors, and Sets and Removes made meanwhile survive the swap; a
// failed reload (EndReload) keeps the matrix and stops the log (#478).
func TestMatrixReplaceKeepsChangesMadeMeanwhile(t *testing.T) {
	vec := func(i int) []float32 { v := make([]float32, 4); v[i] = 1; return v }
	q := vec(0)
	m := NewMatrix(4)
	m.Set("a", "sha-a", "", vec(0))
	m.Set("b", "sha-b", "", vec(1))
	m.BeginReload()
	fresh := NewMatrix(4)
	fresh.Set("a", "sha-a", "", vec(0))
	fresh.Set("b", "sha-b", "", vec(1))
	fresh.Set("d", "sha-d", "", vec(0))
	m.Set("b", "sha-b2", "", vec(0)) // the worker re-embeds b
	m.Set("c", "sha-c", "", vec(0))  // and embeds a new c
	m.Remove("a")                    // and a goes
	if _, _, ok := m.Score(q, "d"); ok {
		t.Fatal("the fresh matrix showed before Replace")
	}
	m.Replace(fresh)
	for id, want := range map[string]string{"b": "sha-b2", "c": "sha-c", "d": "sha-d"} {
		if s, sha, ok := m.Score(q, id); !ok || sha != want || s < 0.99 {
			t.Errorf("%s: %v %q %v, want %q at 1", id, s, sha, ok, want)
		}
	}
	if _, _, ok := m.Score(q, "a"); ok || m.Len() != 3 {
		t.Errorf("after Replace: a present %v, %d vectors", ok, m.Len())
	}
	m.BeginReload()
	m.Set("e", "sha-e", "", vec(2))
	m.EndReload()
	m.Replace(NewMatrix(4))
	if m.Len() != 0 {
		t.Errorf("a Set before EndReload was replayed: %d vectors", m.Len())
	}
}
