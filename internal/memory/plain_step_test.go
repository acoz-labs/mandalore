package memory

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// Every test that skips under the race detector (if raceEnabled) runs in
// bin/ci's plain-build step for this package, so none is left unrun
// (#393 plan review L1).
func TestPlainStepRunsTheRaceSkippedTests(t *testing.T) {
	ci, err := os.ReadFile("../../bin/ci")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`go test -count=1 -run '([^']+)' \./internal/memory/`).FindSubmatch(ci)
	if m == nil {
		t.Fatal("bin/ci has no plain-build step for internal/memory")
	}
	step := regexp.MustCompile(string(m[1]))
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
			if !step.MatchString(fn.Name.Name) {
				t.Errorf("%s (%s) skips under -race but bin/ci's plain-build step doesn't run it", fn.Name.Name, name)
			}
		}
	}
	if found == 0 {
		t.Fatal("found no test that skips under -race")
	}
}
