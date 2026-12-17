package server

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// plainStepPatterns are the -run patterns of bin/ci's plain-build steps for
// internal/server.
func plainStepPatterns() ([]*regexp.Regexp, error) {
	ci, err := os.ReadFile(filepath.Join("..", "..", "bin", "ci"))
	if err != nil {
		return nil, err
	}
	var out []*regexp.Regexp
	for _, x := range regexp.MustCompile(`go test -count=1 -run '([^']+)' \./internal/server/`).FindAllSubmatch(ci, -1) {
		out = append(out, regexp.MustCompile(string(x[1])))
	}
	if len(out) == 0 {
		return nil, errors.New("bin/ci has no plain-build step for internal/server")
	}
	return out, nil
}

func matchesAny(patterns []*regexp.Regexp, name string) bool {
	for _, re := range patterns {
		if re.MatchString(name) {
			return true
		}
	}
	return false
}

// Every test that skips under the race detector (plainBuildOnly, directly
// or through evalSignet) is run by bin/ci's plain-build step, so moving a
// test out of the race run never drops it from bin/ci. This reads the
// source on a plain build; TestMain checks the same at run time under
// -race, which also catches a skip through any other helper.
func TestPlainBuildStepRunsEverySkippedTest(t *testing.T) {
	plain, err := plainStepPatterns()
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob("*_test.go")
	fn := regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\) \{\n((?:.*\n)*?)^\}`)
	found := 0
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range fn.FindAllSubmatch(src, -1) {
			name, body := string(x[1]), string(x[2])
			if name == "TestPlainBuildStepRunsEverySkippedTest" || !strings.Contains(body, "plainBuildOnly(t)") && !strings.Contains(body, "evalSignet(t)") {
				continue
			}
			found++
			if !matchesAny(plain, name) {
				t.Errorf("%s skips under -race but bin/ci's plain step doesn't run it", name)
			}
		}
	}
	if found < 10 {
		t.Errorf("found only %d plain-build tests", found)
	}
}

// bin/ci runs this package's race tests in two halves that split on one
// pattern, -run and -skip, so together they run every test once, and
// runs every other package under -race in its own step (#405, #407).
// Each half then stays well under Go's 600 s package limit.
func TestRaceStepSplitsThisPackage(t *testing.T) {
	ci, err := os.ReadFile(filepath.Join("..", "..", "bin", "ci"))
	if err != nil {
		t.Fatal(err)
	}
	run := regexp.MustCompile(`(?m)^go test -race -run '([^']+)' \./internal/server/$`).FindAllSubmatch(ci, -1)
	skip := regexp.MustCompile(`(?m)^go test -race -skip '([^']+)' \./internal/server/$`).FindAllSubmatch(ci, -1)
	if len(run) != 1 || len(skip) != 1 || string(run[0][1]) != string(skip[0][1]) {
		t.Fatalf("bin/ci needs one -run and one -skip race step for internal/server on the same pattern: %q, %q", run, skip)
	}
	split := regexp.MustCompile(string(run[0][1]))
	// Both halves hold tests: the pattern isn't empty on either side.
	files, _ := filepath.Glob("*_test.go")
	names := regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`)
	first, second := 0, 0
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range names.FindAllSubmatch(src, -1) {
			if split.Match(x[1]) {
				first++
			} else {
				second++
			}
		}
	}
	if first < 100 || second < 100 {
		t.Errorf("the split puts %d tests in the first half and %d in the second", first, second)
	}
	// Every other package still runs under -race, and only this one is
	// left out of that step.
	all := regexp.MustCompile(`(?m)^packages=\$\(go list \./\.\.\. \| grep -vx -e 'github\.com/acoz-labs/mandalore/internal/server' -e 'github\.com/acoz-labs/mandalore/internal/memory'\)\ngo test -race \$packages$`)
	if !all.Match(ci) || regexp.MustCompile(`(?m)^go test -race \./\.\.\.`).Match(ci) {
		t.Error("bin/ci must run every package but internal/server and internal/memory in one -race step")
	}
}
