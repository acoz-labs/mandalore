package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// walRig runs real servers on one database of each kind, and kills them.
type walRig struct {
	t        *testing.T
	c        Config
	role     string
	db       string
	log      *syncBuffer
	n        int
	keys     []string // every save acknowledged, by its text
	pristine string   // the signet as made, for a start that must serve it
}

func newWALRig(t *testing.T, role string) *walRig {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	r := &walRig{t: t, c: c, role: role, db: c.Signets[0].Database}
	r.pristine = copied(t, r.db, "")
	switch role {
	case roleServer:
		r.db = c.ServerDB()
	case roleUpkeep:
		r.db = c.UpkeepDB()
	}
	return r
}

// run starts a server, saves n times and kills it.
func (r *walRig) run(n int) {
	r.t.Helper()
	s, stop := r.start()
	r.save(s, n)
	r.kill(stop)
}

func (r *walRig) start() (*Server, func()) {
	r.t.Helper()
	r.log = &syncBuffer{}
	s, err := newServer(r.c, r.log, fastTiming)
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	return s, func() { cancel(); s.wait(); s.Close() }
}

func (r *walRig) save(s *Server, n int) {
	r.t.Helper()
	if r.role == roleSignet {
		h := httptest.NewServer(s.Handler())
		defer h.Close()
		session := connect(r.t, h, "/mcp", writeToken)
		defer session.Close()
		for range n {
			r.n++
			body := fmt.Sprintf("Kept save %d", r.n)
			receipt(r.t, mustText(r.t, session, rememberArgs(fmt.Sprintf("leftover-save-%04d", r.n), body)))
			r.keys = append(r.keys, body)
		}
		return
	}
	db := s.state.DB
	if r.role == roleUpkeep {
		db = s.upkeep.DB
	}
	for range n {
		r.n++
		r.keys = append(r.keys, fmt.Sprintf("kept-%d", r.n))
		if _, err := db.Writer.Exec("INSERT INTO client_devices (signet_slug, device_key, device_id) VALUES ('a', ?, 'device')", r.keys[len(r.keys)-1]); err != nil {
			r.t.Fatal(err)
		}
	}
}

// kill leaves every database's files as a killed server does, each still the
// file it was: the -wal keeps its identity through a second link.
func (r *walRig) kill(stop func()) {
	r.t.Helper()
	dir := r.t.TempDir()
	// A server never started may not have written a -wal.
	dbs := slices.DeleteFunc([]string{r.c.Signets[0].Database, r.c.ServerDB(), r.c.UpkeepDB()}, func(db string) bool { return gone(db + "-wal") })
	for i, db := range dbs {
		to := filepath.Join(dir, fmt.Sprint(i))
		must(r.t, os.Mkdir(to, 0700))
		locktest.Copy(r.t, to, db, db+"-wal")
		must(r.t, os.Link(db+"-wal", db+"-wal.link"))
	}
	stop()
	for i, db := range dbs {
		for suffix, to := range map[string]string{"": db, "-wal": db + "-wal.link"} {
			raw, err := os.ReadFile(filepath.Join(dir, fmt.Sprint(i), filepath.Base(db)+suffix))
			must(r.t, err)
			must(r.t, os.WriteFile(to, raw, 0600))
		}
		must(r.t, os.Rename(db+"-wal.link", db+"-wal"))
		os.Remove(db + "-shm")
	}
}

// holds counts which acknowledged saves a database file shows with a -wal
// ("": none), on copies.
func (r *walRig) holds(db, wal string) int {
	r.t.Helper()
	if r.role != roleSignet {
		return keysIn(r.t, db, wal, r.keys)
	}
	n := 0
	for _, body := range recordBodies(r.t, copied(r.t, db, wal)) {
		if slices.Contains(r.keys, body) {
			n++
		}
	}
	return n
}

func (r *walRig) copiesOf(kind string) []string {
	r.t.Helper()
	found, err := filepath.Glob(r.db + "." + kind + ".*")
	must(r.t, err)
	slices.Sort(found) // by start
	return found
}

func (r *walRig) onlyInWAL(n int) {
	r.t.Helper()
	if alone, both := r.holds(r.db, ""), r.holds(r.db, r.db+"-wal"); alone != 0 || both != n {
		r.t.Fatalf("before: %d saves in the file alone, %d with its -wal, want 0 and %d", alone, both, n)
	}
}

// another makes a sound database of the rig's kind that has none of its saves.
func (r *walRig) another() string {
	r.t.Helper()
	if r.role == roleSignet {
		return testfixture.NewServerSignet(r.t, "beta").Database
	}
	path := filepath.Join(r.t.TempDir(), "another.db")
	st, err := serverdb.Create(context.Background(), path)
	must(r.t, err)
	must(r.t, st.Close())
	return path
}

// putServable puts at the path, alone, a file a start can serve.
func (r *walRig) putServable() {
	r.t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(r.db + suffix)
	}
	file := r.pristine
	if r.role != roleSignet {
		file = r.another()
	}
	must(r.t, os.Rename(file, r.db))
}

// refusedWhile is the refusal of a start in which change runs while the rig's
// database is upgraded: inside its step, or, for upkeep.db, whose later
// changes don't refuse a start, just before its pre-upgrade copy.
func (r *walRig) refusedWhile(change func()) string {
	r.t.Helper()
	kind := &serverdb.Kind
	if r.role == roleSignet {
		kind = &signetdb.Kind
	}
	if r.role != roleUpkeep {
		needsUpgrade(r.t, kind, once(change))
		return refusedStart(r.t, r.c)
	}
	needsUpgrade(r.t, kind, func(int) {})
	err := startChangedBeforeTheCopy(r.t, r.c, r.db, change)
	if err == nil {
		r.t.Fatal("the server started")
	}
	return err.Error()
}

// older is an older copy of the rig's database, without the saves in its -wal.
func (r *walRig) older() string {
	r.t.Helper()
	return copied(r.t, r.db, "")
}

func (r *walRig) health(s *Server) (state, message string) {
	r.t.Helper()
	roles := []string{roleServer, roleUpkeep}
	if r.role == roleSignet {
		roles = []string{"a"}
	}
	h := s.leftoverHealth(roles...)
	return h.State, h.Message
}

// noticed checks the notice of a replacement: a warning with the replaced
// file's number, and no path.
func (r *walRig) noticed(s *Server, old string, says ...string) {
	r.t.Helper()
	info, err := exec.Command("ls", "-i", old).Output()
	must(r.t, err)
	state, message := r.health(s)
	says = append(says, "was "+strings.Fields(string(info))[0], "docs/server.md")
	for _, want := range says {
		if state != serverdb.HealthWarn || !strings.Contains(message, want) {
			r.t.Errorf("the notice lacks %q: %s %s", want, state, message)
		}
	}
	if strings.Contains(message, filepath.Dir(r.db)) || !strings.Contains(r.log.String(), "warning: ") {
		r.t.Errorf("the notice holds a path, or wasn't logged: %s", message)
	}
}

func eachRole(t *testing.T, f func(t *testing.T, r *walRig)) {
	for _, role := range []string{roleSignet, roleServer, roleUpkeep} {
		t.Run(role, func(t *testing.T) { f(t, newWALRig(t, role)) })
	}
}

// An ordinary crash: every save is served, with one log line and no notice,
// and a clean stop then leaves nothing to copy.
func TestWALLeftByACrashIsQuiet(t *testing.T) {
	eachRole(t, func(t *testing.T, r *walRig) {
		r.run(3)
		r.onlyInWAL(3)
		r.run(2)
		s, stop := r.start()
		defer stop()
		if state, message := r.health(s); state != serverdb.HealthOK || strings.Contains(r.log.String(), "warning") {
			t.Errorf("a notice after an ordinary crash: %s %s\n%s", state, message, r.log)
		}
		name := whose(map[bool]string{true: "a", false: r.role}[r.role == roleSignet])
		if n := strings.Count(r.log.String(), name+": "); n != 1 {
			t.Errorf("%d log lines, want 1:\n%s", n, r.log)
		}
		stop()
		if n := r.holds(r.db, ""); n != 5 {
			t.Errorf("%d of 5 saves", n)
		}
		if n := len(r.copiesOf("crash-wal")); n != 2 || len(r.copiesOf("[ru]*")) != 0 {
			t.Errorf("%d crash copies, want 2", n)
		}
		_, stop = r.start()
		stop()
		if n := len(r.copiesOf("*")); n != 2 {
			t.Errorf("a start after a clean stop made a copy: %d", n)
		}
	})
}

// A crash's log with one damaged byte: SQLite skips it from there on without
// an error, so the start serves fewer saves, and only the kept copy still
// holds the rest (#518). docs/server.md says so beside crash-wal.
func TestWALDamagedAfterACrashIsKept(t *testing.T) {
	for name, at := range map[string]func(wal []byte) int{
		"header": func([]byte) int { return 17 }, // in its salt
		"a frame in the middle": func(wal []byte) int {
			frame := 24 + int(binary.BigEndian.Uint32(wal[8:]))
			return 32 + (len(wal)-32)/frame/2*frame + 24 // its page's first byte
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newWALRig(t, roleSignet)
			s, stop := r.start()
			r.save(s, 2)
			stop()
			r.run(3)
			if alone, both := r.holds(r.db, ""), r.holds(r.db, r.db+"-wal"); alone != 2 || both != 5 {
				t.Fatalf("before: %d saves in the file alone, %d with its -wal, want 2 and 5", alone, both)
			}
			before := copied(t, r.db, "")
			wal, err := os.ReadFile(r.db + "-wal")
			must(t, err)
			flip := func(path string) {
				raw, err := os.ReadFile(path)
				must(t, err)
				raw[at(wal)] ^= 0x10
				must(t, os.WriteFile(path, raw, 0600))
			}
			flip(r.db + "-wal")
			_, stop = r.start()
			stop()
			served := r.holds(r.db, "")
			if served < 2 || served >= 5 {
				t.Errorf("the start served %d saves, want the file's 2 and not all 5", served)
			}
			kept := r.copiesOf("*")
			if len(kept) != 1 || len(r.copiesOf("crash-wal")) != 1 {
				t.Fatalf("kept %v, want one crash copy", kept)
			}
			if n := r.holds(before, kept[0]); n != served {
				t.Errorf("the copy as it is shows %d saves, the start served %d", n, served)
			}
			flip(kept[0])
			if n := r.holds(before, kept[0]); n != 5 {
				t.Errorf("the copy holds %d of 5 saves", n)
			}
		})
	}
}

// killed saves n records, waits until the last write is recorded, and leaves
// the signet's files as a kill does, with one byte of the log's header changed
// if damaged.
func (r *lastRig) killed(n int, damaged bool) {
	r.t.Helper()
	r.save(n)
	want := newestOf(r.live("a"))
	eventually(r.t, 10*time.Second, "the last write recorded", func() bool {
		return slices.Contains(servedRows(r.t, r.s.upkeep), servedRow{"a", want, false})
	})
	leaveAsKilled(r.t, r.db, r.stop)
	if damaged {
		raw, err := os.ReadFile(r.db + "-wal")
		must(r.t, err)
		raw[17] ^= 0x10
		must(r.t, os.WriteFile(r.db+"-wal", raw, 0600))
	}
}

// crashCopies are the signet's crash copies, the oldest first.
func (r *lastRig) crashCopies() []string {
	r.t.Helper()
	found, err := filepath.Glob(r.db + ".crash-wal.*")
	must(r.t, err)
	slices.Sort(found)
	return found
}

// The last write warning names the copy of the damaged log, and neither an
// older nor a newer harmless one, for as long as that copy is there (#518).
func TestWALCopyNamedByTheLastWriteWarning(t *testing.T) {
	const mayHold = "An older write-ahead log may hold what is missing"
	r := newLastRig(t, false)
	r.start()
	r.killed(1, false)
	r.start() // keeps a harmless copy
	r.silent()
	r.killed(2, true)
	// A start that fails before it serves, as with its port taken, makes the
	// copy; the one that finds the write missing makes none.
	failed, err := newServer(r.c, &syncBuffer{}, fastTiming)
	must(t, err)
	failed.Close()
	kept := r.crashCopies()
	r.start()
	if got := r.crashCopies(); !slices.Equal(got, kept) {
		t.Fatalf("kept %v, then %v", kept, got)
	}
	if len(kept) != 2 {
		t.Fatalf("kept %v, want 2 copies", kept)
	}
	lost := kept[1]
	name, _, _ := strings.Cut(strings.TrimPrefix(lost, r.db+"."), ".file-")
	info, err := time.Parse("crash-wal.20060102T150405.000Z", name)
	must(t, err)
	names := func(when string, want bool) {
		t.Helper()
		n := r.notice()
		if n == "" {
			t.Fatalf("%s: no warning", when)
		}
		wants := []string{mayHold, "with " + name + " in its name", "7 days after it was made (" + inUTC(info.Add(7*daily).UnixNano()) + ")"}
		for _, w := range wants {
			if strings.Contains(n, w) != want {
				t.Errorf("%s: %q in the warning is %v, want %v: %s", when, w, !want, want, n)
			}
		}
		if strings.Count(n, "crash-wal") != map[bool]int{true: 1}[want] || strings.Contains(n, filepath.Dir(r.db)) {
			t.Errorf("%s: another copy or a path: %s", when, n)
		}
	}
	names("found", true)

	must(t, os.Rename(lost, lost+".aside"))
	names("moved away", false)
	must(t, os.Rename(lost+".aside", lost))
	r.offset.Store(int64(7*daily - time.Minute))
	names("about to be deleted", false)
	r.offset.Store(0)

	// Another copy that fits: a start that never got to compare.
	other := strings.Replace(lost, name, "crash-wal."+info.Add(-time.Millisecond).Format("20060102T150405.000Z"), 1)
	must(t, os.Link(lost, other))
	names("two fit", false)
	must(t, os.Remove(other))

	for i := range 3 { // later harmless crashes
		r.killed(1, false)
		r.start()
		there := slices.Contains(r.crashCopies(), lost)
		if there != (i < 2) {
			t.Fatalf("after %d more crashes, the copy is there: %v", i+1, there)
		}
		names(fmt.Sprintf("after %d more crashes", i+1), there)
		rows, err := r.s.upkeep.Health(t.Context()) // what a reader gets first
		must(t, err)
		for _, h := range rows {
			if h.Scope == "a" && h.Check == taskLastWrite && strings.Contains(h.Message, name) != there {
				t.Errorf("after %d more crashes, stored: %s", i+1, h.Message)
			}
		}
	}
}

// An older file restored on purpose, with a crash copy from before the missing
// write beside it: that copy can't hold the write, and isn't named.
func TestWALCopyOfAnEarlierCrashIsNotNamed(t *testing.T) {
	r := newLastRig(t, false)
	r.start()
	r.save(1)
	r.stop()
	putBack := r.aside()
	r.start()
	r.killed(1, false)
	r.start()
	r.save(1)
	r.stop()
	putBack()
	r.start()
	if n := r.notice(); n == "" || strings.Contains(n, "crash-wal") || len(r.crashCopies()) != 1 {
		t.Errorf("copies %v; the warning: %s", r.crashCopies(), n)
	}
}

// The database deleted or moved while the server was down, and its only
// backup moved in beside the leftover -wal. The start applies that log to the
// backup, but the documented steps give the old file every save and the
// backup byte for byte, however often the service restarts.
func TestWALOfAFileReplacedWhileDown(t *testing.T) {
	eachRole(t, func(t *testing.T, r *walRig) {
		r.run(9)
		r.onlyInWAL(9)
		old, backup := filepath.Join(t.TempDir(), "old.db"), r.another()
		want, err := os.ReadFile(backup)
		must(t, err)
		must(t, os.Rename(r.db, old))
		must(t, os.Rename(backup, r.db))
		for range 6 {
			s, err := newServer(r.c, &syncBuffer{}, fastTiming)
			if err != nil {
				continue // the old log damaged the new file
			}
			r.kill(func() { s.Close() })
		}
		logs, files := r.copiesOf("replaced-wal"), r.copiesOf("new-file")
		if len(logs) != 1 || len(files) != 1 {
			t.Fatalf("kept %d logs and %d new files, want 1 and 1: %v", len(logs), len(files), r.copiesOf("*"))
		}
		if got, err := os.ReadFile(files[0]); err != nil || !bytes.Equal(got, want) {
			t.Errorf("the backup isn't kept byte for byte (%v)", err)
		}
		if alone, both := r.holds(old, ""), r.holds(old, logs[0]); alone != 0 || both != 9 {
			t.Errorf("the old file holds %d, with its log %d of 9", alone, both)
		}
		r.putServable()
		s, stop := r.start()
		defer stop()
		r.noticed(s, old, "A copy of that log is kept until", "never with the one in use", "without any -wal")
	})
}

// A file replaced during a start, which is refused; then the service's own
// starts, more of them than any limit. The old file and the newest replaced
// copy give every save.
func TestWALKeptThroughARefusedStart(t *testing.T) {
	for _, with := range []string{"another database", "an older copy", "an empty file", "a text file"} {
		t.Run(with, func(t *testing.T) {
			eachRole(t, func(t *testing.T, r *walRig) {
				r.run(9)
				r.onlyInWAL(9)
				old, file := filepath.Join(t.TempDir(), "old.db"), ""
				switch with {
				case "another database":
					file = r.another()
				case "an older copy":
					file = r.older()
				default:
					file = filepath.Join(t.TempDir(), "file")
					must(t, os.WriteFile(file, bytes.Repeat([]byte("text\n"), map[string]int{"a text file": 500}[with]), 0600))
				}
				want := r.role
				if r.role == roleSignet {
					want = "signet a's database"
				}
				if got := r.refusedWhile(func() {
					must(t, os.Rename(r.db, old))
					must(t, os.Rename(file, r.db))
				}); !strings.HasPrefix(got, want+" was replaced") {
					t.Fatalf("the refusal: %s", got)
				}
				for range 6 {
					if s, err := newServer(r.c, &syncBuffer{}, fastTiming); err == nil {
						r.kill(func() { s.Close() })
					}
				}
				logs := r.copiesOf("replaced-wal")
				if len(logs) == 0 {
					t.Fatalf("no replaced copy: %v", r.copiesOf("*"))
				}
				if n := r.holds(old, logs[len(logs)-1]); n != 9 {
					t.Errorf("the old file with the newest log holds %d of 9", n)
				}
				r.putServable()
				s, stop := r.start()
				defer stop()
				r.noticed(s, old, "A copy of that log is kept until")
			})
		})
	}
}

// With a backup: a database file replaced once the server had opened it, while
// another signet upgraded. On 4.1.0 the backup's own connections opened the
// new file by path, wrote the old log into it and deleted the log.
func TestWALWithABackupKeptThroughARefusedStart(t *testing.T) {
	for _, role := range []string{roleSignet, roleServer} {
		for _, with := range []string{"another database", "an empty file"} {
			t.Run(role+", "+with, func(t *testing.T) {
				r := newWALRig(t, role)
				r.run(9)
				g := testfixture.NewServerSignet(t, "gamma")
				r.c.Signets = append(r.c.Signets, SignetConfig{Slug: "b", Database: g.Database, SignetID: g.SignetID})
				r.c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
				signing := os.Getenv(r.c.Backup.SigningKeyEnv)
				identity := os.Getenv(r.c.Backup.IdentityEnv)
				old, file := filepath.Join(t.TempDir(), "old.db"), filepath.Join(t.TempDir(), "file")
				must(t, os.WriteFile(file, nil, 0600))
				if with == "another database" {
					file = r.another()
				}
				want, err := os.ReadFile(file)
				must(t, err)
				needsUpgrade(t, &signetdb.Kind, func(n int) {
					if n != 2 { // signet b's
						return
					}
					if role == roleServer { // a save the first copy can't hold
						db, err := sql.Open("sqlite", "file:"+r.db+"?_pragma=wal_autocheckpoint(0)")
						must(t, err)
						_, err = db.Exec("INSERT INTO client_devices (signet_slug, device_key, device_id) VALUES ('a', 'during', 'device')")
						must(t, errors.Join(err, db.Close()))
						r.keys = append(r.keys, "during")
					}
					must(t, os.Rename(r.db, old))
					must(t, os.Rename(file, r.db))
				})
				name := "server.db"
				if role == roleSignet {
					name = "signet a's database"
				}
				if got := refusedStart(t, r.c); got != name+" was replaced"+startedOver+saysStop+saysMayBe+saysNotYet {
					t.Errorf("the refusal: %s", got)
				}
				if got, err := os.ReadFile(r.db); err != nil || !bytes.Equal(got, want) {
					t.Errorf("the refused start changed the new file (%v)", err)
				}
				if n := r.holds(old, r.db+"-wal"); n != len(r.keys) {
					t.Errorf("after the refusal: %d of %d", n, len(r.keys))
				}
				for range 3 {
					t.Setenv(r.c.Backup.SigningKeyEnv, signing)
					t.Setenv(r.c.Backup.IdentityEnv, identity)
					if s, err := newServer(r.c, &syncBuffer{}, fastTiming); err == nil {
						s.Close()
					}
				}
				logs := r.copiesOf("replaced-wal")
				if len(logs) == 0 {
					t.Fatalf("no replaced copy: %v", r.copiesOf("*"))
				}
				if n := r.holds(old, logs[len(logs)-1]); n != len(r.keys) {
					t.Errorf("after the restarts: %d of %d", n, len(r.keys))
				}
			})
		}
	}
}

// upkeep.db replaced once it was upgraded doesn't refuse the start (#501).
// The copy that start made is still the replaced file's.
func TestWALOfAFileReplacedDuringAStartThatServes(t *testing.T) {
	r := newWALRig(t, roleUpkeep)
	r.run(9)
	old := filepath.Join(t.TempDir(), "old.db")
	needsUpgrade(t, &serverdb.Kind, func(n int) {
		if n == 2 { // server.db upgrades first
			must(t, os.Rename(r.db, old))
			must(t, os.Rename(r.another(), r.db))
		}
	})
	s, stop := r.start()
	defer stop()
	logs := r.copiesOf("replaced-wal")
	if len(logs) != 1 || r.holds(old, logs[0]) != 9 {
		t.Fatalf("the old file's log isn't kept: %v", r.copiesOf("*"))
	}
	if state, message := r.health(s); state != serverdb.HealthWarn || !strings.Contains(message, "A copy of that log is kept until") {
		t.Errorf("the notice: %s %s", state, message)
	}
}

// H1: the old file holds every save after a clean stop, and an ordinary copy
// from before most of them is still there. It isn't offered: the steps end
// with the old file alone.
func TestWALOutdatedCopyIsNotOffered(t *testing.T) {
	eachRole(t, func(t *testing.T, r *walRig) {
		r.run(2)
		s, stop := r.start() // copies the first two
		r.save(s, 5)
		stop()
		old := filepath.Join(t.TempDir(), "old.db")
		r.refusedWhile(func() {
			must(t, os.Rename(r.db, old))
			must(t, os.Rename(r.another(), r.db))
		})
		if r.role == roleSignet {
			must(t, os.Remove(r.db))
			must(t, os.Rename(r.pristine, r.db))
		}
		s, stop = r.start()
		defer stop()
		if stale := r.copiesOf("crash-wal"); len(stale) != 1 {
			t.Fatalf("the outdated copy: %v", r.copiesOf("*"))
		}
		best := r.holds(old, "")
		if best != 7 {
			t.Errorf("the old file alone holds %d of 7", best)
		}
		for _, log := range r.copiesOf("replaced-wal") {
			if n := r.holds(old, log); n != 7 {
				t.Errorf("an offered copy shows %d of 7 saves", n)
			}
		}
		r.noticed(s, old)
	})
}

// A folder copied or moved with its -wal is served with every save.
func TestWALInACopiedFolder(t *testing.T) {
	for _, flags := range []string{"-R", "-Rp"} {
		t.Run("cp "+flags, func(t *testing.T) {
			eachRole(t, func(t *testing.T, r *walRig) {
				r.run(3)
				to := t.TempDir()
				for from, dest := range map[string]*string{r.c.StateDir: &r.c.StateDir, filepath.Dir(r.c.Signets[0].Database): nil} {
					base := filepath.Join(to, filepath.Base(from)+map[bool]string{true: "-state", false: "-signet"}[dest != nil])
					if out, err := exec.Command("cp", flags, from, base).CombinedOutput(); err != nil {
						t.Fatalf("cp: %v %s", err, out)
					}
					r.db = strings.Replace(r.db, from+string(filepath.Separator), base+string(filepath.Separator), 1)
					if dest != nil {
						*dest = base
					} else {
						r.c.Signets[0].Database = filepath.Join(base, filepath.Base(r.c.Signets[0].Database))
					}
				}
				s, stop := r.start()
				defer stop()
				if state, message := r.health(s); state != serverdb.HealthOK {
					t.Errorf("a notice: %s", message)
				}
				if n := len(r.copiesOf("unsure-wal")); n != 1 {
					t.Errorf("%d unsure copies, want 1: %v", n, r.copiesOf("*"))
				}
				stop()
				if n := r.holds(r.db, ""); n != 3 {
					t.Errorf("%d of 3 saves", n)
				}
			})
		})
	}
}

// Every copy is on disk before the start opens any database, and a copy that
// fails doesn't stop a start after a crash.
func TestWALCopiedBeforeAnyOpen(t *testing.T) {
	r := newWALRig(t, roleSignet)
	r.run(3)
	dbs := []string{r.c.ServerDB(), r.c.UpkeepDB(), r.db}
	looked := false
	write := func(s *Server) { // so each database's -wal holds something
		for _, db := range []*sqlstore.DB{s.state.DB, s.upkeep.DB} {
			_, err := db.Writer.Exec("INSERT INTO client_devices (signet_slug, device_key, device_id) VALUES ('a', hex(randomblob(8)), 'device')")
			must(t, err)
		}
	}
	s, stop := r.start()
	r.save(s, 1)
	write(s)
	r.kill(stop)
	for _, f := range r.copiesOf("*") {
		must(t, os.Remove(f))
	}
	for _, db := range dbs[:2] {
		found, _ := filepath.Glob(db + ".crash-wal.*")
		for _, f := range found {
			must(t, os.Remove(f))
		}
	}
	restore := sqlstore.SetBeforeConnect(func(string) {
		if looked {
			return
		}
		looked = true
		for _, db := range dbs {
			if found, _ := filepath.Glob(db + ".crash-wal.*"); len(found) != 1 {
				t.Errorf("%s: %d copies at the first open", filepath.Base(db), len(found))
			}
		}
	})
	s, stop = r.start()
	restore()
	r.save(s, 1)
	write(s)
	r.kill(stop)
	if !looked {
		t.Fatal("no open was seen")
	}
	defer sqlstore.FailLeftoverCopies()()
	_, stop = r.start()
	if n := strings.Count(r.log.String(), "no copy of its write-ahead log kept: too little free space"); n != 3 || strings.Contains(r.log.String(), "warning") {
		t.Errorf("%d failures logged:\n%s", n, r.log)
	}
	stop()
	if n := r.holds(r.db, ""); n != 5 {
		t.Errorf("%d of 5 saves", n)
	}
	if n := len(r.copiesOf("*")); n != 1 {
		t.Errorf("%d copies, want the older one", n)
	}
}

// Copies go at their age while the server keeps running.
func TestWALCopiesExpireWithoutARestart(t *testing.T) {
	r := newWALRig(t, roleSignet)
	r.run(1)
	s, err := newServer(r.c, &syncBuffer{}, fastTiming) // no loop reads the clock
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	task := false
	for _, x := range s.tasks() {
		task = task || x.Name == taskLeftover && x.Scope == "a" && x.Every <= daily
	}
	if !task || len(r.copiesOf("crash-wal")) != 1 {
		t.Fatalf("task %v, copies %v", task, r.copiesOf("*"))
	}
	at := time.Now().Add(6 * daily)
	s.clock = func() time.Time { return at }
	r.health(s)
	if len(r.copiesOf("crash-wal")) != 1 {
		t.Error("a copy went early")
	}
	at = at.Add(daily + time.Minute)
	r.health(s)
	if len(r.copiesOf("*")) != 0 {
		t.Error("a copy outlived its 7 days")
	}
}

// A signet's file replaced after the copies were made and before the signet's
// own first open, while server.db upgrades. The start fails for a reason of the
// new file's own; the log is still kept as the old file's, with the notice.
func TestWALOfAFileReplacedBeforeItsOwnOpen(t *testing.T) {
	for _, with := range []string{"another database", "an empty file"} {
		t.Run(with, func(t *testing.T) {
			r := newWALRig(t, roleSignet)
			r.run(9)
			old, file := filepath.Join(t.TempDir(), "old.db"), filepath.Join(t.TempDir(), "file")
			must(t, os.WriteFile(file, nil, 0600))
			if with == "another database" {
				file = r.another()
			}
			needsUpgrade(t, &serverdb.Kind, once(func() {
				must(t, os.Rename(r.db, old))
				must(t, os.Rename(file, r.db))
			}))
			for range 3 {
				refusedStart(t, r.c)
			}
			logs := r.copiesOf("replaced-wal")
			if len(logs) != 1 || r.holds(old, logs[0]) != 9 {
				t.Fatalf("the old file's log isn't offered: %v", r.copiesOf("*"))
			}
			r.putServable()
			s, stop := r.start()
			defer stop()
			r.noticed(s, old, "A copy of that log is kept until")
		})
	}
}

// The replaced file is put back with its log and served; a later, intended
// restore isn't warned of, and the old copy, now behind the file, isn't offered.
func TestWALCopyOfAFileServedAgain(t *testing.T) {
	eachRole(t, func(t *testing.T, r *walRig) {
		r.run(9)
		old := filepath.Join(t.TempDir(), "old.db")
		r.refusedWhile(func() {
			must(t, os.Rename(r.db, old))
			must(t, os.Rename(r.another(), r.db))
		})
		must(t, os.Rename(old, r.db))
		s, stop := r.start()
		r.save(s, 2)
		stop()
		if n := r.holds(r.db, ""); n != 11 {
			t.Fatalf("%d of 11 saves", n)
		}
		r.putServable()
		s, stop = r.start()
		defer stop()
		if state, message := r.health(s); state != serverdb.HealthOK || len(r.copiesOf("replaced-wal")) != 0 {
			t.Errorf("a stale copy is offered: %s %s %v", state, message, r.copiesOf("*"))
		}
	})
}

// A session start names the check from the first minute after a start, and
// says nothing of a recovery once the copies are gone.
func TestWALNoticeAtASessionStart(t *testing.T) {
	r := newWALRig(t, roleSignet)
	r.run(3)
	old := filepath.Join(t.TempDir(), "old.db")
	must(t, os.Rename(r.db, old))
	must(t, os.Rename(r.pristine, r.db))
	s, stop := r.start()
	defer stop()
	g := s.signets[r.c.mcpPath("a")]
	lines := func() (out string) {
		notices, _ := g.startNotices(t.Context(), Client{ID: "c1"}, ContextInput{})
		for _, n := range notices {
			out += n.text + "\n"
			if n.spend != nil {
				g.server.observations.mu.Lock()
				n.spend(g.server.observations)
				g.server.observations.mu.Unlock()
			}
		}
		return out
	}
	eventually(t, 10*time.Second, "the session start warns", func() bool { return strings.Contains(lines(), taskLeftover) })
	for _, f := range r.copiesOf("*") {
		must(t, os.Remove(f))
	}
	h := s.leftoverHealth("a")
	must(t, s.upkeep.SetHealth(t.Context(), "a", taskLeftover, h.State, h.Message, time.Now().UnixNano()))
	if got := lines(); h.State != serverdb.HealthOK || strings.Contains(got, taskLeftover) {
		t.Errorf("%s; the session start says: %s", h.State, got)
	}
}

// A replacement's record is written at that database's own open: a start
// refused over server.db before that leaves a signet's as it was.
func TestWALRecordWaitsForTheSignetsOpen(t *testing.T) {
	r := newWALRig(t, roleSignet)
	r.run(3)
	record := filepath.Join(r.c.StateDir, "leftover-signet-a.json")
	was, err := os.ReadFile(record)
	must(t, err)
	must(t, os.Rename(r.db, filepath.Join(t.TempDir(), "old.db")))
	must(t, os.Rename(r.pristine, r.db))
	server := newWALRig(t, roleServer).another()
	needsUpgrade(t, &serverdb.Kind, once(func() {
		must(t, os.Rename(r.c.ServerDB(), filepath.Join(t.TempDir(), "server.db")))
		must(t, os.Rename(server, r.c.ServerDB()))
	}))
	if got := refusedStart(t, r.c); !strings.HasPrefix(got, "server.db was replaced") {
		t.Fatalf("the refusal: %s", got)
	}
	if now, err := os.ReadFile(record); err != nil || !bytes.Equal(now, was) {
		t.Errorf("the record changed before the signet was opened (%v)", err)
	}
	if len(r.copiesOf("replaced-wal")) != 1 || len(r.copiesOf("new-file")) != 1 {
		t.Errorf("kept %v", r.copiesOf("*"))
	}
}
