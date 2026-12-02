package embedder

import (
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// macOS has no parent-death signal; the PID file covers a server that dies.
func childAttrs() *syscall.SysProcAttr { return &syscall.SysProcAttr{} }

// commandLine is a process's argv joined by spaces, from ps (fixed
// arguments, no shell).
func commandLine(pid int) (string, error) {
	out, err := exec.Command("/bin/ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
