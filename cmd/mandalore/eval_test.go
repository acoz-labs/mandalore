package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runEvalCLI(t *testing.T, args ...string) map[string]any {
	t.Helper()
	var out bytes.Buffer
	run(context.Background(), append([]string{"eval"}, args...), strings.NewReader(""), &out, &out)
	var v map[string]any
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	return v
}

func errorCode(v map[string]any) string {
	if e, ok := v["error"].(map[string]any); ok {
		return e["code"].(string)
	}
	return ""
}

// smallSet is a two-record synthetic set: enough to exercise the command,
// cheap under the race detector (the public set runs in internal/server).
const smallSet = `{
 "records": [
  {"record": "record-eval-units", "kind": "preference", "scope": {"kind": "signet", "id": ""}, "summary": "Units and clock", "body": "Metric units and a 24-hour clock.", "recorded_at": "2026-01-02T00:00:00Z"},
  {"record": "record-eval-editor", "kind": "preference", "scope": {"kind": "signet", "id": ""}, "summary": "Editor", "body": "Helix, spaces not tabs, indent width 4.", "recorded_at": "2026-01-02T00:00:00Z"}
 ],
 "cases": [{"name": "editor", "expect": "record-eval-editor", "question": "Which editor do I use?", "paraphrase": "What do I edit code in?", "variant": "Is Helix my editor?"}],
 "no_memory": {"tune": ["What is the capital of Peru?"], "held_out": ["How tall is Everest?"]},
 "short": {"tune": [{"prompt": "Helix?", "expect": "record-eval-editor"}]}
}`

func TestEvalWritesTheReportOutsideRepositories(t *testing.T) {
	set := filepath.Join(t.TempDir(), "set.json")
	if err := os.WriteFile(set, []byte(smallSet), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "report")
	log := filepath.Join(t.TempDir(), "corrections.jsonl")
	if err := os.WriteFile(log, []byte(`{"date":"2026-11-30","question_id":"short/0","release":"3.0.0","kind":"label","note":"synthetic","expect":"record-eval-units"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	v := runEvalCLI(t, "--set", set, "--out", dir, "--corrections", log)
	if v["ok"] != true {
		t.Fatalf("eval: %v", v)
	}
	result := v["result"].(map[string]any)
	if _, ok := result["summary"]; ok || len(result["sets"].([]any)) == 0 || result["corrections"] != 1.0 {
		t.Errorf("stdout carries more than where the report went: %v", result)
	}
	data, err := os.ReadFile(filepath.Join(dir, "summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	var summary map[string]any
	if err := json.Unmarshal(data, &summary); err != nil {
		t.Fatal(err)
	}
	if len(summary["set_sha256"].(string)) != 64 {
		t.Errorf("summary names no set file: %v", summary["set_sha256"])
	}
	if summary["gate_version"] != "rules-2.x" || summary["model_version"] != "none" || len(summary["sets"].(map[string]any)) == 0 || len(summary["curve"].([]any)) != 1 {
		t.Errorf("summary: %v", summary)
	}
	if c := summary["corrections"].([]any); len(c) != 1 || c[0].(map[string]any)["applied"] != true {
		t.Errorf("corrections: %v", c)
	}
	for _, name := range []string{"summary.json", "questions.jsonl"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err != nil || info.Mode().Perm() != 0600 {
			t.Errorf("%s: %v %v", name, info, err)
		}
	}
	// A second run into the same directory is refused: it isn't empty.
	if again := runEvalCLI(t, "--set", set, "--out", dir); errorCode(again) != "eval.output_refused" {
		t.Errorf("second run: %v", again)
	}
	// This checkout is a Git worktree.
	inside, err := filepath.Abs(filepath.Join("..", "..", "eval-results"))
	if err != nil {
		t.Fatal(err)
	}
	if v := runEvalCLI(t, "--set", set, "--out", inside); errorCode(v) != "eval.output_refused" {
		t.Errorf("inside the repository: %v", v)
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Errorf("the refused directory was created: %v", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.jsonl")
	os.WriteFile(bad, []byte("not json\n"), 0600)
	if v := runEvalCLI(t, "--set", set, "--out", filepath.Join(t.TempDir(), "r"), "--corrections", bad); errorCode(v) != "input.invalid" {
		t.Errorf("malformed corrections: %v", v)
	}
	unknown := filepath.Join(t.TempDir(), "unknown.jsonl")
	os.WriteFile(unknown, []byte(`{"date":"2026-11-30","question_id":"short/999","release":"3.0.0","kind":"note","note":"x"}`+"\n"), 0600)
	if v := runEvalCLI(t, "--set", set, "--out", filepath.Join(t.TempDir(), "r"), "--corrections", unknown); errorCode(v) != "input.invalid" {
		t.Errorf("unknown question: %v", v)
	}
	if v := runEvalCLI(t, "--set", set); errorCode(v) != "input.invalid" {
		t.Errorf("no --out: %v", v)
	}
}
