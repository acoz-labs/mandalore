package sqlstore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// A start that finds a -wal left by a crash copies it before SQLite opens
// anything (#506): SQLite pairs a -wal with whatever database file is at the
// path, so when that file was replaced, the next open writes the old saves
// into the wrong file and deletes the only copy of them. A small record of
// which files belonged together says which copies matter and when to tell
// someone. It never decides whether a -wal is used.

// The kinds of copy, as their names carry them.
const (
	copyCrash    = "crash-wal"    // the recorded database file was at the path
	copyUnsure   = "unsure-wal"   // no way to tell
	copyReplaced = "replaced-wal" // the database file had been replaced
	copyNewFile  = "new-file"     // the file that replaced it, before any open
)

// How many copies of each kind are kept, and for how long.
const (
	crashCopies    = 3
	unsureFiles    = 5 // database files whose first copy is kept
	unsureNewest   = 3
	replacedCopies = 5 // -wal copies, and as many of new files
	crashAge       = 7 * 24 * time.Hour
	otherAge       = 30 * 24 * time.Hour
	noticeAge      = 7 * 24 * time.Hour // with no copy to go by
	copyTries      = 3
	walHeader      = 32
)

// FileNumber tells a file from any other across restarts. The device number
// is left out, as it changes when a volume is attached again. Linux reuses
// inodes, so the birth time counts too; 0 is unknown.
type FileNumber struct {
	Inode uint64 `json:"inode"`
	Born  int64  `json:"born"`
}

func (n FileNumber) known() bool { return n.Inode != 0 && n.Born != 0 }

// is and isNot are both false when either file's identity isn't known.
func (n FileNumber) is(o FileNumber) bool    { return n.known() && n == o }
func (n FileNumber) isNot(o FileNumber) bool { return n.known() && o.known() && n != o }

// leftRecord says which database file and -wal belonged together, as the
// server last knew.
type leftRecord struct {
	Database FileNumber  `json:"database"`
	WAL      FileNumber  `json:"wal"`
	Start    int64       `json:"start"` // the start that wrote it
	Notice   *leftNotice `json:"notice,omitempty"`
}

// leftNotice is what the copies on disk can't say about a replacement.
type leftNotice struct {
	At  int64      `json:"at"`
	Old FileNumber `json:"old"`
	// NoCopy: no -wal copy was made. Empty: because the -wal held nothing.
	NoCopy    bool `json:"no_copy,omitempty"`
	Empty     bool `json:"empty,omitempty"`
	NoNewFile bool `json:"no_new_file,omitempty"` // the new file wasn't copied
}

// Leftover is one database's leftover -wal at one start. Call Keep before
// the process opens any database, Opening just before this one's first open,
// then Refused or Armed.
type Leftover struct {
	path, record string
	start        time.Time
	file         FileNumber // the database file Keep found
	present      bool       // Keep found one
	size         int64      // its size
	wal          FileNumber
	empty        bool // it held nothing, or there was none
	rec          *leftRecord
	replaced     bool
	own          *leftCopy // the copy that equals the -wal Keep found
	notice       *leftNotice
	skip         bool // this process already has the database open
}

// NewLeftover is for the database at path. record is its record's file.
func NewLeftover(path, record string, start time.Time) *Leftover {
	return &Leftover{path: path, record: record, empty: true, start: start.UTC().Truncate(time.Millisecond)}
}

// leftCopy is one copy, read from its name.
type leftCopy struct {
	name, kind string
	start      time.Time
	file       FileNumber
}

const copyStamp = "20060102T150405.000Z"

var copyName = regexp.MustCompile(`\.(crash-wal|unsure-wal|replaced-wal|new-file)\.(\d{8}T\d{6}\.\d{3}Z)\.file-(\d+)-(\d+)$`)

func (l *Leftover) name(kind string, file FileNumber) string {
	return fmt.Sprintf("%s.%s.%s.file-%d-%d", l.path, kind, l.start.Format(copyStamp), file.Inode, file.Born)
}

// copies lists this database's copies, the oldest first.
func (l *Leftover) copies() (out []leftCopy) {
	dir, base := filepath.Split(l.path)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		rest, ours := strings.CutPrefix(e.Name(), base)
		m := copyName.FindStringSubmatch(rest)
		if !ours || m == nil || m[0] != rest {
			continue
		}
		start, err := time.Parse(copyStamp, m[2])
		inode, err1 := strconv.ParseUint(m[3], 10, 64)
		born, err2 := strconv.ParseInt(m[4], 10, 64)
		if errors.Join(err, err1, err2) == nil {
			out = append(out, leftCopy{filepath.Join(dir, e.Name()), m[1], start, FileNumber{inode, born}})
		}
	}
	slices.SortStableFunc(out, func(a, b leftCopy) int { return a.start.Compare(b.start) })
	return out
}

func ofKind(copies []leftCopy, kind string) []leftCopy {
	return slices.DeleteFunc(slices.Clone(copies), func(c leftCopy) bool { return c.kind != kind })
}

// Keep copies a leftover -wal, and a database file that replaced the old one
// beside it. It returns what to log, in fixed words. A failed copy never
// stops a start.
//
// Closing a file drops this process's locks on it (#450), so nothing here
// runs once the process has the database open.
func (l *Leftover) Keep() (logs []string) {
	l.Expire(l.start)
	info, err := os.Lstat(l.path)
	if err != nil || !info.Mode().IsRegular() {
		return nil // nothing to pair the -wal with: the open refuses or creates
	}
	if l.skip = heldHere(l.path); l.skip {
		return nil
	}
	l.file, _ = fileNumber(l.path)
	l.present, l.size = true, info.Size()
	l.rec = readLeftRecord(l.record)
	w, err := os.Lstat(l.path + "-wal")
	if err != nil || !w.Mode().IsRegular() {
		return nil
	}
	l.wal, _ = fileNumber(l.path + "-wal")
	l.replaced = l.rec != nil && l.file.isNot(l.rec.Database) && l.wal.is(l.rec.WAL)
	if l.empty = w.Size() <= walHeader; l.empty {
		if l.replaced {
			l.noticed(l.rec.Database).NoCopy, l.notice.Empty = true, true
		}
		return nil
	}
	unlock, busy := lockOut(l.path)
	defer unlock()
	if busy && l.rec != nil && l.file.is(l.rec.Database) {
		return []string{"no copy of its write-ahead log kept: another program has the database open"}
	}
	copies := l.copies()
	for _, c := range copies {
		if c.kind != copyNewFile && sameContent(c.name, l.path+"-wal") {
			l.own = &c
		}
	}
	if l.replaced && l.found(copies) {
		l.replaced = false
	}
	kind, file := copyUnsure, l.file
	switch {
	case l.replaced:
		kind, file = copyReplaced, l.rec.Database
	case l.rec != nil && l.file.is(l.rec.Database):
		kind = copyCrash
	}
	switch {
	case l.own != nil && l.replaced:
		l.lost(file)
	case l.own != nil && kind == copyUnsure && l.own.kind == copyCrash:
		l.relabel(kind, l.own.file) // kept longer, still named for its file
	case l.own != nil:
	case l.replaced && len(ofKind(copies, copyReplaced)) >= replacedCopies:
		l.noticed(file).NoCopy = true
		logs = append(logs, "no copy of its write-ahead log kept: the limit is reached")
	default:
		name := l.name(kind, file)
		if err := copyFile(l.path+"-wal", name, l.wal, false); err != nil {
			logs = append(logs, "no copy of its write-ahead log kept: "+copyFailure(err))
			if l.replaced {
				l.noticed(file).NoCopy = true
			}
			break
		}
		l.own = &leftCopy{name, kind, l.start, file}
		logs = append(logs, "kept a copy of the write-ahead log the last run left ("+strings.TrimSuffix(kind, "-wal")+")")
		if l.prune() {
			logs = append(logs, "that copy is one of the newest 3 only, as the first copies of 5 other database files are kept")
		}
	}
	// The new file after the -wal, so it can't use up the space the old
	// saves need. An empty one is refused before any open and holds nothing.
	if l.replaced && l.size > 0 && !l.madeSince(copies, copyNewFile, l.file) {
		err := errCopyLimit
		if len(ofKind(copies, copyNewFile)) < replacedCopies {
			err = copyFile(l.path, l.name(copyNewFile, l.file), l.file, true)
		}
		if err != nil {
			l.noticed(file).NoNewFile = true
			logs = append(logs, "no copy of the file that replaced its database kept: "+copyFailure(err))
		}
	}
	return logs
}

// madeSince reports a copy of this kind and file made by a start after the one
// that wrote the record.
func (l *Leftover) madeSince(copies []leftCopy, kind string, file FileNumber) bool {
	return slices.ContainsFunc(copies, func(c leftCopy) bool {
		return c.kind == kind && c.file == file && c.start.UnixNano() > l.rec.Start
	})
}

// found reports that an earlier start found this same replacement and served
// it, but couldn't write its record: it copied both files, and the -wal has
// changed since, so what the -wal holds now is the new file's.
func (l *Leftover) found(copies []leftCopy) bool {
	return l.own == nil && l.madeSince(copies, copyReplaced, l.rec.Database) && l.madeSince(copies, copyNewFile, l.file)
}

// noticed returns this start's notice of a replacement of old.
func (l *Leftover) noticed(old FileNumber) *leftNotice {
	if l.notice == nil {
		l.notice = &leftNotice{At: l.start.UnixNano(), Old: old}
	}
	return l.notice
}

// relabel renames this start's copy, unless another has the name.
func (l *Leftover) relabel(kind string, file FileNumber) bool {
	name := l.name(kind, file)
	if os.Link(l.own.name, name) != nil {
		return false
	}
	os.Remove(l.own.name)
	l.own = &leftCopy{name, kind, l.start, file}
	return true
}

// lost marks this start's copy as the replaced file old's log, or notes that
// there is none. Only a copy equal to the -wal at this start may be: an older
// one can lack saves, and shows no error when it hides them.
func (l *Leftover) lost(old FileNumber) {
	switch {
	case l.own == nil:
		n := l.noticed(old)
		n.NoCopy, n.Empty = true, l.empty
	case l.own.kind == copyReplaced:
	case len(ofKind(l.copies(), copyReplaced)) >= replacedCopies || !l.relabel(copyReplaced, old):
		l.noticed(old).NoCopy = true
	}
}

// Opening writes the record just before the database's first open: when
// there is none, and when the file is a replacement, also one made since
// Keep. SQLite can go on using the same -wal for the new database, so a later
// start must not take that for the old file's.
func (l *Leftover) Opening() error {
	if l.skip || !l.present {
		return nil
	}
	if now, _ := fileNumber(l.path); now.isNot(l.file) {
		l.lost(l.file)
		l.file, l.replaced = now, true
	}
	if l.size == 0 || l.rec != nil && !l.replaced {
		return nil
	}
	return l.write(l.file, l.wal)
}

// Refused takes a start that ended before it served. changed: the guard
// found the database file changed, and whether the -wal at the path changed
// too. Without its word the files are compared with those Keep found.
func (l *Leftover) Refused(changed, walChanged bool) error {
	if l.skip || !l.present {
		return nil
	}
	wal, _ := fileNumber(l.path + "-wal")
	if !changed {
		if now, _ := fileNumber(l.path); !now.isNot(l.file) {
			return nil
		}
		walChanged = !wal.is(l.wal)
	}
	if walChanged {
		wal = FileNumber{}
	}
	l.lost(l.file)
	return l.write(l.file, wal)
}

// Armed records the files of a database whose change detection is armed:
// from then until the close SQLite doesn't delete the -wal. It also stops
// offering the copies that name this file.
func (l *Leftover) Armed() error {
	if l.skip {
		return nil
	}
	file, err := fileNumber(l.path)
	if err != nil {
		return err
	}
	if l.present && file.isNot(l.file) {
		l.lost(l.file)
	}
	// This file is served from here on, so a copy of its log falls behind it.
	for _, c := range ofKind(l.copies(), copyReplaced) {
		if c.file.is(file) {
			dir, name := filepath.Split(c.name)
			os.Rename(c.name, filepath.Join(dir, strings.Replace(name, "."+copyReplaced+".", "."+copyUnsure+".", 1)))
		}
	}
	wal, _ := fileNumber(l.path + "-wal")
	return l.write(file, wal)
}

func (l *Leftover) write(file, wal FileNumber) error {
	// An earlier start's notice stands until its file is back.
	if l.notice == nil && l.rec != nil && l.rec.Notice != nil && !l.rec.Notice.Old.is(file) {
		l.notice = l.rec.Notice
	}
	raw, err := json.Marshal(leftRecord{Database: file, WAL: wal, Start: l.start.UnixNano(), Notice: l.notice})
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(l.record), "."+filepath.Base(l.record)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), l.record); err != nil {
		return err
	}
	return syncDir(filepath.Dir(l.record))
}

// readLeftRecord returns nil when there is no readable record.
func readLeftRecord(path string) *leftRecord {
	raw, err := os.ReadFile(path)
	var r leftRecord
	if err != nil || json.Unmarshal(raw, &r) != nil {
		return nil
	}
	return &r
}

// Replaced is what someone should be told about a replaced database file.
type Replaced struct {
	Inode     uint64    // the replaced file's
	At        time.Time // when the start that found it began
	Until     time.Time // when this ends
	Copy      bool      // a copy of its -wal is kept
	Empty     bool      // no copy, as the -wal held nothing
	NewFile   bool      // a copy of the replacing file is kept
	NoNewFile bool      // that copy couldn't be made
	Earlier   int       // earlier -wal copies of replaced files
}

// Standing returns the latest replacement still to tell of, or nil. It goes by
// the copies on disk, and by the record where there is none. It opens no
// database file.
func (l *Leftover) Standing(now time.Time) *Replaced {
	current, _ := fileNumber(l.path)
	var r *Replaced
	var old FileNumber // the file r tells of
	copies := l.copies()
	for _, c := range ofKind(copies, copyReplaced) {
		if c.file.is(current) || expired(c, now) {
			continue
		}
		n := 0
		if r != nil {
			n = r.Earlier + 1
		}
		old = c.file
		r = &Replaced{Inode: c.file.Inode, At: c.start, Until: c.start.Add(otherAge), Copy: true, Earlier: n}
	}
	rec := readLeftRecord(l.record)
	if l.notice != nil { // this start's, which the record may lack
		rec = &leftRecord{Notice: l.notice}
	}
	if rec != nil && rec.Notice != nil && !rec.Notice.Old.is(current) {
		n := rec.Notice
		at := time.Unix(0, n.At).UTC()
		switch {
		case n.NoCopy && (r == nil || r.At.Before(at)) && now.Before(at.Add(noticeAge)):
			earlier := 0
			if r != nil {
				earlier = r.Earlier + 1
			}
			r = &Replaced{Inode: n.Old.Inode, At: at, Until: at.Add(noticeAge), Empty: n.Empty, NoNewFile: n.NoNewFile, Earlier: earlier}
		case r != nil && n.Old == old: // perhaps a later try than the copy's
			r.NoNewFile = n.NoNewFile
		}
	}
	if r != nil {
		r.NewFile = slices.ContainsFunc(copies, func(c leftCopy) bool { return c.kind == copyNewFile && !c.start.Before(r.At) })
		r.NoNewFile = r.NoNewFile && !r.NewFile
	}
	return r
}

// CrashCopy names, by kind and time, the crash copy that may hold a write made
// at made and found missing at found, and says when it goes. An older copy
// can't hold it, and a newer one is of a later log. It returns "" when none or
// several fit, or when the one that does has gone by then.
func (l *Leftover) CrashCopy(made, found, then time.Time) (name string, until time.Time) {
	fit := slices.DeleteFunc(ofKind(l.copies(), copyCrash), func(c leftCopy) bool {
		return !c.start.After(made) || c.start.After(found)
	})
	if len(fit) != 1 || expired(fit[0], then) {
		return "", until
	}
	return copyCrash + "." + fit[0].start.Format(copyStamp), fit[0].start.Add(crashAge)
}

func expired(c leftCopy, now time.Time) bool {
	age := otherAge
	if c.kind == copyCrash {
		age = crashAge
	}
	return !now.Before(c.start.Add(age))
}

// Expire removes the copies past their age, and what an interrupted copy
// left. It opens nothing.
func (l *Leftover) Expire(now time.Time) {
	for _, c := range l.copies() {
		if expired(c, now) {
			os.Remove(c.name)
		}
	}
	dir, base := filepath.Split(l.path)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		digits, ours := strings.CutPrefix(e.Name(), copyTemp(base))
		if !ours || digits == "" || strings.Trim(digits, "0123456789") != "" {
			continue
		}
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > time.Hour {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func copyTemp(base string) string { return "." + base + ".leftover-" }

// prune removes the copies past their kind's number. Each kind has its own,
// so none pushes out another's. It reports a new copy of a database file past
// the ones whose first copy is kept.
func (l *Leftover) prune() (past bool) {
	copies := l.copies()
	crash := ofKind(copies, copyCrash)
	// Never this start's own, which a clock moved back makes the oldest.
	for _, c := range crash[:max(0, len(crash)-crashCopies)] {
		if c.name != l.own.name {
			os.Remove(c.name)
		}
	}
	unsure := ofKind(copies, copyUnsure)
	var files []FileNumber
	for i, c := range unsure {
		first := !slices.Contains(files, c.file)
		if first && len(files) < unsureFiles {
			files = append(files, c.file)
			continue
		}
		past = past || first && c.name == l.own.name
		if i < len(unsure)-unsureNewest && c.name != l.own.name {
			os.Remove(c.name)
		}
	}
	return past
}

var (
	errCopyLimit   = errors.New("the limit is reached")
	errCopySpace   = errors.New("too little free space")
	errCopyChanged = errors.New("another program was writing it, so the old saves may be lost")
)

// copyFailure is why a copy failed, in fixed words: the error may hold a path.
func copyFailure(err error) string {
	for _, known := range []error{errCopyLimit, errCopySpace, errCopyChanged} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "it couldn't be written"
}

// copyFile copies src to name, which must not exist, mode 0600 and on disk
// when it returns. Another program may be writing src. A -wal is copied up
// to the size it had: it only grows until SQLite begins it anew, which
// changes its header. A database file is read again and compared.
func copyFile(src, name string, want FileNumber, database bool) error {
	in, err := os.OpenFile(src, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(in.Fd()), &st); err != nil {
		return err
	}
	if uint64(st.Ino) != want.Inode {
		return errCopyChanged
	}
	for range copyTries {
		info, err := in.Stat()
		if err != nil {
			return err
		}
		size := info.Size()
		if free, err := freeSpace(filepath.Dir(name)); err != nil {
			return err
		} else if free/2 < uint64(size) { // never the last of the disk
			return errCopySpace
		}
		done, err := copyOnce(in, size, name, database)
		if done || err != nil {
			return err
		}
	}
	return errCopyChanged
}

// freeSpace is what a folder's volume has free; tests replace it.
var freeSpace = func(dir string) (uint64, error) {
	var fs unix.Statfs_t
	err := unix.Statfs(dir, &fs)
	return uint64(fs.Bavail) * uint64(fs.Bsize), err
}

// copyOnce makes one try. It returns false when src changed under it.
func copyOnce(in *os.File, size int64, name string, database bool) (done bool, err error) {
	header := func() ([]byte, error) {
		b := make([]byte, min(size, walHeader))
		_, err := in.ReadAt(b, 0)
		if errors.Is(err, io.EOF) {
			err = nil // cut short meanwhile: the header differs
		}
		return b, err
	}
	before, err := header()
	if err != nil {
		return false, err
	}
	dir, base := filepath.Split(name)
	base = base[:copyName.FindStringIndex(base)[0]]
	out, err := os.CreateTemp(dir, copyTemp(base))
	if err != nil {
		return false, err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	n, err := io.Copy(out, io.NewSectionReader(in, 0, size))
	if err != nil {
		return false, err
	}
	if duringCopy != nil {
		duringCopy(name)
	}
	if database {
		info, err := in.Stat()
		if err != nil {
			return false, err
		}
		if n != size || info.Size() != size || !equalReaders(io.NewSectionReader(in, 0, size), io.NewSectionReader(out, 0, size)) {
			return false, nil
		}
	} else if after, err := header(); err != nil {
		return false, err
	} else if n != size || !bytes.Equal(before, after) {
		return false, nil
	}
	if err := errors.Join(out.Sync(), out.Close()); err != nil {
		return false, err
	}
	if err := os.Link(out.Name(), name); err != nil { // never over a file
		return false, err
	}
	return true, syncDir(dir)
}

// sameContent reports whether two files hold the same bytes.
func sameContent(a, b string) bool {
	f, err := os.Open(a)
	if err != nil {
		return false
	}
	defer f.Close()
	g, err := os.Open(b)
	if err != nil {
		return false
	}
	defer g.Close()
	i, err := f.Stat()
	j, err1 := g.Stat()
	return errors.Join(err, err1) == nil && i.Size() == j.Size() && equalReaders(f, g)
}

func equalReaders(a, b io.Reader) bool {
	x, y := make([]byte, 1<<20), make([]byte, 1<<20)
	for {
		n, err := io.ReadFull(a, x)
		m, err1 := io.ReadFull(b, y)
		if n != m || !bytes.Equal(x[:n], y[:m]) {
			return false
		}
		if err != nil || err1 != nil {
			end := func(err error) bool { return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) }
			return end(err) && end(err1)
		}
	}
}

// lockOut takes the lock SQLite takes on the shared-memory file when a
// process is the first to open a database, so other openers wait until
// unlock. busy: another process has the database open. Without that file
// nothing can be told, and the database counts as not open.
func lockOut(path string) (unlock func(), busy bool) {
	shm, err := os.OpenFile(path+"-shm", os.O_RDWR|unix.O_NOFOLLOW, 0)
	if err != nil {
		return func() {}, false
	}
	lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: firstOpener, Len: 1}
	err = unix.FcntlFlock(shm.Fd(), unix.F_SETLK, &lock)
	return func() { shm.Close() }, errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES)
}

// heldHere reports that this process has the database or its shared-memory
// file open, so opening and closing them would drop its locks (#450).
func heldHere(path string) bool {
	open, err := descriptors()
	if err != nil {
		return false
	}
	return slices.ContainsFunc([]string{path, path + "-shm"}, func(p string) bool {
		id, err := lstatID(p)
		return err == nil && slices.ContainsFunc(open, func(d descriptor) bool { return d.id == id })
	})
}
