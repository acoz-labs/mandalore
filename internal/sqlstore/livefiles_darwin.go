package sqlstore

import (
	"bytes"
	"unsafe"

	"golang.org/x/sys/unix"
)

// fdDir lists the process's descriptors. Only its names are read: opening
// /dev/fd/N would duplicate the descriptor, and closing that drops the
// process's locks on the file.
const fdDir = "/dev/fd"

// fdPath names a descriptor's file with fcntl(F_GETPATH), which opens
// nothing. A deleted file keeps the name it had; "" when it has none.
func fdPath(fd int) string {
	buf := make([]byte, unix.PathMax)
	if _, _, errno := unix.Syscall(unix.SYS_FCNTL, uintptr(fd), uintptr(unix.F_GETPATH), uintptr(unsafe.Pointer(&buf[0]))); errno != 0 {
		return ""
	}
	if i := bytes.IndexByte(buf, 0); i >= 0 {
		buf = buf[:i]
	}
	return string(buf)
}
