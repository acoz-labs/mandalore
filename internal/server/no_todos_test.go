package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/creed"
	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// todoWord finds a to-do anywhere in served text: the tool, the class,
// the block type and the word.
var todoWord = regexp.MustCompile(`(?i)to-?dos?\b`)

// To-dos aren't part of 3.0 (#366, acceptance 1): no served tool, tool
// description or input schema, no Creed text and no server instructions
// name one, for a write, a read or a droid client; the to-do search
// class, get type and search state filter are refused, and so is a todos
// puck block; bounty_prime has no to-dos.
func TestNoTodoIsServed(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "notodos")
	_, h, _ := startServer(t, droidConfig(t, sig))
	write := connect(t, h, "/mcp", writeToken)
	for name, session := range map[string]*sdk.ClientSession{"write": write, "read": connect(t, h, "/mcp", readToken), "droid": connect(t, h, "/mcp", droidToken)} {
		listed, err := session.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(listed.Tools) == 0 {
			t.Fatalf("%s: no tools listed", name)
		}
		for _, tool := range listed.Tools {
			raw, _ := json.Marshal(tool)
			if todoWord.Match(raw) {
				t.Errorf("%s client: tool %s names a to-do: %s", name, tool.Name, todoWord.Find(raw))
			}
		}
		if res := session.InitializeResult(); res == nil || todoWord.MatchString(res.Instructions) {
			t.Errorf("%s client: the server's instructions name a to-do", name)
		}
	}
	_, text := call(t, write, "creed_get", map[string]any{})
	if !strings.Contains(text, "puck_save") || todoWord.MatchString(text) {
		t.Errorf("the served Creed names a to-do (or isn't the Creed): %s", todoWord.FindString(text))
	}
	if slices.ContainsFunc(creed.Tools(), func(n string) bool { return todoWord.MatchString(n) }) || todoWord.MatchString(creed.Text()) {
		t.Error("the Creed names a to-do")
	}
	orchard := map[string]any{"kind": "project", "id": "orchard"}
	for name, c := range map[string]struct {
		tool string
		args map[string]any
	}{
		"the todo class":      {"search", map[string]any{"query": "quince", "in": []string{"todo"}}},
		"a to-do state":       {"search", map[string]any{"query": "quince", "state": []string{"open"}}},
		"get a to-do":         {"get", map[string]any{"id": "todo-01jdq5x8k2m4n6p8r0s2t4v6w8", "type": "todo"}},
		"a todos puck block":  {"puck_save", map[string]any{"request_id": "no-todos-000000002", "puck": map[string]any{"scope": orchard, "title": "Jobs", "blocks": []any{map[string]any{"type": "todos"}}}}},
		"a todos block added": {"puck_save", map[string]any{"request_id": "no-todos-000000003", "puck": map[string]any{"scope": orchard, "title": "Jobs", "blocks": []any{map[string]any{"type": "html", "html": "<p>x</p>"}, map[string]any{"type": "todos"}}}}},
	} {
		_, text := call(t, write, c.tool, c.args)
		if ok, _, code := envelope(t, text); ok || code != "input.invalid" {
			t.Errorf("%s: %s", name, text)
		}
	}
	prime := okResult(t, write, "bounty_prime", map[string]any{"scope": orchard})
	if _, has := prime["todos"]; has {
		t.Errorf("bounty_prime lists to-dos: %v", prime["todos"])
	}
	// Last, on its own connection: the SDK's client closes its session
	// after an unknown tool.
	if _, err := connect(t, h, "/mcp", writeToken).CallTool(context.Background(), &sdk.CallToolParams{Name: "todo_save",
		Arguments: map[string]any{"request_id": "no-todos-000000001", "todo": map[string]any{"scope": orchard, "title": "Net the quince"}}}); err == nil || !strings.Contains(err.Error(), `unknown tool "todo_save"`) {
		t.Errorf("todo_save: %v", err)
	}
}

// todoRows counts what no 3.0 write may produce (#366): a todos puck
// block that isn't removed, and a to-do search row.
func todoRows(t *testing.T, g *signet) (blocks, search int) {
	t.Helper()
	store, err := g.memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	db := store.DB().Reader()
	if err := db.QueryRow(`SELECT count(*) FROM puck_blocks b WHERE b.type = 'todos' AND EXISTS (SELECT 1 FROM block_versions v
		WHERE v.block_id = b.block_id AND v.removed = 0 AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id))`).Scan(&blocks); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM search_items WHERE class = 'todo'").Scan(&search); err != nil {
		t.Fatal(err)
	}
	return blocks, search
}

// No write path makes a to-do (#366, the requester's item): every write
// tool a write or droid client is served, with a todos block attempted
// through puck_save, and a droid report for every job type, leave no
// todos block and no to-do search row. The tools driven come from the
// server's own lists, so a new write tool fails this test until it is
// covered. Page edits are TestNoPageEditMakesATodo's; migration, export,
// import and the search rebuild are the portable package's
// TestNoMigrationOrImportMakesATodo.
func TestNoWritePathMakesATodo(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "notodowrites")
	nameBounties(t, sig, "garden")
	s, h, _ := startServer(t, droidConfig(t, sig))
	agent, robot := connect(t, h, "/mcp", writeToken), connect(t, h, "/mcp", droidToken)
	g := s.signets["/mcp"]
	driven := map[string]bool{}
	drive := func(session *sdk.ClientSession, name string, args map[string]any) map[string]any {
		t.Helper()
		driven[name] = true
		return okResult(t, session, name, args)
	}
	for _, c := range everyToolCall(t, s, agent) {
		if !isWrite(c.name) {
			continue
		}
		driven[c.name] = true
		if res, text := call(t, agent, c.name, c.args()); res.IsError || !strings.Contains(text, `"ok":true`) {
			t.Fatalf("%s: %s", c.name, text)
		}
	}
	_, text := call(t, agent, "puck_save", map[string]any{"request_id": "no-todo-writes-00001", "puck": map[string]any{
		"scope": map[string]any{"kind": "project", "id": "garden"}, "title": "Jobs", "blocks": []any{map[string]any{"type": "todos"}}}})
	if ok, _, code := envelope(t, text); ok || code != "input.invalid" {
		t.Errorf("a todos block: %s", text)
	}

	// A report for every job type the droid runs: upkeep queues what the
	// signet's contents call for; a tidy job is queued as upkeep would.
	for i := range 5 {
		okResult(t, agent, "journal_add", map[string]any{"request_id": fmt.Sprintf("no-todo-journal-%04d", i), "entry": map[string]any{
			"kind": "outcome", "summary": fmt.Sprintf("Oiled bed %d", i), "scope": map[string]any{"kind": "project", "id": "garden"}}})
	}
	s.droidUpkeep(context.Background(), g)
	g.mu.Lock()
	_, err := droid.Enqueue(g.memory, droid.TypeTidy, "project:garden", map[string]any{}, time.Now())
	g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	reported := map[string]bool{}
	for range 20 {
		c := drive(robot, "droid_claim", map[string]any{"types": droid.Types()})
		job, _ := c["job"].(map[string]any)
		if job == nil {
			break
		}
		var action map[string]any
		switch kind := job["type"].(string); kind {
		case droid.TypeBountyUpkeep:
			action = map[string]any{"kind": "state", "summary": "Garden: beds oiled", "body": "All five beds are oiled.", "reason": "the journal"}
		case droid.TypeTidy, droid.TypeOrganisationAudit:
			action = map[string]any{"kind": "propose", "proposal": map[string]any{"kind": "note", "reason": "a synthetic finding"}, "rationale": "a test"}
		case droid.TypeProbeQuestions:
			action = map[string]any{"kind": "probe", "questions": []string{"What colour is the shed door?"}}
		case droid.TypeFindability:
			item := job["inputs"].(map[string]any)["items"].([]any)[0].(map[string]any)
			action = map[string]any{"kind": "label", "item_id": item["item_id"], "label": "A synthetic label"}
		case droid.TypeLink:
			rec := job["inputs"].(map[string]any)["records"].([]any)[0].(map[string]any)
			to := rec["record_id"]
			if c := rec["candidates"].([]any); len(c) > 0 {
				to = c[0]
			}
			action = map[string]any{"kind": "link", "from": rec["record_id"], "to": to, "type": "see-also", "note": "a test"}
		default:
			t.Fatalf("job type %s", kind)
		}
		drive(robot, "droid_report", map[string]any{"job_id": job["job_id"], "actions": []any{action}})
		reported[job["type"].(string)] = true
	}
	for _, kind := range droid.Types() {
		if !reported[kind] {
			t.Errorf("no %s job was reported", kind)
		}
	}
	for name, session := range map[string]*sdk.ClientSession{"write": agent, "droid": robot} {
		for _, tool := range toolNamesOf(t, session) {
			if isWrite(tool) && !driven[tool] {
				t.Errorf("%s client's write tool %s wasn't driven", name, tool)
			}
		}
	}
	if b, n := todoRows(t, g); b != 0 || n != 0 {
		t.Fatalf("the writes made %d todos blocks and %d to-do search rows", b, n)
	}
	store, err := g.memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	tx, err := store.DB().Writer().Begin()
	if err == nil {
		if err = searchindex.Rebuild(context.Background(), tx); err == nil {
			err = tx.Commit()
		} else {
			tx.Rollback()
		}
	}
	g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if b, n := todoRows(t, g); b != 0 || n != 0 {
		t.Fatalf("a search rebuild made %d todos blocks and %d to-do search rows", b, n)
	}
}

// The owner's page makes no to-do (#366): an html edit is written, a tick
// is no edit at all, and neither leaves a todos block or a to-do search
// row.
func TestNoPageEditMakesATodo(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "notodopage")
	e := startOAuth(t, sig)
	puck, _ := pagePuck(t, e)
	e.enrollOwner(t)
	html := blockOf(t, e, puck, "html")
	if r := pageEdit(t, e, puck, map[string]any{"edit_id": "edit-no-todo-0000001", "ops": []any{map[string]any{"op": "html", "block_id": html,
		"base_version": blockVersion(t, e, puck, html), "html": "<p>Mulch the quince</p>"}}}); r.StatusCode != http.StatusNoContent {
		t.Fatalf("html edit: %d", r.StatusCode)
	}
	if r := pageEdit(t, e, puck, map[string]any{"edit_id": "edit-no-todo-0000002", "ops": []any{map[string]any{"op": "tick", "block_id": html,
		"todo_id": "todo-01jdq5x8k2m4n6p8r0s2t4v6w8", "base_version": "x"}}}); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("tick: %d", r.StatusCode)
	}
	if b, n := todoRows(t, e.server.signets["/mcp"]); b != 0 || n != 0 {
		t.Fatalf("page edits made %d todos blocks and %d to-do search rows", b, n)
	}
}
