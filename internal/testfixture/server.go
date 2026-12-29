package testfixture

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb/signettest"
)

// ServerSignet is a synthetic signet.db, with the server's own device, in a
// new test directory.
type ServerSignet struct {
	Database, SignetID, DeviceID string
}

func NewServerSignet(t testing.TB, name string) ServerSignet {
	t.Helper()
	path := filepath.Join(t.TempDir(), "signet.db")
	store, err := memory.CreateDB(path, memory.CreateDBInput{Name: "Synthetic " + name, DeviceID: "device-server", DeviceLabel: "Synthetic server"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	t.Cleanup(func() { signettest.EveryWriteHasRows(t, path) })
	return ServerSignet{Database: path, SignetID: store.Signet.ID, DeviceID: "device-server"}
}

// GitSignet is a synthetic 2.x signet checkout on main with an empty bare
// file:// remote, both in a new test directory: a canon source, which the
// server still fetches over Git.
type GitSignet struct {
	Root, SignetID, DeviceID, Remote, RemoteDir string
}

// Git runs git for a fixture with no user or system configuration.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	env := []string{}
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") {
			env = append(env, e)
		}
	}
	cmd.Env = append(env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}
