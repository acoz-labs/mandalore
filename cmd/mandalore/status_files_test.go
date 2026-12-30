package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
)

// server status beside a running server, both as processes of their own,
// asked at once after a database's files changed (#508).

// fileScene is a running server with saves in its log, an older copy of its
// signet and another signet's file.
func fileScene(t *testing.T) (s scene, r *running, older, other string) {
	t.Helper()
	s = scene{embedtest.ShortDir(t)} // a socket's path is short
	if err := os.MkdirAll(filepath.Dir(s.signet()), 0700); err != nil {
		t.Fatal(err)
	}
	made := runProgram(t, "", "signet", "create", "--to", s.signet(), "--name", "Example", "--device-label", "Example server")
	s.write(t, freeAddress(t), made.out.Result.(map[string]any)["signet_id"].(string))
	older, other = filepath.Join(s.dir, "older.db"), filepath.Join(s.dir, "other.db")
	runProgram(t, "", "signet", "create", "--to", other, "--name", "Other", "--device-label", "Other server")
	r = serveScene(t, s.config())
	r.save("In both copies")
	r.end(syscall.SIGTERM)
	copyOver(t, s.signet(), older)
	r = serveScene(t, s.config())
	r.save("Only in the newer copy")
	return s, r, older, other
}

// replacedMessage is the server's whole message for a replaced signet.db, as
// its check each minute records it.
const replacedMessage = "Recent saves to this signet's database are at risk: its database was replaced while the server held it open. " +
	"A clean stop won't keep them, and the backup stopped at the change: another program that opens the file now at the path would write into the server's write-ahead log. Don't open the database with any program, and don't SIGKILL the server or reboot the machine. Stop the server cleanly (SIGTERM, allowing 60 seconds), move the file now at the path aside with the -wal and -shm files beside it, and restore the stream with mandalore backup restore, which holds the saves up to the change." +
	" See \"A deleted, replaced or moved database file\" in docs/server.md."

type fileRow struct {
	State   string `json:"state"`
	Message string `json:"message"`
}

// filesRow is the signet's database files row in one run of server status.
func filesRow(t *testing.T, s scene) fileRow {
	t.Helper()
	return filesRowOf(t, s, "primary")
}

// filesRowOf is one scope's: the signet's, or the server's own databases'.
func filesRowOf(t *testing.T, s scene, slug string) fileRow {
	t.Helper()
	got := runProgram(t, "", "server", "status", "--config", s.config())
	if got.code != 0 {
		t.Fatalf("server status: exit %d: %s", got.code, got.stdout)
	}
	raw, _ := json.Marshal(got.out.Result)
	var streams []struct {
		Slug   string `json:"slug"`
		Health []struct {
			Check string `json:"check"`
			fileRow
		} `json:"health"`
	}
	if err := json.Unmarshal(raw, &streams); err != nil {
		t.Fatal(err)
	}
	for _, st := range streams {
		for _, h := range st.Health {
			if st.Slug == slug && h.Check == "database files" {
				return h.fileRow
			}
		}
	}
	t.Fatalf("no database files row: %s", got.stdout)
	return fileRow{}
}

// settled waits until the server's own check has recorded its first result,
// so an "ok" is there to be repeated.
func settled(t *testing.T, s scene) {
	t.Helper()
	live := filepath.Join(s.dir, "state", "live-check.json")
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(live); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the server's first check never ran")
		}
	}
	time.Sleep(500 * time.Millisecond) // its row in upkeep.db follows
}

func TestStatusChecksTheFilesForItsAnswer(t *testing.T) {
	remove := func(suffix string) func(*testing.T, scene, string, string) {
		return func(t *testing.T, s scene, _, _ string) {
			if err := os.Remove(s.signet() + suffix); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, c := range map[string]struct {
		change func(t *testing.T, s scene, older, other string)
		says   []string // nil: ok
	}{
		"untouched": {change: func(*testing.T, scene, string, string) {}},
		"older copy": {func(t *testing.T, s scene, older, _ string) { put(t, older, s.signet()) },
			[]string{"its database was replaced while the server held it open", "Don't open the database with any program"}},
		"another signet": {func(t *testing.T, s scene, _, other string) { put(t, other, s.signet()) },
			[]string{"its database was replaced while the server held it open", "Don't open the database with any program"}},
		"log replaced": {func(t *testing.T, s scene, _, _ string) { put(t, s.signet()+"-wal", s.signet()+"-wal") },
			[]string{"its write-ahead log was replaced while the server held it open", "Don't SIGKILL the server"}},
		"shm deleted":      {remove("-shm"), []string{"its shared-memory file was deleted while the server held it open", "Don't SIGKILL the server"}},
		"log deleted":      {remove("-wal"), []string{"its write-ahead log was deleted while the server held it open", "Don't SIGKILL the server"}},
		"database deleted": {remove(""), []string{"its database was deleted while the server held it open", "Don't stop the server yet"}},
		"database moved": {func(t *testing.T, s scene, _, _ string) {
			if err := os.Rename(s.signet(), s.signet()+".moved"); err != nil {
				t.Fatal(err)
			}
		}, []string{"its database was moved away while the server held it open", "Move the database file back"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, older, other := fileScene(t)
			settled(t, s)
			c.change(t, s, older, other)
			row := filesRow(t, s)
			if c.says == nil {
				if row.State != "ok" {
					t.Errorf("%+v", row)
				}
				return
			}
			if row.State != "fail" {
				t.Errorf("state %q: %s", row.State, row.Message)
			}
			if (name == "older copy" || name == "another signet") && row.Message != replacedMessage {
				t.Errorf("not the whole advice for a replaced file: %s", row.Message)
			}
			for _, part := range c.says {
				if !strings.Contains(row.Message, part) {
					t.Errorf("lacks %q: %s", part, row.Message)
				}
			}
		})
	}
}

// Another signet's file is refused with exit 1 when no server runs, and so is
// a wrong signet_id, beside a running server too.
func TestStatusRefusesAnotherSignet(t *testing.T) {
	refused := func(t *testing.T, config string) {
		t.Helper()
		got := runProgram(t, "", "server", "status", "--config", config)
		if got.code != 1 || got.message() != "signet primary: database holds another signet" {
			t.Errorf("exit %d: %s", got.code, got.stdout)
		}
	}
	s, r, _, other := fileScene(t)
	settled(t, s)
	raw := string(mustRead(t, s.config()))
	id := regexp.MustCompile(`"signet_id":"([^"]+)"`).FindStringSubmatch(raw)
	made := runProgram(t, "", "signet", "create", "--to", filepath.Join(s.dir, "third.db"), "--name", "Third", "--device-label", "Third server")
	wrong := filepath.Join(s.dir, "wrong.json")
	if err := os.WriteFile(wrong, []byte(strings.ReplaceAll(raw, id[1], made.out.Result.(map[string]any)["signet_id"].(string))), 0600); err != nil {
		t.Fatal(err)
	}
	t.Run("wrong signet_id, running", func(t *testing.T) { refused(t, wrong) })
	r.end(syscall.SIGTERM)
	t.Run("wrong signet_id, stopped", func(t *testing.T) { refused(t, wrong) })
	put(t, other, s.signet())
	t.Run("another file, stopped", func(t *testing.T) { refused(t, s.config()) })
}

// A finding the server recorded before it froze or was killed is still shown,
// with its advice and exit 0, rather than the bare mismatch.
func TestStatusKeepsARecordedFinding(t *testing.T) {
	for name, sig := range map[string]syscall.Signal{"killed": syscall.SIGKILL, "frozen": syscall.SIGSTOP} {
		t.Run(name, func(t *testing.T) {
			t.Parallel() // a frozen server takes 10 seconds each time
			s, r, _, other := fileScene(t)
			settled(t, s)
			put(t, other, s.signet())
			if sig == syscall.SIGSTOP {
				if err := r.cmd.Process.Signal(sig); err != nil {
					t.Fatal(err)
				}
			} else {
				r.end(sig)
			}
			// What the minute's check records; waiting for it takes a minute.
			live := filepath.Join(s.dir, "state", "live-check.json")
			var report map[string]any
			if err := json.Unmarshal(mustRead(t, live), &report); err != nil {
				t.Fatal(err)
			}
			report["written_at"] = time.Now().UnixNano()
			report["findings"] = []any{map[string]any{"scope": "primary", "database": "signet", "findings": []any{map[string]string{"file": "database", "change": "replaced"}}}}
			raw, _ := json.Marshal(report)
			if err := os.WriteFile(live, raw, 0600); err != nil {
				t.Fatal(err)
			}
			row := filesRow(t, s)
			// Once the record is too old to keep the database unopened, the
			// error for another signet's file still says what it holds.
			report["written_at"] = time.Now().Add(-time.Hour).UnixNano()
			raw, _ = json.Marshal(report)
			if err := os.WriteFile(live, raw, 0600); err != nil {
				t.Fatal(err)
			}
			got := runProgram(t, "", "server", "status", "--config", s.config())
			if sig == syscall.SIGKILL { // the log left beside the other file refuses first (#514)
				if got.code != 1 || strings.Contains(got.stdout, "found no change") {
					t.Errorf("with an old record: exit %d: %s", got.code, got.stdout)
				}
			} else if got.code != 1 || strings.Contains(got.stdout, "found no change") || got.out.Error == nil ||
				!strings.Contains(got.out.Error.Message, "database holds another signet. "+notChecked) || !strings.HasSuffix(got.out.Error.Message, replacedMessage) {
				t.Errorf("with an old record: exit %d: %s", got.code, got.stdout)
			}
			if row.State != "fail" || !strings.HasPrefix(row.Message, notChecked) || !strings.Contains(row.Message, replacedMessage) {
				t.Errorf("%+v", row)
			}
		})
	}
}

// With no answer from a server, status never calls the files ok.
func TestStatusWithoutAnAnswer(t *testing.T) {
	for name, sig := range map[string]syscall.Signal{"stopped": syscall.SIGTERM, "killed": syscall.SIGKILL, "frozen": syscall.SIGSTOP} {
		t.Run(name, func(t *testing.T) {
			t.Parallel() // a frozen server takes 10 seconds each time
			s, r, _, other := fileScene(t)
			settled(t, s)
			if sig == syscall.SIGSTOP {
				if err := r.cmd.Process.Signal(sig); err != nil {
					t.Fatal(err)
				}
			} else {
				r.end(sig)
			}
			began := time.Now()
			row := filesRow(t, s)
			if took := time.Since(began); took > 20*time.Second {
				t.Errorf("took %v", took)
			}
			if row.State != "warn" || !strings.Contains(row.Message, "Not checked for this answer: ") || !strings.Contains(row.Message, "The last check, at 20") {
				t.Errorf("%+v", row)
			}
			// Another signet's file now: status can't tell a replaced file from a
			// wrong signet_id, so it fails, and says so while a server may run.
			put(t, other, s.signet())
			got := runProgram(t, "", "server", "status", "--config", s.config())
			mayRun := strings.Contains(got.stdout, "Don't stop the server or move any file, and run this again.")
			if got.code != 1 || mayRun != (sig == syscall.SIGSTOP) {
				t.Errorf("another signet's file: exit %d: %s", got.code, got.stdout)
			}
			if sig == syscall.SIGSTOP { // frozen for so long that its record is old
				var old map[string]any
				live := filepath.Join(s.dir, "state", "live-check.json")
				if err := json.Unmarshal(mustRead(t, live), &old); err != nil {
					t.Fatal(err)
				}
				old["written_at"] = time.Now().Add(-time.Hour).UnixNano()
				raw, _ := json.Marshal(old)
				if err := os.WriteFile(live, raw, 0600); err != nil {
					t.Fatal(err)
				}
				if got := runProgram(t, "", "server", "status", "--config", s.config()); got.code != 1 || !strings.Contains(got.stdout, "Don't stop the server or move any file, and run this again.") {
					t.Errorf("with an old record: exit %d: %s", got.code, got.stdout)
				}
			}
		})
	}
}
