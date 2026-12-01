package backup

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
)

// SQLite's write-ahead log format (https://sqlite.org/fileformat2.html#walformat):
// a 32-byte header, then frames of a 24-byte header and one page. Header
// fields are big-endian; checksums use the byte order the magic names.
const (
	walHeaderSize      = 32
	walFrameHeaderSize = 24
	walMagicLE         = 0x377f0682
	walMagicBE         = 0x377f0683
)

// walHeader is a WAL file's header.
type walHeader struct {
	Magic      uint32
	PageSize   uint32
	Salt1      uint32
	Salt2      uint32
	Checkpoint uint32
	Checksum   [2]uint32
}

// walFrame is one frame: the page it holds and, for a commit frame, the
// database's size in pages after that commit.
type walFrame struct {
	Page   uint32
	Commit uint32 // 0 for a frame inside a transaction
	Raw    []byte // frame header and page, exactly as in the WAL
}

// walPosition is how far a stream has sealed one WAL: the WAL's salts, the
// number of frames sealed, and the running checksum after the last one.
type walPosition struct {
	Salt1, Salt2 uint32
	Frame        uint32
	Checksum     [2]uint32
	PageSize     uint32
}

var errNoWAL = errors.New("no write-ahead log")

func walChecksum(bigEndian bool, data []byte, s [2]uint32) [2]uint32 {
	order := binary.ByteOrder(binary.LittleEndian)
	if bigEndian {
		order = binary.BigEndian
	}
	s0, s1 := s[0], s[1]
	for i := 0; i+8 <= len(data); i += 8 {
		s0 += order.Uint32(data[i:]) + s1
		s1 += order.Uint32(data[i+4:]) + s0
	}
	return [2]uint32{s0, s1}
}

func readWALHeader(f io.ReaderAt) (walHeader, error) {
	b := make([]byte, walHeaderSize)
	if _, err := f.ReadAt(b, 0); err != nil {
		if errors.Is(err, io.EOF) {
			return walHeader{}, errNoWAL
		}
		return walHeader{}, err
	}
	h := walHeader{
		Magic: binary.BigEndian.Uint32(b[0:]), PageSize: binary.BigEndian.Uint32(b[8:]),
		Checkpoint: binary.BigEndian.Uint32(b[12:]), Salt1: binary.BigEndian.Uint32(b[16:]), Salt2: binary.BigEndian.Uint32(b[20:]),
		Checksum: [2]uint32{binary.BigEndian.Uint32(b[24:]), binary.BigEndian.Uint32(b[28:])},
	}
	if h.Magic != walMagicLE && h.Magic != walMagicBE {
		return h, errors.New("not a write-ahead log")
	}
	if walChecksum(h.Magic == walMagicBE, b[:24], [2]uint32{}) != h.Checksum {
		return h, errors.New("write-ahead log header checksum mismatch")
	}
	if h.PageSize < 512 || h.PageSize > 65536 || h.PageSize&(h.PageSize-1) != 0 {
		return h, errors.New("write-ahead log page size invalid")
	}
	return h, nil
}

// readCommitted reads the frames after `after` whose checksum chain
// continues from ck and whose salts match the header, up to the last
// commit frame. Frames past the last commit (a transaction still being
// written) are left for a later read. It returns the frames and the
// running checksum after the last one returned.
func readCommitted(path string, h walHeader, after uint32, ck [2]uint32) ([]walFrame, [2]uint32, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, ck, err
	}
	defer f.Close()
	size := int64(walFrameHeaderSize) + int64(h.PageSize)
	var pending, committed []walFrame
	running, last := ck, ck
	for n := after; ; n++ {
		raw := make([]byte, size)
		if _, err := f.ReadAt(raw, walHeaderSize+int64(n)*size); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, ck, err
		}
		if binary.BigEndian.Uint32(raw[8:]) != h.Salt1 || binary.BigEndian.Uint32(raw[12:]) != h.Salt2 {
			break // a frame of an earlier WAL generation: the log ends here
		}
		next := walChecksum(h.Magic == walMagicBE, raw[:8], running)
		next = walChecksum(h.Magic == walMagicBE, raw[walFrameHeaderSize:], next)
		if next != [2]uint32{binary.BigEndian.Uint32(raw[16:]), binary.BigEndian.Uint32(raw[20:])} {
			break // torn or stale: not part of the log
		}
		running = next
		fr := walFrame{Page: binary.BigEndian.Uint32(raw[0:]), Commit: binary.BigEndian.Uint32(raw[4:]), Raw: raw}
		pending = append(pending, fr)
		if fr.Commit != 0 {
			committed = append(committed, pending...)
			pending, last = nil, running
		}
	}
	return committed, last, nil
}

// applyFrames writes frames' pages into a database file and, after the
// last one (a commit frame), sets the file to the committed size.
func applyFrames(db *os.File, pageSize uint32, raw []byte) error {
	size := walFrameHeaderSize + int(pageSize)
	if len(raw)%size != 0 {
		return errors.New("segment frames are truncated")
	}
	var commit uint32
	for off := 0; off < len(raw); off += size {
		fr := raw[off : off+size]
		page := binary.BigEndian.Uint32(fr[0:])
		if page == 0 {
			return errors.New("segment holds page 0")
		}
		if _, err := db.WriteAt(fr[walFrameHeaderSize:], int64(page-1)*int64(pageSize)); err != nil {
			return err
		}
		commit = binary.BigEndian.Uint32(fr[4:])
	}
	if commit == 0 {
		return errors.New("segment doesn't end at a commit")
	}
	return db.Truncate(int64(commit) * int64(pageSize))
}
