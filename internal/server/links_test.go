package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// linkArgs is a memory_link add.
func linkArgs(id, from, to, typ string) map[string]any {
	return map[string]any{"request_id": id, "from": from, "to": to, "type": typ}
}

// Acceptance 1 and 2 (#392) through MCP: memory_save's links and receipt,
// memory_link's add and withdraw, get's links, search's counts and
// signet_status's totals; the input refusals name their cause.
func TestMemoryLinkTool(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "links")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	a := okResult(t, session, "memory_save", saveArgs("links-request-000001", "Cedar beds last ten years"))["record_id"].(string)
	b := okResult(t, session, "memory_save", saveArgs("links-request-000002", "Beds were built in May"))["record_id"].(string)
	args := saveArgs("links-request-000003", "Keep the cedar beds")
	args["links"] = []any{map[string]any{"to": a, "type": "because", "note": "They last"}, map[string]any{"to": b, "type": "see-also"}}
	saved := okResult(t, session, "memory_save", args)
	c, _ := saved["record_id"].(string)
	if ids, _ := saved["link_ids"].([]any); len(ids) != 2 || !strings.HasPrefix(ids[0].(string), "lnk-") {
		t.Fatalf("receipt: %v", saved)
	}
	if again := okResult(t, session, "memory_save", args); fmt.Sprint(again["link_ids"]) != fmt.Sprint(saved["link_ids"]) {
		t.Fatalf("replay: %v", again)
	}
	got := okResult(t, session, "get", map[string]any{"id": c})
	links, _ := got["links"].(map[string]any)
	out, _ := links["outgoing"].([]any)
	if links["outgoing_count"] != float64(2) || len(out) != 2 {
		t.Fatalf("get's links: %v", got["links"])
	}
	// Links saved in one millisecond have no set order between them.
	l := out[0].(map[string]any)
	if l["record_id"] != a {
		l = out[1].(map[string]any)
	}
	if l["record_id"] != a || l["summary"] != "Cedar beds last ten years" || l["note"] != "They last" || l["type"] != "because" {
		t.Fatalf("the because link: %v", out)
	}
	back := okResult(t, session, "get", map[string]any{"id": a})["links"].(map[string]any)
	if back["backlink_count"] != float64(1) || back["backlinks"].([]any)[0].(map[string]any)["record_id"] != c {
		t.Fatalf("backlinks: %v", back)
	}
	hits := okResult(t, session, "search", map[string]any{"query": "cedar beds"})["records"].([]any)
	counts := map[string]any{}
	for _, hit := range hits {
		counts[hit.(map[string]any)["record_id"].(string)] = hit.(map[string]any)["links"]
	}
	if counts[c] != float64(2) || counts[a] != float64(1) {
		t.Fatalf("search counts: %v", counts)
	}
	status := okResult(t, session, "signet_status", map[string]any{})["links"].(map[string]any)
	if status["current"] != float64(2) || status["unlinked"] != float64(0) {
		t.Fatalf("status links: %v", status)
	}

	added := okResult(t, session, "memory_link", linkArgs("links-request-000004", a, b, "refines"))
	if added["state"] != "current" || added["durable"] != true {
		t.Fatalf("add: %v", added)
	}
	withdrawn := okResult(t, session, "memory_link", map[string]any{"request_id": "links-request-000005", "withdraw": added["link_id"], "reason": "Wrong"})
	if withdrawn["state"] != "withdrawn" || withdrawn["link_id"] != added["link_id"] {
		t.Fatalf("withdraw: %v", withdrawn)
	}
	for name, bad := range map[string]map[string]any{
		"self-link":         linkArgs("links-request-000006", a, a, "refines"),
		"unknown type":      linkArgs("links-request-000007", a, b, "supports"),
		"duplicate":         linkArgs("links-request-000008", c, a, "because"),
		"add and withdraw":  {"request_id": "links-request-000009", "from": a, "to": b, "type": "refines", "withdraw": added["link_id"]},
		"reason on an add":  {"request_id": "links-request-000010", "from": a, "to": b, "type": "refines", "reason": "No"},
		"neither":           {"request_id": "links-request-000011"},
		"withdrawn again":   {"request_id": "links-request-000012", "withdraw": added["link_id"]},
		"bad cursor in get": nil,
	} {
		tool := "memory_link"
		if bad == nil {
			tool, bad = "get", map[string]any{"id": a, "link_after": "sideways:x"}
		}
		if code := failCode(t, session, tool, bad); code != "input.invalid" {
			t.Errorf("%s: %s", name, code)
		}
	}
	if code := failCode(t, session, "memory_link", linkArgs("links-request-000004", a, b, "see-also")); code != "request.conflict" {
		t.Errorf("changed retry: %s", code)
	}
}

// Plan, Proof 2: a record with 5 outgoing links and 120 backlinks, every
// summary and note 256 characters JSON escapes six-fold, and 5 revisions
// at the body limit. Walking get from no cursor by next_after, every page
// fits 32 KiB, every link appears once in order (outgoing, then backlinks,
// by link_id), the counts stand on every page and the last page has no
// next_after.
func TestGetPagesManyLinks(t *testing.T) {
	// About 7 s plain, 120 s under the race detector, which took the
	// package past Go's 10-minute timeout in bin/ci (docs/repository.md).
	plainBuildOnly(t)
	sig := testfixture.NewServerSignet(t, "manylinks")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	worst := strings.Repeat("<", memory.MaxSummaryBytes)
	n := 0
	save := func(summary, body string, links []any, record string, supersedes ...string) map[string]any {
		n++
		args := saveArgs(fmt.Sprintf("many-request-%07d", n), summary)
		r := args["record"].(map[string]any)
		r["body"] = body
		if record != "" {
			r["record_id"], r["supersedes"] = record, supersedes
		}
		if links != nil {
			args["links"] = links
		}
		return okResult(t, session, "memory_save", args)
	}
	hub := save(worst, strings.Repeat("b", memory.MaxBodyBytes), nil, "")
	id := hub["record_id"].(string)
	head := hub["id"].(string)
	var targets []any
	for range 5 {
		to := save(worst, "t.", nil, "")["record_id"].(string)
		targets = append(targets, map[string]any{"to": to, "type": "depends-on", "note": worst})
	}
	for i := range 4 {
		var links []any
		if i == 3 {
			links = targets
		}
		head = save(worst, strings.Repeat(fmt.Sprint(i), memory.MaxBodyBytes), links, id, head)["id"].(string)
	}
	for range 120 {
		save(worst, "b.", []any{map[string]any{"to": id, "type": "refines", "note": worst}}, "")
	}
	var seen []string
	after, pages := "", 0
	for {
		args := map[string]any{"id": id}
		if after != "" {
			args["link_after"] = after
		}
		_, text := call(t, session, "get", args)
		if len(text) > getPageBytes {
			t.Fatalf("page %d is %d bytes", pages, len(text))
		}
		ok, r, code := envelope(t, text)
		if !ok {
			t.Fatalf("page %d: %s", pages, code)
		}
		pages++
		var p memory.LinkPage
		raw, _ := json.Marshal(r["links"])
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		if p.OutgoingCount != 5 || p.BacklinkCount != 120 || len(p.Outgoing)+len(p.Backlinks) == 0 {
			t.Fatalf("page %d: %+v", pages, p)
		}
		for _, l := range append(p.Outgoing, p.Backlinks...) {
			seen = append(seen, l.LinkID)
		}
		if after = p.NextAfter; after == "" {
			break
		}
	}
	if len(seen) != 125 {
		t.Fatalf("%d links over %d pages, want 125", len(seen), pages)
	}
	for i := 1; i < len(seen); i++ {
		if i != 5 && seen[i] <= seen[i-1] {
			t.Fatalf("links out of order at %d", i)
		}
	}
	t.Logf("125 links over %d pages", pages)
}

// Plan review medium 4: with 3 of the signet's 4 reader connections held,
// each link write and read still answers within 5 s.
func TestLinksWithReadersHeld(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "heldlinks")
	s, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	var targets []any
	for i := range 50 {
		r := okResult(t, session, "memory_save", saveArgs(fmt.Sprintf("held-request-%07d", i), fmt.Sprintf("Raised bed %d", i)))
		if i < memory.MaxLinks {
			targets = append(targets, map[string]any{"to": r["record_id"], "type": "see-also"})
		}
	}
	store, err := s.signets["/mcp"].memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for range 3 {
		conn, err := store.DB().Reader().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
	}
	start := time.Now()
	args := saveArgs("held-request-save0001", "Raised beds of cedar")
	args["links"] = targets
	saved := okResult(t, session, "memory_save", args)
	from, to := saved["record_id"].(string), targets[0].(map[string]any)["to"].(string)
	added := okResult(t, session, "memory_link", linkArgs("held-request-link0001", to, from, "refines"))
	okResult(t, session, "memory_link", map[string]any{"request_id": "held-request-link0002", "withdraw": added["link_id"]})
	if got := okResult(t, session, "get", map[string]any{"id": from}); got["links"] == nil {
		t.Fatal("get without links")
	}
	if hits := okResult(t, session, "search", map[string]any{"query": "raised bed", "limit": 50, "budget_bytes": 32768})["records"].([]any); len(hits) < 40 {
		t.Fatalf("search gave %d hits", len(hits))
	}
	okResult(t, session, "signet_status", map[string]any{})
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("link calls with readers held took %s", d)
	}
}
