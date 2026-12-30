// Package racesteps checks how bin/ci splits its race run into steps.
package racesteps

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// split holds the only packages with race steps of their own, and the fewest
// tests each of their steps may hold: enough to catch a lopsided split. Every
// other package runs under -race in bin/ci's one shared step.
var split = map[string]int{
	"cmd/mandalore":   15,
	"internal/backup": 15,
	"internal/droid":  25,
	"internal/memory": 75,
	"internal/server": 50,
}

var (
	raceLine = regexp.MustCompile(`(?m)^.*\bgo test\b.*-race\b.*$`)
	stepLine = regexp.MustCompile(`^go test -race -(run|skip) '([^'/]+)' \./((?:cmd|internal)/[a-z0-9]+)/$`)
	shared   = regexp.MustCompile(`(?m)^packages=\$\(go list \./\.\.\. \| grep -vx((?: -e '[^']+')+)\)\ngo test -race \$packages$`)
	leftOut  = regexp.MustCompile(` -e '([^']+)'`)
	// What the race run runs: tests, examples and fuzz seeds, in files
	// behind a build tag too.
	testFunc = regexp.MustCompile(`(?m)^func ((?:Test|Example|Fuzz)(?:[^a-z(]\w*)?)\(`)
)

// Check fails unless bin/ci runs each of pkg's tests under -race exactly
// once: in one or more -run steps, then one -skip step on a pattern matching
// all of theirs, so a test no -run step names still runs. It also fails
// unless the packages left out of the shared step are exactly split's.
//
// Each split package calls it, and so does this package's own test, which
// runs in the shared step: a package's own guard doesn't run when the step
// that holds it is the one missing.
func Check(t *testing.T, pkg string) {
	t.Helper()
	ci, err := os.ReadFile("../../bin/ci")
	if err != nil {
		t.Fatal(err)
	}
	type step struct {
		line    string
		skip    bool
		pattern *regexp.Regexp
		tests   int
	}
	var steps []*step
	skips, sharedRuns := 0, 0
	for _, line := range raceLine.FindAllString(string(ci), -1) {
		m := stepLine.FindStringSubmatch(line)
		switch {
		case strings.HasPrefix(line, "#"):
		case line == "go test -race $packages":
			sharedRuns++
		case m == nil || split[m[3]] == 0:
			t.Errorf("bin/ci has an unexpected race step: %s", line)
		case m[3] == pkg:
			steps = append(steps, &step{line, m[1] == "skip", regexp.MustCompile(m[2]), 0})
			if m[1] == "skip" {
				skips++
			}
		}
	}
	if len(steps) < 2 || skips != 1 {
		t.Errorf("bin/ci needs -run race steps and one -skip race step for %s, not %d steps with %d -skip", pkg, len(steps), skips)
	}

	files, err := filepath.Glob("../../" + pkg + "/*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range testFunc.FindAllSubmatch(src, -1) {
			name, in := string(x[1]), 0
			if name == "TestMain" {
				continue
			}
			for _, s := range steps {
				if s.pattern.MatchString(name) != s.skip {
					in++
					s.tests++
				}
			}
			if in != 1 {
				t.Errorf("%s in %s runs in %d race steps", name, pkg, in)
			}
		}
	}
	for _, s := range steps {
		if s.tests < split[pkg] {
			t.Errorf("a race step holds %d tests, under %s's least of %d: %s", s.tests, pkg, split[pkg], s.line)
		}
	}

	var out, want []string
	if m := shared.FindSubmatch(ci); m != nil {
		for _, x := range leftOut.FindAllSubmatch(m[1], -1) {
			out = append(out, strings.TrimPrefix(string(x[1]), "github.com/acoz-labs/mandalore/"))
		}
	}
	for p := range split {
		want = append(want, p)
	}
	slices.Sort(out)
	slices.Sort(want)
	if sharedRuns != 1 || !slices.Equal(out, want) {
		t.Errorf("bin/ci must run every package but %v in one shared race step; it has %d such steps and leaves out %v", want, sharedRuns, out)
	}
}
