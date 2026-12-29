package sqlstore

import "golang.org/x/sys/unix"

// fileNumber is the identity of the file at path, not following a link.
func fileNumber(path string) (FileNumber, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return FileNumber{}, err
	}
	return FileNumber{Inode: st.Ino, Born: st.Btim.Nano()}, nil
}
