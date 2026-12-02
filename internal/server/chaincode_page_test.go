package server

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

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
