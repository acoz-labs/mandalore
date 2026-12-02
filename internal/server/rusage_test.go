package server

import (
	"runtime"
	"syscall"
)

// maxResidentMiB is the test process's peak resident size, in MiB
// (getrusage reports bytes on macOS, KiB on Linux).
func maxResidentMiB() float64 {
	var ru syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) != nil {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return float64(ru.Maxrss) / (1 << 20)
	}
	return float64(ru.Maxrss) / (1 << 10)
}
