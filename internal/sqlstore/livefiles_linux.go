package sqlstore

import (
	"os"
	"strconv"
)

// fdDir lists the process's descriptors. Only its names are read: opening
// /proc/self/fd/N reopens the file, and closing that drops the process's
// locks on it.
const fdDir = "/proc/self/fd"

// fdPath names a descriptor's file with readlink, which opens nothing. A
// deleted file's name ends in " (deleted)"; "" when it can't be read.
func fdPath(fd int) string {
	p, err := os.Readlink(fdDir + "/" + strconv.Itoa(fd))
	if err != nil {
		return ""
	}
	return p
}
