package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// goldenUnchanged32 holds the answers TestDroidAndLinkCallsUnchangedFromBase
// records, from 3.2.0's code before the link job (#407 acceptance 6).
const goldenUnchanged32 = "testdata/unchanged-from-3.2.golden"

// Acceptance 6 (#407): every existing droid job type's claim and report,
// and memory_link, get, search and memory_compile on linked records,
// answer as 3.2.0 did. Claims name their type, as a runner that takes only
// the existing jobs does. MANDALORE_UPDATE_GOLDEN=1 rewrites the file.
// Re-recorded for #415, whose changes are the only differences: tidy,
// bounty-upkeep and organisation-audit claims list their direct kinds
// and new instructions, tidy's wrapped withdrawal of a user-direction
// record is skipped for want of evidence, the audit's wrapped note is
// applied, and no proposal IDs are minted. Re-recorded for #419: the
// puck is a board, and findability's html block is planted on it, so the
// differences are the puck_save input and that block's placeholders.
func TestDroidAndLinkCallsUnchangedFromBase(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "unchanged32")
	nameBounties(t, sig, "garden")
	s, h, _ := startServer(t, droidConfig(t, sig))
	agent, robot := connect(t, h, "/mcp", writeToken), connect(t, h, "/mcp", droidToken)
	garden := map[string]any{"kind": "project", "id": "garden"}
	seen := map[string]string{}
	var out strings.Builder
	run := func(who string, name string, args map[string]any) map[string]any {
		t.Helper()
		session := agent
		if who == "droid" {
			session = robot
		}
		_, text := call(t, session, name, args)
		in, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "== %s %s %s\n%s\n", who, name, normalise(string(in), seen), normalise(text, seen))
		var v struct {
			Result map[string]any `json:"result"`
		}
		_ = json.Unmarshal([]byte(text), &v)
		return v.Result
	}
	save := func(id, summary string) string {
		a := saveArgs(id, summary)
		a["record"].(map[string]any)["scope"] = garden
		r := run("agent", "memory_save", a)
		return r["record_id"].(string)
	}
	beds := save("unchanged32-request-01", "The beds are cedar")
	oil := save("unchanged32-request-02", "Cedar beds are oiled each spring")
	shed := save("unchanged32-request-03", "The shed door is green")

	// Links, as 3.2.0 serves them.
	link := run("agent", "memory_link", map[string]any{"request_id": "unchanged32-request-04", "from": oil, "to": beds, "type": "depends-on", "note": "oiling needs cedar"})
	run("agent", "memory_link", map[string]any{"request_id": "unchanged32-request-05", "from": shed, "to": beds, "type": "see-also"})
	run("agent", "memory_link", map[string]any{"request_id": "unchanged32-request-06", "withdraw": link["link_id"], "reason": "a test"})
	run("agent", "memory_link", map[string]any{"request_id": "unchanged32-request-06", "withdraw": link["link_id"], "reason": "a test"})
	run("agent", "memory_link", map[string]any{"request_id": "unchanged32-request-07", "from": oil, "to": beds, "type": "because", "note": "oiled for the cedar"})
	run("agent", "get", map[string]any{"id": beds})
	run("agent", "search", map[string]any{"query": "cedar beds"})
	run("agent", "memory_compile", map[string]any{"seeds": []string{beds}})
	run("agent", "memory_compile", map[string]any{"scope": garden})

	// Every existing job type, claimed by name and reported.
	for i := range 5 {
		run("agent", "journal_add", map[string]any{"request_id": fmt.Sprintf("unchanged32-journal-%02d", i), "entry": map[string]any{
			"kind": "outcome", "summary": fmt.Sprintf("Oiled bed %d", i), "scope": garden}})
	}
	watering := run("agent", "puck_save", map[string]any{"request_id": "unchanged32-request-08", "puck": map[string]any{
		"scope": garden, "title": "Watering", "blocks": []any{map[string]any{"type": "board"}}}})
	g := s.signets["/mcp"]
	plantHTMLBlock(t, g, watering["puck_id"].(string), "<p>Run the drip line at dawn.</p>")
	s.droidUpkeep(context.Background(), g)
	g.mu.Lock()
	_, err := droid.Enqueue(g.memory, droid.TypeTidy, "project:garden", map[string]any{}, time.Now())
	g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	heads := func(rec string) []any {
		r := okResult(t, agent, "get", map[string]any{"id": rec})
		return r["visibility"].(map[string]any)["visibility"].(map[string]any)["content_heads"].([]any)
	}
	for _, jobType := range []string{droid.TypeTidy, droid.TypeBountyUpkeep, droid.TypeOrganisationAudit, droid.TypeProbeQuestions, droid.TypeFindability} {
		c := run("droid", "droid_claim", map[string]any{"types": []string{jobType}})
		job, _ := c["job"].(map[string]any)
		if job == nil {
			t.Fatalf("no %s job: %v", jobType, c)
		}
		var actions []any
		switch jobType {
		case droid.TypeTidy:
			actions = []any{map[string]any{"kind": "propose", "proposal": map[string]any{"kind": "withdraw", "record_id": shed, "expected_content_heads": heads(shed)}, "rationale": "a test"}}
		case droid.TypeBountyUpkeep:
			actions = []any{map[string]any{"kind": "state", "summary": "Garden: beds oiled", "body": "All five beds are oiled.", "reason": "the journal"}}
		case droid.TypeOrganisationAudit:
			actions = []any{map[string]any{"kind": "propose", "proposal": map[string]any{"kind": "note", "reason": "a synthetic finding"}, "rationale": "a test"}}
		case droid.TypeProbeQuestions:
			actions = []any{map[string]any{"kind": "probe", "record_id": beds, "questions": []string{"What wood are the beds?"}}}
		case droid.TypeFindability:
			item := job["inputs"].(map[string]any)["items"].([]any)[0].(map[string]any)
			actions = []any{map[string]any{"kind": "label", "item_id": item["item_id"], "label": "Watering schedule"}}
		}
		run("droid", "droid_report", map[string]any{"job_id": job["job_id"], "actions": actions})
	}
	// Whole-report refusals stay as they were.
	run("droid", "droid_report", map[string]any{"job_id": "job-00000000000000000000000000", "actions": []any{}})
	c := run("droid", "droid_claim", map[string]any{"types": []string{droid.TypeTidy}})
	run("droid", "droid_claim", map[string]any{"types": []string{"no-such-type"}})
	if job, _ := c["job"].(map[string]any); job != nil {
		t.Fatalf("a second tidy job: %v", c)
	}

	got := out.String()
	if os.Getenv("MANDALORE_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(filepath.FromSlash(goldenUnchanged32), []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(filepath.FromSlash(goldenUnchanged32))
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		g, w := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for i := range max(len(g), len(w)) {
			var gl, wl string
			if i < len(g) {
				gl = g[i]
			}
			if i < len(w) {
				wl = w[i]
			}
			if gl != wl {
				t.Fatalf("answers differ from 3.2.0 at line %d:\ngot:  %s\nwant: %s", i+1, gl, wl)
			}
		}
	}
}

// plantHTMLBlock adds an html block to a puck as 3.4's puck_save stored
// one. Since 3.5 no save makes one (#419), but findability reads only html
// pieces until it moves to board text (#419 PR 3).
func plantHTMLBlock(t *testing.T, g *signet, puckID, html string) {
	t.Helper()
	store, err := g.memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var device string
	if err := store.DB().Reader().QueryRowContext(ctx, "SELECT device_id FROM devices ORDER BY device_id LIMIT 1").Scan(&device); err != nil {
		t.Fatal(err)
	}
	actor := "Synthetic Owner"
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, err := store.DB().Write(ctx, signetdb.Provenance{DeviceID: device, Actor: &actor, Via: signetdb.ViaCLI}, func(w *signetdb.Tx) error {
		var seq int64
		if err := w.QueryRowContext(ctx, "UPDATE puck_sequences SET seq = seq + 1 WHERE puck_id = ? RETURNING seq", puckID).Scan(&seq); err != nil {
			return err
		}
		block := signetdb.NewID("blk")
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{"INSERT INTO puck_blocks (block_id, puck_id, type, created_write) VALUES (?, ?, 'html', ?)", []any{block, puckID, w.WriteID}},
			{"INSERT INTO item_ids (id, type) VALUES (?, 'block')", []any{block}},
			{`INSERT INTO block_versions (version_id, block_id, parent_id, position, html, record_id, removed, seq, write_id)
				VALUES (?, ?, NULL, 'k', ?, NULL, 0, ?, ?)`, []any{signetdb.NewID("bv"), block, html, seq, w.WriteID}},
		} {
			if _, err := w.ExecContext(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return searchindex.IndexPuckBlock(ctx, w, block)
	}); err != nil {
		t.Fatal(err)
	}
}
