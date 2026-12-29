// Package locktest checks, from a separate process, what a running server
// does to its databases' file locks (#450). The checks have to come from
// another process: POSIX locks belong to a process, and a test that opened
// and closed a live database file in its own process, where the server
// under test runs, would drop the server's locks itself.
//
// Each package that uses it declares
//
//	func TestLockChild(t *testing.T) { locktest.Child(t) }
//
// which does nothing in a normal run; the helpers re-run the test binary
// with only that test, as the child. Only tests import this package: it
// holds a closer that deletes a live WAL when the locks are gone, and
// TestNotInTheBinary fails if the mandalore binary links it.
package locktest

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

// SQLite's shared lock range in a database file (os_unix.c): a reader holds
// a read lock on it, and a closer that finds it free assumes it is alone.
const (
	sharedFirst = 0x40000002
	sharedSize  = 510
)

const (
	opEnv   = "MANDALORE_LOCKTEST_OP"
	argsEnv = "MANDALORE_LOCKTEST_ARGS"
	marker  = "locktest-result: "
)

// Child runs one operation when the test binary is a helper's child, and
// skips otherwise.
func Child(t *testing.T) {
	op := os.Getenv(opEnv)
	if op == "" {
		t.Skip("runs only as a locktest child")
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv(argsEnv)), &args); err != nil || len(args) == 0 {
		t.Fatalf("locktest arguments: %v", err)
	}
	var out string
	var err error
	switch op {
	case "held":
		out, err = held(args[0])
	case "close":
		out, err = unguardedClose(args[0])
	case "open":
		out, err = openAndClose(args[0], args[1])
	case "writelock":
		out, err = holdWriteLock(args[0])
	case "copy":
		err = copyFiles(args[0], args[1:])
		out = "copied"
	default:
		err = fmt.Errorf("unknown operation %q", op)
	}
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(marker + out)
}

// childEnv is the child's environment. A race-built process sleeps a second
// as it exits, which a test that copies many times pays each time (#506).
func childEnv(op string, args []byte) []string {
	return append(os.Environ(), opEnv+"="+op, argsEnv+"="+string(args),
		"GORACE="+strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
}

func run(t *testing.T, op string, args ...string) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockChild$", "-test.count=1")
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Env = childEnv(op, raw)
	raw, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("locktest %s: %v\n%s", op, err, raw)
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), marker); ok {
			return rest
		}
	}
	t.Fatalf("locktest %s: no result\n%s", op, raw)
	return ""
}

// Held reports whether any process holds a lock on the database's shared
// range, as seen from a separate process.
func Held(t *testing.T, database string) bool {
	t.Helper()
	return run(t, "held", database) == "held"
}

// UnguardedClose opens the database from a separate process through the
// driver's unix-excl VFS, reads it and closes it. That VFS skips SQLite's
// own guard (unixIsSharingShmNode), so it behaves as an SQLite before
// 3.51.0 does: if it finds the shared range free it opens, and its close
// checkpoints and deletes the WAL. It returns "" when the open and close
// succeeded, else the error's text (SQLITE_BUSY while the server's locks
// hold).
func UnguardedClose(t *testing.T, database string) string {
	t.Helper()
	out := run(t, "close", database)
	if out == "ok" {
		return ""
	}
	return out
}

// Open opens the database from a separate process through the driver's
// default VFS, with SQLite's own guard, then closes it, as another program
// beside the server would. mode is "ro" (mode=ro), "rw" (a read on a
// read-write connection) or "write" (it also creates and fills a table of
// its own, so its commits sit in whatever WAL it uses).
func Open(t *testing.T, database, mode string) {
	t.Helper()
	if out := run(t, "open", database, mode); out != "ok" {
		t.Fatalf("locktest open %s: %s", mode, out)
	}
}

// Copy copies files into dir from a separate process, for a test that
// needs a live database as a SIGKILL would leave it.
func Copy(t *testing.T, dir string, files ...string) {
	t.Helper()
	run(t, "copy", append([]string{dir}, files...)...)
}

// HoldWriteLock takes the database's write lock from a separate process, as
// another program in the middle of a write does, and holds it until release
// is called, which waits for that process to end.
func HoldWriteLock(t *testing.T, database string) (release func()) {
	t.Helper()
	raw, err := json.Marshal([]string{database})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockChild$", "-test.count=1")
	cmd.Env = childEnv("writelock", raw)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			in.Close()
			io.Copy(io.Discard, out)
			cmd.Wait()
		})
	}
	t.Cleanup(release)
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		if sc.Text() == marker+"locked" {
			return release
		}
	}
	t.Fatal("locktest writelock: the write lock wasn't taken")
	return nil
}

// holdWriteLock says "locked" once it holds the lock, and lets go when its
// standard input ends.
func holdWriteLock(path string) (string, error) {
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=rw&_txlock=immediate&_pragma=busy_timeout(5000)")
	if err != nil {
		return "", err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	fmt.Println(marker + "locked")
	_, err = io.Copy(io.Discard, os.Stdin)
	return "released", err
}

func held(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: sharedFirst, Len: sharedSize}
	if err := unix.FcntlFlock(f.Fd(), unix.F_GETLK, &lk); err != nil {
		return "", err
	}
	if lk.Type == unix.F_UNLCK {
		return "free", nil
	}
	return "held", nil
}

func unguardedClose(path string) (string, error) {
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?vfs=unix-excl&_pragma=busy_timeout(0)")
	if err != nil {
		return "", err
	}
	db.SetMaxOpenConns(1)
	var n int
	qerr := db.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&n)
	cerr := db.Close()
	switch {
	case qerr != nil:
		return qerr.Error(), nil
	case cerr != nil:
		return cerr.Error(), nil
	}
	return "ok", nil
}

func openAndClose(path, mode string) (string, error) {
	q := "?_pragma=busy_timeout(5000)"
	if mode == "ro" {
		q += "&mode=ro"
	}
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+q)
	if err != nil {
		return "", err
	}
	db.SetMaxOpenConns(1)
	var n int
	err = db.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&n)
	if err == nil && mode == "write" {
		_, err = db.Exec("CREATE TABLE IF NOT EXISTS locktest_foreign (x); INSERT INTO locktest_foreign VALUES (1), (2), (3)")
	}
	if cerr := db.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err.Error(), nil
	}
	return "ok", nil
}

// copyFiles copies the files, then retries if any file's size or first
// 32 bytes (a WAL's header, with the salts a checkpoint's restart changes)
// moved meanwhile, so the copy is one moment's state as a SIGKILL leaves it.
func copyFiles(dir string, files []string) error {
	for range 20 {
		before, err := marks(files)
		if err != nil {
			return err
		}
		for _, f := range files {
			data, err := os.ReadFile(f)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, filepath.Base(f)), data, 0600); err != nil {
				return err
			}
		}
		after, err := marks(files)
		if err != nil {
			return err
		}
		if after == before {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("the files kept changing while they were copied")
}

func marks(files []string) (string, error) {
	var b strings.Builder
	for _, f := range files {
		data, err := os.ReadFile(f)
		if os.IsNotExist(err) {
			b.WriteString("-;")
			continue
		}
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "%d %x;", len(data), data[:min(32, len(data))])
	}
	return b.String(), nil
}
