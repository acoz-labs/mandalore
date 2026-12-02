package extract

import "golang.org/x/sys/unix"

// childData bounds the child's writable memory on Linux. RLIMIT_DATA
// counts private writable mappings, not the large PROT_NONE address
// ranges Go reserves (RLIMIT_AS does, and starves the runtime); macOS
// enforces neither, so there the watchdog and the parent's resident-size
// check are the bounds.
const childData = 1 << 30

func setDataLimit() {
	_ = unix.Setrlimit(unix.RLIMIT_DATA, &unix.Rlimit{Cur: childData, Max: childData})
}
