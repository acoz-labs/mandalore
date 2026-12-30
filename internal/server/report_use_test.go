package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Only commands open a database to report from it. The lookup behind that
// open closes a descriptor on the -shm, which in the server would drop
// SQLite's locks (#450), so every function that leads there is listed here,
// with the commands' own package as the only one to call it.
func TestOnlyCommandsOpenAReport(t *testing.T) {
	want := []string{
		"cmd/mandalore",
		"internal/memory.OpenReportDB",
		"internal/migrate2x.Verify",
		"internal/server.(method) openReport",
		"internal/server.AdoptList", "internal/server.Clients", "internal/server.JobChanges",
		"internal/server.OpenCLIReport", "internal/server.OpenLiveSignet", "internal/server.Status",
		"internal/server.readStatus", "internal/server.reportServerDB", "internal/server.reportService",
		"internal/serverdb.OpenReport", "internal/signetdb.OpenReport",
	}
	// uses holds, by function, what it calls, as the package's name and the
	// function's. Of methods, whose types this doesn't work out, it follows
	// openReport alone.
	uses := map[string]map[string]bool{}
	root := filepath.Join("..", "..")
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "testdata") {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			dir, _ := filepath.Rel(root, filepath.Dir(path))
			dir = filepath.ToSlash(dir)
			for _, decl := range file.Decls {
				from := dir
				if f, ok := decl.(*ast.FuncDecl); ok && dir != "cmd/mandalore" {
					if from += "."; f.Recv != nil {
						from += "(method) "
					}
					from += f.Name.Name
				}
				if uses[from] == nil {
					uses[from] = map[string]bool{}
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					switch f := call.Fun.(type) {
					case *ast.Ident:
						uses[from][filepath.Base(dir)+"."+f.Name] = true
					case *ast.SelectorExpr:
						if x, ok := f.X.(*ast.Ident); ok {
							uses[from][x.Name+"."+f.Sel.Name] = true
						}
						if f.Sel.Name == "openReport" {
							uses[from]["server.(method) openReport"] = true
						}
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	reports := map[string]bool{"internal/sqlstore.OpenReport": true}
	for grew := true; grew; {
		grew = false
		for from, names := range uses {
			for to := range reports {
				if !reports[from] && from != to && names[filepath.Base(to)] {
					reports[from], grew = true, true
					break
				}
			}
		}
	}
	delete(reports, "internal/sqlstore.OpenReport")
	if got := slices.Sorted(maps.Keys(reports)); !slices.Equal(got, want) {
		t.Errorf("these lead to a report's open:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
