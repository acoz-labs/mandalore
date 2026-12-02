package evaluation

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestWriteBaseline is bin/eval-baseline's last step: it turns v2.5.1's
// per-question results into the baseline file. It is skipped otherwise.
func TestWriteBaseline(t *testing.T) {
	in := os.Getenv("MANDALORE_BASELINE_IN")
	if in == "" {
		t.Skip("run bin/eval-baseline")
	}
	f, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var results []Result
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var r Result
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		results = append(results, r)
	}
	if err := sc.Err(); err != nil || len(results) == 0 {
		t.Fatalf("no results: %v", err)
	}
	b := NewBaseline(results)
	b.Tag, b.Commit = os.Getenv("MANDALORE_BASELINE_TAG"), os.Getenv("MANDALORE_BASELINE_COMMIT")
	b.SetSHA256, b.HarnessSHA256 = os.Getenv("MANDALORE_BASELINE_SET_SHA256"), os.Getenv("MANDALORE_BASELINE_HARNESS_SHA256")
	// The summary indented, then one question per line, so a diff shows
	// which questions changed.
	questions := b.Questions
	b.Questions = nil
	head, err := json.MarshalIndent(b, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	out.Write(bytes.TrimSuffix(head, []byte("\n}")))
	out.WriteString(",\n \"questions\": [\n")
	for i, r := range questions {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString("  ")
		out.Write(line)
		if i < len(questions)-1 {
			out.WriteString(",")
		}
		out.WriteString("\n")
	}
	out.WriteString(" ]\n}\n")
	if _, err := ReadBaselineBytes(out.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("testdata/baseline-2.5.1.json", out.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// The output guard refuses every kind of Git repository, whatever its
// remotes, and a symlink into one; it accepts a fresh directory elsewhere.
func TestOutputDirRefusesAnyRepository(t *testing.T) {
	base := t.TempDir()
	clone := filepath.Join(base, "clone")
	if err := os.MkdirAll(clone, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "init", "-q")
	git(t, clone, "remote", "add", "origin", "https://example.com/acoz-labs/mandalore.git")
	fork := filepath.Join(base, "fork")
	os.MkdirAll(fork, 0700)
	git(t, fork, "init", "-q")
	git(t, fork, "remote", "add", "origin", "https://example.com/someone/fork.git")
	renamed := filepath.Join(base, "renamed")
	os.MkdirAll(renamed, 0700)
	git(t, renamed, "init", "-q")
	git(t, renamed, "remote", "add", "upstream", "https://example.com/acoz-labs/mandalore.git")
	noRemote := filepath.Join(base, "no-remote")
	os.MkdirAll(noRemote, 0700)
	git(t, noRemote, "init", "-q")
	bare := filepath.Join(base, "bare.git")
	git(t, base, "init", "-q", "--bare", bare)
	// A linked worktree has a .git file, not a directory.
	git(t, noRemote, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "--allow-empty", "-m", "start")
	linked := filepath.Join(base, "linked")
	git(t, noRemote, "worktree", "add", "-q", linked)
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(clone, "results"), link); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside")
	os.MkdirAll(outside, 0700)
	linkUp := filepath.Join(outside, "up")
	if err := os.Symlink(fork, linkUp); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{
		"clone of this repository":          filepath.Join(clone, "results"),
		"deep inside a clone":               filepath.Join(clone, "a", "b", "c"),
		"a fork":                            filepath.Join(fork, "results"),
		"a renamed remote":                  filepath.Join(renamed, "results"),
		"no remote":                         filepath.Join(noRemote, "results"),
		"a bare repository":                 filepath.Join(bare, "results"),
		"a linked worktree":                 filepath.Join(linked, "results"),
		"a symlink to a repository's child": link,
		"below a symlinked repository":      filepath.Join(linkUp, "results"),
	} {
		if err := CheckOutputDir(dir); !errors.Is(err, ErrInsideRepository) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := CheckOutputDir(filepath.Join(outside, "new", "results")); err != nil {
		t.Errorf("a new directory outside any repository: %v", err)
	}
	full := filepath.Join(outside, "full")
	os.MkdirAll(full, 0700)
	os.WriteFile(filepath.Join(full, "summary.json"), []byte("{}"), 0600)
	if err := CheckOutputDir(full); err == nil {
		t.Error("an existing non-empty directory was accepted")
	}
	// Write refuses too, and writes nothing.
	if err := Write(filepath.Join(fork, "results"), Summary{}, nil); !errors.Is(err, ErrInsideRepository) {
		t.Errorf("Write into a fork: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fork, "results")); !os.IsNotExist(err) {
		t.Error("Write created the refused directory")
	}
}

// A dangling symlink outside any repository is followed: the report goes
// where it points, as docs/development.md says.
func TestWriteFollowsADanglingSymlink(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "reports", "run-1")
	link := filepath.Join(base, "latest")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := Write(link, Summary{}, nil); err != nil {
		t.Fatalf("write through a dangling symlink: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "summary.json")); err != nil {
		t.Errorf("the report isn't at the link's target: %v", err)
	}
}

// A dangling link's relative target is read from the link's real
// directory: through a symlinked directory into a repository it is refused,
// and outside one the report lands where the OS would put it (#302 review
// round 2).
func TestADanglingRelativeLinkResolvesFromItsRealDirectory(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	os.MkdirAll(filepath.Join(repo, "sub"), 0700)
	git(t, repo, "init", "-q")
	other := filepath.Join(base, "other")
	os.MkdirAll(filepath.Join(other, "sub"), 0700)
	out := filepath.Join(base, "out")
	os.MkdirAll(out, 0700)
	os.Symlink(filepath.Join(repo, "sub"), filepath.Join(out, "into-repo"))
	os.Symlink(filepath.Join(other, "sub"), filepath.Join(out, "into-other"))
	os.Symlink("../escape", filepath.Join(repo, "sub", "l-dotdot"))
	os.Symlink("../escape", filepath.Join(other, "sub", "l-dotdot"))
	if err := Write(filepath.Join(out, "into-repo", "l-dotdot"), Summary{}, nil); !errors.Is(err, ErrInsideRepository) {
		t.Errorf("a dangling link resolving into a repository: %v", err)
	}
	for _, p := range []string{filepath.Join(repo, "escape"), filepath.Join(out, "escape")} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s was created", p)
		}
	}
	if err := Write(filepath.Join(out, "into-other", "l-dotdot"), Summary{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(other, "escape", "summary.json")); err != nil {
		t.Errorf("the report isn't where the link points: %v", err)
	}
}

func TestWriteMakesOwnerOnlyFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "report")
	results := []Result{{ID: "short/0", Set: SetShort, Expect: "record-a", Context: []string{"record-a"}, Injected: true, Bytes: 10}}
	if err := Write(dir, Summary{Sets: Summarize(results)}, results); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"summary.json", "questions.jsonl"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Errorf("%s: %v %v", name, info, err)
		}
	}
	lines, _ := os.ReadFile(filepath.Join(dir, "questions.jsonl"))
	var r Result
	if err := json.Unmarshal(bytes.TrimSpace(lines), &r); err != nil || !reflect.DeepEqual(r, results[0]) {
		t.Errorf("questions.jsonl: %s %v", lines, err)
	}
}

func writeLog(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "corrections.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCorrectionsRelabelBeforeScoring(t *testing.T) {
	log := writeLog(t,
		`{"date":"2026-11-30","question_id":"short/0","release":"2.5.1","kind":"label","note":"the answer moved","expect":"record-b"}`,
		``,
		`{"date":"2026-11-30","question_id":"short/1","release":"2.5.1","kind":"note","note":"ambiguous wording"}`)
	cs, err := ReadCorrections(log)
	if err != nil {
		t.Fatal(err)
	}
	qs := []Question{{ID: "short/0", Set: SetShort, Expect: "record-a"}, {ID: "short/1", Set: SetShort, Expect: "record-c"}}
	all := append(append([]Question{}, qs...), Question{ID: "no_memory.held_out/0", Set: SetNoMemoryHeldOut})
	records := map[string]bool{"record-a": true, "record-b": true, "record-c": true}
	got, listed, err := ApplyCorrections(qs, all, records, "set-hash", cs)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Expect != "record-b" || got[1].Expect != "record-c" || qs[0].Expect != "record-a" {
		t.Errorf("relabelled: %+v (input %+v)", got, qs)
	}
	if len(listed) != 2 || !listed[0].Applied || listed[1].Applied {
		t.Errorf("listed: %+v", listed)
	}
	// One log serves tuning and held-out runs: a held-out question's
	// correction on a tuning run is listed, not applied.
	none := ""
	heldOut := Correction{QuestionID: "no_memory.held_out/0", Kind: "label", Expect: &none}
	if _, listed, err := ApplyCorrections(qs, all, records, "set-hash", []Correction{heldOut}); err != nil || len(listed) != 1 || listed[0].Applied {
		t.Errorf("held-out correction on a tuning run: %+v %v", listed, err)
	}
	typo := "record-typo"
	for name, c := range map[string]Correction{
		"unknown question": {QuestionID: "short/9", Kind: "note"},
		"unknown record":   {QuestionID: "short/0", Kind: "label", Expect: &typo},
		"another set file": {QuestionID: "short/0", Kind: "note", SetSHA256: "other-hash"},
	} {
		if _, _, err := ApplyCorrections(qs, all, records, "set-hash", []Correction{c}); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, _, err := ApplyCorrections(qs, all, records, "set-hash", []Correction{{QuestionID: "short/0", Kind: "note", SetSHA256: "set-hash"}}); err != nil {
		t.Errorf("a correction naming this set file: %v", err)
	}
}

func TestLoadRefusesDuplicateCaseNames(t *testing.T) {
	p := filepath.Join(t.TempDir(), "set.json")
	os.WriteFile(p, []byte(`{"records":[{"record":"record-a","kind":"fact","scope":{"kind":"project","id":"x"},"summary":"A","body":"A.","recorded_at":"2026-01-01T00:00:00Z"}],
		"cases":[{"name":"same","expect":"record-a"},{"name":"same","expect":"record-a"}]}`), 0600)
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "two cases") {
		t.Errorf("duplicate case names: %v", err)
	}
}

// ".." after a symlink is resolved as text, so neither the check nor the
// directory creation follows the symlink into a repository.
func TestWriteDoesNotFollowASymlinkBeforeDotDot(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	os.MkdirAll(filepath.Join(repo, "sub"), 0700)
	git(t, repo, "init", "-q")
	outside := filepath.Join(base, "x")
	os.MkdirAll(outside, 0700)
	if err := os.Symlink(filepath.Join(repo, "sub"), filepath.Join(outside, "link")); err != nil {
		t.Fatal(err)
	}
	if err := Write(filepath.Join(outside, "link", "..", "out"), Summary{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "out")); !os.IsNotExist(err) {
		t.Errorf("a directory was created inside the repository: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "out", "summary.json")); err != nil {
		t.Errorf("the report isn't where the cleaned path says: %v", err)
	}
}

func TestMalformedCorrectionsAreRefused(t *testing.T) {
	for name, line := range map[string]string{
		"not JSON":             `date,question`,
		"two objects":          `{"date":"2026-11-30","question_id":"a","release":"r","kind":"note","note":""} {}`,
		"unknown field":        `{"date":"2026-11-30","question_id":"a","release":"r","kind":"note","note":"","prompt":"x"}`,
		"bad date":             `{"date":"30/11/2026","question_id":"a","release":"r","kind":"note","note":""}`,
		"no question":          `{"date":"2026-11-30","release":"r","kind":"note","note":""}`,
		"label without expect": `{"date":"2026-11-30","question_id":"a","release":"r","kind":"label","note":""}`,
		"note with expect":     `{"date":"2026-11-30","question_id":"a","release":"r","kind":"note","note":"","expect":"x"}`,
		"applied preset":       `{"date":"2026-11-30","question_id":"a","release":"r","kind":"note","note":"","applied":true}`,
	} {
		if _, err := ReadCorrections(writeLog(t, line)); err == nil || !strings.Contains(err.Error(), "line 1") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCompareFindsEveryWorseMeasure(t *testing.T) {
	base := map[string]SetSummary{
		SetCasesTune:    {Questions: 10, Answered: 10, HookTop1: 8, HookTop3: 9, SearchQueries: 4, SearchTop1: 3, SearchTop3: 4},
		SetNoMemoryTune: {Questions: 5, FalseInjections: 1, InjectedBytes: 100},
		SetSession:      {Questions: 3, InjectedBytes: 500},
	}
	if worse := Compare(base, base); len(worse) != 0 {
		t.Fatalf("equal: %v", worse)
	}
	better := map[string]SetSummary{
		SetCasesTune:      {Questions: 10, Answered: 10, HookTop1: 9, HookTop3: 10, SearchQueries: 4, SearchTop1: 4, SearchTop3: 4},
		SetNoMemoryTune:   {Questions: 5, InjectedBytes: 0},
		SetSession:        {Questions: 3, InjectedBytes: 400},
		SetEitherOrChoice: {Questions: 1, Answered: 1},
	}
	if worse := Compare(base, better); len(worse) != 0 {
		t.Fatalf("better: %v", worse)
	}
	got := map[string]SetSummary{
		SetCasesTune:    {Questions: 10, Answered: 10, HookTop1: 7, HookTop3: 9, SearchQueries: 4, SearchTop1: 3, SearchTop3: 3},
		SetNoMemoryTune: {Questions: 5, FalseInjections: 2, InjectedBytes: 90},
	}
	want := []string{
		"cases.tune: hook top-1 7, v2.5.1 8",
		"cases.tune: search top-3 3, v2.5.1 4",
		"no_memory.tune: false injections 2, v2.5.1 1",
		"session: missing",
	}
	if worse := Compare(base, got); !reflect.DeepEqual(worse, want) {
		t.Errorf("worse:\n%v\nwant\n%v", worse, want)
	}
}
