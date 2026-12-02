//go:build darwin || linux

package extract

import "golang.org/x/sys/unix"

// setLimits caps the child's CPU time (the kernel sends SIGXCPU, which the
// child exits on), and on Linux its writable memory (confine_linux.go).
// The hard limit leaves room for Warm's longer compile; setCPU lowers or
// raises the soft one within it.
func setLimits() {
	_ = unix.Setrlimit(unix.RLIMIT_CPU, &unix.Rlimit{Cur: childCPU, Max: warmCPU + 1})
	setDataLimit()
}

func setCPU(seconds int) {
	_ = unix.Setrlimit(unix.RLIMIT_CPU, &unix.Rlimit{Cur: uint64(seconds), Max: warmCPU + 1})
}
