package extract

import (
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

func childAttrs() *syscall.SysProcAttr { return &syscall.SysProcAttr{} }

// residentSize asks ps for a process's resident size (in KiB).
func residentSize(pid int) (int64, error) {
	out, err := exec.Command("/bin/ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, err
	}
	kib, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return kib << 10, err
}
