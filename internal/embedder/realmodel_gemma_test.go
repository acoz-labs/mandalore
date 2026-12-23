package embedder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestRealModelGemma checks the meaning gate's embedder against the real
// llama.cpp b12909 and embeddinggemma-300M Q8_0 from bin/fetch-embedder
// --model embeddinggemma (#478). It is opt-in and never part of bin/ci:
//
//	MANDALORE_EMBEDDER_BINARY=… MANDALORE_EMBEDDER_MODEL=… MANDALORE_EMBEDDER_SHA256=… \
//	  go test -count=1 -run TestRealModelGemma -v ./internal/embedder
//
// A llama-server started by hand on loopback, with embeddinggemma's flags,
// is the reference: its /v1/embeddings answer for hand-built prefixed texts,
// normalised here. The supervised server's scores, through the client the
// gate uses, must match it within 2e-4. It also asserts b12909's too-long
// wording, so a llama.cpp build that changes it fails here, and that the
// cuts go 7,000, 4,000, 2,500 bytes only as the model refuses.
func TestRealModelGemma(t *testing.T) {
	bin, model, sum := os.Getenv("MANDALORE_EMBEDDER_BINARY"), os.Getenv("MANDALORE_EMBEDDER_MODEL"), os.Getenv("MANDALORE_EMBEDDER_SHA256")
	if bin == "" || model == "" || sum == "" {
		t.Skip("opt-in: set MANDALORE_EMBEDDER_BINARY, MANDALORE_EMBEDDER_MODEL and MANDALORE_EMBEDDER_SHA256 (bin/fetch-embedder --model embeddinggemma prints them)")
	}
	if sum != EmbeddingGemmaSHA256 {
		t.Skip("MANDALORE_EMBEDDER_SHA256 isn't embeddinggemma-300M Q8_0's")
	}
	dir := shortDir(t)
	s, err := NewSupervisor(&Config{Binary: bin, Model: model, ModelSHA256: sum}, filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(dir, "state"), 0o700)
	s.Logf = t.Logf
	s.Start()
	defer s.Stop()
	deadline := time.Now().Add(3 * time.Minute)
	for !s.Status().Up {
		if time.Now().After(deadline) || s.Status().Refused {
			t.Fatalf("not up: %+v", s.Status())
		}
		time.Sleep(100 * time.Millisecond)
	}
	c := s.Client()
	if c.Model().Name != EmbeddingGemma.Name {
		t.Fatalf("supervised with %s's settings", c.Model().Name)
	}
	ref := startReference(t, bin, model)

	records := []string{
		"Garden beds\nThe vegetable garden uses raised cedar beds, 1.2 m wide.",
		"Kettle\nThe kettle is descaled monthly with citric acid.",
		"Release freeze\nCode freeze starts November 14; only release blockers merge after it.",
		"Mail archive\nMail older than two years moves to the Archive folder each January.",
		"Bike tyres\nThe road bike's tyres run at 6 bar; the commuter's at 4.5.",
		"Compost rota\nThe compost is turned on Sundays and watered when dry.",
		"Backup drill\nA restore drill runs on the first Monday of each quarter.",
		"Orchard ladder\nThe orchard ladder hangs on the north wall of the shed.",
		"Tea preference\nGreen tea in the morning, no milk; black tea after lunch.",
		"Printer toner\nSpare toner for the office printer is in the hall cupboard.",
		"Meeting notes\nWeekly planning notes go in the shared folder, newest first.",
		"Seed order\nTomato and bean seeds are ordered in February from the co-op.",
	}
	prompts := []string{
		"What do we build the vegetable beds out of?",
		"When can we stop merging features this quarter?",
		"How old does email get before it's archived?",
		"What pressure do the bike tyres need?",
		"Where is the spare toner?",
		"Which tea does the user like in the morning?",
	}
	var items []string
	for _, r := range records {
		text, _ := EmbeddingGemma.ItemText(r, 0)
		items = append(items, text)
	}
	got, err := c.Embed(context.Background(), items[:2])
	if err != nil {
		t.Fatal(err)
	}
	for i := 2; i < len(items); i += BatchSize {
		v, err := c.Embed(context.Background(), items[i:min(i+BatchSize, len(items))])
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, v...)
	}
	// The reference gets the texts built by hand, not by ItemText.
	var handItems []string
	for _, r := range records {
		handItems = append(handItems, "title: none | text: "+r)
	}
	want := ref.embed(t, handItems)
	worst := 0.0
	for qi, p := range prompts {
		qv, err := c.Query(context.Background(), p)
		if err != nil {
			t.Fatal(err)
		}
		rq := ref.embed(t, []string{"task: search result | query: " + p})[0]
		best, bestScore := 0, -2.0
		for i := range records {
			a, b := dot32(qv, got[i]), dot64(rq, want[i])
			worst = math.Max(worst, math.Abs(a-b))
			if a > bestScore {
				best, bestScore = i, a
			}
		}
		t.Logf("prompt %d: best %q at %.4f", qi, strings.SplitN(records[best], "\n", 2)[0], bestScore)
	}
	t.Logf("largest score difference from the reference: %.6f", worst)
	if worst > 2e-4 {
		t.Fatalf("scores differ from llama-server's own by up to %.6f, over 2e-4", worst)
	}

	// b12909's refusal of an input over the batch, by its wording.
	long := strings.Repeat("zq7 ", 2500) // well over 2,048 tokens in 10,000 bytes
	status, body := ref.raw(t, []string{long})
	if status != http.StatusInternalServerError || !tooLongMessage.Match(messageOf(body)) || !tooLong(body) {
		t.Fatalf("b12909's too-long answer changed: %d %s", status, body)
	}
	if _, err := c.Embed(context.Background(), []string{long}); !TooLong(err) {
		t.Fatalf("the client didn't read the refusal as too long: %v", err)
	}

	// The cut each text needs: dense text that fits only at 4,000 or 2,500
	// bytes, or not even then, and prose that fits at 7,000.
	for _, tc := range []struct {
		name, text string
		step       int // the first cut accepted; 3: none
	}{
		{"prose", strings.Repeat("The garden beds are cedar and the paths are gravel. ", 200), 0},
		// About 2,340 tokens at 7,000 bytes, 1,340 at 4,000.
		{"dense", strings.Repeat("cedar q7 ", 1000), 1},
		// About 4,010 tokens at 7,000 bytes, 2,290 at 4,000, 1,430 at 2,500.
		{"denser", strings.Repeat("q7 ", 3000), 2},
		{"densest", strings.Repeat("7", 9000), 3},
	} {
		step := 0
		for ; step < 3; step++ {
			text, _ := EmbeddingGemma.ItemText(tc.text, step)
			if _, err := c.Embed(context.Background(), []string{text}); err == nil {
				break
			} else if !TooLong(err) {
				t.Fatalf("%s at step %d: %v", tc.name, step, err)
			}
		}
		t.Logf("%s: accepted at step %d", tc.name, step)
		if step != tc.step {
			t.Errorf("%s: accepted at step %d, want %d", tc.name, step, tc.step)
		}
	}
}

func dot32(a, b []float32) float64 {
	var s float64
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

func dot64(a, b []float64) float64 {
	var s float64
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

func messageOf(body []byte) []byte {
	var r struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	json.Unmarshal(body, &r)
	return []byte(r.Error.Message)
}

// reference is a llama-server started by hand on a loopback port.
type reference struct{ url string }

func startReference(t *testing.T, bin, model string) *reference {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	cmd := exec.Command(bin, "--model", model, "--embedding", "--pooling", "mean", "--ctx-size", "8192", "--parallel", "4",
		"--batch-size", "2048", "--ubatch-size", "2048", "--host", "127.0.0.1", "--port", fmt.Sprint(port), "--no-webui", "--offline", "--log-disable")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGTERM); cmd.Wait() })
	r := &reference{url: fmt.Sprintf("http://127.0.0.1:%d", port)}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		resp, err := http.Get(r.url + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return r
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the reference llama-server didn't come up")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (r *reference) raw(t *testing.T, input []string) (int, []byte) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"input": input})
	resp, err := http.Post(r.url+"/v1/embeddings", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// embed is the reference's vectors for input, normalised here.
func (r *reference) embed(t *testing.T, input []string) [][]float64 {
	t.Helper()
	status, body := r.raw(t, input)
	if status != http.StatusOK {
		t.Fatalf("reference: %d %s", status, body)
	}
	var out struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	vecs := make([][]float64, len(input))
	for _, d := range out.Data {
		var n float64
		for _, x := range d.Embedding {
			n += x * x
		}
		n = math.Sqrt(n)
		v := make([]float64, len(d.Embedding))
		for i, x := range d.Embedding {
			v[i] = x / n
		}
		vecs[d.Index] = v
	}
	return vecs
}
