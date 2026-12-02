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
