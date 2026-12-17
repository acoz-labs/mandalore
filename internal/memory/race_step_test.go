package memory

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// bin/ci runs this package's race tests in two halves that split on one
// pattern, -run and -skip, so together they run every test once and each
// stays well under Go's 600 s package limit (#433). internal/server's test
// of the same name checks that no other package is left out of the shared
// step.
func TestRaceStepSplitsThisPackage(t *testing.T) {
	ci, err := os.ReadFile("../../bin/ci")
	if err != nil {
		t.Fatal(err)
	}
	run := regexp.MustCompile(`(?m)^go test -race -run '([^']+)' \./internal/memory/$`).FindAllSubmatch(ci, -1)
	skip := regexp.MustCompile(`(?m)^go test -race -skip '([^']+)' \./internal/memory/$`).FindAllSubmatch(ci, -1)
	if len(run) != 1 || len(skip) != 1 || string(run[0][1]) != string(skip[0][1]) {
		t.Fatalf("bin/ci needs one -run and one -skip race step for internal/memory on the same pattern: %q, %q", run, skip)
	}
	// Both halves hold a good share of the tests.
	split := regexp.MustCompile(string(run[0][1]))
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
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
	if first < 75 || second < 75 {
		t.Errorf("the split puts %d tests in the first half and %d in the second", first, second)
	}
}
