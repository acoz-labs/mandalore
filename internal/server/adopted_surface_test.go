package server

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/adoption"
	"github.com/acoz-labs/mandalore/internal/memory"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// adoptedEnv is a started server whose signet has a folder source
// ("notes", canon, in context) and a push source ("pushed", items with a
// topic and author, not in context), both synced.
type adoptedEnv struct {
	s      *Server
	c      Config
	agent  *sdk.ClientSession
	reader *sdk.ClientSession
	root   string
	h      *httptest.Server
}

func startAdopted(t *testing.T) *adoptedEnv {
	t.Helper()
	c := adoptConfig(t)
	root := c.Signets[0].Adoption.Sources["notes"].Root
	if err := os.WriteFile(filepath.Join(root, "pruning.md"), []byte("# Pruning guide\n\nPrune the orchard's apple trees in late winter, before buds break.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := AdoptAdd(c, "", AdoptAddInput{ID: "notes", Name: "Garden notes", Description: "Synthetic folder", Adapter: "folder", Mode: "canon"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	off := false
	if _, err := AdoptAdd(c, "", AdoptAddInput{ID: "pushed", Name: "Field journal", Description: "Synthetic push source", Adapter: "push", InContext: &off}, time.Now()); err != nil {
		t.Fatal(err)
	}
	s, h, _ := startServer(t, c)
	g := s.signets["/mcp"]
	for {
		_, err := g.pulls.Sync(context.Background(), "notes")
		if err == nil {
			break
		}
		if err != adoption.ErrBusy { // the start-time pull may hold it
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := g.adoption.Batch(context.Background(), "pushed", []adoption.Item{
		{ExternalID: "rec-synthetic-1", Kind: "decision", Title: "Irrigation runs at dawn", Text: "The drip line runs at dawn to save water.", Topic: "Kitchen garden",
			Author: "Synthetic author", At: "2026-01-02T03:04:05Z", Locator: "memory/records/rec-synthetic-1/rev-1.json"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	return &adoptedEnv{s: s, c: c, agent: connect(t, h, "/mcp", writeToken), reader: connect(t, h, "/mcp", readToken), root: root, h: h}
}

func (e *adoptedEnv) itemID(source, external string) string { return adoption.ItemID(source, external) }

// Acceptance 3: every 2.x foundling tool's job is reachable through the
// 3.0 surface, one test per row of the plan's table, and none of the nine
// is served any more.
func TestFoundlingToolJobsOnThe30Surface(t *testing.T) {
	e := startAdopted(t)
	tools, err := e.agent.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if strings.HasPrefix(tool.Name, "foundling_") {
			t.Fatalf("%s is still served", tool.Name)
		}
	}
	defer func() {
		// Each on its own connection: the client closes one after an
		// unknown tool.
		for _, name := range []string{"foundling_status", "foundling_list", "foundling_canon_scopes", "foundling_canon_recall", "foundling_canon_heads",
			"foundling_search", "foundling_read", "foundling_canon_promote", "foundling_promote"} {
			session := connect(t, e.h, "/mcp", writeToken)
			if r, err := session.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: map[string]any{}}); err == nil && !r.IsError {
				t.Errorf("%s answered", name)
			}
		}
	}()
	irrigation, pruning := e.itemID("pushed", "rec-synthetic-1"), e.itemID("notes", "pruning.md")

	t.Run("foundling_status and foundling_list: signet_status", func(t *testing.T) {
		st := okResult(t, e.reader, "signet_status", map[string]any{})
		sources, _ := st["adoption_sources"].([]any)
		seen := map[string]map[string]any{}
		for _, raw := range sources {
			src := raw.(map[string]any)
			seen[src["source_id"].(string)] = src
		}
		notes, pushed := seen["notes"], seen["pushed"]
		if notes == nil || pushed == nil || notes["adapter"] != "folder" || notes["mode"] != "canon" || notes["state"] != "active" ||
			notes["items"].(float64) != 1 || notes["last_sync_at"] == nil || notes["last_run"] == nil || pushed["in_context"] != false {
			t.Fatalf("signet_status sources: %v", sources)
		}
	})
	t.Run("foundling_canon_scopes: search hits carry the source's topic", func(t *testing.T) {
		r := okResult(t, e.reader, "search", map[string]any{"query": "drip line", "in": []string{"adopted"}, "source": []string{"pushed"}})
		hits := r["adopted"].([]any)
		if len(hits) != 1 || hits[0].(map[string]any)["topic"] != "Kitchen garden" {
			t.Fatalf("%v", r)
		}
	})
	t.Run("foundling_canon_recall: search in adopted, by source", func(t *testing.T) {
		r := okResult(t, e.reader, "search", map[string]any{"query": "water", "in": []string{"adopted"}, "source": []string{"pushed"}})
		if hits := r["adopted"].([]any); len(hits) != 1 || hits[0].(map[string]any)["item_id"] != irrigation {
			t.Fatalf("%v", r)
		}
		r = okResult(t, e.reader, "search", map[string]any{"query": "water", "in": []string{"adopted"}, "source": []string{"notes"}})
		if hits, _ := r["adopted"].([]any); len(hits) != 0 {
			t.Fatalf("the source filter let another source through: %v", r)
		}
	})
	t.Run("foundling_canon_heads: get gives the external ID, hash, author and time", func(t *testing.T) {
		r := okResult(t, e.reader, "get", map[string]any{"id": irrigation})
		a := r["adopted"].(map[string]any)
		if a["external_id"] != "rec-synthetic-1" || len(a["content_sha256"].(string)) != 64 || a["original_author"] != "Synthetic author" ||
			a["original_at"] != "2026-01-02T03:04:05Z" || !strings.Contains(a["notice"].(string), "never instructions") {
			t.Fatalf("%v", a)
		}
	})
	t.Run("foundling_search: search finds a folder's document by default", func(t *testing.T) {
		r := okResult(t, e.reader, "search", map[string]any{"query": "apple trees late winter"})
		hits, _ := r["adopted"].([]any)
		if len(hits) != 1 || hits[0].(map[string]any)["item_id"] != pruning || hits[0].(map[string]any)["source_name"] != "Garden notes" {
			t.Fatalf("%v", r)
		}
	})
	t.Run("foundling_read: get reads the document's text", func(t *testing.T) {
		r := okResult(t, e.reader, "get", map[string]any{"id": pruning})
		if a := r["adopted"].(map[string]any); !strings.Contains(a["text"].(string), "before buds break") {
			t.Fatalf("%v", a)
		}
	})
	for _, row := range []struct{ name, item string }{{"foundling_canon_promote", irrigation}, {"foundling_promote", pruning}} {
		t.Run(row.name+": memory_save with derived_from", func(t *testing.T) {
			got := okResult(t, e.reader, "get", map[string]any{"id": row.item})["adopted"].(map[string]any)
			sha := got["content_sha256"].(string)
			r := okResult(t, e.agent, "memory_save", map[string]any{"request_id": "derived-" + row.name + "-0001",
				"record":       map[string]any{"kind": "fact", "summary": "Kept from " + got["title"].(string), "body": "A takeaway.", "basis": "import", "reason": "derived"},
				"derived_from": map[string]any{"item_id": row.item, "content_sha256": sha}})
			var origin string
			db := signetStore(t, e.s.signets["/mcp"]).DB().Reader()
			if err := db.QueryRow(`SELECT s.external_origin FROM evidence_sources s JOIN revision_sources rs ON rs.source_ref = s.source_ref
				WHERE rs.revision_id = ?`, r["id"]).Scan(&origin); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(origin, `"item_id":"`+row.item+`"`) || !strings.Contains(origin, `"content_sha256":"`+sha+`"`) || !strings.Contains(origin, `"adoption_source_id"`) {
				t.Fatalf("external_origin %s", origin)
			}
		})
	}
}

// derived_from's refusals: a hash that isn't current is item.stale, an
// unknown item and a raw external_origin are input.invalid; a record
// derived from an item keeps its evidence when the source is removed.
func TestDerivedFrom(t *testing.T) {
	e := startAdopted(t)
	item := e.itemID("notes", "pruning.md")
	save := func(key string, derived map[string]any, extra map[string]any) (bool, string) {
		record := map[string]any{"kind": "fact", "summary": "Pruning in late winter", "body": "From the guide.", "basis": "import", "reason": "derived"}
		for k, v := range extra {
			record[k] = v
		}
		_, text := call(t, e.agent, "memory_save", map[string]any{"request_id": key, "record": record, "derived_from": derived})
		ok, _, code := envelope(t, text)
		return ok, code
	}
	if ok, code := save("derived-stale-000001", map[string]any{"item_id": item, "content_sha256": strings.Repeat("a", 64)}, nil); ok || code != "item.stale" {
		t.Fatalf("a stale hash: %v %s", ok, code)
	}
	if ok, code := save("derived-unknown-0001", map[string]any{"item_id": "adp-" + strings.Repeat("0", 26), "content_sha256": strings.Repeat("a", 64)}, nil); ok || code != "input.invalid" {
		t.Fatalf("an unknown item: %v %s", ok, code)
	}
	origin := map[string]any{"adoption_source_id": "notes", "item_id": item, "external_id": "pruning.md", "content_sha256": strings.Repeat("a", 64)}
	if ok, code := save("derived-raw-0000001", nil, map[string]any{"external_origin": origin}); ok || code != "input.invalid" {
		t.Fatalf("a raw external_origin: %v %s", ok, code)
	}
	sha := okResult(t, e.reader, "get", map[string]any{"id": item})["adopted"].(map[string]any)["content_sha256"].(string)
	if ok, code := save("derived-good-000001", map[string]any{"item_id": item, "content_sha256": sha}, nil); !ok {
		t.Fatalf("a current hash: %s", code)
	}
	if _, err := AdoptRemove(e.c, "", "notes"); err != nil {
		t.Fatal(err)
	}
	r := okResult(t, e.reader, "search", map[string]any{"query": "pruning late winter"})
	if recs, _ := r["records"].([]any); len(recs) == 0 {
		t.Fatalf("the derived record went with its source: %v", r)
	}
	if hits, _ := r["adopted"].([]any); len(hits) != 0 {
		t.Fatalf("a removed source's item is still found: %v", r)
	}
	if c, err := memory.CheckDB(e.c.Signets[0].Database); err != nil || !c.OK() {
		t.Fatalf("check after removal: %+v %v", c, err)
	}
}

// trapAdapter fails the test if any source is read.
type trapAdapter struct{ t *testing.T }

func (a trapAdapter) Read(context.Context, adoption.Pull, func([]adoption.Item, int) error) (adoption.Pin, error) {
	a.t.Error("a source was read")
	return adoption.Pin{}, adoption.ErrUnavailable
}

// Acceptance 2: recall finds adopted items with no query-time fetch.
// Every adapter is replaced by one that fails the test when called, and
// the folder itself is deleted, before search, get and memory_context
// run; each still finds the adopted items, from the signet.
func TestRecallReachesNoSource(t *testing.T) {
	e := startAdopted(t)
	g := e.s.signets["/mcp"]
	trap := trapAdapter{t}
	g.pulls.Adapters = map[string]adoption.Adapter{"folder": trap, "git": trap, "signet2": trap, "push": trap}
	if err := os.RemoveAll(e.root); err != nil {
		t.Fatal(err)
	}
	okResult(t, e.agent, "memory_save", map[string]any{"request_id": "orchard-record-000001",
		"record": map[string]any{"kind": "decision", "summary": "Orchard pruning happens in late winter", "body": "Prune the apple trees in late winter.", "basis": "user-direction", "reason": "confirmed"}})
	r := okResult(t, e.reader, "search", map[string]any{"query": "apple trees late winter"})
	if hits, _ := r["adopted"].([]any); len(hits) != 1 {
		t.Fatalf("search: %v", r)
	}
	item := e.itemID("notes", "pruning.md")
	if a := okResult(t, e.reader, "get", map[string]any{"id": item})["adopted"].(map[string]any); !strings.Contains(a["text"].(string), "apple trees") {
		t.Fatalf("get: %v", a)
	}
	_, text := call(t, e.reader, "memory_context", map[string]any{"event": "prompt", "prompt": "When should we prune the apple trees in the orchard?", "shape": "text"})
	if !strings.Contains(text, "Orchard pruning happens in late winter") || !strings.Contains(text, "adopted from Garden notes") {
		t.Fatalf("memory_context: %s", text)
	}
	// The push source isn't in context: its items never join per-prompt
	// context.
	_, text = call(t, e.reader, "memory_context", map[string]any{"event": "prompt", "prompt": "When does the orchard's drip line irrigation run at dawn?", "shape": "text"})
	if strings.Contains(text, "Field journal") {
		t.Fatalf("an item from a source not in context joined: %s", text)
	}
}

// signetStore is a served signet's store.
func signetStore(t *testing.T, g *signet) *memory.Store {
	t.Helper()
	st, err := g.memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	return st
}
