package sqlstore

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// A command that only reports opens a database without changing it (#514).
// SQLite pairs a -wal with whatever database file is at the path, so on a
// stopped server the command first checks whether a leftover -wal is that
// file's own. It refuses when it isn't, and warns when nothing can tell.

// Report says how a reporting command names a database and what more it
// knows of it.
type Report struct {
	// Name is the database in messages: "server.db".
	Name string
	// Record is the server's record of which files belong together
	// (NewLeftover), "" for a command given only a path.
	Record string
	// Kept reports whether pair, the file read with its -wal, still holds
	// what alone, the file by itself, shows was saved. nil for a kind whose
	// contents can't show that.
	Kept func(ctx context.Context, alone, pair *sql.Conn) (bool, error)
}

// logState is what the check found out about a -wal.
type logState int

const (
	logNone      logState = iota // no -wal with content
	logServed                    // a running server has the database open
	logOwn                       // the server's record names both files
	logUndecided                 // it passes, and nothing says whose it is
	logCutShort                  // its end can't be read
	logBroken                    // some of what it holds can't be reached
	logDamaged                   // the file fails its checks with and without it
	logChanging                  // the files kept changing during the check
	logForeign                   // it isn't this file's
	logReplaced                  // the file was replaced since the server ran
)

// Log is what a report knows about the -wal it read.
type Log struct {
	name   string
	signet bool // Kept could show more
	state  logState
	at     pairStamp
}

// Leftover reports that a stopped server's -wal with content was read.
func (l Log) Leftover() bool { return l.state > logServed }

const seeDocs = ` "Before a start: whose write-ahead log is it" in docs/server.md`

// Warnings are a command's, one for each database it can't be sure of.
type Warnings []string

// Add adds what l says, if anything. A nil w drops it.
func (w *Warnings) Add(l Log) { w.Say(l.Warning()) }

// Say adds a text unless it is empty.
func (w *Warnings) Say(text string) {
	if w != nil && text != "" {
		*w = append(*w, text)
	}
}

// StaleIndex is the warning for a search index that no longer matches the
// records, which only a server's start may rebuild.
func (l Log) StaleIndex() string {
	text := "The search index of " + l.name + " is out of date, so this result may lack records. "
	if l.Warning() != "" {
		return text + "Don't start the server until the warning about its write-ahead log is settled."
	}
	return text + "Start the server, which rebuilds it."
}

// Warning is what to tell someone beside the result, or "".
func (l Log) Warning() string { return l.undecided(false) }

// undecided is the warning, or what a refusal of an older schema says in its
// place: there is no result, and a start is what comes next once the log is
// settled.
func (l Log) undecided(older bool) string {
	result, upgrade := " This result includes what the log holds.", ""
	if older {
		result, upgrade = "", " on this version, which upgrades "+l.name+" and keeps a copy first"
	}
	switch l.state {
	case logUndecided:
		rely, otherwise := " don't rely on this result, and", "there is nothing to do."
		if older {
			rely, otherwise = "", "start the server"+upgrade+"."
		}
		return "Can't tell whether the write-ahead log beside " + l.name + " belongs to it." + result + " If " + l.name +
			" was replaced or restored since the server last ran," + rely + " don't start the server or move the log. " +
			"A service manager can start it by itself: stop the service first, and see" + seeDocs + ". Otherwise " + otherwise
	case logCutShort:
		if result != "" {
			result = " This result includes the saves before that point; any later ones would be missing."
		}
		return "The end of the write-ahead log beside " + l.name + " can't be read. A crash in the middle of a save can leave it so with nothing lost, and so can damage." + result +
			" Before you start the server, stop its service, so that nothing starts it by itself, and copy " + l.name + " and its -wal somewhere safe. " +
			"Then start it with the log in place" + upgrade + ". Only if " + l.name + " was replaced or restored since the server last ran, don't start it: see" + seeDocs + "."
	case logBroken:
		result = " This result lacks any saves from there on. They"
		if older {
			result = " Any saves from there on"
		}
		return "The write-ahead log beside " + l.name + " is damaged, and what it holds from the damage on can't be read." + result +
			" may be nowhere else, and a start can overwrite them: leave the log where it is, and don't start the server yet. " +
			"A service manager can start it by itself: stop the service first, and see" + seeDocs + "."
	case logDamaged:
		return l.name + " fails its checks with and without the write-ahead log beside it, so " + l.name + " itself is damaged, and they can't show whether the log is its own." + result +
			" The log may hold saves that are nowhere else: leave it where it is, and don't start the server yet. " +
			"A service manager can start it by itself: stop the service first, and see" + seeDocs + "."
	case logChanging:
		return l.name + " kept changing while this command checked its write-ahead log, so it can't tell whether the log belongs to it." + result + " Run the command again."
	}
	return ""
}

// ErrLogRefused is a report's refusal beside a -wal that isn't the
// database's own, or beside a replaced database.
var ErrLogRefused = errors.New("the write-ahead log doesn't belong to the database")

// ReportError is a report's refusal in full: what is wrong with a database,
// named as Report.Name does, and what to do. A command shows it as it is,
// where it hides other errors of an open.
type ReportError struct {
	text  string
	cause error
}

func (e *ReportError) Error() string { return e.text }
func (e *ReportError) Unwrap() error { return e.cause }

func (l Log) refusal() error {
	switch l.state {
	case logForeign:
		return &ReportError{"The write-ahead log beside " + l.name + " isn't its own, or one of them is damaged, so nothing was reported. Neither file was changed. " +
			"If " + l.name + " was never replaced or restored, the log is its own and may hold saves that are nowhere else: don't move it. " +
			"If it was, a start would write another file's log into " + l.name + ". Don't start the server yet. " +
			"A service manager can start it by itself: stop the service first, and see" + seeDocs + ".", ErrLogRefused}
	case logReplaced:
		fits := "what is in it fits the write-ahead log beside it"
		if !l.signet {
			fits = "nothing shows whether it goes with the write-ahead log beside it"
		}
		return &ReportError{l.name + " was replaced since the server last ran, and " + fits + ". It may be a copy of the same file, so the log may hold saves that are nowhere else. " +
			"Nothing was reported or changed. Leave the log where it is and don't start the server yet. " +
			"A service manager can start it by itself: stop the service first, and see" + seeDocs + ".", ErrLogRefused}
	}
	return nil
}

const (
	reportTries = 3
	// reportWait is how long an open that fails is tried again: a server
	// starting or stopping can cause one.
	reportWait = time.Second
)

// duringReport, for tests, runs at named points of a report's open.
var duringReport func(point, path string)

func reportPoint(point, path string) {
	if duringReport != nil {
		duringReport(point, path)
	}
}

// OpenReport opens a database of kind k to report from it. It never changes
// the database file or a -wal with content; SQLite may create an empty -wal
// and a -shm, or change the -shm. It refuses a -wal that isn't the file's
// own (ErrLogRefused) and an older schema (ErrOlderSchema).
//
// A command opens each database once. While this process has one open, a
// second OpenReport of it takes it for served, as a lookup would drop the
// process's locks: it checks nothing and warns of nothing.
func OpenReport(ctx context.Context, path string, k Kind, r Report) (*DB, Log, error) {
	deadline := time.Now().Add(reportWait)
	for try := 1; ; {
		d, l, err := openReport(ctx, path, k, r)
		switch {
		case err == nil && l.state != logServed && l.state != logChanging && stampPair(path) != l.at:
			// The files changed after the check, so what was opened may not
			// be what was checked. A server that started is found next time.
			if try++; try <= reportTries {
				d.Close()
				continue
			}
			if l.at.logged() || stampPair(path).logged() {
				l.state = logChanging
			}
		case err != nil && isEnvironment(err) && ctx.Err() == nil:
			if time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			if denied(path) {
				err = &ReportError{r.Name + " or its -wal can't be read: this account has no permission. Nothing was changed.", err}
			} else if cannotCreate(err) {
				err = &ReportError{r.Name + " can't be read: SQLite needs to create a file beside it and couldn't. Nothing was changed. " +
					"Check that the folder is writable and the disk isn't full, or run this on a copy of " + r.Name + " and its -wal in another folder.", err}
			}
		}
		return d, l, err
	}
}

func openReport(ctx context.Context, path string, k Kind, r Report) (*DB, Log, error) {
	l, err := checkLog(ctx, path, k, r)
	if err == nil {
		err = l.refusal()
	}
	if err != nil {
		return nil, l, err
	}
	reportPoint("checked", path)
	d, err := OpenReadOnly(ctx, path, k)
	return d, l, l.olderSchema(err)
}

// olderSchema words the refusal of an older schema for a report, and leaves
// any other error as it is.
func (l Log) olderSchema(err error) error {
	var old schemaError
	if !errors.As(err, &old) || !errors.Is(err, ErrOlderSchema) {
		return err
	}
	text := fmt.Sprintf("%s has schema %d and this version reads %d. This command only reports, so it changed nothing. ", l.name, old.have, old.want)
	if w := l.undecided(true); w != "" {
		text += w
	} else {
		text += "Start the server on this version: it upgrades " + l.name + " and keeps a copy first."
	}
	return &ReportError{text, err}
}

// ReportOlderSchema words an older schema's refusal as a report's for a
// command that opened name by another way.
func ReportOlderSchema(name string, err error) error { return Log{name: name}.olderSchema(err) }

// checkLog finds out whose the -wal beside the database at path is. A
// running server's is its own.
func checkLog(ctx context.Context, path string, k Kind, r Report) (Log, error) {
	l := Log{name: r.Name, signet: r.Kept != nil}
	for try := 1; ; try++ {
		l.at = stampPair(path)
		if !l.at.logged() {
			l.state = logNone
			return l, regularFile(path)
		}
		if serverHas(path) {
			l.state = logServed
			return l, nil
		}
		var err error
		l.state, err = judge(ctx, path, k, r)
		if err != nil {
			return l, err
		}
		if stampPair(path) == l.at {
			return l, nil
		}
		if try == reportTries {
			l.state = logChanging
			return l, nil
		}
	}
}

// judge compares the file read alone with the file read with its -wal, in
// that order: a server that saves meanwhile can then only add to the pair.
func judge(ctx context.Context, path string, k Kind, r Report) (logState, error) {
	if err := regularFile(path); errors.Is(err, ErrNotDatabase) {
		return logForeign, nil // empty: SQLite would delete the -wal
	} else if err != nil {
		return 0, err
	}
	alone, err := inspect(ctx, path, "&immutable=1")
	if err != nil {
		return 0, err
	}
	defer alone.close()
	reportPoint("alone", path)
	pair, err := inspect(ctx, path, "")
	if err != nil {
		return 0, err
	}
	defer pair.close()
	kept := !(alone.sound && alone.app != k.ApplicationID && pair.app == k.ApplicationID)
	unsure := false // nothing shows a match, and nothing shows a mismatch
	if kept && r.Kept != nil {
		ok, err := false, error(nil)
		if alone.conn != nil && pair.conn != nil {
			ok, err = r.Kept(ctx, alone.conn, pair.conn)
		}
		if err != nil && (isEnvironment(err) || alone.sound && pair.sound) {
			return 0, err
		}
		if !alone.sound && pair.sound {
			// A checkpoint that a kill stopped part way leaves such a file,
			// whole only with its log. What it shows alone proves nothing.
			unsure = !ok
		} else {
			kept = ok || err != nil // refused or undecided below in any case
		}
	}
	rec := readLeftRecord(r.Record)
	file, _ := fileNumber(path)
	wal, _ := fileNumber(path + "-wal")
	replaced := rec != nil && file.isNot(rec.Database) && wal.is(rec.WAL)
	switch {
	case alone.sound && !pair.sound || !kept:
		return logForeign, nil
	case replaced && !pair.sound && r.Kept != nil:
		return logForeign, nil
	case replaced:
		return logReplaced, nil
	case !pair.sound:
		return logDamaged, nil
	}
	switch end := readLog(path + "-wal"); {
	case end == endBroken:
		return logBroken, nil
	case end == endCut:
		return logCutShort, nil
	case !unsure && rec != nil && file.is(rec.Database) && wal.is(rec.WAL):
		return logOwn, nil
	}
	return logUndecided, nil
}

// inspected is a database opened read-only and what SQLite's checks say.
type inspected struct {
	db    *sql.DB
	conn  *sql.Conn // nil when it can't be opened at all
	app   int32
	sound bool // it passes the integrity and foreign-key checks
}

func (i inspected) close() {
	if i.conn != nil {
		i.conn.Close()
	}
	i.db.Close()
}

// inspect returns an error only for one that says nothing about the data.
func inspect(ctx context.Context, path, mode string) (i inspected, err error) {
	i.db, err = sql.Open("sqlite", readOnlyDSN(path)+mode)
	if err != nil {
		return i, err
	}
	defer func() {
		if err != nil {
			i.close()
		}
	}()
	data := func(err error) error {
		if err == nil || isEnvironment(err) || ctx.Err() != nil {
			return err
		}
		return nil
	}
	conn, err := i.db.Conn(ctx)
	if err != nil {
		return i, data(err)
	}
	i.conn = conn
	var said string
	if err := errors.Join(conn.QueryRowContext(ctx, "PRAGMA application_id").Scan(&i.app),
		conn.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&said)); err != nil || said != "ok" {
		return i, data(err)
	}
	rows, err := conn.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return i, data(err)
	}
	broken := rows.Next()
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return i, data(err)
	}
	i.sound = !broken
	return i, nil
}

func readOnlyDSN(path string) string {
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "busy_timeout("+strconv.Itoa(int(busyTimeout/time.Millisecond))+")")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "query_only(1)")
	return "file:" + (&url.URL{Path: path}).EscapedPath() + "?" + q.Encode()
}

// isEnvironment reports an error that says nothing about the data: SQLite
// couldn't open, create, lock or read a file, or was stopped. A short read
// is the file's own fault.
func isEnvironment(err error) bool {
	var se *sqlite.Error
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if !errors.As(err, &se) || se.Code() == sqlite3.SQLITE_IOERR_SHORT_READ {
		return false
	}
	switch se.Code() & 0xff {
	case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED, sqlite3.SQLITE_PROTOCOL, sqlite3.SQLITE_NOMEM, sqlite3.SQLITE_INTERRUPT:
		return true
	}
	return cannotCreate(err)
}

// denied asks without opening either file, which would drop this process's
// locks on them (#450).
func denied(path string) bool {
	return errors.Is(unix.Access(path, unix.R_OK), unix.EACCES) || errors.Is(unix.Access(path+"-wal", unix.R_OK), unix.EACCES)
}

func cannotCreate(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) || se.Code() == sqlite3.SQLITE_IOERR_SHORT_READ {
		return false
	}
	switch se.Code() & 0xff {
	case sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_READONLY, sqlite3.SQLITE_FULL, sqlite3.SQLITE_IOERR:
		return true
	}
	return false
}

// pairStamp tells whether a database file or its -wal changed. A -wal
// without content counts as none: a reader may create or remove one. The
// change time isn't used: opened by root, SQLite sets a -wal's owner again,
// which moves it. The -wal's header is, as each reuse from its start changes
// the header even when the size and the clock's tick are the same.
type pairStamp struct{ file, wal fileStamp }

type fileStamp struct {
	id    fileID
	size  int64
	mtime unix.Timespec
	head  [walHeader]byte // the -wal's
}

func (s pairStamp) logged() bool { return s.wal != fileStamp{} }

func stampPair(path string) (s pairStamp) {
	stamp := func(name string) (f fileStamp) {
		var st unix.Stat_t
		if unix.Lstat(name, &st) == nil {
			f = fileStamp{id: statID(&st), size: st.Size, mtime: st.Mtim}
		}
		return f
	}
	s.file, s.wal = stamp(path), stamp(path+"-wal")
	if s.wal.size <= walHeader {
		s.wal = fileStamp{}
	} else if f, err := os.Open(path + "-wal"); err == nil { // SQLite takes no lock on it (#450)
		_, _ = io.ReadFull(f, s.wal.head[:])
		f.Close()
	}
	return s
}

// How much of a -wal SQLite reads. It takes frames until one it can't use,
// ignores the rest without a word, and ignores the whole log when the header
// is damaged.
type logEnd int

const (
	endWhole logEnd = iota
	// endCut: it ends in frames of a save that was never finished, as a crash
	// or a rollback of a large save leaves them.
	endCut
	// endBroken: something the log holds can't be reached: the header is
	// damaged, or a save's last frame is or follows one SQLite can't use.
	// A kill can leave the first with nothing lost: SQLite writes a frame's
	// header before its page, here over an earlier run's.
	endBroken
)

// readLog finds which. Each reuse of a -wal from its start adds one to the
// first half of its salts and draws the second again, so frames of an earlier
// run, which are no damage, practically never share just one with the header.
func readLog(wal string) logEnd {
	f, err := os.Open(wal)
	if err != nil {
		return endWhole // gone meanwhile, which the stamps show
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	header := make([]byte, walHeader)
	if _, err := io.ReadFull(r, header); err != nil {
		return endBroken
	}
	var order binary.ByteOrder = binary.LittleEndian
	magic := binary.BigEndian.Uint32(header)
	if magic&1 == 1 {
		order = binary.BigEndian
	}
	var a, b uint32
	sum := func(data []byte) {
		for i := 0; i+8 <= len(data); i += 8 {
			a += order.Uint32(data[i:]) + b
			b += order.Uint32(data[i+4:]) + a
		}
	}
	summed := func(at []byte) bool { return a == binary.BigEndian.Uint32(at) && b == binary.BigEndian.Uint32(at[4:]) }
	sum(header[:24])
	page := binary.BigEndian.Uint32(header[8:])
	if magic&^1 != 0x377f0682 || page < 512 || page > 65536 || !summed(header[24:]) {
		return endBroken
	}
	frame := make([]byte, 24+page)
	end := endWhole // of the frames read so far
	reading := true // SQLite would still read the next one
	for {
		n, err := io.ReadFull(r, frame)
		if n == 0 {
			return end
		}
		if n < 16 {
			return max(end, endCut) // too short to say whose it is
		}
		first, second := string(frame[8:12]) == string(header[16:20]), string(frame[12:16]) == string(header[20:24])
		switch {
		case first != second:
			return endBroken
		case !first:
			reading = false // an earlier run's
		case !reading && binary.BigEndian.Uint32(frame[4:]) != 0:
			return endBroken // a save's last frame: it was finished
		case !reading:
			end = endCut // of a save that wasn't
		case err != nil:
			return endCut
		default:
			sum(frame[:8])
			sum(frame[24:])
			last := binary.BigEndian.Uint32(frame[4:]) != 0 // of a save
			if !summed(frame[16:24]) {
				if last {
					return endBroken // the save may have been finished
				}
				end, reading = endCut, false
			} else if !last {
				end = endCut
			} else {
				end = endWhole
			}
		}
		if err != nil {
			return end
		}
	}
}

// serverHas reports whether a running Mandalore server has the database
// open. Every connection holds SQLite's lock on the -shm, another reporting
// command's too, so the server is looked for among all its holders. What
// can't be found out counts as no server, so the -wal is checked.
//
// The lookup can open and close the -shm, which drops this process's own
// locks on it (#450), so it isn't made for a database this process has open.
func serverHas(path string) bool {
	if heldHere(path) {
		return true
	}
	return serverHolds(path)
}

// firstOpener is the byte of the -shm every connection keeps a shared lock
// on: UNIX_SHM_DMS in SQLite's os_unix.c.
const firstOpener = 128

// serves reports a process started as `NAME serve`. Tests replace
// argumentsOf.
func serves(pid int) bool {
	args, err := argumentsOf(pid)
	return err == nil && len(args) > 1 && args[1] == "serve"
}

var argumentsOf = processArguments
