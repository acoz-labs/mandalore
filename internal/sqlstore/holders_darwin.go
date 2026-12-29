package sqlstore

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// getlkPID is F_GETLKPID of <sys/fcntl.h>: F_GETLK for the locks of the
// process in l_pid.
const getlkPID = 66

// lockQuery and processes, which tests make fail.
var (
	lockQuery = unix.FcntlFlock
	processes = func() ([]unix.KinfoProc, error) { return unix.SysctlKinfoProcSlice("kern.proc.all") }
)

// serverHolds looks for a server among the holders of the lock. F_GETLK
// names only one, the oldest, so every process is asked about when that one
// isn't a server.
func serverHolds(path string) bool {
	f, err := os.OpenFile(path+"-shm", os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	holder := func(cmd int, pid int32) (int, bool) {
		l := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: firstOpener, Len: 1, Pid: pid}
		err := lockQuery(f.Fd(), cmd, &l)
		return int(l.Pid), err == nil && l.Type != unix.F_UNLCK
	}
	oldest, held := holder(unix.F_GETLK, 0)
	if !held || serves(oldest) {
		return held
	}
	all, err := processes()
	if err != nil {
		return false
	}
	for _, p := range all {
		if pid := p.Proc.P_pid; pid > 0 {
			if _, held := holder(getlkPID, pid); held && serves(int(pid)) {
				return true
			}
		}
	}
	return false
}

func processArguments(pid int) ([]string, error) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, err
	}
	if len(raw) < 4 {
		return nil, errors.New("no arguments")
	}
	// The count, the program's path, padding, then the arguments.
	n := int(binary.LittleEndian.Uint32(raw))
	_, rest, _ := strings.Cut(string(raw[4:]), "\x00")
	args := strings.Split(strings.TrimLeft(rest, "\x00"), "\x00")
	return args[:max(0, min(n, len(args)))], nil
}
