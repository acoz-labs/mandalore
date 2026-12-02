package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

var orchardScope = map[string]any{"kind": "project", "id": "orchard"}

// puck_save over MCP: the HTML is sanitized before it is stored and the
// receipt says what went; the receipt carries the page link; get reads the
// puck with its blocks and takeaways; a stale block is item.stale with the
// current block; a retry returns the first receipt.
func TestPuckSaveOverMCP(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pucks")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	rec := okResult(t, session, "memory_save", map[string]any{"request_id": "puck-record-0000001", "record": map[string]any{
		"kind": "decision", "summary": "Mulch the quince", "body": "In autumn.", "basis": "user-direction", "reason": "Synthetic", "scope": orchardScope}})
	args := map[string]any{"request_id": "puck-save-000000001", "puck": map[string]any{"scope": orchardScope, "title": "Autumn work", "blocks": []any{
		map[string]any{"type": "html", "html": `<p onclick="fetch('/x')">Mulch <a href="javascript:alert(1)">now</a>.</p><script>fetch('/x')</script>`},
		map[string]any{"type": "record", "record_id": rec["record_id"]},
		map[string]any{"type": "todos"},
	}}}
	r := okResult(t, session, "puck_save", args)
	puck := r["puck_id"].(string)
	if r["link"] != "https://memory.example.com/p/"+puck || r["seq"] != float64(1) || r["durable"] != true {
		t.Fatalf("receipt: %v", r)
	}
	removed, _ := json.Marshal(r["blocks"].([]any)[0].(map[string]any)["sanitized"])
	for _, want := range []string{`"script"`, `"attribute onclick"`, `"attribute href"`} {
		if !strings.Contains(string(removed), want) {
			t.Fatalf("the receipt's removals %s lack %s", removed, want)
		}
	}
	if strings.Contains(string(removed), "fetch") || strings.Contains(string(removed), "alert") {
		t.Fatalf("the receipt repeats content: %s", removed)
	}
	if again := okResult(t, session, "puck_save", args); again["puck_id"] != puck {
		t.Fatalf("retry: %v", again)
	}
	got := okResult(t, session, "get", map[string]any{"id": puck})
	p := got["puck"].(map[string]any)
	blocks := p["blocks"].([]any)
	html := blocks[0].(map[string]any)
	if got["type"] != "puck" || p["link"] != r["link"] || len(blocks) != 3 || html["html"] != `<p>Mulch <a>now</a>.</p>` {
		t.Fatalf("get: %v", got)
	}
	// A takeaway saved with the puck shows on get.
	okResult(t, session, "memory_save", map[string]any{"request_id": "puck-record-0000002", "puck": map[string]any{"puck_id": puck}, "record": map[string]any{
		"kind": "decision", "summary": "Mulch with leaf mould", "body": "Ours.", "basis": "user-direction", "reason": "Synthetic", "scope": orchardScope}})
	p = okResult(t, session, "get", map[string]any{"id": puck})["puck"].(map[string]any)
	if len(p["takeaways"].([]any)) != 1 {
		t.Fatalf("takeaways: %v", p["takeaways"])
	}
	// Change the html block, then send the old version again.
	change := func(id, base string) map[string]any {
		return map[string]any{"request_id": id, "puck": map[string]any{"puck_id": puck, "blocks": []any{
			map[string]any{"block_id": html["block_id"], "base_version": base, "html": "<p>Mulch in November.</p>"}}}}
	}
	if r2 := okResult(t, session, "puck_save", change("puck-save-000000002", html["version_id"].(string))); r2["seq"] != float64(2) {
		t.Fatalf("change: %v", r2)
	}
	_, text := call(t, session, "puck_save", change("puck-save-000000003", html["version_id"].(string)))
	var stale struct {
		Error struct {
			Code    string         `json:"code"`
			Current map[string]any `json:"current_block"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(text), &stale) != nil || stale.Error.Code != "item.stale" || stale.Error.Current["html"] != "<p>Mulch in November.</p>" {
		t.Fatalf("stale: %s", text)
	}
	// Refusals: a block whose HTML is all removed, a board, and HTML the
	// sanitizer refuses for its shape.
	for name, block := range map[string]map[string]any{
		"only script": {"type": "html", "html": "<script>x</script>"},
		"board":       {"type": "board"},
	} {
		if code := failCode(t, session, "puck_save", map[string]any{"request_id": "puck-refused-" + strings.ReplaceAll(name, " ", "-") + "-00", "puck": map[string]any{"puck_id": puck, "blocks": []any{block}}}); code != "input.invalid" {
			t.Errorf("%s: %s", name, code)
		}
	}
	if code := failCode(t, session, "puck_save", map[string]any{"request_id": "puck-refused-deep-0000", "puck": map[string]any{"puck_id": puck, "blocks": []any{
		map[string]any{"type": "html", "html": strings.Repeat("<blockquote>", 300)}}}}); code != "limit.exceeded" {
		t.Errorf("deep: %s", code)
	}
	// Search finds puck text with its link, apart from records.
	res := okResult(t, session, "search", map[string]any{"query": "November", "in": []string{"record", "puck"}})
	hits := res["pucks"].([]any)
	if len(hits) != 1 || hits[0].(map[string]any)["link"] != r["link"] {
		t.Fatalf("search: %v", res)
	}
	// bounty_prime lists the bounty's pucks with links.
	prime := okResult(t, session, "bounty_prime", map[string]any{"scope": orchardScope})
	if list := prime["pucks"].([]any); len(list) != 1 || list[0].(map[string]any)["link"] != r["link"] {
		t.Fatalf("bounty_prime pucks: %v", prime["pucks"])
	}
	// A read client sees no puck_save; TestReadScopeHasNoWriteTools covers
	// the call path's refusal for every write in writeTools3.
	for _, n := range toolNamesOf(t, connect(t, h, "/mcp", readToken)) {
		if n == "puck_save" {
			t.Fatal("a read client lists puck_save")
		}
	}
}

// get pages a puck's blocks: every block is read once by following
// next_offset, a page always holds at least one block while any remain,
// and takeaways come on the first page. HTML whose JSON escaping would not
// fit a page is refused on save, so every block saved over MCP is
// readable over MCP.
func TestPuckGetPaging(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "paging")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	// Each & becomes &amp; and then &amp; in JSON: 2,000 of them are
	// about 20 KB of result from 2 KB of input.
	block := map[string]any{"type": "html", "html": "<p>" + strings.Repeat("&", 2000) + "</p>"}
	r := okResult(t, session, "puck_save", map[string]any{"request_id": "puck-paging-0000001", "puck": map[string]any{"scope": orchardScope, "title": "Paging",
		"blocks": []any{block, block, block, block, block, block}}})
	puck := r["puck_id"].(string)
	okResult(t, session, "memory_save", map[string]any{"request_id": "puck-paging-0000002", "puck": map[string]any{"puck_id": puck}, "record": map[string]any{
		"kind": "fact", "summary": "Paged", "body": "Six blocks.", "basis": "observation", "reason": "Synthetic", "scope": orchardScope}})
	seen, pages := 0, 0
	offset := 0
	for {
		p := okResult(t, session, "get", map[string]any{"id": puck, "offset": offset, "limit": 50})["puck"].(map[string]any)
		blocks := p["blocks"].([]any)
		if len(blocks) == 0 {
			t.Fatalf("an empty page at offset %d", offset)
		}
		if _, has := p["takeaways"]; (pages == 0) != has {
			t.Fatalf("page %d takeaways: %v", pages, p["takeaways"])
		}
		seen += len(blocks)
		pages++
		next, ok := p["next_offset"].(float64)
		if !ok {
			break
		}
		offset = int(next)
	}
	if seen != 6 || pages < 2 {
		t.Fatalf("read %d blocks in %d pages", seen, pages)
	}
	// A block whose escaped HTML would not fit a page is refused.
	big := map[string]any{"type": "html", "html": "<p>" + strings.Repeat("&", 6000) + "</p>"}
	if code := failCode(t, session, "puck_save", map[string]any{"request_id": "puck-paging-0000003", "puck": map[string]any{"puck_id": puck, "blocks": []any{big}}}); code != "limit.exceeded" {
		t.Fatalf("unreadable block: %s", code)
	}
}
