//go:build darwin || linux

package extract

import "golang.org/x/sys/unix"

// setLimits caps the child's CPU time (the kernel sends SIGXCPU, then
// SIGKILL), and on Linux its writable memory (confine_linux.go).
func setLimits() {
	_ = unix.Setrlimit(unix.RLIMIT_CPU, &unix.Rlimit{Cur: childCPU, Max: childCPU + 1})
	setDataLimit()
}
