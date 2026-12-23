package server

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// TestMeaningGateLatency measures what the meaning gate adds to a prompt
// (#478 acceptance 7: under 100 ms at p95 over gate off with no embedder),
// with the real llama.cpp b12909 and embeddinggemma-300M Q8_0. Opt-in, on
// an idle machine, never in bin/ci:
//
//	MANDALORE_GATE_TIMING=1 MANDALORE_EMBEDDER_BINARY=… MANDALORE_EMBEDDER_MODEL=… \
//	MANDALORE_EMBEDDER_SHA256=… go test -count=1 -run TestMeaningGateLatency -v ./internal/server
//
// Three started servers over copies of one 1,000-record synthetic signet
// answer memory_context over MCP, interleaved per prompt, each prompt in a
// fresh session: gate on with embeddinggemma; gate off with no embedder (the
// baseline the bound uses); gate off with embeddinggemma (which already
// embeds every prompt for fusion, so it hides the gate's largest cost). It
// also reports search's p95 with embeddinggemma up against no embedder.
func TestMeaningGateLatency(t *testing.T) {
	bin, model, sum := os.Getenv("MANDALORE_EMBEDDER_BINARY"), os.Getenv("MANDALORE_EMBEDDER_MODEL"), os.Getenv("MANDALORE_EMBEDDER_SHA256")
	if os.Getenv("MANDALORE_GATE_TIMING") == "" || bin == "" || model == "" || sum != embedder.EmbeddingGemmaSHA256 {
		t.Skip("opt-in: MANDALORE_GATE_TIMING=1 and MANDALORE_EMBEDDER_* for embeddinggemma (bin/fetch-embedder --model embeddinggemma)")
	}
	t.Logf("load average before: %s", loadAverage())
	sig := testfixture.NewServerSignet(t, "latency")
	m := openSignetService(t, sig)
	t0 := time.Now()
	topics := latencySignet(t, m)
	m.Close()
	t.Logf("1,000 records saved in %s", time.Since(t0).Round(time.Second))

	embed := &embedder.Config{Binary: bin, Model: model, ModelSHA256: sum}
	start := func(db string, withEmbedder, gate bool) (*Server, *sdk.ClientSession) {
		c := testConfig(t, testfixture.ServerSignet{Database: db, SignetID: sig.SignetID, DeviceID: sig.DeviceID})
		c.StateDir = filepath.Join(embedtest.ShortDir(t), "state")
		os.MkdirAll(c.StateDir, 0o700)
		if withEmbedder {
			e := *embed
			c.Embedder = &e
		}
		if gate {
			c.Gate = &GateConfig{Kind: gateMeaning}
		}
		s, h, _ := startServer(t, c)
		return s, connect(t, h, "/mcp", writeToken)
	}
	copyOf := func(src string) string {
		dir := filepath.Join(t.TempDir(), "signet")
		os.MkdirAll(dir, 0o700)
		dst := filepath.Join(dir, "signet.db")
		svc := openSignetService(t, testfixture.ServerSignet{Database: src, SignetID: sig.SignetID, DeviceID: sig.DeviceID})
		store, _ := svc.Store()
		if _, err := store.DB().Writer().Exec("VACUUM INTO ?", dst); err != nil {
			t.Fatal(err)
		}
		svc.Close()
		return dst
	}
	offDB := copyOf(sig.Database)
	t1 := time.Now()
	on, onSession := start(sig.Database, true, true)
	var g *signet
	for _, x := range on.signets {
		g = x
	}
	eventually(t, 10*time.Minute, "the first fill", func() bool { return g.gateState() == "on" })
	t.Logf("first fill in %s; %d vectors", time.Since(t1).Round(time.Second), g.matrix.Len())
	// The gemma-up baseline starts from the filled vectors.
	upDB := copyOf(sig.Database)
	up, upSession := start(upDB, true, false)
	for _, x := range up.signets {
		eventually(t, 5*time.Minute, "the baseline's vectors", func() bool { _, q := vectorCount(t, up, up.embed.Version()); return x.matrix.Len() > 0 && q == 0 })
	}
	_, offSession := start(offDB, false, false)

	prompts := latencyPrompts(topics)
	type timing struct{ on, off, up time.Duration }
	times := make([]timing, len(prompts))
	ask := func(session *sdk.ClientSession, sid, prompt string) time.Duration {
		t0 := time.Now()
		call(t, session, "memory_context", map[string]any{"event": "prompt", "prompt": prompt, "shape": "text", "session": sid})
		return time.Since(t0)
	}
	for _, s := range []*sdk.ClientSession{onSession, offSession, upSession} {
		ask(s, "warm", "warm the read cache") // first-call costs out of the figures
	}
	for i, p := range prompts {
		sid := fmt.Sprintf("latency-%d", i)
		// Rotated, so no server always goes first.
		for k := range 3 {
			switch (i + k) % 3 {
			case 0:
				times[i].on = ask(onSession, sid, p)
			case 1:
				times[i].off = ask(offSession, sid, p)
			case 2:
				times[i].up = ask(upSession, sid, p)
			}
		}
	}
	pick := func(f func(timing) time.Duration) []time.Duration {
		out := make([]time.Duration, len(times))
		for i, x := range times {
			out[i] = f(x)
		}
		return out
	}
	onT, offT, upT := pick(func(x timing) time.Duration { return x.on }), pick(func(x timing) time.Duration { return x.off }), pick(func(x timing) time.Duration { return x.up })
	pairedOff := pick(func(x timing) time.Duration { return x.on - x.off })
	pairedUp := pick(func(x timing) time.Duration { return x.on - x.up })
	t.Logf("memory_context over %d prompts: gate on p50 %s p95 %s; off, no embedder p50 %s p95 %s; off, gemma up p50 %s p95 %s",
		len(prompts), gatePct(onT, 50), gatePct(onT, 95), gatePct(offT, 50), gatePct(offT, 95), gatePct(upT, 50), gatePct(upT, 95))
	t.Logf("paired p95: on - off(no embedder) %s; on - off(gemma up) %s", gatePct(pairedOff, 95), gatePct(pairedUp, 95))

	// How many records each prompt's recall returned, on the baseline's copy.
	svc := openSignetService(t, testfixture.ServerSignet{Database: offDB, SignetID: sig.SignetID, DeviceID: sig.DeviceID})
	var matched []int
	for _, p := range prompts {
		packets, _, _, err := recallPrompt(svc, p)
		if err != nil {
			t.Fatal(err)
		}
		ids := map[string]bool{}
		for _, pk := range packets {
			for _, r := range pk.Current {
				ids[r.RecordID] = true
			}
		}
		matched = append(matched, len(ids))
	}
	svc.Close()
	slices.Sort(matched)
	t.Logf("records recall returned per prompt (after each query's 10-record cut): median %d, p95 %d, max %d", matched[len(matched)/2], matched[len(matched)*95/100], matched[len(matched)-1])

	var searchUp, searchOff []time.Duration
	for i, p := range prompts[:140] {
		q := strings.Join(strings.Fields(p)[:min(4, len(strings.Fields(p)))], " ")
		for k := range 2 {
			session, out := upSession, &searchUp
			if (i+k)%2 == 1 {
				session, out = offSession, &searchOff
			}
			t0 := time.Now()
			call(t, session, "search", map[string]any{"query": q})
			*out = append(*out, time.Since(t0))
		}
	}
	t.Logf("search over %d queries: gemma up p50 %s p95 %s; no embedder p50 %s p95 %s", len(searchUp), gatePct(searchUp, 50), gatePct(searchUp, 95), gatePct(searchOff, 50), gatePct(searchOff, 95))
	t.Logf("load average after: %s", loadAverage())
	if d := gatePct(onT, 95) - gatePct(offT, 95); d >= 100*time.Millisecond {
		t.Errorf("gate on adds %s at p95 over gate off with no embedder", d)
	}
	if d := gatePct(pairedOff, 95); d >= 100*time.Millisecond {
		t.Errorf("gate on's paired p95 over gate off with no embedder is %s", d)
	}
}

func gatePct(ds []time.Duration, p int) time.Duration {
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[max(0, (len(s)*p+99)/100-1)].Round(100 * time.Microsecond)
}

// latencyTopic is one of the synthetic signet's subjects.
type latencyTopic struct{ name, words string }

// latencySignet saves 1,000 deterministic synthetic records over 20 topics
// and 6 scopes: bodies from 40 bytes to 8 KiB, 30 of them over 7,000 bytes,
// and some decision pairs on one subject.
func latencySignet(t *testing.T, m *memory.Service) []latencyTopic {
	t.Helper()
	topics := []latencyTopic{
		{"garden", "cedar beds compost seedlings mulch trellis"}, {"kitchen", "kettle oven pantry spices knives cutting"},
		{"bikes", "tyres chain gears saddle brakes pump"}, {"backups", "restore drill snapshot archive offsite keys"},
		{"travel", "trains tickets luggage passport hotel timetable"}, {"music", "piano scales metronome chords practice sheet"},
		{"office", "printer toner desk monitor cables chair"}, {"health", "dentist checkup vitamins sleep running stretches"},
		{"car", "service oil tyres insurance mileage battery"}, {"house", "boiler radiator gutters roof windows insulation"},
		{"reading", "novels library loans shelf notes bookmarks"}, {"finance", "budget invoices receipts savings pension statements"},
		{"pets", "vet feeding lead walks grooming vaccines"}, {"projects", "release freeze milestones reviews branches planning"},
		{"mail", "folders filters archive newsletters labels inbox"}, {"photos", "camera lenses albums prints storage edits"},
		{"cooking", "recipes bread sourdough stock roasting herbs"}, {"orchard", "apples pruning ladder blossom grafting cider"},
		{"tools", "drill saw clamps sanding workbench glue"}, {"weather", "rain gauge forecast frost wind barometer"},
	}
	rng := rand.New(rand.NewPCG(478, 1))
	scopes := []*memory.Scope{nil} // nil: the signet-wide default
	for i := range 5 {
		id := fmt.Sprintf("latency-scope-%d", i)
		if _, err := m.NameScope(memory.ScopeLabelWrite{Scope: memory.Scope{Kind: "project", ID: id}, Name: id, Description: "A synthetic scope.", Reason: "Latency fixture"}); err != nil {
			t.Fatal(err)
		}
		scopes = append(scopes, &memory.Scope{Kind: "project", ID: id})
	}
	for i := range 1000 {
		tp := topics[i%len(topics)]
		words := strings.Fields(tp.words)
		size := 40 + rng.IntN(1200)
		switch {
		case i%33 == 0 && i < 990: // 30 long records
			size = 7100 + rng.IntN(1000)
		case i%7 == 0:
			size = 1500 + rng.IntN(3000)
		}
		var body strings.Builder
		for body.Len() < size {
			fmt.Fprintf(&body, "The %s %s note %d mentions %s. ", tp.name, words[rng.IntN(len(words))], i, words[rng.IntN(len(words))])
		}
		w := memory.Write{Kind: "fact", Scope: scopes[i%len(scopes)], Summary: fmt.Sprintf("%s %s %s %d", strings.ToUpper(tp.name[:1])+tp.name[1:], words[i%len(words)], words[(i+1)%len(words)], i),
			Body: body.String()[:min(body.Len(), 8000)], Basis: "observation", Reason: "Latency fixture"}
		if i%50 == 0 { // decision pairs on one subject
			w.Kind = "decision"
			w.Summary = fmt.Sprintf("%s decision %s", tp.name, words[0])
			w.Body = fmt.Sprintf("For the %s, the %s choice is plan %d.", tp.name, words[0], i)
		}
		if _, err := m.Remember(w); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
	return topics
}

// latencyPrompts: 140 short questions, 40 of over 45 distinctive words, 30
// that match nothing and 30 of over 2,048 bytes.
func latencyPrompts(topics []latencyTopic) []string {
	rng := rand.New(rand.NewPCG(478, 2))
	var out []string
	for i := range 140 {
		tp := topics[i%len(topics)]
		w := strings.Fields(tp.words)
		out = append(out, fmt.Sprintf("What did we decide about the %s %s and %s?", tp.name, w[rng.IntN(len(w))], w[rng.IntN(len(w))]))
	}
	for i := range 40 {
		var w []string
		for j := range 50 {
			tp := topics[(i+j)%len(topics)]
			f := strings.Fields(tp.words)
			w = append(w, f[j%len(f)]+fmt.Sprint(j))
		}
		out = append(out, "Context for today: "+strings.Join(w, " "))
	}
	for i := range 30 {
		out = append(out, fmt.Sprintf("Is the zorblat quintessence frobnicated on day %d?", i))
	}
	for i := range 30 {
		tp := topics[i%len(topics)]
		out = append(out, strings.Repeat(fmt.Sprintf("Please look at the %s %s once more. ", tp.name, strings.Fields(tp.words)[0]), 70))
	}
	return out
}
