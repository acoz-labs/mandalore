package server

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every test that skips under the race detector (plainBuildOnly, directly
// or through evalSignet) is run by bin/ci's plain-build step, so moving a
// test out of the race run never drops it from bin/ci.
func TestPlainBuildStepRunsEverySkippedTest(t *testing.T) {
	ci, err := os.ReadFile(filepath.Join("..", "..", "bin", "ci"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`go test -count=1 -run '([^']+)' \./internal/server/`).FindAllSubmatch(ci, -1)
	var plain []*regexp.Regexp
	for _, x := range m {
		plain = append(plain, regexp.MustCompile(string(x[1])))
	}
	if len(plain) == 0 {
		t.Fatal("bin/ci has no plain-build step for internal/server")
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
			covered := false
			for _, re := range plain {
				covered = covered || re.MatchString(name)
			}
			if !covered {
				t.Errorf("%s skips under -race but bin/ci's plain step doesn't run it", name)
			}
		}
	}
	if found < 10 {
		t.Errorf("found only %d plain-build tests", found)
	}
}
