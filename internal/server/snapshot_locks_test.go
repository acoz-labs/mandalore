package server

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
)

func TestLockChild(t *testing.T) { locktest.Child(t) }

// A server with a backup keeps its shared lock on signet.db and server.db
// through the start snapshot, the daily snapshot task and the restore
// drill, as another process sees it (#450). On main the start snapshot's
// os.ReadFile dropped both. The server runs in this process, so every
// check runs in a child; the control at the end drops the locks from this
// process, after the assertions, as main's read did.
func TestServerKeepsItsDatabaseLocks(t *testing.T) {
	c, s, _, _ := backedUp(t)
	databases := map[string]string{"signet.db": c.Signets[0].Database, "server.db": c.ServerDB()}
	held := func(after string) {
		t.Helper()
		for name, path := range databases {
			if !locktest.Held(t, path) {
				t.Fatalf("the lock on %s is gone after %s", name, after)
			}
		}
	}
	held("the start snapshots")
	ran := 0
	for _, task := range s.tasks() {
		if task.Name != taskSnapshot && task.Name != taskDrill {
			continue
		}
		if r := task.Run(context.Background()); r.State != "ok" {
			t.Fatalf("%s for %s: %+v", task.Name, task.Scope, r)
		}
		held(task.Name + " for " + task.Scope)
		ran++
	}
	if ran != 4 {
		t.Fatalf("%d snapshot and drill tasks ran, want one of each per database", ran)
	}
	for name, path := range databases {
		if _, err := os.ReadFile(path); err != nil {
			t.Fatal(err)
		}
		if locktest.Held(t, path) {
			t.Fatalf("the control: the probe still sees a lock this process dropped on %s", name)
		}
	}
}

// An SQLite without its own guard (before 3.51.0) can't delete a live WAL
// next to a server with a backup: the driver's unix-excl VFS, which skips
// that guard, is refused while the server's lock holds. Saves made after it
// are all in a copy of the files taken while the server runs, as a SIGKILL
// would leave them. On main the closer deleted the WAL and the copy lost
// every save after it (#450).
func TestUnguardedCloserCantDeleteTheWAL(t *testing.T) {
	c, _, h, _ := backedUp(t)
	db := c.Signets[0].Database
	session := connect(t, h, "/mcp", writeToken)
	save := func(n int) {
		t.Helper()
		receipt(t, mustText(t, session, rememberArgs(fmt.Sprintf("unguarded-closer-%03d", n), fmt.Sprintf("Saved %d", n))))
	}
	records := func() int {
		t.Helper()
		dir := t.TempDir()
		locktest.Copy(t, dir, db, db+"-wal")
		copied, err := sql.Open("sqlite", "file:"+filepath.Join(dir, filepath.Base(db)))
		if err != nil {
			t.Fatal(err)
		}
		defer copied.Close()
		var n int
		if err := copied.QueryRow("SELECT count(*) FROM records").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := records()
	for i := range 5 {
		save(i)
	}
	inode := func() uint64 {
		t.Helper()
		info, err := os.Stat(db + "-wal")
		if err != nil {
			return 0
		}
		return info.Sys().(*syscall.Stat_t).Ino
	}
	wal := inode()
	for name, path := range map[string]string{"signet.db": db, "server.db": c.ServerDB()} {
		if msg := locktest.UnguardedClose(t, path); !strings.Contains(msg, "SQLITE_BUSY") {
			t.Errorf("an unguarded closer wasn't refused on %s: %q", name, msg)
		}
	}
	if _, err := os.Stat(db + "-wal"); err != nil || inode() != wal {
		t.Errorf("the WAL is gone or replaced: %v", err)
	}
	for i := 5; i < 15; i++ {
		save(i)
	}
	if got := records(); got != before+15 {
		t.Fatalf("%d of 15 saves in the files a SIGKILL would leave", got-before)
	}
}
