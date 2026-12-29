package sqlstore

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A reportHolder is another process with the database open: the test binary
// started as `NAME serve` or as `NAME status`, which is all that tells a
// server from a command.
const holderEnv = "MANDALORE_REPORT_HOLDER"

func TestMain(m *testing.M) {
	if path := os.Getenv(holderEnv); path != "" {
		if err := holdOpen(path, os.Args[1]); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

var reportKind = kind(v1)

// holdOpen opens the database and does what each input line says.
func holdOpen(path, as string) error {
	in := bufio.NewScanner(os.Stdin)
	if as == "locks" { // whether another process holds SQLite's lock on the -shm
		f, err := os.OpenFile(path+"-shm", os.O_RDWR, 0)
		if err != nil {
			return err
		}
		l := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: firstOpener, Len: 1}
		if err := unix.FcntlFlock(f.Fd(), unix.F_GETLK, &l); err != nil {
			return err
		}
		fmt.Println(l.Type != unix.F_UNLCK)
		return nil
	}
	mode := "?mode=ro"
	if as == "serve" || as == "write" {
		mode = "?mode=rw&_pragma=wal_autocheckpoint(0)"
	}
	db, err := sql.Open("sqlite", "file:"+path+mode)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	var n int
	if err := db.QueryRow("SELECT count(*) FROM a").Scan(&n); err != nil {
		return err
	}
	fmt.Println("ready")
	for in.Scan() {
		if _, err := db.Exec(in.Text()); err != nil {
			return err
		}
		fmt.Println("done")
	}
	return db.Close()
}

type reportHolder struct {
	t   *testing.T
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Scanner
}

func hold(t *testing.T, path, as string) *reportHolder {
	t.Helper()
	h := &reportHolder{t: t, cmd: exec.Command(os.Args[0], as)}
	h.cmd.Env = append(os.Environ(), holderEnv+"="+path, "GORACE=atexit_sleep_ms=0")
	h.in, _ = h.cmd.StdinPipe()
	out, _ := h.cmd.StdoutPipe()
	h.out = bufio.NewScanner(out)
	if err := h.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.kill)
	h.want("ready")
	return h
}

func (h *reportHolder) want(line string) {
	h.t.Helper()
	if !h.out.Scan() || h.out.Text() != line {
		h.t.Fatalf("holder said %q, want %q", h.out.Text(), line)
	}
}

func (h *reportHolder) run(statement string) {
	h.t.Helper()
	fmt.Fprintln(h.in, statement)
	h.want("done")
}

func (h *reportHolder) kill() {
	if h.cmd.ProcessState == nil {
		_ = h.cmd.Process.Kill()
		_ = h.cmd.Wait()
	}
}

func (h *reportHolder) stop() {
	h.t.Helper()
	h.in.Close()
	if err := h.cmd.Wait(); err != nil {
		h.t.Fatal(err)
	}
}

// killed makes a database with rows 1 and 2 in the file and, from a killed
// server, rows 3 and 4 only in its -wal; and the record of that server.
func killed(t *testing.T) (path, record string) { return killedAfter(t, func(string) {}) }

// killedAfter is killed with something done to the file before that server ran.
func killedAfter(t *testing.T, before func(path string)) (path, record string) {
	t.Helper()
	d, path := create(t, reportKind)
	if _, err := d.Writer.Exec("INSERT INTO a VALUES (1), (2)"); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	before(path)
	h := hold(t, path, "serve")
	h.run("INSERT INTO a VALUES (3)")
	h.run("INSERT INTO a VALUES (4)")
	h.kill()
	record = filepath.Join(t.TempDir(), "leftover.json")
	if err := NewLeftover(path, record, time.Now()).Armed(); err != nil {
		t.Fatal(err)
	}
	if n := rowsAlone(t, path); n != 2 {
		t.Fatalf("the file alone holds %d rows, want 2", n)
	}
	return path, record
}

func rowsAlone(t *testing.T, path string) (n int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow("SELECT count(*) FROM a").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// moveIn puts content at path as mv does: another file, the -wal in place.
func moveIn(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path+".new", content, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func contentOf(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// spoil breaks the file so that it fails its checks with and without the log:
// a row of a table the log never touches refers to nothing.
func spoil(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw&_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE p (x INTEGER PRIMARY KEY) STRICT; CREATE TABLE c (x INTEGER REFERENCES p) STRICT; INSERT INTO c VALUES (9)"); err != nil {
		t.Fatal(err)
	}
}

func reported(t *testing.T, path string, r Report) (rows int, l Log, err error) {
	t.Helper()
	if r.Name == "" {
		r.Name = "server.db"
	}
	d, l, err := OpenReport(ctx, path, reportKind, r)
	if err != nil {
		return 0, l, err
	}
	defer d.Close()
	if err := d.Reader.QueryRow("SELECT count(*) FROM a").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows, l, nil
}

func keeps(v bool) func(context.Context, *sql.Conn, *sql.Conn) (bool, error) {
	return func(context.Context, *sql.Conn, *sql.Conn) (bool, error) { return v, nil }
}

// Every line of the plan's table: what is found decides between a plain
// result, a warning and a refusal, and no file changes.
func TestReportOutcomes(t *testing.T) {
	other := func(t *testing.T) []byte {
		d, path := create(t, kind(Exec("CREATE TABLE a (x INTEGER, y TEXT) STRICT; CREATE INDEX a_y ON a(y)")))
		if _, err := d.Writer.Exec("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 2000) INSERT INTO a SELECT i, hex(randomblob(40)) FROM n"); err != nil {
			t.Fatal(err)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
		return contentOf(t, path)
	}
	cut := func(t *testing.T, path string) {
		info, err := os.Stat(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path+"-wal", info.Size()-100); err != nil {
			t.Fatal(err)
		}
	}
	const (
		warnA = "Can't tell whether"
		warnB = "can't be read. A crash"
		warnC = "fails its checks with and without"
		textD = "isn't its own, or one of them is damaged"
		fits  = "and what is in it fits"
		shows = "and nothing shows whether it goes with"
	)
	for name, c := range map[string]struct {
		change  func(t *testing.T, path string)
		signet  bool
		lost    bool // Kept finds something missing
		none    bool // no record
		damaged bool // the file was damaged before that server ran
		rows    int
		warning string
		refusal string
	}{
		"its own":             {rows: 4},
		"its own, a signet":   {rows: 4, signet: true},
		"no record":           {rows: 4, none: true, warning: warnA},
		"a signet, no record": {rows: 4, signet: true, none: true, warning: warnA},
		"no log": {rows: 2, change: func(t *testing.T, path string) {
			_ = os.Remove(path + "-wal")
		}},
		"an empty log": {rows: 2, change: func(t *testing.T, path string) {
			if err := os.Truncate(path+"-wal", 0); err != nil {
				t.Fatal(err)
			}
		}},
		"another log since the record": {rows: 4, warning: warnA, change: func(t *testing.T, path string) {
			raw := contentOf(t, path+"-wal")
			moveIn(t, path+"-wal", raw)
		}},
		"a cut end":                   {rows: 3, warning: warnB, change: cut},
		"a signet, a cut end":         {rows: 3, signet: true, warning: warnB, change: cut},
		"damaged":                     {rows: 4, warning: warnC, damaged: true},
		"a signet, damaged":           {rows: 4, signet: true, warning: warnC, damaged: true},
		"a write missing":             {signet: true, lost: true, refusal: textD},
		"a write missing, no record":  {signet: true, lost: true, none: true, refusal: textD},
		"an unrelated file":           {refusal: textD, change: func(t *testing.T, path string) { moveIn(t, path, other(t)) }},
		"unrelated, no record":        {none: true, refusal: textD, change: func(t *testing.T, path string) { moveIn(t, path, other(t)) }},
		"an empty file":               {refusal: textD, change: func(t *testing.T, path string) { moveIn(t, path, nil) }},
		"an identical copy":           {refusal: shows, change: func(t *testing.T, path string) { moveIn(t, path, contentOf(t, path)) }},
		"a signet, an identical copy": {signet: true, refusal: fits, change: func(t *testing.T, path string) { moveIn(t, path, contentOf(t, path)) }},
		"an identical copy, no record": {rows: 4, none: true, warning: warnA,
			change: func(t *testing.T, path string) { moveIn(t, path, contentOf(t, path)) }},
		"a signet, replaced and damaged": {signet: true, refusal: textD, change: func(t *testing.T, path string) { moveIn(t, path, contentOf(t, path)) }, damaged: true},
		"replaced and damaged":           {refusal: shows, change: func(t *testing.T, path string) { moveIn(t, path, contentOf(t, path)) }, damaged: true},
	} {
		t.Run(name, func(t *testing.T) {
			path, record := killedAfter(t, func(path string) {
				if c.damaged {
					spoil(t, path)
				}
			})
			if c.change != nil {
				c.change(t, path)
			}
			r := Report{Record: record}
			if c.none {
				r.Record = ""
			}
			if c.signet {
				r.Kept = keeps(!c.lost)
			}
			file := string(contentOf(t, path))
			wal, _ := os.ReadFile(path + "-wal")
			rows, l, err := reported(t, path, r)
			if c.refusal != "" {
				if !errors.Is(err, ErrLogRefused) || !strings.Contains(err.Error(), c.refusal) {
					t.Errorf("error %v, want a refusal saying %q", err, c.refusal)
				}
			} else if err != nil || rows != c.rows {
				t.Errorf("%d rows, %v; want %d", rows, err, c.rows)
			}
			if w := l.Warning(); (w == "") != (c.warning == "") || !strings.Contains(w, c.warning) {
				t.Errorf("warning %q, want %q", w, c.warning)
			}
			if now, _ := os.ReadFile(path + "-wal"); string(contentOf(t, path)) != file || string(now) != string(wal) {
				t.Error("the files changed")
			}
		})
	}
}

// A command that started first never hides a server, and a command alone is
// never taken for one.
func TestAServerIsFoundAmongTheHolders(t *testing.T) {
	path, _ := killed(t)
	if serverHas(path) {
		t.Error("a server is found with no holder")
	}
	first, second := hold(t, path, "status"), hold(t, path, "status")
	if serverHas(path) {
		t.Error("a command counts as a server")
	}
	server := hold(t, path, "serve")
	last := hold(t, path, "status")
	for i := range 50 {
		if !serverHas(path) {
			t.Fatalf("look %d misses the server behind two commands", i)
		}
		server.run(fmt.Sprintf("INSERT INTO a VALUES (%d)", 10+i))
		if i%10 == 9 {
			server.run("PRAGMA wal_checkpoint(PASSIVE)")
		}
	}
	if _, l, err := reported(t, path, Report{}); err != nil || l.Leftover() || l.Warning() != "" {
		t.Errorf("beside a running server: %+v, %v", l, err)
	}
	first.stop()
	second.stop()
	if !serverHas(path) {
		t.Error("the server isn't found once the older commands ended")
	}
	server.kill()
	if serverHas(path) {
		t.Error("a killed server is still found")
	}
	last.stop()
}

// A command held open beside another file's -wal doesn't let a second one
// skip the check.
func TestAnotherCommandDoesntHideAForeignLog(t *testing.T) {
	path, record := killed(t)
	moveIn(t, path, contentOf(t, path))
	h := hold(t, path, "status")
	defer h.stop()
	if _, _, err := reported(t, path, Report{Record: record}); !errors.Is(err, ErrLogRefused) {
		t.Errorf("beside a held command: %v", err)
	}
	if _, l, err := reported(t, path, Report{}); err != nil || l.Warning() == "" {
		t.Errorf("without a record, beside a held command: %q, %v", l.Warning(), err)
	}
}

// A holder whose arguments can't be read, such as another account's, gets the
// check. The stand-in fails as that call does.
func TestAnUnreadableHolderGetsTheCheck(t *testing.T) {
	path, _ := killed(t)
	server := hold(t, path, "serve")
	defer server.kill()
	was := argumentsOf
	defer func() { argumentsOf = was }()
	argumentsOf = func(int) ([]string, error) { return nil, syscall.EPERM }
	if _, l, err := reported(t, path, Report{}); err != nil || !strings.Contains(l.Warning(), "Can't tell whether") {
		t.Errorf("%q, %v", l.Warning(), err)
	}
}

// The lookup opens and closes the -shm, which drops every lock this process
// has on it (#450): never for a database open here.
func TestAReportKeepsThisProcessesLocks(t *testing.T) {
	d, path := armed(t, false)
	insert(t, d, 1)
	locked := func() bool {
		cmd := exec.Command(os.Args[0], "locks")
		cmd.Env = append(os.Environ(), holderEnv+"="+path)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return strings.HasPrefix(string(out), "true")
	}
	if !locked() {
		t.Fatal("an open database holds no lock")
	}
	serverHas(path)
	if !locked() {
		t.Error("the lookup dropped this process's lock on the -shm")
	}
}

// The file alone is read before the pair, so a save checkpointed between the
// two never looks like one the pair lacks.
func TestTheFileAloneIsReadFirst(t *testing.T) {
	path, _ := killed(t)
	server := hold(t, path, "serve")
	defer server.kill()
	more := false
	duringReport = func(point, _ string) {
		if point == "alone" {
			server.run("INSERT INTO a VALUES (5)")
			server.run("PRAGMA wal_checkpoint(PASSIVE)")
		}
	}
	defer func() { duringReport = nil }()
	state, err := judge(ctx, path, reportKind, Report{Kept: func(ctx context.Context, alone, pair *sql.Conn) (bool, error) {
		var a, b int
		err := errors.Join(alone.QueryRowContext(ctx, "SELECT count(*) FROM a").Scan(&a), pair.QueryRowContext(ctx, "SELECT count(*) FROM a").Scan(&b))
		more = b == 5
		return a <= b, err
	}})
	if err != nil || state != logUndecided || !more {
		t.Errorf("state %d, %v; the pair has the later save: %v", state, err, more)
	}
}

// A database file of another program beside the log: only the log makes the
// pair look like this one.
func TestAnotherProgramsFileIsRefused(t *testing.T) {
	path, _ := killed(t)
	server := hold(t, path, "serve")
	server.run("CREATE TABLE b (x)") // writes the first page, with the application's ID
	server.kill()
	other := filepath.Join(t.TempDir(), "other.db")
	if err := os.WriteFile(other, contentOf(t, path), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+other+"?mode=rw")
	if err == nil {
		_, err = db.Exec("PRAGMA application_id = 7")
		err = errors.Join(err, db.Close())
	}
	if err != nil {
		t.Fatal(err)
	}
	moveIn(t, path, contentOf(t, other))
	if _, _, err := reported(t, path, Report{}); !errors.Is(err, ErrLogRefused) {
		t.Errorf("%v", err)
	}
}

// A file this account can't read is called that, not a full disk.
func TestAnUnreadableFileSaysSo(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads any file")
	}
	for _, s := range []string{"", "-wal"} {
		path, _ := killed(t)
		if err := os.Chmod(path+s, 0); err != nil {
			t.Fatal(err)
		}
		if _, _, err := reported(t, path, Report{Name: "server.db"}); err == nil || !strings.Contains(err.Error(), "this account has no permission") {
			t.Errorf("server.db%s: %v", s, err)
		}
	}
}

// The pair is the later look. With the reads the other way round, a fault the
// log held only until the second one makes the file's own log look foreign.
func TestThePairIsTheLaterLook(t *testing.T) {
	path, _ := killed(t)
	server := hold(t, path, "serve")
	server.run("CREATE TABLE parent(id INTEGER PRIMARY KEY)")
	server.run("CREATE TABLE child(id REFERENCES parent)")
	server.run("PRAGMA foreign_keys = off")
	server.run("INSERT INTO child VALUES (1)")
	duringReport = func(point, _ string) {
		if point == "alone" {
			server.run("INSERT INTO parent VALUES (1)")
			server.run("PRAGMA wal_checkpoint(PASSIVE)")
		}
	}
	defer func() { duringReport = nil }()
	if state, err := judge(ctx, path, reportKind, Report{}); err != nil || state != logUndecided {
		t.Errorf("state %d, %v; want undecided", state, err)
	}
}

// A refusal counts only when the files stood still for it: one drawn from a
// moment while another program was writing is looked at again.
func TestARefusalFromAChangingFileIsCheckedAgain(t *testing.T) {
	path, _ := killed(t)
	writer := hold(t, path, "write")
	writer.run("CREATE TABLE parent(id INTEGER PRIMARY KEY)")
	writer.run("CREATE TABLE child(id REFERENCES parent)")
	writer.run("PRAGMA foreign_keys = off")
	looks := 0
	duringReport = func(point, _ string) {
		if point == "alone" {
			if looks++; looks == 1 {
				writer.run("INSERT INTO child VALUES (1)")
			} else if looks == 2 {
				writer.run("DELETE FROM child")
			}
		}
	}
	defer func() { duringReport = nil }()
	if _, l, err := reported(t, path, Report{}); err != nil || !strings.Contains(l.Warning(), "Can't tell whether") || looks != 3 {
		t.Errorf("after %d looks: %q, %v", looks, l.Warning(), err)
	}
}

// SQLite's own check counts, beside the foreign keys: here a row its table
// refuses is only in the log.
func TestAFaultOnlyTheIntegrityCheckSees(t *testing.T) {
	path, _ := killed(t)
	server := hold(t, path, "serve")
	server.run("CREATE TABLE c (x INTEGER)")
	server.run("INSERT INTO c VALUES (NULL)")
	server.run("PRAGMA writable_schema = on")
	server.run("UPDATE sqlite_schema SET sql = 'CREATE TABLE c (x INTEGER NOT NULL)' WHERE name = 'c'")
	server.kill()
	if _, _, err := reported(t, path, Report{}); !errors.Is(err, ErrLogRefused) {
		t.Errorf("%v", err)
	}
}

// A log reused from its start can have the size and the time it had: its
// header still tells.
func TestAReusedLogIsAChangeWhateverItsTime(t *testing.T) {
	path, _ := killed(t)
	wal := path + "-wal"
	was, info := stampPair(path), func() os.FileInfo { i, _ := os.Stat(wal); return i }()
	raw := contentOf(t, wal)
	raw[16]++ // the salts change with each reuse
	if err := errors.Join(os.WriteFile(wal, raw, 0600), os.Chtimes(wal, info.ModTime(), info.ModTime())); err != nil {
		t.Fatal(err)
	}
	now := stampPair(path)
	if now.wal.mtime != was.wal.mtime {
		t.Skip("this filesystem doesn't keep the time it is given")
	}
	if now == was {
		t.Error("the change doesn't show")
	}
}

// Beside a file that is damaged alone and whole with its log, a comparison
// that finds a mismatch or stops with an error proves nothing:
// the record's word isn't enough for silence then.
func TestADamagedFileIsNeverTakenForTheLogsOwn(t *testing.T) {
	says := func(ok bool, err error) func(context.Context, *sql.Conn, *sql.Conn) (bool, error) {
		return func(context.Context, *sql.Conn, *sql.Conn) (bool, error) { return ok, err }
	}
	stopped := errors.New("the comparison stopped")
	for name, c := range map[string]struct {
		at   int // the damaged byte, or -1
		kept func(context.Context, *sql.Conn, *sql.Conn) (bool, error)
		warn bool
		err  error
	}{
		"whole, a match":           {at: -1, kept: says(true, nil)},
		"whole, a mismatch":        {at: -1, kept: says(false, nil), err: ErrLogRefused},
		"whole, an error":          {at: -1, kept: says(false, stopped), err: stopped},
		"damaged, a match":         {at: 4096, kept: says(true, nil)},
		"damaged, a mismatch":      {at: 4096, kept: says(false, nil), warn: true},
		"damaged, an error":        {at: 4096, kept: says(false, stopped), warn: true},
		"not a database, an error": {at: 0, kept: says(false, stopped), warn: true},
	} {
		path, _ := killed(t)
		h := hold(t, path, "serve")
		h.run("CREATE TABLE b (x)") // the first page
		h.run("INSERT INTO a VALUES (5)")
		h.kill()
		record := filepath.Join(t.TempDir(), "leftover.json")
		if err := NewLeftover(path, record, time.Now()).Armed(); err != nil {
			t.Fatal(err)
		}
		if c.at >= 0 { // in place, so the record still calls the file the server's
			raw := contentOf(t, path)
			for i := range 16 {
				raw[c.at+i] ^= 0xff
			}
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
		_, l, err := reported(t, path, Report{Record: record, Kept: c.kept})
		if !errors.Is(err, c.err) || strings.Contains(l.Warning(), "Can't tell whether") != c.warn {
			t.Errorf("%s: %q, %v", name, l.Warning(), err)
		}
	}
}

// An older schema's refusal gives one course: with the log unsettled it never
// tells a reader both to start the server and not to.
func TestAnOlderSchemaAndItsLogAgree(t *testing.T) {
	older := schemaError{cause: ErrOlderSchema, have: 1, want: 2}
	for state, starts := range map[logState]bool{logNone: true, logServed: true, logOwn: true, logUndecided: true, logCutShort: true,
		logBroken: false, logDamaged: false, logChanging: false} {
		text := Log{name: "server.db", state: state}.olderSchema(older).Error()
		if strings.Contains(text, "upgrades server.db and keeps a copy first") != starts {
			t.Errorf("state %d advises a start %v: %s", state, !starts, text)
		}
		if starts && strings.Contains(text, "start the server yet") || strings.Contains(text, "result") {
			t.Errorf("state %d: %s", state, text)
		}
	}
}

// A file that changes during every try leaves the result undecided, and one
// that changes once doesn't.
func TestAChangingFileIsCheckedAgain(t *testing.T) {
	for times, want := range map[int]string{1: "Can't tell whether", 100: "kept changing"} {
		path, _ := killed(t)
		writer := hold(t, path, "write")
		n := 0
		duringReport = func(point, _ string) {
			if point == "alone" && n < times {
				n++
				writer.run("INSERT INTO a VALUES (5)")
			}
		}
		_, l, err := reported(t, path, Report{})
		duringReport = nil
		if err != nil || !strings.Contains(l.Warning(), want) {
			t.Errorf("changed %d times: %q, %v", times, l.Warning(), err)
		}
		writer.kill()
	}
}

// A file swapped in between the check and the read is checked too.
func TestAFileSwappedAfterTheCheckIsFound(t *testing.T) {
	path, record := killed(t)
	copied, swapped := contentOf(t, path), false
	duringReport = func(point, _ string) {
		if point == "checked" && !swapped {
			swapped = true
			moveIn(t, path, copied)
		}
	}
	defer func() { duringReport = nil }()
	if _, _, err := reported(t, path, Report{Record: record}); !errors.Is(err, ErrLogRefused) {
		t.Errorf("the swapped file was reported: %v", err)
	}
}

// An open that fails once is tried again; one that keeps failing says what
// SQLite needs.
func TestAFailedOpenIsTriedAgain(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes in any folder")
	}
	for _, clears := range []bool{true, false} {
		path, _ := killed(t)
		dir := filepath.Dir(path)
		for _, s := range []string{"-wal", "-shm"} {
			if err := os.Remove(path + s); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(dir, 0500); err != nil {
			t.Fatal(err)
		}
		tries := 0
		duringReport = func(point, _ string) {
			if tries++; clears && tries == 2 {
				_ = os.Chmod(dir, 0700)
			}
		}
		rows, _, err := reported(t, path, Report{})
		duringReport = nil
		_ = os.Chmod(dir, 0700)
		if clears && (err != nil || rows != 2) {
			t.Errorf("after one failure: %d rows, %v", rows, err)
		}
		if !clears && (err == nil || !strings.Contains(err.Error(), "SQLite needs to create a file beside it and couldn't")) {
			t.Errorf("in an unwritable folder: %v", err)
		}
	}
}

// An older schema is refused with what to do, which depends on the -wal.
func TestAReportNeverUpgrades(t *testing.T) {
	path, record := killed(t)
	newer := kind(v1, Exec("CREATE TABLE b (x INTEGER) STRICT"))
	before := string(contentOf(t, path))
	for r, want := range map[string]string{record: "Start the server on this version: it upgrades server.db and keeps a copy first.", "": "Otherwise start the server on this version, which upgrades server.db and keeps a copy first."} {
		_, _, err := OpenReport(ctx, path, newer, Report{Name: "server.db", Record: r})
		if !errors.Is(err, ErrOlderSchema) || !strings.HasPrefix(err.Error(), "server.db has schema 1 and this version reads 2. ") || !strings.Contains(err.Error(), want) ||
			strings.Contains(err.Error(), "This result") {
			t.Errorf("%v", err)
		}
	}
	if string(contentOf(t, path)) != before {
		t.Error("the file changed")
	}
}

// What SQLite reads of a log: damage is told from a last save a crash cut,
// and from an earlier run's frames.
func TestReadLog(t *testing.T) {
	path, _ := killed(t)
	wal := path + "-wal"
	whole := contentOf(t, wal)
	const frame = 24 + 4096
	if len(whole) != walHeader+2*frame {
		t.Fatalf("the log has %d bytes, want two frames", len(whole))
	}
	last := len(whole) - frame
	with := func(at int, bits byte) []byte {
		b := append([]byte(nil), whole...)
		b[at] ^= bits
		return b
	}
	earlier := func(at int) []byte { b := with(at+11, 1); b[at+12] ^= 1; return b }
	for name, c := range map[string]struct {
		content []byte
		want    logEnd
	}{
		"whole":                                   {whole, endWhole},
		"cut between saves":                       {whole[:last], endWhole},
		"cut in a page":                           {whole[:len(whole)-100], endCut},
		"cut in a header":                         {whole[:last+20], endCut},
		"cut in a header's first bytes":           {whole[:last+5], endCut},
		"the last page damaged":                   {with(len(whole)-50, 1), endBroken},
		"an earlier page damaged":                 {with(last-50, 1), endBroken},
		"an earlier run's frame last":             {earlier(last), endWhole},
		"an earlier run's frame before the last":  {earlier(walHeader), endBroken},
		"an earlier page damaged and the end cut": {with(last-50, 1)[:len(whole)-100], endBroken},
		"the header damaged and the end cut":      {with(20, 1)[:len(whole)-100], endBroken},
		"half of the last salts damaged":          {with(last+8, 1), endBroken},
	} {
		if err := os.WriteFile(wal, c.content, 0600); err != nil {
			t.Fatal(err)
		}
		if got := readLog(wal); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// One damaged byte anywhere SQLite decides by gives the whole result or a
// warning: each of the header's, and each of the first, a middle and the last
// frame's header.
func TestADamagedLogIsNeverSilent(t *testing.T) {
	path, record := killedAfter(t, func(string) {})
	h := hold(t, path, "write")
	for i := range 6 {
		h.run(fmt.Sprintf("INSERT INTO a VALUES (%d)", 10+i))
	}
	h.kill()
	want, l, err := reported(t, path, Report{Record: record})
	if err != nil || want != 10 || l.Warning() != "" {
		t.Fatalf("undamaged: %d rows, %q, %v", want, l.Warning(), err)
	}
	whole := contentOf(t, path+"-wal")
	const frame = 24 + 4096
	frames := (len(whole) - walHeader) / frame
	var at []int
	for i := range walHeader {
		at = append(at, i)
	}
	for _, n := range []int{0, frames / 2, frames - 1} {
		for i := range 24 {
			at = append(at, walHeader+n*frame+i)
		}
	}
	for _, i := range at {
		damaged := append([]byte(nil), whole...)
		damaged[i] ^= 0x10
		if err := os.WriteFile(path+"-wal", damaged, 0600); err != nil {
			t.Fatal(err)
		}
		rows, l, err := reported(t, path, Report{Record: record})
		if err == nil && rows != want && l.Warning() == "" {
			t.Errorf("byte %d damaged: %d of %d rows without a warning", i, rows, want)
		}
		if i < walHeader && (err != nil || !strings.Contains(l.Warning(), "is damaged, and what it holds")) {
			t.Errorf("header byte %d damaged: %q, %v", i, l.Warning(), err)
		}
	}
}

// A save too large for SQLite's cache writes frames before it commits. Rolled
// back, they stay behind the next save's: no damage. A damaged page inside a
// large save that did commit is.
func TestALargeSaveInTheLog(t *testing.T) {
	large := func(end string) (path, record string) {
		path, record = killed(t)
		h := hold(t, path, "write")
		h.run("PRAGMA cache_size = 20")
		h.run("CREATE TABLE big (x)")
		h.run("BEGIN")
		h.run("INSERT INTO big WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 300) SELECT randomblob(4000) FROM n")
		h.run(end)
		h.run("INSERT INTO a VALUES (5)")
		h.kill()
		return path, record
	}
	path, record := large("ROLLBACK")
	if size := len(contentOf(t, path+"-wal")); size < 200*4096 {
		t.Fatalf("the rolled-back save left only %d bytes", size)
	}
	if rows, l, err := reported(t, path, Report{Record: record}); err != nil || rows != 5 || !strings.Contains(l.Warning(), "A crash in the middle of a save") {
		t.Errorf("rolled back: %d rows, %q, %v", rows, l.Warning(), err)
	}
	path, record = large("COMMIT")
	if _, l, err := reported(t, path, Report{Record: record}); err != nil || l.Warning() != "" {
		t.Errorf("committed: %q, %v", l.Warning(), err)
	}
	raw := contentOf(t, path+"-wal")
	raw[len(raw)/2] ^= 1
	if err := os.WriteFile(path+"-wal", raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, l, err := reported(t, path, Report{Record: record}); err != nil || !strings.Contains(l.Warning(), "is damaged, and what it holds") {
		t.Errorf("damaged inside: %q, %v", l.Warning(), err)
	}
}

// A log reused from its start holds an earlier run's frames after its own:
// no damage, also when the server is killed just after the reuse.
func TestAReusedLogIsWhole(t *testing.T) {
	path, _ := killed(t)
	h := hold(t, path, "serve")
	record := filepath.Join(t.TempDir(), "leftover.json")
	for round := range 6 {
		for i := range 8 {
			h.run(fmt.Sprintf("INSERT INTO a VALUES (%d)", i))
		}
		h.run("PRAGMA wal_checkpoint(PASSIVE)")
		for i := range round { // the first save after the checkpoint reuses the log
			h.run(fmt.Sprintf("INSERT INTO a VALUES (%d)", i))
		}
		h.kill()
		if err := NewLeftover(path, record, time.Now()).Armed(); err != nil {
			t.Fatal(err)
		}
		if _, l, err := reported(t, path, Report{Record: record}); err != nil || l.Warning() != "" || !l.Leftover() {
			t.Errorf("round %d: %q, %v", round, l.Warning(), err)
		}
		h = hold(t, path, "serve")
	}
}
