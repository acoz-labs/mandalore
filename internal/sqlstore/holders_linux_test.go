package sqlstore

import (
	"testing"

	"golang.org/x/sys/unix"
)

// The kernel can leave a line out of /proc/locks, so one look isn't enough;
// a file that can't be read is no server found, so the -wal is checked.
func TestAFailedLookupFindsNoServer(t *testing.T) {
	path, _ := killed(t)
	server := hold(t, path, "serve")
	defer server.kill()
	was := readLocks
	defer func() { readLocks = was }()
	looks := 0
	readLocks = func() ([]byte, error) {
		if looks++; looks < 3 {
			return nil, nil
		}
		return was()
	}
	if !serverHas(path) {
		t.Error("a server missing from two looks isn't found")
	}
	readLocks = func() ([]byte, error) { return nil, unix.EACCES }
	if serverHas(path) {
		t.Error("an unreadable /proc/locks counts as a server")
	}
}
