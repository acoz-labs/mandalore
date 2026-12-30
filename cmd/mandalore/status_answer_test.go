package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
)

// What server status makes of the answers it gets, from a stand-in for the
// server's socket, and of servers that never started or share a state_dir
// (#508).

const notChecked = "Not checked for this answer: "

type answerFinding struct {
	File   string `json:"file"`
	Change string `json:"change"`
}

type answerDB struct {
	Scope    string          `json:"scope"`
	Database string          `json:"database"`
	Path     string          `json:"path"`
	Findings []answerFinding `json:"findings"`
	Unarmed  bool            `json:"unarmed,omitempty"`
}

type answer struct {
	Version   int        `json:"version"`
	CheckedAt int64      `json:"checked_at"`
	Databases []answerDB `json:"databases"`
}

// clean is a whole answer that finds nothing.
func clean(s scene) answer {
	return answer{1, time.Now().UnixNano(), []answerDB{
		{Scope: "primary", Database: "signet", Path: s.signet(), Findings: []answerFinding{}},
		{Scope: "server", Database: "server.db", Path: s.server(), Findings: []answerFinding{}},
		{Scope: "server", Database: "upkeep.db", Path: s.upkeep(), Findings: []answerFinding{}},
	}}
}

// found is a whole answer with one finding on the signet.
func found(s scene, file, change string) answer {
	a := clean(s)
	a.Databases[0].Findings = []answerFinding{{file, change}}
	return a
}

func encoded(a answer) string {
	raw, _ := json.Marshal(a)
	return string(raw) + "\n"
}

// stoppedScene is the files of a server that ran, recorded an ok and stopped.
func stoppedScene(t *testing.T) scene {
	t.Helper()
	s, r, _, _ := fileScene(t)
	settled(t, s)
	r.end(syscall.SIGTERM)
	return s
}

// answers stands in for the server: the nth question gets the nth reply, and
// later ones the last. A nil reply never comes. It returns the count asked.
func answers(t *testing.T, s scene, replies ...func() string) *atomic.Int32 {
	t.Helper()
	path := filepath.Join(s.dir, "state", "live-check.sock")
	_ = os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	asked := &atomic.Int32{}
	end := make(chan struct{})
	t.Cleanup(func() { close(end); l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			n := int(asked.Add(1))
			go func() {
				defer c.Close()
				reply := replies[min(n, len(replies))-1]
				if reply == nil {
					<-end
					return
				}
				_, _ = io.WriteString(c, reply())
			}()
		}
	}()
	return asked
}

func always(text string) func() string { return func() string { return text } }

// An answer counts only when it is whole, of a known version, names every
// database at its path and holds only known words.
func TestStatusCountsOnlyAWholeAnswer(t *testing.T) {
	s := stoppedScene(t)
	with := func(change func(a *answer)) string {
		a := clean(s)
		change(&a)
		return encoded(a)
	}
	without := func(i int) string {
		return with(func(a *answer) { a.Databases = append(a.Databases[:i:i], a.Databases[i+1:]...) })
	}
	const (
		expected = "If the server was stopped on purpose or hasn't started yet, this is expected"
		running  = "Don't stop the server or move any file, and run this again."
		closed   = "the server closed the question without a full answer"
		unknown  = "the server's answer holds something this version doesn't know"
		config   = "the running server doesn't hold every database in this configuration"
	)
	whole := encoded(clean(s))
	for name, c := range map[string]struct{ reply, reason, next string }{
		"empty":           {"", closed, expected},
		"cut off":         {whole[:len(whole)/2], closed, expected},
		"another version": {with(func(a *answer) { a.Version = 2 }), unknown, running},
		"unknown change":  {encoded(found(s, "database", "turned to stone")), unknown, running},
		"unknown file":    {encoded(found(s, "journal", "deleted")), unknown, running},
		"no signet":       {without(0), config, running},
		"no server.db":    {without(1), config, running},
		"no upkeep.db":    {without(2), config, running},
		"another path":    {with(func(a *answer) { a.Databases[0].Path += ".elsewhere" }), config, running},
	} {
		t.Run(name, func(t *testing.T) {
			asked := answers(t, s, always(c.reply))
			for _, scope := range []string{"primary", "server"} {
				row := filesRowOf(t, s, scope)
				if row.State != "warn" || !strings.HasPrefix(row.Message, notChecked+c.reason) || !strings.Contains(row.Message, c.next) {
					t.Errorf("%s: %+v", scope, row)
				}
			}
			if n := asked.Load(); n != 2 {
				t.Errorf("%d questions in two runs: an answer that doesn't count is not followed by another", n)
			}
		})
	}
	t.Run("whole", func(t *testing.T) {
		asked := answers(t, s, always(whole))
		if row := filesRow(t, s); row.State != "ok" || asked.Load() != 2 {
			t.Errorf("%d questions: %+v", asked.Load(), row)
		}
	})
	t.Run("couldn't be checked", func(t *testing.T) {
		a := found(s, "database", "couldn't be checked")
		a.Databases[0].Unarmed = true
		answers(t, s, always(encoded(a)))
		if row := filesRow(t, s); row.State != "fail" || !strings.Contains(row.Message, "couldn't arm its check") {
			t.Errorf("%+v", row)
		}
	})
}

// Status asks again after reading, and repeats while the answers differ.
func TestStatusRepeatsUntilTwoAnswersAgree(t *testing.T) {
	s := stoppedScene(t)
	ok, replaced := always(encoded(clean(s))), always(encoded(found(s, "database", "replaced")))
	unchecked := always(encoded(found(s, "database", "unchecked")))
	t.Run("a change after the first answer", func(t *testing.T) {
		asked := answers(t, s, ok, replaced)
		if row := filesRow(t, s); row.State != "fail" || row.Message != replacedMessage || asked.Load() != 3 {
			t.Errorf("%d questions: %+v", asked.Load(), row)
		}
	})
	t.Run("a finding that clears", func(t *testing.T) {
		asked := answers(t, s, unchecked, ok)
		if row := filesRow(t, s); row.State != "ok" || asked.Load() != 3 {
			t.Errorf("%d questions: %+v", asked.Load(), row)
		}
	})
	t.Run("answers that never agree", func(t *testing.T) {
		flip := []func() string{}
		for range 20 {
			flip = append(flip, unchecked, ok)
		}
		asked := answers(t, s, flip...)
		row := filesRow(t, s)
		if row.State == "ok" || asked.Load() > 5 {
			t.Errorf("%d questions: %+v", asked.Load(), row)
		}
	})
	t.Run("no second answer", func(t *testing.T) {
		asked := answers(t, s, ok, always(""))
		if row := filesRow(t, s); row.State != "warn" || !strings.HasPrefix(row.Message, notChecked) || asked.Load() != 2 {
			t.Errorf("%d questions: %+v", asked.Load(), row)
		}
	})
	t.Run("a change, then no second answer", func(t *testing.T) {
		answers(t, s, replaced, always(""))
		if row := filesRow(t, s); row.State != "fail" || !strings.Contains(row.Message, replacedMessage) {
			t.Errorf("%+v", row)
		}
	})
	t.Run("different answers, then silence", func(t *testing.T) {
		answers(t, s, unchecked, ok, nil)
		if row := filesRow(t, s); row.State != "warn" || !strings.HasPrefix(row.Message, notChecked+"the server's answers kept changing") {
			t.Errorf("%+v", row)
		}
	})
	t.Run("silence", func(t *testing.T) {
		asked := answers(t, s, nil)
		began := time.Now()
		row := filesRow(t, s)
		if took := time.Since(began); took < 9*time.Second || took > 20*time.Second || asked.Load() != 1 {
			t.Errorf("%d questions in %v", asked.Load(), took)
		}
		if row.State != "warn" || !strings.HasPrefix(row.Message, notChecked+"the server didn't answer within 10 seconds") {
			t.Errorf("%+v", row)
		}
	})
}

// A file put at the path between the first answer and the read: the error from
// reading it gives way to the second answer's advice.
func TestStatusKeepsAReadErrorBack(t *testing.T) {
	s := stoppedScene(t)
	other := filepath.Join(s.dir, "another.db")
	runProgram(t, "", "signet", "create", "--to", other, "--name", "Other", "--device-label", "Other server")
	put(t, other, s.signet())
	asked := answers(t, s, always(encoded(clean(s))), always(encoded(found(s, "database", "replaced"))))
	if row := filesRow(t, s); row.State != "fail" || row.Message != replacedMessage || asked.Load() != 3 {
		t.Errorf("%d questions: %+v", asked.Load(), row)
	}
}

// Before a server's first start status says the files weren't checked, that
// this is expected, and that no earlier check is known.
func TestStatusBeforeTheFirstStart(t *testing.T) {
	s := scene{embedtest.ShortDir(t)}
	if err := os.MkdirAll(filepath.Dir(s.signet()), 0700); err != nil {
		t.Fatal(err)
	}
	made := runProgram(t, "", "signet", "create", "--to", s.signet(), "--name", "Example", "--device-label", "Example server")
	s.write(t, freeAddress(t), made.out.Result.(map[string]any)["signet_id"].(string))
	for _, scope := range []string{"primary", "server"} {
		row := filesRowOf(t, s, scope)
		for _, part := range []string{notChecked + "no server answered", "No earlier check is known.", "or hasn't started yet, this is expected"} {
			if row.State != "warn" || !strings.Contains(row.Message, part) {
				t.Errorf("%s lacks %q: %+v", scope, part, row)
			}
		}
	}
	if _, err := os.Lstat(filepath.Join(s.dir, "state")); !os.IsNotExist(err) {
		t.Errorf("status made the state folder: %v", err)
	}
}

// Of two servers on one state_dir the last started answers, and the first
// one's stop leaves it its socket.
func TestTwoServersOnOneStateFolder(t *testing.T) {
	s, first, _, _ := fileScene(t)
	socket := filepath.Join(s.dir, "state", "live-check.sock")
	before, err := os.Lstat(socket)
	if err != nil {
		t.Fatal(err)
	}
	address := freeAddress(t)
	second := filepath.Join(s.dir, "second.json")
	if err := os.WriteFile(second, []byte(strings.ReplaceAll(string(mustRead(t, s.config())), first.address, address)), 0600); err != nil {
		t.Fatal(err)
	}
	r := serveScene(t, second)
	after, err := os.Lstat(socket)
	if err != nil || os.SameFile(before, after) {
		t.Fatalf("the second server didn't take the socket: %v", err)
	}
	first.end(syscall.SIGTERM)
	if now, err := os.Lstat(socket); err != nil || !os.SameFile(after, now) {
		t.Fatalf("the first server's stop took the second one's socket: %v", err)
	}
	if row := filesRow(t, s); row.State != "ok" {
		t.Errorf("%+v", row)
	}
	r.end(syscall.SIGTERM)
	if _, err := os.Lstat(socket); !os.IsNotExist(err) {
		t.Errorf("the last server left its socket at a clean stop: %v", err)
	}
}

// held is a file as status must leave it: which file, and its bytes.
func held(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "absent"
	}
	if err != nil {
		t.Fatal(err)
	}
	raw := mustRead(t, path)
	if strings.HasSuffix(path, "-shm") && len(raw) >= 120 {
		// SQLite's read marks: the server's own reads move them, the
		// check's one page included.
		clear(raw[100:120])
	}
	return fmt.Sprintf("%d %x", info.Sys().(*syscall.Stat_t).Ino, raw)
}

// Status finds every change to each of the three databases at once, and
// leaves the changed database's files alone.
func TestStatusLeavesChangedFilesAlone(t *testing.T) {
	names := map[string]string{"signet": "this signet's database", "server.db": "server.db", "upkeep.db": "upkeep.db"}
	for role, whose := range names {
		for change, said := range map[string]string{"replaced": "its database was replaced", "log replaced": "its write-ahead log was replaced", "shm deleted": "its shared-memory file was deleted"} {
			t.Run(role+" "+change, func(t *testing.T) {
				s, _, _, _ := fileScene(t)
				settled(t, s)
				db, scope := map[string]string{"signet": s.signet(), "server.db": s.server(), "upkeep.db": s.upkeep()}[role], "server"
				if role == "signet" {
					scope = "primary"
				}
				changed := db
				switch change {
				case "replaced":
					put(t, db, db)
				case "log replaced":
					changed = db + "-wal"
					put(t, changed, changed)
				case "shm deleted":
					changed = db + "-shm"
					if err := os.Remove(changed); err != nil {
						t.Fatal(err)
					}
				}
				// The server goes on writing upkeep.db itself, so only the
				// changed path, which it no longer holds, is compared there.
				paths := []string{changed}
				if role != "upkeep.db" {
					paths = []string{db, db + "-wal", db + "-shm"}
				}
				var before []string
				for _, p := range paths {
					before = append(before, held(t, p))
				}
				row := filesRowOf(t, s, scope)
				if row.State != "fail" || !strings.Contains(row.Message, "Recent saves to "+whose+" are at risk: "+said+" while the server held it open") {
					t.Errorf("%+v", row)
				}
				for i, p := range paths {
					if held(t, p) != before[i] {
						t.Errorf("status changed %s", filepath.Base(p))
					}
				}
			})
		}
	}
}

// A socket left by a kill, and one that isn't a server's, stop nothing.
func TestALeftSocketIsReplaced(t *testing.T) {
	s, r, _, _ := fileScene(t)
	settled(t, s)
	socket := filepath.Join(s.dir, "state", "live-check.sock")
	r.end(syscall.SIGKILL)
	if info, err := os.Lstat(socket); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("a killed server left no socket: %v", err)
	}
	if row := filesRow(t, s); row.State != "warn" || !regexp.MustCompile(`The last check, at \d{4}-`).MatchString(row.Message) {
		t.Errorf("beside a left socket: %+v", row)
	}
	r = serveScene(t, s.config())
	if row := filesRow(t, s); row.State != "ok" {
		t.Errorf("after the next start: %+v", row)
	}
	r.end(syscall.SIGTERM)
	if err := os.WriteFile(socket, []byte("not a socket"), 0600); err != nil {
		t.Fatal(err)
	}
	r = serveScene(t, s.config())
	if row := filesRow(t, s); row.State != "warn" {
		t.Errorf("a file at the socket's path: %+v", row)
	}
	r.end(syscall.SIGTERM)
	if got := string(mustRead(t, socket)); got != "not a socket" {
		t.Errorf("the server changed a file that isn't its socket: %q", got)
	}
}

// A socket left in the state folder, and one copied beside a signet, stop no
// command that reads, copies or restores what is there.
func TestALeftSocketStopsNoCommand(t *testing.T) {
	l := crashed(t)
	base := embedtest.ShortDir(t)
	s := scene{filepath.Join(base, "s")}
	copyTree(t, l.dir, s.dir)
	s.write(t, freeAddress(t), l.signetID)
	leave := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "live-check.sock")
		_ = os.Remove(path)
		sock, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		sock.SetUnlinkOnClose(false)
		sock.Close()
	}
	// A server with a backup, so there is something to restore.
	r := serveScene(t, s.backup())
	r.end(syscall.SIGTERM)
	folder := filepath.Join(base, "folder")
	for _, dir := range []string{filepath.Join(s.dir, "state"), filepath.Dir(s.signet()), folder, filepath.Join(base, "restored")} {
		leave(dir)
	}
	for _, c := range reportCommands() {
		if c.name == "backup drill" {
			c.fails = false // this scene has a backup
		}
		c.check(t, l.run(t, c, s), "")
	}
	for _, args := range [][]string{
		{"backup", "restore", "--config", s.backup(), "--stream", "primary", "--to", filepath.Join(base, "restored")},
		{"adopt", "add", "--config", s.config(), "--id", "pushed-notes", "--name", "Pushed", "--description", "Synthetic", "--adapter", "push"},
	} {
		if got := runProgram(t, "", args...); got.code != 0 {
			t.Errorf("%v: %s", args[:2], got.stdout)
		}
	}
	r = serveScene(t, s.config())
	r.save("After a left socket")
	if row := filesRow(t, s); row.State != "ok" {
		t.Errorf("%+v", row)
	}
	r.end(syscall.SIGTERM)
}
