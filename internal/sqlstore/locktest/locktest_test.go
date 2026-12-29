package locktest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"database/sql"
)

func TestLockChild(t *testing.T) { Child(t) }

// The closer deletes a live WAL when the locks are gone, so the binary
// must never link this package.
func TestNotInTheBinary(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "github.com/acoz-labs/mandalore/cmd/mandalore").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "github.com/acoz-labs/mandalore/internal/sqlstore\n") {
		t.Fatal("go list didn't list the binary's dependencies")
	}
	for _, testOnly := range []string{"locktest", "interrupttest"} {
		if strings.Contains(string(out), "internal/sqlstore/"+testOnly) {
			t.Errorf("the mandalore binary links %s", testOnly)
		}
	}
}

// The probe sees an open connection's lock, and sees it go when this
// process opens and closes the file: the drop #450 is about. The unguarded
// closer is refused while the lock holds, and deletes the WAL once it's gone.
func TestProbeAndCloser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("CREATE TABLE t (a); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if !Held(t, path) {
		t.Fatal("an open connection's lock wasn't seen")
	}
	if msg := UnguardedClose(t, path); !strings.Contains(msg, "SQLITE_BUSY") {
		t.Fatalf("the closer wasn't refused while the lock held: %q", msg)
	}
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(path); err != nil { // drops this process's locks on the file
		t.Fatal(err)
	}
	if Held(t, path) {
		t.Fatal("the lock still shows after this process closed a descriptor")
	}
	if msg := UnguardedClose(t, path); msg != "" {
		t.Fatalf("the closer failed with the lock gone: %s", msg)
	}
	if _, err := os.Stat(path + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("the closer kept the WAL: %v", err)
	}
	dir := t.TempDir()
	Copy(t, dir, path, path+"-wal")
	if _, err := os.Stat(filepath.Join(dir, "a.db")); err != nil {
		t.Fatal(err)
	}
}
