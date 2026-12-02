package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"go/parser"
	"go/token"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// hostileText is extracted text that would run if served as HTML.
const hostileText = "# Grafting\nUse a <script>fetch('/canary/c/1')</script> whip-and-tongue graft <img src=x onerror=\"fetch('/canary/c/2')\"> in early spring.\n"

func captureText(t *testing.T, e *oauthEnv, key, text string) map[string]any {
	t.Helper()
	return tool(t, e, "chaincode_capture", map[string]any{"request_id": key, "content": base64.StdEncoding.EncodeToString([]byte(text)),
		"media_type": "text/plain", "url": "https://example.com/grafting", "filename": "grafting.txt"})
}

// The chain-code page: sign-in first, then the text as escaped text with
// the cited range marked, captures, the claimed URL marked as claimed, a
// download link, the scriptless policy; a cite in a block links to it
// only when the block's version cites that chain code.
func TestChaincodePage(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "chainpage")
	e := startOAuth(t, sig)
	c := captureText(t, e, "chain-page-0000001", hostileText)
	id := c["chaincode_id"].(string)
	other := captureText(t, e, "chain-page-0000002", "Bud grafting in summer.")["chaincode_id"].(string)
	rec := tool(t, e, "memory_save", map[string]any{"request_id": "chain-page-0000003", "record": map[string]any{
		"kind": "decision", "summary": "Graft in early spring", "body": "Whip and tongue.", "basis": "user-direction", "reason": "Synthetic", "scope": orchardScope},
		"cites": []any{map[string]any{"chaincode_id": id, "quote": "whip-and-tongue graft"}}})
	got := tool(t, e, "get", map[string]any{"id": rec["record_id"]})
	cites := got["citations"].(map[string]any)[rec["id"].(string)].(map[string]any)["citations"].([]any)
	cit := cites[0].(map[string]any)["citation_id"].(string)
	p := tool(t, e, "puck_save", map[string]any{"request_id": "chain-page-0000004", "puck": map[string]any{"scope": orchardScope, "title": "Grafting", "blocks": []any{
		map[string]any{"type": "html", "html": `<p>Graft <cite data-chaincode="` + id + `">the guide</cite> not <cite data-chaincode="` + other + `">this</cite>.</p>`,
			"cites": []any{map[string]any{"chaincode_id": id}}},
	}}})
	e.enrollOwner(t)
	path := "/c/" + id
	if r, body := get(t, e.agent, path); r.StatusCode != 200 || strings.Contains(body, "Grafting") || !strings.Contains(body, "Sign in with your owner passkey") {
		t.Fatalf("unsigned: %d %s", r.StatusCode, body)
	}
	r, page := get(t, e.browser, path+"?cit="+cit)
	if r.StatusCode != 200 {
		t.Fatalf("signed: %d %s", r.StatusCode, page)
	}
	csp := r.Header.Get("Content-Security-Policy")
	if csp != chaincodePolicyFor() || !strings.Contains(csp, "script-src 'none'") || r.Header.Get("X-Frame-Options") != "DENY" || r.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers %v", r.Header)
	}
	for _, want := range []string{"&lt;script&gt;fetch(", `<mark id="cited">whip-and-tongue graft</mark>`, "(claimed, not verified)", `href="/b/` + c["sha256"].(string) + `"`, "Captures (1)"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, bad := range []string{"<script>", "<img src=x", "<script "} {
		if strings.Contains(page, bad) {
			t.Errorf("page holds %q", bad)
		}
	}
	// A citation of another chain code, or none, marks nothing.
	if _, plain := get(t, e.browser, "/c/"+other+"?cit="+cit); strings.Contains(plain, "<mark") {
		t.Error("another chain code's citation was marked")
	}
	for _, p := range []string{"/c/chc-x", "/c/" + id + "/x", "/c/chc-00000000000000000000000000"} {
		if r, _ := get(t, e.browser, p); r.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", p, r.StatusCode)
		}
	}
	// The puck links the cited chain code and leaves the other bare.
	_, puckPage := get(t, e.browser, "/p/"+p["puck_id"].(string))
	if !strings.Contains(puckPage, `<cite data-chaincode="`+id+`"><a class="cite-link" href="/c/`+id+`?cit=cit-`) || strings.Contains(puckPage, `href="/c/`+other) {
		t.Fatalf("cite links: %s", puckPage)
	}
}

// A chain code ID in two served signets is refused on its page, never
// guessed, as a puck's is.
func TestDuplicateChaincodeAcrossSignets(t *testing.T) {
	a, b := testfixture.NewServerSignet(t, "chaindupa"), testfixture.NewServerSignet(t, "chaindupb")
	e := startOAuth(t, a, b)
	raw, _ := json.Marshal(map[string]any{"request_id": "chain-dup-00000001", "content": base64.StdEncoding.EncodeToString([]byte("Dup")), "media_type": "text/plain"})
	_, r, _ := envelope(t, textOf(e.server.signets["/s/a/mcp"].call(context.Background(), pageAgent, "chaincode_capture", raw)))
	id := r["chaincode_id"].(string)
	store, _ := e.server.signets["/s/b/mcp"].memory.Store()
	if _, err := store.DB().Writer().Exec("INSERT INTO item_ids (id, type) VALUES (?, 'chaincode')", id); err != nil {
		t.Fatal(err)
	}
	e.enrollOwner(t)
	if r, _ := get(t, e.browser, "/c/"+id); r.StatusCode != http.StatusConflict {
		t.Fatalf("signed duplicate: %d", r.StatusCode)
	}
}

// get shows as many of a version's citations as fit, with their count,
// and citation_offset reads the rest; a block's get does the same beside
// its HTML.
func TestCitationsPageInGet(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "citepage")
	e := startOAuth(t, sig)
	// Twenty distinct quotes that each escape to about 3 KB of JSON.
	var text strings.Builder
	var cites []any
	id := ""
	for i := range 20 {
		q := strings.Repeat("<", 499) + string(rune('a'+i))
		text.WriteString(q + "\n")
		cites = append(cites, map[string]any{"quote": q})
	}
	id = captureText(t, e, "cite-page-00000001", text.String())["chaincode_id"].(string)
	for _, c := range cites {
		c.(map[string]any)["chaincode_id"] = id
	}
	rec := toolUnescaped(t, e, "memory_save", map[string]any{"request_id": "cite-page-00000002", "record": map[string]any{
		"kind": "decision", "summary": "Many angles", "body": "Cited twenty times.", "basis": "user-direction", "reason": "Synthetic", "scope": orchardScope}, "cites": cites})
	seen := map[string]bool{}
	offset := 0
	for range 20 {
		got := tool(t, e, "get", map[string]any{"id": rec["record_id"], "citation_offset": offset})
		page := got["citations"].(map[string]any)[rec["id"].(string)].(map[string]any)
		items := page["citations"].([]any)
		if page["count"].(float64) != 20 || len(items) == 0 {
			t.Fatalf("page %v", page)
		}
		for _, c := range items {
			seen[c.(map[string]any)["citation_id"].(string)] = true
		}
		next, more := page["next_offset"]
		if !more {
			break
		}
		if offset == 0 && len(items) == 20 {
			t.Fatal("twenty 3 KB citations fit one 32 KiB page")
		}
		offset = int(next.(float64))
	}
	if len(seen) != 20 {
		t.Fatalf("read %d of 20 citations", len(seen))
	}
	p := toolUnescaped(t, e, "puck_save", map[string]any{"request_id": "cite-page-00000003", "puck": map[string]any{"scope": orchardScope, "title": "Angles", "blocks": []any{
		map[string]any{"type": "html", "html": "<p>" + strings.Repeat("Angles. ", 2000) + "</p>", "cites": cites}}}})
	block := p["blocks"].([]any)[0].(map[string]any)
	got := tool(t, e, "get", map[string]any{"id": block["block_id"]})["block"].(map[string]any)
	if c := got["citations"].(map[string]any); c["count"].(float64) != 20 || len(c["citations"].([]any)) == 20 {
		t.Fatalf("block citations %v", c["count"])
	}
}

// Receipts name citations a carry dropped, a replay included; a board's
// elements-only change can't take cites.
func TestDroppedCitationsInReceipts(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "citedrop")
	e := startOAuth(t, sig)
	id := captureText(t, e, "cite-drop-00000001", "Plant bare-root trees in winter.")["chaincode_id"].(string)
	cites := []any{map[string]any{"chaincode_id": id, "quote": "bare-root"}}
	rec := tool(t, e, "memory_save", map[string]any{"request_id": "cite-drop-00000002", "record": map[string]any{
		"kind": "decision", "summary": "Bare-root in winter", "body": "Plant then.", "basis": "user-direction", "reason": "Synthetic", "scope": orchardScope}, "cites": cites})
	p := tool(t, e, "puck_save", map[string]any{"request_id": "cite-drop-00000003", "puck": map[string]any{"scope": orchardScope, "title": "Planting", "blocks": []any{
		map[string]any{"type": "html", "html": "<p>Bare-root.</p>", "cites": cites}, map[string]any{"type": "board"}}}})
	html, board := p["blocks"].([]any)[0].(map[string]any), p["blocks"].([]any)[1].(map[string]any)
	g := e.server.signets["/mcp"]
	store, _ := g.memory.Store()
	actor := "Synthetic Owner"
	if _, err := store.DB().Write(context.Background(), signetdb.Provenance{DeviceID: g.device, Actor: &actor, Via: signetdb.ViaCLI}, func(w *signetdb.Tx) error {
		if _, err := w.ExecContext(context.Background(), "INSERT INTO chaincode_removals (chaincode_id, reason, write_id) VALUES (?, 'test', ?)", id, w.WriteID); err != nil {
			return err
		}
		_, err := w.ExecContext(context.Background(), "DELETE FROM chaincode_text WHERE chaincode_id = ?", id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	fix := map[string]any{"request_id": "cite-drop-00000004", "record": map[string]any{"kind": "decision", "summary": "Bare-root in winter", "body": "Plant then, before bud break.",
		"basis": "user-direction", "reason": "Synthetic", "scope": orchardScope, "record_id": rec["record_id"], "supersedes": []any{rec["id"]}}}
	for range 2 {
		if r := tool(t, e, "memory_save", fix); asJSON(r["dropped_citations"]) != `["`+id+`"]` {
			t.Fatalf("memory_save receipt %v", r)
		}
	}
	change := map[string]any{"request_id": "cite-drop-00000005", "puck": map[string]any{"puck_id": p["puck_id"], "blocks": []any{
		map[string]any{"block_id": html["block_id"], "base_version": html["version_id"], "html": "<p>Bare-root, in winter.</p>"}}}}
	for range 2 {
		r := tool(t, e, "puck_save", change)
		if got := r["blocks"].([]any)[0].(map[string]any); asJSON(got["dropped_citations"]) != `["`+id+`"]` {
			t.Fatalf("puck_save receipt %v", r)
		}
	}
	raw, _ := json.Marshal(map[string]any{"request_id": "cite-drop-00000006", "puck": map[string]any{"puck_id": p["puck_id"], "blocks": []any{
		map[string]any{"block_id": board["block_id"], "base_seq": 0, "elements": []any{}, "cites": []any{}}}}})
	if ok, _, code := envelope(t, textOf(g.call(context.Background(), pageAgent, "puck_save", raw))); ok || code != "input.invalid" {
		t.Fatalf("cites on an elements-only board change: %s", code)
	}
}

// toolUnescaped is tool with the input's <, > and & sent as themselves, as
// clients send them, so a test's quotes stay within the input cap.
func toolUnescaped(t *testing.T, e *oauthEnv, name string, args any) map[string]any {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(args); err != nil {
		t.Fatal(err)
	}
	res := e.server.signets["/mcp"].call(context.Background(), pageAgent, name, bytes.TrimSpace(b.Bytes()))
	ok, r, code := envelope(t, textOf(res))
	if !ok {
		t.Fatalf("%s: %s (%s)", name, code, textOf(res))
	}
	return r
}

// The bookmark import reaches no fetcher or network package: it parses
// and writes (acceptance 3).
func TestBookmarkImportImportsNoFetcher(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "bookmark_import.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range f.Imports {
		name, _ := strconv.Unquote(spec.Path.Value)
		if name == "net" || strings.HasPrefix(name, "net/") || strings.HasSuffix(name, "/internal/fetch") || name == "os/exec" {
			t.Errorf("bookmark_import.go imports %s", name)
		}
	}
}

// /b/ stops serving a removed chain code's snapshot at once, and serves
// the same bytes again while anything live names them.
func TestRemovedSnapshotIsNotServed(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "snapgone")
	e := startOAuth(t, sig)
	c := captureText(t, e, "snap-gone-00000001", "A snapshot to remove.")
	id, sha := c["chaincode_id"].(string), c["sha256"].(string)
	e.enrollOwner(t)
	if r, _ := get(t, e.browser, "/b/"+sha); r.StatusCode != http.StatusOK {
		t.Fatalf("before removal: %d", r.StatusCode)
	}
	g := e.server.signets["/mcp"]
	store, _ := g.memory.Store()
	actor := "Synthetic Owner"
	if _, err := store.DB().Write(context.Background(), signetdb.Provenance{DeviceID: g.device, Actor: &actor, Via: signetdb.ViaCLI}, func(w *signetdb.Tx) error {
		if _, err := w.ExecContext(context.Background(), "INSERT INTO chaincode_removals (chaincode_id, reason, write_id) VALUES (?, 'test', ?)", id, w.WriteID); err != nil {
			return err
		}
		_, err := w.ExecContext(context.Background(), "DELETE FROM chaincode_text WHERE chaincode_id = ?", id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if r, body := get(t, e.browser, "/b/"+sha); r.StatusCode != http.StatusGone || strings.Contains(body, "A snapshot") {
		t.Fatalf("after removal: %d %q", r.StatusCode, body)
	}
	// The same bytes captured again make a new, live chain code: served.
	again := captureText(t, e, "snap-gone-00000003", "A snapshot to remove.")
	if again["chaincode_id"] == id || again["sha256"] != sha {
		t.Fatalf("recapture %v", again)
	}
	if r, _ := get(t, e.browser, "/b/"+sha); r.StatusCode != http.StatusOK {
		t.Fatalf("a live chain code with the same bytes: %d", r.StatusCode)
	}
	tool(t, e, "attachment_save", map[string]any{"request_id": "snap-gone-00000002", "attachment": map[string]any{"scope": orchardScope, "name": "same.txt",
		"media_type": "text/plain", "content": base64.StdEncoding.EncodeToString([]byte("A snapshot to remove."))}})
	if r, _ := get(t, e.browser, "/b/"+sha); r.StatusCode != http.StatusOK {
		t.Fatalf("an attachment with the same bytes: %d", r.StatusCode)
	}
}
