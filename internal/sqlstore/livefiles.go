package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// A database's files, as findings name them.
const (
	FileDatabase = "database"
	FileWAL      = "write-ahead log"
	FileSHM      = "shared-memory file"
)

// What happened to a file the server holds open.
const (
	ChangeDeleted  = "deleted"
	ChangeReplaced = "replaced"
	ChangeMoved    = "moved away"
	// ChangeUnchecked: the detection connection failed, or no longer holds
	// the file, so the server can't tell whether its saves are safe.
	ChangeUnchecked = "unchecked"
)

// Finding is one change to a live database's files (#451). Its fields are
// fixed words, never a path.
type Finding struct {
	File   string `json:"file"`
	Change string `json:"change"`
}

// ErrFilesChanged refuses work that reads a live database's files by path
// once they are no longer the files the server holds open.
var ErrFilesChanged = errors.New("the database's files are no longer the ones the server holds open")

// ConfirmDelay is how long a check waits before it looks again to confirm a
// finding. Tests shorten it.
var ConfirmDelay = time.Second

// betweenScans, for tests, runs between a check's two scans.
var betweenScans func()

type fileID struct{ dev, ino uint64 }

// watch is a database's detection: a connection of its own, held from
// arming to the close, and the identities of the three files it opened.
type watch struct {
	db    *sql.DB
	conn  *sql.Conn
	paths [3]string // database, -wal, -shm, with the folder's symlinks resolved
	ids   [3]fileID
	// armErr: arming failed, so nothing can be compared.
	armErr bool

	mu      sync.Mutex
	latched []Finding
	// foreign: Verify has seen another file at the database's path, which
	// another program may have opened with the server's WAL; from then the
	// shipper refuses until the close.
	foreign bool
}

var fileNames = [3]string{FileDatabase, FileWAL, FileSHM}

// Arm starts detection for a writable database: it opens one connection
// outside the pools, reads through it so SQLite holds the database, its
// WAL and its shared-memory file open for it, and records their identities.
// Call it once every open of the database in the process is done: closing
// the process's last connection deletes the WAL, and a later open makes a
// new one. While the connection is open, SQLite never deletes the WAL, so
// the identities hold until Close, which closes this connection last.
//
// The connection is opened read-write with query_only, as the reader pool's
// are, never mode=ro: SQLite copies a WAL into the database only when the
// last connection to close can write, and a deleted WAL's saves would be
// lost if a read-only connection closed last.
//
// A failure leaves the database armed with nothing to compare, which
// CheckFiles reports as a finding: a deletion between the last open and
// arming fails the read here. If the files couldn't be recorded, the
// detection connection is closed at once: opened by path, it may hold a new
// WAL made after a deletion, and closing last it would checkpoint that WAL
// instead of the deleted one the pools hold.
func (d *DB) Arm(ctx context.Context) error {
	if d.files != nil {
		return errors.New("database files already armed")
	}
	w := &watch{}
	d.files = w
	err := w.arm(ctx, d.Path)
	if err != nil {
		w.close()
		w.conn, w.db = nil, nil
	} else {
		d.armed.Store(w)
		err = d.warm(ctx)
	}
	if err != nil {
		w.armErr = true
	}
	return err
}

// warm opens every connection the pools allow, and reads through each so
// SQLite opens its WAL, while the files are the ones just recorded. The
// pools keep them while they stay usable, so normal running opens no WAL by
// path later: one opened after a WAL was deleted would make a new WAL at the
// path and read it by the deleted one's index, which SQLite refuses as a
// short read, failing saves until the stop. A connection a cancelled
// statement left broken is dropped, and the guard refuses its replacement
// once the files have changed.
func (d *DB) warm(ctx context.Context) error {
	conns := make([]*sql.Conn, 0, readerConns+1)
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	pools := []*sql.DB{d.Writer}
	for range readerConns {
		pools = append(pools, d.Reader)
	}
	for _, p := range pools {
		c, err := p.Conn(ctx)
		if err != nil {
			return err
		}
		conns = append(conns, c)
		var n int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&n); err != nil {
			return err
		}
	}
	return nil
}

func (w *watch) arm(ctx context.Context, path string) error {
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	base := filepath.Join(dir, filepath.Base(path))
	w.paths = [3]string{base, base + "-wal", base + "-shm"}
	if w.db, err = sql.Open("sqlite", dsn(path, true, busyTimeout, false)); err != nil {
		return err
	}
	w.db.SetMaxOpenConns(1)
	if w.conn, err = w.db.Conn(ctx); err != nil {
		return err
	}
	if err := w.read(ctx); err != nil {
		return err
	}
	open, err := descriptors()
	if err != nil {
		return err
	}
	for i, p := range w.paths {
		id, err := lstatID(p)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(open, func(o descriptor) bool { return o.id == id && o.links > 0 }) {
			return errors.New("no open descriptor holds " + fileNames[i])
		}
		w.ids[i] = id
	}
	// A file deleted or replaced before arming is still open under its old
	// name in the server's other connections.
	if fs := w.compare(open); len(fs) > 0 {
		return errors.New("a file changed before arming")
	}
	return nil
}

// read runs one statement on the detection connection, in autocommit, and
// reads it to the end: the connection holds no read transaction after it,
// so it never keeps the WAL from restarting (#446). The context's end
// doesn't interrupt it: an interrupted statement leaves the connection
// broken, and database/sql would close it, though Close relies on it to
// close last.
func (w *watch) read(ctx context.Context) error {
	var n int
	return w.conn.QueryRowContext(context.WithoutCancel(ctx), "SELECT count(*) FROM sqlite_schema").Scan(&n)
}

// atPaths reports whether the files at path and its -wal and -shm paths
// are still the ones arming recorded, by lstat alone. The guard passes the
// path as the pools open it, symlinked folders unresolved, so it looks
// where a new connection would open.
func (w *watch) atPaths(path string) bool {
	for i, p := range [3]string{path, path + "-wal", path + "-shm"} {
		if id, err := lstatID(p); err != nil || id != w.ids[i] {
			return false
		}
	}
	return true
}

// CheckFiles compares the files the server holds open with the files at
// their paths, confirms anything it finds by looking again ConfirmDelay
// later, and returns every finding confirmed since arming. Findings latch:
// they stay until the database closes, whatever the paths show later. An
// unarmed database returns nothing.
//
// It opens no file but the descriptor folder: it reads that folder's names,
// calls fstat and F_GETPATH (macOS) or readlink (Linux) on descriptors by
// number, and lstat on the paths. Opening a database or -shm file, even
// /dev/fd/N, and closing it would drop every POSIX lock the process holds on
// it (#450).
func (d *DB) CheckFiles(ctx context.Context) []Finding {
	w := d.files
	if w == nil {
		return nil
	}
	first, failed := w.scan(ctx)
	if len(first) > 0 && !w.armErr && !failed {
		select {
		case <-ctx.Done():
			return w.findings()
		case <-time.After(ConfirmDelay):
		}
		if betweenScans != nil {
			betweenScans()
		}
		// Confirmed by file, not by kind: a deleted WAL that another
		// connection replaces between the scans is still the same fault.
		var second []Finding
		second, failed = w.scan(ctx)
		first = slices.DeleteFunc(first, func(f Finding) bool {
			return !slices.ContainsFunc(second, func(g Finding) bool { return g.File == f.File })
		})
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if failed {
		// A read or a listing that failed (descriptors run out, say) fails
		// this check without latching: it may pass, and a latched finding
		// stops the backup until a restart.
		return append(slices.Clone(w.latched), Finding{FileDatabase, ChangeUnchecked})
	}
	// One finding per file, the first confirmed, except that another file
	// at the database's path, seen by this check or by Verify, makes the
	// database's finding "replaced": the backup has stopped then, and the
	// advice differs from a deletion's or a move's.
	if w.foreignAtPath() {
		w.foreign = true
	}
	if w.foreign {
		first = append(first, Finding{FileDatabase, ChangeReplaced})
	}
	for _, f := range first {
		i := slices.IndexFunc(w.latched, func(l Finding) bool { return l.File == f.File })
		switch {
		case i < 0:
			w.latched = append(w.latched, f)
		case f.File == FileDatabase && f.Change == ChangeReplaced && w.latched[i].Change != ChangeUnchecked:
			w.latched[i] = f
		}
	}
	return slices.Clone(w.latched)
}

// foreignAtPath reports another file at the database's path, which another
// program could pair with the server's WAL.
func (w *watch) foreignAtPath() bool {
	if w.armErr {
		return false
	}
	id, err := lstatID(w.paths[0])
	return err == nil && id != w.ids[0]
}

// FileFindings returns the findings CheckFiles has latched, without
// checking.
func (d *DB) FileFindings() []Finding {
	if d.files == nil {
		return nil
	}
	return d.files.findings()
}

func (w *watch) findings() []Finding {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.latched)
}

// scan compares once. failed reports a read or listing that failed, which
// says nothing about the files.
func (w *watch) scan(ctx context.Context) (found []Finding, failed bool) {
	if w.armErr {
		return []Finding{{FileDatabase, ChangeUnchecked}}, false
	}
	if err := w.read(ctx); err != nil {
		return nil, ctx.Err() == nil // a stop is neither
	}
	open, err := descriptors()
	if err != nil {
		return nil, true
	}
	return w.compare(open), false
}

// compare applies the rules to each file: the recorded file unlinked is
// deleted (replaced, if another file is at its path now); still linked but
// not at its path, it moved away; and a descriptor still named for the path
// whose file was unlinked means it changed before the recording.
func (w *watch) compare(open []descriptor) []Finding {
	var out []Finding
	for i, p := range w.paths {
		now, err := lstatID(p)
		exists := err == nil
		change := ""
		rec := slices.IndexFunc(open, func(o descriptor) bool { return o.id == w.ids[i] })
		switch {
		case rec < 0:
			change = ChangeUnchecked
		case open[rec].links == 0 && exists:
			change = ChangeReplaced
		case open[rec].links == 0:
			change = ChangeDeleted
		case !exists || now != w.ids[i]:
			change = ChangeMoved
		}
		if change == "" && slices.ContainsFunc(open, func(o descriptor) bool { return o.path == p && o.links == 0 }) {
			change = ChangeDeleted
			if exists {
				change = ChangeReplaced
			}
		}
		if change != "" {
			out = append(out, Finding{fileNames[i], change})
		}
	}
	return out
}

// Verify reports ErrFilesChanged when the shipper could read frames that
// aren't the server's: a WAL or shared-memory file finding is latched, the
// check can't tell (arming failed, or an unchecked finding), the files at
// the -wal or -shm path aren't the ones recorded at arming, wal (a
// descriptor of the -wal file the caller opened) isn't the recorded WAL, or
// another file is at the database's path, now or when this or the check
// last looked. A file put there and gone again between two looks isn't
// seen; the looks are at every poll and every minute's check.
//
// A database file deleted or moved away passes: nothing is at its path for
// another program to pair with the server's WAL (the server's own
// connections are mode=rw and never create one), so the shipper's seals
// read only the server's frames, and the backup keeps the saves the server
// goes on making into the file it holds, then their only other copy. A file
// put at the path is different: SQLite pairs whatever database file is at
// the path with the -wal and -shm there, so another program that opens and
// writes it writes into the server's WAL, and those frames would be sealed.
// Seeing one refuses until the close, as frames may have come in meanwhile.
//
// It needs no confirmation: the backup shipper calls it under the write
// lock before it reads the WAL by path, and a refused poll is retried by
// the next one. An unarmed database passes.
func (d *DB) Verify(wal *os.File) error {
	if _, stopped := d.verify(wal); stopped {
		return ErrFilesChanged
	}
	return nil
}

// verify is Verify, also naming the file that stops the backup: FileWAL,
// FileSHM or FileDatabase (replaced), or "" when the check can't tell.
func (d *DB) verify(wal *os.File) (file string, stopped bool) {
	w := d.files
	if w == nil {
		return "", false
	}
	if w.armErr {
		return "", true
	}
	found := w.findings()
	if i := slices.IndexFunc(found, stopsBackup); i >= 0 {
		if found[i].Change != ChangeUnchecked {
			return found[i].File, true
		}
		return "", true
	}
	for i, p := range w.paths[1:] {
		if id, err := lstatID(p); err != nil || id != w.ids[i+1] {
			return fileNames[i+1], true
		}
	}
	w.mu.Lock()
	if w.foreignAtPath() {
		w.foreign = true
	}
	foreign := w.foreign
	w.mu.Unlock()
	if foreign {
		return FileDatabase, true
	}
	if wal != nil {
		var st unix.Stat_t
		if err := unix.Fstat(int(wal.Fd()), &st); err != nil || statID(&st) != w.ids[1] {
			return FileWAL, true
		}
	}
	return "", false
}

// stopsBackup reports a finding that makes Verify refuse: anything but a
// database file deleted or moved away.
func stopsBackup(f Finding) bool {
	return f.File != FileDatabase || f.Change != ChangeDeleted && f.Change != ChangeMoved
}

// StopsBackup reports whether the backup shipper refuses this database now
// (Verify, given no WAL), and which file stops it: FileWAL, FileSHM,
// FileDatabase (another file at its path), or "" when the server can't
// check its files.
func (d *DB) StopsBackup() (file string, stopped bool) { return d.verify(nil) }

// DatabaseStamp is the size and modification time of the database file the
// server holds open, read with fstat on the detection connection's
// descriptor, so it holds once the path no longer names that file. An
// unarmed database reads the path; an armed one whose descriptor isn't
// found is an error, never another file's stamp. Like the check, it opens
// nothing but the descriptor folder.
func (d *DB) DatabaseStamp() (size, modTime int64, err error) {
	if w := d.files; w != nil {
		if w.armErr {
			return 0, 0, ErrFilesChanged
		}
		st, ok := heldStat(w.ids[0])
		if !ok {
			return 0, 0, ErrFilesChanged
		}
		return st.Size, st.Mtim.Nano(), nil
	}
	var st unix.Stat_t
	if err := unix.Stat(d.Path, &st); err != nil {
		return 0, 0, &os.PathError{Op: "stat", Path: d.Path, Err: err}
	}
	return st.Size, st.Mtim.Nano(), nil
}

// heldStat finds an open descriptor of the file id and returns its fstat.
func heldStat(id fileID) (unix.Stat_t, bool) {
	dir, err := os.Open(fdDir)
	if err != nil {
		return unix.Stat_t{}, false
	}
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return unix.Stat_t{}, false
	}
	for _, name := range names {
		fd, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		var st unix.Stat_t
		if unix.Fstat(fd, &st) == nil && statID(&st) == id {
			return st, true
		}
	}
	return unix.Stat_t{}, false
}

func (w *watch) close() error {
	var errs []error
	if w.conn != nil {
		errs = append(errs, w.conn.Close())
	}
	if w.db != nil {
		errs = append(errs, w.db.Close())
	}
	return errors.Join(errs...)
}

type descriptor struct {
	id    fileID
	links uint64
	path  string // as the system names it, without Linux's " (deleted)"
}

// descriptors lists the process's open descriptors by number from the
// descriptor folder, which opens only that directory, and identifies each
// with fstat and its path. A descriptor whose fstat differs before and
// after the path lookup was closed and reused meanwhile, and is skipped.
func descriptors() ([]descriptor, error) {
	// Names only: os.ReadDir would stat each entry, which on macOS fails
	// for the listing's own descriptor.
	dir, err := os.Open(fdDir)
	if err != nil {
		return nil, err
	}
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return nil, err
	}
	var out []descriptor
	for _, name := range names {
		fd, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		var before, after unix.Stat_t
		if unix.Fstat(fd, &before) != nil {
			continue
		}
		path := fdPath(fd)
		if unix.Fstat(fd, &after) != nil || statID(&before) != statID(&after) || before.Nlink != after.Nlink {
			continue
		}
		out = append(out, descriptor{statID(&after), uint64(after.Nlink), strings.TrimSuffix(path, " (deleted)")})
	}
	return out, nil
}

func lstatID(path string) (fileID, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return fileID{}, err
	}
	return statID(&st), nil
}

func statID(st *unix.Stat_t) fileID { return fileID{uint64(st.Dev), uint64(st.Ino)} }
