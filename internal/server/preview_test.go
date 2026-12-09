package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// The record preview a board's record link opens (#419): the owner's
// session only (a bare 401 signed out, never the sign-in page); the
// record read only in the puck's own signet; withdrawn shows only that;
// missing is 404 with its note; citations link the chain-code page at the
// cited range; record text arrives as JSON, never as markup.
func TestRecordPreview(t *testing.T) {
	a, b := testfixture.NewServerSignet(t, "previewa"), testfixture.NewServerSignet(t, "previewb")
	e := startOAuth(t, a, b)
	g := e.server.signets["/s/a/mcp"]
	call := func(g *signet, name string, args any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(args)
		ok, r, code := envelope(t, textOf(g.call(t.Context(), pageAgent, name, raw)))
		if !ok {
			t.Fatalf("%s: %s", name, code)
		}
		return r
	}
	puck := call(g, "puck_save", map[string]any{"request_id": "preview-puck-000001", "puck": map[string]any{"scope": orchardScope, "title": "Plan"}})["puck_id"].(string)
	chc := call(g, "chaincode_capture", map[string]any{"request_id": "preview-chc-0000001", "content": "R3JhZnQgaW4gZWFybHkgc3ByaW5nLg==",
		"media_type": "text/plain", "url": "https://example.com/grafting", "filename": "grafting.txt"})["chaincode_id"].(string)
	rec := call(g, "memory_save", map[string]any{"request_id": "preview-rec-0000001", "record": map[string]any{
		"kind": "decision", "summary": "Graft <b>early</b>", "body": "<script>fetch('/canary')</script>", "basis": "user-direction", "reason": "Synthetic", "scope": orchardScope},
		"cites": []any{map[string]any{"chaincode_id": chc, "quote": "early spring"}}})["record_id"].(string)
	gone := call(g, "memory_save", map[string]any{"request_id": "preview-rec-0000002", "record": map[string]any{
		"kind": "fact", "summary": "Secret summary", "body": "Secret body", "basis": "user-direction", "reason": "Synthetic"}})["record_id"].(string)
	vis := call(g, "get", map[string]any{"id": gone})["visibility"].(map[string]any)["visibility"].(map[string]any)
	call(g, "memory_withdraw", map[string]any{"request_id": "preview-withdraw-01", "record_id": gone,
		"expected_content_heads": vis["content_heads"], "expected_visibility_heads": vis["visibility_heads"], "reason": "Withdrawn in a test"})
	other := call(e.server.signets["/s/b/mcp"], "memory_save", map[string]any{"request_id": "preview-rec-0000003", "record": map[string]any{
		"kind": "fact", "summary": "Signet b's record", "body": "Elsewhere.", "basis": "user-direction", "reason": "Synthetic"}})["record_id"].(string)
	path := func(id string) string { return "/p/" + puck + "/records/" + id }

	e.enrollOwner(t)
	if r, body := get(t, e.agent, path(rec)); r.StatusCode != http.StatusUnauthorized || strings.Contains(body, "Graft") || strings.Contains(body, "passkey") {
		t.Fatalf("signed out: %d %q", r.StatusCode, body)
	}
	read := func(id string, status int) PreviewView {
		t.Helper()
		r, body := get(t, e.browser, path(id))
		if r.StatusCode != status || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Access-Control-Allow-Origin") != "" || r.Header.Get("Content-Security-Policy") != filePolicy {
			t.Fatalf("%s: %d %v %s", id, r.StatusCode, r.Header, body)
		}
		var v PreviewView
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	v := read(rec, 200)
	if v.State != "visible" || len(v.Heads) != 1 || v.Heads[0].Summary != "Graft <b>early</b>" || v.Heads[0].Citations.Count != 1 || len(v.Notes) != 0 {
		t.Fatalf("visible: %+v", v)
	}
	cit := v.Heads[0].Citations.Citations[0].CitationID
	if link := v.CitationLinks[cit]; link != "/c/"+chc+"?cit="+cit {
		t.Fatalf("citation link %q", link)
	}
	if _, page := get(t, e.browser, v.CitationLinks[cit]); !strings.Contains(page, `<mark id="cited">early spring</mark>`) {
		t.Error("the citation link doesn't mark the cited range")
	}
	if w := read(gone, 200); w.State != "withdrawn" || len(w.Heads) != 0 || w.Kind != "" || len(w.Notes) != 1 || w.Notes[0] != memory.NoteWithdrawn {
		t.Fatalf("withdrawn: %+v", w)
	}
	for _, id := range []string{other, "rec-01jdq5x8k2m4n6p8r0s2t4v6w8"} {
		if m := read(id, 404); m.State != "missing" || len(m.Heads) != 0 || len(m.Notes) != 1 || m.Notes[0] != memory.NoteNotPresent {
			t.Fatalf("%s: %+v", id, m)
		}
	}
	for _, p := range []string{path("REC-x"), path("chc-" + strings.Repeat("0", 26)), "/p/puck-01jdq5x8k2m4n6p8r0s2t4v6w8/records/" + rec, path(rec) + "/x"} {
		if r, _ := get(t, e.browser, p); r.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", p, r.StatusCode)
		}
	}
	if r, _ := e.postJSON(t, e.browser, path(rec), map[string]any{}); r.StatusCode == http.StatusOK {
		t.Error("a POST was answered")
	}
	if r, _ := get(t, e.browser, path(rec), "Origin", "https://evil.example"); r.StatusCode != http.StatusForbidden {
		t.Errorf("a cross-origin read: %d", r.StatusCode)
	}
}
