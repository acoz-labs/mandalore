package sqlstore

import (
	"encoding/binary"
	"os"
)

// FramesInUse counts the frames of the WAL's current generation for the
// database at path: frames from the first while each one's salts equal the
// WAL header's. A WAL restart writes new salts, so frames left past the end
// from before it stop counting at once, though the file keeps its size. A
// missing, empty or unreadable WAL counts 0.
//
// It reads the -wal file only, read-only, and takes no lock. That matters:
// POSIX fcntl locks belong to the process and the file, and closing any
// descriptor of a file drops them all. SQLite locks the database file and
// the -shm file, never the -wal file, so opening and closing it here can't
// release a lock SQLite holds (#450 was that bug on the database file).
//
// A count read while a commit or a restart is being written can be wrong
// once; callers read again rather than act on one count. A count can also
// stay too high until the next restart: a transaction that spilled pages to
// the WAL and then rolled back leaves frames with the current salts past the
// end, and they count until a restart writes new salts or commits pass them.
// Those frames are within the file's size, so the overcount never hides
// growth of the file.
func FramesInUse(path string) int64 {
	f, err := os.Open(path + "-wal")
	if err != nil {
		return 0
	}
	defer f.Close()
	var h [32]byte
	if _, err := f.ReadAt(h[:], 0); err != nil {
		return 0
	}
	page := int64(binary.BigEndian.Uint32(h[8:12]))
	if page < 512 || page > 65536 || page&(page-1) != 0 {
		return 0
	}
	info, err := f.Stat()
	if err != nil {
		return 0
	}
	frame := 24 + page
	// Frame i (from 0) is in use when its header's salts match the WAL
	// header's. In-use frames are a prefix, so a binary search finds the end
	// in about 20 reads of a frame header.
	inUse := func(i int64) bool {
		var fh [24]byte
		if _, err := f.ReadAt(fh[:], 32+i*frame); err != nil {
			return false
		}
		return [8]byte(fh[8:16]) == [8]byte(h[16:24])
	}
	lo, hi := int64(0), (info.Size()-32)/frame
	for lo < hi {
		mid := lo + (hi-lo)/2
		if inUse(mid) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}
