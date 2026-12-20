package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// orchardScope is the synthetic bounty most tool tests write into.
var orchardScope = map[string]any{"kind": "project", "id": "orchard"}

// envelope decodes a tool's JSON envelope.
func envelope(t *testing.T, text string) (ok bool, result map[string]any, code string) {
	t.Helper()
	var v struct {
		OK     bool           `json:"ok"`
		Result map[string]any `json:"result"`
		Error  struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("not an envelope: %s", text)
	}
	return v.OK, v.Result, v.Error.Code
}

func okResult(t *testing.T, session *sdk.ClientSession, name string, args any) map[string]any {
	t.Helper()
	_, text := call(t, session, name, args)
	ok, r, code := envelope(t, text)
	if !ok {
		t.Fatalf("%s: %s (%s)", name, code, text)
	}
	return r
}

func failCode(t *testing.T, session *sdk.ClientSession, name string, args any) string {
	t.Helper()
	_, text := call(t, session, name, args)
	ok, _, code := envelope(t, text)
	if ok {
		t.Fatalf("%s succeeded: %s", name, text)
	}
	return code
}

func toolNamesOf(t *testing.T, session *sdk.ClientSession) []string {
	t.Helper()
	r, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range r.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func saveArgs(id, summary string) map[string]any {
	return map[string]any{"request_id": id, "record": map[string]any{"kind": "decision", "summary": summary, "body": summary + ".", "basis": "user-direction", "reason": "Confirmed in a synthetic test"}}
}

// Read clients see the 3.0 reads and no write; the call path refuses a
// write by grant whatever the listing.
func TestThreeZeroToolsByGrant(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "grants")
	_, h, _ := startServer(t, testConfig(t, sig))
	read := toolNamesOf(t, connect(t, h, "/mcp", readToken))
	write := toolNamesOf(t, connect(t, h, "/mcp", writeToken))
	for _, n := range readTools3 {
		if !slices.Contains(read, n) || !slices.Contains(write, n) {
			t.Errorf("%s missing: read %v", n, read)
		}
	}
	for _, n := range writeTools3 {
		if slices.Contains(read, n) || !slices.Contains(write, n) {
			t.Errorf("%s by grant: read %v write %v", n, read, write)
		}
	}
	// The call path's refusal by grant, whatever the listing, is tested in
	// TestReadScopeHasNoWriteTools.
}

// memory_save mints typed IDs, records no transport session, retries
// idempotently, refuses a changed retry and a stale correction, and keeps
// 2.x's byte limits.
func TestMemorySave(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "save")
	s, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	first := okResult(t, session, "memory_save", saveArgs("save-request-0000001", "Use raised beds"))
	rec, rev := first["record_id"].(string), first["id"].(string)
	if !strings.HasPrefix(rec, "rec-") || !strings.HasPrefix(rev, "rev-") || first["durable"] != true {
		t.Fatalf("receipt: %v", first)
	}
	if again := okResult(t, session, "memory_save", saveArgs("save-request-0000001", "Use raised beds")); again["id"] != rev {
		t.Errorf("retry: %v", again)
	}
	if code := failCode(t, session, "memory_save", saveArgs("save-request-0000001", "Something else")); code != "request.conflict" {
		t.Errorf("changed retry: %s", code)
	}
	var g *signet
	for _, x := range s.signets {
		g = x
	}
	store, _ := g.memory.Store()
	var transport any
	if err := store.DB().Reader().QueryRow("SELECT w.transport_session FROM revisions r JOIN writes w ON w.write_id = r.write_id WHERE r.revision_id = ?", rev).Scan(&transport); err != nil || transport != nil {
		t.Errorf("transport session %v, %v", transport, err)
	}
	correct := func(id string, supersedes []string) map[string]any {
		a := saveArgs(id, "Use raised cedar beds")
		a["record"].(map[string]any)["record_id"] = rec
		a["record"].(map[string]any)["supersedes"] = supersedes
		return a
	}
	okResult(t, session, "memory_save", correct("save-request-0000002", []string{rev}))
	if code := failCode(t, session, "memory_save", correct("save-request-0000003", []string{rev})); code != "memory.stale_heads" {
		t.Errorf("stale correction: %s", code)
	}
	long := saveArgs("save-request-0000004", strings.Repeat("x", 300))
	if _, text := call(t, session, "memory_save", long); !strings.Contains(text, "input.invalid") && !strings.Contains(strings.ToLower(text), "maxlength") && !strings.Contains(text, "256") {
		t.Errorf("an over-long summary: %s", text)
	}
}

// get reads a record (history, visibility heads) and a journal entry, and
// asks for type when an ID names two items.
func TestGet(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "get")
	s, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	rec := okResult(t, session, "memory_save", saveArgs("get-request-00000001", "Kettle descales monthly"))["record_id"].(string)
	entry := okResult(t, session, "journal_add", map[string]any{"request_id": "get-request-00000002", "entry": map[string]any{"kind": "note", "summary": "Descaled the kettle"}})["id"].(string)
	r := okResult(t, session, "get", map[string]any{"id": rec})
	if r["type"] != "record" || r["record"] == nil || r["visibility"] == nil {
		t.Fatalf("record: %v", r)
	}
	heads := r["visibility"].(map[string]any)["visibility"].(map[string]any)["content_heads"].([]any)
	if len(heads) != 1 {
		t.Errorf("content heads: %v", heads)
	}
	if j := okResult(t, session, "get", map[string]any{"id": entry}); j["type"] != "journal" || j["journal"].(map[string]any)["summary"] != "Descaled the kettle" {
		t.Errorf("journal: %v", j)
	}
	if code := failCode(t, session, "get", map[string]any{"id": "rec-nothing-here"}); code != "input.invalid" {
		t.Errorf("unknown: %s", code)
	}
	// Two items sharing an ID, as 2.x IDs can.
	var g *signet
	for _, x := range s.signets {
		g = x
	}
	store, _ := g.memory.Store()
	if _, err := store.DB().Writer().Exec("INSERT INTO item_ids (id, type) VALUES (?, 'journal')", rec); err != nil {
		t.Fatal(err)
	}
	_, text := call(t, session, "get", map[string]any{"id": rec})
	if !strings.Contains(text, "input.invalid") || !strings.Contains(text, "journal, record") {
		t.Errorf("ambiguous: %s", text)
	}
	if r := okResult(t, session, "get", map[string]any{"id": rec, "type": "record"}); r["type"] != "record" {
		t.Errorf("with type: %v", r)
	}
}

// search ranks records, lists journal entries on request (newest first for
// an empty query), and refuses a class this build doesn't index.
func TestSearch(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "search")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	okResult(t, session, "memory_save", saveArgs("search-request-0001", "Garden beds are cedar"))
	okResult(t, session, "memory_save", saveArgs("search-request-0002", "Kettle descales monthly"))
	okResult(t, session, "journal_add", map[string]any{"request_id": "search-request-0003", "entry": map[string]any{"kind": "note", "summary": "Built the beds"}})
	okResult(t, session, "journal_add", map[string]any{"request_id": "search-request-0004", "entry": map[string]any{"kind": "note", "summary": "Bought citric acid"}})
	r := okResult(t, session, "search", map[string]any{"query": "cedar garden beds"})
	records := r["records"].([]any)
	if len(records) == 0 || records[0].(map[string]any)["summary"] != "Garden beds are cedar" {
		t.Errorf("records: %v", records)
	}
	j := okResult(t, session, "search", map[string]any{"in": []string{"journal"}})["journal"].([]any)
	if len(j) != 2 || j[0].(map[string]any)["summary"] != "Bought citric acid" {
		t.Errorf("newest journal first: %v", j)
	}
	if code := failCode(t, session, "search", map[string]any{"query": "x", "in": []string{"comment"}}); code != "input.invalid" {
		t.Errorf("an unknown class: %s", code)
	}
}

// memory_context takes 3.0's events and shapes; a 2.x hook body (start,
// no shape) still gets 2.x's hook output.
func TestMemoryContextThreeZeroInputs(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "context3")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	okResult(t, session, "memory_save", saveArgs("context3-request-001", "Garden beds are cedar"))
	_, twoX := call(t, session, "memory_context", map[string]any{"event": "start"})
	if !strings.Contains(twoX, `"hookEventName":"SessionStart"`) {
		t.Errorf("2.x start: %s", twoX)
	}
	// session-start with the default shape answers hook JSON for
	// SessionStart, as 2.x's start does.
	_, hook := call(t, session, "memory_context", map[string]any{"event": "session-start"})
	var out struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(hook), &out); err != nil || out.HookSpecificOutput.HookEventName != "SessionStart" || !strings.HasPrefix(out.HookSpecificOutput.AdditionalContext, contextHeader) {
		t.Errorf("session-start hook JSON: %v %s", err, hook)
	}
	_, three := call(t, session, "memory_context", map[string]any{"event": "session-start", "shape": "text"})
	if !strings.HasPrefix(three, contextHeader) {
		t.Errorf("session-start text: %s", three)
	}
	_, pre := call(t, session, "memory_context", map[string]any{"event": "pre-compact", "shape": "text"})
	if !strings.Contains(pre, "memory_save") {
		t.Errorf("pre-compact: %s", pre)
	}
	_, prompt := call(t, session, "memory_context", map[string]any{"event": "prompt", "prompt": "Which beds are cedar?", "shape": "text", "creed_version": 1, "bounty": map[string]any{"kind": "project", "id": "garden"}})
	if !strings.Contains(prompt, "Garden beds are cedar") || strings.HasPrefix(prompt, "{") {
		t.Errorf("prompt text: %s", prompt)
	}
	for _, bad := range []map[string]any{
		{"event": "prompt", "prompt": "x", "shape": "xml"},
		{"event": "prompt", "prompt": "x", "bounty": map[string]any{"kind": "signet", "id": "x"}},
		{"event": "prompt", "prompt": "x", "creed_version": 0},
		{"event": "afterwards"},
	} {
		_, text := call(t, session, "memory_context", bad)
		if !strings.Contains(text, "input.invalid") {
			t.Errorf("%v: %s", bad, text)
		}
	}
}

// Acceptance 1: every 2.x memory tool's job is done through the 3.0
// surface alone, one row per tool, and the 2.x names 3.0 replaced are gone
// (#296 PR 6b).
func TestEveryTwoXMemoryJobThroughThreeZero(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "acceptance1")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	garden := map[string]any{"kind": "project", "id": "garden"}
	saveIn := func(id, summary string) map[string]any {
		a := saveArgs(id, summary)
		a["record"].(map[string]any)["scope"] = garden
		return a
	}
	var rec string
	heads := func() (content, visibility, moves []any) {
		r := okResult(t, session, "get", map[string]any{"id": rec})
		st := r["visibility"].(map[string]any)["visibility"].(map[string]any)
		return st["content_heads"].([]any), st["visibility_heads"].([]any), r["record"].(map[string]any)["move_heads"].([]any)
	}
	// inScope reports whether search in scope finds the record.
	inScope := func(scope map[string]any) bool {
		r := okResult(t, session, "search", map[string]any{"query": "cedar beds", "scope": scope})
		return strings.Contains(asJSON(r["records"]), rec)
	}
	rows := []struct {
		twoX, threeZero string
		do              func(t *testing.T)
	}{
		// A bounty is named before anything is written into it (#389).
		{"memory_name_scope", "bounty_save", func(t *testing.T) {
			okResult(t, session, "bounty_save", map[string]any{"request_id": "acc1-request-0000002", "label": map[string]any{"scope": garden, "name": "Garden", "description": "The vegetable garden.", "reason": "Named in a test"}})
		}},
		{"memory_remember", "memory_save", func(t *testing.T) {
			rec = okResult(t, session, "memory_save", saveIn("acc1-request-0000001", "Garden beds are cedar"))["record_id"].(string)
		}},
		{"memory_scopes", "bounty_list", func(t *testing.T) {
			r := okResult(t, session, "bounty_list", map[string]any{"query": "garden"})
			if !strings.Contains(asJSON(r), "The vegetable garden.") {
				t.Errorf("bounty_list: %v", r)
			}
		}},
		{"memory_prime", "bounty_prime", func(t *testing.T) {
			if r := okResult(t, session, "bounty_prime", map[string]any{"scope": garden}); !strings.Contains(asJSON(r), "Garden beds are cedar") {
				t.Errorf("bounty_prime: %v", r)
			}
		}},
		{"memory_recall", "search", func(t *testing.T) {
			if r := okResult(t, session, "search", map[string]any{"query": "cedar beds", "scope": garden}); !strings.Contains(asJSON(r["records"]), rec) {
				t.Errorf("search: %v", r)
			}
		}},
		{"memory_journal_append", "journal_add", func(t *testing.T) {
			okResult(t, session, "journal_add", map[string]any{"request_id": "acc1-request-0000003", "entry": map[string]any{"kind": "note", "summary": "Built the cedar beds", "scope": garden}})
		}},
		{"memory_journal", "search in journal", func(t *testing.T) {
			if r := okResult(t, session, "search", map[string]any{"query": "cedar", "in": []string{"journal"}, "scope": garden}); !strings.Contains(asJSON(r["journal"]), "Built the cedar beds") {
				t.Errorf("journal: %v", r)
			}
		}},
		{"memory_history", "get", func(t *testing.T) {
			if r := okResult(t, session, "get", map[string]any{"id": rec}); !strings.Contains(asJSON(r["record"]), "Garden beds are cedar") {
				t.Errorf("history: %v", r)
			}
		}},
		{"memory_visibility_history", "get", func(t *testing.T) {
			if c, v, _ := heads(); len(c) != 1 || v == nil {
				t.Errorf("visibility heads: %v %v", c, v)
			}
		}},
		{"memory_move", "memory_move", func(t *testing.T) {
			c, _, m := heads()
			okResult(t, session, "bounty_save", map[string]any{"request_id": "acc1-request-0000050", "label": map[string]any{"scope": map[string]any{"kind": "project", "id": "allotment"},
				"name": "Allotment", "description": "The allotment.", "reason": "Named in a test"}})
			okResult(t, session, "memory_move", map[string]any{"request_id": "acc1-request-0000004", "move": map[string]any{"record_id": rec, "scope": map[string]any{"kind": "project", "id": "allotment"}, "expected_content_heads": c, "expected_move_heads": m, "reason": "Misfiled in a test"}})
			if !inScope(map[string]any{"kind": "project", "id": "allotment"}) || inScope(garden) {
				t.Error("the record isn't in its new scope alone")
			}
		}},
		{"memory_withdraw", "memory_withdraw", func(t *testing.T) {
			c, v, _ := heads()
			okResult(t, session, "memory_withdraw", map[string]any{"request_id": "acc1-request-0000005", "record_id": rec, "expected_content_heads": c, "expected_visibility_heads": v, "reason": "Withdrawn in a test"})
			if r := okResult(t, session, "search", map[string]any{"query": "cedar beds", "scope": map[string]any{"kind": "project", "id": "allotment"}}); strings.Contains(asJSON(r["records"]), rec) {
				t.Errorf("withdrawn but found: %v", r)
			}
		}},
		{"memory_restore", "memory_restore", func(t *testing.T) {
			c, v, _ := heads()
			okResult(t, session, "memory_restore", map[string]any{"request_id": "acc1-request-0000006", "record_id": rec, "expected_content_heads": c, "expected_visibility_heads": v, "reason": "Restored in a test"})
			if !inScope(map[string]any{"kind": "project", "id": "allotment"}) {
				t.Error("the restored record isn't found again")
			}
		}},
		{"memory_context", "memory_context", func(t *testing.T) {
			_, text := call(t, session, "memory_context", map[string]any{"event": "prompt", "prompt": "Which garden beds are cedar?", "shape": "text"})
			if !strings.Contains(text, "Garden beds are cedar") {
				t.Errorf("context: %s", text)
			}
		}},
	}
	covered := map[string]bool{}
	for _, row := range rows {
		covered[row.twoX] = true
		t.Run(row.twoX+" → "+row.threeZero, row.do)
	}
	for _, name := range []string{"memory_scopes", "memory_prime", "memory_recall", "memory_history", "memory_visibility_history", "memory_journal", "memory_context", "memory_remember", "memory_journal_append", "memory_name_scope", "memory_move", "memory_withdraw", "memory_restore"} {
		if !covered[name] {
			t.Errorf("no 3.0 row for %s", name)
		}
	}
	// The 2.x names that 3.0 replaced are gone: not listed, and not
	// callable (#296 PR 6b).
	served := toolNamesOf(t, session)
	for _, name := range []string{"memory_scopes", "memory_prime", "memory_recall", "memory_history", "memory_visibility_history", "memory_journal", "memory_remember", "memory_journal_append", "memory_name_scope"} {
		if slices.Contains(served, name) {
			t.Errorf("%s is still listed", name)
		}
		if _, err := session.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: map[string]any{}}); err == nil || !strings.Contains(err.Error(), "unknown tool") {
			t.Errorf("%s answered: %v", name, err)
		}
	}
}

func asJSON(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

// get pages a record's revisions past the first page whether or not it has
// visibility decisions, and holds a page within 32 KiB however large the
// revisions (#296 PR 5 review).
func TestGetPagesHistory(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "paging")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	body := strings.Repeat("Long synthetic text. ", 380) // about 8 KiB
	first := okResult(t, session, "memory_save", map[string]any{"request_id": "paging-request-00000", "record": map[string]any{"kind": "fact", "summary": "Revision 0", "body": body, "basis": "observation", "reason": "test"}})
	rec, prev := first["record_id"].(string), first["id"].(string)
	for i := 1; i < 7; i++ {
		r := okResult(t, session, "memory_save", map[string]any{"request_id": fmt.Sprintf("paging-request-%05d", i), "record": map[string]any{"kind": "fact", "summary": fmt.Sprintf("Revision %d", i), "body": body, "basis": "observation", "reason": "test", "record_id": rec, "supersedes": []string{prev}}})
		prev = r["id"].(string)
	}
	seen, offset := 0, 0
	for pages := 0; pages < 10; pages++ {
		_, text := call(t, session, "get", map[string]any{"id": rec, "offset": offset, "limit": 5})
		if len(text) > getPageBytes {
			t.Fatalf("a page of %d bytes", len(text))
		}
		ok, r, code := envelope(t, text)
		if !ok {
			t.Fatalf("page at offset %d: %s", offset, code)
		}
		page := r["record"].(map[string]any)
		seen += len(page["items"].([]any))
		next, more := page["next_offset"].(float64)
		if !more {
			break
		}
		offset = int(next)
	}
	if seen != 7 {
		t.Errorf("paged through %d of 7 revisions", seen)
	}
}

// search marks a result cut by its byte budget.
func TestSearchMarksTruncation(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "truncation")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	for i := range 6 {
		okResult(t, session, "memory_save", map[string]any{"request_id": fmt.Sprintf("trunc-request-%06d", i), "record": map[string]any{"kind": "fact", "summary": fmt.Sprintf("Cedar note %d", i), "body": strings.Repeat("cedar ", 60), "basis": "observation", "reason": "test"}})
		okResult(t, session, "journal_add", map[string]any{"request_id": fmt.Sprintf("trunc-journal-%06d", i), "entry": map[string]any{"kind": "note", "summary": strings.Repeat("Cedar work ", 15)}})
	}
	r := okResult(t, session, "search", map[string]any{"query": "cedar", "in": []string{"record", "journal"}, "budget_bytes": 1024})
	if r["truncated"] != true || len(asJSON(r)) > 1024 {
		t.Errorf("truncated %v, %d bytes", r["truncated"], len(asJSON(r)))
	}
	if code := failCode(t, session, "search", map[string]any{"query": "cedar", "scope": map[string]any{"kind": "signet", "id": "signet-elsewhere"}}); code != "input.invalid" {
		t.Errorf("another signet's scope: %s", code)
	}
}

// A 2.x tool's save made before the upgrade keeps 2.x ID shapes, and the
// same request_id on memory_save is a conflict, not a replay of its
// receipt.
func TestTwoXAndThreeZeroWritesStayApart(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "generations")
	s, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	// A 2.x save by client c1 before the upgrade: c1's own authorship, the
	// key 2.x's memory_remember gave it, and the untyped service it used.
	// Only the generation differs from the memory_save below.
	c1 := Client{ID: "c1", Kind: "claude-code", Scope: ScopeReadWrite}
	g := s.signets["/mcp"]
	author, err := g.author(c1, nil)
	if err != nil {
		t.Fatal(err)
	}
	m, err := g.memory.As(author)
	if err != nil {
		t.Fatal(err)
	}
	key, err := requestKey(c1, "generation-request-1")
	if err != nil {
		t.Fatal(err)
	}
	var w memory.Write
	if err := json.Unmarshal([]byte(asJSON(saveArgs("", "A 2.x save")["record"])), &w); err != nil {
		t.Fatal(err)
	}
	// As a tool call writes: under the signet's lock, beside its upkeep.
	g.mu.Lock()
	twoX, err := m.RememberIdempotent(key, w)
	g.mu.Unlock()
	if err != nil || !strings.HasPrefix(twoX.RecordID, "record-") || !strings.HasPrefix(twoX.ID, "revision-") {
		t.Fatalf("2.x save: %+v %v", twoX, err)
	}
	if code := failCode(t, session, "memory_save", saveArgs("generation-request-1", "A 2.x save")); code != "request.conflict" {
		t.Errorf("the same request_id through memory_save: %s", code)
	}
}

// pre-compact answers in text by default and doesn't use up the session's
// scope list: the session start after a compaction still lists scopes.
func TestPreCompactKeepsTheSessionStart(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "precompact")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	okResult(t, session, "memory_save", saveArgs("precompact-request-1", "Garden beds are cedar"))
	_, pre := call(t, session, "memory_context", map[string]any{"event": "pre-compact", "session": "session-precompact"})
	if strings.HasPrefix(pre, "{") || !strings.Contains(pre, "Scopes:") {
		t.Errorf("pre-compact: %s", pre)
	}
	_, start := call(t, session, "memory_context", map[string]any{"event": "session-start", "session": "session-precompact", "shape": "text"})
	if !strings.Contains(start, "Scopes:") {
		t.Errorf("session start after pre-compact: %s", start)
	}
}

// memory_withdraw and memory_restore take a request_id: a retry returns the
// first receipt, even though the decision changed the heads it names; a
// changed retry is a conflict; no request_id is invalid.
func TestWithdrawAndRestoreTakeARequestID(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "visibility3")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	rec := okResult(t, session, "memory_save", saveArgs("vis3-request-0000001", "Beds are cedar"))["record_id"].(string)
	heads := func() (c, v []any) {
		st := okResult(t, session, "get", map[string]any{"id": rec})["visibility"].(map[string]any)["visibility"].(map[string]any)
		return st["content_heads"].([]any), st["visibility_heads"].([]any)
	}
	c, v := heads()
	args := map[string]any{"request_id": "vis3-request-0000002", "record_id": rec, "expected_content_heads": c, "expected_visibility_heads": v, "reason": "Withdrawn in a test"}
	noID := map[string]any{"record_id": rec, "expected_content_heads": c, "expected_visibility_heads": v, "reason": "Withdrawn in a test"}
	if code := failCode(t, session, "memory_withdraw", noID); code != "input.invalid" {
		t.Errorf("no request_id: %s", code)
	}
	first := okResult(t, session, "memory_withdraw", args)
	if again := okResult(t, session, "memory_withdraw", args); again["event_id"] != first["event_id"] || first["event_id"] == nil {
		t.Errorf("retry: %v, first %v", again, first)
	}
	changed := map[string]any{}
	for k, val := range args {
		changed[k] = val
	}
	changed["reason"] = "Another reason"
	if code := failCode(t, session, "memory_withdraw", changed); code != "request.conflict" {
		t.Errorf("changed retry: %s", code)
	}
	if code := failCode(t, session, "memory_restore", args); code != "request.conflict" {
		t.Errorf("the withdraw's request_id on restore: %s", code)
	}
	if r := okResult(t, session, "get", map[string]any{"id": rec}); len(r["visibility"].(map[string]any)["events"].(map[string]any)["items"].([]any)) != 1 {
		t.Errorf("retries made more decisions: %v", r["visibility"])
	}
	c, v = heads()
	okResult(t, session, "memory_restore", map[string]any{"request_id": "vis3-request-0000003", "record_id": rec, "expected_content_heads": c, "expected_visibility_heads": v, "reason": "Restored in a test"})
	if r := okResult(t, session, "search", map[string]any{"query": "cedar beds"}); !strings.Contains(asJSON(r["records"]), rec) {
		t.Errorf("restored record not found: %v", r)
	}
}
