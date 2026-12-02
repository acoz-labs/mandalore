// Package embedtest builds the fake llama-server (internal/embedder/
// fakeembed) for tests. Nothing here downloads or runs a model.
package embedtest

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

var (
	once  sync.Once
	built string
	err   error
)

// Binary copies the fake to dir/llama-server, with a mode file beside it
// when mode isn't nil (see fakeembed's documentation). The first call
// builds it into a temporary directory; Cleanup removes that.
func Binary(t testing.TB, dir string, mode map[string]any) string {
	t.Helper()
	once.Do(func() {
		var tmp string
		if tmp, err = os.MkdirTemp("", "fakeembed"); err != nil {
			return
		}
		built = filepath.Join(tmp, "fakeembed")
		out, berr := exec.Command("go", "build", "-o", built, "github.com/acoz-labs/mandalore/internal/embedder/fakeembed").CombinedOutput()
		if berr != nil {
			err = errors.New(string(out))
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, rerr := os.ReadFile(built)
	if rerr != nil {
		t.Fatal(rerr)
	}
	bin := filepath.Join(dir, "llama-server")
	if err := os.WriteFile(bin, raw, 0700); err != nil {
		t.Fatal(err)
	}
	if mode != nil {
		data, _ := json.Marshal(mode)
		if err := os.WriteFile(bin+".mode", data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

// Cleanup removes the built fake; call it from TestMain after m.Run.
func Cleanup() {
	if built != "" {
		os.RemoveAll(filepath.Dir(built))
	}
}

// ShortDir is a directory short enough for a Unix socket path under it;
// t.TempDir() on macOS is too long. It is removed when the test ends.
func ShortDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "me")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}
