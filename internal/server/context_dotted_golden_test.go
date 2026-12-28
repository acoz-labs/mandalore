package server

// memory_context's answers to prompts with dotted names, for the comparison
// with v4.1.0 (#473 acceptance 6): record search and memory_compile look up
// a dotted name's main part, per-prompt recall doesn't.
// bin/context-golden-4.1.0 copies this file, unchanged, into a v4.1.0
// worktree and runs TestRecordDottedGolden there, so it uses only code
// v4.1.0 has.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
)

const goldenDotted = "testdata/context-dotted-from-4.1.0.golden"

// dottedRecords hold the main parts of dottedNames and never a whole name,
// so an answer that looked main parts up would change.
func dottedRecords() []gateRecord {
	out := []gateRecord{
		{"Quillmarsh renewal", "Quillmarsh renews every May.", 0.46, ""},
		{"Fernhollow mirror host", "The Fernhollow mirror runs on the small host.", 0.45, ""},
		{"Examplefile layout", "Examplefile holds the start-up order.", 0.38, ""},
		{"Main street parking", "Park behind the main gate.", 0.30, ""},
		{"Readme wording", "The readme opens with one plain sentence.", 0.25, ""},
		{"Fishing net", "The net hangs in the shed.", 0.10, ""},
	}
	for i := range 30 { // IDF needs a signet of realistic size
		out = append(out, gateRecord{fmt.Sprintf("Session notes %d", i), "Checked the garden, the shed and the kitchen lights again this year.", 0.05, ""})
	}
	return out
}

func dottedPrompts() []string {
	var out []string
	for _, n := range []string{"quillmarsh.net", "www.quillmarsh.net", "fernhollow.co.uk", "examplefile.go", "main.go", "readme.md"} {
		out = append(out, n, "What is "+n+"?", "Please check whether "+n+" needs a renewal before the shed is painted.")
	}
	return append(out, "quillmarsh.net or fernhollow.net?", "Does main.go link to readme.md?", "quillmarsh", "net", "4.0.1")
}

// dottedAnswers are the answers with the gate off, on, and fallen back,
// one line each: the mode, the prompt and the SHA-256 of the text.
func dottedAnswers(t *testing.T) []string {
	t.Helper()
	var out []string
	run := func(mode string, answer func(prompt string) string) {
		seen := map[string]string{}
		given := map[string]bool{}
		for _, p := range dottedPrompts() {
			text := normalise(answer(p), seen)
			sum := sha256.Sum256([]byte(text))
			given[hex.EncodeToString(sum[:])] = true
			out = append(out, mode+" "+strings.ReplaceAll(p, " ", "_")+" "+hex.EncodeToString(sum[:]))
		}
		if len(given) < 2 {
			t.Fatalf("%s: every prompt gets the same answer", mode)
		}
	}
	var writes []memory.Write
	for _, r := range dottedRecords() {
		writes = append(writes, synthWrite(r.summary, r.body))
	}
	m, _ := contextService(t, writes...)
	run("off", func(p string) string {
		r, err := memoryContext(m, ContextInput{Event: "prompt", Prompt: p}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r.text
	})
	on := newGateRig(t, dottedRecords(), nil)
	on.waitFilled()
	run("on", on.ask)
	if st := on.status(); st.FellBack != 0 {
		t.Fatalf("the gate fell back: %+v", st)
	}
	back := newGateRig(t, dottedRecords(), map[string]any{"slow_start_ms": 60000})
	run("fallen-back", back.ask)
	if st := back.status(); st.FellBack != int64(len(dottedPrompts())) {
		t.Fatalf("the gate answered: %+v", st)
	}
	return out
}

// TestRecordDottedGolden writes goldenDotted from the code it runs in:
// bin/context-golden-4.1.0 runs it at v4.1.0.
func TestRecordDottedGolden(t *testing.T) {
	if os.Getenv("MANDALORE_RECORD_DOTTED_GOLDEN") == "" {
		t.Skip("bin/context-golden-4.1.0 sets MANDALORE_RECORD_DOTTED_GOLDEN")
	}
	if err := os.WriteFile(goldenDotted, []byte(strings.Join(dottedAnswers(t), "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}
