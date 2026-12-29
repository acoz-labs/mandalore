package sqlstore

import (
	"testing"

	"golang.org/x/sys/unix"
)

// A system call that fails is no server found, so the -wal is checked.
func TestAFailedLookupFindsNoServer(t *testing.T) {
	path, _ := killed(t)
	command, server := hold(t, path, "status"), hold(t, path, "serve")
	defer command.kill()
	defer server.kill()
	if !serverHas(path) {
		t.Fatal("the server isn't found")
	}
	wasQuery, wasAll := lockQuery, processes
	lockQuery = func(uintptr, int, *unix.Flock_t) error { return unix.EINVAL }
	if serverHas(path) {
		t.Error("a failed lock query counts as a server")
	}
	lockQuery = wasQuery
	processes = func() ([]unix.KinfoProc, error) { return nil, unix.EPERM }
	if serverHas(path) {
		t.Error("a failed process list counts as a server")
	}
	processes = wasAll
}
