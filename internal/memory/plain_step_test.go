package memory

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every test that skips under the race detector (if raceEnabled) runs in one
// of bin/ci's plain-build steps for this package, so none is left unrun
// (#393 plan review L1). The compile latency tests only log their p95
// (#495), and go test prints a passing test's log only with -v, so theirs is
// a -v step.
func TestPlainStepRunsTheRaceSkippedTests(t *testing.T) {
	ci, err := os.ReadFile("../../bin/ci")
	if err != nil {
		t.Fatal(err)
	}
	steps := regexp.MustCompile(`(?m)^go test( -v)? -count=1 -run '([^']+)' \./internal/memory/$`).FindAllSubmatch(ci, -1)
	if len(steps) == 0 {
		t.Fatal("bin/ci has no plain-build step for internal/memory")
	}
	runs := func(name string) (run, printed bool) {
		for _, m := range steps {
			if regexp.MustCompile(string(m[2])).MatchString(name) {
				run, printed = true, printed || len(m[1]) > 0
			}
		}
		return run, printed
	}
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, name := range files {
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			skips := false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if s, ok := n.(*ast.IfStmt); ok {
					if id, ok := s.Cond.(*ast.Ident); ok && id.Name == "raceEnabled" {
						skips = true
					}
				}
				return !skips
			})
			if !skips {
				continue
			}
			found++
			run, printed := runs(fn.Name.Name)
			if !run {
				t.Errorf("%s (%s) skips under -race but no plain-build step in bin/ci runs it", fn.Name.Name, name)
			} else if strings.HasPrefix(fn.Name.Name, "TestCompileLatency") && !printed {
				t.Errorf("%s (%s) only logs its p95, but bin/ci runs it without -v, which hides the log", fn.Name.Name, name)
			}
		}
	}
	if found == 0 {
		t.Fatal("found no test that skips under -race")
	}
}
