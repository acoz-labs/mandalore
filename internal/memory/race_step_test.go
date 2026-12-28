package memory

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// bin/ci runs this package's race tests in steps: one or more -run steps,
// then a -skip step on a pattern that matches every -run step's tests, so
// together they run every test once and each stays well under Go's 600 s
// package limit (#433, #483). internal/server's test of the same name checks
// that no other package is left out of the shared step.
func TestRaceStepSplitsThisPackage(t *testing.T) {
	ci, err := os.ReadFile("../../bin/ci")
	if err != nil {
		t.Fatal(err)
	}
	run := regexp.MustCompile(`(?m)^go test -race -run '([^']+)' \./internal/memory/$`).FindAllSubmatch(ci, -1)
	skip := regexp.MustCompile(`(?m)^go test -race -skip '([^']+)' \./internal/memory/$`).FindAllSubmatch(ci, -1)
	if len(run) < 1 || len(skip) != 1 {
		t.Fatalf("bin/ci needs -run race steps and one -skip race step for internal/memory: %q, %q", run, skip)
	}
	var steps []*regexp.Regexp
	for _, r := range run {
		steps = append(steps, regexp.MustCompile(string(r[1])))
	}
	rest := regexp.MustCompile(string(skip[0][1]))
	// Every test runs in exactly one step, and every step holds a good share
	// of the tests.
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	names := regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`)
	counts := make([]int, len(steps)+1)
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range names.FindAllSubmatch(src, -1) {
			in := 0
			for i, st := range steps {
				if st.Match(x[1]) {
					in++
					counts[i]++
				}
			}
			if !rest.Match(x[1]) {
				in++
				counts[len(steps)]++
			}
			if in != 1 {
				t.Errorf("%s runs in %d race steps", x[1], in)
			}
		}
	}
	for i, n := range counts {
		if n < 75 {
			t.Errorf("race step %d holds %d tests: %v", i+1, n, counts)
		}
	}
}
