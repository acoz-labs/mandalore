package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	// ChangeNotChecked: arming hasn't succeeded, so the descriptor check
	// can't run (#459). Nothing is known to be wrong; the guard still
	// compares the files with what the pools' connections opened. It never
	// latches: an attempt that arms clears it.
	ChangeNotChecked = "couldn't be checked"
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

// FilesChangedError is the guard's refusal, naming what changed. Its text
// holds only fixed words, never a path. It matches ErrFilesChanged, and
// Cause, when set, is SQLite's error from an open that failed while a file
// changed (#465): reachable through errors.Is and errors.As, never in the
// text, as SQLite's message may name a path.
type FilesChangedError struct {
	Findings []Finding
	Cause    error
}

func (e *FilesChangedError) Error() string {
	if len(e.Findings) == 0 {
		return ErrFilesChanged.Error()
	}
	return ErrFilesChanged.Error() + ": " + Describe(e.Findings)
}

func (e *FilesChangedError) Unwrap() []error {
	if e.Cause == nil {
		return []error{ErrFilesChanged}
	}
	return []error{ErrFilesChanged, e.Cause}
}

// Describe names findings in words: "its write-ahead log was deleted".
func Describe(fs []Finding) string {
	parts := make([]string, 0, len(fs))
	for _, f := range fs {
		parts = append(parts, "its "+f.File+" was "+f.Change)
	}
	return strings.Join(parts, ", and ")
}

// changedError is the guard's refusal with the latched findings and cause.
func (d *DB) changedError(cause error) error {
	return &FilesChangedError{Findings: d.changedFindings(), Cause: cause}
}

// ErrWarmUp: arming succeeded but not every pool connection could be opened
// at once. The database is armed; the guard checks every later open.
var ErrWarmUp = errors.New("database files armed, but the pools couldn't open every connection")

// errChangedBeforeArming: arming's descriptor comparison found a file
// changed; its findings name which.
type errChangedBeforeArming struct{ found []Finding }

func (e errChangedBeforeArming) Error() string { return "a file changed before arming" }

// ConfirmDelay is how long a check waits before it looks again to confirm a
// finding. Tests shorten it.
var ConfirmDelay = time.Second

// betweenScans, for tests, runs between a check's two scans.
var betweenScans func()

// beforeDetection, for tests, runs in an arming attempt after the
// comparison passed and before the detection connection opens.
var beforeDetection func()

// retryEvery is the least time between arming attempts a pool connection's
// open makes. Tests shorten it.
var retryEvery = time.Second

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
// Before opening it, arming compares the files at the paths with what the
// pools' connections opened (#459): a change found there latches, and the
// detection connection never opens (opened by path, it would make a new WAL
// in place of a deleted one). An arming that fails otherwise ("couldn't
// check": descriptors run out, a filesystem the listing doesn't work on)
// closes its connection at once, so it never holds a new WAL and closes
// last, and is tried again at the pools' next new connection and by each
// CheckFiles. The returned error matches ErrFilesChanged for a change and
// ErrWarmUp when only the warm-up failed; any other means couldn't check.
func (d *DB) Arm(ctx context.Context) error {
	if d.files.Load() != nil {
		return errors.New("database files already armed")
	}
	d.armMu.Lock()
	err := d.attempt(ctx)
	d.armMu.Unlock()
	if err != nil {
		return err
	}
	// Outside the lock: warm-up's connections open through the guard.
	if err := d.warm(ctx); err != nil {
		return fmt.Errorf("%w: %v", ErrWarmUp, err)
	}
	return nil
}

// attempt is one arming attempt; the caller holds armMu. It takes the
// guard's lock, so the detection connection opens and closes serialised
// with the pools' connections: an unserialised last close of it would look
// like a change to an overlapping open.
func (d *DB) attempt(ctx context.Context) error {
	d.lastTry = time.Now()
	c := d.conns
	c.mu.Lock()
	defer c.mu.Unlock()
	if d.files.Load() == nil {
		d.files.Store(&watch{armErr: true})
	}
	if c.closing {
		return ErrClosed
	}
	c.latch(c.compare(d.Path, statPaths(d.Path)))
	if c.changed != nil {
		return &FilesChangedError{Findings: slices.Clone(c.changed)}
	}
	if beforeDetection != nil {
		beforeDetection()
	}
	w := &watch{}
	err := w.arm(ctx, d.Path)
	if err == nil {
		armed := pathIDs{ids: w.ids, ok: [3]bool{true, true, true}}
		for l := range c.live {
			if c.compare(d.Path, armed) != nil || slices.ContainsFunc([]int{0, 1, 2}, func(i int) bool { return l.ids.ok[i] && l.ids.ids[i] != w.ids[i] }) {
				err = errChangedBeforeArming{c.compare(d.Path, statPaths(d.Path))}
				break
			}
		}
	}
	if err != nil {
		w.close()
		var before errChangedBeforeArming
		switch {
		case shortRead(err):
			c.latch([]Finding{{FileWAL, ChangeReplaced}})
		case errors.As(err, &before):
			c.latch(before.found)
		}
		if c.changed != nil {
			return &FilesChangedError{Findings: slices.Clone(c.changed)}
		}
		return err
	}
	c.armed = &pathIDs{ids: w.ids, ok: [3]bool{true, true, true}}
	d.files.Store(w)
	return nil
}

// Armed reports whether arming has succeeded: the descriptor check runs and
// the detection connection closes last.
func (d *DB) Armed() bool {
	w := d.files.Load()
	return w != nil && !w.armErr
}

// retryArm makes an arming attempt before a pool connection opens while the
// database couldn't be checked, at most once every retryEvery, and never waits
// for another attempt or for Close.
func (d *DB) retryArm(ctx context.Context) {
	if w := d.files.Load(); w == nil || !w.armErr {
		return
	}
	if !d.armMu.TryLock() {
		return
	}
	defer d.armMu.Unlock()
	if w := d.files.Load(); w.armErr && time.Since(d.lastTry) >= retryEvery {
		d.attempt(ctx)
	}
}

// shortRead reports SQLITE_IOERR_SHORT_READ: the WAL at the path isn't the
// one the shared index describes.
func shortRead(err error) bool {
	var e interface{ Code() int }
	return errors.As(err, &e) && e.Code() == 522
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

// setPaths records the three paths with the folder's symlinks resolved.
func (w *watch) setPaths(path string) error {
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	base := filepath.Join(dir, filepath.Base(path))
	w.paths = [3]string{base, base + "-wal", base + "-shm"}
	return nil
}

func (w *watch) arm(ctx context.Context, path string) error {
	err := w.setPaths(path)
	if err != nil {
		return err
	}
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
	fs, failed := w.compare(open)
	if failed {
		return errors.New("couldn't check the files at the paths")
	}
	if len(fs) > 0 {
		return errChangedBeforeArming{fs}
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
// they stay until the database closes, whatever the paths show later. A
// database not yet armed returns nothing.
//
// First it compares the files at the paths with what the pools' connections
// opened, which needs no descriptor listing, so it runs whether or not the
// database is armed and latches what it finds as the guard does (#459).
// While arming hasn't succeeded it tries again, and reports
// ChangeNotChecked if that fails and nothing has changed.
//
// It opens no file but the descriptor folder: it reads that folder's names,
// calls fstat and F_GETPATH (macOS) or readlink (Linux) on descriptors by
// number, and lstat on the paths. Opening a database or -shm file, even
// /dev/fd/N, and closing it would drop every POSIX lock the process holds on
// it (#450).
func (d *DB) CheckFiles(ctx context.Context) []Finding {
	w := d.files.Load()
	if w == nil {
		return nil
	}
	uncertain := false
	if w.armErr {
		// The attempt first compares the paths with every connection's
		// record, and arms only if nothing changed.
		d.armMu.Lock()
		if d.files.Load().armErr {
			d.attempt(ctx)
		}
		d.armMu.Unlock()
		w = d.files.Load()
	} else {
		uncertain = d.look()
	}
	changed := d.changedFindings()
	if w.armErr {
		if len(changed) > 0 {
			return changed
		}
		return []Finding{{FileDatabase, ChangeNotChecked}}
	}
	// The armed check's labels first: it names a file by the descriptor it
	// holds, and upgrades a deleted database file to replaced. A file the
	// guard's comparison couldn't check fails this check unlatched, as a
	// failed scan does.
	found := merge(d.checkArmed(ctx, w), changed)
	if uncertain {
		found = merge(found, []Finding{{FileDatabase, ChangeUnchecked}})
	}
	return found
}

// merge is a's findings, then b's for files a doesn't name.
func merge(a, b []Finding) []Finding {
	out := slices.Clone(a)
	for _, f := range b {
		if !slices.ContainsFunc(out, func(g Finding) bool { return g.File == f.File }) {
			out = append(out, f)
		}
	}
	return out
}

// checkArmed is the descriptor check of an armed database (#451).
func (d *DB) checkArmed(ctx context.Context, w *watch) []Finding {
	first, failed := w.scan(ctx)
	if len(first) > 0 {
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
		second, again := w.scan(ctx)
		failed = failed || again
		first = slices.DeleteFunc(first, func(f Finding) bool {
			return !slices.ContainsFunc(second, func(g Finding) bool { return g.File == f.File })
		})
	}
	w.mu.Lock()
	defer w.mu.Unlock()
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
	if failed {
		// A read, a listing or an lstat that failed (descriptors run out,
		// a permission error) fails this check without latching for what
		// it couldn't see: it may pass, and a latched finding stops the
		// backup until a restart. What it did see latches.
		return append(slices.Clone(w.latched), Finding{FileDatabase, ChangeUnchecked})
	}
	return slices.Clone(w.latched)
}

// foreignAtPath reports another file at the database's path, which another
// program could pair with the server's WAL.
func (w *watch) foreignAtPath() bool {
	id, err := lstatID(w.paths[0])
	return err == nil && id != w.ids[0]
}

// FileFindings returns the findings CheckFiles has latched, without
// checking, or ChangeNotChecked while arming hasn't succeeded and nothing
// has changed.
func (d *DB) FileFindings() []Finding {
	w := d.files.Load()
	if w == nil {
		return nil
	}
	fs := merge(w.findings(), d.changedFindings())
	if len(fs) == 0 && w.armErr {
		return []Finding{{FileDatabase, ChangeNotChecked}}
	}
	return fs
}

func (w *watch) findings() []Finding {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.latched)
}

// scan compares once. failed reports a read, listing or lstat that failed,
// which says nothing about the files it couldn't see.
func (w *watch) scan(ctx context.Context) (found []Finding, failed bool) {
	if err := w.read(ctx); err != nil {
		return nil, ctx.Err() == nil // a stop is neither
	}
	open, err := descriptors()
	if err != nil {
		return nil, true
	}
	return w.compare(open)
}

// compare applies the rules to each file: the recorded file unlinked is
// deleted (replaced, if another file is at its path now); still linked but
// not at its path, it moved away; and a descriptor still named for the path
// whose file was unlinked means it changed before the recording. A path
// lstat couldn't check is reported by failed, and gets a finding only when
// the descriptors alone show it: the recorded file unlinked, deleted, as
// another file at the path can't be told apart then (#469).
func (w *watch) compare(open []descriptor) (found []Finding, failed bool) {
	var out []Finding
	for i, p := range w.paths {
		now, exists, unknown := lstatKnown(p)
		rec := slices.IndexFunc(open, func(o descriptor) bool { return o.id == w.ids[i] })
		if unknown {
			failed = true
			if rec >= 0 && open[rec].links == 0 {
				out = append(out, Finding{fileNames[i], ChangeDeleted})
			}
			continue
		}
		change := ""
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
	return out, failed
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
// the next one. A database not yet armed passes; one whose arming failed
// refuses, as there is nothing to verify against.
func (d *DB) Verify(wal *os.File) error {
	if _, stopped := d.verify(wal); stopped {
		return ErrFilesChanged
	}
	return nil
}

// verify is Verify, also naming the file that stops the backup: FileWAL,
// FileSHM or FileDatabase (replaced), or "" when the check can't tell.
func (d *DB) verify(wal *os.File) (file string, stopped bool) {
	w := d.files.Load()
	if w == nil {
		return "", false
	}
	changed := d.changedFindings()
	if w.armErr {
		if i := slices.IndexFunc(changed, stopsBackup); i >= 0 {
			return changed[i].File, true
		}
		return "", true
	}
	found := merge(w.findings(), changed)
	if i := slices.IndexFunc(found, stopsBackup); i >= 0 {
		if found[i].Change != ChangeUnchecked {
			return found[i].File, true
		}
		return "", true
	}
	for i, p := range w.paths[1:] {
		switch id, present, unknown := lstatKnown(p); {
		case unknown:
			return "", true // can't check: refused, but nothing named (#469)
		case !present || id != w.ids[i+1]:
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
	if w := d.files.Load(); w != nil {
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
	if listingFails.Load() {
		return nil, errListingFails
	}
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
