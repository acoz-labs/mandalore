package api

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// goldenUnchanged holds every answer TestCallsUnchangedFromBase records,
// from the code this branch started from (#392 acceptance 5).
const goldenUnchanged = "testdata/unchanged-from-base.golden"

var (
	// newIDs are IDs a build mints: a prefix and a lowercase ULID, or the
	// 2.x shape, a word and 32 hex digits.
	newIDs  = regexp.MustCompile(`\b[a-z]{2,10}-(?:[0-9a-hjkmnp-tv-z]{26}|[0-9a-f]{32})\b`)
	rfc3339 = regexp.MustCompile(`\b\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)`)
	nanos   = regexp.MustCompile(`\b1[6-9]\d{17}\b`)
)

// normalise replaces each minted ID by its first-seen placeholder, every
// time by <time> and the signet's path by <root>.
func normalise(text, root string, seen map[string]string) string {
	text = strings.ReplaceAll(text, root, "<root>")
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

// Acceptance 5 (#392), for `mandalore call`: every memory operation of the
// CLI's catalog, called without links on a 3.0 signet, answers as the base
// did. MANDALORE_UPDATE_GOLDEN=1 rewrites the file.
func TestCallsUnchangedFromBase(t *testing.T) {
	a := sqliteFixture(t)
	ctx := context.Background()
	root := a.service.Root()
	seen := map[string]string{}
	var out strings.Builder
	run := func(name string, in any) map[string]any {
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		env := a.Call(ctx, name, raw)
		text, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "== %s %s\n%s\n", name, normalise(string(raw), root, seen), normalise(string(text), root, seen))
		var v struct {
			Result map[string]any `json:"result"`
		}
		_ = json.Unmarshal(text, &v)
		return v.Result
	}
	garden := map[string]any{"kind": "project", "id": "garden"}
	run("memory_name_scope", map[string]any{"scope": garden, "name": "Garden", "description": "The garden.", "reason": "Named in a test"})
	run("memory_name_scope", map[string]any{"scope": map[string]any{"kind": "project", "id": "allotment"}, "name": "Allotment", "description": "The allotment.", "reason": "Named in a test"})
	rec := run("memory_remember", map[string]any{"kind": "decision", "summary": "Garden beds are cedar", "body": "Garden beds are cedar.", "basis": "user-direction", "reason": "Confirmed", "scope": garden})
	id, _ := rec["record_id"].(string)
	run("memory_remember", map[string]any{"kind": "fact", "summary": "Plum trees are pruned in summer", "body": "Plum trees are pruned in summer.", "basis": "observation", "reason": "Seen"})
	run("memory_recall", map[string]any{"query": "cedar beds"})
	run("memory_recall", map[string]any{"query": "plum", "scope": garden})
	run("memory_scopes", map[string]any{})
	run("memory_prime", map[string]any{"scope": garden})
	hist := run("memory_history", map[string]any{"record_id": id})
	run("memory_journal_append", map[string]any{"kind": "note", "summary": "Built the beds", "scope": garden})
	run("memory_journal", map[string]any{"query": "beds"})
	heads := []any{}
	if items, ok := hist["items"].([]any); ok && len(items) > 0 {
		heads = append(heads, items[0].(map[string]any)["id"])
	}
	run("memory_move", map[string]any{"record_id": id, "scope": map[string]any{"kind": "project", "id": "allotment"}, "expected_content_heads": heads, "expected_move_heads": []any{}, "reason": "Moved in a test"})
	vis := run("memory_visibility_history", map[string]any{"record_id": id})
	vheads := func() []any {
		st, _ := vis["visibility"].(map[string]any)
		v, _ := st["visibility_heads"].([]any)
		return append([]any{}, v...)
	}
	w := run("memory_withdraw", map[string]any{"record_id": id, "expected_content_heads": heads, "expected_visibility_heads": vheads(), "reason": "Withdrawn in a test"})
	run("memory_withheld", map[string]any{})
	run("memory_restore", map[string]any{"record_id": id, "expected_content_heads": heads, "expected_visibility_heads": []any{w["event_id"]}, "reason": "Restored in a test"})
	run("memory_inspect", map[string]any{})
	// Refusals.
	run("memory_remember", map[string]any{"kind": "decision", "summary": "No basis", "body": "No basis.", "reason": "Confirmed"})
	run("memory_remember", map[string]any{"kind": "decision", "summary": "Unnamed", "body": "Unnamed.", "basis": "user-direction", "reason": "Confirmed", "scope": map[string]any{"kind": "project", "id": "orchard"}})
	run("memory_history", map[string]any{"record_id": "rec-00000000000000000000000000"})
	run("memory_withdraw", map[string]any{"record_id": id, "expected_content_heads": heads, "expected_visibility_heads": []any{}, "reason": "Stale heads"})

	got := out.String()
	if os.Getenv("MANDALORE_UPDATE_GOLDEN") == "1" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.FromSlash(goldenUnchanged), []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(filepath.FromSlash(goldenUnchanged))
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		g, wl := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for i := range max(len(g), len(wl)) {
			var x, y string
			if i < len(g) {
				x = g[i]
			}
			if i < len(wl) {
				y = wl[i]
			}
			if x != y {
				t.Fatalf("answers differ from the base at line %d:\ngot:  %s\nwant: %s", i+1, x, y)
			}
		}
	}
}
