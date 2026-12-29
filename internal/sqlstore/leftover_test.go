package sqlstore

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
)

// pairRig plays starts on plain files: the rules need only the files' names,
// identities and bytes. internal/server's TestWAL tests run real servers.
type pairRig struct {
	t      *testing.T
	db     string
	record string
	now    time.Time
	saves  int
}

func newPairRig(t *testing.T) *pairRig {
	dir := t.TempDir()
	r := &pairRig{t: t, db: filepath.Join(dir, "signet.db"), record: filepath.Join(t.TempDir(), "leftover.json"), now: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	r.put(r.db, "database one")
	return r
}

func (r *pairRig) put(path, content string) {
	r.t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *pairRig) read(path string) string {
	r.t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		r.t.Fatal(err)
	}
	return string(raw)
}

// save adds to the -wal, as a served save does.
func (r *pairRig) save() {
	r.t.Helper()
	r.saves++
	f, err := os.OpenFile(r.db+"-wal", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		r.t.Fatal(err)
	}
	fmt.Fprintf(f, "%-40s", fmt.Sprintf("save %d", r.saves))
	if err := f.Close(); err != nil {
		r.t.Fatal(err)
	}
}

// replace moves the database aside and puts another file at its path.
func (r *pairRig) replace(content string) (old string) {
	r.t.Helper()
	old = filepath.Join(r.t.TempDir(), "old.db")
	if err := os.Rename(r.db, old); err != nil {
		r.t.Fatal(err)
	}
	r.put(r.db, content)
	return old
}

func (r *pairRig) keep() (*Leftover, string) {
	r.now = r.now.Add(time.Minute)
	l := NewLeftover(r.db, r.record, r.now)
	return l, strings.Join(l.Keep(), "; ")
}

func (r *pairRig) must(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

// serve is a start that serves and saves; the server is then killed.
func (r *pairRig) serve() (*Leftover, string) {
	r.t.Helper()
	l, logs := r.keep()
	r.must(l.Opening())
	if _, err := os.Lstat(r.db + "-wal"); err != nil {
		r.put(r.db+"-wal", "") // SQLite's opens make one before the arming
	}
	r.must(l.Armed())
	r.save()
	return l, logs
}

// kept lists the copies' kinds, in the order of their starts.
func (r *pairRig) kept() (kinds []string) {
	for _, c := range NewLeftover(r.db, r.record, r.now).copies() {
		kinds = append(kinds, c.kind)
	}
	return kinds
}

func (r *pairRig) copiesOf(kind string) []leftCopy {
	return ofKind(NewLeftover(r.db, r.record, r.now).copies(), kind)
}

func (r *pairRig) wantKept(want ...string) {
	r.t.Helper()
	if got := r.kept(); strings.Join(got, " ") != strings.Join(want, " ") {
		r.t.Fatalf("kept %v, want %v", got, want)
	}
}

func (r *pairRig) standing() *Replaced {
	return NewLeftover(r.db, r.record, r.now).Standing(r.now)
}

func number(t *testing.T, path string) FileNumber {
	t.Helper()
	n, err := fileNumber(path)
	if err != nil {
		t.Fatal(err)
	}
	if !n.known() {
		t.Skip("this filesystem reports no birth time")
	}
	return n
}

// An ordinary crash keeps one private copy named for its database file and
// start, tells nobody, and a restart loop keeps the newest three.
func TestLeftoverAfterACrash(t *testing.T) {
	r := newPairRig(t)
	id := number(t, r.db)
	r.serve()
	r.wantKept()
	wal := r.read(r.db + "-wal")
	l, logs := r.keep()
	r.wantKept(copyCrash)
	c := r.copiesOf(copyCrash)[0]
	info, err := os.Stat(c.name)
	if err != nil || info.Mode().Perm() != 0600 || r.read(c.name) != wal {
		t.Fatalf("the copy: mode %v, err %v, equal %v", info.Mode(), err, r.read(c.name) == wal)
	}
	if want := fmt.Sprintf("%s.crash-wal.20261201T090200.000Z.file-%d-%d", r.db, id.Inode, id.Born); c.name != want {
		t.Errorf("named %s, want %s", c.name, want)
	}
	if !strings.HasPrefix(logs, "kept a copy") || l.Standing(r.now) != nil {
		t.Errorf("logged %q, notice %+v", logs, l.Standing(r.now))
	}
	if _, logs := r.keep(); logs != "" { // the same -wal again
		t.Errorf("an unchanged -wal was copied again: %q", logs)
	}
	r.wantKept(copyCrash)
	for range 5 {
		r.serve()
	}
	r.wantKept(copyCrash, copyCrash, copyCrash)
	if newest := r.copiesOf(copyCrash)[2]; !newest.start.Equal(r.now) {
		t.Error("the newest copy went")
	}
}

// A clean stop leaves no -wal, or one with no frames: nothing is kept.
func TestLeftoverNothingToKeep(t *testing.T) {
	r := newPairRig(t)
	r.serve()
	for _, wal := range []string{"", strings.Repeat("h", walHeader)} {
		r.put(r.db+"-wal", wal)
		if l, logs := r.keep(); logs != "" || l.Standing(r.now) != nil {
			t.Errorf("a %d-byte -wal: %q", len(wal), logs)
		}
	}
	r.must(os.Remove(r.db + "-wal"))
	r.replace("a restored backup") // the documented restore
	if l, logs := r.keep(); logs != "" || l.Standing(r.now) != nil {
		t.Errorf("a restore: %q", logs)
	}
	r.wantKept()
}

// A file replaced while the server was down: the old log and the new file are
// kept as they were, once, through any number of restarts, and the notice
// lasts until the old file is back or 30 days pass.
func TestLeftoverOfAReplacedFile(t *testing.T) {
	r := newPairRig(t)
	r.serve()
	oldID, wal := number(t, r.db), r.read(r.db+"-wal")
	old := r.replace("the only backup")
	r.serve()
	r.put(r.db, "damaged by the old log")
	for range 8 { // served, saved and killed, more often than any limit
		r.serve()
	}
	r.wantKept(copyNewFile, copyReplaced, copyCrash, copyCrash, copyCrash)
	c := r.copiesOf(copyReplaced)[0]
	if r.read(c.name) != wal || c.file != oldID {
		t.Error("the replaced copy isn't the old file's log")
	}
	if n := r.copiesOf(copyNewFile)[0]; r.read(n.name) != "the only backup" || n.file != number(t, r.db) {
		t.Error("the new file's copy isn't the file as it was")
	}
	s := r.standing()
	if s == nil || !s.Copy || !s.NewFile || s.Inode != oldID.Inode {
		t.Fatalf("the notice: %+v", s)
	}
	served := r.now
	r.now = c.start.Add(otherAge - time.Second)
	if r.standing() == nil {
		t.Error("the notice ended early")
	}
	r.now = c.start.Add(otherAge)
	if r.standing() != nil {
		t.Error("the notice outlived 30 days")
	}
	r.now = served
	r.must(os.Rename(r.db, old+".new"))
	r.must(os.Rename(old, r.db))
	if s := r.standing(); s != nil {
		t.Errorf("the old file is back and the notice stands: %+v", s)
	}
}

// A file replaced during a start that is refused: that start's own copy
// becomes the replaced one, and the next start's has what was saved since.
func TestLeftoverOfARefusedStart(t *testing.T) {
	r := newPairRig(t)
	r.serve()
	oldID := number(t, r.db)
	l, _ := r.keep()
	r.must(l.Opening())
	r.save()
	old := r.replace("another database")
	r.must(l.Refused(true, false))
	r.wantKept(copyReplaced)
	if s := r.standing(); s == nil || s.Inode != oldID.Inode {
		t.Errorf("no notice after the refusal: %+v", s)
	}
	wal := r.read(r.db + "-wal")
	for range 8 {
		r.serve()
	}
	copies := r.copiesOf(copyReplaced)
	if len(copies) != 2 || r.read(copies[1].name) != wal || copies[1].file != oldID {
		t.Fatalf("the newest replaced copy isn't the old file's whole log: %+v", copies)
	}
	_ = old
}

// H1: an older crash copy lacks the saves made since, and hides them with no
// error, so it is never offered: not when the replacement left an empty log.
func TestLeftoverOldCopyIsNeverOffered(t *testing.T) {
	r := newPairRig(t)
	r.serve()
	r.serve() // copies the first save
	r.must(os.Remove(r.db + "-wal"))
	l, _ := r.keep()
	r.must(l.Opening())
	r.put(r.db+"-wal", "")
	r.must(l.Armed())
	l, _ = r.keep()
	r.replace("another database")
	r.must(l.Refused(true, false))
	r.serve()
	if got := r.copiesOf(copyReplaced); len(got) != 0 {
		t.Errorf("an outdated copy is offered: %+v", got)
	}
	if s := r.standing(); s == nil || s.Copy || !s.Empty {
		t.Errorf("a refusal with an empty log gave %+v", s)
	}
	r.now = r.now.Add(noticeAge)
	if s := r.standing(); s != nil {
		t.Errorf("that notice outlived 7 days: %+v", s)
	}
}

// Without a usable record or a birth time nothing is called replaced or an
// ordinary crash, and the first copy of each file stays through a crash loop.
func TestLeftoverUnsure(t *testing.T) {
	r := newPairRig(t)
	loop := func(n int) {
		for range n {
			l, _ := r.keep()
			if l.Standing(r.now) != nil {
				t.Error("a notice without evidence")
			}
			r.save()
		}
	}
	r.save()
	loop(5)
	r.replace("another database")
	want := r.read(r.db + "-wal")
	loop(6)
	r.wantKept(copyUnsure, copyUnsure, copyUnsure, copyUnsure, copyUnsure)
	found := false
	for _, c := range r.copiesOf(copyUnsure) {
		found = found || r.read(c.name) == want
	}
	if !found {
		t.Error("the old file's last log went")
	}
	for _, bad := range []string{"not json", `{"database":{"inode":7,"born":0},"wal":{"inode":8,"born":0}}`} {
		r.put(r.record, bad)
		r.save()
		if l, _ := r.keep(); l.replaced || l.own == nil || l.own.kind != copyUnsure {
			t.Errorf("a record of %q: replaced %v, own %+v", bad, l.replaced, l.own)
		}
	}
	// Files past the fifth keep only the newest copies, and the log says so.
	for i := range 5 {
		r.replace(fmt.Sprint("file ", i))
		r.save()
		_, logs := r.keep()
		if past := strings.Contains(logs, "newest 3 only"); past != (i > 2) {
			t.Errorf("file %d: %q", i+3, logs)
		}
	}
	if n := len(r.copiesOf(copyUnsure)); n > unsureFiles+unsureNewest {
		t.Errorf("%d copies kept", n)
	}
}

// Each kind has its own limit: neither unsure copies nor crash copies stop a
// replaced one, and at its limit the first five stay and the notice says so.
func TestLeftoverLimits(t *testing.T) {
	r := newPairRig(t)
	for range 9 {
		r.save()
		r.keep()
	}
	var first []leftCopy
	for i := range 6 {
		r.serve()
		r.replace(fmt.Sprint("replacement ", i))
		_, logs := r.serve()
		if full := strings.Contains(logs, "the limit is reached"); full != (i == 5) {
			t.Errorf("replacement %d: %q", i, logs)
		}
		if i == 0 {
			first = r.copiesOf(copyReplaced)
		}
	}
	got := r.copiesOf(copyReplaced)
	if len(got) != replacedCopies || len(r.copiesOf(copyNewFile)) != replacedCopies || got[0] != first[0] {
		t.Errorf("kept %v", r.kept())
	}
	if len(r.copiesOf(copyUnsure)) == 0 {
		t.Error("replaced copies pushed out the unsure ones")
	}
	if s := r.standing(); s == nil || s.Copy || s.Empty || !s.NoNewFile || s.Earlier != 5 {
		t.Errorf("at the limit the notice is %+v", s)
	}
}

// The start that made a copy was refused over another database; the file was
// replaced after that. The same -wal isn't copied again, so its copy becomes
// the replaced one.
func TestLeftoverIdenticalCopyIsRelabelled(t *testing.T) {
	r := newPairRig(t)
	r.serve()
	r.keep()
	r.wantKept(copyCrash)
	id := number(t, r.db)
	r.replace("another database")
	r.keep()
	r.wantKept(copyNewFile, copyReplaced)
	if c := r.copiesOf(copyReplaced)[0]; !c.start.Equal(r.now) || c.file != id {
		t.Errorf("relabelled as %+v", c)
	}
}

// The same backup moved in again, once the old file was back and served, is a
// new replacement.
func TestLeftoverSameFileMovedInTwice(t *testing.T) {
	r := newPairRig(t)
	r.serve()
	backup := filepath.Join(t.TempDir(), "backup.db")
	r.put(backup, "the backup")
	swap := func(from, aside string) {
		r.must(os.Rename(r.db, aside))
		r.must(os.Rename(from, r.db))
	}
	old := backup + ".old"
	swap(backup, old)
	r.serve()
	r.must(os.Remove(r.db + "-wal"))
	swap(old, backup)
	r.serve()
	r.serve()
	swap(backup, old)
	r.serve()
	// The first log stopped being the old file's once that was served again.
	if a, b := r.copiesOf(copyReplaced), r.copiesOf(copyNewFile); len(a) != 1 || !a[0].start.Equal(r.now) || len(b) != 2 {
		t.Errorf("kept %v", r.kept())
	}
}

// The record of a replacement is written at that database's own open. A start
// refused before that leaves it, so a copy that failed is tried again.
func TestLeftoverTriesAgainBeforeTheOpen(t *testing.T) {
	r := newPairRig(t)
	r.serve()
	id := number(t, r.db)
	r.replace("another database")
	free, calls := freeSpace, 0
	defer func() { freeSpace = free }()
	freeSpace = func(dir string) (uint64, error) { // only the log's copy fails
		if calls++; calls == 1 {
			return 0, nil
		}
		return free(dir)
	}
	l, logs := r.keep()
	if s := l.Standing(r.now); !strings.Contains(logs, "too little free space") || s == nil || s.Copy {
		t.Fatalf("%q, %+v", logs, s)
	}
	r.wantKept(copyNewFile)
	r.keep()
	r.wantKept(copyNewFile, copyReplaced)
	if c := r.copiesOf(copyReplaced)[0]; c.file != id {
		t.Error("the copy names the wrong file")
	}
}

// A record that can't be written: the new file's own log is never named as the
// old file's, and the changed file never kept as the untouched one.
func TestLeftoverUnwritableRecord(t *testing.T) {
	r := newPairRig(t)
	r.serve()
	before := r.read(r.record)
	r.replace("the only backup")
	r.serve()
	r.put(r.record, before)
	r.put(r.db, "damaged by the old log")
	r.serve()
	r.wantKept(copyNewFile, copyReplaced, copyUnsure)
}

// Another program has the database open. A second start on the recorded file
// copies nothing; when the file was replaced the old log is copied all the
// same (0 of 9 saves without).
func TestLeftoverWhileInUse(t *testing.T) {
	r := newPairRig(t)
	r.must(os.Remove(r.db))
	k := Kind{Name: "test", ApplicationID: 7, Steps: []Step{Exec("CREATE TABLE t (a)")}}
	d, err := Create(t.Context(), r.db, k, nil)
	r.must(err)
	_, err = d.Writer.Exec("INSERT INTO t VALUES (1)")
	r.must(err)
	if l, logs := r.keep(); !l.skip || logs != "" {
		t.Error("files this process has open were touched")
	}
	release := locktest.HoldWriteLock(t, r.db)
	defer release()
	r.must(d.Close()) // the other process still has it open
	l, _ := r.keep()
	r.must(l.Armed())
	if _, logs := r.keep(); !strings.Contains(logs, "another program has the database open") {
		t.Errorf("in use: %q", logs)
	}
	r.replace("another database")
	r.keep()
	if len(r.copiesOf(copyReplaced)) != 1 {
		t.Errorf("replaced and in use: kept %v", r.kept())
	}
}

// Another program writes the files while they are copied.
func TestLeftoverWrittenDuringTheCopy(t *testing.T) {
	r := newPairRig(t)
	defer func() { duringCopy = nil }()
	r.serve()
	was := r.read(r.db + "-wal")
	duringCopy = func(string) { r.save() }
	r.keep()
	if c := r.copiesOf(copyCrash); len(c) != 1 || r.read(c[0].name) != was {
		t.Error("a -wal that only grew wasn't kept as it was")
	}
	tries := 0
	duringCopy = func(string) {
		if tries++; tries == 1 {
			r.put(r.db+"-wal", strings.Repeat("begun anew ", 9))
		}
	}
	r.keep()
	if c := r.copiesOf(copyCrash); tries != 2 || len(c) != 2 || r.read(c[1].name) != r.read(r.db+"-wal") {
		t.Errorf("a -wal begun anew once: %d tries, %d copies", tries, len(c))
	}
	r.save()
	r.replace("the only backup")
	tries = 0
	duringCopy = func(name string) {
		tries++
		path := r.db + "-wal"
		if strings.Contains(name, copyNewFile) {
			path = r.db
		}
		r.put(path, fmt.Sprintf("%-60d", tries))
	}
	l, logs := r.keep()
	if s := l.Standing(r.now); tries != 6 || len(r.copiesOf(copyReplaced))+len(r.copiesOf(copyNewFile)) != 0 ||
		strings.Count(logs, "the old saves may be lost") != 2 || s == nil || s.Copy || !s.NoNewFile {
		t.Errorf("never settled: %d tries, kept %v, %q, %+v", tries, r.kept(), logs, s)
	}
}

// A failed copy leaves nothing that looks complete and removes no older one.
func TestLeftoverFailedCopy(t *testing.T) {
	r := newPairRig(t)
	for range 4 {
		r.serve()
	}
	before := r.kept()
	check := func(what string) {
		t.Helper()
		if _, logs := r.keep(); !strings.HasPrefix(logs, "no copy") || strings.Contains(logs, filepath.Dir(r.db)) {
			t.Errorf("%s: %q", what, logs)
		}
		r.wantKept(before...)
		if left, _ := filepath.Glob(filepath.Join(filepath.Dir(r.db), ".*")); len(left) != 0 {
			t.Errorf("%s left %v", what, left)
		}
	}
	free := freeSpace
	freeSpace = func(string) (uint64, error) { return 2*uint64(len(r.read(r.db+"-wal"))) - 1, nil }
	check("a full disk")
	freeSpace = free
	taken := NewLeftover(r.db, "", r.now.Add(time.Minute)).name(copyCrash, number(t, r.db))
	r.put(taken, "another start's copy")
	if _, logs := r.keep(); !strings.HasPrefix(logs, "no copy") || r.read(taken) != "another start's copy" {
		t.Errorf("a file at the copy's path: %q, now %q", logs, r.read(taken))
	}
	if os.Getuid() != 0 {
		r2 := newPairRig(t)
		r2.serve()
		r2.must(os.Chmod(filepath.Dir(r2.db), 0500))
		defer os.Chmod(filepath.Dir(r2.db), 0700)
		if _, logs := r2.keep(); !strings.HasPrefix(logs, "no copy") {
			t.Errorf("no write permission: %q", logs)
		}
	}
}

// Copies go at their age, and so does what a killed copy left behind.
func TestLeftoverExpires(t *testing.T) {
	r := newPairRig(t)
	r.serve()
	r.keep()
	r.replace("another database")
	r.save()
	r.keep()
	r.wantKept(copyCrash, copyNewFile, copyReplaced)
	l := NewLeftover(r.db, r.record, r.now)
	partial := filepath.Join(filepath.Dir(r.db), copyTemp("signet.db")+"1")
	r.put(partial, "half")
	l.Expire(r.now)
	if _, err := os.Stat(partial); err != nil {
		t.Error("a copy being made was removed")
	}
	notes := filepath.Join(filepath.Dir(r.db), copyTemp("signet.db")+"my-notes.txt")
	r.put(notes, "someone's own")
	for _, f := range []string{partial, notes} {
		r.must(os.Chtimes(f, r.now, r.now.Add(-2*time.Hour)))
	}
	l.Expire(r.now.Add(crashAge - 2*time.Minute))
	r.wantKept(copyCrash, copyNewFile, copyReplaced)
	if _, err := os.Stat(partial); err == nil {
		t.Error("a killed copy's file stayed")
	}
	if r.read(notes) != "someone's own" {
		t.Error("a file that isn't ours changed")
	}
	l.Expire(r.now.Add(crashAge))
	r.wantKept(copyNewFile, copyReplaced)
	l.Expire(r.now.Add(otherAge))
	r.wantKept()
	r.put(r.db+".pre-v14-1", "x") // not ours
	l.Expire(r.now.Add(10 * otherAge))
	if _, err := os.Stat(r.db + ".pre-v14-1"); err != nil {
		t.Error("another file was removed")
	}
}

// A big file is copied whole.
func TestLeftoverCopiesEveryByte(t *testing.T) {
	r := newPairRig(t)
	big := bytes.Repeat([]byte("0123456789abcdef"), 200_000)
	r.put(r.db+"-wal", string(big))
	r.keep()
	if c := r.copiesOf(copyUnsure); len(c) != 1 || r.read(c[0].name) != string(big) {
		t.Error("the copy differs")
	}
}

// An empty database file is refused before SQLite opens it, which would
// delete the -wal beside it.
func TestLeftoverBesideAnEmptyDatabase(t *testing.T) {
	r := newPairRig(t)
	r.put(r.db, "")
	r.save()
	if _, err := Open(t.Context(), r.db, Kind{Name: "test", ApplicationID: 7, Steps: []Step{Exec("CREATE TABLE t (a)")}}); err == nil {
		t.Fatal("an empty file opened")
	}
	if r.read(r.db+"-wal") == "" {
		t.Error("the -wal went")
	}
}

// Once the replaced file is back and served, a copy of its log falls behind
// it: it is no longer offered, whatever replaces the file later.
func TestLeftoverCopyOfAFileServedAgain(t *testing.T) {
	r := newPairRig(t)
	// The folder's own name may look like a copy's.
	dir := filepath.Join(filepath.Dir(r.db), "my."+copyReplaced+".folder")
	r.must(os.Mkdir(dir, 0700))
	r.must(os.Rename(r.db, filepath.Join(dir, "signet.db")))
	r.db = filepath.Join(dir, "signet.db")
	r.serve()
	l, _ := r.keep()
	r.must(l.Opening())
	old := r.replace("another database")
	r.must(l.Refused(true, false))
	if s := r.standing(); s == nil || !s.Copy {
		t.Fatalf("after the refusal: %+v", s)
	}
	r.must(os.Rename(old, r.db))
	r.serve()
	r.must(os.Remove(r.db + "-wal")) // every save is in the file now
	r.replace("an intended restore")
	r.serve()
	if s := r.standing(); s != nil || len(r.copiesOf(copyReplaced)) != 0 || len(r.copiesOf(copyUnsure)) == 0 {
		t.Errorf("notice %+v, kept %v", s, r.kept())
	}
}

// A file replaced after the copies and before that database's own first open,
// or just after it by a file the start then refuses.
func TestLeftoverReplacedBeforeItsOwnOpen(t *testing.T) {
	for _, before := range []bool{true, false} {
		r := newPairRig(t)
		r.serve()
		id := number(t, r.db)
		l, _ := r.keep()
		if !before {
			r.must(l.Opening())
		}
		r.replace("another database")
		if before {
			r.must(l.Opening())
		}
		r.must(l.Refused(false, false))
		for range 3 { // the notice lasts through later starts
			r.serve()
		}
		c := r.copiesOf(copyReplaced)
		if s := r.standing(); len(c) == 0 || c[0].file != id || s == nil || s.Inode != id.Inode {
			t.Errorf("before the open %v: %+v, notice %+v", before, c, s)
		}
	}
}

// With no copy to go by, the record carries the notice through later starts.
func TestLeftoverNoticeWithoutACopySurvivesRestarts(t *testing.T) {
	r := newPairRig(t)
	r.serve()
	r.put(r.db+"-wal", "")
	l, _ := r.keep()
	r.must(l.Opening())
	r.replace("another database")
	r.must(l.Armed())
	for range 3 {
		r.serve()
	}
	if s := r.standing(); s == nil || !s.Empty {
		t.Errorf("the notice: %+v", s)
	}
}

// A clock moved back makes the newest copy look the oldest.
func TestLeftoverClockMovedBack(t *testing.T) {
	r := newPairRig(t)
	for range 4 {
		r.serve()
	}
	r.now = r.now.Add(-24 * time.Hour)
	l, _ := r.keep()
	if l.own == nil || r.read(l.own.name) != r.read(r.db+"-wal") {
		t.Error("the copy just made went")
	}
}

// A log already copied as an ordinary crash's is kept longer once the server
// can't tell.
func TestLeftoverCrashCopyBecomesUnsure(t *testing.T) {
	r := newPairRig(t)
	r.serve()
	id := number(t, r.db)
	r.keep()
	r.must(os.Remove(r.record))
	r.keep()
	r.wantKept(copyUnsure)
	if c := r.copiesOf(copyUnsure)[0]; c.file != id {
		t.Errorf("named for %+v", c.file)
	}
}

// Linux gives a deleted file's inode to the next one, so the birth time tells
// them apart; without one nothing is told.
func TestLeftoverReusedInode(t *testing.T) {
	a, b, unknown := FileNumber{7, 100}, FileNumber{7, 200}, FileNumber{7, 0}
	if !a.is(a) || a.is(b) || !a.isNot(b) || unknown.is(unknown) || unknown.isNot(a) || a.isNot(unknown) {
		t.Error("files are told apart wrongly")
	}
	r := newPairRig(t)
	r.serve()
	id := number(t, r.db)
	raw := r.read(r.record)
	was := strings.Replace(raw, fmt.Sprint(id.Born), fmt.Sprint(id.Born-1), 1)
	if was == raw {
		t.Fatalf("the record: %s", raw)
	}
	r.put(r.record, was) // the recorded file had this inode, and is gone
	r.keep()
	r.wantKept(copyNewFile, copyReplaced)
}

// The new file's copy fails at every try: the notice says so, though the old
// log was copied by an earlier one.
func TestLeftoverNewFileNeverCopied(t *testing.T) {
	r := newPairRig(t)
	r.serve()
	r.replace("the only backup")
	defer func() { duringCopy = nil }()
	n := 0
	duringCopy = func(name string) {
		if n++; strings.Contains(name, copyNewFile) {
			r.put(r.db, fmt.Sprintf("%-60d", n))
		}
	}
	r.keep() // refused over another database
	l, _ := r.keep()
	if s := l.Standing(r.now); s == nil || !s.Copy || s.NewFile || !s.NoNewFile {
		t.Errorf("the notice: %+v", s)
	}
}

// The new file's copy fails once and works at the next start, at a plain retry
// or once a start has opened that file and a second one was moved in: the
// notice offers the copy and no longer says there is none.
func TestLeftoverNewFileCopiedAtTheRetry(t *testing.T) {
	for _, opened := range []bool{false, true} {
		r := newPairRig(t)
		r.serve()
		r.replace("the only backup")
		n := 0
		duringCopy = func(name string) {
			if n++; strings.Contains(name, copyNewFile) {
				r.put(r.db, fmt.Sprintf("%-60d", n))
			}
		}
		l, _ := r.keep()
		duringCopy = nil
		if s := l.Standing(r.now); s == nil || !s.NoNewFile {
			t.Fatalf("opened %v: the first start's notice: %+v", opened, s)
		}
		if opened {
			r.must(l.Opening()) // records the notice
			r.replace("a second backup")
		}
		l, _ = r.keep()
		if s := l.Standing(r.now); s == nil || !s.Copy || !s.NewFile || s.NoNewFile {
			t.Errorf("opened %v: the notice after the retry: %+v", opened, s)
		}
	}
}
