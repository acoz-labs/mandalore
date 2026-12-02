//go:build unix

package embedder

import (
	"errors"
	"os"
	"syscall"
)

func ownedByMe(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return errors.New("the embedder's directory must belong to the server's user")
	}
	return nil
}

func processAlive(pid int) bool { return pid != 0 && syscall.Kill(pid, 0) == nil }

// ownSocket refuses a path that isn't a socket owned by this user.
func ownSocket(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return errors.New("the embedder endpoint isn't a socket")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return errors.New("the embedder endpoint's socket belongs to another user")
	}
	return nil
}
