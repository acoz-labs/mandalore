package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// The adopt commands register, re-pin, list and remove sources through the
// CLI, with the network trapped: none of them fetches anything.
func TestAdoptCommands(t *testing.T) {
	s := testfixture.NewServerSignet(t, "adopt")
	state := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := serverdb.Create(context.Background(), filepath.Join(state, "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	raw, _ := json.Marshal(map[string]any{"listen": "127.0.0.1:8730", "public_url": "https://memory.example.com", "state_dir": state, "owner": map[string]any{"name": "Example"},
		"signets": []any{map[string]any{"slug": "primary", "database": s.Database, "signet_id": s.SignetID}}})
	config := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(config, raw, 0600); err != nil {
		t.Fatal(err)
	}
	trapNetwork(t)
	cli := func(args ...string) (int, map[string]any) {
		var out, errout bytes.Buffer
		code := run(context.Background(), args, strings.NewReader(""), &out, &errout)
		var v map[string]any
		if err := json.Unmarshal(out.Bytes(), &v); err != nil {
			t.Fatalf("%v: not JSON: %s", args, out.String())
		}
		return code, v
	}
	code, v := cli("adopt", "add", "--config", config, "--id", "pushed", "--name", "Pushed", "--description", "Synthetic push source", "--adapter", "push")
	result, _ := v["result"].(map[string]any)
	if code != 0 || !strings.HasPrefix(result["ingest_token"].(string), "mit_") {
		t.Fatalf("add: %d %v", code, v)
	}
	code, v = cli("adopt", "add", "--config", config, "--id", "docs", "--name", "Docs", "--description", "Pinned documents",
		"--adapter", "git", "--locator", "https://git.example.com/docs.git", "--pin", strings.Repeat("a", 40), "--in-context", "off")
	if code != 0 {
		t.Fatalf("add git: %d %v", code, v)
	}
	if code, v = cli("adopt", "repin", "--config", config, "--pin", strings.Repeat("b", 40), "docs"); code != 0 {
		t.Fatalf("repin: %d %v", code, v)
	}
	code, v = cli("adopt", "list", "--config", config)
	list, _ := v["result"].([]any)
	if code != 0 || len(list) != 2 || strings.Contains(asText(v), "mit_") {
		t.Fatalf("list: %d %v", code, v)
	}
	if code, v = cli("adopt", "remove", "--config", config, "pushed"); code != 0 {
		t.Fatalf("remove: %d %v", code, v)
	}
	for _, args := range [][]string{
		{"adopt"},
		{"adopt", "fetch", "--config", config},
		{"adopt", "remove", "--config", config},
		{"adopt", "list", "--config", config, "--in-context", "on"},
		{"adopt", "add", "--config", config, "--in-context", "maybe"},
	} {
		if code, v := cli(args...); code != 2 {
			t.Errorf("%v: %d %v", args, code, v)
		}
	}
	if code, v := cli("adopt", "remove", "--config", config, "pushed"); code != 1 || v["error"].(map[string]any)["code"] != "adopt.failed" {
		t.Errorf("second remove: %d %v", code, v)
	}
}

func asText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
