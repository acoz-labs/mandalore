package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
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

// --embedder runs the set hybrid through a supervised llama-server (the
// fake), reports no fallbacks, and leaves no child; a bad file and a
// model whose hash differs are refused, the latter before the binary runs.
func TestEvalWithAnEmbedder(t *testing.T) {
	dir := embedtest.ShortDir(t)
	set := filepath.Join(dir, "set.json")
	os.WriteFile(set, []byte(smallSet), 0600)
	model := filepath.Join(dir, "Synthetic-Q8_0.gguf")
	os.WriteFile(model, []byte("synthetic model"), 0600)
	sum := sha256.Sum256([]byte("synthetic model"))
	record := filepath.Join(dir, "record.json")
	bin := embedtest.Binary(t, dir, map[string]any{"record": record})
	// eval puts the embedder's socket under TMPDIR, which can be too long. Set
	// after Binary, whose first call builds the fake there for every test.
	t.Setenv("TMPDIR", dir)
	write := func(name string, v any) string {
		p := filepath.Join(dir, name)
		data, _ := json.Marshal(v)
		os.WriteFile(p, data, 0600)
		return p
	}
	good := write("embedder.json", map[string]string{"binary": bin, "model": model, "model_sha256": hex.EncodeToString(sum[:])})
	out := filepath.Join(dir, "report")
	v := runEvalCLI(t, "--set", set, "--out", out, "--embedder", good)
	if v["ok"] != true {
		t.Fatalf("hybrid eval: %v", v)
	}
	var summary struct {
		ModelVersion     string `json:"model_version"`
		MeaningFallbacks int    `json:"meaning_fallbacks"`
	}
	data, _ := os.ReadFile(filepath.Join(out, "summary.json"))
	if err := json.Unmarshal(data, &summary); err != nil || !strings.Contains(summary.ModelVersion, "@sha256:") || summary.MeaningFallbacks != 0 {
		t.Errorf("summary: %+v %v", summary, err)
	}
	var rec struct {
		PID int `json:"pid"`
	}
	raw, err := os.ReadFile(record)
	if err != nil || json.Unmarshal(raw, &rec) != nil || rec.PID == 0 {
		t.Fatalf("the fake didn't run: %v", err)
	}
	if syscall.Kill(rec.PID, 0) == nil {
		t.Errorf("llama-server %d outlived the run", rec.PID)
	}
	os.Remove(record)
	bad := write("bad.json", map[string]any{"binary": bin, "unknown": true})
	if v := runEvalCLI(t, "--set", set, "--out", filepath.Join(dir, "r2"), "--embedder", bad); errorCode(v) != "eval.failed" || !strings.Contains(v["error"].(map[string]any)["message"].(string), "embedder object") {
		t.Errorf("a malformed embedder file: %v", v)
	}
	wrong := write("wrong.json", map[string]string{"binary": bin, "model": model, "model_sha256": strings.Repeat("0", 64)})
	if v := runEvalCLI(t, "--set", set, "--out", filepath.Join(dir, "r3"), "--embedder", wrong); errorCode(v) != "eval.failed" {
		t.Errorf("a model whose hash differs: %v", v)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Error("the binary ran with a model whose hash differs")
	}
	// The fitted gate runs only on the model it was fitted for, and the
	// flags that need it are refused without it.
	if v := runEvalCLI(t, "--set", set, "--out", filepath.Join(dir, "r4"), "--embedder", good, "--gate", "fitted"); errorCode(v) != "eval.failed" || !strings.Contains(v["error"].(map[string]any)["message"].(string), "fitted for") {
		t.Errorf("the fitted gate on another model: %v", v)
	}
	for name, args := range map[string][]string{
		"an unknown gate":                {"--embedder", good, "--gate", "learned"},
		"the fitted gate, no embedder":   {"--gate", "fitted"},
		"a second stage, the rules gate": {"--embedder", good, "--second-stage", good},
	} {
		if v := runEvalCLI(t, append([]string{"--set", set, "--out", filepath.Join(dir, "r5")}, args...)...); errorCode(v) != "input.invalid" {
			t.Errorf("%s: %v", name, v)
		}
	}
}

func TestMain(m *testing.M) {
	// This process stands for the installed program (report_test.go), or is the
	// extraction child of a server that does: that one's environment holds only
	// GOMAXPROCS, so its argument tells (#520).
	if os.Getenv(asProgram) != "" || len(os.Args) == 2 && os.Args[1] == "extract" {
		main()
	}
	code := m.Run()
	embedtest.Cleanup()
	os.Exit(code)
}

// --signet runs a synthetic signet's own probes, read-only, through
// retrieval and the gate, and reports hits and false injections by ID
// only; it refuses a worktree, other run's flags, and a signet without
// probes.
func TestEvalSignetProbes(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "evalsignet")
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic Owner", Harness: "test"},
		memory.DBOptions{Via: signetdb.ViaCLI, LocalDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if v := runEvalCLI(t, "--signet", sig.Database, "--out", filepath.Join(dir, "none")); errorCode(v) != "input.invalid" {
		t.Errorf("no probes: %v", v)
	}
	r, err := m.Remember(memory.Write{Kind: "fact", Summary: "The shed key hangs by the back door", Body: "The shed key hangs on a hook by the back door.", Basis: "observation", Reason: "Synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := droid.Enqueue(m, droid.TypeProbeQuestions, "", map[string]any{"items": []string{r.RecordID}}, now); err != nil {
		t.Fatal(err)
	}
	job, err := droid.Claim(m, "test-droid", []string{droid.TypeProbeQuestions}, droid.DefaultLimits, now)
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	robot, err := m.As(memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic droid", Harness: "droid", JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := droid.Report(robot, "test-droid", job.ID, []droid.Action{
		{Kind: droid.KindProbe, RecordID: r.RecordID, Questions: []string{"Where does the shed key hang?"}},
		{Kind: droid.KindProbe, Questions: []string{"How old is the apple tree?"}},
	}, droid.DefaultLimits, now); err != nil {
		t.Fatal(err)
	}
	m.Close()
	before, _ := os.ReadFile(sig.Database)
	out := filepath.Join(dir, "report")
	if v := runEvalCLI(t, "--signet", sig.Database, "--out", out); v["ok"] != true {
		t.Fatalf("eval --signet: %v", v)
	}
	var summary struct {
		Sets map[string]struct {
			Questions       int `json:"questions"`
			Answered        int `json:"answered"`
			HookTop1        int `json:"hook_top1"`
			FalseInjections int `json:"false_injections"`
		} `json:"sets"`
		SetSHA256 string `json:"set_sha256"`
	}
	data, _ := os.ReadFile(filepath.Join(out, "summary.json"))
	if err := json.Unmarshal(data, &summary); err != nil || summary.SetSHA256 == "" {
		t.Fatalf("summary: %s %v", data, err)
	}
	if p := summary.Sets["signet.probes"]; p.Questions != 1 || p.Answered != 1 || p.HookTop1 != 1 {
		t.Errorf("probes: %+v", p)
	}
	if n := summary.Sets["signet.unanswered"]; n.Questions != 1 || n.FalseInjections != 0 {
		t.Errorf("no-answer probes: %+v", n)
	}
	// Only IDs and figures: no question or record text in the report.
	for _, name := range []string{"summary.json", "questions.jsonl"} {
		raw, _ := os.ReadFile(filepath.Join(out, name))
		for _, text := range []string{"shed key", "apple tree", "back door"} {
			if strings.Contains(string(raw), text) {
				t.Errorf("%s holds %q", name, text)
			}
		}
	}
	if after, _ := os.ReadFile(sig.Database); !bytes.Equal(before, after) {
		t.Error("eval --signet changed the signet")
	}
	// A TMPDIR too long for the embedder's socket: the advice is about TMPDIR.
	set, model := filepath.Join(dir, "set.json"), filepath.Join(dir, "embedder.json")
	os.WriteFile(set, []byte(smallSet), 0600)
	os.WriteFile(model, []byte(`{"binary": "/absent", "model": "/absent.gguf", "model_sha256": "`+strings.Repeat("0", 64)+`"}`), 0600)
	long := filepath.Join(dir, strings.Repeat("d", 90))
	os.Mkdir(long, 0700)
	t.Setenv("TMPDIR", long)
	advice := regexp.MustCompile(`^Cannot run the embedder: its socket path is \d{3} bytes, over the 103 a Unix socket allows; set TMPDIR to a shorter folder, such as /tmp$`)
	for _, from := range [][]string{{"--set", set}, {"--signet", sig.Database}} {
		v := runEvalCLI(t, append(from, "--embedder", model, "--out", filepath.Join(dir, "long"))...)
		if errorCode(v) != "eval.failed" || !advice.MatchString(v["error"].(map[string]any)["message"].(string)) {
			t.Errorf("%s with a long TMPDIR: %v", from[0], v)
		}
	}
	inside, err := filepath.Abs(filepath.Join("..", "..", "eval-signet-results"))
	if err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"inside a worktree":  {"--signet", sig.Database, "--out", inside},
		"with --held-out":    {"--signet", sig.Database, "--out", filepath.Join(dir, "r1"), "--held-out"},
		"with --set as well": {"--signet", sig.Database, "--set", "x.json", "--out", filepath.Join(dir, "r2")},
		"with corrections":   {"--signet", sig.Database, "--out", filepath.Join(dir, "r3"), "--corrections", "c.jsonl"},
	} {
		if v := runEvalCLI(t, args...); v["ok"] != false {
			t.Errorf("%s: %v", name, v)
		}
	}
	corrupt := filepath.Join(dir, "corrupt.db")
	os.WriteFile(corrupt, []byte("not a database"), 0600)
	for name, path := range map[string]string{"a missing file": filepath.Join(dir, "missing.db"), "a corrupt file": corrupt} {
		if v := runEvalCLI(t, "--signet", path, "--out", filepath.Join(dir, "r-"+strings.ReplaceAll(name, " ", "-"))); errorCode(v) != "input.invalid" {
			t.Errorf("%s: %v", name, v)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "missing.db")); !os.IsNotExist(err) {
		t.Error("a read-only run created the missing signet")
	}
	if v := runEvalCLI(t, "--signet", sig.Database, "--out", inside); errorCode(v) != "eval.output_refused" {
		t.Errorf("inside a worktree: %v", v)
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Error("a refused run created its directory")
	}
}
