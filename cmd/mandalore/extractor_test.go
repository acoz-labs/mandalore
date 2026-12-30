package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
)

// The text extractor of a server these tests start is this test binary, given
// `extract` and only GOMAXPROCS. It must answer as the program does and never
// run the suite (#520).
func TestServersExtractorReadsText(t *testing.T) {
	if len(os.Args) == 2 && os.Args[1] == "extract" {
		t.Fatal("the suite is running as an extractor's child") // and would start copies of itself without end
	}
	// Given no request, the child refuses, and prints nothing else. One that
	// runs the suite, first or instead, prints the suite's result or is still
	// running at the limit. The wait covers what its own children hold open.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "extract")
	child.Env = []string{"GOMAXPROCS=2"}
	child.WaitDelay = time.Second
	out, err := child.Output()
	if want := `{"pages":0,"truncated":false,"size":0,"error":"no request line","kind":"invalid"}` + "\n"; string(out) != want {
		t.Errorf("the extractor's child ran something else: %v, printed %q", err, out)
	}

	s := scene{embedtest.ShortDir(t)}
	if err := os.MkdirAll(filepath.Dir(s.signet()), 0700); err != nil {
		t.Fatal(err)
	}
	made := runProgram(t, "", "signet", "create", "--to", s.signet(), "--name", "Example", "--device-label", "Example server")
	s.write(t, freeAddress(t), made.out.Result.(map[string]any)["signet_id"].(string))
	r := serveScene(t, s.config())
	bounty := map[string]any{"kind": "project", "id": "orchard"}
	r.call("bounty_save", map[string]any{"request_id": "extractor-bounty-0001", "label": map[string]any{
		"scope": bounty, "name": "Orchard", "description": "Fruit trees.", "reason": "Synthetic test"}})
	// Not a PDF: a race-built child compiles PDFium for longer than a request may take.
	const text = "Plant hawthorn whips in March."
	raw, _ := json.Marshal(r.call("attachment_save", map[string]any{"request_id": "extractor-save-0001", "attachment": map[string]any{
		"scope": bounty, "name": "hedge.txt", "media_type": "text/plain",
		"content": base64.StdEncoding.EncodeToString([]byte(text))}}).StructuredContent)
	var saved struct {
		Result struct {
			ID string `json:"attachment_id"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &saved) != nil || !strings.Contains(string(raw), `"text":"extracted"`) {
		t.Fatalf("the server's extractor gave no text: %s", raw)
	}
	raw, _ = json.Marshal(r.call("get", map[string]any{"id": saved.Result.ID}).StructuredContent)
	if !strings.Contains(string(raw), `"text":"`+text+`"`) {
		t.Fatalf("the server's extractor read other text: %s", raw)
	}
	r.end(syscall.SIGTERM) // a killed server leaves its extractor compiling PDFium
}
