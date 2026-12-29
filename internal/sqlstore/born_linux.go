package sqlstore

import "golang.org/x/sys/unix"

// fileNumber is the identity of the file at path, not following a link. Some
// filesystems report no birth time; Born is 0 then.
func fileNumber(path string) (FileNumber, error) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO|unix.STATX_BTIME, &st); err != nil {
		return FileNumber{}, err
	}
	n := FileNumber{Inode: st.Ino}
	if st.Mask&unix.STATX_BTIME != 0 {
		n.Born = st.Btime.Sec*1e9 + int64(st.Btime.Nsec)
	}
	return n, nil
}
