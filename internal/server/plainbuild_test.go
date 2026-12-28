package server

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/racesteps"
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

// bin/ci's race steps for this package run each test once (#405, #451,
// #483).
func TestRaceStepSplitsThisPackage(t *testing.T) {
	racesteps.Check(t, "internal/server")
}
