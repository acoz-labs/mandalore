package sqlstore

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// readLocks lists every lock and its holder; tests replace it.
var readLocks = func() ([]byte, error) { return os.ReadFile("/proc/locks") }

// The kernel can leave a line of /proc/locks out while locks change, so "no
// server" is believed only after this many looks.
const lockLooks = 5

// serverHolds looks for a server among the holders of the lock, as F_GETLK
// names only one of them. It opens no database file.
func serverHolds(path string) bool {
	var st unix.Stat_t
	if unix.Lstat(path+"-shm", &st) != nil {
		return false
	}
	for look := range lockLooks {
		if look > 0 {
			time.Sleep(2 * time.Millisecond)
		}
		raw, err := readLocks()
		if err != nil {
			return false
		}
		for line := range strings.Lines(string(raw)) {
			if pid, ok := locks(line, &st); ok && serves(pid) {
				return true
			}
		}
	}
	return false
}

// locks reads one line, such as
//
//	1: POSIX  ADVISORY  READ 1234 00:2f:5678 128 128
//
// and returns the holder when its lock is the one on this -shm.
func locks(line string, shm *unix.Stat_t) (pid int, ok bool) {
	f := strings.Fields(line)
	if len(f) != 8 || f[1] != "POSIX" {
		return 0, false
	}
	id := strings.Split(f[5], ":")
	if len(id) != 3 || id[2] != strconv.FormatUint(shm.Ino, 10) {
		return 0, false
	}
	from, err := strconv.ParseInt(f[6], 10, 64)
	to, err1 := strconv.ParseInt(f[7], 10, 64)
	if err != nil || from > firstOpener || err1 == nil && to < firstOpener { // to may be EOF
		return 0, false
	}
	if pid, err = strconv.Atoi(f[4]); err != nil {
		return 0, false
	}
	dev := uint64(shm.Dev)
	return pid, id[0]+":"+id[1] == fmt.Sprintf("%02x:%02x", unix.Major(dev), unix.Minor(dev)) || holdsOpen(pid, shm)
}

// holdsOpen settles a device number that differs: an overlay or btrfs
// reports another one than /proc/locks does.
func holdsOpen(pid int, shm *unix.Stat_t) bool {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	fds, _ := os.ReadDir(dir)
	for _, fd := range fds {
		var st unix.Stat_t
		if unix.Stat(dir+"/"+fd.Name(), &st) == nil && st.Dev == shm.Dev && st.Ino == shm.Ino {
			return true
		}
	}
	return false
}

func processArguments(pid int) ([]string, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00"), nil
}
