package server

import (
	"encoding/base64"
	"os"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// attachment_save, get on an attachment, the attachment search class and
// bounty_prime's attachments, over MCP, with text extracted in the child.
func TestAttachmentToolsOverMCP(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "attachments")
	nameBounties(t, sig, "orchard")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	scope := map[string]any{"kind": "project", "id": "orchard"}
	md := "# Hedge plan\n\nPlant hawthorn whips in March, five to a metre.\n"
	r := okResult(t, session, "attachment_save", map[string]any{"request_id": "att-save-0000001", "attachment": map[string]any{
		"scope": scope, "name": "notes/hedge.md", "media_type": "text/markdown", "content": base64.StdEncoding.EncodeToString([]byte(md))}})
	id, version := r["attachment_id"].(string), r["version_id"].(string)
	if r["text"] != "extracted" || !strings.Contains(r["link"].(string), "/b/") {
		t.Fatalf("receipt %v", r)
	}
	got := okResult(t, session, "get", map[string]any{"id": id})["attachment"].(map[string]any)
	if !strings.Contains(got["text"].(string), "hawthorn") || got["content"] != base64.StdEncoding.EncodeToString([]byte(md)) {
		t.Fatalf("get %v", got)
	}
	found := okResult(t, session, "search", map[string]any{"query": "hawthorn", "in": []string{"attachment"}})
	if hits := found["attachments"].([]any); len(hits) != 1 || hits[0].(map[string]any)["attachment_id"] != id {
		t.Fatalf("search %v", found)
	}
	if recs := okResult(t, session, "search", map[string]any{"query": "hawthorn"})["records"].([]any); len(recs) != 0 {
		t.Fatalf("attachment text in records: %v", recs)
	}
	prime := okResult(t, session, "bounty_prime", map[string]any{"scope": scope})
	if list := prime["attachments"].([]any); len(list) != 1 {
		t.Fatalf("bounty_prime attachments %v", prime["attachments"])
	}
	if _, text := call(t, session, "memory_context", map[string]any{"event": "prompt", "prompt": "when do I plant the hawthorn?", "shape": "text"}); strings.Contains(strings.ToLower(text), "hawthorn") {
		t.Fatalf("memory_context injected attachment text: %s", text)
	}
	renamed := okResult(t, session, "attachment_save", map[string]any{"request_id": "att-save-0000002", "attachment": map[string]any{
		"attachment_id": id, "base_version": version, "name": "notes/hedge-plan.md"}})
	if renamed["text"] != "kept" {
		t.Fatalf("rename %v", renamed)
	}
	if code := failCode(t, session, "attachment_save", map[string]any{"request_id": "att-save-0000003", "attachment": map[string]any{
		"attachment_id": id, "base_version": version, "note": "late"}}); code != "item.stale" {
		t.Fatalf("stale: %s", code)
	}
	for _, content := range []string{"not base64!", "aGVsbG8\n", "aGVsbG8"} {
		if code := failCode(t, session, "attachment_save", map[string]any{"request_id": "att-save-bad-" + content[:3], "attachment": map[string]any{
			"scope": scope, "name": "x.txt", "media_type": "text/plain", "content": content}}); code != "input.invalid" {
			t.Fatalf("content %q: %s", content, code)
		}
	}
	// Changing only the media type to an extractable one extracts the
	// current bytes.
	plain := okResult(t, session, "attachment_save", map[string]any{"request_id": "att-save-0000005", "attachment": map[string]any{
		"scope": scope, "name": "raw.bin", "media_type": "application/octet-stream", "content": base64.StdEncoding.EncodeToString([]byte("Espalier the apple"))}})
	if plain["text"] != "none" {
		t.Fatalf("octet-stream %v", plain)
	}
	retyped := okResult(t, session, "attachment_save", map[string]any{"request_id": "att-save-0000006", "attachment": map[string]any{
		"attachment_id": plain["attachment_id"], "base_version": plain["version_id"], "media_type": "text/plain"}})
	if retyped["text"] != "extracted" {
		t.Fatalf("retyped %v", retyped)
	}
	// A type with no extraction saves without text.
	png := okResult(t, session, "attachment_save", map[string]any{"request_id": "att-save-0000004", "attachment": map[string]any{
		"scope": scope, "name": "sketch.png", "media_type": "image/png", "content": base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nrest"))}})
	if png["text"] != "none" {
		t.Fatalf("png %v", png)
	}
}

// A PDF attachment's text comes from PDFium in the child. PDFium's compile
// takes minutes in a race-built child, so this runs on a plain build in
// bin/ci's plain step.
func TestAttachmentSaveExtractsPDF(t *testing.T) {
	plainBuildOnly(t)
	pdf, err := os.ReadFile("../extract/testdata/pages/pdf-go-core.pdf")
	if err != nil {
		t.Fatal(err)
	}
	sig := testfixture.NewServerSignet(t, "pdf-attachment")
	nameBounties(t, sig, "library")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	r := okResult(t, session, "attachment_save", map[string]any{"request_id": "att-save-pdf-001", "attachment": map[string]any{
		"scope": map[string]any{"kind": "project", "id": "library"}, "name": "hours.pdf", "media_type": "application/pdf", "content": base64.StdEncoding.EncodeToString(pdf)}})
	if r["text"] != "extracted" {
		t.Fatalf("receipt %v", r)
	}
	found := okResult(t, session, "search", map[string]any{"query": "reviewed after six months", "in": []string{"attachment"}})
	if hits := found["attachments"].([]any); len(hits) == 0 {
		t.Fatalf("search %v", found)
	}
}

// The extractor's cache is made under state_dir, 0700 (#332 review).
func TestExtractCacheUnderStateDir(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "cache")
	c := testConfig(t, sig)
	startServer(t, c)
	info, err := os.Stat(c.ExtractCacheDir())
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("cache %v %v", info, err)
	}
	if !strings.HasPrefix(c.ExtractCacheDir(), c.StateDir) {
		t.Fatalf("cache outside state_dir: %s", c.ExtractCacheDir())
	}
}
