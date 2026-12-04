package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/server"
)

// decodeResult decodes an envelope's result as JSON into v.
func decodeResult(t *testing.T, out api.Envelope, v any) {
	t.Helper()
	raw, _ := json.Marshal(out.Result)
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}

// Every catalog operation runs through `mandalore call` on a signet.db, or
// needs no signet (#376: an operation stays only if it does). A new
// operation fails this test until it is added here.
func TestEveryOperationRunsThroughCallOnASignet(t *testing.T) {
	config, _ := callConfig(t)
	ran := map[string]bool{}
	call := func(name, input string, flags ...string) api.Envelope {
		t.Helper()
		out, code := cli(t, append([]string{"call", name, "--config", config}, flags...), input)
		if code != 0 || !out.OK {
			t.Fatalf("%s: %d %+v", name, code, out.Error)
		}
		ran[name] = true
		return out
	}
	var saved struct {
		ID       string `json:"id"`
		RecordID string `json:"record_id"`
	}
	decodeResult(t, call("memory_remember", `{"kind":"fact","summary":"Orchard","body":"Prune in winter","basis":"user-direction","reason":"Confirmed","scope":{"kind":"project","id":"orchard"}}`), &saved)
	call("memory_journal_append", `{"kind":"work","summary":"Pruned the orchard","scope":{"kind":"project","id":"orchard"}}`)
	call("memory_name_scope", `{"scope":{"kind":"project","id":"orchard"},"name":"Orchard","description":"Fruit trees","reason":"Named"}`)
	var history struct {
		MoveHeads []string `json:"move_heads"`
	}
	decodeResult(t, call("memory_history", `{"record_id":"`+saved.RecordID+`"}`, "--read-only"), &history)
	move, _ := json.Marshal(map[string]any{"record_id": saved.RecordID, "scope": map[string]string{"kind": "project", "id": "garden"}, "expected_content_heads": []string{saved.ID}, "expected_move_heads": []string{}, "reason": "It is the garden's"})
	call("memory_move", string(move))
	var visibility struct {
		State struct {
			ContentHeads    []string `json:"content_heads"`
			VisibilityHeads []string `json:"visibility_heads"`
		} `json:"visibility"`
	}
	visibilityHistory := `{"record_id":"` + saved.RecordID + `"}`
	decodeResult(t, call("memory_visibility_history", visibilityHistory, "--read-only"), &visibility)
	withdraw, _ := json.Marshal(map[string]any{"record_id": saved.RecordID, "expected_content_heads": visibility.State.ContentHeads, "expected_visibility_heads": visibility.State.VisibilityHeads, "reason": "Withdrawn"})
	call("memory_withdraw", string(withdraw))
	call("memory_withheld", `{"query":"Orchard"}`, "--read-only")
	decodeResult(t, call("memory_visibility_history", visibilityHistory, "--read-only"), &visibility)
	restore, _ := json.Marshal(map[string]any{"record_id": saved.RecordID, "expected_content_heads": visibility.State.ContentHeads, "expected_visibility_heads": visibility.State.VisibilityHeads, "reason": "Restored"})
	call("memory_restore", string(restore))
	call("memory_prime", `{"scope":{"kind":"project","id":"garden"}}`, "--read-only")
	call("memory_scopes", `{}`, "--read-only")
	recall := call("memory_recall", `{"query":"prune","scope":{"kind":"project","id":"garden"}}`, "--read-only")
	if raw, _ := json.Marshal(recall.Result); !strings.Contains(string(raw), "Prune in winter") {
		t.Fatalf("recall after the moves and restore: %s", raw)
	}
	call("memory_journal", `{}`, "--read-only")
	call("memory_inspect", `{}`, "--read-only")
	// The release operations need no signet: they run without --config and
	// refuse one.
	for _, name := range []string{"release_inspect", "release_plan", "release_apply"} {
		out, code := cli(t, []string{"call", name, "--config", config}, `{}`)
		if code != 2 || out.Error.Code != "input.invalid" || !strings.Contains(out.Error.Message, "needs no signet") {
			t.Fatal(name, out.Error, code)
		}
		out, _ = cli(t, []string{"call", name}, `{"candidate":"`+t.TempDir()+`"}`)
		if out.Error != nil && strings.Contains(out.Error.Message, "signet") {
			t.Fatal(name, out.Error)
		}
		ran[name] = true
	}
	for _, op := range api.Catalog() {
		if !ran[op.Name] {
			t.Errorf("%s wasn't run through call; add it here", op.Name)
		}
	}
}

// A write through call is the owner's, on the server's device, via 'cli',
// whatever its input says: an input field naming another author is refused
// before anything is written.
func TestCallWritesAsTheOwnerOnTheServerDevice(t *testing.T) {
	config, database := callConfig(t)
	for _, field := range []string{`"actor":"Someone else"`, `"via":"mcp"`, `"device_id":"device-other"`, `"author":{"actor":"Someone else"}`, `"harness":"other"`} {
		out, code := cli(t, []string{"call", "memory_remember", "--config", config}, `{"kind":"fact","summary":"Spoof","body":"Spoofed","basis":"user-direction","reason":"Test",`+field+`}`)
		if code != 2 || out.Error.Code != "input.invalid" {
			t.Fatal(field, out.Error, code)
		}
	}
	if out, code := cli(t, []string{"call", "memory_remember", "--config", config}, `{"kind":"fact","summary":"Owner's","body":"Written by the CLI","basis":"user-direction","reason":"Test"}`); code != 0 || !out.OK {
		t.Fatal(out.Error, code)
	}
	db, err := sql.Open("sqlite", "file:"+database+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var device string
	if err := db.QueryRow("SELECT value FROM signet_meta WHERE key = 'server_device_id'").Scan(&device); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT w.via, w.device_id, coalesce(w.actor, ''), coalesce(w.harness, '') FROM writes w JOIN revisions r ON r.write_id = w.write_id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var via, dev, actor, harness string
		if err := rows.Scan(&via, &dev, &actor, &harness); err != nil {
			t.Fatal(err)
		}
		n++
		if via != "cli" || dev != device || actor != "Example Owner" || harness != server.CLIHarness {
			t.Fatalf("write as %s/%s/%s/%s, want cli/%s/Example Owner/%s", via, dev, actor, harness, device, server.CLIHarness)
		}
	}
	if n != 1 {
		t.Fatalf("%d revisions written, want only the owner's", n)
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, v) != nil {
		t.Fatal(path, err)
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, _ := json.Marshal(v)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

// call refuses a signet it can't open as configured.
func TestCallRefusesAMisconfiguredSignet(t *testing.T) {
	config, _ := callConfig(t)
	other, _ := callConfig(t)
	two := filepath.Join(t.TempDir(), "two.json")
	var a, b map[string]any
	readJSON(t, config, &a)
	readJSON(t, other, &b)
	a["signets"] = append(a["signets"].([]any), map[string]any{"slug": "second", "database": b["signets"].([]any)[0].(map[string]any)["database"], "signet_id": b["signets"].([]any)[0].(map[string]any)["signet_id"]})
	writeJSON(t, two, a)
	mismatch := filepath.Join(t.TempDir(), "mismatch.json")
	a["signets"] = []any{map[string]any{"slug": "primary", "database": b["signets"].([]any)[0].(map[string]any)["database"], "signet_id": a["signets"].([]any)[0].(map[string]any)["signet_id"]}}
	writeJSON(t, mismatch, a)
	for _, c := range []struct {
		args []string
		says string
	}{
		{[]string{"--config", two}, "name the signet with --signet"},
		{[]string{"--config", two, "--signet", "third"}, "name the signet with --signet"},
		{[]string{"--config", mismatch}, "identity does not match"},
	} {
		out, code := cli(t, append([]string{"call", "memory_recall"}, c.args...), `{}`)
		if code == 0 || out.OK || !strings.Contains(out.Error.Message, c.says) {
			t.Fatal(c.args, out.Error, code)
		}
	}
	if out, code := cli(t, []string{"call", "memory_recall", "--config", two, "--signet", "second"}, `{}`); code != 0 || !out.OK {
		t.Fatal(out.Error, code)
	}
}
