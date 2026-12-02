package memory

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The 3.0 SQLite store is the one repository dependency memory may have:
// signetdb, the opener it uses and the search index it keeps are storage
// only, and the second loop holds them to the same rule.
var storagePackages = map[string]string{
	"github.com/acoz-labs/mandalore/internal/signetdb":    "../signetdb",
	"github.com/acoz-labs/mandalore/internal/sqlstore":    "../sqlstore",
	"github.com/acoz-labs/mandalore/internal/searchindex": "../searchindex",
	"github.com/acoz-labs/mandalore/internal/textformat":  "../textformat",
}

func TestMemoryDependencyBoundary(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil || len(paths) == 0 {
		t.Fatal("missing package files", err)
	}
	for _, dir := range storagePackages {
		more, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(more) == 0 {
			t.Fatal("missing storage package files", err)
		}
		paths = append(paths, more...)
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range file.Imports {
			name, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			// net/url parses identifiers; it performs no network requests.
			_, storage := storagePackages[name]
			if name == "os/exec" || name == "net" || (strings.HasPrefix(name, "net/") && name != "net/url") || strings.HasPrefix(name, "github.com/acoz-labs/") && !storage {
				t.Errorf("memory must not depend on process/network/assistant packages: %s imports %s", path, name)
			}
		}
	}
}
