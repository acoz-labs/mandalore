package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/server"
	"github.com/acoz-labs/mandalore/internal/signetdb"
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
	// A scope is named before anything is written into it (#389).
	call("memory_name_scope", `{"scope":{"kind":"project","id":"orchard"},"name":"Orchard","description":"Fruit trees","reason":"Named"}`)
	call("memory_name_scope", `{"scope":{"kind":"project","id":"garden"},"name":"Garden","description":"Vegetable beds","reason":"Named"}`)
	decodeResult(t, call("memory_remember", `{"kind":"fact","summary":"Orchard","body":"Prune in winter","basis":"user-direction","reason":"Confirmed","scope":{"kind":"project","id":"orchard"}}`), &saved)
	call("memory_journal_append", `{"kind":"work","summary":"Pruned the orchard","scope":{"kind":"project","id":"orchard"}}`)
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
	var other struct {
		RecordID string `json:"record_id"`
	}
	decodeResult(t, call("memory_remember", `{"kind":"fact","summary":"Plums ripen in August","body":"Plums ripen in August.","basis":"observation","reason":"Seen"}`), &other)
	link, _ := json.Marshal(map[string]any{"from": other.RecordID, "to": saved.RecordID, "type": "see-also"})
	call("memory_link", string(link))
	// withdraw_job reaches the same store call (#407): a job ID no droid
	// job has is refused.
	if out, code := cli(t, []string{"call", "memory_link", "--config", config}, `{"withdraw_job":"job-00000000000000000000000000"}`); code != 2 || out.Error.Code != "input.invalid" || !strings.Contains(out.Error.Message, "no droid job has the ID") {
		t.Fatalf("withdraw_job: %d %+v", code, out.Error)
	}
	compile := call("memory_compile", `{"seeds":["`+other.RecordID+`"]}`, "--read-only")
	if raw, _ := json.Marshal(compile.Result); !strings.Contains(string(raw), "→ see-also "+saved.RecordID) {
		t.Fatalf("compile: %s", raw)
	}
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

// dirState lists a folder's entries with their sizes, modes and hashes.
// SQLite's shared-memory file and an empty write-ahead log, which any
// read-only reader of a WAL database leaves, don't count; a write-ahead
// log with content does.
func dirState(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range entries {
		if info, err := e.Info(); err == nil && (strings.HasSuffix(e.Name(), "-shm") || strings.HasSuffix(e.Name(), "-wal") && info.Size() == 0) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		fmt.Fprintf(&b, "%s %d %v %x\n", e.Name(), info.Size(), info.Mode(), sha256.Sum256(raw))
	}
	return b.String()
}

// A configuration that names one signet's ID for another signet's file is
// refused before anything opens that file for writing: no local-state
// folder, index or WAL appears beside it (#376 review).
func TestCallLeavesAMismatchedSignetUntouched(t *testing.T) {
	config, _ := callConfig(t)
	_, other := callConfig(t)
	var c map[string]any
	readJSON(t, config, &c)
	c["signets"].([]any)[0].(map[string]any)["database"] = other
	mismatch := filepath.Join(t.TempDir(), "mismatch.json")
	writeJSON(t, mismatch, c)
	before := dirState(t, filepath.Dir(other))
	for _, flags := range [][]string{nil, {"--read-only"}} {
		out, code := cli(t, append([]string{"call", "memory_recall", "--config", mismatch}, flags...), `{}`)
		if code == 0 || out.OK || !strings.Contains(out.Error.Message, "identity does not match") {
			t.Fatal(out.Error, code)
		}
		out, code = cli(t, []string{"call", "memory_remember", "--config", mismatch}, `{"kind":"fact","summary":"Wrong","body":"Wrong signet","basis":"user-direction","reason":"Test"}`)
		if code == 0 || out.OK {
			t.Fatal(out.Error, code)
		}
	}
	if after := dirState(t, filepath.Dir(other)); after != before {
		t.Fatalf("the refused call changed the other signet's folder:\n%s\n→\n%s", before, after)
	}
}

// call refuses a migrated signet whose migration was never verified, as
// the server does.
func TestCallRefusesAnUnverifiedMigration(t *testing.T) {
	database := filepath.Join(t.TempDir(), "signet.db")
	s, err := signetdb.Create(context.Background(), database, signetdb.CreateInput{Migrated: true, Name: "Synthetic", DeviceID: "device-server", DeviceLabel: "Server"}, signetdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.Meta(context.Background(), "signet_id")
	s.Close()
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "config.json")
	writeJSON(t, config, map[string]any{"listen": "127.0.0.1:8730", "public_url": "https://memory.example.com", "state_dir": filepath.Join(t.TempDir(), "state"), "owner": map[string]any{"name": "Example Owner"},
		"signets": []any{map[string]any{"slug": "primary", "database": database, "signet_id": id}}})
	out, code := cli(t, []string{"call", "memory_recall", "--config", config}, `{}`)
	if code != 1 || out.OK || out.Error.Code != "signet.unavailable" || !strings.Contains(out.Error.Message, "migration is not verified") {
		t.Fatal(out.Error, code)
	}
}

// Through the command: a signet on an older schema is refused with
// signet.schema_older, for a read and a write, and nothing changes. (Its
// schema is set back by version only here; internal/memory's
// TestCLIOpenRefusesAnOlderSchema rolls a real signet back.)
func TestCallRefusesAnOlderSchema(t *testing.T) {
	config, database := callConfig(t)
	raw, err := sql.Open("sqlite", "file:"+database)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(fmt.Sprintf("PRAGMA user_version = %d", version-1)); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	before := dirState(t, filepath.Dir(database))
	for _, c := range []struct{ name, input, says string }{
		{"memory_recall", `{}`, "Start the server on this version: it upgrades signet primary's signet.db"},
		{"memory_remember", `{"kind":"fact","summary":"Older","body":"Older schema","basis":"user-direction","reason":"Test"}`, "start the server on this binary first"},
	} {
		out, code := cli(t, []string{"call", c.name, "--config", config}, c.input)
		if code != 1 || out.OK || out.Error.Code != "signet.schema_older" || !strings.Contains(out.Error.Message, c.says) {
			t.Fatal(c.name, out.Error, code)
		}
	}
	if after := dirState(t, filepath.Dir(database)); after != before {
		t.Fatalf("the refused calls changed the signet's folder:\n%s\n→\n%s", before, after)
	}
}
