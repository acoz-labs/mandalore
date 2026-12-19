package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// goldenUnchanged holds every answer TestCallsUnchangedFromBase records,
// from the code this branch started from (#392 acceptance 5).
const goldenUnchanged = "testdata/unchanged-from-base.golden"

var (
	// newIDs are IDs a build mints: a prefix and a lowercase ULID, or the
	// 2.x shape, a word and 32 hex digits.
	newIDs = regexp.MustCompile(`\b[a-z]{2,10}-(?:[0-9a-hjkmnp-tv-z]{26}|[0-9a-f]{32})\b`)
	// rfc3339 and nanos are times: written, or Unix nanoseconds.
	rfc3339 = regexp.MustCompile(`\b\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)`)
	nanos   = regexp.MustCompile(`\b1[6-9]\d{17}\b`)
)

// normalise replaces each minted ID by its first-seen placeholder and every
// time by <time>, so two runs of the same calls answer the same bytes.
func normalise(text string, seen map[string]string) string {
	text = newIDs.ReplaceAllStringFunc(text, func(id string) string {
		if p, ok := seen[id]; ok {
			return p
		}
		p := fmt.Sprintf("<%s-%d>", id[:strings.IndexByte(id, '-')], len(seen)+1)
		seen[id] = p
		return p
	})
	return nanos.ReplaceAllString(rfc3339.ReplaceAllString(text, "<time>"), "<time>")
}

// Acceptance 5 (#392): every 3.1 call that doesn't use links answers as
// the base did. The answers of every served tool, through everyToolCall,
// and of reads and refusals on records with no links, are compared with
// the golden file recorded from the base before any link code. signet_status
// and creed_get are left out: they are the requester's accepted exceptions
// (plan.md, [A]). MANDALORE_UPDATE_GOLDEN=1 rewrites the file.
// Re-recorded for #419, one canvas a bounty: everyToolCall's puck_save
// saves a board, and its later puck_save in the same bounty returns that
// canvas, so puck_render draws it and bounty_prime lists it alone.
// Re-recorded for #441, as 4.0 has no canvas: the puck_save and
// puck_render calls and answers are gone; both bounty_prime answers
// lose their pucks list; get's unknown-ID message no longer names a
// puck; and every placeholder after the removed puck_save is three
// lower, the IDs its puck, block and version took.
func TestCallsUnchangedFromBase(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "unchanged")
	nameBounties(t, sig, "garden")
	srv, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	seen := map[string]string{}
	var out strings.Builder
	record := func(name string, args map[string]any, text string) {
		in, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "== %s %s\n%s\n", name, normalise(string(in), seen), normalise(text, seen))
	}
	run := func(name string, args map[string]any) map[string]any {
		_, text := call(t, session, name, args)
		record(name, args, text)
		var v struct {
			Result map[string]any `json:"result"`
		}
		_ = json.Unmarshal([]byte(text), &v)
		return v.Result
	}
	for _, c := range everyToolCall(t, srv, session) {
		if c.name == "memory_link" || c.name == "memory_compile" || c.name == "upkeep_changes" {
			continue // a call that uses links (#392), and tools the base lacked (#393, #415)
		}
		args := c.args()
		if c.name == "signet_status" || c.name == "creed_get" {
			continue
		}
		run(c.name, args)
	}
	second := run("memory_save", saveArgs("unchanged-request-001", "Plum trees are pruned in summer"))
	id, _ := second["record_id"].(string)
	run("get", map[string]any{"id": id})
	run("search", map[string]any{"query": "plum trees pruned"})
	run("search", map[string]any{"query": "cedar", "in": []any{"record", "journal"}})
	run("bounty_prime", map[string]any{"scope": map[string]any{"kind": "project", "id": "garden"}})
	run("memory_context", map[string]any{"event": "prompt", "prompt": "When are plum trees pruned?", "shape": "text"})
	// Refusals and a stored receipt.
	run("memory_save", saveArgs("unchanged-request-001", "Plum trees are pruned in summer"))
	run("memory_save", saveArgs("unchanged-request-001", "A changed retry"))
	bad := saveArgs("unchanged-request-002", "No basis")
	delete(bad["record"].(map[string]any), "basis")
	run("memory_save", bad)
	run("get", map[string]any{"id": "rec-00000000000000000000000000"})
	run("get", map[string]any{"id": id, "limit": 0})
	run("search", map[string]any{"query": "plum", "limit": 51})

	got := out.String()
	if os.Getenv("MANDALORE_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(filepath.FromSlash(goldenUnchanged), []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(filepath.FromSlash(goldenUnchanged))
	if err != nil {
		t.Fatal(err)
	}
	want := withoutEmptyProposals(string(raw))
	if got != want {
		g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
		for i := range max(len(g), len(w)) {
			var gl, wl string
			if i < len(g) {
				gl = g[i]
			}
			if i < len(w) {
				wl = w[i]
			}
			if gl != wl {
				t.Fatalf("answers differ from the base at line %d:\ngot:  %s\nwant: %s", i+1, gl, wl)
			}
		}
	}
}

// withoutEmptyProposals is a base answer as 3.4 gives it: bounty_prime
// lists proposals only while any remain open (#415), the one difference
// it accepts.
func withoutEmptyProposals(answer string) string {
	return strings.ReplaceAll(answer, `"proposals":[],`, "")
}
