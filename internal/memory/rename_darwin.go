//go:build darwin

package memory

import "golang.org/x/sys/unix"

// RenameNew renames a file or folder and fails if the new name exists.
func RenameNew(from, to string) error {
	return unix.RenameatxNp(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_EXCL)
}
